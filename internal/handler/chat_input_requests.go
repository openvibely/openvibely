package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/pages"
)

const chatInputRequestTTL = 10 * time.Minute

type chatInputRequestOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type chatInputRequestQuestion struct {
	Kind     string                    `json:"kind,omitempty"`
	Projects []events.ChatInputProject `json:"projects,omitempty"`
	ID       string                    `json:"id"`
	Question string                    `json:"question"`
	Options  []chatInputRequestOption  `json:"options"`
}

type requestUserInputToolInput struct {
	Questions []chatInputRequestQuestion `json:"questions"`
}

type chatInputRequestAnswer struct {
	ProjectIDs   []string `json:"project_ids,omitempty"`
	QuestionID   string   `json:"question_id"`
	Label        string   `json:"label,omitempty"`
	CustomAnswer string   `json:"custom_answer,omitempty"`
}

type chatInputRequestAnswerPayload struct {
	ProjectID string                   `json:"project_id"`
	Answers   []chatInputRequestAnswer `json:"answers"`
}

type chatInputRequestBroker struct {
	startedAt time.Time
	mu        sync.Mutex
	requests  map[string]*chatInputRequest
	now       func() time.Time
}

type chatInputRequest struct {
	Installation *persistence.ChatInstallationRequest
	ID           string
	ProjectID    string
	ExecID       string
	Questions    []chatInputRequestQuestion
	Answers      []chatInputRequestAnswer
	CreatedAt    time.Time
	ExpiresAt    time.Time
	answerCh     chan []chatInputRequestAnswer
	resolved     bool
	// reserved marks an answer that is validated and being persisted; the waiter
	// is not notified until commit, and release returns the request to pending.
	reserved bool
}

func newChatInputRequestBroker() *chatInputRequestBroker {
	return &chatInputRequestBroker{startedAt: time.Now(), requests: map[string]*chatInputRequest{}, now: time.Now}
}

func (b *chatInputRequestBroker) create(projectID, execID string, questions []chatInputRequestQuestion, installation ...*persistence.ChatInstallationRequest) (*chatInputRequest, error) {
	if b == nil {
		return nil, fmt.Errorf("input request broker unavailable")
	}
	id := persistence.NewID()
	if id == "" {
		return nil, fmt.Errorf("failed to generate input request id")
	}
	now := b.now()
	req := &chatInputRequest{
		ID:        id,
		ProjectID: strings.TrimSpace(projectID),
		ExecID:    strings.TrimSpace(execID),
		Questions: cloneChatInputQuestions(questions),
		CreatedAt: now,
		ExpiresAt: now.Add(chatInputRequestTTL),
		answerCh:  make(chan []chatInputRequestAnswer, 1),
	}
	if len(installation) > 0 {
		req.Installation = installation[0]
	}
	b.mu.Lock()
	b.cleanupLocked(now)
	b.requests[id] = req
	b.mu.Unlock()
	return req, nil
}

func (b *chatInputRequestBroker) wait(ctx context.Context, id string) ([]chatInputRequestAnswer, error) {
	return b.waitUntil(ctx, id, nil)
}

func (b *chatInputRequestBroker) waitUntil(ctx context.Context, id string, interrupt <-chan struct{}) ([]chatInputRequestAnswer, error) {
	if b == nil {
		return nil, fmt.Errorf("input request broker unavailable")
	}
	b.mu.Lock()
	req := b.requests[id]
	b.mu.Unlock()
	if req == nil {
		return nil, fmt.Errorf("input request missing")
	}
	select {
	case <-interrupt:
		// Keep the question available; the persisted answer resumes after the update.
		return nil, context.Canceled
	case answers := <-req.answerCh:
		return answers, nil
	case <-time.After(time.Until(req.ExpiresAt)):
		b.expire(id)
		return nil, context.DeadlineExceeded
	case <-ctx.Done():
		b.expire(id)
		return nil, ctx.Err()
	}
}

