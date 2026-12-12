package editorreplay

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestApplyMonacoUTF16Edits(t *testing.T) {
	// Given
	source := "a😀b"
	event := Event{Seq: 1, TMs: 2000, EventType: "replace", Payload: json.RawMessage(`{"range_offset":1,"range_length":2,"text":"XY"}`)}
	// When
	language, code, err := applyEvent("python", source, event)
	// Then
	if err != nil || language != "python" || code != "aXYb" {
		t.Fatalf("apply = %q,%q,%v", language, code, err)
	}
}
func TestRejectMalformedEditorEvents(t *testing.T) {
	for _, event := range []Event{
		{Seq: 1, EventType: "replace", Payload: json.RawMessage(`{"range_offset":999,"range_length":1,"text":"x"}`)},
		{Seq: 1, EventType: "insert", Payload: json.RawMessage(`{"range_offset":-1,"range_length":0,"text":"x"}`)},
		{Seq: 1, EventType: "insert", Payload: json.RawMessage(`{"text":"x"}`)},
		{Seq: 1, EventType: "language_switch", Payload: json.RawMessage(`{"language":""}`)},
		{Seq: 1, EventType: "verdict", Payload: json.RawMessage(`{"verdict":"accepted"}`)},
		{Seq: 1, EventType: "other", Payload: json.RawMessage(`{}`)},
		{Seq: 1, EventType: "insert", Payload: json.RawMessage(`{"range_offset":0,"range_length":0,"text":"` + strings.Repeat("x", 16384) + `"}`)},
	} {
		// When
		_, _, err := applyEvent("python", "code", event)
		// Then
		if err == nil {
			t.Fatalf("accepted malformed event: %+v", event)
		}
	}
}
