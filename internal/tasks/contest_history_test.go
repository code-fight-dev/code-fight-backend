package tasks

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"code-fight-backend/internal/auth"
	"code-fight-backend/internal/testsupport"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func TestHandlerContestHistoryUsesSessionUser(t *testing.T) {
	// Given
	authService := auth.NewService(newFakeTaskAuthRepo(), time.Hour, nil)
	result, err := authService.SignUp(context.Background(), auth.SignUpInput{
		Username: "player", Email: "player@example.com", Password: "password123",
	}, auth.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	taskID, tournamentID := uuid.NewString(), uuid.NewString()
	repo := &fakeTaskHandlerRepo{challenge: &Challenge{TaskID: taskID}}
	app := fiber.New()
	NewHandler(NewService(repo, fakeTaskHandlerJudge{}), authService, "sid").RegisterRoutes(app)

	// When
	resp := taskHandlerRequestWithCookie(t, app, http.MethodGet,
		"/tasks/id/"+taskID+"?tournamentId="+tournamentID+"&userId="+uuid.NewString(), "", "sid="+result.SessionToken)
	defer resp.Body.Close()

	// Then
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if len(repo.historyScope) != 3 || repo.historyScope[0] != taskID ||
		repo.historyScope[1] != result.User.ID.String() || repo.historyScope[2] != tournamentID {
		t.Fatalf("history scope = %v", repo.historyScope)
	}
	if resp.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("private history cache policy = %q", resp.Header.Get("Cache-Control"))
	}
}

func TestHandlerContestHistoryRejectsAnonymousAndInvalidScope(t *testing.T) {
	for _, test := range []struct {
		name, query string
		status      int
	}{
		{"anonymous", "tournamentId=" + uuid.NewString(), http.StatusUnauthorized},
		{"invalid tournament", "tournamentId=invalid", http.StatusBadRequest},
		{"empty tournament", "tournamentId=", http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Given
			taskID := uuid.NewString()
			app := fiber.New()
			NewHandler(NewService(&fakeTaskHandlerRepo{challenge: &Challenge{TaskID: taskID}}, fakeTaskHandlerJudge{}), nil, "").RegisterRoutes(app)

			// When
			resp := taskHandlerRequest(t, app, http.MethodGet, "/tasks/id/"+taskID+"?"+test.query, "")
			defer resp.Body.Close()

			// Then
			if resp.StatusCode != test.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, test.status)
			}
		})
	}
}

