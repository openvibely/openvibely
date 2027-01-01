package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func (h *Handler) SetAutomationServices(graph *service.AutomationGraphService, registration *service.AutomationRegistrationService) {
	h.automationGraphSvc = graph
	h.automationRegistrationSvc = registration
	h.setChannelAutomationGraphService(graph)
}

func (h *Handler) SetAutomationExternalStateService(external *service.AutomationExternalStateService) {
	h.automationExternalStateSvc = external
}

func (h *Handler) SetAutomationLiveViewTracker(tracker *service.AutomationLiveViewTracker) {
	h.automationLiveViewTracker = tracker
}

type automationGraphServiceSetter interface {
	SetAutomationGraphService(*service.AutomationGraphService)
}

type automationTemplateUpdateServiceSetter interface {
	SetAutomationTemplateUpdateServices(*service.AutomationDraftService, *service.AutomationCompiler)
}

func (h *Handler) setChannelAutomationGraphService(graph *service.AutomationGraphService) {
	if h == nil {
		return
	}
	if h.telegramService != nil {
		h.telegramService.SetAutomationGraphService(graph)
	}
	if setter, ok := h.slackSvc.(automationGraphServiceSetter); ok {
		setter.SetAutomationGraphService(graph)
	}
	if setter, ok := h.discordSvc.(automationGraphServiceSetter); ok {
		setter.SetAutomationGraphService(graph)
	}
}

func (h *Handler) SetAutomationBuilderServices(drafts *service.AutomationDraftService, capabilities *service.AutomationCapabilitySnapshotBuilder, validator *service.AutomationSaveValidator, compiler *service.AutomationCompiler, confirmation *service.AutomationConfirmationService, lifecycle *service.AutomationLifecycleService) {
	h.automationDraftSvc = drafts
	h.automationCapabilitySvc = capabilities
	h.automationSaveValidator = validator
	h.automationCompiler = compiler
	h.automationConfirmationSvc = confirmation
	h.automationLifecycleSvc = lifecycle
	if drafts != nil {
		drafts.SetCapabilitySnapshotBuilder(capabilities)
	}
	if h.agentRepo != nil {
		if validator != nil {
			validator.SetAgentRepository(h.agentRepo)
		}
		if compiler != nil {
			compiler.SetAgentRepository(h.agentRepo)
		}
	}
	if h.telegramService != nil {
		h.telegramService.SetAutomationTemplateUpdateServices(drafts, compiler)
	}
	if setter, ok := h.slackSvc.(automationTemplateUpdateServiceSetter); ok {
		setter.SetAutomationTemplateUpdateServices(drafts, compiler)
	}
	if setter, ok := h.discordSvc.(automationTemplateUpdateServiceSetter); ok {
		setter.SetAutomationTemplateUpdateServices(drafts, compiler)
	}
}

func automationCardListFilter(c echo.Context, page cardPageRequest) persistence.AutomationCardListFilter {
	return persistence.AutomationCardListFilter{
		Search:         page.Search,
		LifecycleState: allowlistedQuery(c, "lifecycle_state", "", "active", "paused", "draft", "archived"),
		HealthState:    allowlistedQuery(c, "health_state", "", "unknown", "healthy", "degraded", "unhealthy"),
		AutomationType: allowlistedQuery(c, "automation_type", "", "custom", "native_sdlc", "github_sdlc", "vision_driver", "scheduled"),
		Adapter:        allowlistedQuery(c, "adapter", "", "custom", "native_sdlc", "github_sdlc", "vision_driver"),
		Sort:           allowlistedQuery(c, "sort", "name_asc", "name_asc", "name_desc", "updated_desc", "updated_asc"),
	}
}

func automationCardListState(projectID string, filter persistence.AutomationCardListFilter) pages.CardListState {
	return pages.CardListState{
		ProjectID: projectID,
		Search:    filter.Search,
		Sort:      filter.Sort,
		Filters: map[string]string{
			"lifecycle_state": filter.LifecycleState,
			"health_state":    filter.HealthState,
			"automation_type": filter.AutomationType,
			"adapter":         filter.Adapter,
		},
	}
}

