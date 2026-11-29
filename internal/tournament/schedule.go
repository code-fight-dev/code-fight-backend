package tournament

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"code-fight-backend/internal/access"
	"code-fight-backend/internal/audit"
	"code-fight-backend/internal/managementtx"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Schedule struct {
	RegistrationClosesAt *time.Time `json:"registrationClosesAt"`
	StartsAt             *time.Time `json:"startsAt"`
	EndsAt               *time.Time `json:"endsAt"`
}

func (s Schedule) empty() bool {
	return s.RegistrationClosesAt == nil && s.StartsAt == nil && s.EndsAt == nil
}

func (s Schedule) validate() error {
	if s.empty() {
		return nil
	}
	if s.RegistrationClosesAt == nil || s.StartsAt == nil || s.EndsAt == nil ||
		s.RegistrationClosesAt.After(*s.StartsAt) || !s.StartsAt.Before(*s.EndsAt) {
		return access.ErrInvalidInput
	}
	return nil
}

func (s Schedule) utc() Schedule {
	return Schedule{utcTime(s.RegistrationClosesAt), utcTime(s.StartsAt), utcTime(s.EndsAt)}
}

func utcTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	normalized := value.UTC()
	return &normalized
}

func createFixtures(ctx context.Context, tx pgx.Tx, id uuid.UUID) (bool, error) {
	result, err := tx.Exec(ctx, `insert into tournament_fixtures (tournament_id,player1_id,player2_id)
		select $1,p1.user_id,p2.user_id from tournament_participants p1
		join tournament_participants p2 on p2.tournament_id=p1.tournament_id and p1.user_id<p2.user_id
		where p1.tournament_id=$1`, id)
	return result.RowsAffected() > 0, err
}

func updateStatus(ctx context.Context, tx pgx.Tx, id uuid.UUID, status string) error {
	_, err := tx.Exec(ctx, `update tournaments set status=$2, config_version=config_version+1,
		completed_at=case when $2='completed' then clock_timestamp() else completed_at end,
		updated_at=clock_timestamp() where id=$1`, id, status)
	if err != nil || status != "completed" {
		return err
	}
	return applyContestRating(ctx, tx, id)
}

