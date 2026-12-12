package editorreplay

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

const maxSourceBytes = 256 * 1024

type Scope struct{ MatchID, TournamentID, TaskID, UserID uuid.UUID }

func (s Scope) identity() string {
	if s.MatchID != uuid.Nil {
		return "match:" + s.MatchID.String() + ":" + s.UserID.String()
	}
	return "contest:" + s.TournamentID.String() + ":" + s.TaskID.String() + ":" + s.UserID.String()
}

type Session struct {
	Drafts     map[string]string `json:"drafts"`
	Version    int               `json:"version"`
	StartedAt  time.Time         `json:"started_at"`
	ElapsedMs  int64             `json:"elapsed_ms"`
	LastSeq    int64             `json:"last_seq"`
	LastTMs    int64             `json:"last_t_ms"`
	Language   string            `json:"language"`
	SourceCode string            `json:"source_code"`
}
type Snapshot struct {
	Seq        int64  `json:"seq"`
	TMs        int64  `json:"t_ms"`
	Language   string `json:"language"`
	SourceCode string `json:"source_code"`
}
type Event struct {
	Seq       int64           `json:"seq"`
	TMs       int64           `json:"t_ms"`
	EventType string          `json:"event_type"`
	Payload   json.RawMessage `json:"payload"`
}
type initialState struct {
	Language   string `json:"language"`
	SourceCode string `json:"source_code"`
}
type activityPayload struct {
	ActionID    uuid.UUID  `json:"action_id"`
	ExecutionID *uuid.UUID `json:"execution_id"`
	Verdict     string     `json:"verdict"`
	Status      string     `json:"status"`
}

func invalid(message string) error  { return fiber.NewError(400, message) }
func conflict(message string) error { return fiber.NewError(409, message) }
func validateState(language, source string) error {
	if strings.TrimSpace(language) == "" || len(language) > 32 || len(source) > maxSourceBytes {
		return invalid("invalid editor state")
	}
	return nil
}
func applyEvent(language, source string, event Event) (string, string, error) {
	if event.Seq <= 0 || event.TMs < 0 || len(event.Payload) > 16*1024 || !json.Valid(event.Payload) {
		return language, source, invalid("invalid replay event")
	}
	switch event.EventType {
	case "insert", "delete", "replace":
		var edit struct {
			Offset *int    `json:"range_offset"`
			Length *int    `json:"range_length"`
			Text   *string `json:"text"`
		}
		if json.Unmarshal(event.Payload, &edit) != nil || edit.Offset == nil || edit.Length == nil || edit.Text == nil {
			return language, source, invalid("invalid replay edit")
		}
		units := utf16.Encode([]rune(source))
		offset, length := *edit.Offset, *edit.Length
		if offset < 0 || length < 0 || offset > len(units) || length > len(units)-offset {
			return language, source, invalid("invalid replay edit range")
		}
		replacement := utf16.Encode([]rune(*edit.Text))
		next := append(append(append([]uint16{}, units[:offset]...), replacement...), units[offset+length:]...)
		source = string(utf16.Decode(next))
	case "language_switch":
		var value struct {
			Language string `json:"language"`
		}
		if json.Unmarshal(event.Payload, &value) != nil {
			return language, source, invalid("invalid language switch")
		}
		language = value.Language
	case "run", "submit", "verdict":
		var value activityPayload
		if json.Unmarshal(event.Payload, &value) != nil || value.ActionID == uuid.Nil {
			return language, source, invalid("invalid activity event")
		}
		if event.EventType == "verdict" && (value.ExecutionID == nil || (value.Verdict == "" && value.Status != "failed")) {
			return language, source, invalid("invalid verdict event")
		}
	default:
		return language, source, invalid(fmt.Sprintf("unsupported replay event type %q", event.EventType))
	}
	return language, source, validateState(language, source)
}
