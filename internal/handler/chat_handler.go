package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/pages"
)

const (
	chatUIWindowLimitDefault = 5
	chatUIWindowLimitMax     = 100
)

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (h *Handler) Chat(c echo.Context) error {
	isHTMX := isHTMX(c)
	applog.Debugf("[handler] Chat requested htmx=%v", isHTMX)

	agents, err := h.llmConfigRepo.ListPickerOptions(c.Request().Context())
	if err != nil {
		applog.Infof("[handler] Chat error listing model picker options: %v", err)
		return err
	}

	currentProjectID, _ := h.getCurrentProjectID(c)

	limit := parseThreadWindowLimit(c.QueryParam("limit"), chatUIWindowLimitDefault, chatUIWindowLimitMax)
	beforeExecID := strings.TrimSpace(c.QueryParam("before"))
	chatHistory, hasEarlier, err := h.loadChatExecutionWindow(c.Request().Context(), currentProjectID, beforeExecID, limit)
	historyLoaded := err == nil
	if err != nil {
		applog.Infof("[handler] Chat error loading chat history: %v", err)
		// Continue even if history load fails - just show empty chat
		chatHistory = []models.Execution{}
		hasEarlier = false
	}

	if targetID := strings.TrimSpace(c.QueryParam("approval_execution_id")); targetID != "" && beforeExecID == "" {
		target, targetErr := h.loadDisplayExecution(c.Request().Context(), targetID)
		if targetErr == nil && target != nil {
			owner, ownerErr := h.taskRepo.GetByID(c.Request().Context(), target.TaskID)
			if ownerErr == nil && owner != nil && owner.ProjectID == currentProjectID && owner.Category == models.CategoryChat {
				older, more, loadErr := h.loadChatExecutionWindow(c.Request().Context(), currentProjectID, target.ID, limit)
				if loadErr == nil {
					chatHistory = append(older, *target)
					hasEarlier = more
				}
			}
		}
	}
	chatAttachmentsByExec := h.loadChatAttachmentsForExecutions(c.Request().Context(), chatHistory, "Chat")

	pendingInputs := []models.ThreadInput{}
	pendingLoaded := true
	if h.threadInputRepo != nil && currentProjectID != "" {
		if inputs, inputErr := h.threadInputRepo.ListPendingForChat(c.Request().Context(), currentProjectID); inputErr == nil {
			pendingInputs = inputs
		} else {
			pendingLoaded = false
			applog.Infof("[handler] Chat error loading pending inputs: %v", inputErr)
		}
	}

	latestPlanComplete := chatHistoryHasPlanCompletion(chatHistory)

	if beforeExecID != "" {
		return render(c, http.StatusOK, pages.ChatEarlierMessages(chatHistory, chatAttachmentsByExec, currentProjectID, hasEarlier, limit))
	}
	defaultAgentID, err := h.projectRepo.GetDefaultAgentConfigID(c.Request().Context(), currentProjectID)
	if err != nil {
		return err
	}
	inputRequests, err := h.chatInputRequestEvents(c.Request().Context(), currentProjectID)
	if err != nil {
		applog.Infof("[handler] Chat error loading input requests: %v", err)
		// A partial refresh must not replace live cards with an incomplete snapshot.
		if isHTMX {
			return echo.NewHTTPError(http.StatusServiceUnavailable, "Unable to refresh Chat questions. Try again.")
		}
		inputRequests = nil
	}

	// Empty desktop Chat is a destination-aware draft, even before remote
	// repository identities arrive. Existing conversations never enter this path.
	if h.desktopMode && historyLoaded && pendingLoaded && !hasEarlier && len(chatHistory) == 0 && len(pendingInputs) == 0 && len(inputRequests) == 0 && err == nil {
		if handled, renderErr := h.renderEmptyDesktopChat(c, currentProjectID, agents); handled {
			return renderErr
		}
	}

	// History restores need a title and the current chat, including fresh draft bindings.
	restore := c.Request().Header.Get("HX-History-Restore-Request") == "true"
	if isHTMX || restore {
		content := pages.ChatContent(agents, chatHistory, currentProjectID, chatAttachmentsByExec, pendingInputs, inputRequests, latestPlanComplete, hasEarlier, limit, optionalString(defaultAgentID))
		if restore {
			return renderHistory(c, "Chat", templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
				return content.Render(templateui.WithChatScripts(ctx, c.Request().Header, true), w)
			}))
		}
		return render(c, http.StatusOK, content)
	}

	projects, _ := h.projectSvc.ListSelectorOptions(c.Request().Context())
	return render(c, http.StatusOK, pages.Chat(projects, currentProjectID, agents, chatHistory, chatAttachmentsByExec, pendingInputs, inputRequests, latestPlanComplete, hasEarlier, limit, optionalString(defaultAgentID)))
}

// renderEmptyDesktopChat is shared by page loads and Clear Chat so both create
// a draft that can receive destination catalog updates.
func (h *Handler) renderEmptyDesktopChat(c echo.Context, currentProjectID string, agents []models.LLMConfig) (bool, error) {
	if !h.desktopMode {
		return false, nil
	}
	project, projectErr := h.projectSvc.GetByID(c.Request().Context(), currentProjectID)
	if projectErr == nil && project != nil {
		for _, group := range h.sharedProjects(c.Request().Context(), h.remoteServerGroups(c.Request().Context())) {
			for _, member := range group.Members {
				if member.ID == currentProjectID {
					return true, h.sharedProjectChat(c, &group)
				}
			}
		}
		choices := []models.Project{*project}
		if isHTMX(c) {
			return true, render(c, http.StatusOK, pages.SharedChatContent(agents, currentProjectID, choices))
		}
		projects, _ := h.projectSvc.ListSelectorOptions(c.Request().Context())
		return true, render(c, http.StatusOK, pages.SharedChat(projects, currentProjectID, agents, choices))
	}
	return false, nil
}

func parseThreadWindowLimit(raw string, defaultLimit, maxLimit int) int {
	limit := defaultLimit
	if raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	return limit
}

func trimExecutionWindow(rows []models.Execution, limit int) ([]models.Execution, bool) {
	if limit <= 0 || len(rows) <= limit {
		return rows, false
	}
	return rows[len(rows)-limit:], true
}

func executionIDs(executions []models.Execution) []string {
	execIDs := make([]string, len(executions))
	for i, exec := range executions {
		execIDs[i] = exec.ID
	}
	return execIDs
}

