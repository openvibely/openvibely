package handler

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
)

const maxWebhookBodySize = 1 << 20 // 1 MB

// --- Inbound webhook endpoint ---

func (h *Handler) HandleWebhookInbound(c echo.Context) error {
	pathToken := c.Param("pathToken")
	if pathToken == "" {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "not found"})
	}

	if h.webhookRepo == nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "not found"})
	}
	if h.taskRepo == nil || h.taskSvc == nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}

	endpoint, err := h.webhookRepo.GetByPathToken(persistence.WithServerMaintenance(c.Request().Context()), pathToken)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}
	if endpoint == nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "not found"})
	}
	if !endpoint.Enabled {
		return c.JSON(http.StatusForbidden, map[string]string{"error": "endpoint disabled"})
	}

	// Read body with size limit
	body, err := io.ReadAll(io.LimitReader(c.Request().Body, maxWebhookBodySize+1))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "failed to read body"})
	}
	if len(body) > maxWebhookBodySize {
		return c.JSON(http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
	}

	// Authenticate with secret if configured
	if endpoint.Secret != "" {
		if !verifyWebhookAuth(c.Request(), endpoint.Secret, body) {
			return c.JSON(http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		}
	}

	// Parse JSON body
	var payload map[string]interface{}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		}
	}
	if payload == nil {
		payload = make(map[string]interface{})
	}

	// Normalize some generic fields
	eventType := extractStringField(payload, "event_type", "type", "action", "event")
	summary := extractStringField(payload, "summary", "description", "message", "text", "title")

	targets := []*models.WebhookEndpoint{endpoint}
	if repo := h.channelMessageRouter.WebhookConnections(); repo != nil {
		targets, err = repo.Deliveries(persistence.WithServerMaintenance(c.Request().Context()), endpoint)
		if err != nil {
			return c.NoContent(500)
		}
	}
	result, err := h.deliverWebhookTasks(c.Request().Context(), targets, webhookEvent{eventType: eventType, summary: summary, raw: string(body)})
	if errors.Is(err, authz.ErrDenied) {
		return c.JSON(http.StatusForbidden, map[string]string{"error": "endpoint access revoked"})
	}
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to create task"})
	}

	if len(targets) > 1 {
		return c.JSON(http.StatusAccepted, map[string]int{"accepted": result.created, "failed": len(targets) - result.created})
	}
	task := result.task
	return c.JSON(http.StatusAccepted, map[string]interface{}{
		"task_id":     task.ID,
		"title":       task.Title,
		"category":    task.Category,
		"priority":    task.Priority,
		"status":      task.Status,
		"created_via": task.CreatedVia,
	})
}

type webhookEvent struct {
	eventType, summary, raw string
	synthetic               bool // Only set by the Test buttons, never inferred from a request payload.
}

type webhookDeliveryResult struct {
	task          *models.Task // Details for the single-project response.
	created       int
	failedToStart int // Already saved, so still counted as created.
}

// Each project commits independently. A failed delivery must not invite a
// retry of tasks already created in other projects.
func (h *Handler) deliverWebhookTasks(ctx context.Context, targets []*models.WebhookEndpoint, event webhookEvent) (webhookDeliveryResult, error) {
	var result webhookDeliveryResult
	failure := authz.ErrDenied
	for _, target := range targets {
		t, err := h.createWebhookTaskFromEndpoint(ctx, target, event)
		if err != nil {
			if !errors.Is(err, authz.ErrDenied) {
				failure = err
			}
			if len(targets) > 1 && !errors.Is(err, service.ErrRouteModelUnavailable) {
				h.reportWebhookFailure(ctx, target, err)
			}
			continue
		}
		result.task = t
		result.created++
		if t.Status == models.StatusFailed {
			result.failedToStart++
		}
	}
	if result.created == 0 {
		return result, failure
	}
	return result, nil
}

