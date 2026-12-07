package editorreplay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	replayPageEvents = 200
	// Reserve space for the replay envelope and JSON array delimiters.
	replayPageBytes = 4*1024*1024 - 4096
)

type Player struct {
	ID          uuid.UUID `json:"id"`
	Username    string    `json:"username"`
	DisplayName string    `json:"display_name"`
	AvatarURL   string    `json:"avatar_url"`
}
type Track struct {
	UserID     uuid.UUID `json:"user_id"`
	StartedAt  time.Time `json:"started_at"`
	DurationMs int64     `json:"duration_ms"`
}
type ReadEvent struct {
	Event
	UserID uuid.UUID `json:"user_id"`
	Type   string    `json:"type"`
}
type ReadSnapshot struct {
	Snapshot
	UserID uuid.UUID `json:"user_id"`
}
type Timeline struct {
	Version    int            `json:"version"`
	DurationMs int64          `json:"duration_ms"`
	Events     []ReadEvent    `json:"events"`
	Snapshots  []ReadSnapshot `json:"snapshots"`
}
type Page struct {
	Permissions  map[string]bool `json:"permissions"`
	TournamentID *uuid.UUID      `json:"tournamentId,omitempty"`
	TaskID       uuid.UUID       `json:"taskId"`
	Player       Player          `json:"player"`
	Track        Track           `json:"track"`
	Timeline     Timeline        `json:"timeline"`
	NextCursor   *int64          `json:"nextCursor"`
}

func (s *Store) Tracks(ctx context.Context, scope Scope, viewer uuid.UUID) ([]Track, error) {
	if _, err := authorize(ctx, s.db, &scope, viewer, true); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `select user_id,started_at,last_t_ms from editor_replay_tracks where match_id=$1 order by user_id`, scope.MatchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Track{}
	for rows.Next() {
		var item Track
		if err := rows.Scan(&item.UserID, &item.StartedAt, &item.DurationMs); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
func (s *Store) Read(ctx context.Context, scope Scope, viewer uuid.UUID, cursor int64) (Page, error) {
	result := Page{Permissions: map[string]bool{"can_view_replay": true, "can_view_source_code": true}, TaskID: scope.TaskID, Timeline: Timeline{Version: 2, Events: []ReadEvent{}, Snapshots: []ReadSnapshot{}}}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	if _, err := authorize(ctx, tx, &scope, viewer, true); err != nil {
		return result, err
	}
	var id uuid.UUID
	err = tx.QueryRow(ctx, `select id,started_at,last_t_ms from editor_replay_tracks where identity=$1`, scope.identity()).Scan(&id, &result.Track.StartedAt, &result.Track.DurationMs)
	if err != nil {
		return result, err
	}
	result.TaskID, result.Track.UserID = scope.TaskID, scope.UserID
	result.Timeline.DurationMs = result.Track.DurationMs
	if scope.TournamentID != uuid.Nil {
		result.TournamentID = &scope.TournamentID
	}
	// Display names are public; source access was checked independently above.
	err = tx.QueryRow(ctx, `select id,username from users where id=$1`, scope.UserID).Scan(&result.Player.ID, &result.Player.Username)
	if err != nil {
		return result, err
	}
	result.Player.DisplayName = result.Player.Username
	budget := replayPageBytes
	if cursor < recoveryCursorBase {
		cursor, err = readStoredTimeline(ctx, tx, id, scope.UserID, cursor, &result, &budget)
		if err != nil {
			return result, err
		}
	}
	if result.NextCursor == nil {
		if err := readSettledActivity(ctx, tx, id, cursor, &result, &budget); err != nil {
			return result, err
		}
	}
	result.Track.DurationMs = result.Timeline.DurationMs
	return result, nil
}

func replayJSONSize(value any) (int, error) {
	data, err := json.Marshal(value)
	return len(data) + 1, err // Include an array separator.
}

func readStoredTimeline(ctx context.Context, db pgx.Tx, trackID, userID uuid.UUID, cursor int64, page *Page, budget *int) (int64, error) {
	if cursor == 0 {
		initial := ReadSnapshot{UserID: userID}
		err := db.QueryRow(ctx, `select t_ms,language,source_code from editor_replay_snapshots where track_id=$1 and seq=0`, trackID).
			Scan(&initial.TMs, &initial.Language, &initial.SourceCode)
		if err == nil {
			size, err := replayJSONSize(initial)
			if err != nil {
				return cursor, err
			}
			*budget -= size
			page.Timeline.Snapshots = append(page.Timeline.Snapshots, initial)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return cursor, err
		}
	}
	// Keep each checkpoint with its event so a page boundary cannot omit it.
	rows, err := db.Query(ctx, `
		select e.seq,e.t_ms,e.event_type,e.payload,s.t_ms,s.language,s.source_code
		from editor_replay_events e
		left join editor_replay_snapshots s on s.track_id=e.track_id and s.seq=e.seq
		where e.track_id=$1 and e.seq>$2 order by e.seq limit $3`, trackID, cursor, replayPageEvents+1)
	if err != nil {
		return cursor, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.Timeline.Events) == replayPageEvents {
			page.NextCursor = &cursor
			return cursor, nil
		}
		event := ReadEvent{UserID: userID}
		var snapshotTime *int64
		var language, source *string
		if err := rows.Scan(&event.Seq, &event.TMs, &event.EventType, &event.Payload, &snapshotTime, &language, &source); err != nil {
			return cursor, err
		}
		event.Type = event.EventType
		size, err := replayJSONSize(event)
		if err != nil {
			return cursor, err
		}
		var snapshot ReadSnapshot
		if snapshotTime != nil {
			snapshot = ReadSnapshot{UserID: userID, Snapshot: Snapshot{
				Seq: event.Seq, TMs: *snapshotTime, Language: *language, SourceCode: *source,
			}}
			snapshotSize, err := replayJSONSize(snapshot)
			if err != nil {
				return cursor, err
			}
			size += snapshotSize
		}
		if size > *budget {
			page.NextCursor = &cursor
			return cursor, nil
		}
		*budget -= size
		page.Timeline.Events = append(page.Timeline.Events, event)
		if snapshotTime != nil {
			page.Timeline.Snapshots = append(page.Timeline.Snapshots, snapshot)
		}
		cursor = event.Seq
	}
	return cursor, rows.Err()
}
