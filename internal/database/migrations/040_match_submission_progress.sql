alter table submissions add column match_progress_applied_at timestamptz;

-- Reconcile live matches from saved verdicts before marking them applied.
-- A verdict could have committed before the old match progress update.
-- Stop old Backend replicas before applying this migration so they cannot
-- write progress without the per-submission marker after reconciliation.
with reconciled as (
    update submissions s
    set match_progress_applied_at = coalesce(s.finished_at, s.updated_at)
    from matches m
    where m.id = s.match_id and m.status in ('pending', 'running')
      and s.user_id in (m.player1_id, m.player2_id)
      and s.status in ('finished', 'failed') and s.judge_submission_id is not null
      -- Durable dispatch reserves the Judge ID before Judge validates the request.
      and not (s.status = 'failed' and s.judge_status is not distinct from 'failed'
          and s.started_at is null and s.verdict is null
          and s.error_message is not distinct from 'Judge rejected this execution request')
    returning s.match_id, s.user_id, m.player1_id, m.player2_id, s.score, s.verdict, s.finished_at
), progress as (
    select match_id,
           count(*) filter (where user_id = player1_id) as player1_attempts,
           count(*) filter (where user_id = player2_id) as player2_attempts,
           max(score) filter (where user_id = player1_id) as player1_score,
           max(score) filter (where user_id = player2_id) as player2_score,
           count(*) filter (where user_id = player1_id and verdict = 'accepted') > 0 as player1_solved,
           count(*) filter (where user_id = player2_id and verdict = 'accepted') > 0 as player2_solved,
           min(finished_at) filter (where user_id = player1_id and verdict = 'accepted') as player1_solved_at,
           min(finished_at) filter (where user_id = player2_id and verdict = 'accepted') as player2_solved_at
    from reconciled
    group by match_id
)
update matches m
set player1_attempts = greatest(m.player1_attempts, p.player1_attempts),
    player2_attempts = greatest(m.player2_attempts, p.player2_attempts),
    player1_score = greatest(m.player1_score, p.player1_score),
    player2_score = greatest(m.player2_score, p.player2_score),
    player1_solved = m.player1_solved or p.player1_solved,
    player2_solved = m.player2_solved or p.player2_solved,
    player1_solved_at = coalesce(m.player1_solved_at, p.player1_solved_at),
    player2_solved_at = coalesce(m.player2_solved_at, p.player2_solved_at)
from progress p
where p.match_id = m.id;
