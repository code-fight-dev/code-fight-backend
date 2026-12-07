package submissions

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"code-fight-backend/internal/editorreplay"
	"code-fight-backend/internal/testsupport"
	"code-fight-backend/internal/tournament"
	"github.com/google/uuid"
)

func TestReplayExecutionBindingSurvivesLostResponse(t *testing.T) {
	// Given
	db, ctx := testsupport.RequirePostgres(t)
	user := createSubmissionTestUser(t, db, ctx)
	outsider := createSubmissionTestUser(t, db, ctx)
	if _, err := db.Exec(ctx, "update users set role='organizer' where id=$1", user); err != nil {
		t.Fatal(err)
	}
	tournaments := tournament.NewService(db)
	draft, err := tournaments.CreateDraft(ctx, user, tournament.CreateInput{Slug: "replay-atomic-" + uuid.NewString(), Title: "Replay atomic binding"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(ctx, "delete from tournaments where id=$1", draft.ID) })
	start, end := time.Now().Add(time.Minute), time.Now().Add(time.Hour)
	err = tournaments.Transition(ctx, user, draft.ID, tournament.TransitionInput{
		Status: "published", Format: "shared_problem_set", ExpectedConfigVersion: 1, TaskSlugs: []string{"mirror-log", "signal-stabilizer"},
		Schedule: tournament.Schedule{RegistrationClosesAt: &start, StartsAt: &start, EndsAt: &end},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err = tournaments.Join(ctx, user, draft.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, "update tournaments set status='running',registration_closes_at=now()-interval '1 minute',starts_at=now()-interval '1 minute' where id=$1", draft.ID); err != nil {
		t.Fatal(err)
	}
	var task uuid.UUID
	if err = db.QueryRow(ctx, "select id from tasks where slug='mirror-log'").Scan(&task); err != nil {
		t.Fatal(err)
	}
	track := uuid.New()
	_, err = db.Exec(ctx, `insert into editor_replay_tracks(id,identity,tournament_id,task_id,user_id,language,source_code)
        values($1,$2,$3,$4,$5,'javascript','initial')`, track, "contest:"+draft.ID.String()+":"+task.String()+":"+user.String(), draft.ID, task, user)
	if err != nil {
		t.Fatal(err)
	}
	repo := NewPGRepository(db)
	actionRun := &editorreplay.Action{ID: uuid.New(), TMs: 0, TournamentID: draft.ID}
	run := &CodeRun{ID: uuid.NewString(), TaskID: task.String(), UserID: user.String(), Language: "javascript", LanguageVersion: "node24", SourceCode: "run source", Status: StatusQueued, Replay: actionRun, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	actionSubmit := &editorreplay.Action{ID: uuid.New(), TMs: 0, TournamentID: draft.ID}
	tournamentID := draft.ID.String()
	sub := &Submission{ID: uuid.NewString(), TournamentID: &tournamentID, TaskID: task.String(), UserID: user.String(), Language: "javascript", LanguageVersion: "node24", SourceCode: "submit source", Status: StatusQueued, Replay: actionSubmit, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	t.Cleanup(func() {
		_, _ = db.Exec(ctx, "delete from code_runs where id=$1", run.ID)
		_, _ = db.Exec(ctx, "delete from submissions where id=$1", sub.ID)
	})
	// When
	// No browser callback or capture batch is delivered after Judge admission.
	if err = repo.createCodeRun(ctx, run, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err = repo.createSubmission(ctx, sub, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	// Then
	var count int
	err = db.QueryRow(ctx, `select count(*) from editor_replay_actions a join judge_dispatch d on d.id=a.execution_id where a.track_id=$1`, track).Scan(&count)
	if err != nil || count != 2 {
		t.Fatalf("atomic bindings=%d, %v", count, err)
	}
	// When
	var duplicatePersisted bool
	duplicate := *run
	duplicate.ID = uuid.NewString()
	err = repo.createCodeRun(ctx, &duplicate, []byte(`{}`))
	// Then
	if err != nil {
		t.Fatalf("replay conflict rejected a valid run: %v", err)
	}
	if err = db.QueryRow(ctx, "select exists(select 1 from judge_dispatch where code_run_id=$1)", duplicate.ID).Scan(&duplicatePersisted); err != nil || !duplicatePersisted {
		t.Fatalf("conflicting replay lost Judge dispatch: %v", err)
	}
	var unchanged bool
	if err = db.QueryRow(ctx, "select execution_id=$2 from editor_replay_actions where track_id=$1 and action_id=$3", track, run.ID, actionRun.ID).Scan(&unchanged); err != nil || !unchanged {
		t.Fatal("replay conflict changed the existing binding")
	}
	if _, err = db.Exec(ctx, "update code_runs set status='failed' where id=$1", duplicate.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(ctx, "delete from code_runs where id=$1", duplicate.ID) })

	for _, failure := range []string{"replay SQL error", "capture deadline", "Judge dispatch error"} {
		t.Run(failure, func(t *testing.T) {
			// Given
			candidate := *sub
			candidate.ID = uuid.NewString()
			candidate.Replay = &editorreplay.Action{ID: uuid.New(), TournamentID: draft.ID}
			name := "replay_fault_" + strings.ReplaceAll(uuid.NewString(), "-", "")
			table, body := "editor_replay_actions", "if new.action_id = '"+candidate.Replay.ID.String()+"'::uuid then raise exception 'test replay failure'; end if;"
			if failure == "capture deadline" {
				table = "submissions"
				body = "if new.id = '" + candidate.ID + "'::uuid then update tournaments set ends_at=clock_timestamp()+interval '50 milliseconds' where id=new.tournament_id; perform pg_sleep(0.25); end if;"
			} else if failure == "Judge dispatch error" {
				table = "judge_dispatch"
				body = "if new.id = '" + candidate.ID + "'::uuid then raise exception 'test dispatch failure'; end if;"
			}
			_, err := db.Exec(ctx, "create function "+name+"() returns trigger language plpgsql as $$ begin "+body+" return new; end $$; create trigger "+name+" before insert on "+table+" for each row execute function "+name+"()")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = db.Exec(ctx, "drop trigger if exists "+name+" on "+table+"; drop function if exists "+name+"()")
				_, _ = db.Exec(ctx, "delete from submissions where id=$1", candidate.ID)
				_, _ = db.Exec(ctx, "update tournaments set ends_at=now()+interval '1 hour' where id=$1", draft.ID)
			})
			// When
			createErr := repo.createSubmission(ctx, &candidate, []byte(`{}`))
			// Then
			var admitted, dispatched, bound bool
			err = db.QueryRow(ctx, `select exists(select 1 from submissions where id=$1),
                exists(select 1 from judge_dispatch where submission_id=$1),
                exists(select 1 from editor_replay_actions where execution_id=$1)`, candidate.ID).Scan(&admitted, &dispatched, &bound)
			if err != nil {
				t.Fatal(err)
			}
			if failure == "Judge dispatch error" {
				if createErr == nil || admitted || dispatched || bound {
					t.Fatalf("dispatch failure was not atomic: err=%v admitted=%v dispatched=%v bound=%v", createErr, admitted, dispatched, bound)
				}
			} else {
				if createErr != nil || !admitted || !dispatched || bound {
					t.Fatalf("replay failure rejected an admitted solution: err=%v admitted=%v dispatched=%v bound=%v", createErr, admitted, dispatched, bound)
				}
				if failure == "capture deadline" {
					var inWindow bool
					err = db.QueryRow(ctx, `select s.created_at < t.ends_at from submissions s join tournaments t on t.id=s.tournament_id where s.id=$1`, candidate.ID).Scan(&inWindow)
					if err != nil || !inWindow {
						t.Fatalf("submission was not originally admitted before the deadline: %v", err)
					}
				}
			}
		})
	}

	// When
	for _, table := range []string{"code_runs", "submissions"} {
		id := run.ID
		if table == "submissions" {
			id = sub.ID
		}
		if _, err = db.Exec(ctx, "update "+table+" set status='finished',verdict='accepted' where id=$1", id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.Exec(ctx, "update tournaments set status='completed',completed_at=now() where id=$1", draft.ID); err != nil {
		t.Fatal(err)
	}
	page, err := editorreplay.NewStore(db).Read(ctx, editorreplay.Scope{TournamentID: draft.ID, TaskID: task, UserID: user}, user, 0)
	// Then
	if err != nil || len(page.Timeline.Events) != 4 {
		t.Fatalf("recovered activity: %+v, %v", page.Timeline.Events, err)
	}
	for i, event := range page.Timeline.Events {
		var payload map[string]string
		_ = json.Unmarshal(event.Payload, &payload)
		if payload["execution_id"] != run.ID && payload["execution_id"] != sub.ID {
			t.Fatalf("lost binding: %+v", event)
		}
		if i%2 == 1 && event.Type != "verdict" {
			t.Fatalf("lost verdict: %+v", event)
		}
	}
	// When
	denied := *run
	denied.ID, denied.UserID = uuid.NewString(), outsider.String()
	denied.Replay = &editorreplay.Action{ID: uuid.New(), TournamentID: draft.ID}
	err = repo.createCodeRun(ctx, &denied, []byte(`{}`))
	// Then
	if err != nil {
		t.Fatalf("denied replay rejected a valid practice run: %v", err)
	}
	var persisted, linked bool
	if err = db.QueryRow(ctx, "select exists(select 1 from judge_dispatch where code_run_id=$1), exists(select 1 from editor_replay_actions where execution_id=$1)", denied.ID).Scan(&persisted, &linked); err != nil || !persisted || linked {
		t.Fatalf("denied replay: dispatch=%v linked=%v err=%v", persisted, linked, err)
	}
	t.Cleanup(func() { _, _ = db.Exec(ctx, "delete from code_runs where id=$1", denied.ID) })
}