func (h *Handler) loadChatExecutionWindow(ctx context.Context, projectID, beforeExecID string, limit int) ([]models.Execution, bool, error) {
	if store, ok := h.execRepo.(interface {
		ListDisplayExecutions(context.Context, string, string, string, int, int) ([]models.Execution, bool, error)
	}); ok {
		return store.ListDisplayExecutions(ctx, projectID, "", beforeExecID, limit, 1024*1024)
	}
	queryLimit := limit + 1
	var rows []models.Execution
	var err error
	if beforeExecID != "" {
		rows, err = h.execRepo.ListChatHistoryBefore(ctx, projectID, beforeExecID, queryLimit)
	} else {
		rows, err = h.execRepo.ListChatHistory(ctx, projectID, queryLimit)
	}
	if err != nil {
		return nil, false, err
	}
	visible, hasEarlier := trimExecutionWindow(rows, limit)
	return visible, hasEarlier, nil
}

// loadTaskThreadAttachmentsForExecutions loads per-message attachments of a
// task thread from task_attachments for display.
func (h *Handler) loadTaskThreadAttachmentsForExecutions(ctx context.Context, executions []models.Execution, label string) map[string][]models.ChatAttachment {
	result := make(map[string][]models.ChatAttachment)
	if h.attachmentRepo == nil {
		return result
	}
	byExec, err := h.attachmentRepo.ListByExecutionIDs(ctx, executionIDs(executions))
	if err != nil {
		applog.Infof("[handler] %s error loading attachments: %v", label, err)
		return result
	}
	for execID, attachments := range byExec {
		for _, att := range attachments {
			result[execID] = append(result[execID], models.MessageAttachmentFromTask(att))
		}
	}
	return result
}

// loadMessageAttachmentsForTask picks the attachment store from the task's
// persisted conversation type.
func (h *Handler) loadMessageAttachmentsForTask(ctx context.Context, task *models.Task, executions []models.Execution, label string) map[string][]models.ChatAttachment {
	if service.IsTaskThread(task) {
		return h.loadTaskThreadAttachmentsForExecutions(ctx, executions, label)
	}
	return h.loadChatAttachmentsForExecutions(ctx, executions, label)
}

func (h *Handler) loadChatAttachmentsForExecutions(ctx context.Context, executions []models.Execution, label string) map[string][]models.ChatAttachment {
	execIDs := executionIDs(executions)
	chatAttachmentsByExec, err := h.chatAttachmentRepo.ListByExecutionIDs(ctx, execIDs)
	if err != nil {
		applog.Infof("[handler] %s error loading attachments: %v", label, err)
		return make(map[string][]models.ChatAttachment)
	}
	return chatAttachmentsByExec
}

func (h *Handler) ChatSend(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil || projectID == "" {
		return echo.NewHTTPError(http.StatusInternalServerError, "no project available")
	}
	out, err := actChatSend(h, h.actionCtx(c), chatSendArgs{ScheduleTimezone: c.FormValue("schedule_timezone"), ProjectID: projectID, Message: c.FormValue("message"), AgentID: c.FormValue("agent_id"), ChatMode: c.FormValue("chat_mode"), SessionID: c.FormValue("attachment_session_id"), Effort: parseEffortForm(c)})
	if err != nil {
		if ok, response := noModelsResponse(c, err); ok {
			return response
		}
		var status *echo.HTTPError
		if errors.As(err, &status) && status.Code == http.StatusServiceUnavailable {
			c.Response().Header().Set("Retry-After", "30")
		}
		return err
	}
	if q := out.Queued; q != nil {
		return render(c, http.StatusOK, components.ChatQueuedInputRowOOB(q.ID, out.Message, components.ChatQueuedSteerEndpoint(*q), q.AttachmentSessionID != "", q.RunExecutionID, q.AuthorName))
	}
	return render(c, http.StatusOK, templ.Join(components.ChatFollowupResponse(out.Message, out.Execution.ID, "chat-messages", "", false, out.Attachments, projectID, *out.Execution), components.ChatComposerActionButtonOOB("chat-form-primary-action", "/chat/stop?project_id="+projectID, true, out.Execution.ID)))
}

type chatSendArgs struct {
	ScheduleTimezone string
	ProjectID        string
	Message          string `remote:"raw"`
	AgentID          string
	ChatMode         string
	SessionID        string
	Effort           effortForm
}

