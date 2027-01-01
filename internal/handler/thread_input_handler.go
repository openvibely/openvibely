package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/pageintegration"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/components"
)

const threadInputMutationStatusHeader = "X-OpenVibely-Thread-Input-Status"

// EditThreadInput updates only inputs that have not entered consumption.
func (h *Handler) EditThreadInput(c echo.Context) error {
	content := strings.TrimSpace(c.FormValue("content"))
	if content == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "Message cannot be empty")
	}
	out, err := actInputMutation(h, h.actionCtx(c), inputMutationArgs{InputID: c.Param("inputId"), Op: "edit", Content: content, EditToken: c.FormValue("edit_token"), Resume: c.FormValue("resume") == "true"})
	if err != nil {
		return err
	}
	if out.ChatEditPublished && c.Request().Header.Get("X-OpenVibely-Live-Save") == "chat" {
		return c.NoContent(http.StatusNoContent)
	}
	return c.JSON(http.StatusOK, map[string]string{"content": out.Content})
}

func (h *Handler) CancelThreadInput(c echo.Context) error {
	id := c.Param("inputId")
	if id == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "input id is required")
	}
	out, err := actInputMutation(h, h.actionCtx(c), inputMutationArgs{InputID: id, Op: "cancel"})
	var httpErr *echo.HTTPError
	if errors.As(err, &httpErr) && httpErr.Code == http.StatusNotFound {
		out.Status, err = "not_pending", nil
	}
	if err != nil {
		return err
	}
	c.Response().Header().Set(threadInputMutationStatusHeader, out.Status)
	return render(c, http.StatusOK, components.ChatInputCancelledRow(id))
}

func (h *Handler) publishThreadInputCancelledEvent(input *models.ThreadInput, actorID string) {
	if input == nil {
		return
	}
	if h.broadcaster != nil && input.TaskID != "" {
		h.broadcaster.Publish(events.TaskEvent{
			ActorUserID:    actorID,
			Type:           events.TaskThreadInputCancelled,
			ProjectID:      input.ProjectID,
			TaskID:         input.TaskID,
			ExecID:         input.RunExecutionID,
			PendingInputID: input.ID,
		})
	}
	if h.chatBroadcaster != nil && input.Scope == models.ThreadInputScopeChat {
		h.publishChatEvent(events.ChatEvent{
			ActorUserID:    actorID,
			Type:           events.ChatThreadInputCancelled,
			ProjectID:      input.ProjectID,
			ExecID:         input.RunExecutionID,
			TaskID:         input.TaskID,
			PendingInputID: input.ID,
		})
	}
}

func queuedSwarmConflict(role models.SwarmRole, err error) error {
	if errors.Is(err, persistence.ErrSwarmRoleStopped) {
		return echo.NewHTTPError(http.StatusConflict, "Message remains queued. "+swarmNotReadyMessage(role, err))
	}
	if errors.Is(err, persistence.ErrSwarmMergerRunning) {
		return echo.NewHTTPError(http.StatusConflict, "Message remains queued until the merger finishes.")
	}
	if role == models.SwarmRoleReviewer {
		return echo.NewHTTPError(http.StatusConflict, "Message remains queued until workers finish.")
	}
	return echo.NewHTTPError(http.StatusConflict, "Message remains queued until workers and the reviewer finish.")
}

// A click may race automatic promotion. Only the durable queue claim may
// create a normal send. Never submit a copy of the queued message.
func (h *Handler) sendIdleQueuedInput(ctx context.Context, input *models.ThreadInput, binding *pageintegration.Conversation) error {
	switch {
	case binding != nil:
		integration, err := binding.Resolve(ctx)
		if err != nil {
			return err
		}
		if integration.Ref().Key() != binding.Page.Key() {
			return persistence.ErrInputNotPending
		}
		return h.launchQueuedPageInput(ctx, *binding, input)
	case input.Scope == models.ThreadInputScopeChat:
		return h.startQueuedChatInput(ctx, *input)
	default:
		return h.startQueuedTaskThreadInput(h.workerSvc.TaskActivationContext(ctx), *input)
	}
}

