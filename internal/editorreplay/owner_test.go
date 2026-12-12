package editorreplay

import (
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func TestCaptureRejectsStaleOwnerBeforeStorage(t *testing.T) {
	active, previous := uuid.New(), uuid.New()
	app := fiber.New()
	app.Use(func(c *fiber.Ctx) error {
		c.Locals("user_id", active)
		return c.Next()
	})
	RegisterMatchRoutes(app.Group("/matches"), nil)
	RegisterContestRoutes(app.Group("/tournaments"), nil)
	for _, path := range []string{
		"/matches/" + uuid.NewString() + "/replay/",
		"/tournaments/" + uuid.NewString() + "/problems/" + uuid.NewString() + "/replay/",
	} {
		for _, action := range []string{"session", "events", "snapshots"} {
			for _, owner := range []string{previous.String(), ""} {
				req := httptest.NewRequest("POST", path+action+"?expectedOwnerId="+owner, nil)
				res, err := app.Test(req)
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				if res.StatusCode != fiber.StatusForbidden {
					t.Fatalf("%s returned %d, want 403", req.URL, res.StatusCode)
				}
			}
		}
		// Matching and older clients reach the regular request decoder.
		for _, query := range []string{"?expectedOwnerId=" + active.String(), ""} {
			res, err := app.Test(httptest.NewRequest("POST", path+"session"+query, nil))
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != fiber.StatusBadRequest {
				t.Fatalf("invalid session body returned %d, want 400", res.StatusCode)
			}
		}
	}
}