var actChatSend = defineAction("chat.send", func(h *Handler, ctx context.Context, a chatSendArgs) (string, authz.Permission, error) {
	return editProject(h, ctx, a.ProjectID)
}, func(h *Handler, ctx context.Context, a chatSendArgs) (threadSendResult, error) {
	message := a.Message
	agentID := a.AgentID
	chatMode := models.NormalizeChatMode(a.ChatMode)
	sessionID := a.SessionID
	if sessionID != "" && !isValidPendingAttachmentSessionID(sessionID) {
		return threadSendResult{}, echo.NewHTTPError(http.StatusBadRequest, "invalid attachment session ID")
	}

	if message == "" {
		return threadSendResult{}, echo.NewHTTPError(http.StatusBadRequest, "message is required")
	}

	message, mentionErr := h.canonicalTaskMentions(ctx, a.ProjectID, message)
	if mentionErr != nil {
		return threadSendResult{}, mentionErr
	}
	applog.Infof("[handler] ChatSend message=%q agent_id=%s chat_mode=%s", message, agentID, chatMode)

	if err := h.requireModels(ctx); err != nil {
		return threadSendResult{}, err
	}
	projectID := a.ProjectID
	hasImages := hasPendingImages(sessionID)
	// Select agent (auto, project default, or explicit).
	agent, err := h.selectTaskAgent(ctx, projectID, agentID, message, hasImages)
	if err != nil {
		applog.Infof("[handler] ChatSend agent selection error: %v", err)
		return threadSendResult{}, echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	if err := h.applyEffort(ctx, "", agent, a.Effort); err != nil {
		return threadSendResult{}, err
	}

	// Note: Interactive chat intentionally bypasses task worker capacity checks.
	// Task worker limits (per-project/per-model) only gate task execution, not chat.
	// This ensures the chat orchestrator remains responsive even when all task workers are busy.

	activeChatExec, err := h.execRepo.FindLatestActiveChatExecution(ctx, projectID)
	if err != nil {
		applog.Infof("[handler] ChatSend error checking active chat turn: %v", err)
		return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to check chat queue")
	}

	queue := func(activeID string) (threadSendResult, error) {
		if h.threadInputRepo == nil {
			return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "chat input queue is unavailable")
		}
		queued := &models.ThreadInput{
			ScheduleTimezone:    a.ScheduleTimezone,
			BindActiveTurn:      true,
			Scope:               models.ThreadInputScopeChat,
			ProjectID:           projectID,
			RunExecutionID:      activeID,
			AgentConfigID:       agent.ID,
			ReasoningEffort:     agent.ReasoningEffort,
			ServiceTier:         agent.EffectiveServiceTier(),
			InputMode:           models.ThreadInputModeQueued,
			InputStatus:         models.ThreadInputPending,
			Content:             message,
			AttachmentSessionID: sessionID,
			ChatMode:            chatMode,
		}
		if err := h.threadInputRepo.CreateQueued(ctx, queued); err != nil {
			applog.Infof("[handler] ChatSend error creating queued input: %v", err)
			if cleanupErr := h.cleanupUnpublishedPendingAttachmentSession(ctx, sessionID); cleanupErr != nil {
				applog.Infof("[handler] ChatSend error cleaning unpublished attachment session %s: %v", sessionID, cleanupErr)
			}
			return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to queue chat message")
		}
		if h.chatBroadcaster != nil {
			h.publishChatEvent(events.ChatEvent{
				ActorUserID:    models.ActorUserID(ctx),
				Type:           events.ChatNewMessage,
				ProjectID:      projectID,
				ExecID:         queued.ID,
				Message:        message,
				Source:         "web",
				AgentName:      agent.Name,
				Queued:         true,
				HasAttachments: queued.AttachmentSessionID != "",
			})
		}
		h.promoteChatIfIdleAfterInsert(ctx, queued)
		return threadSendResult{Queued: queued, Message: message}, nil
	}
	if activeChatExec != nil {
		return queue(activeChatExec.ID)
	}
	// Create a task record for the chat message (required for execution tracking)
	selectedAgentID := agent.ID
	chatTitle := fmt.Sprintf("Chat %s: %s", time.Now().Format("15:04:05.000"), chatTitlePreview(message))
	task := &models.Task{
		ProjectID: projectID,
		Title:     chatTitle,
		Prompt:    message,
		Status:    models.StatusPending,
		Category:  models.CategoryChat,
		AgentID:   &selectedAgentID,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		applog.Infof("[handler] ChatSend error creating task: %v", err)
		if cleanupErr := h.cleanupUnpublishedPendingAttachmentSession(ctx, sessionID); cleanupErr != nil {
			applog.Infof("[handler] ChatSend error cleaning unpublished attachment session %s after task create failure: %v", sessionID, cleanupErr)
		}
		return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to create chat task")
	}
	claimed, err := h.taskRepo.ClaimTask(ctx, task.ID)
	if err != nil || !claimed {
		if err == nil {
			err = fmt.Errorf("chat task was not claimable")
		}
		applog.Infof("[handler] ChatSend error claiming chat task=%s: %v", task.ID, err)
		if delErr := h.taskRepo.Delete(ctx, task.ID); delErr != nil {
			applog.Infof("[handler] ChatSend error cleaning up unclaimed chat task=%s: %v", task.ID, delErr)
		}
		if cleanupErr := h.cleanupUnpublishedPendingAttachmentSession(ctx, sessionID); cleanupErr != nil {
			applog.Infof("[handler] ChatSend error cleaning unpublished attachment session %s after claim failure: %v", sessionID, cleanupErr)
		}
		return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to start chat task")
	}

	// Create execution record for immediate streaming delivery.
	execStatus := models.ExecRunning
	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        execStatus,
		PromptSent:    message,
	}
	if err := h.execRepo.Create(persistence.WithChatAdmission(ctx, projectID), exec); err != nil {
		if delErr := h.taskRepo.Delete(context.WithoutCancel(ctx), task.ID); delErr != nil {
			applog.Infof("[handler] ChatSend error cleaning up chat task=%s after execution create failure: %v", task.ID, delErr)
		}
		var busy *persistence.ChatBusyError
		if errors.As(err, &busy) {
			return queue(busy.ActiveID)
		}
		applog.Infof("[handler] ChatSend error creating execution: %v", err)
		if cleanupErr := h.cleanupUnpublishedPendingAttachmentSession(ctx, sessionID); cleanupErr != nil {
			applog.Infof("[handler] ChatSend error cleaning unpublished attachment session %s after execution create failure: %v", sessionID, cleanupErr)
		}
		return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to create execution")
	}

	applog.Infof("[handler] ChatSend created exec=%s for chat message status=%s", exec.ID, exec.Status)
	// Broadcast new message event so other tabs/clients update in real-time
	if h.chatBroadcaster != nil {
		h.publishChatEvent(events.ChatEvent{
			ActorUserID: models.ActorUserID(ctx),
			Type:        events.ChatNewMessage,
			AuthorName:  exec.AuthorName,
			ProjectID:   projectID,
			ExecID:      exec.ID,
			TaskID:      task.ID,
			Message:     message,
			Source:      "web",
			AgentName:   agent.Name,
		})
	}

	// Handle file attachments if present
	var attachmentContext string
	var imageAttachments []models.Attachment
	var chatAttachments []models.ChatAttachment
	if sessionID != "" {
		applog.Infof("[handler] ChatSend processing attachments for session=%s", sessionID)
		var attErr error
		attachmentContext, imageAttachments, chatAttachments, attErr = h.processAttachmentsWithReturn(ctx, sessionID, exec.ID)
		if attErr != nil {
			applog.Infof("[handler] ChatSend error processing attachments: %v", attErr)
			message = message + fmt.Sprintf("\n\n⚠️ Attachment processing error: %v", attErr)
		}
	}

	// Load recent chat history and filter for conversation context
	chatHistory, err := h.execRepo.ListChatHistory(persistence.WithModelHistory(ctx, agent.Provider), projectID, chatHistoryLimit)
	if err != nil {
		applog.Infof("[handler] ChatSend error loading chat history: %v", err)
		chatHistory = []models.Execution{}
	}
	priorHistory := filterChatHistory(chatHistory, exec.ID)

	// Build request-local context and spawn the LLM processing goroutine. Live
	// project catalogs are discovered through runtime tools instead of being
	// embedded in every Chat request.
	workDir := h.resolveWorkDir(ctx, projectID)

	if err := h.startStreamingResponse(ctx, streamingResponseParams{
		ScheduleTimezone:  a.ScheduleTimezone,
		ExecID:            exec.ID,
		TaskID:            task.ID,
		Message:           message,
		Agent:             *agent,
		ChatHistory:       priorHistory,
		ProjectID:         projectID,
		PrincipalID:       principalIDFromContext(ctx),
		AttachmentContext: attachmentContext,
		WorkDir:           workDir,
		ImageAttachments:  imageAttachments,
		IsTaskFollowup:    false,
		ChatMode:          chatMode,
		Surface:           chatcontrol.SurfaceWeb,
	}); err != nil {
		return threadSendResult{}, echo.NewHTTPError(http.StatusServiceUnavailable, err.Error())
	}
	return threadSendResult{Task: task, Execution: exec, Message: message, Attachments: chatAttachments}, nil
})

