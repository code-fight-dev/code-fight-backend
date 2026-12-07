alter table editor_replay_tracks add column drafts jsonb not null default '{}';
update editor_replay_tracks t
set drafts = coalesce((
    select jsonb_object_agg(language, source_code)
    from (
        select distinct on (language) language, source_code
        from editor_replay_snapshots where track_id = t.id
        order by language, seq desc
    ) snapshots
), '{}'::jsonb) || jsonb_build_object(t.language, t.source_code);

create table editor_replay_actions (
    track_id uuid not null references editor_replay_tracks(id) on delete cascade,
    action_id uuid not null,
    event_type text not null check (event_type in ('run', 'submit')),
    execution_id uuid not null,
    t_ms bigint not null check (t_ms >= 0),
    primary key (track_id, action_id),
    unique (execution_id)
);

insert into editor_replay_actions(track_id, action_id, event_type, execution_id, t_ms)
select distinct on (track_id, payload->>'action_id')
    track_id, (payload->>'action_id')::uuid, event_type,
    (payload->>'execution_id')::uuid, t_ms
from editor_replay_events
where event_type in ('run', 'submit') and payload->>'execution_id' is not null
order by track_id, payload->>'action_id', seq
on conflict do nothing;
