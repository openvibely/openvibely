package handler

import (
	"net/http"
	"strings"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func alertCardListState(projectID string, filter models.AlertListFilter) pages.CardListState {
	read := ""
	if filter.Read != nil {
		if *filter.Read {
			read = "read"
		} else {
			read = "unread"
		}
	}
	state := pages.CardListState{
		ProjectID: projectID,
		Search:    filter.Search,
		Sort:      filter.Sort,
		Filters: map[string]string{
			"read":                       read,
			"severity":                   string(filter.Severity),
			"decision_state":             string(filter.DecisionState),
			"processing_state":           string(filter.ProcessingState),
			"implementation_task_linked": optionalBoolString(filter.ImplementationTaskLinked),
			"type":                       string(filter.Type),
			"source":                     filter.Source,
		},
	}
	return state
}

func (h *Handler) ListAlerts(c echo.Context) error {
	ctx := c.Request().Context()

	currentProjectID, _ := h.getCurrentProjectID(c)

	page := h.parseCardPageRequest(c)
	ctx = c.Request().Context()
	filter := alertListFilter(c, page)
	alerts, err := h.alertSvc.ListSummariesPage(ctx, currentProjectID, filter)
	if err != nil {
		applog.Infof("[handler] ListAlerts error: %v", err)
		return err
	}
	alerts, hasMore := finishCardPage(c, alerts, page.PageSize)
	if alertID := strings.TrimSpace(c.QueryParam("alert_id")); alertID != "" {
		alert, getErr := h.alertSvc.GetByID(ctx, currentProjectID, alertID)
		if getErr != nil {
			return getErr
		}
		if alert == nil {
			return echo.NewHTTPError(http.StatusNotFound, "notification not found")
		}
		alerts = []models.AlertSummary{alertSummaryFromAlert(alert)}
		hasMore = false
	}

	unreadCount, _ := h.alertSvc.CountUnread(ctx, currentProjectID)

	// applog.Debugf("[handler] ListAlerts project=%s count=%d unread=%d htmx=%v", currentProjectID, len(alerts), unreadCount, isHTMX)

	listState := alertCardListState(currentProjectID, filter)
	return h.renderCardBrowserPage(
		c, "Alerts",
		currentProjectID,
		page,
		hasMore,
		pages.AlertsContentPageWithState(alerts, currentProjectID, unreadCount, hasMore, filter.DecisionState, filter.ProcessingState, listState),
		func(projects []models.Project, projectID string) templ.Component {
			return pages.AlertsPageWithState(projects, projectID, alerts, unreadCount, hasMore, filter.DecisionState, filter.ProcessingState, listState)
		},
	)
}

func alertListFilter(c echo.Context, page cardPageRequest) models.AlertListFilter {
	source := strings.TrimSpace(c.QueryParam("source"))
	if len(source) > 100 {
		source = ""
	}
	return models.AlertListFilter{
		DecisionState:            parseAlertDecisionState(c.QueryParam("decision_state")),
		ProcessingState:          parseAlertProcessingState(c.QueryParam("processing_state")),
		Type:                     models.AlertType(allowlistedQuery(c, "type", "", string(models.AlertTaskFailed), string(models.AlertTaskNeedsFollowup), string(models.AlertCustom))),
		Severity:                 models.AlertSeverity(allowlistedQuery(c, "severity", "", string(models.SeverityInfo), string(models.SeverityWarning), string(models.SeverityError))),
		Source:                   source,
		Read:                     parseAlertRead(c.QueryParam("read")),
		ImplementationTaskLinked: parseAlertImplementationTaskLinked(c.QueryParam("implementation_task_linked")),
		Sort:                     allowlistedQuery(c, "sort", "newest", "newest", "oldest", "severity", "unread_first"),
		Limit:                    page.PageSize + 1,
		Offset:                   page.Offset,
		Search:                   page.Search,
	}
}

func parseAlertRead(value string) *bool {
	switch strings.TrimSpace(value) {
	case "read":
		read := true
		return &read
	case "unread":
		read := false
		return &read
	default:
		return nil
	}
}

func parseAlertImplementationTaskLinked(value string) *bool {
	switch strings.TrimSpace(value) {
	case "true":
		linked := true
		return &linked
	case "false":
		linked := false
		return &linked
	default:
		return nil
	}
}

func parseAlertDecisionState(value string) models.AlertDecisionState {
	switch strings.TrimSpace(value) {
	case "", "all":
		return ""
	case string(models.AlertDecisionNotRequired), string(models.AlertDecisionPending), string(models.AlertDecisionApproved), string(models.AlertDecisionRejected), string(models.AlertDecisionDismissed):
		return models.AlertDecisionState(strings.TrimSpace(value))
	default:
		return ""
	}
}

func parseAlertProcessingState(value string) models.AlertProcessingState {
	switch strings.TrimSpace(value) {
	case "", "all":
		return ""
	case string(models.AlertProcessingNotApplicable), string(models.AlertProcessingUnclaimed), string(models.AlertProcessingClaimed), string(models.AlertProcessingImplementationTaskLinked), string(models.AlertProcessingCompleted), string(models.AlertProcessingFailed):
		return models.AlertProcessingState(strings.TrimSpace(value))
	default:
		return ""
	}
}

// GetAlertDetail lazily returns the full body and metadata inspect fragment for
// a single project-scoped notification. The list and mutation refresh paths use
// bounded summaries and never embed body/metadata, so this endpoint is the only
// place the full detail is loaded, on demand, for one opened notification.
func (h *Handler) GetAlertDetail(c echo.Context) error {
	ctx := h.projectRuntimePrincipalContext(c.Request().Context())
	currentProjectID, _ := h.getCurrentProjectID(c)
	alert, err := h.alertSvc.GetByID(ctx, currentProjectID, c.Param("id"))
	if err != nil {
		applog.Infof("[handler] GetAlertDetail project=%s alert=%s error=%v", currentProjectID, c.Param("id"), err)
		return echo.NewHTTPError(http.StatusNotFound, "notification not found")
	}
	if alert == nil {
		return echo.NewHTTPError(http.StatusNotFound, "notification not found")
	}
	options := h.alertSvc.PublicationReviewOptions(ctx, alert)
	state := alertCardListState(currentProjectID, alertListFilter(c, h.parseCardPageRequest(c)))
	return render(c, http.StatusOK, pages.AlertDetailWithState(*alert, state, options))
}

func (h *Handler) DownloadAlertAttachment(c echo.Context) error {
	project, err := h.getCurrentProjectID(c)
	if err != nil || project == "" || models.IsAggregateProject(project) {
		return echo.NewHTTPError(http.StatusNotFound, "attachment not found")
	}
	args := fileReadArgs{Kind: fileKindAlertAttachment, ID: c.Param("id"), ProjectID: project}
	file, err := h.storedFile(c.Request().Context(), args)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "attachment not found")
	}
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	c.Response().Header().Set("Content-Security-Policy", "sandbox")
	c.Response().Header().Set("Cache-Control", "private, no-store")
	return h.serveStoredFile(c, args, file)
}

