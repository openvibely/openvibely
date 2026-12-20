package handler

import (
	"context"
	"encoding/json"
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
		// Offline routing commits a waiting/reconnect response. Look for the
		// current owner first, while leaving writes and ordinary URLs untouched.
		if c.Request().Method == http.MethodGet && strings.HasPrefix(c.Path(), "/tasks/:taskId") {
			if server, ok := remoteid.ServerOf(c.Param("taskId")); ok && (!h.remoteSignedIn(c.Request().Context(), server) || h.remoteDown(c.Request().Context(), server)) {
				ctx, cancel := context.WithTimeout(c.Request().Context(), 3*time.Second)
				target := h.findMovedTask(ctx, c.Param("taskId"))
				cancel()
				if target.TaskID != "" {
					return taskMoveLocationResponse(c, target)
				}
			}
		}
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
		if target.TaskID == "" {
			return echo.NewHTTPError(http.StatusNotFound, "Task is no longer available on this server")
		}
		return taskMoveLocationResponse(c, target)
	}
}

func taskMoveLocationResponse(c echo.Context, target TaskRef) error {
	location := "/tasks/" + url.PathEscape(target.TaskID) + "?tab=chat"
	if isHTMX(c) {
		c.Response().Header().Set("HX-Reswap", "none")
		if c.Path() == "/tasks/:taskId" && c.Request().Header.Get("X-Task-Pane") != "1" && c.QueryParam("task_pane") != "1" {
			// User navigation must work from the board or another conversation,
			// including pages that have never mounted a task composer.
			value, _ := json.Marshal(map[string]string{"path": location, "target": "#main-content", "swap": "innerHTML"})
			c.Response().Header().Set("HX-Location", string(value))
		} else {
			// Background reads only move the page if it still shows this task.
			c.Response().Header().Set("X-Task-Location", location)
			c.Response().Header().Set("X-Task-Location-Source", c.Param("taskId"))
			c.Response().Header().Set("X-Task-Handoff-Project", target.ProjectID)
		}
		return c.NoContent(http.StatusOK)
	}
	return c.Redirect(http.StatusFound, location)
}

func (h *Handler) findMovedTask(ctx context.Context, oldID string) TaskRef {
	oldServer, id, _ := remoteid.Split(oldID)
	if !remoteid.IsEntityID(id) || h.taskRepo == nil || h.projectAccessSvc == nil {
		return TaskRef{}
	}
	ctx = remote.WithServer(ctx, "")
	// A missing resource must not turn into a redirect away from an existing,
	// inaccessible task (or hide an unrelated error from one of its subresources).
	if oldServer == "" || (h.remoteSignedIn(ctx, oldServer) && !h.remoteDown(ctx, oldServer)) {
		task, err := h.taskRepo.GetThreadRenderMetadata(ctx, oldID)
		if err == nil && task != nil {
			return TaskRef{}
		}
	}
	ref, _ := h.taskMoveDestination(ctx, oldServer, id)
	return ref
}

// taskMoveDestination searches after the source has been checked. An empty
// result is conclusive only if all potential destinations could be checked.
func (h *Handler) taskMoveDestination(ctx context.Context, oldServer, id string) (TaskRef, bool) {
	complete := true
	allowed := func(candidate string) TaskRef {
		task, err := h.taskRepo.GetThreadRenderMetadata(ctx, candidate)
		if err != nil {
			complete = false
			return TaskRef{}
		}
		if task == nil {
			return TaskRef{}
		}
		if h.projectAccessSvc == nil || h.projectAccessSvc.Require(ctx, task.ProjectID, authz.View) != nil {
			complete = false
			return TaskRef{}
		}
		return TaskRef{TaskID: candidate, ProjectID: task.ProjectID}
	}
	if oldServer != "" {
		if ref := allowed(id); ref.TaskID != "" {
			return ref, true
		}
	}
	servers, err := h.loadSavedServers(ctx)
	if err != nil {
		return TaskRef{}, false
	}
	for _, server := range servers {
		if ctx.Err() != nil {
			break
		}
		if server.ID == oldServer {
			continue
		}
		if !server.Enabled || !h.remoteSignedIn(ctx, server.ID) || h.remoteDown(ctx, server.ID) {
			complete = false
			continue
		}
		candidate := remoteid.ID(server.ID, id)
		if ref := allowed(candidate); ref.TaskID != "" {
			return ref, true
		}
	}
	return TaskRef{}, complete && ctx.Err() == nil
}