func (b *chatInputRequestBroker) resolve(id, projectID string, answers []chatInputRequestAnswer, installation ...bool) (*chatInputRequest, error) {
	if b == nil {
		return nil, echo.NewHTTPError(http.StatusGone, "input request broker unavailable")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	req, err := b.resolvableLocked(id, projectID, answers, installation...)
	if err != nil {
		return nil, err
	}
	req.resolved = true
	req.Answers = cloneChatInputAnswers(answers)
	req.answerCh <- cloneChatInputAnswers(req.Answers)
	close(req.answerCh)
	return cloneChatInputRequest(req), nil
}

// reserve validates an answer and marks the request as in-flight without
// notifying the waiter. Persist the answer, then call commit; call release if
// persistence fails so the request stays answerable.
func (b *chatInputRequestBroker) reserve(id, projectID string, answers []chatInputRequestAnswer) (*chatInputRequest, error) {
	if b == nil {
		return nil, echo.NewHTTPError(http.StatusGone, "input request broker unavailable")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	req, err := b.resolvableLocked(id, projectID, answers)
	if err != nil {
		return nil, err
	}
	req.reserved = true
	return req, nil
}

// commit delivers a reserved answer to the waiter exactly once.
func (b *chatInputRequestBroker) commit(req *chatInputRequest, answers []chatInputRequestAnswer) *chatInputRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	req.reserved = false
	req.resolved = true
	req.Answers = cloneChatInputAnswers(answers)
	req.answerCh <- cloneChatInputAnswers(req.Answers)
	close(req.answerCh)
	return cloneChatInputRequest(req)
}

// release makes a reserved request answerable again after a failed persist.
func (b *chatInputRequestBroker) release(req *chatInputRequest) {
	b.mu.Lock()
	defer b.mu.Unlock()
	req.reserved = false
}

func (b *chatInputRequestBroker) resolvableLocked(id, projectID string, answers []chatInputRequestAnswer, installation ...bool) (*chatInputRequest, error) {
	b.cleanupLocked(b.now())
	req := b.requests[strings.TrimSpace(id)]
	if req == nil {
		return nil, echo.NewHTTPError(http.StatusGone, "input request is missing, expired, or already resolved")
	}
	if req.Installation != nil && (len(installation) == 0 || !installation[0]) {
		return nil, echo.NewHTTPError(http.StatusForbidden, "installation answer requires human authorization")
	}
	if req.resolved {
		return nil, echo.NewHTTPError(http.StatusConflict, "input request already resolved")
	}
	if req.reserved {
		return nil, echo.NewHTTPError(http.StatusConflict, "input request is already being resolved")
	}
	if strings.TrimSpace(projectID) == "" || strings.TrimSpace(projectID) != req.ProjectID {
		return nil, echo.NewHTTPError(http.StatusForbidden, "input request does not belong to this project")
	}
	if err := validateChatInputAnswers(req.Questions, answers); err != nil {
		return nil, echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return req, nil
}

func (b *chatInputRequestBroker) listProject(projectID string) []*chatInputRequest {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cleanupLocked(b.now())
	requests := make([]*chatInputRequest, 0)
	for _, req := range b.requests {
		if req != nil && req.ProjectID == strings.TrimSpace(projectID) {
			requests = append(requests, cloneChatInputRequest(req))
		}
	}
	sort.Slice(requests, func(i, j int) bool { return requests[i].CreatedAt.Before(requests[j].CreatedAt) })
	return requests
}

func (b *chatInputRequestBroker) expire(id string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	delete(b.requests, strings.TrimSpace(id))
	b.cleanupLocked(b.now())
	b.mu.Unlock()
}

func (b *chatInputRequestBroker) cleanupLocked(now time.Time) {
	for id, req := range b.requests {
		if req == nil || !now.Before(req.ExpiresAt) {
			delete(b.requests, id)
		}
	}
}

func (h *Handler) executeRequestUserInputTool(ctx context.Context, params streamingResponseParams, input json.RawMessage) (string, error) {
	if params.Surface != "" && params.Surface != chatcontrol.SurfaceWeb {
		return "", fmt.Errorf("request_user_input is available only on web Chat")
	}
	if params.IsTaskFollowup {
		return "", fmt.Errorf("request_user_input is available only on web Chat, not task thread follow-ups")
	}
	projectID := strings.TrimSpace(params.ProjectID)
	if projectID == "" {
		return "", fmt.Errorf("request_user_input: no current project")
	}
	var req requestUserInputToolInput
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", err
	}
	for i := range req.Questions {
		q := &req.Questions[i]
		q.Projects = nil // Catalog is server-owned, never supplied by the model.
		if q.Kind == "projects" {
			projects, err := h.projectRepo.ListSelectorOptions(ctx)
			if err != nil {
				return "", err
			}
			for _, project := range projects {
				q.Projects = append(q.Projects, events.ChatInputProject{ID: project.ID, Name: project.Name})
			}
			q.Options = []chatInputRequestOption{{Label: "All projects", Description: "Use all projects listed now."}, {Label: "Specific projects", Description: "Choose one or more projects."}}
		}
	}
	if err := validateChatInputQuestions(req.Questions); err != nil {
		return "", err
	}
	if h.chatInputRequests == nil {
		h.chatInputRequests = newChatInputRequestBroker()
	}
	pending, err := h.chatInputRequests.create(projectID, params.ExecID, req.Questions)
	if err != nil {
		return "", err
	}
	if err := h.persistChatInputRequest(ctx, pending); err != nil {
		h.chatInputRequests.expire(pending.ID)
		return "", err
	}
	if h.chatBroadcaster == nil {
		h.chatInputRequests.expire(pending.ID)
		return "", fmt.Errorf("chat live updates unavailable")
	}
	h.publishChatEvent(events.ChatEvent{
		Type:      events.ChatUserInputRequested,
		ProjectID: projectID,
		ExecID:    params.ExecID,
		InputRequest: &events.ChatInputRequestEvent{
			ID:        pending.ID,
			ExecID:    pending.ExecID,
			ExpiresAt: pending.ExpiresAt.UTC().Format(time.RFC3339),
			Questions: chatInputQuestionsForEvent(pending.Questions),
		},
	})
	answers, err := h.chatInputRequests.wait(ctx, pending.ID)
	if err == context.DeadlineExceeded {
		h.executionInputsChanged(pending.ExecID)
	}
	if err != nil {
		return "", err
	}
	out, err := json.Marshal(map[string]any{"ok": true, "request_id": pending.ID, "answers": answers})
	return string(out), err
}

func (h *Handler) requireChatInputProject(ctx context.Context, projectID string, permission authz.Permission) error {
	if h.projectAccessSvc != nil {
		if err := h.projectAccessSvc.Require(ctx, projectID, permission); err != nil {
			return projectAccessHTTPError(err)
		}
	}
	if h.projectRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "project repository unavailable")
	}
	project, err := h.projectRepo.GetByID(ctx, projectID)
	if err != nil {
		return err
	}
	if project == nil {
		return echo.NewHTTPError(http.StatusForbidden, "project not found")
	}
	return nil
}

