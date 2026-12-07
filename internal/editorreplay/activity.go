package editorreplay

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Recovery has its own cursor range. Both cursors and synthetic event sequences
// stay within JavaScript's safe integer range (see migration 053).
const recoveryCursorBase int64 = 1 << 52

func readSettledActivity(ctx context.Context, db pgx.Tx, trackID uuid.UUID, cursor int64, page *Page, budget *int) error {
	after := max(0, cursor-recoveryCursorBase)
	rows, err := db.Query(ctx, settledActivitySQL, trackID, after, replayPageEvents+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pageID int64
		var actionID, executionID, verdict, status, kind string
		var hasAction, hasVerdict bool
		var receivedAt, startedAt time.Time
		var userID uuid.UUID
		var actionTime int64
		if err := rows.Scan(&pageID, &actionID, &executionID, &verdict, &status, &receivedAt, &startedAt, &userID, &actionTime, &kind, &hasAction, &hasVerdict); err != nil {
			return err
		}
		var events []ReadEvent
		seq := recoveryCursorBase + pageID*2
		if !hasAction {
			payload, _ := json.Marshal(map[string]string{"action_id": actionID, "execution_id": executionID})
			events = append(events, ReadEvent{UserID: userID, Type: kind, Event: Event{Seq: seq, TMs: actionTime, EventType: kind, Payload: payload}})
		}
		if !hasVerdict {
			payload, _ := json.Marshal(map[string]string{"action_id": actionID, "execution_id": executionID, "verdict": verdict, "status": status, "received_by": "backend"})
			tMs := max(actionTime, receivedAt.Sub(startedAt).Milliseconds())
			events = append(events, ReadEvent{UserID: userID, Type: "verdict", Event: Event{Seq: seq + 1, TMs: tMs, EventType: "verdict", Payload: payload}})
		}
		size, err := replayJSONSize(events)
		if err != nil {
			return err
		}
		if len(page.Timeline.Events)+len(events) > replayPageEvents || size > *budget {
			page.NextCursor = &cursor
			return nil
		}
		*budget -= size
		page.Timeline.Events = append(page.Timeline.Events, events...)
		for _, event := range events {
			page.Timeline.DurationMs = max(page.Timeline.DurationMs, event.TMs)
		}
		cursor = recoveryCursorBase + pageID
	}
	return rows.Err()
}
