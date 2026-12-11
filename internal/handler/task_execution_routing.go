package handler

import (
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// taskExecutionRouting resolves the stable task identity to its current execution
// server. Qualified IDs remain transport addresses, not new task identities.
// A destination is self-contained: opening its local task never calls the source.
func (h *Handler) taskExecutionRouting(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		id := c.Param("taskId")
		_, stable, _ := remoteid.Split(id)
		if !remoteid.IsEntityID(stable) {
			return next(c)
		}
		ctx := remote.WithServer(c.Request().Context(), "")
		servers := h.remoteServerGroups(ctx)
		state, stateErr := h.taskRepo.GetTaskMove(ctx, stable)
		// Ordinary local requests retain endpoint-specific not-found responses and
		// attachment cleanup, as well as their existing compact task read path.
		if len(servers) == 0 && (stateErr != nil || state == nil && id == stable) {
			return next(c)
		}
		var local *models.Task
		var err error
		if stateErr == nil {
			local, err = h.taskRepo.GetThreadRenderMetadata(ctx, stable)
			if err != nil {
				return next(c)
			}
		}
		var location string
		var projectID string
		var inactive bool
		if local != nil {
			if err = h.requireActionProject(ctx, local.ProjectID, authz.View); err != nil {
				return projectAccessResponse(c, err)
			}
			inactive = state != nil && state.State == "moved"
			if !inactive {
				location = stable
				projectID = local.ProjectID
			}
		}
		// Keep a preparing source on its own server so interrupted sends can retry.
		// If there is no local task, discover the owner by the same global task ID.
		if location == "" {
			for _, server := range servers {
				candidate := remoteid.ID(server.ID, stable)
				task, e := h.taskRepo.GetThreadRenderMetadata(ctx, candidate)
				if e != nil || task == nil {
					continue
				}
				state, e := h.taskRepo.GetTaskMove(ctx, candidate)
				if e != nil || state != nil && (state.State == "moved" || state.State == "receiving") {
					continue
				}
				if location != "" {
					return echo.NewHTTPError(http.StatusConflict, "Multiple servers claim this task; execution is blocked")
				}
				location = candidate
				projectID = task.ProjectID
			}
		}
		if location == "" {
			if inactive {
				return echo.NewHTTPError(http.StatusServiceUnavailable, "The task's execution server is offline. Reconnect it to continue.")
			}
			return next(c)
		}
		// /move is an idempotent handoff transaction. Its original source URL must
		// keep addressing that source until the caller has received the receipt.
		if c.Path() == "/tasks/:taskId/move" {
			return next(c)
		}
		if id != location {
			names := c.ParamNames()
			values := append([]string(nil), c.ParamValues()...)
			for i, name := range names {
				if name == "taskId" {
					values[i] = location
				}
			}
			c.SetParamValues(values...)
			if c.QueryParam("project_id") != "" && local != nil && c.QueryParam("project_id") == local.ProjectID {
				q := c.QueryParams()
				q.Set("project_id", projectID)
				c.Request().URL.RawQuery = q.Encode()
			}
		}
		owner, _ := remoteid.ServerOf(location)
		c.SetRequest(c.Request().WithContext(remote.WithServer(ctx, owner)))
		if c.Path() == "/tasks/:taskId" && c.Request().Method == http.MethodGet && id != stable {
			canonical := "/tasks/" + stable
			if c.Request().URL.RawQuery != "" {
				canonical += "?" + c.Request().URL.RawQuery
			}
			if isHTMX(c) {
				c.Response().Header().Set("HX-Replace-Url", canonical)
			} else if id != stable {
				return c.Redirect(http.StatusFound, canonical)
			}
		}
		return next(c)
	}
}