func (h *Handler) ChatInputRequestAnswer(c echo.Context) error {
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "input request id is required")
	}
	var payload chatInputRequestAnswerPayload
	if strings.Contains(strings.ToLower(c.Request().Header.Get("Content-Type")), "application/json") {
		if err := json.NewDecoder(c.Request().Body).Decode(&payload); err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "invalid JSON answer payload")
		}
	} else {
		payload.ProjectID = c.FormValue("project_id")
		payload.Answers = []chatInputRequestAnswer{{QuestionID: c.FormValue("question_id"), Label: c.FormValue("label"), CustomAnswer: c.FormValue("custom_answer")}}
	}
	args := inputAnswerArgs{InputID: id, Payload: payload}
	// Only the session-backed, same-origin browser decision can authorize an installation.
	args.HumanDecision = h.requireDependencyHuman(c) == nil
	_, err := actInputAnswer(h, c.Request().Context(), args)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]any{"ok": true})
}

type inputAnswerArgs struct {
	InputID       string
	Payload       chatInputRequestAnswerPayload
	HumanDecision bool
}

var actInputAnswer = defineAction("chat.input.answer", func(h *Handler, ctx context.Context, a inputAnswerArgs) (string, authz.Permission, error) {
	return strings.TrimSpace(a.Payload.ProjectID), authz.Edit, nil
}, func(h *Handler, ctx context.Context, a inputAnswerArgs) (struct{}, error) {
	return struct{}{}, h.answerChatInput(ctx, a)
})

