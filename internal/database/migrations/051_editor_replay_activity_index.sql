create index editor_replay_activity_idx
    on editor_replay_events(track_id, (payload->>'action_id'), seq)
    where event_type in ('run', 'submit', 'verdict');