// alertSummaryFromAlert projects a full alert onto the bounded summary shape the
// list renders. Body and metadata are intentionally dropped.
func alertSummaryFromAlert(a *models.Alert) models.AlertSummary {
	return models.AlertSummary{
		PageInstanceID:       a.PageInstanceID,
		ID:                   a.ID,
		ProjectID:            a.ProjectID,
		Scope:                a.Scope,
		TaskID:               a.TaskID,
		ExecutionID:          a.ExecutionID,
		IsPublication:        a.Publication != nil,
		SourceTaskID:         a.SourceTaskID,
		Type:                 a.Type,
		Severity:             a.Severity,
		Title:                a.Title,
		Message:              a.Message,
		Source:               a.Source,
		IdempotencyKey:       a.IdempotencyKey,
		DecisionState:        a.DecisionState,
		DecidedAt:            a.DecidedAt,
		ProcessingState:      a.ProcessingState,
		Claimant:             a.Claimant,
		ClaimedAt:            a.ClaimedAt,
		ClaimExpiresAt:       a.ClaimExpiresAt,
		ImplementationTaskID: a.ImplementationTaskID,
		ProcessingError:      a.ProcessingError,
		IsRead:               a.IsRead,
		CreatedAt:            a.CreatedAt,
		UpdatedAt:            a.UpdatedAt,
	}
}