func (h *Handler) steerOrSendQueuedInput(
	ctx context.Context,
	input *models.ThreadInput,
	expectedTurnID string,
	findActiveExecution func() (*models.Execution, error),
) (*models.ThreadInput, error) {
	if input.InputStatus == models.ThreadInputApplied {
		return input, nil
	}
	if input.InputStatus != models.ThreadInputPending || input.InputMode != models.ThreadInputModeQueued {
		return nil, echo.NewHTTPError(http.StatusConflict, "queued input is no longer pending")
	}
	expectedTurnID = strings.TrimSpace(expectedTurnID)
	if expectedTurnID == "" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "expected turn id is required")
	}
	if expectedTurnID != input.RunExecutionID {
		return nil, echo.NewHTTPError(http.StatusConflict, "active turn changed")
	}
	var binding *pageintegration.Conversation
	if input.Scope == models.ThreadInputScopeTask {
		var done func()
		var err error
		binding, done, err = h.beginPageSteering(ctx, input.TaskID)
		if err != nil {
			return nil, err
		}
		if binding != nil {
			defer done()
		}
	}
	active, err := findActiveExecution()
	if err != nil {
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "failed to check active response")
	}
	if active != nil {
		if active.ID != expectedTurnID {
			err = persistence.ErrActiveTurnChanged
		} else {
			var steering *models.ThreadInput
			steering, err = h.threadInputRepo.ConvertQueuedToSteering(ctx, input.ID, active.ID, expectedTurnID)
			if errors.Is(err, persistence.ErrProjectDenied) {
				return nil, steeringForbidden()
			}
			if err == nil && steering != nil {
				return steering, nil
			}
		}
	}
	if active == nil || errors.Is(err, persistence.ErrNoActiveTurn) {
		claimCtx := persistence.WithQueueClaimGuard(ctx, input.ID, persistence.QueueClaimGuard{ExpectedTurnID: expectedTurnID})
		err = h.sendIdleQueuedInput(claimCtx, input, binding)
	}
	// If another consumer won, acknowledge its send without starting another.
	stored, readErr := h.threadInputRepo.GetByID(ctx, input.ID)
	if readErr != nil {
		return nil, readErr
	}
	if stored != nil && stored.InputStatus == models.ThreadInputApplied {
		return stored, nil
	}
	if errors.Is(err, persistence.ErrActiveTurnChanged) {
		return nil, echo.NewHTTPError(http.StatusConflict, "active turn changed; refresh and queue the message instead")
	}
	if err == nil || errors.Is(err, persistence.ErrInputNotPending) {
		return nil, echo.NewHTTPError(http.StatusConflict, "queued input is no longer pending")
	}
	return nil, err
}

func (h *Handler) ChatQueuedInputSteer(c echo.Context) error {
	a := queuedSteerArgs{InputID: c.Param("inputId"), TaskID: c.Param("taskId"), ExpectedTurnID: c.FormValue("expected_turn_id")}
	steering, err := actQueuedChatSteer(h, h.actionCtx(c), a)
	if err != nil {
		return err
	}
	if steering.InputStatus == models.ThreadInputApplied {
		return c.NoContent(http.StatusOK)
	}
	if c.Get("liveUI") == true && !steering.Published {
		// Older owners can accept steering without publishing a live event.
		c.Response().Header().Set("X-OpenVibely-Queue-Resync", "1")
		return c.NoContent(http.StatusNoContent)
	}
	if steering.Published && c.Request().Header.Get("X-OpenVibely-Live-Save") == "chat" {
		return c.NoContent(http.StatusNoContent)
	}
	return render(c, http.StatusOK, components.ChatSteeringInputRowForTask(steering.ID, steering.Content, steering.AttachmentSessionID != "", "", steering.IsAuthor, steering.AuthorName))
}

func (h *Handler) TaskThreadQueuedInputSteer(c echo.Context) error {
	a := queuedSteerArgs{InputID: c.Param("inputId"), TaskID: c.Param("taskId"), ExpectedTurnID: c.FormValue("expected_turn_id")}
	steering, err := actQueuedTaskSteer(h, h.actionCtx(c), a)
	if err != nil {
		return err
	}
	if steering.InputStatus == models.ThreadInputApplied {
		return c.NoContent(http.StatusOK)
	}
	if steering.InputMode == models.ThreadInputModeQueued {
		return render(c, http.StatusOK, components.ChatQueuedInputRowForTask(steering.ID, steering.Content, "", steering.AttachmentSessionID != "", a.TaskID, steering.RunExecutionID, steering.IsAuthor, steering.AuthorName))
	}
	return render(c, http.StatusOK, components.ChatSteeringInputRowForTask(steering.ID, steering.Content, steering.AttachmentSessionID != "", a.TaskID, steering.IsAuthor, steering.AuthorName))
}

// Editing holds are renewed by the open editor and expire after disconnects.
func (h *Handler) HoldThreadInputEdit(c echo.Context) error {
	op := "hold"
	if c.FormValue("renew") == "true" {
		op = "renew"
	}
	out, err := actInputMutation(h, h.actionCtx(c), inputMutationArgs{InputID: c.Param("inputId"), Op: op, EditToken: c.FormValue("edit_token"), Hold: c.FormValue("hold") != "false"})
	if err != nil {
		return err
	}
	if op == "renew" {
		return c.NoContent(http.StatusNoContent)
	}
	return c.JSON(http.StatusOK, map[string]string{"content": out.Content})
}

