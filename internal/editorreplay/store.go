package editorreplay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct{ db *pgxpool.Pool }

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

type accessState struct {
	status   string
	closesAt *time.Time
}
type queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func authorize(ctx context.Context, db queryer, scope *Scope, viewer uuid.UUID, read bool) (accessState, error) {
	var state accessState
	var err error
	if scope.MatchID != uuid.Nil {
		var parentOpen bool
		err = db.QueryRow(ctx, authorizeMatchSQL,
			scope.MatchID, viewer, scope.UserID).Scan(&state.status, &state.closesAt, &scope.TaskID, &parentOpen)
		if err == nil && read && parentOpen {
			return state, fiber.ErrForbidden
		}
	} else {
		err = db.QueryRow(ctx, authorizeContestSQL,
			scope.TournamentID, scope.TaskID, viewer, scope.UserID).Scan(&state.status, &state.closesAt)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return state, fiber.ErrForbidden
	}
	if err != nil {
		return state, err
	}
	if read {
		if scope.MatchID != uuid.Nil && state.status != "finished" && state.status != "cancelled" {
			return state, conflict("match replay is not available yet")
		}
		if scope.TournamentID != uuid.Nil && state.status != "completed" {
			return state, conflict("contest replay is not available yet")
		}
	} else {
		if state.status != "running" && state.status != "completed" && state.status != "finished" && state.status != "cancelled" {
			return state, conflict("replay capture is not available")
		}
		if (state.status != "running" && state.closesAt == nil) || (state.closesAt != nil && time.Now().After(state.closesAt.Add(30*time.Minute+10*time.Second))) {
			return state, conflict("replay capture is closed")
		}
	}
	return state, nil
}