func (h *Handler) renderAlertListRefresh(c echo.Context, projectID string, alerts []models.AlertSummary, unreadCountOverride *int) error {
	ctx := c.Request().Context()
	page := h.parseCardPageRequest(c)
	ctx = c.Request().Context()
	filter := alertListFilter(c, page)
	hasMore := false
	if alerts == nil {
		var err error
		alerts, err = h.alertSvc.ListSummariesPage(ctx, projectID, filter)
		if err != nil {
			return err
		}
		alerts, hasMore = finishCardPage(c, alerts, page.PageSize)
		if page.IsFragment {
			setCardPageResponse(c, hasMore)
		}
	}
	unreadCount := 0
	if unreadCountOverride != nil {
		unreadCount = *unreadCountOverride
	} else {
		unreadCount, _ = h.alertSvc.CountUnread(ctx, projectID)
	}
	return render(c, http.StatusOK, pages.AlertsContentPageWithState(alerts, projectID, unreadCount, hasMore, filter.DecisionState, filter.ProcessingState, alertCardListState(projectID, filter)))
}

func (h *Handler) setAlertDecision(c echo.Context, state models.AlertDecisionState) error {
	ctx := c.Request().Context()
	projectID, _ := h.getCurrentProjectID(c)
	args := alertMutationArgs{ProjectID: projectID, AlertID: c.Param("id"), Operation: "decision", State: state}
	if key := c.FormValue("followup_revision"); key != "" && state == models.AlertDecisionApproved {
		args.Operation = "follow_up"
		args.Revision = key
	} else if revision := c.FormValue("publication_revision"); revision != "" {
		args.Operation = "publication"
		args.Revision = revision
		args.PublicationAction = c.FormValue("publication_action")
		args.Body = c.FormValue("body")
		args.Subject = c.FormValue("subject")
		if state != models.AlertDecisionApproved || args.PublicationAction == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "invalid review")
		}
	}
	if err := h.mutateAlert(ctx, args); err != nil {
		if args.Operation == "follow_up" {
			return echo.NewHTTPError(http.StatusConflict, "Follow-up unavailable. Refresh Alerts and check whether the source task is still available and unmerged.")
		}
		if args.Operation == "publication" {
			if args.PublicationAction == "regenerate" {
				return echo.NewHTTPError(http.StatusConflict, "Could not queue regeneration. Any existing approval may still lead to delivery. Refresh Alerts to check the draft and retry.")
			}
			return echo.NewHTTPError(http.StatusConflict, "Publication unavailable or changed. Refresh Alerts and review the current version.")
		}
		applog.Infof("[handler] setAlertDecision project=%s alert=%s state=%s error=%v", projectID, c.Param("id"), state, err)
		return echo.NewHTTPError(http.StatusNotFound, "notification not found or no longer pending")
	}
	return h.renderAlertListRefresh(c, projectID, nil, nil)
}

func (h *Handler) ApproveAlert(c echo.Context) error {
	return h.setAlertDecision(c, models.AlertDecisionApproved)
}

func (h *Handler) RejectAlert(c echo.Context) error {
	return h.setAlertDecision(c, models.AlertDecisionRejected)
}

func (h *Handler) DismissAlert(c echo.Context) error {
	return h.setAlertDecision(c, models.AlertDecisionDismissed)
}

