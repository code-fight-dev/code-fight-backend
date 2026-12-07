create table editor_replay_tracks (
    id uuid primary key,
    identity text not null unique,
    match_id uuid references matches(id) on delete cascade,
    tournament_id uuid references tournaments(id) on delete cascade,
    task_id uuid not null references tasks(id) on delete restrict,
    user_id uuid not null references users(id) on delete cascade,
    started_at timestamptz not null default now(),
    last_seq bigint not null default 0 check (last_seq >= 0),
    last_t_ms bigint not null default 0 check (last_t_ms >= 0),
    language text not null,
    source_code text not null,
    check ((match_id is null) <> (tournament_id is null)),
    foreign key (tournament_id, task_id) references tournament_problems(tournament_id, task_id),
    foreign key (tournament_id, user_id) references tournament_participants(tournament_id, user_id)
);
create index editor_replay_tracks_match_idx on editor_replay_tracks(match_id, user_id) where match_id is not null;
create index editor_replay_tracks_contest_idx on editor_replay_tracks(tournament_id, task_id, user_id) where tournament_id is not null;
create table editor_replay_events (
    track_id uuid not null references editor_replay_tracks(id) on delete cascade,
    seq bigint not null check (seq > 0),
    t_ms bigint not null check (t_ms >= 0),
    event_type text not null,
    payload jsonb not null,
    primary key(track_id, seq)
);
create table editor_replay_snapshots (
    track_id uuid not null references editor_replay_tracks(id) on delete cascade,
    seq bigint not null check (seq >= 0),
    t_ms bigint not null check (t_ms >= 0),
    language text not null,
    source_code text not null,
    primary key(track_id, seq)
);