func (h *Handler) reportWebhookFailure(ctx context.Context, target *models.WebhookEndpoint, cause error) {
	// Keep request data and provider errors out of project alerts and logs.
	reason := "Task creation failed. Check the task settings in Channels → Routing."
	var httpErr *echo.HTTPError
	switch {
	case errors.Is(cause, authz.ErrDenied):
		reason = "Access denied. Check the webhook's inbound permissions and Run as user."
	case errors.As(cause, &httpErr) && target.AgentDefinitionID != nil:
		reason = "Check that the selected agent is available to this project in Channels → Routing."
	}
	applog.Infof("[webhook] delivery failed endpoint=%s project=%s cause=%T reason=%s", target.ID, target.ProjectID, cause, reason)
	if h.alertSvc == nil {
		return
	}
	alert := &models.Alert{
		ProjectID: target.ProjectID, Type: models.AlertCustom, Severity: models.SeverityError,
		Source: "webhook", Title: "Webhook delivery failed",
		Message: fmt.Sprintf("Webhook %q could not create a task. %s", target.Name, reason),
	}
	if err := h.alertSvc.Create(persistence.WithServerMaintenance(ctx), alert); err != nil {
		applog.Infof("[webhook] could not save delivery alert endpoint=%s project=%s: %v", target.ID, target.ProjectID, err)
	}
}

// webhookTaskPriority maps a stored webhook default priority onto the canonical
// task priority scale (1=Low, 2=Normal, 3=High, 4=Urgent). Legacy endpoints
// persisted before the priority scale was corrected may still store 0, which
// on the canonical scale is treated as no badge and sorts last; remap that
// legacy value to Normal (2) instead of silently producing a badge-less,
// bottom-sorted task.
func webhookTaskPriority(defaultPriority int) int {
	if defaultPriority < 1 || defaultPriority > 4 {
		return 2
	}
	return defaultPriority
}

func (h *Handler) createWebhookTaskFromEndpoint(ctx context.Context, endpoint *models.WebhookEndpoint, event webhookEvent) (*models.Task, error) {
	if h.taskRepo == nil || h.taskSvc == nil {
		return nil, fmt.Errorf("task repository not configured")
	}
	if h.webhookRepo == nil {
		return nil, fmt.Errorf("webhook repository not configured")
	}

	if h.projectAccessSvc != nil {
		userID := endpoint.RunAsUserID
		if userID == "" && h.authMode == auth.AuthModeDisabled {
			userID = models.BootstrapUserID
		}
		if userID == "" {
			return nil, authz.ErrDenied
		}
		var scopeErr error
		kind, id := "webhook", endpoint.ID
		if endpoint.RouteRevision != 0 {
			kind, id = "project", endpoint.ProjectID
		}
		ctx, scopeErr = h.projectAccessSvc.ResourceActor(ctx, kind, id, endpoint.ProjectID, userID)
		if scopeErr != nil {
			return nil, scopeErr
		}
		ctx, scopeErr = h.projectAccessSvc.WebhookRunAs(ctx, endpoint.ProjectID, userID)
		if scopeErr != nil {
			return nil, scopeErr
		}
	}

	if !h.channelMessageRouter.WebhookAllowed(ctx, endpoint.ProjectID, endpoint.ID) {
		return nil, authz.ErrDenied
	}
	defaults := endpoint.TaskDefaults
	account := models.ChannelAccess{Provider: "webhook", ID: endpoint.ID, Name: endpoint.Name}
	if err := h.alertSvc.CheckRouteModelForDelivery(ctx, h.llmConfigRepo, endpoint.ProjectID, account, "", defaults.AgentID); err != nil {
		if errors.Is(err, service.ErrRouteModelUnavailable) {
			applog.Infof("[webhook] configured model unavailable endpoint=%s project=%s", endpoint.ID, endpoint.ProjectID)
		}
		return nil, err
	}
	if defaults.Category == "" {
		defaults.Category = models.CategoryActive
	}
	goal := strings.TrimSpace(defaults.Goal)
	// Keep the original endpoint intact for the transaction's route check.
	action := endpoint.GitAutoAction
	if event.synthetic {
		action = models.GitOff
	}
	if action != models.GitOff && defaults.GitAutoTrigger == models.GitGoal && goal == "" {
		return nil, errors.New("webhook goal is required for the goal achieved trigger")
	}
	task := &models.Task{
		ProjectID:         endpoint.ProjectID,
		Title:             buildWebhookTaskTitle(endpoint, event.eventType, event.summary),
		Category:          defaults.Category,
		Tag:               defaults.Tag,
		Priority:          webhookTaskPriority(endpoint.DefaultPriority),
		Status:            models.StatusPending,
		Prompt:            buildWebhookTaskPrompt(endpoint, event.eventType, event.summary, event.raw),
		CreatedVia:        models.TaskOriginWebhook,
		GitAutoAction:     action,
		GitAutoTrigger:    defaults.GitAutoTrigger,
		MergeTargetBranch: endpoint.MergeTargetBranch,
	}
	if task.GitAutoAction == models.GitCreatePR {
		task.AutoPRTargetURL = defaults.AutoPRTargetURL
	}
	h.applyTaskModel(ctx, task, defaults.AgentID)
	if err := task.NormalizeGitSettings(); err != nil {
		return nil, err
	}

	var callback func(persistence.Tx) error
	var err error
	if endpoint.AgentDefinitionID != nil {
		task.AgentDefinitionID, err = h.resolvePrimaryAgentDefinition(ctx, endpoint.ProjectID, *endpoint.AgentDefinitionID)
		if err != nil {
			return nil, err
		}
	}
	callback = func(tx persistence.Tx) error {
		if err := h.channelMessageRouter.CheckWebhook(ctx, tx, endpoint); err != nil {
			return authz.ErrDenied
		}
		if task.AgentDefinitionID == nil {
			return nil
		}
		return h.webhookRepo.SetTaskAgentAssignmentsInTx(ctx, tx, task.ID, []string{*task.AgentDefinitionID})
	}
	if defaults.DelegateWorkers {
		task.Prompt += delegationRequest
	}
	err = createWebhookTaskWithUniqueTitle(task, func() error {
		if defaults.Swarm != nil {
			_, err := h.swarmSvc.CreateSwarmParent(ctx, task, goal, *defaults.Swarm, callback)
			return err
		}
		return h.taskSvc.CreateWithGoalAndCallback(ctx, task, goal, callback)
	})
	if err != nil {
		return nil, err
	}
	return task, nil
}