func (h *Handler) ChatStop(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil || projectID == "" {
		return echo.NewHTTPError(http.StatusInternalServerError, "no project available")
	}
	out, err := actChatStop(h, h.actionCtx(c), chatStopArgs{ProjectID: projectID, ExpectedTurnID: c.QueryParam("expected_turn_id")})
	if err != nil {
		return err
	}
	if isHTMX(c) {
		return render(c, http.StatusOK, components.ChatComposerActionButtonOOB("chat-form-primary-action", "/chat/stop?project_id="+projectID, out.ExecutionID != "", out.ExecutionID))
	}
	return c.NoContent(http.StatusNoContent)
}

type chatStopArgs struct{ ProjectID, ExpectedTurnID string }
type chatStopResult struct{ ExecutionID string }

var actChatStop = defineAction("chat.stop", func(h *Handler, ctx context.Context, a chatStopArgs) (string, authz.Permission, error) {
	return editProject(h, ctx, a.ProjectID)
}, func(h *Handler, ctx context.Context, a chatStopArgs) (chatStopResult, error) {
	active, err := h.execRepo.FindLatestActiveChatExecution(ctx, a.ProjectID)
	if err != nil {
		return chatStopResult{}, statusErr(http.StatusInternalServerError, "failed to check active response")
	}
	if active == nil {
		return chatStopResult{}, nil
	}
	if a.ExpectedTurnID != "" && a.ExpectedTurnID != active.ID {
		return chatStopResult{active.ID}, nil
	}
	task, cutoff, err := h.taskSvc.ObserveTaskCancellation(ctx, active.TaskID)
	if err != nil || task == nil {
		return chatStopResult{}, statusErr(http.StatusInternalServerError, "failed to load active response")
	}
	latest, err := h.execRepo.FindLatestActiveChatExecution(ctx, a.ProjectID)
	if err != nil {
		return chatStopResult{}, statusErr(http.StatusInternalServerError, "failed to recheck active response")
	}
	if latest == nil {
		return chatStopResult{}, nil
	}
	if latest.ID != active.ID {
		return chatStopResult{latest.ID}, nil
	}
	if err := h.taskSvc.CancelTaskObserved(ctx, task, cutoff); err != nil {
		return chatStopResult{}, statusErr(http.StatusBadRequest, err.Error())
	}
	// Keep chat backing tasks hidden from the board after the shared cancellation.
	if err := h.taskRepo.UpdateCategory(ctx, active.TaskID, models.CategoryChat); err != nil {
		return chatStopResult{}, statusErr(http.StatusInternalServerError, "failed to preserve chat history")
	}
	h.cancelActiveExecutionsAndPublish(ctx, active.TaskID, "ChatStop", cutoff)
	return chatStopResult{}, nil
})

func (h *Handler) ChatComposerAction(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil || projectID == "" {
		applog.Infof("[handler] ChatComposerAction error getting project: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "no project available")
	}
	activeChatExec, err := h.execRepo.FindLatestActiveChatExecution(c.Request().Context(), projectID)
	if err != nil {
		applog.Infof("[handler] ChatComposerAction error checking active chat turn: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to check active response")
	}
	activeTurnID := ""
	if activeChatExec != nil {
		activeTurnID = activeChatExec.ID
	}
	return render(c, http.StatusOK, components.ChatComposerActionButtonOOB("chat-form-primary-action", "/chat/stop?project_id="+projectID, activeChatExec != nil, activeTurnID))
}

func (h *Handler) ChatSteer(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil || projectID == "" {
		return echo.NewHTTPError(http.StatusInternalServerError, "no project available")
	}
	input, err := actChatSteer(h, h.actionCtx(c), chatSteerArgs{ProjectID: projectID, Message: c.FormValue("message"), ChatMode: c.FormValue("chat_mode"), ExpectedTurnID: c.FormValue("expected_turn_id"), SessionID: c.FormValue("attachment_session_id")})
	if err != nil {
		return err
	}
	if c.Get("liveUI") == true && !input.Published {
		// Older owners can accept steering without publishing a live event.
		c.Response().Header().Set("X-OpenVibely-Queue-Resync", "1")
		return c.NoContent(http.StatusNoContent)
	}
	if input.Published && c.Request().Header.Get("X-OpenVibely-Live-Save") == "chat" {
		return c.NoContent(http.StatusNoContent)
	}
	return render(c, http.StatusOK, components.ChatSteeringInputRow(input.ID, input.Content, input.AttachmentSessionID != "", input.AuthorName))
}

type chatSteerArgs struct {
	ProjectID      string
	Message        string `remote:"raw"`
	ChatMode       string
	ExpectedTurnID string
	SessionID      string
}

// Keep the input fields flat for peers using the original chat.steer response.
type chatSteerResult struct {
	models.ThreadInput
	Published bool `json:"published,omitempty"`
}

func (h *Handler) publishChatSteering(input *models.ThreadInput, source string) *chatSteerResult {
	published := h.publishChatEvent(events.ChatEvent{
		ActorUserID:    input.ActorUserID(),
		Type:           events.ChatTurnSteered,
		ProjectID:      input.ProjectID,
		ExecID:         input.ID, // Older clients identify the pending row by exec_id.
		PendingInputID: input.ID,
		Message:        input.Content,
		Source:         source,
		Steering:       true,
		HasAttachments: input.AttachmentSessionID != "",
	})
	return &chatSteerResult{ThreadInput: *input, Published: published}
}

var actChatSteer = defineAction("chat.steer", func(h *Handler, ctx context.Context, a chatSteerArgs) (string, authz.Permission, error) {
	return editProject(h, ctx, a.ProjectID)
}, func(h *Handler, ctx context.Context, a chatSteerArgs) (*chatSteerResult, error) {
	message := strings.TrimSpace(a.Message)
	chatMode := models.NormalizeChatMode(a.ChatMode)
	if message == "" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "message is required")
	}
	if h.threadInputRepo == nil {
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "chat input queue is unavailable")
	}
	projectID := a.ProjectID
	message, mentionErr := h.canonicalTaskMentions(ctx, projectID, message)
	if mentionErr != nil {
		return nil, mentionErr
	}
	active, err := h.execRepo.FindLatestActiveChatExecution(ctx, projectID)
	if err != nil {
		applog.Infof("[handler] ChatSteer active execution check failed project=%s: %v", projectID, err)
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "failed to check active response")
	}
	if active == nil {
		return nil, echo.NewHTTPError(http.StatusConflict, "no active response to steer; send a normal message instead")
	}
	expectedTurnID := a.ExpectedTurnID
	if expectedTurnID == "" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "expected turn id is required")
	}
	if expectedTurnID != active.ID {
		return nil, echo.NewHTTPError(http.StatusConflict, "active turn changed; queue the message instead")
	}
	input := &models.ThreadInput{
		Scope:               models.ThreadInputScopeChat,
		ProjectID:           projectID,
		RunExecutionID:      active.ID,
		InputMode:           models.ThreadInputModeSteering,
		InputStatus:         models.ThreadInputPending,
		TurnID:              active.ID,
		ExpectedTurnID:      expectedTurnID,
		Content:             message,
		AttachmentSessionID: a.SessionID,
		ChatMode:            chatMode,
	}
	if err := h.saveSteering(ctx, input, active); err != nil {
		applog.Infof("[handler] ChatSteer error creating steering input: %v", err)
		if errors.Is(err, persistence.ErrExpectedTurnEmpty) {
			return nil, echo.NewHTTPError(http.StatusBadRequest, "expected turn id is required")
		}
		if errors.Is(err, persistence.ErrNoActiveTurn) || errors.Is(err, persistence.ErrActiveTurnChanged) {
			return nil, echo.NewHTTPError(http.StatusConflict, "active turn changed; queue the message instead")
		}
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "failed to save steering input")
	}
	return h.publishChatSteering(input, "web"), nil
})

