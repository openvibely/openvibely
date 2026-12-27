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
