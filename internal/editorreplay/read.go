package editorreplay

import (
	"context"
	"time"

	"github.com/google/uuid"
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
	if _, err := authorize(ctx, s.db, &scope, viewer, true); err != nil {
		return result, err
	}
	var id uuid.UUID
	err := s.db.QueryRow(ctx, `select id,started_at,last_t_ms from editor_replay_tracks where identity=$1`, scope.identity()).Scan(&id, &result.Track.StartedAt, &result.Track.DurationMs)
	if err != nil {
		return result, err
	}
	result.TaskID, result.Track.UserID = scope.TaskID, scope.UserID
	result.Timeline.DurationMs = result.Track.DurationMs
	if scope.TournamentID != uuid.Nil {
		result.TournamentID = &scope.TournamentID
	}
	// Display names are public; source access was checked independently above.
	err = s.db.QueryRow(ctx, `select id,username from users where id=$1`, scope.UserID).Scan(&result.Player.ID, &result.Player.Username)
	if err != nil {
		return result, err
	}
	result.Player.DisplayName = result.Player.Username
	rows, err := s.db.Query(ctx, `select seq,t_ms,event_type,payload from editor_replay_events where track_id=$1 and seq>$2 order by seq limit 201`, id, cursor)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		item := ReadEvent{UserID: scope.UserID}
		if err := rows.Scan(&item.Seq, &item.TMs, &item.EventType, &item.Payload); err != nil {
			rows.Close()
			return result, err
		}
		item.Type = item.EventType
		result.Timeline.Events = append(result.Timeline.Events, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}
	upper := int64(9223372036854775807)
	if len(result.Timeline.Events) > 200 {
		result.Timeline.Events = result.Timeline.Events[:200]
		upper = result.Timeline.Events[199].Seq
		result.NextCursor = &upper
	}
	rows, err = s.db.Query(ctx, `select seq,t_ms,language,source_code from editor_replay_snapshots where track_id=$1 and seq<=$3 and (seq>$2 or ($2=0 and seq=0)) order by seq`, id, cursor, upper)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		item := ReadSnapshot{UserID: scope.UserID}
		if err := rows.Scan(&item.Seq, &item.TMs, &item.Language, &item.SourceCode); err != nil {
			return result, err
		}
		result.Timeline.Snapshots = append(result.Timeline.Snapshots, item)
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	rows.Close()
	if result.NextCursor == nil {
		var lastSeq int64
		if err := s.db.QueryRow(ctx, `select last_seq from editor_replay_tracks where id=$1`, id).Scan(&lastSeq); err != nil {
			return result, err
		}
		activity, err := s.settledActivity(ctx, id, lastSeq)
		if err != nil {
			return result, err
		}
		result.Timeline.Events = append(result.Timeline.Events, activity...)
		for _, event := range activity {
			if event.TMs > result.Timeline.DurationMs {
				result.Timeline.DurationMs = event.TMs
			}
		}
		result.Track.DurationMs = result.Timeline.DurationMs
	}
	return result, nil
}