func createWebhookTaskWithUniqueTitle(task *models.Task, create func() error) error {
	if err := create(); err != nil {
		if !errors.Is(err, service.ErrDuplicateTask) {
			return err
		}
		baseTitle := task.Title
		// Probe sequential suffixes first so ordinary collisions keep their
		// familiar "(n)" titles. The probe count is fixed, so the cost of a
		// collision does not grow with the project's task history.
		for i := 2; i <= webhookTitleSequentialSuffixLimit; i++ {
			task.Title = fmt.Sprintf("%s (%d)", baseTitle, i)
			if retryErr := create(); retryErr == nil {
				return nil
			} else if !errors.Is(retryErr, service.ErrDuplicateTask) {
				return retryErr
			}
		}
		// Sequential titles are exhausted for this base title. Fall back to
		// random suffixes, which are collision-resistant. The database
		// uniqueness constraint still resolves any concurrent collision.
		for i := 0; i < webhookTitleRandomSuffixAttempts; i++ {
			suffix, randErr := randomWebhookTitleSuffix()
			if randErr != nil {
				return randErr
			}
			task.Title = fmt.Sprintf("%s (%s)", baseTitle, suffix)
			if retryErr := create(); retryErr == nil {
				return nil
			} else if !errors.Is(retryErr, service.ErrDuplicateTask) {
				return retryErr
			}
		}
		return err
	}
	return nil
}

const (
	webhookTitleSequentialSuffixLimit = 100
	webhookTitleRandomSuffixAttempts  = 5
)

func randomWebhookTitleSuffix() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating webhook task title suffix: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// verifyWebhookAuth checks the webhook secret using constant-time comparison.
// Supports X-Webhook-Secret header (direct comparison) and X-Hub-Signature-256 (HMAC).
func verifyWebhookAuth(req *http.Request, secret string, body []byte) bool {
	// Check direct secret header first
	headerSecret := req.Header.Get("X-Webhook-Secret")
	if headerSecret != "" {
		return subtle.ConstantTimeCompare([]byte(headerSecret), []byte(secret)) == 1
	}

	// Check HMAC signature (GitHub-style)
	sig := req.Header.Get("X-Hub-Signature-256")
	if sig != "" {
		sig = strings.TrimPrefix(sig, "sha256=")
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		expected := hex.EncodeToString(mac.Sum(nil))
		return subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) == 1
	}

	// No auth header provided
	return false
}

