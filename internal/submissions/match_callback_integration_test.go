package submissions

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"code-fight-backend/internal/database"
	"code-fight-backend/internal/judge"
	"code-fight-backend/internal/matches"
	"code-fight-backend/internal/testsupport"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPGJudgeCallbackAppliesMatchProgressOnce(t *testing.T) {
	for _, scenario := range []string{"sequential deliveries", "concurrent deliveries", "finalization retry", "legacy applied", "legacy unapplied", "legacy cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			legacy := strings.HasPrefix(scenario, "legacy ")
			openDB := testsupport.RequirePostgres
			if legacy {
				openDB = openLegacyMatchDatabase
			}
			db, ctx := openDB(t)
			repo := NewPGRepository(db)
			matchRepo := matches.NewRepository(db)
			player1 := createSubmissionTestUser(t, db, ctx)
			player2 := createSubmissionTestUser(t, db, ctx)
			taskID, sampleID, _ := createSubmissionTestTask(t, db, ctx)
			matchID := uuid.New()
			if _, err := matchRepo.CreateMatch(ctx, matches.Match{
				ID: matchID, Player1ID: player1, Player2ID: player2, TaskID: &taskID,
				TaskMode: matches.TaskModeNormal, RatingMode: "global",
				Status: matches.MatchStatusPending, JudgeStatus: matches.JudgeStatusNotStarted,
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = db.Exec(ctx, "delete from submissions where match_id = $1", matchID)
				_, _ = db.Exec(ctx, "delete from matches where id = $1", matchID)
			})
			for _, player := range []uuid.UUID{player1, player2} {
				if _, err := matchRepo.StartMatch(ctx, matchID, player, time.Minute); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			id, judgeID, matchIDString := uuid.NewString(), uuid.NewString(), matchID.String()
			if err := repo.Create(ctx, &Submission{
				ID: id, JudgeSubmissionID: &judgeID, MatchID: &matchIDString,
				TaskID: taskID.String(), UserID: player1.String(), Status: StatusSentToJudge,
				Language: "go", LanguageVersion: "1.24", SourceCode: "package main", CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			verdict := VerdictWrongAnswer
			if scenario == "finalization retry" {
				verdict = VerdictAccepted
			}
			payload := judge.CallbackPayload{
				SubmissionID: id, JudgeSubmissionID: judgeID, JudgeStatus: JudgeStatusFinished,
				Verdict: &verdict, StartedAt: &now, FinishedAt: &now, TotalTests: 1,
				Score: 1,
				Tests: []judge.CallbackTestResult{{TestCaseID: sampleID.String(), Status: verdict}},
			}
			interrupted := &interruptMatchFinalization{Repository: matchRepo}
			matchService := matches.NewService(interrupted, nil, NewMatchReader(repo))
			service := NewService(repo, nil, nil, nil, matchService, "", "", 0, nil)
			if legacy {
				savedVerdictOnly := NewService(repo, nil, nil, nil, nil, "", "", 0, nil)
				if err := savedVerdictOnly.HandleJudgeCallback(ctx, payload); err != nil {
					t.Fatal(err)
				}
				if err := repo.Create(ctx, &Submission{
					ID: uuid.NewString(), MatchID: &matchIDString, TaskID: taskID.String(),
					UserID: player1.String(), Status: StatusFailed, Language: "go",
					LanguageVersion: "1.24", SourceCode: "package main", CreatedAt: now, UpdatedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
				if scenario == "legacy applied" {
					_, err := db.Exec(ctx, "update matches set player1_attempts=1, player1_score=1 where id=$1", matchID)
					if err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "legacy cancelled" {
					if _, err := db.Exec(ctx, "update matches set status='cancelled' where id=$1", matchID); err != nil {
						t.Fatal(err)
					}
				}
				if err := database.Migrate(ctx, db); err != nil {
					t.Fatal(err)
				}
				if scenario == "legacy cancelled" {
					if err := service.HandleJudgeCallback(ctx, payload); err != nil {
						t.Fatal(err)
					}
					var applied bool
					if err := db.QueryRow(ctx, "select match_progress_applied_at is not null from submissions where id=$1", id).Scan(&applied); err != nil || applied {
						t.Fatalf("cancelled match result marked applied: %v, %v", applied, err)
					}
					return
				}
				reconciled, err := matchRepo.GetMatch(ctx, matchID)
				if err != nil || reconciled.Player1Attempts != 1 || reconciled.Player1Score != 1 {
					t.Fatalf("progress immediately after upgrade: %#v, %v", reconciled, err)
				}
			}
			switch scenario {
			case "concurrent deliveries":
				const deliveries = 8
				start := make(chan struct{})
				results := make(chan error, deliveries)
				for range deliveries {
					go func() {
						<-start
						results <- service.HandleJudgeCallback(ctx, payload)
					}()
				}
				close(start)
				for range deliveries {
					if err := <-results; err != nil {
						t.Errorf("concurrent callback: %v", err)
					}
				}
			case "finalization retry":
				interrupted.failure = errors.New("match finalization interrupted")
				if err := service.HandleJudgeCallback(ctx, payload); !errors.Is(err, interrupted.failure) {
					t.Fatalf("first callback returned %v", err)
				}
				interrupted.failure = nil
				pending, err := matchRepo.GetMatch(ctx, matchID)
				if err != nil || pending.Player1Attempts != 1 || pending.Status != matches.MatchStatusRunning {
					t.Fatalf("interrupted finalization persisted progress once: %#v, %v", pending, err)
				}
				if err := service.HandleJudgeCallback(ctx, payload); err != nil {
					t.Fatalf("retry finalization: %v", err)
				}
			default:
				for range 2 {
					if err := service.HandleJudgeCallback(ctx, payload); err != nil {
						t.Fatal(err)
					}
				}
			}
			wantStatus := matches.MatchStatusRunning
			if verdict == VerdictAccepted {
				wantStatus = matches.MatchStatusFinished
			}
			final, err := matchRepo.GetMatch(ctx, matchID)
			if err != nil || final.Player1Attempts != 1 || final.Player1Score != 1 || final.Player2Attempts != 0 || final.Status != wantStatus {
				t.Fatalf("match after callbacks: %#v, %v", final, err)
			}
		})
	}
}

func TestMatchProgressMigrationsExcludeRejectedDispatches(t *testing.T) {
	for _, scenario := range []string{"before migration 040", "after migration 040"} {
		t.Run(scenario, func(t *testing.T) {
			db, ctx := openLegacyMatchDatabase(t)
			forward := scenario == "after migration 040"
			if forward {
				if err := database.Migrate(ctx, db); err != nil {
					t.Fatal(err)
				}
			}
			repo := NewPGRepository(db)
			matchRepo := matches.NewRepository(db)
			player1 := createSubmissionTestUser(t, db, ctx)
			player2 := createSubmissionTestUser(t, db, ctx)
			taskID, _, _ := createSubmissionTestTask(t, db, ctx)
			matchID := uuid.New()
			if _, err := matchRepo.CreateMatch(ctx, matches.Match{
				ID: matchID, Player1ID: player1, Player2ID: player2, TaskID: &taskID,
				TaskMode: matches.TaskModeNormal, RatingMode: "global",
				Status: matches.MatchStatusPending, JudgeStatus: matches.JudgeStatusNotStarted,
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = db.Exec(ctx, "delete from submissions where match_id=$1", matchID)
				_, _ = db.Exec(ctx, "delete from matches where id=$1", matchID)
			})
			for _, player := range []uuid.UUID{player1, player2} {
				if _, err := matchRepo.StartMatch(ctx, matchID, player, time.Minute); err != nil {
					t.Fatal(err)
				}
			}
			service := NewService(repo, NewPGTaskRepository(db), matchRepo, nil, nil, "", "", 65536, nil)
			code := CreateSubmissionRequest{Language: "go", LanguageVersion: "1.24", SourceCode: "package main"}
			var rejectedIDs []string
			for _, player := range []uuid.UUID{player1, player1, player2} {
				rejected, err := service.CreateMatchSubmission(ctx, player, matchID, code)
				if err != nil {
					t.Fatal(err)
				}
				service.judgeClient = dispatchTestClient{submit: func(_ context.Context, request judge.SubmitRequest) (*judge.SubmitResponse, error) {
					if request.SubmissionID != rejected.ID || !request.DurableDispatch {
						t.Fatalf("unexpected durable dispatch: %s", request.SubmissionID)
					}
					return nil, &judge.SubmitHTTPError{Status: 400, Code: "validation_error"}
				}}
				if processed, err := service.dispatchNext(ctx, repo); !processed || !permanentJudgeRejection(err) {
					t.Fatalf("reject dispatch: %v, %v", processed, err)
				}
				rejectedIDs = append(rejectedIDs, rejected.ID)
			}
			executed, err := service.CreateMatchSubmission(ctx, player1, matchID, code)
			if err != nil {
				t.Fatal(err)
			}
			service.judgeClient = dispatchTestClient{submit: func(_ context.Context, request judge.SubmitRequest) (*judge.SubmitResponse, error) {
				return &judge.SubmitResponse{JudgeSubmissionID: request.SubmissionID, Status: JudgeStatusQueued}, nil
			}}
			if processed, err := service.dispatchNext(ctx, repo); !processed || err != nil {
				t.Fatalf("deliver valid dispatch: %v, %v", processed, err)
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			verdict := VerdictWrongAnswer
			result := judge.CallbackPayload{SubmissionID: executed.ID, JudgeSubmissionID: executed.ID,
				JudgeStatus: JudgeStatusFinished, Verdict: &verdict, StartedAt: &now, FinishedAt: &now, Score: 1}
			if err := service.HandleJudgeCallback(ctx, result); err != nil {
				t.Fatal(err)
			}
			if forward {
				// Reproduce the legacy counters and marker values written by 040.
				// Player 2 already had a higher legacy counter than 040's count.
				if _, err := db.Exec(ctx, `update matches set player1_attempts=3, player1_score=1,
					player2_attempts=4 where id=$1`, matchID); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(ctx, `update submissions set match_progress_applied_at=finished_at where match_id=$1`, matchID); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(ctx, `delete from schema_migrations where name='049_reconcile_rejected_match_submissions.sql'`); err != nil {
					t.Fatal(err)
				}
			}
			if err := database.Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			if err := database.Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			wantPlayer2 := 0
			if forward {
				wantPlayer2 = 4
			}
			match, err := matchRepo.GetMatch(ctx, matchID)
			if err != nil || match.Player1Attempts != 1 || match.Player1Score != 1 || match.Player2Attempts != wantPlayer2 {
				t.Fatalf("attempts and score after upgrade: player 1=%d score=%d, player 2=%d, error=%v",
					match.Player1Attempts, match.Player1Score, match.Player2Attempts, err)
			}
			for i, id := range append(rejectedIDs, executed.ID) {
				var applied bool
				if err := db.QueryRow(ctx, `select match_progress_applied_at is not null from submissions where id=$1`, id).Scan(&applied); err != nil || applied != (i == len(rejectedIDs)) {
					t.Fatalf("progress marker for submission %s: %v, %v", id, applied, err)
				}
			}
		})
	}
}

func openLegacyMatchDatabase(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	admin, ctx := testsupport.RequirePostgres(t)
	dbName := "legacy_match_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	identifier := pgx.Identifier{dbName}.Sanitize()
	if _, err := admin.Exec(ctx, "create database "+identifier); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "drop database "+identifier); err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgxpool.ParseConfig(testsupport.PostgresDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = dbName
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := database.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `
		alter table submissions drop column match_progress_applied_at;
		delete from schema_migrations where name = '040_match_submission_progress.sql';
	`); err != nil {
		t.Fatal(err)
	}
	return db, ctx
}

type interruptMatchFinalization struct {
	*matches.Repository
	failure error
}

func (r *interruptMatchFinalization) FinishMatch(ctx context.Context, input matches.FinishMatchInput) error {
	if r.failure != nil {
		return r.failure
	}
	return r.Repository.FinishMatch(ctx, input)
}
