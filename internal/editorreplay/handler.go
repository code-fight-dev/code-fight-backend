package editorreplay

import (
	"errors"
	"strconv"

	"code-fight-backend/internal/managementhttp"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func RegisterMatchRoutes(router fiber.Router, store *Store) {
	base := "/:id/replay"
	router.Post(base+"/session", handle(store, "open", true))
	router.Post(base+"/events", handle(store, "events", true))
	router.Post(base+"/snapshots", handle(store, "snapshot", true))
	router.Get(base+"/tracks", handle(store, "tracks", true))
	router.Get(base+"/tracks/:userId", handle(store, "read", true))
}
func RegisterContestRoutes(router fiber.Router, store *Store) {
	base := "/:tournamentId/problems/:taskId/replay"
	router.Post(base+"/session", handle(store, "open", false))
	router.Post(base+"/events", handle(store, "events", false))
	router.Post(base+"/snapshots", handle(store, "snapshot", false))
	router.Get(base, handle(store, "read", false))
}
func handle(store *Store, action string, match bool) fiber.Handler {
	return func(c *fiber.Ctx) error {
		c.Set("Cache-Control", "private, no-store")
		managementhttp.RequestID(c)
		actor, err := managementhttp.ActorID(c)
		if err != nil {
			return err
		}
		// A tab can outlive the session that owns its local editor queue.
		// Check before opening a track or forwarding to legacy Arena ingestion.
		if c.Context().QueryArgs().Has("expectedOwnerId") && c.Query("expectedOwnerId") != actor.String() {
			return fiber.ErrForbidden
		}
		scope := Scope{UserID: actor}
		if match {
			scope.MatchID, err = uuid.Parse(c.Params("id"))
		} else {
			scope.TournamentID, err = uuid.Parse(c.Params("tournamentId"))
			if err == nil {
				scope.TaskID, err = uuid.Parse(c.Params("taskId"))
			}
		}
		if err != nil {
			return invalid("invalid replay scope")
		}
		if action == "read" {
			value := c.Params("userId", c.Query("userId", actor.String()))
			scope.UserID, err = uuid.Parse(value)
			if err != nil {
				return invalid("invalid replay player")
			}
		}
		switch action {
		case "open":
			var initial initialState
			if err = c.BodyParser(&initial); err != nil {
				return invalid("invalid initial state")
			}
			result, err := store.Open(c.UserContext(), scope, initial)
			if err != nil {
				return err
			}
			return c.JSON(result)
		case "events", "snapshot":
			// Existing Arena clients retain their original ingestion and replay format.
			if match {
				var exists bool
				err = store.db.QueryRow(c.UserContext(), `select exists(select 1 from editor_replay_tracks where identity=$1)`, scope.identity()).Scan(&exists)
				if err != nil {
					return err
				}
				if !exists {
					return c.Next()
				}
			}
			if action == "events" {
				var body struct {
					Events []Event `json:"events"`
				}
				if err = c.BodyParser(&body); err != nil {
					return invalid("invalid events")
				}
				result, err := store.Events(c.UserContext(), scope, body.Events)
				if err != nil {
					return err
				}
				return c.Status(202).JSON(fiber.Map{"last_seq": result.LastSeq, "expected_seq": result.LastSeq + 1})
			}
			var snapshot Snapshot
			if err = c.BodyParser(&snapshot); err != nil {
				return invalid("invalid snapshot")
			}
			if err = store.Snapshot(c.UserContext(), scope, snapshot); err != nil {
				return err
			}
			return c.Status(202).JSON(fiber.Map{"inserted": true})
		case "tracks":
			result, err := store.Tracks(c.UserContext(), scope, actor)
			if err != nil {
				return err
			}
			return c.JSON(fiber.Map{"items": result})
		case "read":
			cursor, err := strconv.ParseInt(c.Query("cursor", "0"), 10, 64)
			if err != nil || cursor < 0 {
				return invalid("invalid replay cursor")
			}
			result, err := store.Read(c.UserContext(), scope, actor, cursor)
			if errors.Is(err, pgx.ErrNoRows) {
				return fiber.ErrNotFound
			}
			if err != nil {
				return err
			}
			return c.JSON(result)
		}
		return fiber.ErrNotFound
	}
}
