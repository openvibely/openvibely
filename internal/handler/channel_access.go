package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
)

func (h *Handler) channelAccess(c echo.Context) error {
	project, err := h.getCurrentProjectID(c)
	if err != nil || project == "" || models.IsAggregateProject(project) {
		return echo.NewHTTPError(400, "Choose a project")
	}
	ctx := h.projectRuntimePrincipalContext(c.Request().Context())
	routing := c.QueryParam("view") == "routing"
	var changes []models.ChannelAccess
	if c.Request().Method == http.MethodPost {
		dec := json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, 4<<20))
		dec.DisallowUnknownFields()
		if dec.Decode(&changes) != nil || len(changes) == 0 || dec.Decode(new(any)) != io.EOF {
			return echo.NewHTTPError(400, "Invalid changes")
		}
		if routing {
			// The editor submits every rule on a changed account. Compare against
			// saved rules so an unavailable model or agent only blocks edits to its rule.
			current, _, err := h.channelMessageRouter.ProjectChannels(ctx, project, nil, true)
			if err != nil {
				return echo.NewHTTPError(403, "Cannot manage these connections")
			}
			type routeKey struct{ account, source string }
			saved := make(map[routeKey]models.ChannelRule)
			for _, a := range current {
				for _, r := range a.Routes {
					saved[routeKey{a.ID, r.Source}] = r
				}
			}
			for _, a := range changes {
				seen := map[string]bool{}
				for i := range a.Routes {
					r := &a.Routes[i]
					source := strings.TrimSpace(r.Source)
					if seen[source] || len(source) > 256 || (source == "" && r.Source != "") {
						return echo.NewHTTPError(400, "Choose a unique source ID")
					}
					if r.Destination != "off" && r.Destination != "task" && (r.Destination != "chat" || a.Provider == "webhook") {
						return echo.NewHTTPError(400, "Choose a supported destination")
					}
					r.Source = source
					seen[source] = true
					previous := saved[routeKey{a.ID, source}]
					if reflect.DeepEqual(previous, *r) {
						continue
					}
					if err := service.ValidateChannelRouteSource(a.Provider, source); err != nil {
						return echo.NewHTTPError(400, err.Error())
					}
					// Only a saved rule or the project's verified parent can supply a URL.
					// Off and Chat may retain a pending Git edit without validating the task.
					choice := r.AutoPRTarget
					r.AutoPRTarget = ""
					if r.Destination != "task" {
						r.Defaults.AutoPRTargetURL = nil
						if r.Auto == models.GitCreatePR {
							r.Defaults.AutoPRTargetURL, err = h.resolveAutoPRTarget(ctx, project, choice, previous.Defaults.AutoPRTargetURL)
							if err != nil {
								return echo.NewHTTPError(400, err.Error())
							}
						}
						continue
					}
					if r.Priority < 1 || r.Priority > 4 || a.Provider != "webhook" && (r.Defaults.Swarm != nil || r.Defaults.DelegateWorkers) {
						return echo.NewHTTPError(400, "Invalid task settings")
					}
					r.Title = strings.TrimSpace(r.Title)
					r.Prompt = strings.TrimSpace(r.Prompt)
					r.Defaults.Goal = strings.TrimSpace(r.Defaults.Goal)
					if err = h.validateWebhookModel(ctx, r.Defaults.AgentID); err != nil {
						return echo.NewHTTPError(400, "Choose an available model")
					}
					w := models.WebhookEndpoint{ProjectID: project, TaskDefaults: previous.Defaults}
					if err = h.applyWebhookEndpointForm(ctx, &w, webhookEndpointForm{AgentDefinitionID: r.Agent, TaskDefaults: r.Defaults, GitAutoAction: r.Auto, AutoPRTarget: choice, MergeTargetBranch: r.Branch}); err != nil {
						return echo.NewHTTPError(400, err.Error())
					}
					r.Defaults, r.Auto, r.Branch = w.TaskDefaults, w.GitAutoAction, w.MergeTargetBranch
				}
			}
		}
	}
	rows, warning, err := h.channelMessageRouter.ProjectChannels(ctx, project, changes, routing)
	if errors.Is(err, channel.ErrConflict) {
		return echo.NewHTTPError(409, "Accounts changed. Reload before editing.")
	}
	if err != nil {
		return echo.NewHTTPError(403, "Cannot manage these connections")
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	providers := make(map[string]string)
	for _, row := range rows {
		if row.Enabled {
			providers[row.ID] = row.Provider
		}
	}
	out := map[string]any{"accounts": rows, "warning": warning, "warnings": h.channelMessageRouter.ConnectionWarnings(ctx, providers)}
	if routing && len(changes) == 0 {
		agents, configs := map[string]string{}, map[string]string{}
		if h.agentRepo != nil {
			items, e := h.agentRepo.ListTaskUIOptions(ctx)
			if e != nil {
				return echo.NewHTTPError(http.StatusServiceUnavailable, "Agent catalog unavailable")
			}
			for _, a := range selectableTaskAgentDefinitionsForProject(items, project) {
				agents[a.ID] = a.Name
			}
		}
		if h.llmConfigRepo != nil {
			items, e := h.llmConfigRepo.ListPickerOptions(ctx)
			if e != nil {
				return echo.NewHTTPError(503, "Model catalog unavailable")
			}
			seen := map[string]bool{}
			for _, m := range items {
				seen[m.ID] = true
				if !service.RouteModelRetired(&m) {
					configs[m.ID] = m.Name
				}
			}
			// Off and Chat retain task settings too. Show saved hidden model
			// names without offering those models for new selections.
			saved := map[string]string{}
			for _, account := range rows {
				for _, rule := range account.Routes {
					id := rule.Defaults.AgentID
					if seen[id] {
						continue
					}
					seen[id] = true
					cfg, err := service.RouteModel(ctx, h.llmConfigRepo, id)
					if err != nil && !errors.Is(err, service.ErrRouteModelUnavailable) {
						return echo.NewHTTPError(503, "Model catalog unavailable")
					}
					if cfg != nil {
						saved[id] = cfg.Name
					}
				}
			}
			out["saved_models"] = saved
		}
		out["agents"], out["models"] = agents, configs
		if h.projectSvc != nil {
			p, e := h.projectSvc.GetByID(ctx, project)
			if e == nil && p != nil && p.RepoPath != "" {
				branches, _ := service.LocalChangesBranches(ctx, p.RepoPath)
				out["branches"] = branches
			}
		}
	}
	return c.JSON(200, out)
}
