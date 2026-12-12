alter table editor_replay_actions
    add column page_id bigint generated always as identity (maxvalue 2251799813685247);

create unique index editor_replay_actions_page_idx
    on editor_replay_actions(track_id, page_id);