func (h *Handler) answerChatInput(ctx context.Context, a inputAnswerArgs) error {
	id, payload := a.InputID, a.Payload
	projectID := strings.TrimSpace(payload.ProjectID)
	if err := h.requireChatInputProject(ctx, projectID, authz.Edit); err != nil {
		return err
	}
	if projectID == models.AllProjectsID && h.projectAccessSvc != nil {
		requests, err := h.listChatInputRequests(ctx, projectID)
		if err != nil {
			return err
		}
		found := false
		for _, request := range requests {
			if request.ID == id {
				found = true
				break
			}
		}
		if !found {
			return echo.NewHTTPError(http.StatusNotFound, "input request not found")
		}
	}
	if h.chatInputRequestRepo != nil {
		record, err := h.chatInputRequestRepo.Get(ctx, id)
		if err != nil {
			return err
		}
		if record != nil {
			_, installation, err := record.DecodeQuestions()
			if err != nil {
				return err
			}
			if installation != nil {
				if !a.HumanDecision {
					return statusErr(http.StatusForbidden, "same-origin UI decision required")
				}
				return h.answerSkillInstallationLocal(ctx, record, payload)
			}
		}
	}
	reserved, err := h.chatInputRequests.reserve(id, projectID, payload.Answers)
	recovered := false
	var resolved *chatInputRequest
	if err != nil {
		if httpErr, ok := err.(*echo.HTTPError); !ok || httpErr.Code != http.StatusGone {
			return err
		}
		var recoveredErr error
		resolved, recovered, recoveredErr = h.resolvePersistedChatInputRequest(ctx, id, projectID, payload.Answers)
		if recoveredErr != nil {
			return recoveredErr
		}
	} else {
		// Persist before waking the waiting tool call, so a failed save leaves the
		// request pending and answerable again. The deferred release also covers
		// early returns and panics; after commit it only clears an already-cleared flag.
		defer h.chatInputRequests.release(reserved)
		if err := h.persistChatInputRequestResolution(ctx, id, projectID, cloneChatInputAnswers(payload.Answers)); err != nil {
			return err
		}
		resolved = h.chatInputRequests.commit(reserved, payload.Answers)
	}
	if recovered {
		h.completeRecoveredChatInputExecution(ctx, resolved)
	}
	if h.chatBroadcaster != nil {
		h.publishChatEvent(events.ChatEvent{
			ActorUserID:  models.ActorUserID(ctx),
			Type:         events.ChatUserInputResolved,
			ProjectID:    projectID,
			ExecID:       resolved.ExecID,
			InputRequest: chatInputRequestForEvent(resolved),
		})
	}
	return nil
}

func (h *Handler) ChatInputRequests(c echo.Context) error {
	projectID := strings.TrimSpace(c.QueryParam("project_id"))
	if projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project_id is required")
	}
	if err := h.requireChatInputProject(c.Request().Context(), projectID, authz.View); err != nil {
		return err
	}
	if executionID := strings.TrimSpace(c.QueryParam("execution_id")); executionID != "" {
		items, err := h.executionInputRequestEvents(c.Request().Context(), projectID, executionID)
		if err != nil {
			return err
		}
		return render(c, http.StatusOK, pages.ChatInputRequestCards(items))
	}
	items, err := h.chatInputRequestEvents(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, pages.ChatInputRequestCards(items))
}

