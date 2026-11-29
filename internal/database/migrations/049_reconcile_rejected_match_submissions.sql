-- Migration 040 used the recorded finish time as the progress marker.
create temporary table rejected_match_progress_040 on commit drop as
select s.id, s.match_id
from submissions s
where s.match_id is not null and s.judge_submission_id is not null
  and s.status = 'failed' and s.judge_status = 'failed'
  and s.started_at is null and s.verdict is null
  and s.error_message = 'Judge rejected this execution request'
  and s.match_progress_applied_at = s.finished_at;

-- The live callback path also locks the match before changing a submission's
-- marker and its attempt count. The next statement reads after those locks.
select m.id
from matches m
where m.id in (select r.match_id from rejected_match_progress_040 r)
order by m.id
for update of m;

with cleared as (
    update submissions s
    set match_progress_applied_at = null
    from rejected_match_progress_040 r
    where s.id = r.id and s.match_progress_applied_at = s.finished_at
    returning s.id, s.match_id
), credited as (
    -- The statement snapshot still includes the old markers.
    select m.id,
           count(*) filter (where s.user_id = m.player1_id) as player1_credited,
           count(*) filter (where s.user_id = m.player2_id) as player2_credited,
           count(c.id) filter (where s.user_id = m.player1_id) as player1_rejected,
           count(c.id) filter (where s.user_id = m.player2_id) as player2_rejected
    from (select distinct match_id from cleared) affected
    join matches m on m.id = affected.match_id
    join submissions s on s.match_id = m.id and s.user_id in (m.player1_id, m.player2_id)
    left join cleared c on c.id = s.id
    where s.match_progress_applied_at is not null
    group by m.id
)
-- 040 kept a higher existing counter via greatest(). Only remove rejected
-- attempts when the stored total matches the set of credited submissions.
update matches m
set player1_attempts = case when m.player1_attempts = p.player1_credited
                           then m.player1_attempts - p.player1_rejected else m.player1_attempts end,
    player2_attempts = case when m.player2_attempts = p.player2_credited
                           then m.player2_attempts - p.player2_rejected else m.player2_attempts end
from credited p
where p.id = m.id and (
    (p.player1_rejected > 0 and m.player1_attempts = p.player1_credited)
    or (p.player2_rejected > 0 and m.player2_attempts = p.player2_credited)
);
