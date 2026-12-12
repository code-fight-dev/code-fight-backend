package editorreplay

const settledActivitySQL = `
select *
from (
select
    a.page_id, a.action_id, a.execution_id,
    coalesce(sub.verdict, run.verdict, ''),
    coalesce(sub.status, run.status),
    coalesce(sub.updated_at, run.updated_at),
    t.started_at, t.user_id,
    greatest(a.t_ms, coalesce((
        select min(e.t_ms) from editor_replay_events e
        where e.track_id = a.track_id and e.event_type = a.event_type
            and e.payload->>'action_id' = a.action_id::text
    ), a.t_ms)),
    a.event_type,
    exists (
        select 1 from editor_replay_events e
        where e.track_id = a.track_id and e.event_type = a.event_type
            and e.payload->>'action_id' = a.action_id::text
    ) as has_action,
    exists (
        select 1 from editor_replay_events e
        where e.track_id = a.track_id and e.event_type = 'verdict'
            and e.payload->>'action_id' = a.action_id::text
    ) as has_verdict
from editor_replay_actions a
join editor_replay_tracks t on t.id = a.track_id
left join submissions sub on a.event_type = 'submit'
    and sub.id = a.execution_id and sub.user_id = t.user_id and sub.task_id = t.task_id
    and sub.match_id is not distinct from t.match_id
    and sub.tournament_id is not distinct from t.tournament_id
left join code_runs run on a.event_type = 'run'
    and run.id = a.execution_id and run.user_id = t.user_id and run.task_id = t.task_id
where a.track_id = $1 and a.page_id > $2
    and coalesce(sub.status, run.status) in ('finished', 'failed')
) activity
where not has_action or not has_verdict
order by page_id
limit $3
`

const authorizeMatchSQL = `
select m.status, least(m.expires_at, m.finished_at), m.task_id,
    exists (
        select 1 from tournament_fixtures f
        join tournaments t on t.id = f.tournament_id
        where f.id = m.tournament_fixture_id and t.status <> 'completed'
    ) as parent_open
from matches m
where m.id = $1
    and $2 in (m.player1_id, m.player2_id)
    and $3 in (m.player1_id, m.player2_id)
`

const authorizeContestSQL = `
select t.status, least(t.ends_at, t.completed_at)
from tournaments t
join tournament_problems p on p.tournament_id = t.id and p.task_id = $2
where t.id = $1 and t.format = 'shared_problem_set'
    and exists (
        select 1 from tournament_participants
        where tournament_id = t.id and user_id = $3
    )
    and exists (
        select 1 from tournament_participants
        where tournament_id = t.id and user_id = $4
    )
`

const validActivityExecutionSQL = `
select exists (
    select 1 from submissions
    where id = $1 and user_id = $2 and task_id = $3
        and match_id is not distinct from $4::uuid
        and tournament_id is not distinct from $5::uuid
) or exists (
    select 1 from code_runs r
    where r.id = $1 and r.user_id = $2 and r.task_id = $3 and $4::uuid is null
        and exists (
            select 1 from editor_replay_events e
            where e.track_id = $6 and e.event_type = 'run'
                and e.payload->>'action_id' = $7
        )
)
`

const executionVerdictSQL = `
select coalesce(verdict, ''), status from submissions where id = $1 and user_id = $2
union all
select coalesce(verdict, ''), status from code_runs where id = $1 and user_id = $2
limit 1
`
