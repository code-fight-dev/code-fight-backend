package tasks

import (
	"errors"
	"strings"

	"code-fight-backend/internal/auth"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

type Handler struct {
	service     *Service
	authService *auth.Service
	cookieName  string
}

func NewHandler(service *Service, authService *auth.Service, cookieName string) *Handler {
	return &Handler{
		service:     service,
		authService: authService,
		cookieName:  cookieName,
	}
}

func (h *Handler) RegisterRoutes(router fiber.Router) {
	router.Get("/tasks", h.ListChallenges)
	router.Get("/tasks/id/:taskId", h.GetChallengeByID)
	router.Get("/tasks/:slug", h.GetChallengeBySlug)
}

func (h *Handler) ListChallenges(c *fiber.Ctx) error {
	user, ok, err := h.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, err.Error())
	}

	var items []ChallengeListItem
	if ok {
		items, err = h.service.ListChallengesForUser(c.Context(), user.ID.String())
	} else {
		items, err = h.service.ListChallenges(c.Context())
	}
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, err.Error())
	}

	response := fiber.Map{
		"items": items,
	}

	if ok {
		stats, err := h.service.GetUserTaskStats(c.Context(), user.ID.String())
		if err != nil {
			return fiber.NewError(fiber.StatusInternalServerError, err.Error())
		}

		stats.TotalTasks = len(items)
		response["userTaskStats"] = stats
	}

	return c.JSON(response)
}

func (h *Handler) GetChallengeBySlug(c *fiber.Ctx) error {
	slug := strings.TrimSpace(c.Params("slug"))
	if slug == "" {
		return fiber.NewError(fiber.StatusBadRequest, "slug is required")
	}

	challenge, err := h.service.GetChallengeBySlug(c.Context(), slug)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, err.Error())
	}
	if challenge == nil {
		return fiber.NewError(fiber.StatusNotFound, "task not found")
	}

	user, ok, err := h.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, err.Error())
	}
	if ok {
		history, err := h.service.ListUserTaskSubmissions(
			c.Context(),
			challenge.TaskID,
			user.ID.String(),
		)
		if err != nil {
			return fiber.NewError(fiber.StatusInternalServerError, err.Error())
		}

		challenge.SubmissionHistory = history
	}

	return c.JSON(fiber.Map{
		"task": challenge,
	})
}

func (h *Handler) GetChallengeByID(c *fiber.Ctx) error {
	taskID := strings.TrimSpace(c.Params("taskId"))
	if _, err := uuid.Parse(taskID); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid task id")
	}

	tournamentID := strings.TrimSpace(c.Query("tournamentId"))
	if c.Context().QueryArgs().Has("tournamentId") {
		if _, err := uuid.Parse(tournamentID); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, "invalid tournament id")
		}
	}

	challenge, err := h.service.GetChallengeByID(c.Context(), taskID)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, err.Error())
	}
	if challenge == nil {
		return fiber.NewError(fiber.StatusNotFound, "task not found")
	}

	user, ok, err := h.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, err.Error())
	}
	if tournamentID != "" && !ok {
		return fiber.NewError(fiber.StatusUnauthorized, "unauthorized")
	}
	if ok {
		c.Set("Cache-Control", "private, no-store")
		var history []TaskSubmission
		if tournamentID != "" {
			history, err = h.service.ListUserContestTaskSubmissions(c.Context(), challenge.TaskID, user.ID.String(), tournamentID)
		} else {
			history, err = h.service.ListUserTaskSubmissions(c.Context(), challenge.TaskID, user.ID.String())
		}
		if err != nil {
			return fiber.NewError(fiber.StatusInternalServerError, err.Error())
		}

		challenge.SubmissionHistory = history
	}

	return c.JSON(fiber.Map{
		"task": challenge,
	})
}

func (h *Handler) currentUser(c *fiber.Ctx) (auth.PublicUser, bool, error) {
	if h.authService == nil || strings.TrimSpace(h.cookieName) == "" {
		return auth.PublicUser{}, false, nil
	}

	token := c.Cookies(h.cookieName)
	if strings.TrimSpace(token) == "" {
		return auth.PublicUser{}, false, nil
	}

	user, err := h.authService.CurrentUser(c.UserContext(), token)
	if err != nil {
		if errors.Is(err, auth.ErrUnauthorized) {
			return auth.PublicUser{}, false, nil
		}

		return auth.PublicUser{}, false, err
	}

	return user, true, nil
}
