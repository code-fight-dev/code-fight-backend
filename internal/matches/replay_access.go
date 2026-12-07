package matches

import (
	"context"
	"github.com/google/uuid"
)

func (r *Repository) CanReadTournamentReplay(ctx context.Context, matchID uuid.UUID) (bool, error) {
	var allowed bool
	err := r.db.QueryRow(ctx, `select not exists(select 1 from matches m
      join tournament_fixtures f on f.id=m.tournament_fixture_id
      join tournaments t on t.id=f.tournament_id where m.id=$1 and t.status<>'completed')`, matchID).Scan(&allowed)
	return allowed, err
}
