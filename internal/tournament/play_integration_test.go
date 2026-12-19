package tournament

import (
	"context"
	"errors"
	"testing"
	"time"

	"code-fight-backend/internal/access"
	"code-fight-backend/internal/auth"
	"code-fight-backend/internal/leaderboard"
	"code-fight-backend/internal/matches"
	"code-fight-backend/internal/notifications"
	"code-fight-backend/internal/testsupport"
	"code-fight-backend/internal/users"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestTournamentRoundRobinLifecycle(t *testing.T) {
	db, ctx := testsupport.RequirePostgres(t)
	service := NewService(db)
	organizer := createTournamentPlayer(t, db, ctx, access.Organizer)
	otherOrganizer := createTournamentPlayer(t, db, ctx, access.Organizer)
	player1 := createTournamentPlayer(t, db, ctx, access.User)
	player2 := createTournamentPlayer(t, db, ctx, access.User)
	draft, err := service.CreateDraft(ctx, organizer, CreateInput{Slug: "cup-" + uuid.NewString(), Title: "Local cup"}, "round-robin-test")
	if err != nil {
		t.Fatal(err)
	}
	var matchID uuid.UUID
	t.Cleanup(func() {
		_, _ = db.Exec(ctx, "delete from tournaments where id=$1", draft.ID)
		_, _ = db.Exec(ctx, "delete from matches where id=$1", matchID)
	})
	if _, err := service.Board(ctx, draft.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("draft is publicly visible: %v", err)
	}

	publish := TransitionInput{Status: "published", TaskSlug: "signal-stabilizer", ExpectedConfigVersion: 1}
	if err := service.Transition(ctx, otherOrganizer, draft.ID, publish, "round-robin-test"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("another organizer can publish this tournament: %v", err)
	}
	if err := service.Transition(ctx, organizer, draft.ID, publish, "round-robin-test"); err != nil {
		t.Fatal(err)
	}
	start := TransitionInput{Status: "running", ExpectedConfigVersion: 2}
	if err := service.Transition(ctx, organizer, draft.ID, start, "round-robin-test"); !errors.Is(err, access.ErrConflict) {
		t.Fatalf("started without participants: %v", err)
	}
	for _, player := range []uuid.UUID{player1, player2, player1} {
		if err := service.Join(ctx, player, draft.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := service.Transition(ctx, organizer, draft.ID, start, "round-robin-test"); err != nil {
		t.Fatal(err)
	}
	if err := service.Join(ctx, organizer, draft.ID); !errors.Is(err, access.ErrConflict) {
		t.Fatalf("joined after registration closed: %v", err)
	}

	board, err := service.Board(ctx, draft.ID)
	if err != nil || len(board.Fixtures) != 1 || len(board.Standings) != 2 {
		t.Fatalf("running board: %#v, %v", board, err)
	}
	finalize := TransitionInput{Status: "completed", ExpectedConfigVersion: 3}
	if err := service.Transition(ctx, organizer, draft.ID, finalize, "round-robin-test"); !errors.Is(err, access.ErrConflict) {
		t.Fatalf("completed with unfinished fixtures: %v", err)
	}
	matchRepo := matches.NewRepository(db)
	for _, player := range []uuid.UUID{player1, player2} {
		if err := matchRepo.EnqueuePlayer(ctx, matches.JoinQueueInput{UserID: player}); err != nil {
			t.Fatal(err)
		}
	}
	matchID, err = service.ScheduleFixture(ctx, organizer, draft.ID, board.Fixtures[0].ID, "round-robin-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ScheduleFixture(ctx, organizer, draft.ID, board.Fixtures[0].ID, "round-robin-test"); !errors.Is(err, access.ErrConflict) {
		t.Fatalf("scheduled an already active pairing: %v", err)
	}
	inbox := notifications.NewStore(db)
	first, err := inbox.List(ctx, player1, nil)
	if err != nil || first.Unread != 2 || len(first.Items) != 2 || first.Items[0].DeadlineAt == nil ||
		first.Items[1].Kind != "tournament.started" ||
		first.Items[0].Href != "/arena/match/"+matchID.String() {
		t.Fatalf("first player inbox: %#v, %v", first, err)
	}
	pendingMatch, err := matchRepo.GetMatch(ctx, matchID)
	if err != nil || pendingMatch.ReadyDeadlineAt == nil || !pendingMatch.ReadyDeadlineAt.Equal(*first.Items[0].DeadlineAt) {
		t.Fatalf("tournament readiness deadline: %#v, %v", pendingMatch.ReadyDeadlineAt, err)
	}
	if err := inbox.MarkRead(ctx, player2, &first.Items[0].ID); err != nil {
		t.Fatal(err)
	}
	first, err = inbox.List(ctx, player1, nil)
	if err != nil || first.Unread != 2 {
		t.Fatalf("another player marked the notification read: %#v, %v", first, err)
	}
	second, err := inbox.List(ctx, player2, nil)
	if err != nil || second.Unread != 2 || len(second.Items) != 2 || second.Items[0].ID == first.Items[0].ID ||
		second.Items[0].DeadlineAt == nil || !second.Items[0].DeadlineAt.Equal(*first.Items[0].DeadlineAt) {
		t.Fatalf("second player inbox: %#v, %v", second, err)
	}
	if err := inbox.MarkRead(ctx, player1, &first.Items[0].ID); err != nil {
		t.Fatal(err)
	}
	first, err = inbox.List(ctx, player1, nil)
	if err != nil || first.Unread != 1 || len(first.Items) != 2 || first.Items[0].ReadAt == nil {
		t.Fatalf("read state was not saved: %#v, %v", first, err)
	}
	if err := inbox.MarkRead(ctx, player2, nil); err != nil {
		t.Fatal(err)
	}
	for _, player := range []uuid.UUID{player1, player2} {
		if queued, err := matchRepo.GetQueuedPlayer(ctx, player); err != nil || queued != nil {
			t.Fatalf("tournament player still in matchmaking: %v (%v)", queued, err)
		}
		if err := matchRepo.EnqueuePlayer(ctx, matches.JoinQueueInput{UserID: player}); !errors.Is(err, matches.ErrPlayerAlreadyInMatch) {
			t.Fatalf("tournament player allowed to rejoin queue: %v", err)
		}
	}
	challenger := createTournamentPlayer(t, db, ctx, access.User)
	overlap := matches.Match{
		ID: uuid.New(), Player1ID: challenger, Player2ID: player1, Status: matches.MatchStatusPending,
		RatingMode: "global", TaskMode: matches.TaskModeNormal, JudgeStatus: matches.JudgeStatusNotStarted,
	}
	if _, err := matchRepo.CreateMatch(ctx, overlap); !errors.Is(err, matches.ErrPlayerAlreadyInMatch) {
		t.Fatalf("regular match overlaps tournament match: %v", err)
	}
	if _, err := matchRepo.StartMatch(ctx, matchID, player1, time.Minute); err != nil {
		t.Fatal(err)
	}
	match, err := matchRepo.StartMatch(ctx, matchID, player2, time.Minute)
	if err != nil || match.IsRated {
		t.Fatalf("tournament match: %#v, %v", match, err)
	}
	if err := matchRepo.FinishMatch(ctx, matches.FinishMatchInput{
		MatchID: matchID, WinnerID: &match.Player1ID,
		ResultType: matches.MatchResultTypePlayer1Win, WinningReason: matches.WinningReasonAcceptedFaster,
	}); err != nil {
		t.Fatal(err)
	}
	ladder := leaderboard.NewRepository(db)
	standings := leaderboard.NewService(ladder)
	before, err := standings.GetPage(ctx, leaderboard.ContestMode, 10, 0, &match.Player1ID)
	if err != nil || before.ViewerRank != nil || before.Stats.RatedContests == nil {
		t.Fatalf("contest ladder before finalization: %+v, %v", before, err)
	}
	if err := service.Transition(ctx, organizer, draft.ID, finalize, "round-robin-test"); err != nil {
		t.Fatal(err)
	}
	board, err = service.Board(ctx, draft.ID)
	if err != nil || board.Tournament.Status != "completed" ||
		len(board.Standings) != 2 || board.Standings[0].UserID != match.Player1ID ||
		board.Standings[0].Points != 3 || board.Standings[1].Points != 0 {
		t.Fatalf("final board: %#v, %v", board, err)
	}
	for i, want := range []int{1016, 984} {
		standing := board.Standings[i]
		if standing.Rank != i+1 || standing.ContestRatingBefore == nil || *standing.ContestRatingBefore != 1000 ||
			standing.ContestRatingAfter == nil || *standing.ContestRatingAfter != want {
			t.Fatalf("rating for standing %d = %#v, want %d", i, standing, want)
		}
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := applyContestRating(ctx, tx, draft.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var rating int
	if err := db.QueryRow(ctx, `select rating from contest_ratings where user_id=$1`, match.Player1ID).Scan(&rating); err != nil || rating != 1016 {
		t.Fatalf("replayed event changed rating to %d: %v", rating, err)
	}
	profile, err := users.NewRepository(db).GetProfileByUsername(ctx, board.Standings[0].Username)
	if err != nil {
		t.Fatal(err)
	}
	contest := profile.Contest
	if contest == nil || contest.Rating != 1016 || contest.Played != 1 || contest.Wins != 1 ||
		contest.BestPlace == nil || *contest.BestPlace != 1 || len(contest.History) != 1 ||
		contest.History[0].Rating != 1016 || contest.History[0].Delta != 16 || contest.History[0].MatchesPlayed != 1 {
		t.Fatalf("unexpected contest profile: %+v", contest)
	}
	after, err := standings.GetPage(ctx, leaderboard.ContestMode, 10, 0, &match.Player1ID)
	if err != nil || after.Total != before.Total+2 || after.Stats.RankedPlayers != after.Total ||
		after.Stats.RatedContests == nil || *after.Stats.RatedContests != *before.Stats.RatedContests+1 ||
		after.ViewerRank == nil || after.ViewerRank.UserID != match.Player1ID || after.ViewerRank.Rating != 1016 {
		t.Fatalf("contest ladder after finalization: %+v, %v", after, err)
	}
	stats, err := ladder.GetStats(ctx, leaderboard.ContestMode)
	if err != nil || stats.RatedContests == nil || *stats.RatedContests < 1 || stats.RankedPlayers < 2 {
		t.Fatalf("unexpected contest stats: %+v %v", stats, err)
	}
	winner, err := ladder.GetViewerRank(ctx, leaderboard.ContestMode, match.Player1ID)
	if err != nil || winner == nil || winner.Rating != 1016 || winner.Wins != 1 || winner.RatedGames != 1 {
		t.Fatalf("unexpected contest leader: %+v %v", winner, err)
	}
	loser, err := ladder.GetViewerRank(ctx, leaderboard.ContestMode, match.Player2ID)
	if err != nil || loser == nil || loser.Rating != 984 || loser.Rank <= winner.Rank || loser.Wins != 0 {
		t.Fatalf("unexpected runner-up: %+v %v", loser, err)
	}
	if entry, err := ladder.GetViewerRank(ctx, leaderboard.ContestMode, organizer); err != nil || entry != nil {
		t.Fatalf("unrated organizer in contest standings: %+v %v", entry, err)
	}
	page, total, err := ladder.List(ctx, leaderboard.ContestMode, 1, winner.Rank-1)
	if err != nil || len(page) != 1 || total < 2 || page[0].UserID != winner.UserID {
		t.Fatalf("unexpected contest page: %+v %d %v", page, total, err)
	}
	empty, count, err := ladder.List(ctx, leaderboard.ContestMode, 1, total)
	if err != nil || len(empty) != 0 || count != total {
		t.Fatalf("unexpected empty contest page: %+v %d %v", empty, count, err)
	}

	var duelRatings int
	if err := db.QueryRow(ctx, `select count(*) from rating_history where match_id=$1`, match.ID).Scan(&duelRatings); err != nil || duelRatings != 0 {
		t.Fatalf("contest updated duel rating history: %d, %v", duelRatings, err)
	}
	participation, err := service.History(ctx, match.Player1ID, 10, "")
	if err != nil || len(participation.Items) != 1 || participation.Items[0].Points != 3 ||
		participation.Items[0].Wins != 1 || participation.Items[0].CompletedAt == nil {
		t.Fatalf("winner participation: %#v, %v", participation, err)
	}
	var history int
	if err := db.QueryRow(ctx, "select count(*) from rating_history where match_id=$1", matchID).Scan(&history); err != nil || history != 0 {
		t.Fatalf("tournament changed global rating: %d, %v", history, err)
	}
	finalInbox, err := inbox.List(ctx, match.Player1ID, nil)
	if err != nil || len(finalInbox.Items) != 4 ||
		finalInbox.Items[0].Kind != "tournament.completed" || finalInbox.Items[1].Kind != "match.finished" {
		t.Fatalf("winner inbox: %#v, %v", finalInbox, err)
	}
}

func createTournamentPlayer(t *testing.T, db *pgxpool.Pool, ctx context.Context, role access.Role) uuid.UUID {
	t.Helper()
	id := uuid.New()
	name := "cup_" + id.String()[:8]
	_, err := auth.NewRepository(db).CreateUser(ctx, auth.User{
		ID: id, Username: name, Email: name + "@example.com", DisplayName: name,
		PasswordHash: "test", AvatarSource: auth.AvatarSourceNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(ctx, "delete from users where id=$1", id) })
	if _, err := db.Exec(ctx, "update users set role=$2 where id=$1", id, role); err != nil {
		t.Fatal(err)
	}
	return id
}
