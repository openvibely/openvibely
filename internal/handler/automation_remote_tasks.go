package handler

import (
	"context"
	"net/http"
	"strconv"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func automationRemoteTasksKey(projectID, automationID string) string {
	return "automation.remote_tasks:" + projectID + ":" + automationID
}

func (h *Handler) canUsePeerTasks(ctx context.Context, projectID string, automation *models.AutomationContext) bool {
	if automation == nil {
		return true
	}
	if automation.ProjectID != projectID || len(automation.Bindings) == 0 || h.settingsRepo == nil {
		return false
	}
	// A shared task must have permission from every bound automation.
	for _, binding := range automation.Bindings {
		if binding.AutomationID == "" {
			return false
		}
		enabled, err := h.settingsRepo.Get(ctx, automationRemoteTasksKey(projectID, binding.AutomationID))
		if err != nil || enabled != "true" {
			return false
		}
	}
	return true
}

type automationRemoteTasksArgs struct {
	ProjectID, AutomationID string
	Write, Enabled          bool
}

var actAutomationRemoteTasks = defineAction("automation.remote_tasks", func(h *Handler, ctx context.Context, a automationRemoteTasksArgs) (string, authz.Permission, error) {
	if a.Write {
		return a.ProjectID, authz.Manage, nil
	}
	return a.ProjectID, authz.View, nil
}, func(h *Handler, ctx context.Context, a automationRemoteTasksArgs) (bool, error) {
	if h.settingsRepo == nil {
		return false, statusErr(http.StatusServiceUnavailable, "settings unavailable")
	}
	key := automationRemoteTasksKey(a.ProjectID, a.AutomationID)
	if !a.Write {
		value, err := h.settingsRepo.Get(ctx, key)
		return value == "true", err
	}
	if err := h.requireAutomationProject(ctx, a.ProjectID, a.AutomationID); err != nil {
		return false, err
	}
	return a.Enabled, h.settingsRepo.Set(ctx, key, strconv.FormatBool(a.Enabled))
})

// Omit the switch when remote tools are unavailable or the owner cannot report its state.
func (h *Handler) automationRemoteTasksSetting(ctx context.Context, projectID, automationID string) *bool {
	if h.remoteHub() == nil {
		return nil
	}
	enabled, err := actAutomationRemoteTasks(h, ctx, automationRemoteTasksArgs{ProjectID: projectID, AutomationID: automationID})
	if err != nil {
		return nil
	}
	return &enabled
}

func (h *Handler) SetAutomationRemoteTasks(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	enabled, err := strconv.ParseBool(c.QueryParam("enabled"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid remote task setting")
	}
	id := c.Param("automationId")
	saved, err := actAutomationRemoteTasks(h, c.Request().Context(), automationRemoteTasksArgs{ProjectID: projectID, AutomationID: id, Write: true, Enabled: enabled})
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, pages.AutomationRemoteTasks(projectID, id, saved))
}