// Installation approvals remain recoverable after the original wait expires.
func pendingExecutionInput(record persistence.ChatInputRequestRecord) (*events.ChatInputRequestEvent, error) {
	if record.Status != persistence.ChatInputRequestPending {
		return nil, nil
	}
	req, err := chatInputRequestFromRecord(record)
	if err != nil {
		return nil, err
	}
	if req.Installation == nil && !time.Now().Before(req.ExpiresAt) {
		return nil, nil
	}
	return chatInputRequestForEvent(req), nil
}

func (h *Handler) executionInputRequestEvents(ctx context.Context, projectID, executionID string) ([]*events.ChatInputRequestEvent, error) {
	records, err := h.chatInputRequestRepo.ListByExecutions(ctx, projectID, []string{executionID})
	if err != nil {
		return nil, err
	}
	var items []*events.ChatInputRequestEvent
	for _, record := range records {
		item, err := pendingExecutionInput(record)
		if err != nil {
			return nil, err
		}
		if item != nil {
			items = append(items, item)
		}
	}
	return items, nil
}

func (h *Handler) chatInputRequestEvents(ctx context.Context, projectID string) ([]*events.ChatInputRequestEvent, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, nil
	}
	requests, err := h.listChatInputRequests(ctx, projectID)
	if err != nil {
		return nil, err
	}
	items := make([]*events.ChatInputRequestEvent, 0, len(requests))
	for _, req := range requests {
		execution, err := h.execRepo.GetByID(persistence.WithExecutionMetadata(ctx), req.ExecID)
		if err != nil {
			return nil, err
		}
		var task *models.Task
		if execution != nil {
			if task, err = h.taskRepo.GetByID(ctx, execution.TaskID); err != nil {
				return nil, err
			}
		}
		// Page side-chat questions belong to their page; installs only run from Chat.
		if task != nil && task.Category == models.CategoryPageChat {
			continue
		}
		if req.Installation != nil && (task == nil || task.Category != models.CategoryChat) {
			continue
		}
		items = append(items, chatInputRequestForEvent(req))
	}
	return items, nil
}

func (h *Handler) persistChatInputRequest(ctx context.Context, req *chatInputRequest) error {
	if h == nil || h.chatInputRequestRepo == nil || req == nil {
		return nil
	}
	questionsJSON, err := json.Marshal(req.Questions)
	if err != nil {
		return fmt.Errorf("encoding chat input request questions: %w", err)
	}
	if req.Installation != nil {
		questionsJSON, err = json.Marshal(persistence.ChatInputRequestPayload{Kind: "skill_installation", Questions: questionsJSON, Installation: req.Installation})
		if err != nil {
			return err
		}
	}
	err = h.chatInputRequestRepo.Create(ctx, persistence.ChatInputRequestRecord{
		ID:            req.ID,
		ProjectID:     req.ProjectID,
		ExecutionID:   req.ExecID,
		QuestionsJSON: string(questionsJSON),
		ExpiresAt:     req.ExpiresAt,
	})
	if err == nil {
		h.executionInputsChanged(req.ExecID)
	}
	return err
}

func (h *Handler) persistChatInputRequestResolution(ctx context.Context, id, projectID string, answers []chatInputRequestAnswer) error {
	if h == nil || h.chatInputRequestRepo == nil {
		return nil
	}
	answersJSON, err := json.Marshal(cloneChatInputAnswers(answers))
	if err != nil {
		return fmt.Errorf("encoding chat input request answers: %w", err)
	}
	record, err := h.chatInputRequestRepo.Resolve(ctx, id, projectID, string(answersJSON))
	if err == nil && record != nil {
		h.executionInputsChanged(record.ExecutionID)
	}
	return err
}