func (h *Handler) ListAutomations(c echo.Context) error {
	if h.automationGraphSvc == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "automations unavailable")
	}
	ctx := c.Request().Context()
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	projectID = layout.WorkspaceProjectID(ctx, projectID)
	page := h.parseCardPageRequest(c)
	ctx = c.Request().Context()
	filter := automationCardListFilter(c, page)
	listState := automationCardListState(projectID, filter)
	cards, err := h.automationGraphSvc.ListPageFiltered(ctx, projectID, page.PageSize+1, page.Offset, filter)
	if err != nil {
		return err
	}
	cards, hasMore := finishCardPage(c, cards, page.PageSize)
	return h.renderCardBrowserPage(
		c,
		projectID,
		page,
		hasMore,
		pages.AutomationsContentPageWithState(cards, projectID, hasMore, listState),
		func(projects []models.Project, projectID string) templ.Component {
			return pages.AutomationsPageWithState(projects, projectID, cards, hasMore, listState)
		},
	)
}

func (h *Handler) GetAutomationLive(c echo.Context) error {
	if h.automationGraphSvc == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "automations unavailable")
	}
	ctx := c.Request().Context()
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	graph, err := h.automationGraphSvc.GetLive(ctx, projectID, c.Param("automationId"), time.Now())
	if err != nil {
		return err
	}
	if graph == nil {
		return echo.NewHTTPError(http.StatusNotFound, "automation not found")
	}
	if h.channelTargetRepo != nil && !models.IsAggregateProject(projectID) {
		for _, node := range graph.Nodes {
			if node.Role == "publish_to_channel" {
				graph.OutboundTargets, _ = h.channelTargetRepo.ListByProject(ctx, projectID)
				h.channelMessageRouter.AnnotateDestinations(ctx, graph.OutboundTargets)
				break
			}
		}
	}
	modelIDs := make(map[int]string)
	for i, node := range graph.Nodes {
		var config struct {
			ModelConfigID string `json:"model_config_id"`
		}
		if json.Unmarshal([]byte(node.ConfigJSON), &config) == nil {
			if id := strings.TrimSpace(config.ModelConfigID); id != "" && id != "default" {
				modelIDs[i] = id
			}
		}
	}
	if h.llmConfigRepo != nil && len(modelIDs) > 0 {
		configs, err := h.llmConfigRepo.ListPickerOptions(ctx)
		if err != nil {
			return err
		}
		labels := make(map[string]string, len(configs))
		for _, config := range configs {
			label := strings.TrimSpace(config.Name)
			model := strings.TrimSpace(config.Model)
			if label == "" {
				label = model
			} else if model != "" {
				label += " · " + model
			}
			labels[config.ID] = label
		}
		for i, id := range modelIDs {
			graph.Nodes[i].ModelLabel = labels[id]
		}
	}
	h.automationLiveViewTracker.MarkViewed(projectID, graph.Automation.ID)
	deleteAvailable := true
	currentTemplateRevision := service.CurrentAutomationTemplateRevision(graph.Version.AdapterKey)
	graph.TemplateUpdateAvailable = currentTemplateRevision > 0 &&
		(graph.Automation.TemplateRevision == nil || *graph.Automation.TemplateRevision < currentTemplateRevision)
	if h.automationDraftSvc != nil {
		current, currentErr := h.automationDraftSvc.LoadLiveCandidate(ctx, projectID, graph)
		if currentErr != nil {
			return currentErr
		}
		graph.YAML, currentErr = service.EncodeAutomationDraftYAML(current.Candidate)
		if currentErr != nil {
			return currentErr
		}
	}
	if isHTMX(c) {
		return render(c, http.StatusOK, pages.AutomationLiveContent(*graph, projectID, deleteAvailable))
	}
	projects, _ := h.projectSvc.ListSelectorOptions(ctx)
	return render(c, http.StatusOK, pages.AutomationLive(projects, projectID, *graph, deleteAvailable))
}

func (h *Handler) RefreshAutomationExternalState(c echo.Context) error {
	if h.automationExternalStateSvc == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "automation external refresh unavailable")
	}
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	if _, err := actAutomationRefresh(h, c.Request().Context(), automationMutationArgs{ProjectID: projectID, AutomationID: c.Param("automationId")}); err != nil {
		if err.Error() == "automation not found" || isActionNotFound(err) {
			return echo.NewHTTPError(http.StatusNotFound, "automation not found")
		}
		return echo.NewHTTPError(http.StatusBadGateway, err.Error())
	}
	c.Response().Header().Set("HX-Trigger", "automationExternalRefreshed")
	return h.GetAutomationLive(c)
}