func extractStringField(payload map[string]interface{}, keys ...string) string {
	var firstBlank string
	for _, key := range keys {
		s, _ := payload[key].(string)
		if strings.TrimSpace(s) != "" {
			return s
		}
		// Preserve the original prompt spacing if every candidate is blank.
		if firstBlank == "" {
			firstBlank = s
		}
	}
	return firstBlank
}

// webhookPlaceholderRe matches template placeholders with optional whitespace
// inside the braces, e.g. {{event_type}} or {{ event_type }}.
var webhookPlaceholderRe = regexp.MustCompile(`\{\{\s*(event_type|summary|name)\s*\}\}`)

// renderWebhookTemplate substitutes known placeholders in tmpl, tolerating
// interior whitespace inside the braces. Unknown placeholders are left as-is.
func renderWebhookTemplate(tmpl, eventType, summary, name string) string {
	return webhookPlaceholderRe.ReplaceAllStringFunc(tmpl, func(m string) string {
		switch webhookPlaceholderRe.FindStringSubmatch(m)[1] {
		case "event_type":
			return eventType
		case "summary":
			return summary
		default:
			return name
		}
	})
}

func buildWebhookTaskTitle(endpoint *models.WebhookEndpoint, eventType, summary string) string {
	if endpoint.TitleTemplate != "" {
		title := strings.TrimSpace(renderWebhookTemplate(endpoint.TitleTemplate, eventType, summary, endpoint.Name))
		if title != "" {
			return title
		}
	}

	// Default title generation. Normalize only title inputs so prompts retain
	// the original event fields and payload.
	eventType = strings.TrimSpace(eventType)
	summary = strings.TrimSpace(summary)
	parts := []string{"Webhook"}
	if name := strings.TrimSpace(endpoint.Name); name != "" {
		parts = []string{name}
	}
	if eventType != "" {
		parts = append(parts, eventType)
	}
	if summary != "" {
		s := summary
		if len(s) > 80 {
			cut := 80
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
			s = s[:cut] + "..."
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ": ")
}

func buildWebhookTaskPrompt(endpoint *models.WebhookEndpoint, eventType, summary, rawJSON string) string {
	var sb strings.Builder

	// System instructions
	if endpoint.SystemInstructions != "" {
		sb.WriteString(endpoint.SystemInstructions)
		sb.WriteString("\n\n")
	}

	// Prompt template or default
	if endpoint.PromptTemplate != "" {
		prompt := renderWebhookTemplate(endpoint.PromptTemplate, eventType, summary, endpoint.Name)
		sb.WriteString(prompt)
		sb.WriteString("\n\n")
	} else {
		sb.WriteString("An inbound webhook event was received. Process the following payload and take appropriate action.\n\n")
		if eventType != "" {
			sb.WriteString(fmt.Sprintf("Event Type: %s\n", eventType))
		}
		if summary != "" {
			sb.WriteString(fmt.Sprintf("Summary: %s\n", summary))
		}
		sb.WriteString("\n")
	}

	// Always embed raw JSON payload
	sb.WriteString("--- Webhook Payload (Raw JSON) ---\n```json\n")
	// Pretty-print if possible
	var prettyJSON json.RawMessage
	if err := json.Unmarshal([]byte(rawJSON), &prettyJSON); err == nil {
		if pretty, err := json.MarshalIndent(prettyJSON, "", "  "); err == nil {
			sb.Write(pretty)
		} else {
			sb.WriteString(rawJSON)
		}
	} else {
		sb.WriteString(rawJSON)
	}
	sb.WriteString("\n```\n")

	return sb.String()
}

// --- CRUD handlers ---

type webhookDetailResponse struct {
	TaskDefaults       models.WebhookTaskDefaults `json:"task_defaults"`
	ID                 string                     `json:"id"`
	ProjectID          string                     `json:"project_id"`
	Name               string                     `json:"name"`
	Enabled            bool                       `json:"enabled"`
	PathToken          string                     `json:"path_token"`
	Secret             string                     `json:"secret"`
	SystemInstructions string                     `json:"system_instructions"`
	TitleTemplate      string                     `json:"title_template"`
	PromptTemplate     string                     `json:"prompt_template"`
	DefaultPriority    int                        `json:"default_priority"`
	GitAutoAction      string                     `json:"git_auto_action"`
	MergeTargetBranch  string                     `json:"merge_target_branch"`
	AgentDefinitionID  *string                    `json:"agent_definition_id"`
}

func (h *Handler) HandleWebhookDetail(c echo.Context) error {
	if h.webhookRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "webhook repository not configured")
	}

	projectID := strings.TrimSpace(c.QueryParam("project_id"))
	if projectID == "" {
		var err error
		projectID, err = h.getCurrentProjectID(c)
		if err != nil || projectID == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "project not found")
		}
	}

	w, err := h.webhookRepo.GetByIDForProject(c.Request().Context(), c.Param("id"), projectID)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to load webhook")
	}
	if w == nil {
		return echo.NewHTTPError(http.StatusNotFound, "webhook not found")
	}

	return c.JSON(http.StatusOK, webhookDetailResponse{
		TaskDefaults:       w.TaskDefaults,
		ID:                 w.ID,
		ProjectID:          w.ProjectID,
		Name:               w.Name,
		Enabled:            w.Enabled,
		PathToken:          w.PathToken,
		Secret:             w.Secret,
		SystemInstructions: w.SystemInstructions,
		TitleTemplate:      w.TitleTemplate,
		PromptTemplate:     w.PromptTemplate,
		DefaultPriority:    w.DefaultPriority,
		GitAutoAction:      w.GitAutoAction,
		MergeTargetBranch:  w.MergeTargetBranch,
		AgentDefinitionID:  w.AgentDefinitionID,
	})
}

