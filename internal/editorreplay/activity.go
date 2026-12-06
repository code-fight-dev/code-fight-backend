package editorreplay

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

func (s *Store) settledActivity(ctx context.Context, trackID uuid.UUID, lastSeq int64) ([]ReadEvent, error) {
	rows, err := s.db.Query(ctx, settledActivitySQL, trackID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []ReadEvent{}
	for rows.Next() {
		var actionID, executionID, verdict, status, kind string
		var hasAction, hasVerdict bool
		var receivedAt, startedAt time.Time
		var userID uuid.UUID
		var actionTime int64
		if err := rows.Scan(&actionID, &executionID, &verdict, &status, &receivedAt, &startedAt, &userID, &actionTime, &kind, &hasAction, &hasVerdict); err != nil {
			return nil, err
		}
		if !hasAction {
			payload, _ := json.Marshal(map[string]string{"action_id": actionID, "execution_id": executionID})
			result = append(result, ReadEvent{UserID: userID, Type: kind, Event: Event{Seq: lastSeq + int64(len(result)) + 1, TMs: actionTime, EventType: kind, Payload: payload}})
		}
		if hasVerdict {
			continue
		}
		payload, _ := json.Marshal(map[string]string{"action_id": actionID, "execution_id": executionID, "verdict": verdict, "status": status, "received_by": "backend"})
		tMs := receivedAt.Sub(startedAt).Milliseconds()
		if tMs < actionTime {
			tMs = actionTime
		}
		result = append(result, ReadEvent{UserID: userID, Type: "verdict", Event: Event{Seq: lastSeq + int64(len(result)) + 1, TMs: tMs, EventType: "verdict", Payload: payload}})
	}
	return result, rows.Err()
}
