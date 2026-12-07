package editorreplay

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Action struct {
	ID           uuid.UUID `json:"action_id"`
	TMs          int64     `json:"t_ms"`
	TournamentID uuid.UUID `json:"tournament_id,omitempty"`
}

// BindExecution participates in Judge admission: a lost HTTP response cannot orphan an action.
func BindExecution(ctx context.Context, tx pgx.Tx, scope Scope, action *Action, kind string, executionID uuid.UUID) error {
	if action == nil {
		return nil
	}
	if action.ID == uuid.Nil || action.TMs < 0 {
		return invalid("invalid replay action")
	}
	if scope.MatchID == uuid.Nil && scope.TournamentID == uuid.Nil {
		return invalid("replay action requires competition scope")
	}
	if action.TournamentID != uuid.Nil && action.TournamentID != scope.TournamentID {
		return invalid("replay tournament does not match execution")
	}
	state, err := authorize(ctx, tx, &scope, scope.UserID, false)
	if err != nil {
		return err
	}
	if state.status != "running" || (state.closesAt != nil && time.Now().After(*state.closesAt)) {
		return conflict("replay action window is closed")
	}
	session, trackID, err := loadSession(ctx, tx, scope.identity())
	if err != nil {
		return err
	}
	if action.TMs > session.ElapsedMs+5000 {
		return invalid("replay action is ahead of server time")
	}
	_, err = tx.Exec(ctx, `
        insert into editor_replay_actions(track_id, action_id, event_type, execution_id, t_ms)
        values ($1, $2, $3, $4, $5)
        on conflict (track_id, action_id) do nothing`, trackID, action.ID, kind, executionID, action.TMs)
	if err != nil {
		return err
	}
	var same bool
	err = tx.QueryRow(ctx, `
        select execution_id = $3 and event_type = $4
        from editor_replay_actions where track_id = $1 and action_id = $2`,
		trackID, action.ID, executionID, kind).Scan(&same)
	if err != nil {
		return err
	}
	if !same {
		return conflict("replay action already has an execution")
	}
	return nil
}
