package editorreplay

import (
	"encoding/json"
	"testing"
	"time"

	"code-fight-backend/internal/auth"
	"code-fight-backend/internal/testsupport"
	"code-fight-backend/internal/tournament"

	"github.com/google/uuid"
)

func TestContestReplayIsolationDurabilityAndPagination(t *testing.T) {
	// Given
	db, ctx := testsupport.RequirePostgres(t)
	users := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	for _, id := range users {
		name := "replay_" + id.String()[:8]
		_, err := auth.NewRepository(db).CreateUser(ctx, auth.User{ID: id, Username: name, Email: name + "@example.com", DisplayName: name, PasswordHash: "test", AvatarSource: auth.AvatarSourceNone})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.Exec(ctx, "delete from users where id=$1", id) })
	}
	_, err := db.Exec(ctx, "update users set role='organizer' where id=$1", users[0])
	if err != nil {
		t.Fatal(err)
	}
	service := tournament.NewService(db)
	draft, err := service.CreateDraft(ctx, users[0], tournament.CreateInput{Slug: "replay-" + uuid.NewString(), Title: "Replay cup"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(ctx, "delete from tournaments where id=$1", draft.ID) })
	now := time.Now().UTC()
	start, end := now.Add(time.Minute), now.Add(time.Hour)
	err = service.Transition(ctx, users[0], draft.ID, tournament.TransitionInput{Status: "published", Format: "shared_problem_set", ExpectedConfigVersion: 1, TaskSlugs: []string{"mirror-log", "signal-stabilizer"}, Schedule: tournament.Schedule{RegistrationClosesAt: &start, StartsAt: &start, EndsAt: &end}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range users[:2] {
		if err = service.Join(ctx, id, draft.ID); err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.Exec(ctx, "update tournaments set status='running',registration_closes_at=now()-interval '1 minute',starts_at=now()-interval '1 minute' where id=$1", draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	var task1, task2 uuid.UUID
	if err = db.QueryRow(ctx, "select a.id,b.id from tasks a cross join tasks b where a.slug='mirror-log' and b.slug='signal-stabilizer'").Scan(&task1, &task2); err != nil {
		t.Fatal(err)
	}
	scope := Scope{TournamentID: draft.ID, TaskID: task1, UserID: users[0]}
	store := NewStore(db)

	// When
	opened, err := store.Open(ctx, scope, initialState{Language: "python", SourceCode: ""})
	if err != nil {
		t.Fatal(err)
	}
	events := []Event{}
	for i := 1; i <= 200; i++ {
		payload, _ := json.Marshal(map[string]any{"range_offset": i - 1, "range_length": 0, "text": "a"})
		events = append(events, Event{Seq: int64(i), TMs: 1000, EventType: "insert", Payload: payload})
	}
	_, err = store.Events(ctx, scope, events)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Events(ctx, scope, events)
	if err != nil {
		t.Fatalf("exact retry: %v", err)
	}
	_, err = store.Events(ctx, scope, []Event{{Seq: 201, TMs: 2000, EventType: "insert", Payload: json.RawMessage(`{"range_offset":200,"range_length":0,"text":"b"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := store.Open(ctx, scope, initialState{Language: "go", SourceCode: "must not overwrite"})
	if err != nil {
		t.Fatal(err)
	}
	// Then
	if !resumed.StartedAt.Equal(opened.StartedAt) || resumed.LastSeq != 201 || len(resumed.SourceCode) != 201 {
		t.Fatalf("resume = %+v", resumed)
	}
	if _, err = store.Read(ctx, scope, users[1], 0); err == nil {
		t.Fatal("active contest disclosed source")
	}
	if _, err = store.Read(ctx, scope, users[2], 0); err == nil {
		t.Fatal("unrelated viewer allowed")
	}

	// When
	second := scope
	second.TaskID = task2
	secondTrack, err := store.Open(ctx, second, initialState{Language: "python", SourceCode: "second"})
	if err != nil {
		t.Fatal(err)
	}
	other := scope
	other.UserID = users[1]
	otherTrack, err := store.Open(ctx, other, initialState{Language: "python", SourceCode: "other"})
	if err != nil {
		t.Fatal(err)
	}
	// Then
	if secondTrack.LastSeq != 0 || otherTrack.LastSeq != 0 || secondTrack.SourceCode != "second" || otherTrack.SourceCode != "other" {
		t.Fatal("tracks are not isolated")
	}

	// When
	languageEvents := []Event{
		{Seq: 1, TMs: 1000, EventType: "language_switch", Payload: json.RawMessage(`{"language":"javascript"}`)},
		{Seq: 2, TMs: 1000, EventType: "replace", Payload: json.RawMessage(`{"range_offset":0,"range_length":6,"text":"JS draft"}`)},
		{Seq: 3, TMs: 2000, EventType: "language_switch", Payload: json.RawMessage(`{"language":"typescript"}`)},
		{Seq: 4, TMs: 2000, EventType: "replace", Payload: json.RawMessage(`{"range_offset":0,"range_length":8,"text":"TS draft"}`)},
	}
	if _, err = store.Events(ctx, second, languageEvents); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewStore(db).Open(ctx, second, initialState{Language: "javascript", SourceCode: "starter"})
	// Then
	if err != nil || reloaded.Language != "typescript" || reloaded.Drafts["javascript"] != "JS draft" || reloaded.Drafts["typescript"] != "TS draft" {
		t.Fatalf("language drafts after reload = %+v, %v", reloaded, err)
	}
	// When
	jsPayload, _ := json.Marshal(map[string]any{"range_offset": 0, "range_length": 8, "text": reloaded.Drafts["javascript"]})
	_, err = store.Events(ctx, second, []Event{
		{Seq: 5, TMs: 2000, EventType: "language_switch", Payload: json.RawMessage(`{"language":"javascript"}`)},
		{Seq: 6, TMs: 2000, EventType: "replace", Payload: jsPayload},
	})
	// Then
	if err != nil {
		t.Fatal(err)
	}
	restored, err := store.Open(ctx, second, initialState{Language: "javascript", SourceCode: "starter"})
	if err != nil || restored.SourceCode != "JS draft" {
		t.Fatalf("JS restore: %+v, %v", restored, err)
	}

	// When
	_, err = db.Exec(ctx, "update tournaments set status='completed',completed_at=now() where id=$1", draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.Read(ctx, scope, users[1], 0)
	if err != nil {
		t.Fatal(err)
	}
	// Then
	if len(page.Timeline.Events) != 200 || page.NextCursor == nil || *page.NextCursor != 200 || len(page.Timeline.Snapshots) != 1 {
		t.Fatalf("first page = %+v", page)
	}
	// When
	last, err := store.Read(ctx, scope, users[1], *page.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	// Then
	if len(last.Timeline.Events) != 1 || last.NextCursor != nil {
		t.Fatalf("last page = %+v", last)
	}

	// When
	completedResume, err := store.Open(ctx, scope, initialState{Language: "python", SourceCode: "must not overwrite"})
	// Then
	if err != nil || completedResume.LastSeq != 201 || !completedResume.StartedAt.Equal(opened.StartedAt) {
		t.Fatalf("completed resume: %+v,%v", completedResume, err)
	}
	unopened := other
	unopened.TaskID = task2
	if _, err = store.Open(ctx, unopened, initialState{Language: "python", SourceCode: "late"}); err == nil {
		t.Fatal("created a new recording after completion")
	}

	// Given
	runID, actionID := uuid.New(), uuid.New()
	_, err = db.Exec(ctx, `insert into code_runs(id,task_id,user_id,language,language_version,source_code,status,verdict) values($1,$2,$3,'python','3.12','pass','finished','accepted')`, runID, task1, users[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(ctx, "delete from code_runs where id=$1", runID) })
	payload, _ := json.Marshal(map[string]string{"action_id": actionID.String()})
	binding, _ := json.Marshal(map[string]string{"action_id": actionID.String(), "execution_id": runID.String()})
	// When
	_, err = store.Events(ctx, scope, []Event{{Seq: 202, TMs: 3000, EventType: "run", Payload: payload}, {Seq: 203, TMs: 3000, EventType: "run", Payload: binding}})
	if err != nil {
		t.Fatal(err)
	}
	settled, err := store.Read(ctx, scope, users[1], 200)
	if err != nil {
		t.Fatal(err)
	}
	// Then
	found := false
	for _, event := range settled.Timeline.Events {
		if event.Type == "verdict" {
			found = true
			var value map[string]string
			_ = json.Unmarshal(event.Payload, &value)
			if value["received_by"] != "backend" || value["execution_id"] != runID.String() || event.TMs < 3000 {
				t.Fatalf("late verdict: %+v", event)
			}
		}
	}
	if !found {
		t.Fatal("lost verdict when the browser left the task")
	}
	forged, _ := json.Marshal(map[string]string{"action_id": actionID.String(), "execution_id": runID.String(), "verdict": "wrong_answer", "status": "finished"})
	if _, err = store.Events(ctx, scope, []Event{{Seq: 204, TMs: 3000, EventType: "verdict", Payload: forged}}); err == nil {
		t.Fatal("accepted a forged Judge verdict")
	}
	if _, err = store.Events(ctx, other, []Event{{Seq: 1, TMs: 3000, EventType: "run", Payload: binding}}); err == nil {
		t.Fatal("attached another player's execution")
	}

	// Given
	otherRun := uuid.New()
	_, err = db.Exec(ctx, `insert into code_runs(id,task_id,user_id,language,language_version,source_code,status,verdict)
        values($1,$2,$3,'python','3.12','other','finished','accepted')`, otherRun, task1, users[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(ctx, "delete from code_runs where id=$1", otherRun) })
	wrongExecution, _ := json.Marshal(map[string]string{"action_id": actionID.String(), "execution_id": otherRun.String(), "verdict": "accepted", "status": "finished"})
	// When
	_, err = store.Events(ctx, scope, []Event{{Seq: 204, TMs: 3000, EventType: "verdict", Payload: wrongExecution}})
	// Then
	if err == nil {
		t.Fatal("attached another execution owned by the same player to an existing action")
	}

	// When
	_, err = db.Exec(ctx, "update editor_replay_tracks set started_at=started_at-interval '6 months' where identity=$1", scope.identity())
	if err != nil {
		t.Fatal(err)
	}
	old, err := NewStore(db).Read(ctx, scope, users[0], 0)
	// Then
	if err != nil || len(old.Timeline.Events) != 200 {
		t.Fatalf("durable read = %v", err)
	}
	if _, err = store.Read(ctx, scope, users[2], 0); err == nil {
		t.Fatal("completion disclosed source to unrelated user")
	}
}
