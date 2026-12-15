-- Keep placement with the rating snapshot. Equal ratings or deltas do not imply equal places.
alter table contest_rating_changes add column placement integer check (placement > 0);

update contest_rating_changes c set placement = r.rank
from tournament_problem_results r
where (r.tournament_id, r.user_id) = (c.tournament_id, c.user_id);

update contest_rating_changes c set placement = p.bracket_rank
from tournament_participants p
where (p.tournament_id, p.user_id) = (c.tournament_id, c.user_id)
  and p.bracket_rank is not null;

-- Round robins previously stored only the results of individual fixtures.
with scores as (
    select c.tournament_id, c.user_id,
           count(*) filter (where m.winner_id = c.user_id) as wins,
           count(*) filter (where m.result_type = 'draw') as draws
    from contest_rating_changes c
    join tournaments t on t.id = c.tournament_id and t.format = 'round_robin'
    join tournament_fixtures f on f.tournament_id = t.id and c.user_id in (f.player1_id, f.player2_id)
    join matches m on m.tournament_fixture_id = f.id and m.status = 'finished'
    group by c.tournament_id, c.user_id
), places as (
    select tournament_id, user_id,
           dense_rank() over (partition by tournament_id order by 3 * wins + draws desc, wins desc) as placement
    from scores
)
update contest_rating_changes c set placement = p.placement
from places p where (p.tournament_id, p.user_id) = (c.tournament_id, c.user_id);

create index contest_rating_changes_player_idx on contest_rating_changes (user_id, tournament_id)
    include (placement, rating_before, rating_after);