func (h *Handler) HandleWebhookCreate(c echo.Context) error {
	if h.webhookRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "webhook repository not configured")
	}

	projectID := strings.TrimSpace(c.FormValue("project_id"))
	if projectID == "" {
		projectID = strings.TrimSpace(c.QueryParam("project_id"))
	}
	if projectID == "" {
		var err error
		projectID, err = h.getCurrentProjectID(c)
		if err != nil || projectID == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "project not found")
		}
	}
	if h.projectSvc != nil {
		p, err := h.projectSvc.GetByID(c.Request().Context(), projectID)
		if err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "failed to resolve project")
		}
		if p == nil {
			return echo.NewHTTPError(http.StatusBadRequest, "project not found")
		}
	}

	args := webhookMutationArgs{ProjectID: projectID, Form: parseWebhookEndpointForm(c)}
	// Only accept a complete preview from the create request body. Older clients
	// omit both fields and the repository generates credentials as usual.
	args.PathToken = c.Request().PostFormValue("path_token")
	args.Secret = c.Request().PostFormValue("secret")
	w, err := actWebhookCreate(h, c.Request().Context(), args)
	if err != nil {
		return err
	}

	if isHTMX(c) {
		return triggerChannelsRefresh(c)
	}
	return c.JSON(http.StatusCreated, w)
}

func (h *Handler) HandleWebhookUpdate(c echo.Context) error {
	if h.webhookRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "webhook repository not configured")
	}

	id := c.Param("id")
	projectID, projectErr := h.getCurrentProjectID(c)
	if projectErr != nil {
		return projectErr
	}
	w, err := actWebhookUpdate(h, c.Request().Context(), webhookMutationArgs{
		ProjectID: projectID, WebhookID: id, Form: parseWebhookEndpointForm(c),
		Secret: c.Request().PostFormValue("replacement_secret"),
	})
	if err != nil {
		return err
	}

	if isHTMX(c) {
		return triggerChannelsRefresh(c)
	}
	return c.JSON(http.StatusOK, w)
}

func (h *Handler) HandleWebhookBulkDelete(c echo.Context) error {
	if h.webhookRepo == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "webhook repository not configured")
	}
	ids, err := decodeBulkIDs(c.Request().Body)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	if err := h.runCardBulk(c.Request().Context(), "webhooks", "delete", projectID, ids); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]int{"deleted": len(ids)})
}

