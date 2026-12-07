package tournament

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"code-fight-backend/internal/access"
	"code-fight-backend/internal/matches"
	"code-fight-backend/internal/submissions"
	"code-fight-backend/internal/testsupport"

	"github.com/google/uuid"
)

func TestBracketSchedulingClosesDuringJudgeSettlement(t *testing.T) {
	for _, slotStatus := range []string{"ready", "replay_required"} {
		t.Run(slotStatus, func(t *testing.T) {
			// Given
			db, ctx := testsupport.RequirePostgres(t)
			service := NewService(db)
			owner := createTournamentPlayer(t, db, ctx, access.Organizer)
			draft, err := service.CreateDraft(ctx, owner, CreateInput{
				Slug: "scheduling-" + uuid.NewString(), Title: "Scheduling window",
			}, "scheduling-test")
			if err != nil {
				t.Fatal(err)
			}
			var matchIDs []uuid.UUID
			defer func() {
				for _, id := range matchIDs {
					_, _ = db.Exec(ctx, "delete from submissions where match_id=$1", id)
				}
				if _, err := db.Exec(ctx, "delete from tournaments where id=$1", draft.ID); err != nil {
					t.Error(err)
				}
				for _, id := range matchIDs {
					_, _ = db.Exec(ctx, "delete from matches where id=$1", id)
				}
			}()
			start := time.Now().Add(time.Hour)
			end := start.Add(time.Hour)
			if err := service.Transition(ctx, owner, draft.ID, TransitionInput{
				Status: "published", Format: singleElimination, TaskSlug: "mirror-log", ExpectedConfigVersion: 1,
				Schedule: Schedule{RegistrationClosesAt: &start, StartsAt: &start, EndsAt: &end},
			}, "scheduling-test"); err != nil {
				t.Fatal(err)
			}
			for range 4 {
				if err := service.Join(ctx, createTournamentPlayer(t, db, ctx, access.User), draft.ID); err != nil {
					t.Fatal(err)
				}
			}
			published, err := service.Board(ctx, draft.ID)
			if err != nil || published.Bracket == nil || published.Bracket.SchedulingOpen || len(published.Bracket.Slots) != 0 {
				t.Fatalf("scheduling opened before the draw: %+v, %v", published, err)
			}
			if _, err := db.Exec(ctx, `update tournaments set registration_closes_at=now()-interval '20 seconds',
				starts_at=now()-interval '10 seconds' where id=$1`, draft.ID); err != nil {
				t.Fatal(err)
			}
			if advanced, err := service.advanceSchedule(ctx); !advanced || err != nil {
				t.Fatalf("start tournament: %v, %v", advanced, err)
			}
			board, err := service.Board(ctx, draft.ID)
			if err != nil || board.Bracket == nil || len(board.Fixtures) != 2 {
				t.Fatalf("draw: %+v, %v", board, err)
			}
			pendingFixture, idleFixture := board.Fixtures[0].ID, board.Fixtures[1].ID
			matchID, err := service.ScheduleFixture(ctx, owner, draft.ID, pendingFixture, "scheduling-test")
			if err != nil {
				t.Fatal(err)
			}
			matchIDs = append(matchIDs, matchID)
			matchRepo := matches.NewRepository(db)
			match, err := matchRepo.GetMatch(ctx, matchID)
			if err != nil {
				t.Fatal(err)
			}
			for _, player := range []uuid.UUID{match.Player1ID, match.Player2ID} {
				if _, err := matchRepo.StartMatch(ctx, matchID, player, time.Minute); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			matchIDString := matchID.String()
			pending := &submissions.Submission{
				ID: uuid.NewString(), MatchID: &matchIDString, TaskID: board.Tournament.TaskID.String(),
				UserID: match.Player1ID.String(), Status: submissions.StatusQueued,
				Language: "go", LanguageVersion: "1.24", SourceCode: "package main", CreatedAt: now, UpdatedAt: now,
			}
			if err := submissions.NewPGRepository(db).Create(ctx, pending); err != nil {
				t.Fatal(err)
			}
			if slotStatus == "replay_required" {
				replayMatch, err := service.ScheduleFixture(ctx, owner, draft.ID, idleFixture, "scheduling-test")
				if err != nil {
					t.Fatal(err)
				}
				matchIDs = append(matchIDs, replayMatch)
				if err := matchRepo.CancelMatch(ctx, replayMatch); err != nil {
					t.Fatal(err)
				}
			}

			// When
			before, err := service.Board(ctx, draft.ID)

			// Then
			if err != nil || before.Bracket == nil || !before.Bracket.SchedulingOpen {
				t.Fatalf("scheduling unavailable before the deadline: %+v, %v", before, err)
			}
			assertSchedulingSlot(t, before, idleFixture, slotStatus)

			// When
			var cutoff time.Time
			if err := db.QueryRow(ctx, `update tournaments set ends_at=clock_timestamp()-interval '1 second'
				where id=$1 returning ends_at`, draft.ID).Scan(&cutoff); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(ctx, "update submissions set created_at=$2 where id=$1", pending.ID, cutoff.Add(-time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			advanced, err := service.advanceSchedule(ctx)

			// Then
			if advanced || err != nil {
				t.Fatalf("Judge settlement must defer completion: %v, %v", advanced, err)
			}

			// When
			after, err := service.Board(ctx, draft.ID)

			// Then
			if err != nil || after.Tournament.Status != "running" || after.Bracket == nil || after.Bracket.SchedulingOpen {
				t.Fatalf("scheduling stayed open during settlement: %+v, %v", after, err)
			}
			assertSchedulingSlot(t, after, idleFixture, slotStatus)
			encoded, err := json.Marshal(after.Bracket)
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]any
			if err := json.Unmarshal(encoded, &payload); err != nil || payload["schedulingOpen"] != false {
				t.Fatalf("closed window missing from the response: %s, %v", encoded, err)
			}

			// When
			_, err = service.ScheduleFixture(ctx, owner, draft.ID, idleFixture, "scheduling-test")

			// Then
			if !errors.Is(err, access.ErrConflict) {
				t.Fatalf("post-deadline scheduling: %v, want conflict", err)
			}
		})
	}
}

func assertSchedulingSlot(t *testing.T, board Board, fixtureID uuid.UUID, status string) {
	t.Helper()
	for _, slot := range board.Bracket.Slots {
		if slot.FixtureID != nil && *slot.FixtureID == fixtureID {
			if slot.Status != status {
				t.Fatalf("fixture %s has slot status %s, want %s", fixtureID, slot.Status, status)
			}
			return
		}
	}
	t.Fatalf("fixture %s missing from bracket", fixtureID)
}
