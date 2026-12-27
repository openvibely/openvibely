package handler

import (
	"context"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/templates/components"
)

// Server IDs belong to the browsing host. Keep a pending move separate from
// the user's starting server for new tasks, even when viewing a remote task.
func taskServerKey(ctx context.Context, taskID string) string {
	p, _ := models.PrincipalFromContext(ctx)
	if taskID == "" {
		taskID = "new"
	}
	return "ui.task_server." + p.OrgID + "." + persistence.PreferenceUser(ctx) + "." + taskID
}

func (h *Handler) saveTaskServerPreference(c echo.Context) error {
	ctx := remote.WithServer(c.Request().Context(), "")
	taskID, dest := c.FormValue("task_id"), c.FormValue("destination")
	owner, id, _ := remoteid.Split(taskID)
	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable)
	}
	if dest == "" || c.FormValue("user") != persistence.PreferenceUser(ctx) || (taskID != "" && !remoteid.IsEntityID(id)) {
		return echo.NewHTTPError(http.StatusBadRequest)
	}
	if dest != "local" {
		server, err := h.findSavedServer(ctx, dest)
		if err != nil {
			return err
		}
		if server == nil || !server.Enabled || !h.connectedServer(remote.SessionOwner(ctx), dest) {
			return echo.NewHTTPError(http.StatusBadRequest, "Destination unavailable")
		}
	}
	values := map[string]string{taskServerKey(ctx, ""): dest}
	if taskID != "" {
		if owner == "" {
			owner = "local"
		}
		if dest == owner {
			dest = ""
		}
		values[taskServerKey(ctx, taskID)] = dest
	}
	if err := h.settingsRepo.SetMany(ctx, values); err != nil {
		return err
	}
	if taskID != "" {
		h.serverPreferences.notify(remote.SessionOwner(ctx), taskServerKey(ctx, ""))
	}
	return c.NoContent(http.StatusNoContent)
}

func (h *Handler) withTaskServerPreference(ctx context.Context, taskID string) context.Context {
	if h.settingsRepo == nil {
		return ctx
	}
	local := remote.WithServer(ctx, "")
	dest, _ := h.settingsRepo.Get(local, taskServerKey(ctx, taskID))
	if dest == "" {
		return ctx
	}
	name := "Local"
	if dest != "local" {
		server, err := h.findSavedServer(local, dest)
		if err != nil || server == nil {
			return ctx
		}
		name = server.Name
	}
	return components.WithTaskServerPreference(ctx, dest, name)
}

// Refresh only the visible task composers after a change or reconnect.
func (h *Handler) readTaskServerPreferences(c echo.Context) error {
	ctx := remote.WithServer(c.Request().Context(), "")
	ids := c.QueryParams()["task_id"]
	if len(ids) > 64 || h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusBadRequest)
	}
	keys := make([]string, len(ids))
	for i, taskID := range ids {
		_, id, _ := remoteid.Split(taskID)
		if !remoteid.IsEntityID(id) {
			return echo.NewHTTPError(http.StatusBadRequest)
		}
		keys[i] = taskServerKey(ctx, taskID)
	}
	values, err := h.settingsRepo.GetMany(ctx, keys)
	if err != nil {
		return err
	}
	result := make(map[string]string, len(ids))
	for i, id := range ids {
		result[id] = values[keys[i]]
	}
	return c.JSON(http.StatusOK, result)
}