func (s *Service) RunSchedule(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		for range 20 {
			advanced, err := s.advanceSchedule(ctx)
			if err != nil && ctx.Err() == nil {
				logger.Warn("scheduled tournament transition failed", "error", err)
			}
			if !advanced || err != nil {
				break
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

func (s *Service) advanceSchedule(ctx context.Context) (bool, error) {
	ctx, tx, cleanup, err := managementtx.Begin(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer cleanup()

	var id uuid.UUID
	var previous, format string
	var deadlinePassed bool
	err = tx.QueryRow(ctx, `select t.id,t.status,t.format,t.ends_at <= clock_timestamp()
		from tournaments t
		where t.starts_at is not null and (
			(t.status='published' and t.starts_at <= clock_timestamp())
			or (t.status='running' and case when t.format='shared_problem_set' then
				t.ends_at <= clock_timestamp() and (
					tournament_judge_result_deadline(t.id, null) <= clock_timestamp()
					or not `+sharedContestHasPendingSubmissions+`
				)
			when t.format='single_elimination' then
				`+duelTournamentCanSettle+`
				or (t.ends_at > clock_timestamp() and `+bracketHasDecisiveMatch+`)
			else
				`+duelTournamentCanSettle+`
				or not `+tournamentHasUnfinishedFixtures+`
			end)
		) order by t.starts_at,t.id limit 1 for update of t skip locked`).Scan(&id, &previous, &format, &deadlinePassed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	next := "completed"
	reason := "all_fixtures_finished"
	if format == sharedProblemSet {
		next, reason, err = advanceSharedContest(ctx, tx, id, previous, deadlinePassed)
		if err != nil || next == "" {
			return false, err
		}
	} else if format == singleElimination && previous == "running" && !deadlinePassed {
		changed, champion, err := applyBracketWinners(ctx, tx, id)
		if err != nil || !changed {
			return false, err
		}
		if !champion {
			if err := createBracketFixtures(ctx, tx, id); err != nil {
				return false, err
			}
			return true, tx.Commit(ctx)
		}
		reason = "final_decided"
	} else if deadlinePassed {
		reason = "deadline_passed"
		// Match submission admission takes the same row lock. Recheck after
		// waiting for any submission that was committing as the deadline passed.
		if _, err := tx.Exec(ctx, `select m.id from tournament_fixtures f join matches m on m.id=f.match_id
			where f.tournament_id=$1 and m.status in ('pending','running') order by m.id for update of m`, id); err != nil {
			return false, err
		}
		expired, err := expireMissingJudgeResults(ctx, tx, id)
		if err != nil {
			return false, err
		}
		var pending bool
		if err := tx.QueryRow(ctx, `select `+tournamentHasPendingSubmissions+` from tournaments t where t.id=$1`, id).Scan(&pending); err != nil {
			return false, err
		}
		if pending {
			if expired {
				return true, tx.Commit(ctx)
			}
			return false, nil
		}
		if _, err := tx.Exec(ctx, `update matches m set status='cancelled', result_type='cancelled',
			winning_reason='cancelled', judge_status='failed', finished_at=clock_timestamp(), updated_at=clock_timestamp()
			from tournament_fixtures f where f.match_id=m.id and f.tournament_id=$1
			and m.status in ('pending','running')`, id); err != nil {
			return false, err
		}
		if format == singleElimination {
			if _, _, err := applyBracketWinners(ctx, tx, id); err != nil {
				return false, err
			}
		}
	} else if previous == "published" {
		createPairs := createFixtures
		if format == singleElimination {
			createPairs = createBracket
		}
		created, err := createPairs(ctx, tx, id)
		if err != nil {
			return false, err
		}
		reason = "insufficient_participants"
		if created {
			next = "running"
			reason = "scheduled_start"
		}
	} else {
		// A concurrent start can commit between candidate selection and
		// acquiring the tournament row. Recheck its fixtures after the lock.
		var unfinished bool
		if err := tx.QueryRow(ctx, `select `+tournamentHasUnfinishedFixtures+` from tournaments t where t.id=$1`, id).Scan(&unfinished); err != nil {
			return false, err
		}
		if unfinished {
			return false, nil
		}
	}
	if err := updateStatus(ctx, tx, id, next); err != nil {
		return false, err
	}
	if err := audit.Append(ctx, tx, audit.Event{
		Action: "tournament." + next, EntityType: "tournament", EntityID: id,
		TournamentID: &id, RequestID: uuid.NewString(),
		Metadata: map[string]any{"previousStatus": previous, "status": next, "reason": reason},
	}); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

const tournamentHasPendingSubmissions = `exists (
	select 1 from tournament_fixtures f join matches m on m.id=f.match_id
	where f.tournament_id=t.id and m.status='running'
	and tournament_match_waits_for_judge(m.id, least(m.expires_at, t.ends_at))
)`

const tournamentHasUnfinishedFixtures = `exists (
	select 1 from tournament_fixtures f left join matches m on m.id=f.match_id
	where f.tournament_id=t.id and m.status is distinct from 'finished'
)`

const sharedContestHasPendingSubmissions = `exists (
	select 1 from submissions s where s.tournament_id=t.id
	and s.status in ('queued', 'sent_to_judge', 'running')
)`

const pendingJudgeResult = `s.status in ('queued', 'sent_to_judge', 'running')`

const eligibleFixtureSubmission = `exists (
	select 1 from tournament_fixtures f join matches m on m.id=f.match_id
	where f.tournament_id=t.id and m.id=s.match_id and m.status='running'
	and s.created_at < least(m.expires_at, t.ends_at)
)`

const duelTournamentCanSettle = `(t.ends_at <= clock_timestamp() and (
	not ` + tournamentHasPendingSubmissions + `
	or (tournament_judge_result_deadline(t.id, null) <= clock_timestamp() and exists (
		select 1 from submissions s where ` + pendingJudgeResult + ` and ` + eligibleFixtureSubmission + `
	))
))`

func expireMissingJudgeResults(ctx context.Context, tx pgx.Tx, id uuid.UUID) (bool, error) {
	expired, err := tx.Exec(ctx, `update submissions s
		set status='failed', judge_status='failed', verdict='system_error',
			error_message='Judge did not return a result within 30 minutes of the tournament deadline.',
			judge_result_timed_out_at=statement_timestamp(), finished_at=statement_timestamp(), updated_at=statement_timestamp()
		from tournaments t
		where t.id=$1 and tournament_judge_result_deadline(t.id, null) <= statement_timestamp()
		and `+pendingJudgeResult+` and (s.tournament_id=t.id or `+eligibleFixtureSubmission+`)`, id)
	if err != nil || expired.RowsAffected() == 0 {
		return false, err
	}
	err = audit.Append(ctx, tx, audit.Event{
		Action: "tournament.judge_results_timed_out", EntityType: "tournament", EntityID: id,
		TournamentID: &id, RequestID: uuid.NewString(),
		Metadata: map[string]any{"submissionCount": expired.RowsAffected()},
	})
	return true, err
}

func advanceSharedContest(ctx context.Context, tx pgx.Tx, id uuid.UUID, previous string, deadlinePassed bool) (string, string, error) {
	if !deadlinePassed {
		return "running", "scheduled_start", nil
	}
	// Submission admission holds a shared tournament lock through the
	// submission and dispatch insert. Recheck with a fresh snapshot.
	if _, err := expireMissingJudgeResults(ctx, tx, id); err != nil {
		return "", "", err
	}
	var pending bool
	if err := tx.QueryRow(ctx, `select `+sharedContestHasPendingSubmissions+`
		from tournaments t where t.id=$1`, id).Scan(&pending); err != nil {
		return "", "", err
	}
	if pending {
		if previous == "published" {
			return "running", "scheduled_start", nil
		}
		return "", "", nil
	}
	return "completed", "deadline_passed", snapshotProblemStandings(ctx, tx, id)
}
