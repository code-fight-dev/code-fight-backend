alter table submissions add column match_progress_applied_at timestamptz;

-- Reconcile live matches from saved verdicts before marking them applied.
-- A verdict could have committed before the old match progress update.
-- Stop old Backend replicas before applying this migration so they cannot
-- write progress without the per-submission marker after reconciliation.
with progress as (
    select m.id,
           count(*) filter (where s.user_id = m.player1_id) as player1_attempts,
           count(*) filter (where s.user_id = m.player2_id) as player2_attempts,
           max(s.score) filter (where s.user_id = m.player1_id) as player1_score,
           max(s.score) filter (where s.user_id = m.player2_id) as player2_score,
           count(*) filter (where s.user_id = m.player1_id and s.verdict = 'accepted') > 0 as player1_solved,
           count(*) filter (where s.user_id = m.player2_id and s.verdict = 'accepted') > 0 as player2_solved,
           min(s.finished_at) filter (where s.user_id = m.player1_id and s.verdict = 'accepted') as player1_solved_at,
           min(s.finished_at) filter (where s.user_id = m.player2_id and s.verdict = 'accepted') as player2_solved_at
    from matches m
    join submissions s on s.match_id = m.id and s.user_id in (m.player1_id, m.player2_id)
    where m.status in ('pending', 'running')
      and s.status in ('finished', 'failed') and s.judge_submission_id is not null
    group by m.id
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
where p.id = m.id;

-- Only live matches can consume a replay. Avoid rewriting the entire
-- submission history while the migration holds the submissions table lock.
update submissions s
set match_progress_applied_at = coalesce(s.finished_at, s.updated_at)
from matches m
where m.id = s.match_id and m.status in ('pending', 'running')
  and s.status in ('finished', 'failed') and s.judge_submission_id is not null;