func TestContestHistoryIntegrationScopesBeforeLimit(t *testing.T) {
	// Given
	db, ctx := testsupport.RequirePostgres(t)
	authService := auth.NewService(auth.NewRepository(db), time.Hour, nil)
	suffix := uuid.NewString()
	actor, err := authService.SignUp(ctx, auth.SignUpInput{
		Username: "history_" + suffix[:8], Email: suffix + "@example.com", Password: "History-" + suffix + "!42",
	}, auth.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	userID := actor.User.ID
	t.Cleanup(func() { _, _ = db.Exec(ctx, "delete from users where id=$1", userID) })
	otherUser := createTasksTestUser(t, db, ctx)
	taskID, slug := createTasksTestTask(t, db, ctx)
	otherTaskID, _ := createTasksTestTask(t, db, ctx)
	tournamentID, otherTournamentID := uuid.New(), uuid.New()
	t.Cleanup(func() {
		_, _ = db.Exec(ctx, "delete from submissions where tournament_id in ($1,$2)", tournamentID, otherTournamentID)
		_, _ = db.Exec(ctx, "delete from tournaments where id in ($1,$2)", tournamentID, otherTournamentID)
	})
	for _, id := range []uuid.UUID{tournamentID, otherTournamentID} {
		_, err := db.Exec(ctx, `
			insert into tournaments (id,slug,title,owner_id,created_by,status,format,registration_closes_at,starts_at,ends_at)
			values ($1,$2,'History test',$3,$3,'running','shared_problem_set',now()-interval '2 hours',now()-interval '2 hours',now()+interval '1 hour')
		`, id, "history-"+id.String(), userID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, "insert into tournament_participants (tournament_id,user_id) values ($1,$2),($1,$3)", id, userID, otherUser); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, "insert into tournament_problems (tournament_id,task_id,position) values ($1,$2,1),($1,$3,2)", id, taskID, otherTaskID); err != nil {
			t.Fatal(err)
		}
	}
	acceptedID := uuid.New()
	_, err = db.Exec(ctx, `
		insert into submissions (id,task_id,user_id,tournament_id,language,language_version,source_code,status,verdict,created_at)
		values ($1,$2,$3,$4,'go','1.24','accepted solution','finished','accepted',now()-interval '1 hour'),
		       (gen_random_uuid(),$2,$5,$4,'go','1.24','private other player','finished','accepted',now()),
		       (gen_random_uuid(),$6,$3,$4,'go','1.24','other problem','finished','accepted',now())
	`, acceptedID, taskID, userID, tournamentID, otherUser, otherTaskID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(ctx, `
		insert into submissions (id,task_id,user_id,tournament_id,language,language_version,source_code,status,verdict,created_at)
		select gen_random_uuid(),$1,$2,scope.tournament_id,'go','1.24','newer attempt','finished','wrong_answer',now()+n*interval '1 second'
		from generate_series(1,121) n cross join (values (null::uuid),($3::uuid)) scope(tournament_id)
	`, taskID, userID, otherTournamentID)
	if err != nil {
		t.Fatal(err)
	}
	app := fiber.New()
	NewHandler(NewService(NewRepository(db), fakeTaskHandlerJudge{}), authService, "sid").RegisterRoutes(app)

	// When
	resp := taskHandlerRequestWithCookie(t, app, http.MethodGet,
		"/tasks/id/"+taskID.String()+"?tournamentId="+tournamentID.String()+"&userId="+otherUser.String(), "", "sid="+actor.SessionToken)
	defer resp.Body.Close()
	var body struct {
		Task Challenge `json:"task"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}

	// Then
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	history := body.Task.SubmissionHistory
	if len(history) != 1 || history[0].ID != acceptedID.String() || history[0].Verdict == nil || *history[0].Verdict != "accepted" {
		t.Fatalf("scoped history lost the accepted verdict or leaked other attempts: %#v", history)
	}
	if history[0].UserID != userID.String() || history[0].TaskID != taskID.String() || history[0].TournamentID == nil || *history[0].TournamentID != tournamentID.String() {
		t.Fatalf("incorrect submission scope: %#v", history[0])
	}

	for _, path := range []string{"/tasks/id/" + taskID.String(), "/tasks/" + slug} {
		// When
		practice := taskHandlerRequestWithCookie(t, app, http.MethodGet, path, "", "sid="+actor.SessionToken)
		if err := json.NewDecoder(practice.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		practice.Body.Close()

		// Then
		if practice.StatusCode != http.StatusOK || len(body.Task.SubmissionHistory) != 100 {
			t.Fatalf("unscoped history changed for %s: status=%d, entries=%d", path, practice.StatusCode, len(body.Task.SubmissionHistory))
		}
		for _, item := range body.Task.SubmissionHistory {
			if item.ID == acceptedID.String() || item.UserID != userID.String() || item.TaskID != taskID.String() {
				t.Fatalf("unscoped history limit or ownership changed: %#v", item)
			}
		}
	}

	// When
	_, err = db.Exec(ctx, `
		insert into submissions (id,task_id,user_id,tournament_id,language,language_version,source_code,status,created_at)
		select gen_random_uuid(),$1,$2,$3,'go','1.24','own newer attempt','queued',now()+n*interval '1 second'
		from generate_series(1,101) n
	`, taskID, userID, tournamentID)
	if err != nil {
		t.Fatal(err)
	}
	history, err = NewRepository(db).ListUserContestTaskSubmissions(ctx, taskID.String(), userID.String(), tournamentID.String())

	// Then
	if err != nil || len(history) != 100 {
		t.Fatalf("contest history must retain its cap: entries=%d, error=%v", len(history), err)
	}
}
