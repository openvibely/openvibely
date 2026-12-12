package handler

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// Recover stale read URLs only. Never replay a submitted message on another server.
func (h *Handler) taskMoveLocation(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		err := next(c)
		if err == nil || c.Response().Committed || c.Request().Method != http.MethodGet || !strings.HasPrefix(c.Path(), "/tasks/:taskId") {
			return err
		}
		var role *authz.InsufficientRole
		if errors.As(err, &role) {
			return err
		}
		missing := errors.Is(err, persistence.ErrProjectDenied) || errors.Is(err, persistence.ErrNotFound)
		var he *echo.HTTPError
		if errors.As(err, &he) && he.Code == http.StatusNotFound {
			missing = true
		}
		if !missing {
			return err
		}
		oldID := c.Param("taskId")
		ctx, cancel := context.WithTimeout(c.Request().Context(), 3*time.Second)
		defer cancel()
		target := h.findMovedTask(ctx, oldID)
		if target == "" {
			return echo.NewHTTPError(http.StatusNotFound, "Task is no longer available on this server")
		}
		location := "/tasks/" + url.PathEscape(target) + "?tab=chat"
		if isHTMX(c) {
			c.Response().Header().Set("HX-Reswap", "none")
			c.Response().Header().Set("X-Task-Location", location)
			return c.NoContent(http.StatusOK)
		}
		return c.Redirect(http.StatusFound, location)
	}
}

func (h *Handler) findMovedTask(ctx context.Context, oldID string) string {
	oldServer, id, _ := remoteid.Split(oldID)
	if !remoteid.IsEntityID(id) || h.taskRepo == nil || h.projectAccessSvc == nil {
		return ""
	}
	ctx = remote.WithServer(ctx, "")
	allowed := func(candidate string) bool {
		task, err := h.taskRepo.GetThreadRenderMetadata(ctx, candidate)
		return err == nil && task != nil && h.projectAccessSvc.Require(ctx, task.ProjectID, authz.View) == nil
	}
	// A missing resource must not turn into a redirect away from an existing,
	// inaccessible task (or hide an unrelated error from one of its subresources).
	task, err := h.taskRepo.GetThreadRenderMetadata(ctx, oldID)
	if err == nil && task != nil {
		return ""
	}
	if oldServer != "" && allowed(id) {
		return id
	}
	servers, err := h.loadSavedServers(ctx)
	if err != nil {
		return ""
	}
	for _, server := range servers {
		if ctx.Err() != nil {
			break
		}
		if !server.Enabled || server.ID == oldServer || !h.remoteSignedIn(ctx, server.ID) || h.remoteDown(ctx, server.ID) {
			continue
		}
		candidate := remoteid.ID(server.ID, id)
		if allowed(candidate) {
			return candidate
		}
	}
	return ""
}