func (h *Handler) MarkAlertRead(c echo.Context) error {
	id := c.Param("id")
	ctx := c.Request().Context()

	currentProjectID, _ := h.getCurrentProjectID(c)

	if err := h.mutateAlert(ctx, alertMutationArgs{ProjectID: currentProjectID, AlertID: id, Operation: "read"}); err != nil {
		applog.Infof("[handler] MarkAlertRead error: %v", err)
		return err
	}

	applog.Infof("[handler] MarkAlertRead id=%s", id)

	return h.renderAlertListRefresh(c, currentProjectID, nil, nil)
}

func (h *Handler) MarkAlertsReadBulk(c echo.Context) error {
	ids, err := decodeBulkIDs(c.Request().Body)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	if err := h.runCardBulk(c.Request().Context(), "alerts", "read", projectID, ids); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]int{"updated": len(ids)})
}

func (h *Handler) MarkAllAlertsRead(c echo.Context) error {
	ctx := c.Request().Context()

	currentProjectID, _ := h.getCurrentProjectID(c)

	if err := h.mutateAllAlerts(ctx, currentProjectID, "read_all"); err != nil {
		applog.Infof("[handler] MarkAllAlertsRead error: %v", err)
		return err
	}

	applog.Infof("[handler] MarkAllAlertsRead project=%s", currentProjectID)

	return h.renderAlertListRefresh(c, currentProjectID, nil, nil)
}

func (h *Handler) DeleteAlert(c echo.Context) error {
	id := c.Param("id")
	ctx := c.Request().Context()

	currentProjectID, _ := h.getCurrentProjectID(c)
	if err := h.mutateAlert(ctx, alertMutationArgs{ProjectID: currentProjectID, AlertID: id, Operation: "delete"}); err != nil {
		applog.Infof("[handler] DeleteAlert error: %v", err)
		return err
	}

	applog.Infof("[handler] DeleteAlert id=%s", id)

	if isHTMX(c) {
		return h.renderAlertListRefresh(c, currentProjectID, nil, nil)
	}
	return c.Redirect(http.StatusSeeOther, "/alerts")
}

// GetPendingAlertCount returns the compact project-scoped count used by
// machine clients. It deliberately does not render alert cards.
// @Summary Get pending alert count
// @Description Returns the number of alerts whose decision state is pending for one project without rendering alert cards.
// @Tags alerts
// @Produce json
// @Param project_id query string true "Project ID"
// @Success 200 {object} map[string]int "Pending alert count"
// @Failure 400 {object} ErrorResponse "Project ID is required"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /api/alerts/pending-count [get]
func (h *Handler) GetPendingAlertCount(c echo.Context) error {
	projectID := strings.TrimSpace(c.QueryParam("project_id"))
	if projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project_id required")
	}
	count, err := h.alertSvc.CountPending(c.Request().Context(), projectID)
	if err != nil {
		applog.Infof("[handler] GetPendingAlertCount project=%s error: %v", projectID, err)
		return err
	}
	return c.JSON(http.StatusOK, map[string]int{"count": count})
}

func (h *Handler) DeleteAlertsBulk(c echo.Context) error {
	ids, err := decodeBulkIDs(c.Request().Body)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	if err := h.runCardBulk(c.Request().Context(), "alerts", "delete", projectID, ids); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]int{"deleted": len(ids)})
}

func (h *Handler) DeleteAllAlerts(c echo.Context) error {
	ctx := c.Request().Context()

	currentProjectID, _ := h.getCurrentProjectID(c)

	if err := h.mutateAllAlerts(ctx, currentProjectID, "delete_all"); err != nil {
		applog.Infof("[handler] DeleteAllAlerts error: %v", err)
		return err
	}

	applog.Infof("[handler] DeleteAllAlerts project=%s", currentProjectID)

	return h.renderAlertListRefresh(c, currentProjectID, nil, nil)
}