// ChatPendingInputs returns the current pending-inputs composer fragment for the project.
// Called by the chat page on SSE reconnect to reconcile any steering/queued rows missed
// while the tab was hidden. The server-side query excludes prepared/in-flight steering rows
// (expected_turn_id=NULL) so a stale "Steering pending" row is cleanly replaced.
func (h *Handler) ChatPendingInputs(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil || projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project_id required")
	}
	pendingInputs := []models.ThreadInput{}
	if h.threadInputRepo != nil {
		if inputs, inputErr := h.threadInputRepo.ListPendingForChat(c.Request().Context(), projectID); inputErr == nil {
			pendingInputs = inputs
		}
	}
	return render(c, http.StatusOK, components.ChatComposerQueuedInputRows(pendingInputs, components.ChatQueuedSteerEndpoint))
}

// isImageFile checks if a filename has a common image extension supported by Anthropic's API
func isImageFile(filename string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	}
	return false
}

// mediaTypeFromExtension returns the MIME type for common file extensions.
// Uses the allowedFileExtensions map from the API for consistent type detection.
func mediaTypeFromExtension(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	if mt, ok := allowedFileExtensions[ext]; ok {
		return mt
	}
	return "text/plain"
}

type chatAttachmentModelContextFile struct {
	FileName  string
	FilePath  string
	MediaType string
	FileSize  int64
}

type chatAttachmentModelContextOptions struct {
	IgnoreReadErrors bool
}

func buildChatAttachmentModelContext(files []chatAttachmentModelContextFile, opts chatAttachmentModelContextOptions) (string, []models.Attachment, error) {
	var attachments []models.Attachment
	for _, file := range files {
		mediaType := file.MediaType
		if mediaType == "" {
			mediaType = mediaTypeFromExtension(file.FileName)
		}
		attachments = append(attachments, models.Attachment{FileName: file.FileName, FilePath: file.FilePath, MediaType: mediaType, FileSize: file.FileSize})
	}
	var references []models.Attachment
	for _, att := range attachments {
		if !isImageFile(att.FileName) {
			references = append(references, att)
		}
	}
	return llmprompt.BuildAttachmentInstructions(references), attachments, nil
}

// messageAttachmentOwner resolves where an execution's message attachments are
// stored from the persisted task category: Chat-page conversations use
// chat_attachments; task threads use task_attachments with execution_id.
func (h *Handler) messageAttachmentOwner(ctx context.Context, execID string) (taskThreadID string, err error) {
	if h.execRepo == nil || h.taskRepo == nil {
		return "", nil
	}
	exec, err := h.execRepo.GetByID(persistence.WithExecutionMetadata(ctx), execID)
	if err != nil {
		return "", fmt.Errorf("resolve attachment owner execution=%s: %w", execID, err)
	}
	if exec == nil || exec.TaskID == "" {
		return "", nil
	}
	task, err := h.taskRepo.GetByID(ctx, exec.TaskID)
	if err != nil {
		return "", fmt.Errorf("resolve attachment owner task=%s: %w", exec.TaskID, err)
	}
	if service.IsTaskThread(task) {
		return task.ID, nil
	}
	return "", nil
}

func (h *Handler) listMessageAttachments(ctx context.Context, execID string) ([]models.ChatAttachment, error) {
	taskThreadID, err := h.messageAttachmentOwner(ctx, execID)
	if err != nil {
		return nil, err
	}
	if taskThreadID == "" {
		return h.chatAttachmentRepo.ListByExecution(ctx, execID)
	}
	byExec, err := h.attachmentRepo.ListByExecutionIDs(ctx, []string{execID})
	if err != nil {
		return nil, err
	}
	out := make([]models.ChatAttachment, 0, len(byExec[execID]))
	for _, att := range byExec[execID] {
		out = append(out, models.MessageAttachmentFromTask(att))
	}
	return out, nil
}

// processAttachmentsWithReturn publishes uploads and returns text, images, and
// per-message attachment records for display.
func (h *Handler) processAttachmentsWithReturn(ctx context.Context, sessionID, execID string) (string, []models.Attachment, []models.ChatAttachment, error) {
	text, images, records, finish, err := h.stageMessageAttachments(ctx, sessionID, execID)
	if err == nil {
		finish(true)
	}
	return text, images, records, err
}

// stageMessageAttachments retains pending uploads until delivery succeeds.
// finish(false) rolls back published copies and metadata so delivery can retry.
func (h *Handler) stageMessageAttachments(ctx context.Context, sessionID, execID string) (string, []models.Attachment, []models.ChatAttachment, func(bool), error) {
	return h.stageMessageAttachmentsForDelivery(ctx, sessionID, execID, false)
}

