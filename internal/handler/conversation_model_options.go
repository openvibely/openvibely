package handler

import (
	"context"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/components"
)

// ConversationModelOptions lists a server's models. A project is optional and
// only supplies its default; aggregate Chat uses the server-wide default.
func (h *Handler) ConversationModelOptions(c echo.Context) error {
	server := c.QueryParam("server_id")
	if server == "local" {
		server = ""
	} else if parsed, ok := remoteid.ServerOf(remoteid.Prefix(server)); !ok || parsed != server {
		return echo.NewHTTPError(http.StatusBadRequest, "server_id must name Local or a saved server")
	}
	projectID := c.QueryParam("project_id")
	if projectID != "" {
		owner, _ := remoteid.ServerOf(projectID)
		if owner != server {
			return echo.NewHTTPError(http.StatusBadRequest, "project belongs to a different server")
		}
	}
	if server != "" {
		if !h.remoteSignedIn(c.Request().Context(), server) {
			return remoteReconnect(c, server)
		}
		if h.remoteDown(c.Request().Context(), server) {
			return echo.NewHTTPError(http.StatusServiceUnavailable, "Selected server is offline")
		}
	}
	ctx := remote.WithServer(c.Request().Context(), server)
	defaultID := ""
	_, localProject, _ := remoteid.Split(projectID)
	if projectID != "" && !models.IsAggregateProject(localProject) {
		if c.QueryParam("format") == "json" && server == "" {
			if err := h.requireActionProject(ctx, projectID, authz.View); err != nil {
				return actionHTTPError(err)
			}
		}
		project, err := h.projectSvc.GetByID(ctx, projectID)
		if err != nil {
			return err
		}
		if project == nil {
			return echo.NewHTTPError(http.StatusNotFound, "project not found")
		}
		if project.DefaultAgentConfigID != nil {
			defaultID = *project.DefaultAgentConfigID
		}
	}
	configs, err := h.llmConfigRepo.ListPickerOptions(ctx)
	if err != nil {
		return err
	}
	if currentID := c.QueryParam("current_id"); currentID != "" && currentID != "default" && currentID != "auto" {
		owner, _ := remoteid.ServerOf(currentID)
		if owner != server {
			return echo.NewHTTPError(http.StatusBadRequest, "model belongs to a different server")
		}
		configs, err = h.retainProviderModelOption(ctx, configs, currentID)
		if err != nil {
			return err
		}
	}
	configs, err = h.retainProviderModelOption(ctx, configs, defaultID)
	if err != nil {
		return err
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	if c.QueryParam("format") == "json" {
		configs = service.SupportedSelectionConfigs(configs)
		data := map[string]any{"server": server, "user": persistence.PreferenceUser(ctx), "current_id": c.QueryParam("current_id")}
		if taskID := c.QueryParam("task_id"); taskID != "" {
			if owner, _ := remoteid.ServerOf(taskID); owner != server || projectID == "" || models.IsAggregateProject(localProject) {
				return echo.NewHTTPError(http.StatusBadRequest, "invalid catalog owner")
			}
			if err := h.addInheritedControls(ctx, data, configs, defaultID, projectID, taskID); err != nil {
				return err
			}
		}
		addModelCatalog(data, configs, defaultID, c.QueryParam("catalog_revision"))
		data["selected"], data["options"] = h.taskModelPreferences(ctx, server, configs)
		return c.JSON(http.StatusOK, data)
	}
	return render(c, http.StatusOK, components.ComposerModelOptions(configs, defaultID))
}

// Retired selections remain resolvable but are not offered for new selections.
func (h *Handler) retainProviderModelOption(ctx context.Context, configs []models.LLMConfig, id string) ([]models.LLMConfig, error) {
	if id == "" || id == "auto" || id == "default" {
		return configs, nil
	}
	for _, cfg := range configs {
		if cfg.ID == id {
			return configs, nil
		}
	}
	previous, err := h.llmConfigRepo.GetByID(ctx, id)
	if err != nil {
		return configs, err
	}
	if previous != nil && previous.ProviderConnectionID != "" {
		configs = append(configs, *previous)
	}
	return configs, nil
}