func (h *Handler) listChatInputRequests(ctx context.Context, projectID string) ([]*chatInputRequest, error) {
	live := h.chatInputRequests.listProject(projectID)
	allowed := func(req *chatInputRequest) bool {
		return projectID != models.AllProjectsID || h.projectAccessSvc == nil || h.projectAccessSvc.ChatResourceAllowed(ctx, "execution", req.ExecID) == nil
	}
	filtered := live[:0]
	for _, req := range live {
		if allowed(req) {
			filtered = append(filtered, req)
		}
	}
	live = filtered
	byID := make(map[string]*chatInputRequest, len(live))
	for _, req := range live {
		byID[req.ID] = req
	}
	if h == nil || h.chatInputRequestRepo == nil {
		return live, nil
	}
	records, err := h.chatInputRequestRepo.ListActiveByProject(ctx, projectID, time.Now())
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		if _, exists := byID[record.ID]; exists {
			continue
		}
		req, err := chatInputRequestFromRecord(record)
		if err != nil {
			return nil, err
		}
		if !allowed(req) {
			continue
		}
		byID[req.ID] = req
		live = append(live, req)
	}
	sort.Slice(live, func(i, j int) bool { return live[i].CreatedAt.Before(live[j].CreatedAt) })
	return live, nil
}