func (h *Handler) stageSteeringAttachments(ctx context.Context, sessionID, execID string) (string, []models.Attachment, []models.ChatAttachment, func(bool), error) {
	return h.stageMessageAttachmentsForDelivery(ctx, sessionID, execID, true)
}

// Each steering upload session has its own destination directory. Preview and
// publication can therefore agree on a path before any files are copied.
func steeringAttachmentDirectory(sessionID, execID string) string {
	return filepath.Join(uploadsDir, "chat", execID, "steering", sessionID)
}

func (h *Handler) stageMessageAttachmentsForDelivery(ctx context.Context, sessionID, execID string, steering bool) (string, []models.Attachment, []models.ChatAttachment, func(bool), error) {
	// Validate before resolving ownership or constructing any filesystem paths.
	if !isValidPendingAttachmentSessionID(sessionID) {
		return "", nil, nil, nil, fmt.Errorf("invalid attachment session ID")
	}
	taskThreadID, err := h.messageAttachmentOwner(ctx, execID)
	if err != nil {
		return "", nil, nil, nil, err
	}
	if taskThreadID == "" && h.chatAttachmentRepo == nil {
		return "", nil, nil, nil, fmt.Errorf("chat attachment repository is unavailable")
	}
	if taskThreadID != "" && h.attachmentRepo == nil {
		return "", nil, nil, nil, fmt.Errorf("task attachment repository is unavailable")
	}
	createMetadata := func(ctx context.Context, att *models.ChatAttachment) error {
		return h.chatAttachmentRepo.Create(ctx, att)
	}
	deleteMetadata := func(ctx context.Context, id string) error { return h.chatAttachmentRepo.Delete(ctx, id) }
	if taskThreadID != "" {
		createMetadata = func(ctx context.Context, att *models.ChatAttachment) error {
			row := &models.Attachment{TaskID: taskThreadID, ExecutionID: att.ExecutionID, FileName: att.FileName, FilePath: att.FilePath, MediaType: att.MediaType, FileSize: att.FileSize}
			if err := h.attachmentRepo.Create(ctx, row); err != nil {
				return err
			}
			*att = models.MessageAttachmentFromTask(*row)
			return nil
		}
		deleteMetadata = func(ctx context.Context, id string) error { return h.attachmentRepo.Delete(ctx, id) }
	}
	pendingDir := filepath.Join(uploadsDir, "chat", "pending", sessionID)

	// A persisted session ID is an attachment ownership claim. If its source directory
	// disappeared, continuing would silently drop the user's files.
	if _, err := os.Stat(pendingDir); err != nil {
		if os.IsNotExist(err) {
			applog.Infof("[handler] attachment lifecycle stage=session-source session=%s execution=%s source=%s error=file-not-found", sessionID, execID, pendingDir)
			return "", nil, nil, nil, fmt.Errorf("attachment lifecycle stage=session-source session=%s execution=%s source=%s: %w", sessionID, execID, pendingDir, os.ErrNotExist)
		}
		return "", nil, nil, nil, fmt.Errorf("attachment lifecycle stage=session-source session=%s execution=%s source=%s: %w", sessionID, execID, pendingDir, err)
	}

	// Read files from pending directory
	files, err := os.ReadDir(pendingDir)
	if err != nil {
		return "", nil, nil, nil, fmt.Errorf("reading pending directory: %w", err)
	}

	if len(files) == 0 {
		return "", nil, nil, func(bool) {}, nil
	}

	// Create execution-specific directory
	execDir := filepath.Join(uploadsDir, "chat", execID)
	if steering {
		execDir = steeringAttachmentDirectory(sessionID, execID)
	}
	if err := os.MkdirAll(execDir, 0755); err != nil {
		return "", nil, nil, nil, fmt.Errorf("creating execution directory: %w", err)
	}

	usedNames := make(map[string]bool)
	names, err := apiChatPendingNames(pendingDir)
	if err != nil {
		return "", nil, nil, nil, err
	}
	var contextFiles []chatAttachmentModelContextFile
	var chatAttachments []models.ChatAttachment
	var staged []attachmentPublication
	rollback := func() {
		for _, rollbackErr := range rollbackAttachmentPublications(ctx, staged, deleteMetadata) {
			applog.Infof("[handler] attachment lifecycle stage=rollback-chat session=%s execution=%s error=%v", sessionID, execID, rollbackErr)
		}
	}

	for _, file := range files {
		if file.IsDir() {
			continue
		}

		srcPath := filepath.Join(pendingDir, file.Name())
		destName := file.Name()
		if !steering {
			destName = uniqueAttachmentName(execDir, destName, usedNames)
		}
		destPath := filepath.Join(execDir, destName)
		applog.Infof("[handler] attachment lifecycle stage=session-copy session=%s source=%s execution=%s destination=%s", sessionID, srcPath, execID, destPath)
		if err := copyFileAtomically(srcPath, destPath); err != nil {
			rollback()
			return "", nil, nil, nil, fmt.Errorf("attachment lifecycle stage=session-copy session=%s source=%s execution=%s destination=%s: %w", sessionID, srcPath, execID, destPath, err)
		}

		info, err := os.Stat(destPath)
		if err != nil {
			_ = os.Remove(destPath)
			rollback()
			return "", nil, nil, nil, fmt.Errorf("attachment lifecycle stage=session-verify session=%s source=%s execution=%s destination=%s: %w", sessionID, srcPath, execID, destPath, err)
		}
		mediaType := mediaTypeFromExtension(file.Name())
		attachment := &models.ChatAttachment{
			ExecutionID: execID, FileName: pendingAttachmentDisplayName(names, file.Name()), FilePath: destPath,
			MediaType: mediaType, FileSize: info.Size(),
		}
		if err := createMetadata(ctx, attachment); err != nil {
			_ = os.Remove(destPath)
			rollback()
			return "", nil, nil, nil, fmt.Errorf("attachment lifecycle stage=session-metadata session=%s source=%s execution=%s destination=%s: %w", sessionID, srcPath, execID, destPath, err)
		}
		staged = append(staged, attachmentPublication{id: attachment.ID, path: destPath})
		chatAttachments = append(chatAttachments, *attachment)

		contextFiles = append(contextFiles, chatAttachmentModelContextFile{
			FileName:  pendingAttachmentDisplayName(names, file.Name()),
			FilePath:  destPath,
			MediaType: mediaType,
			FileSize:  info.Size(),
		})
	}

	textContext, imageAttachments, err := buildChatAttachmentModelContext(contextFiles, chatAttachmentModelContextOptions{})
	if err != nil {
		rollback()
		return "", nil, nil, nil, fmt.Errorf("attachment lifecycle stage=session-read session=%s execution=%s: %w", sessionID, execID, err)
	}

	finish := func(committed bool) {
		if !committed {
			rollback()
			return
		}
		if err := os.RemoveAll(pendingDir); err != nil {
			applog.Infof("[handler] attachment lifecycle stage=session-cleanup session=%s execution=%s source=%s error=%v", sessionID, execID, pendingDir, err)
		}
	}
	return textContext, imageAttachments, chatAttachments, finish, nil
}