func (h *Handler) HandleWebhookDelete(c echo.Context) error {
	if h.webhookRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "webhook repository not configured")
	}

	id := c.Param("id")
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	endpoint, err := h.webhookRepo.GetByID(c.Request().Context(), id)
	if err != nil {
		return err
	}
	if endpoint == nil {
		return echo.NewHTTPError(http.StatusNotFound, "webhook not found")
	}
	if err := h.runCardBulk(c.Request().Context(), "webhooks", "delete", projectID, []string{id}); err != nil {
		return err
	}

	if isHTMX(c) {
		return triggerChannelsRefresh(c)
	}
	return c.NoContent(http.StatusOK)
}

func (h *Handler) HandleWebhookRotateSecret(c echo.Context) error {
	if h.webhookRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "webhook repository not configured")
	}

	id := c.Param("id")
	projectID, projectErr := h.getCurrentProjectID(c)
	if projectErr != nil {
		return projectErr
	}
	newSecret, err := actWebhookRotate(h, c.Request().Context(), webhookMutationArgs{ProjectID: projectID, WebhookID: id})
	if err != nil {
		if errors.Is(err, persistence.ErrWebhookNotFound) || isActionNotFound(err) {
			return echo.NewHTTPError(http.StatusNotFound, "webhook not found")
		}
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to rotate secret")
	}

	if isHTMX(c) {
		return triggerChannelsRefresh(c)
	}
	return c.JSON(http.StatusOK, map[string]string{"secret": newSecret})
}

const webhookTestStartupWarning = `<div class="text-error">Test task saved but failed to start. See the task for details.</div>`

func (h *Handler) HandleWebhookTest(c echo.Context) error {
	if h.webhookRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "webhook repository not configured")
	}

	id := c.Param("id")
	projectID, projectErr := h.getCurrentProjectID(c)
	if projectErr != nil {
		return projectErr
	}
	task, err := actWebhookTest(h, c.Request().Context(), webhookMutationArgs{ProjectID: projectID, WebhookID: id})
	if err != nil {
		return err
	}

	if task.Status == models.StatusFailed {
		if isHTMX(c) {
			return c.HTML(http.StatusOK, webhookTestStartupWarning)
		}
		return c.JSON(http.StatusAccepted, map[string]string{"task_id": task.ID, "status": string(task.Status)})
	}
	if isHTMX(c) {
		return c.HTML(http.StatusOK, `<div class="flex items-center gap-2 text-success"><span>Test task created!</span></div>`)
	}
	return c.JSON(http.StatusAccepted, map[string]string{"task_id": task.ID})
}

type webhookEndpointForm struct {
	TaskDefaults         models.WebhookTaskDefaults
	PreserveInstructions bool
	Name                 string
	Enabled              bool
	SystemInstructions   string
	TitleTemplate        string
	PromptTemplate       string
	DefaultPriority      int
	GitAutoAction        string
	AutoPRTarget         string
	MergeTargetBranch    string
	AgentDefinitionID    string
}

func parseWebhookEndpointForm(c echo.Context) webhookEndpointForm {
	post, _ := c.FormParams()
	agent := c.FormValue("agent_definition_id")
	if !post.Has("agent_definition_id") {
		// Older forms submitted ordered agent IDs as CSV or repeated parameters.
		agent, _, _ = strings.Cut(c.FormValue("agent_ids"), ",")
	}
	return webhookEndpointForm{
		PreserveInstructions: !post.Has("system_instructions"),
		TaskDefaults: models.WebhookTaskDefaults{
			Goal:            strings.TrimSpace(c.FormValue("goal")),
			Category:        models.TaskCategory(c.FormValue("category")),
			Tag:             models.TaskTag(c.FormValue("tag")),
			AgentID:         strings.TrimSpace(c.FormValue("agent_id")),
			GitAutoTrigger:  c.FormValue("git_auto_trigger"),
			Swarm:           parseSwarmOptions(c),
			DelegateWorkers: c.FormValue("swarm_mode") == models.DynamicSwarm,
		},
		Name:               strings.TrimSpace(c.FormValue("name")),
		Enabled:            c.FormValue("enabled") == "true" || c.FormValue("enabled") == "1" || c.FormValue("enabled") == "on",
		SystemInstructions: strings.TrimSpace(c.FormValue("system_instructions")),
		TitleTemplate:      strings.TrimSpace(c.FormValue("title_template")),
		PromptTemplate:     strings.TrimSpace(c.FormValue("prompt_template")),
		DefaultPriority:    parseIntClamped(c.FormValue("default_priority"), 1, 4),
		GitAutoAction:      strings.TrimSpace(c.FormValue("git_auto_action")),
		AutoPRTarget:       strings.TrimSpace(c.FormValue("auto_pr_target")),
		MergeTargetBranch:  strings.TrimSpace(c.FormValue("merge_target_branch")),
		AgentDefinitionID:  strings.TrimSpace(agent),
	}
}