func (s *Store) Open(ctx context.Context, scope Scope, initial initialState) (Session, error) {
	var result Session
	if err := validateState(initial.Language, initial.SourceCode); err != nil {
		return result, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	state, err := authorize(ctx, tx, &scope, scope.UserID, false)
	if err != nil {
		return result, err
	}
	existing, _, loadErr := loadSession(ctx, tx, scope.identity())
	if loadErr == nil {
		return existing, tx.Commit(ctx)
	}
	if !errors.Is(loadErr, fiber.ErrNotFound) {
		return result, loadErr
	}
	if state.status != "running" || (state.closesAt != nil && time.Now().After(*state.closesAt)) {
		return result, conflict("recording can only start during competition")
	}
	id := uuid.New()
	_, err = tx.Exec(ctx, `insert into editor_replay_tracks(id,identity,match_id,tournament_id,task_id,user_id,language,source_code,drafts)
      values($1,$2,$3,$4,$5,$6,$7,$8,jsonb_build_object($7::text,$8::text)) on conflict(identity) do nothing`,
		id, scope.identity(), nullable(scope.MatchID), nullable(scope.TournamentID), scope.TaskID, scope.UserID, initial.Language, initial.SourceCode)
	if err != nil {
		return result, err
	}
	result, id, err = loadSession(ctx, tx, scope.identity())
	if err != nil {
		return result, err
	}
	_, err = tx.Exec(ctx, `insert into editor_replay_snapshots(track_id,seq,t_ms,language,source_code)
      values($1,0,0,$2,$3) on conflict do nothing`, id, result.Language, result.SourceCode)
	if err != nil {
		return result, err
	}
	return result, tx.Commit(ctx)
}
func nullable(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}
func loadSession(ctx context.Context, db queryer, identity string) (Session, uuid.UUID, error) {
	result := Session{Version: 2, Drafts: map[string]string{}}
	var id uuid.UUID
	err := db.QueryRow(ctx, `select id,started_at,last_seq,last_t_ms,language,source_code,
      greatest(0,extract(epoch from (clock_timestamp()-started_at))*1000)::bigint, drafts
      from editor_replay_tracks where identity=$1 for update`, identity).Scan(&id, &result.StartedAt, &result.LastSeq, &result.LastTMs, &result.Language, &result.SourceCode, &result.ElapsedMs, &result.Drafts)
	if errors.Is(err, pgx.ErrNoRows) {
		err = fiber.ErrNotFound
	}
	return result, id, err
}

func (s *Store) Events(ctx context.Context, scope Scope, events []Event) (Session, error) {
	var result Session
	if len(events) == 0 || len(events) > 200 {
		return result, invalid("expected 1-200 replay events")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	state, err := authorize(ctx, tx, &scope, scope.UserID, false)
	if err != nil {
		return result, err
	}
	result, id, err := loadSession(ctx, tx, scope.identity())
	if err != nil {
		return result, err
	}
	var previousSeq int64
	var previousTime int64
	for index, event := range events {
		if index > 0 && (event.Seq <= previousSeq || event.TMs < previousTime) {
			return result, invalid("events must be ordered")
		}
		previousSeq, previousTime = event.Seq, event.TMs
		if event.Seq <= result.LastSeq {
			var same bool
			err = tx.QueryRow(ctx, `select exists(select 1 from editor_replay_events where track_id=$1 and seq=$2 and t_ms=$3 and event_type=$4 and payload=$5::jsonb)`, id, event.Seq, event.TMs, event.EventType, event.Payload).Scan(&same)
			if err != nil {
				return result, err
			}
			if !same {
				return result, conflict("conflicting replay sequence")
			}
			continue
		}
		if event.Seq != result.LastSeq+1 || event.TMs < result.LastTMs {
			return result, conflict("non-contiguous replay sequence")
		}
		if event.TMs > result.ElapsedMs+5000 {
			return result, invalid("replay event is ahead of server time")
		}
		// Buffered edits can arrive after completion; new edits cannot extend the window.
		if state.closesAt != nil && event.EventType != "verdict" && event.TMs > state.closesAt.Sub(result.StartedAt).Milliseconds()+10000 {
			return result, conflict("editor recording window is closed")
		}
		language, source, err := applyEvent(result.Language, result.SourceCode, event)
		if err != nil {
			return result, err
		}
		if event.EventType == "run" || event.EventType == "submit" || event.EventType == "verdict" {
			if err = validateActivity(ctx, tx, scope, id, event); err != nil {
				return result, err
			}
		}
		_, err = tx.Exec(ctx, `insert into editor_replay_events(track_id,seq,t_ms,event_type,payload) values($1,$2,$3,$4,$5)`, id, event.Seq, event.TMs, event.EventType, event.Payload)
		if err != nil {
			return result, err
		}
		result.Drafts[result.Language] = result.SourceCode
		result.Drafts[language] = source
		result.LastSeq, result.LastTMs, result.Language, result.SourceCode = event.Seq, event.TMs, language, source
	}
	_, err = tx.Exec(ctx, `update editor_replay_tracks set last_seq=$2,last_t_ms=$3,language=$4,source_code=$5,drafts=$6 where id=$1`, id, result.LastSeq, result.LastTMs, result.Language, result.SourceCode, result.Drafts)
	if err != nil {
		return result, err
	}
	return result, tx.Commit(ctx)
}

func validateActivity(ctx context.Context, tx pgx.Tx, scope Scope, trackID uuid.UUID, event Event) error {
	var payload activityPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return invalid("invalid activity")
	}
	var boundID uuid.UUID
	var boundType string
	boundErr := tx.QueryRow(ctx, `select execution_id, event_type
        from editor_replay_actions where track_id = $1 and action_id = $2`,
		trackID, payload.ActionID).Scan(&boundID, &boundType)
	if boundErr != nil && !errors.Is(boundErr, pgx.ErrNoRows) {
		return boundErr
	}
	if boundErr == nil && ((payload.ExecutionID != nil && boundID != *payload.ExecutionID) ||
		(event.EventType != "verdict" && boundType != event.EventType)) {
		return fiber.ErrForbidden
	}
	if payload.ExecutionID == nil {
		return nil
	}
	var valid bool
	if event.EventType == "run" {
		if scope.MatchID != uuid.Nil {
			return invalid("Arena has no run endpoint")
		}
		err := tx.QueryRow(ctx, `select exists(select 1 from code_runs where id=$1 and user_id=$2 and task_id=$3)`, payload.ExecutionID, scope.UserID, scope.TaskID).Scan(&valid)
		if err != nil {
			return err
		}
	} else {
		err := tx.QueryRow(ctx, validActivityExecutionSQL,
			payload.ExecutionID, scope.UserID, scope.TaskID, nullable(scope.MatchID), nullable(scope.TournamentID), trackID, payload.ActionID.String()).Scan(&valid)
		if err != nil {
			return err
		}
	}
	if !valid {
		return fiber.ErrForbidden
	}
	if event.EventType != "verdict" && errors.Is(boundErr, pgx.ErrNoRows) {
		_, err := tx.Exec(ctx, `insert into editor_replay_actions(track_id,action_id,event_type,execution_id,t_ms)
            values($1,$2,$3,$4,$5)`, trackID, payload.ActionID, event.EventType, payload.ExecutionID, event.TMs)
		if err != nil {
			return err
		}
	}
	if event.EventType == "verdict" {
		if boundErr != nil {
			return invalid("verdict has no corresponding execution")
		}
		err := tx.QueryRow(ctx, `select exists(select 1 from editor_replay_events where track_id=$1 and event_type in ('run','submit') and payload->>'action_id'=$2)`, trackID, payload.ActionID.String()).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return invalid("verdict has no corresponding action")
		}
		var verdict, status string
		err = tx.QueryRow(ctx, executionVerdictSQL, payload.ExecutionID, scope.UserID).Scan(&verdict, &status)
		if err != nil {
			return err
		}
		if payload.Verdict != verdict || payload.Status != status || (status != "finished" && status != "failed") {
			return invalid("verdict does not match the execution result")
		}
	}
	return nil
}

func (s *Store) Snapshot(ctx context.Context, scope Scope, snapshot Snapshot) error {
	if snapshot.Seq < 0 || snapshot.TMs < 0 {
		return invalid("invalid snapshot position")
	}
	if err := validateState(snapshot.Language, snapshot.SourceCode); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = authorize(ctx, tx, &scope, scope.UserID, false); err != nil {
		return err
	}
	state, id, err := loadSession(ctx, tx, scope.identity())
	if err != nil {
		return err
	}
	var same bool
	err = tx.QueryRow(ctx, `select exists(select 1 from editor_replay_snapshots where track_id=$1 and seq=$2 and t_ms=$3 and language=$4 and source_code=$5)`, id, snapshot.Seq, snapshot.TMs, snapshot.Language, snapshot.SourceCode).Scan(&same)
	if err != nil {
		return err
	}
	if same {
		return nil
	}
	if snapshot.Seq != state.LastSeq || snapshot.TMs != state.LastTMs || snapshot.Language != state.Language || snapshot.SourceCode != state.SourceCode {
		return conflict("snapshot does not match acknowledged editor state")
	}
	_, err = tx.Exec(ctx, `insert into editor_replay_snapshots(track_id,seq,t_ms,language,source_code) values($1,$2,$3,$4,$5) on conflict do nothing`, id, snapshot.Seq, snapshot.TMs, snapshot.Language, snapshot.SourceCode)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