func (h *Handler) previewPendingAttachments(sessionID string) (string, []models.Attachment, error) {
	pendingDir := filepath.Join(uploadsDir, "chat", "pending", sessionID)
	if _, err := os.Stat(pendingDir); os.IsNotExist(err) {
		return "", nil, nil
	}
	files, err := os.ReadDir(pendingDir)
	if err != nil {
		return "", nil, fmt.Errorf("reading pending directory: %w", err)
	}
	names, err := apiChatPendingNames(pendingDir)
	if err != nil {
		return "", nil, err
	}
	var contextFiles []chatAttachmentModelContextFile
	for _, file := range files {
		if file.IsDir() {
			continue
		}
		path := filepath.Join(pendingDir, file.Name())
		info, err := os.Stat(path)
		if err != nil {
			return "", nil, fmt.Errorf("getting file info %s: %w", file.Name(), err)
		}
		contextFiles = append(contextFiles, chatAttachmentModelContextFile{
			FileName:  pendingAttachmentDisplayName(names, file.Name()),
			FilePath:  path,
			MediaType: mediaTypeFromExtension(file.Name()),
			FileSize:  info.Size(),
		})
	}
	return buildChatAttachmentModelContext(contextFiles, chatAttachmentModelContextOptions{})
}

func (h *Handler) ClearChat(c echo.Context) error {
	projectID := c.QueryParam("project_id")
	applog.Infof("[handler] ClearChat project=%s", projectID)

	if _, err := actClearChat(h, h.actionCtx(c), projectID); err != nil {
		return err
	}

	if h.chatBroadcaster != nil && c.Request().Header.Get("X-OpenVibely-Live-Save") == "chat" {
		return c.NoContent(http.StatusNoContent)
	}

	// Return updated chat content
	agents, err := h.llmConfigRepo.ListPickerOptions(c.Request().Context())
	if err != nil {
		applog.Infof("[handler] ClearChat error listing model picker options: %v", err)
		return err
	}

	if handled, renderErr := h.renderEmptyDesktopChat(c, projectID, agents); handled {
		return renderErr
	}

	// Return empty chat content
	defaultAgentID, err := h.projectRepo.GetDefaultAgentConfigID(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, pages.ChatContent(agents, []models.Execution{}, projectID, make(map[string][]models.ChatAttachment), []models.ThreadInput{}, nil, false, false, chatUIWindowLimitDefault, optionalString(defaultAgentID)))
}

// chatHistoryHasPlanCompletion checks if the latest completed assistant response
// in the chat history contains a <proposed_plan> block, indicating a plan-mode
// completion that should show the "Switch to Orchestrate" CTA.
func chatHistoryHasPlanCompletion(history []models.Execution) bool {
	for i := len(history) - 1; i >= 0; i-- {
		exec := history[i]
		if exec.Status == models.ExecCompleted && exec.Output != "" {
			return exec.DisplayPlan != "" || strings.Contains(exec.Output, "<proposed_plan>")
		}
	}
	return false
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

type attachmentPublication struct {
	id   string
	path string
	name string
}

// rollbackAttachmentPublications preserves the file/metadata invariant during rollback.
// A file is removed only after its metadata row is successfully deleted; if metadata
// deletion fails, retaining the file is safer than leaving a persisted broken reference.
func rollbackAttachmentPublications(
	ctx context.Context,
	published []attachmentPublication,
	deleteMetadata func(context.Context, string) error,
) []error {
	var rollbackErrs []error
	rollbackCtx := context.WithoutCancel(ctx)
	for i := len(published) - 1; i >= 0; i-- {
		item := published[i]
		if item.id != "" {
			if err := deleteMetadata(rollbackCtx, item.id); err != nil {
				rollbackErrs = append(rollbackErrs, fmt.Errorf("delete metadata attachment=%s destination=%s: %w", item.id, item.path, err))
				continue
			}
		}
		if err := os.Remove(item.path); err != nil && !os.IsNotExist(err) {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("remove file destination=%s: %w", item.path, err))
		}
	}
	return rollbackErrs
}

// copyChatAttachmentsToTask durably copies all attachments from a chat execution to a task.
// The batch is published file-first and metadata-second. Any failure rolls back publications
// when possible and retains files for metadata rows that cannot be deleted, so task execution
// never observes a metadata reference to a file removed by rollback.
func (h *Handler) copyChatAttachmentsToTask(ctx context.Context, executionID, taskID string) (int, error) {
	chatAttachments, err := h.listMessageAttachments(ctx, executionID)
	if err != nil {
		return 0, fmt.Errorf("attachment lifecycle stage=list-source execution=%s task=%s: %w", executionID, taskID, err)
	}
	if len(chatAttachments) == 0 {
		return 0, nil
	}

	taskDir := filepath.Join(uploadsDir, "tasks", taskID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		return 0, fmt.Errorf("attachment lifecycle stage=create-destination execution=%s task=%s destination=%s: %w", executionID, taskID, taskDir, err)
	}

	published := make([]attachmentPublication, 0, len(chatAttachments))
	usedNames := make(map[string]bool, len(chatAttachments))
	rollback := func() {
		for _, rollbackErr := range rollbackAttachmentPublications(ctx, published, h.attachmentRepo.Delete) {
			applog.Infof("[handler] attachment lifecycle stage=rollback execution=%s task=%s error=%v", executionID, taskID, rollbackErr)
		}
	}

	for _, chatAtt := range chatAttachments {
		srcPath := chatAtt.FilePath
		fileName := uniqueAttachmentName(taskDir, filepath.Base(chatAtt.FileName), usedNames)
		destPath := filepath.Join(taskDir, fileName)
		applog.Infof("[handler] attachment lifecycle stage=copy-start execution=%s source=%s task=%s destination=%s", executionID, srcPath, taskID, destPath)

		if err := copyFileAtomically(srcPath, destPath); err != nil {
			rollback()
			return 0, fmt.Errorf("attachment lifecycle stage=copy-file execution=%s source=%s task=%s destination=%s: %w", executionID, srcPath, taskID, destPath, err)
		}

		info, err := os.Stat(destPath)
		if err != nil {
			_ = os.Remove(destPath)
			rollback()
			return 0, fmt.Errorf("attachment lifecycle stage=verify-destination execution=%s source=%s task=%s destination=%s: %w", executionID, srcPath, taskID, destPath, err)
		}
		attachment := &models.Attachment{
			TaskID: taskID, FileName: fileName, FilePath: destPath,
			MediaType: chatAtt.MediaType, FileSize: info.Size(),
		}
		if err := h.attachmentRepo.Create(ctx, attachment); err != nil {
			_ = os.Remove(destPath)
			rollback()
			return 0, fmt.Errorf("attachment lifecycle stage=persist-metadata execution=%s source=%s task=%s destination=%s: %w", executionID, srcPath, taskID, destPath, err)
		}
		published = append(published, attachmentPublication{id: attachment.ID, path: destPath, name: fileName})
		applog.Infof("[handler] attachment lifecycle stage=published execution=%s source=%s task=%s destination=%s attachment=%s", executionID, srcPath, taskID, destPath, attachment.ID)
	}

	task, getErr := h.taskRepo.GetByID(ctx, taskID)
	if getErr == nil && task != nil {
		fileRefs := make([]string, 0, len(published))
		for _, item := range published {
			fileRefs = append(fileRefs, fmt.Sprintf("%s (path: %s)", item.name, item.path))
		}
		task.Prompt += fmt.Sprintf("\n\n[Attached files:\n%s]", strings.Join(fileRefs, "\n"))
		if updateErr := h.taskRepo.UpdatePreservingTitle(ctx, task); updateErr != nil {
			applog.Infof("[handler] attachment lifecycle stage=update-prompt execution=%s task=%s error=%v", executionID, taskID, updateErr)
		}
	}
	return len(published), nil
}