func (h *Handler) applyWebhookEndpointForm(ctx context.Context, w *models.WebhookEndpoint, form webhookEndpointForm) error {
	agent, err := h.resolvePrimaryAgentDefinition(ctx, w.ProjectID, form.AgentDefinitionID)
	if err != nil {
		return statusErr(http.StatusBadRequest, "invalid webhook agent assignment")
	}
	d := form.TaskDefaults
	if d.Category == "" {
		d.Category = models.CategoryActive
	}
	if d.Category != models.CategoryActive && d.Category != models.CategoryBacklog {
		return statusErr(http.StatusBadRequest, "invalid webhook task category")
	}
	tag, err := models.NormalizeTaskTag(string(d.Tag))
	if err != nil {
		return statusErr(http.StatusBadRequest, err.Error())
	}
	d.Tag = tag
	if len(d.Goal) > service.MaxTaskGoalLength {
		return statusErr(http.StatusBadRequest, service.ErrTaskGoalTooLong.Error())
	}
	git := models.Task{GitAutoTrigger: d.GitAutoTrigger, GitAutoAction: form.GitAutoAction, MergeTargetBranch: form.MergeTargetBranch}
	if !git.HasGitAutomation() {
		git.MergeTargetBranch = ""
	}
	if err := git.NormalizeGitSettings(); err != nil {
		return statusErr(http.StatusBadRequest, err.Error())
	}
	if git.HasGitAutomation() && git.GitAutoTrigger == models.GitGoal && d.Goal == "" {
		return statusErr(http.StatusBadRequest, "Set a task goal for the Goal achieved trigger.")
	}
	if sw := d.Swarm; sw != nil {
		if sw.MaxWorkers < 1 || sw.MaxWorkers > 8 {
			return statusErr(http.StatusBadRequest, "Workers must be between 1 and 8.")
		}
		if err := models.ValidateWorkerIsolation(sw.WorkerIsolation); err != nil {
			return statusErr(http.StatusBadRequest, err.Error())
		}
		if !sw.MergerEnabled && git.HasGitAutomation() {
			return statusErr(http.StatusBadRequest, models.ErrGitRequiresMerger.Error())
		}
	}
	// Only the saved endpoint can set a destination. Never accept a repository
	// URL from the form or from an inbound delivery.
	d.AutoPRTargetURL = nil
	if git.GitAutoAction == models.GitCreatePR {
		d.AutoPRTargetURL, err = h.resolveAutoPRTarget(ctx, w.ProjectID, form.AutoPRTarget, w.TaskDefaults.AutoPRTargetURL)
		if err != nil {
			return err
		}
	}
	d.GitAutoTrigger = git.GitAutoTrigger
	w.AgentDefinitionID = agent
	w.TaskDefaults = d
	w.GitAutoAction = git.GitAutoAction
	w.MergeTargetBranch = git.MergeTargetBranch
	if form.Name != "" {
		w.Name = form.Name
	}
	w.Enabled = form.Enabled
	if !form.PreserveInstructions {
		w.SystemInstructions = form.SystemInstructions
	}
	w.TitleTemplate = form.TitleTemplate
	w.PromptTemplate = form.PromptTemplate
	w.DefaultPriority = form.DefaultPriority
	return nil
}

func (h *Handler) validateWebhookModel(ctx context.Context, id string) error {
	switch id {
	case "", models.TaskModelDefault, models.TaskModelAuto:
		return nil
	}
	if h.llmConfigRepo == nil {
		return statusErr(http.StatusServiceUnavailable, "Model catalog unavailable.")
	}
	_, err := service.RouteModel(ctx, h.llmConfigRepo, id)
	if errors.Is(err, service.ErrRouteModelUnavailable) {
		return statusErr(http.StatusBadRequest, "Unknown webhook model.")
	}
	return err
}
