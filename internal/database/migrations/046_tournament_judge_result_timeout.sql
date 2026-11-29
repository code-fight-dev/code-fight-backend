alter table submissions add column judge_result_timed_out_at timestamptz;

create function tournament_judge_result_deadline(contest_id uuid, duel_id uuid)
returns timestamptz language sql stable as $$
    select (
        select t.ends_at + interval '30 minutes'
        from tournaments t
        where t.id = coalesce($1, (
            select f.tournament_id
            from tournament_fixtures f join matches m on m.id = f.match_id
            where m.id = $2 and m.status = 'running'
        ))
    )
$$;
