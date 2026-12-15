package handler

import (
	"encoding/json"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/templates/components"
)

// UI settings are scoped to the signed-in user. Keep a separate choice for
// each saved server, including before a destination project is selected.
func taskModelKey(server string) string {
	if server == "" {
		server = "local"
	}
	return "ui.task_model." + server
}

type taskModelSetting struct {
	Server string `json:"server"`
	components.TaskModelPreference
}

func (h *Handler) saveTaskModelPreference(c echo.Context, setting taskModelSetting) error {
	server, p := setting.Server, setting.TaskModelPreference
	if server == "local" {
		server = ""
	} else if !validServerID(server) {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid server")
	}
	owner, _ := remoteid.ServerOf(p.AgentID)
	if p.AgentID != "auto" && p.AgentID != "default" && owner != server {
		return echo.NewHTTPError(http.StatusBadRequest, "model belongs to a different server")
	}
	if len(p.AgentID) > 256 || !isSafeUIPreferenceValue(p.AgentID) ||
		len(p.ModelKey) > 1024 || len(p.Effort) > 32 ||
		(p.Tier != "" && p.Tier != "default" && p.Tier != "priority") {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid task model preference")
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return h.settingsRepo.Set(c.Request().Context(), taskModelKey(server), string(data))
}

func (h *Handler) includeTaskModelPreference(c echo.Context, server string, agents []models.LLMConfig, defaultID string) error {
	var pref components.TaskModelPreference
	ctx := c.Request().Context()
	if h.settingsRepo != nil {
		raw, err := h.settingsRepo.Get(ctx, taskModelKey(server))
		if err != nil {
			return err
		}
		if raw != "" && json.Unmarshal([]byte(raw), &pref) != nil {
			pref = components.TaskModelPreference{}
		}
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	c.SetRequest(c.Request().WithContext(components.WithTaskModelPreference(ctx, pref, agents, defaultID)))
	return nil
}