func (h *Handler) resolvePersistedChatInputRequest(ctx context.Context, id, projectID string, answers []chatInputRequestAnswer) (*chatInputRequest, bool, error) {
	if h == nil || h.chatInputRequestRepo == nil {
		return nil, false, echo.NewHTTPError(http.StatusGone, "input request is missing, expired, or already resolved")
	}
	record, err := h.chatInputRequestRepo.Get(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if record == nil || record.ProjectID != projectID || record.Status != persistence.ChatInputRequestPending || !time.Now().Before(record.ExpiresAt) {
		return nil, false, echo.NewHTTPError(http.StatusGone, "input request is missing, expired, or already resolved")
	}
	req, err := chatInputRequestFromRecord(*record)
	if err != nil {
		return nil, false, err
	}
	if err := validateChatInputAnswers(req.Questions, answers); err != nil {
		return nil, false, echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	req.resolved = true
	req.Answers = cloneChatInputAnswers(answers)
	if err := h.persistChatInputRequestResolution(ctx, id, projectID, req.Answers); err != nil {
		return nil, false, err
	}
	return req, true, nil
}

func (h *Handler) completeRecoveredChatInputExecution(ctx context.Context, req *chatInputRequest) {
	if h == nil || h.execRepo == nil || req == nil || strings.TrimSpace(req.ExecID) == "" {
		return
	}
	if req.Installation != nil {
		actor, err := h.installationRecoveryContext(ctx, req.ProjectID, req.ExecID)
		if err != nil {
			applog.Infof("[handler] installation recovery execution=%s: %v", req.ExecID, err)
			return
		}
		ctx = actor
	}
	exec, err := h.execRepo.GetByID(persistence.WithExecutionMetadata(ctx), req.ExecID)
	if err != nil || exec == nil || (exec.Status != models.ExecRunning && exec.Status != models.ExecQueued) {
		return
	}
	const message = "The app restarted while waiting for this input request, so the original response cannot resume. Send a new Chat message to continue."
	if err := h.execRepo.Complete(ctx, req.ExecID, models.ExecFailed, "", message, 0, 0); err != nil {
		applog.Infof("[handler] recovered input execution=%s completion failed: %v", req.ExecID, err)
		return
	}
	h.publishExecutionTerminal(req.ExecID, models.ExecFailed, message)
	h.PromoteQueuedChatInput(req.ProjectID)
}

func chatInputRequestFromRecord(record persistence.ChatInputRequestRecord) (*chatInputRequest, error) {
	var questions []chatInputRequestQuestion
	raw, installation, err := record.DecodeQuestions()
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &questions); err != nil {
		return nil, fmt.Errorf("decoding chat input request questions: %w", err)
	}
	var answers []chatInputRequestAnswer
	if strings.TrimSpace(record.AnswersJSON) != "" {
		if err := json.Unmarshal([]byte(record.AnswersJSON), &answers); err != nil {
			return nil, fmt.Errorf("decoding chat input request answers: %w", err)
		}
	}
	return &chatInputRequest{
		Installation: installation,
		ID:           record.ID,
		ProjectID:    record.ProjectID,
		ExecID:       record.ExecutionID,
		Questions:    cloneChatInputQuestions(questions),
		Answers:      cloneChatInputAnswers(answers),
		CreatedAt:    record.CreatedAt,
		ExpiresAt:    record.ExpiresAt,
		answerCh:     make(chan []chatInputRequestAnswer, 1),
		resolved:     record.Status == persistence.ChatInputRequestResolved,
	}, nil
}

func chatInputRequestForEvent(req *chatInputRequest) *events.ChatInputRequestEvent {
	if req == nil {
		return nil
	}
	answers := make([]events.ChatInputRequestAnswer, 0, len(req.Answers))
	for _, answer := range req.Answers {
		answers = append(answers, events.ChatInputRequestAnswer{QuestionID: answer.QuestionID, Label: answer.Label, ProjectIDs: append([]string(nil), answer.ProjectIDs...)})
	}
	var installation json.RawMessage
	if req.Installation != nil {
		installation = req.Installation.Manifest
	}
	return &events.ChatInputRequestEvent{
		ProjectID: req.ProjectID, Installation: installation,
		ID: req.ID, ExecID: req.ExecID, ExpiresAt: req.ExpiresAt.UTC().Format(time.RFC3339),
		Questions: chatInputQuestionsForEvent(req.Questions), Answers: answers, Completed: req.resolved,
	}
}

func cloneChatInputRequest(req *chatInputRequest) *chatInputRequest {
	if req == nil {
		return nil
	}
	clone := *req
	clone.Questions = cloneChatInputQuestions(req.Questions)
	clone.Answers = cloneChatInputAnswers(req.Answers)
	return &clone
}

func validateChatInputQuestions(questions []chatInputRequestQuestion) error {
	if len(questions) < 1 || len(questions) > 3 {
		return fmt.Errorf("request_user_input requires 1 to 3 questions")
	}
	seen := map[string]bool{}
	for i, q := range questions {
		qid := strings.TrimSpace(q.ID)
		if q.Kind != "" && q.Kind != "projects" {
			return fmt.Errorf("unknown question kind %q", q.Kind)
		}
		if qid == "" {
			return fmt.Errorf("question %d id is required", i+1)
		}
		if seen[qid] {
			return fmt.Errorf("duplicate question id %q", qid)
		}
		seen[qid] = true
		if strings.TrimSpace(q.Question) == "" {
			return fmt.Errorf("question %q text is required", qid)
		}
		if len(q.Options) < 2 || len(q.Options) > 3 {
			return fmt.Errorf("question %q requires 2 to 3 options", qid)
		}
		labels := map[string]bool{}
		for _, opt := range q.Options {
			label := strings.TrimSpace(opt.Label)
			if label == "" {
				return fmt.Errorf("question %q option label is required", qid)
			}
			if labels[label] {
				return fmt.Errorf("question %q has duplicate option label %q", qid, label)
			}
			labels[label] = true
			if strings.TrimSpace(opt.Description) == "" {
				return fmt.Errorf("question %q option %q description is required", qid, label)
			}
		}
	}
	return nil
}

func validateChatInputAnswers(questions []chatInputRequestQuestion, answers []chatInputRequestAnswer) error {
	if len(answers) != len(questions) {
		return fmt.Errorf("answer must include exactly one option for each question")
	}
	allowed := map[string]map[string]bool{}
	for _, q := range questions {
		labels := map[string]bool{}
		for _, opt := range q.Options {
			labels[strings.TrimSpace(opt.Label)] = true
		}
		allowed[strings.TrimSpace(q.ID)] = labels
	}
	questionByID := map[string]chatInputRequestQuestion{}
	for _, q := range questions {
		questionByID[strings.TrimSpace(q.ID)] = q
	}
	seen := map[string]bool{}
	for _, ans := range answers {
		qid := strings.TrimSpace(ans.QuestionID)
		label := strings.TrimSpace(ans.Label)
		customAnswer := strings.TrimSpace(ans.CustomAnswer)
		if qid == "" || (label == "" && customAnswer == "") {
			return fmt.Errorf("answer question_id and either label or custom_answer are required")
		}
		if label != "" && customAnswer != "" {
			return fmt.Errorf("answer for question %q must use either label or custom_answer, not both", qid)
		}
		if len(customAnswer) > 2000 {
			return fmt.Errorf("custom answer for question %q is too long", qid)
		}
		q := questionByID[qid]
		if q.Kind == "projects" {
			if customAnswer != "" {
				return fmt.Errorf("select projects using the project picker")
			}
			catalog := map[string]bool{}
			for _, p := range q.Projects {
				catalog[p.ID] = true
			}
			picked := map[string]bool{}
			for _, id := range ans.ProjectIDs {
				if !catalog[id] || picked[id] {
					return fmt.Errorf("invalid or duplicate project %q", id)
				}
				picked[id] = true
			}
			if label == "Specific projects" && len(picked) == 0 {
				return fmt.Errorf("select at least one project")
			}
			if label == "All projects" && len(picked) != len(catalog) {
				return fmt.Errorf("all projects must include the displayed catalog")
			}
		} else if len(ans.ProjectIDs) != 0 {
			return fmt.Errorf("project IDs require a projects question")
		}
		labels := allowed[qid]
		if labels == nil {
			return fmt.Errorf("unknown question id %q", qid)
		}
		if seen[qid] {
			return fmt.Errorf("duplicate answer for question %q", qid)
		}
		seen[qid] = true
		if customAnswer == "" && !labels[label] {
			return fmt.Errorf("invalid option %q for question %q", label, qid)
		}
	}
	return nil
}

func cloneChatInputQuestions(in []chatInputRequestQuestion) []chatInputRequestQuestion {
	out := make([]chatInputRequestQuestion, len(in))
	for i, q := range in {
		out[i] = chatInputRequestQuestion{ID: strings.TrimSpace(q.ID), Question: strings.TrimSpace(q.Question), Kind: q.Kind, Projects: append([]events.ChatInputProject(nil), q.Projects...)}
		out[i].Options = make([]chatInputRequestOption, len(q.Options))
		for j, opt := range q.Options {
			out[i].Options[j] = chatInputRequestOption{Label: strings.TrimSpace(opt.Label), Description: strings.TrimSpace(opt.Description)}
		}
	}
	return out
}

func cloneChatInputAnswers(in []chatInputRequestAnswer) []chatInputRequestAnswer {
	out := make([]chatInputRequestAnswer, len(in))
	for i, ans := range in {
		label := strings.TrimSpace(ans.Label)
		if customAnswer := strings.TrimSpace(ans.CustomAnswer); customAnswer != "" {
			label = customAnswer
		}
		out[i] = chatInputRequestAnswer{QuestionID: strings.TrimSpace(ans.QuestionID), Label: label, ProjectIDs: append([]string(nil), ans.ProjectIDs...)}
	}
	return out
}

func chatInputQuestionsForEvent(in []chatInputRequestQuestion) []events.ChatInputRequestQuestion {
	out := make([]events.ChatInputRequestQuestion, len(in))
	for i, q := range in {
		out[i] = events.ChatInputRequestQuestion{ID: q.ID, Question: q.Question, Kind: q.Kind, Projects: append([]events.ChatInputProject(nil), q.Projects...)}
		out[i].Options = make([]events.ChatInputRequestOption, len(q.Options))
		for j, opt := range q.Options {
			out[i].Options[j] = events.ChatInputRequestOption{Label: opt.Label, Description: opt.Description}
		}
	}
	return out
}