// uniqueAttachmentName reserves a filename within a batch. An empty directory
// skips disk checks, for a new remote staging directory owned by another server.
func uniqueAttachmentName(dir, requested string, used map[string]bool) string {
	if requested == "." || requested == "" {
		requested = "attachment"
	}
	ext := filepath.Ext(requested)
	stem := strings.TrimSuffix(requested, ext)
	for i := 0; ; i++ {
		name := requested
		if i > 0 {
			name = fmt.Sprintf("%s-%d%s", stem, i, ext)
		}
		if used[name] {
			continue
		}
		if dir != "" {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil || !os.IsNotExist(err) {
				continue
			}
		}
		used[name] = true
		return name
	}
}

var (
	renameAttachmentFile    = os.Rename
	syncAttachmentDirectory = syncDirectory
)

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func copyFileAtomically(srcPath, destPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	tmp, err := os.CreateTemp(filepath.Dir(destPath), ".attachment-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := io.Copy(tmp, src); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := renameAttachmentFile(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := syncAttachmentDirectory(filepath.Dir(destPath)); err != nil {
		removeErr := os.Remove(destPath)
		cleanupSyncErr := syncAttachmentDirectory(filepath.Dir(destPath))
		if removeErr != nil && !os.IsNotExist(removeErr) {
			return fmt.Errorf("sync destination directory: %w (cleanup remove failed: %v)", err, removeErr)
		}
		if cleanupSyncErr != nil {
			return fmt.Errorf("sync destination directory: %w (cleanup sync failed: %v)", err, cleanupSyncErr)
		}
		return fmt.Errorf("sync destination directory: %w", err)
	}
	return nil
}

// OpenAI commits steering attachments before the next sample. Keep the source
// path for loading image bytes, but expose the committed path to file tools.
func (h *Handler) previewSteeringAttachments(sessionID, executionID string, provider models.LLMProvider) (string, []models.Attachment, error) {
	text, attachments, err := h.previewPendingAttachments(sessionID)
	if err != nil || provider != models.ProviderOpenAI {
		return text, attachments, err
	}
	var references []models.Attachment
	for i := range attachments {
		attachments[i].ReferencePath = filepath.Join(steeringAttachmentDirectory(sessionID, executionID), attachments[i].FileName)
		if !isImageFile(attachments[i].FileName) {
			references = append(references, attachments[i])
		}
	}
	return llmprompt.BuildAttachmentInstructions(references), attachments, nil
}

func (h *Handler) loadDisplayExecution(ctx context.Context, id string) (*models.Execution, error) {
	if store, ok := h.execRepo.(interface {
		GetDisplayExecutionTail(context.Context, string) (*models.Execution, error)
	}); ok {
		return store.GetDisplayExecutionTail(ctx, id)
	}
	if store, ok := h.execRepo.(interface {
		GetDisplayExecution(context.Context, string) (*models.Execution, error)
	}); ok {
		return store.GetDisplayExecution(ctx, id)
	}
	return h.execRepo.GetByID(ctx, id)
}

var actClearChat = defineAction("chat.clear", editProject, func(h *Handler, ctx context.Context, projectID string) (struct{}, error) {
	// Cancel any running chat goroutines before deleting.
	// Without this, running goroutines continue processing with old conversation
	// history in memory, and their responses may appear stale or confusing.
	if h.workerSvc != nil {
		runningIDs, _ := h.taskRepo.ListRunningChatTaskIDs(ctx, projectID)
		for _, id := range runningIDs {
			applog.Infof("[handler] ClearChat cancelling running chat task=%s", id)
			h.workerSvc.CancelRunningTask(id)
		}
	}
	if h.threadInputRepo != nil {
		if err := h.threadInputRepo.CancelPendingForChat(ctx, projectID); err != nil {
			applog.Infof("[handler] ClearChat error cancelling pending chat inputs: %v", err)
			return struct{}{}, err
		}
	}

	count, err := h.taskSvc.DeleteAllChat(ctx, projectID)
	if err != nil {
		applog.Infof("[handler] ClearChat error: %v", err)
		return struct{}{}, err
	}
	if h.chatBroadcaster != nil {
		event := events.ChatEvent{ActorUserID: models.ActorUserID(ctx), Type: events.ChatHistoryCleared, ProjectID: projectID}
		if projectID == models.AllProjectsID {
			// The deleted resources can no longer be used to look up their owner.
			actor, _ := models.PrincipalFromContext(ctx)
			event.AudienceOrgID = actor.OrgID
			event.AudienceUserID = principalUserID(ctx)
		}
		h.chatBroadcaster.Publish(event)
	}
	applog.Infof("[handler] ClearChat deleted %d chat tasks", count)

	return struct{}{}, nil
})