func (h *Handler) resumeInputQueue(ctx context.Context, input *models.ThreadInput) {
	if input == nil || input.InputMode != models.ThreadInputModeQueued {
		return
	}
	// An edit or cancellation can wake the queue before a worker claims the original prompt.
	// Startup recovery handles abandoned worker claims separately.
	if input.Scope == models.ThreadInputScopeTask && input.RunExecutionID == "" {
		task, err := h.taskRepo.GetByID(ctx, input.TaskID)
		if err != nil {
			applog.Infof("[handler] resume queue task=%s: %v", input.TaskID, err)
			return
		}
		promote, err := h.shouldPromoteQueuedInput(ctx, task, input)
		if err != nil {
			applog.Infof("[handler] resume queue task=%s: checking first turn: %v", input.TaskID, err)
			return
		}
		if !promote {
			return
		}
	}
	h.goStartNextQueuedTurnAfter(streamingResponseParams{ProjectID: input.ProjectID, TaskID: input.TaskID, IsTaskFollowup: input.Scope == models.ThreadInputScopeTask}, "")
}

// RecoverExpiredInputEdits also resumes queues whose active turn ended during editing.
func (h *Handler) RecoverExpiredInputEdits(ctx context.Context) {
	if h.threadInputRepo == nil {
		return
	}
	ctx = persistence.WithServerMaintenance(ctx)
	inputs, err := h.threadInputRepo.ReleaseExpiredEditHolds(ctx)
	if err != nil {
		applog.Infof("recover expired input edits: %v", err)
		return
	}
	for _, input := range inputs {
		if input.InputStatus == models.ThreadInputPending {
			h.resumeInputQueue(ctx, &input)
		}
	}
}

type queuedSteerArgs struct {
	InputID        string
	TaskID         string
	ExpectedTurnID string
}

func ownQueuedSteer(h *Handler, ctx context.Context, a queuedSteerArgs) (string, authz.Permission, error) {
	project, permission, err := inputOwner(h, ctx, a.InputID)
	var status *remote.StatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return "", "", statusErr(http.StatusConflict, "queued input is no longer pending")
	}
	return project, permission, err
}

var actQueuedChatSteer = defineAction("chat.input.steer", ownQueuedSteer, func(h *Handler, ctx context.Context, a queuedSteerArgs) (*chatSteerResult, error) {
	inputID := a.InputID
	if inputID == "" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "input id is required")
	}
	if h.threadInputRepo == nil {
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "thread input queue is unavailable")
	}
	input, err := h.threadInputRepo.GetByID(ctx, inputID)
	if err != nil {
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "failed to load queued input")
	}
	if input == nil || input.Scope != models.ThreadInputScopeChat {
		return nil, echo.NewHTTPError(http.StatusConflict, "queued input is no longer pending")
	}

	expected := a.ExpectedTurnID
	if expected == "" { // Older chat buttons did not include a turn ID.
		expected = input.RunExecutionID
	}
	steering, err := h.steerOrSendQueuedInput(ctx, input, expected, func() (*models.Execution, error) {
		return h.execRepo.FindLatestActiveChatExecution(ctx, input.ProjectID)
	})
	if err != nil {
		return nil, err
	}
	if steering.InputStatus == models.ThreadInputApplied {
		return &chatSteerResult{ThreadInput: *steering}, nil
	}
	return h.publishChatSteering(steering, steering.Source), nil
})
var actQueuedTaskSteer = defineAction("thread.input.steer", ownQueuedSteer, func(h *Handler, ctx context.Context, a queuedSteerArgs) (*models.ThreadInput, error) {
	taskID := a.TaskID
	inputID := a.InputID
	if taskID == "" || inputID == "" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "task id and input id are required")
	}
	if h.threadInputRepo == nil {
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "thread input queue is unavailable")
	}
	input, err := h.threadInputRepo.GetByID(ctx, inputID)
	if err != nil {
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "failed to load queued input")
	}
	if input == nil || input.TaskID != taskID || input.Scope != models.ThreadInputScopeTask {
		return nil, echo.NewHTTPError(http.StatusConflict, "queued input is no longer pending")
	}

	expectedTurnID := a.ExpectedTurnID
	steering, err := h.steerOrSendQueuedInput(ctx, input, expectedTurnID, func() (*models.Execution, error) {
		return h.activeConversationTaskExecution(ctx, taskID)
	})
	if err != nil || steering.InputStatus == models.ThreadInputApplied || steering.InputMode == models.ThreadInputModeQueued {
		return steering, err
	}
	if h.broadcaster != nil {
		h.broadcaster.Publish(events.TaskEvent{
			ActorUserID:    models.ActorUserID(ctx),
			Type:           events.TaskThreadInputSteered,
			ProjectID:      steering.ProjectID,
			AuthorName:     h.taskInputAuthor(steering.AuthorName),
			TaskID:         steering.TaskID,
			ExecID:         steering.RunExecutionID,
			Message:        steering.Content,
			PendingInputID: steering.ID,
			InputAuthorID:  steering.AuthorUserID,
			HasAttachments: steering.AttachmentSessionID != "",
		})
	}
	return steering, nil
})
