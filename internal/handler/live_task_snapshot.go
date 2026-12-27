package handler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func (cmd liveCommand) signalTiming() {
	select {
	case cmd.timingChanged <- struct{}{}:
	default:
	}
}

type taskTiming struct {
	TaskID      string            `json:"task_id"`
	Started     int64             `json:"started"`
	ElapsedMs   int64             `json:"elapsed_ms"`
	Duration    int64             `json:"duration"`
	Label       string            `json:"duration_label"`
	Status      models.TaskStatus `json:"status"`
	StatusLabel string            `json:"status_label"`
	StatusClass string            `json:"status_class"`
}

// Coalesce invalidations during reads. Retry only transient failures, with
// a finite budget, without blocking the thread's file-change subscription.
func (h *Handler) streamTaskTiming(ctx context.Context, cmd liveCommand, send func(liveFrame) bool) {
	server, _ := remoteid.ServerOf(cmd.TaskID)
	ctx = remote.WithServer(ctx, server)
	for {
		select {
		case <-ctx.Done():
			return
		case <-cmd.timingChanged:
		}
		for attempt := 0; attempt < 4; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second << (attempt - 1)):
				case <-cmd.timingChanged:
				}
			}
			task, err := h.taskRepo.GetThreadRenderMetadata(ctx, cmd.TaskID)
			if err != nil {
				continue
			}
			if task == nil || task.ProjectID != cmd.TaskProjectID || task.Category == models.CategoryPageChat || task.Category == models.CategoryChat {
				break
			}
			m, err := h.execRepo.GetTaskExecutionMetrics(ctx, cmd.TaskID)
			if err != nil {
				continue
			}
			data := taskTiming{
				TaskID: cmd.TaskID, Duration: m.LatestDurationMs, Label: components.FormatDuration(m.LatestDurationMs),
				Status: task.Status, StatusLabel: components.StatusLabelForTask(task.Status, task.Category), StatusClass: components.StatusBadgeClass(task.Status),
			}
			if m.LatestStartedAt != nil {
				data.Started = m.LatestStartedAt.UnixMilli()
				data.ElapsedMs = m.ElapsedMs()
			}
			if !send(liveFrame{Event: "task_timing", Data: data}) {
				return
			}
			break
		}
	}
}

// executionReads belongs to one socket. Only in-flight execution reads are
// registered. Task status notifications have no execution ID, so group reads
// by task and narrow to the execution when the producer supplies its ID.
type executionReads struct {
	mu     sync.Mutex
	byTask map[string]map[*executionRead]struct{}
}

type executionRead struct {
	id      string
	mu      sync.Mutex
	running bool
}

func (r *executionReads) begin(cmd liveCommand) (*executionRead, func()) {
	read := &executionRead{id: cmd.ExecID}
	r.mu.Lock()
	if r.byTask == nil {
		r.byTask = make(map[string]map[*executionRead]struct{})
	}
	if r.byTask[cmd.TaskID] == nil {
		r.byTask[cmd.TaskID] = make(map[*executionRead]struct{})
	}
	r.byTask[cmd.TaskID][read] = struct{}{}
	r.mu.Unlock()
	return read, func() {
		r.mu.Lock()
		delete(r.byTask[cmd.TaskID], read)
		if len(r.byTask[cmd.TaskID]) == 0 {
			delete(r.byTask, cmd.TaskID)
		}
		r.mu.Unlock()
	}
}

// Called by producers before queueing a notification, never by the socket
// writer. Either the read has already queued its reply or it sees the change.
func (r *executionReads) beforeNotify(data any) {
	switch v := data.(type) {
	case events.TaskEvent:
		if v.Type == events.TaskThreadExecutionRunning || (v.Type == events.TaskStatusChanged && v.Status == string(models.StatusRunning)) {
			r.mu.Lock()
			r.markRunningLocked(v.TaskID, v.ExecID)
			r.mu.Unlock()
		}
	case taskPatch:
		r.mu.Lock()
		defer r.mu.Unlock()
		for id := range r.byTask {
			if task := v.Tasks[id]; task.Status == models.StatusRunning {
				r.markRunningLocked(id, task.Execution)
			}
		}
	}
}

func (r *executionReads) markRunningLocked(taskID, execID string) {
	for read := range r.byTask[taskID] {
		if execID != "" && read.id != execID {
			continue
		}
		read.mu.Lock()
		read.running = true
		read.mu.Unlock()
	}
}

// Do not hold the publication lock across database or remote I/O. A running
// notification can proceed immediately. Only an overlapping stale read needs
// one fresh snapshot, using the original request deadline and authorization.
func (h *Handler) sendTaskSnapshot(ctx context.Context, cmd liveCommand, reads *executionReads, emit func(liveFrame) bool) {
	var read *executionRead
	if (cmd.Mode == "execution" || cmd.Mode == "revision") && cmd.ExecID != "" {
		var finish func()
		read, finish = reads.begin(cmd)
		defer finish()
	}
	snapshot, err := h.readTaskSnapshot(ctx, cmd)
	if read != nil && err == nil && snapshot.queued() {
		read.mu.Lock()
		if !read.running {
			// Keep the publication lock until the queued result is on the wire queue.
			defer read.mu.Unlock()
		} else {
			read.mu.Unlock()
			snapshot, err = h.readTaskSnapshot(ctx, cmd)
			// A lagging owner may still return queued. Use the existing bounded
			// retry policy rather than overwriting an observed running state.
			if err == nil && snapshot.queued() {
				err = errors.New("execution snapshot still queued after running notification")
			}
		}
	}
	var httpErr *echo.HTTPError
	if errors.Is(err, authz.ErrDenied) || (errors.As(err, &httpErr) && (httpErr.Code == http.StatusForbidden || httpErr.Code == http.StatusNotFound || httpErr.Code == http.StatusUnauthorized)) {
		emit(liveFrame{Event: "error", Data: "access blocked"})
	} else if err != nil {
		emit(liveFrame{Event: "error", Data: "task snapshot unavailable"})
	} else {
		emit(liveFrame{Event: "done", Data: snapshot})
	}
}

type taskSnapshot struct {
	Pane   *paneBootstrap       `json:"pane,omitempty"`
	Prompt string               `json:"prompt,omitempty"`
	HTML   string               `json:"html,omitempty"`
	TurnID string               `json:"turnID,omitempty"`
	State  *taskTranscriptState `json:"state,omitempty"`
}

func (s taskSnapshot) queued() bool {
	return s.State != nil && (s.State.ExpectedStatus == models.ExecQueued || s.State.Status == models.StatusQueued)
}

type taskTranscriptState struct {
	Earlier        bool                   `json:"earlier"`
	Revision       string                 `json:"revision"`
	Status         models.TaskStatus      `json:"status"`
	Category       models.TaskCategory    `json:"category"`
	Model          *string                `json:"model"`
	Agent          *string                `json:"agent"`
	Pairs          []string               `json:"pairs"`
	ExpectedStatus models.ExecutionStatus `json:"expectedStatus,omitempty"`
	OutputHash     string                 `json:"outputHash,omitempty"`
	ErrorHash      string                 `json:"errorHash,omitempty"`
}

func transcriptHash(text string) string {
	hash := fnv.New64a()
	hash.Write([]byte(text))
	return fmt.Sprintf("%x", hash.Sum64())
}

// Scope missing conversation content and full prompts to the authorized task.
func (h *Handler) readTaskSnapshot(ctx context.Context, cmd liveCommand) (taskSnapshot, error) {
	var result taskSnapshot
	if cmd.Chat {
		return h.readChatSnapshot(ctx, cmd)
	}
	if cmd.TaskID == "" || cmd.ProjectID == "" || models.IsAggregateProject(cmd.ProjectID) || h.taskRepo == nil {
		return result, authz.ErrDenied
	}
	server, _ := remoteid.ServerOf(cmd.TaskID)
	if projectServer, _ := remoteid.ServerOf(cmd.ProjectID); projectServer != server {
		return result, authz.ErrDenied
	}
	ctx = remote.WithServer(ctx, server)
	if h.projectAccessSvc != nil {
		if err := h.projectAccessSvc.Require(ctx, cmd.ProjectID, authz.View); err != nil {
			return result, err
		}
	}
	var page pluginThreadResult
	if cmd.InstanceID != "" {
		// Resolve on the owner. A browser-supplied task ID cannot select a page conversation.
		if owner, _ := remoteid.ServerOf(cmd.InstanceID); owner != server || (server == "" && h.pagePlugins == nil) {
			return result, authz.ErrDenied
		}
		var err error
		page, err = actPluginThread(h, ctx, PluginRefArgs{ProjectID: cmd.ProjectID, InstanceID: cmd.InstanceID})
		if err != nil {
			return result, err
		}
		if page.InstanceID != cmd.InstanceID || page.ProjectID != cmd.ProjectID || page.TaskID != cmd.TaskID {
			return result, authz.ErrDenied
		}
		ctx = components.WithThreadSurface(ctx, pluginThreadSurface(page.InstanceID, page.ProjectID))
	}
	owned, err := h.taskRepo.IsPageConversation(ctx, cmd.TaskID)
	if err != nil {
		return result, err
	}
	if owned != (cmd.InstanceID != "") {
		return result, authz.ErrDenied
	}
	// The remote owner checks workspace visibility in GetByIDForProject below.
	// ChatResourceAllowed is a local-only operation.
	if server == "" && h.projectAccessSvc != nil {
		if err := h.projectAccessSvc.ChatResourceAllowed(ctx, "task", cmd.TaskID); err != nil {
			return result, err
		}
	}
	// Use the owning task for the composer stop target, including swarm roles.
	task, err := h.taskRepo.GetByIDForProject(ctx, cmd.ProjectID, cmd.TaskID)
	if err != nil {
		return result, err
	}
	if task == nil || task.ProjectID != cmd.ProjectID || task.Category == models.CategoryChat || (task.Category == models.CategoryPageChat) != owned {
		return result, authz.ErrDenied
	}
	if cmd.TaskPane {
		ctx = components.WithTaskPane(ctx)
	}
	var component templ.Component
	switch cmd.Mode {
	case "open", "inspector":
		if owned || !cmd.TaskPane {
			return result, authz.ErrDenied
		}
		if cmd.Mode == "open" {
			return h.openTaskPane(ctx, task)
		}
		ctx, component, err = h.taskInspectorSection(ctx, task, cmd.Panel, cmd.WorkspaceID)
	case "goal", "schedule", "chain", "reviews":
		if owned {
			return result, authz.ErrDenied
		}
		switch cmd.Mode {
		case "reviews":
			if h.reviewCommentRepo == nil {
				return result, errors.New("review comments unavailable")
			}
			comments, err := h.reviewCommentRepo.ListByTask(ctx, task.ID)
			if err != nil {
				return result, err
			}
			component = components.ReviewCommentList(comments, task.ID, task.ProjectID)
		case "goal":
			if h.taskGoalSvc == nil {
				return result, errors.New("goal service unavailable")
			}
			goal, err := h.taskGoalSvc.GetGoal(ctx, task.ID)
			if err != nil {
				return result, err
			}
			component = pages.TaskGoalPanel(task.ID, goal)
		case "schedule":
			schedules, err := h.scheduleRepo.ListByTask(ctx, task.ID)
			if err != nil {
				return result, err
			}
			component = pages.TaskSchedulePanel(task, schedules)
		case "chain":
			agents, err := h.llmConfigRepo.ListBadgeOptions(ctx)
			if err != nil {
				return result, err
			}
			component = pages.TaskChainPanel(task, agents)
		}
	case "prompt":
		if owned {
			return result, authz.ErrDenied
		}
		result.Prompt = task.Prompt
		return result, nil
	case "thread", "execution", "revision":
		limit := cmd.Limit
		if limit < 1 || limit > taskThreadWindowLimitMax {
			limit = taskThreadWindowLimitDefault
		}
		executions, earlier, err := h.loadTaskExecutionWindow(ctx, cmd.TaskID, "", limit)
		if err != nil {
			return result, err
		}
		if cmd.Mode == "thread" {
			component = h.taskThreadComponent(ctx, task, executions, earlier, limit, threadRenderOptions{snapshot: true, keepComposer: true, preserved: cmd.Preserved})
			break
		}
		if task.AgentID == nil {
			agents, err := h.llmConfigRepo.ListPickerOptions(ctx)
			if err != nil {
				return result, err
			}
			task = h.taskThreadRenderTaskWithEffectiveAgent(ctx, task, agents)
		}
		state := &taskTranscriptState{
			Revision: components.TaskThreadRevision(task, executions),
			Status:   task.Status, Category: task.Category, Earlier: earlier,
			Model: task.AgentID, Agent: task.AgentDefinitionID,
		}
		result.State = state
		index := state.setExecutionRevisions(executions, cmd.ExecID)
		if cmd.Mode == "revision" {
			return result, nil
		}
		if index < 0 {
			return taskSnapshot{}, errors.New("execution outside task window")
		}
		exec := executions[index]
		attachments := h.loadMessageAttachmentsForTask(ctx, task, []models.Execution{exec}, "TaskExecutionStart")
		component = h.withTaskInputCards(ctx, task, []models.Execution{exec}, components.TaskExecutionStart(task, executions, index, earlier, attachments))
	case "questions":
		if owner, _ := remoteid.ServerOf(cmd.ExecID); cmd.ExecID == "" || owner != server {
			return result, authz.ErrDenied
		}
		taskID, err := h.execRepo.GetExecutionTaskID(ctx, cmd.ExecID)
		if errors.Is(err, sql.ErrNoRows) {
			return result, authz.ErrDenied
		}
		if err != nil {
			return result, err
		}
		if taskID != cmd.TaskID {
			return result, authz.ErrDenied
		}
		items, err := h.executionInputRequestEvents(ctx, cmd.ProjectID, cmd.ExecID)
		if err != nil {
			return result, err
		}
		component = pages.ChatInputRequestCards(items)
	case "queue":
		if h.threadInputRepo == nil {
			return result, errors.New("queue unavailable")
		}
		inputs, err := h.threadInputRepo.ListPendingForTask(ctx, cmd.TaskID)
		if err != nil {
			return result, err
		}
		active, err := h.activeConversationTaskExecution(ctx, cmd.TaskID)
		if err != nil {
			return result, err
		}
		if active != nil {
			result.TurnID = active.ID
		}
		endpoint := components.TaskQueuedSteerEndpoint
		if owned {
			endpoint = func(in models.ThreadInput) string { return pluginQueuedSteerURL(page.InstanceID, page.ProjectID, in) }
		}
		component = components.ChatComposerQueuedInputRowsForTask(inputs, endpoint, cmd.TaskID)
	case "composer":
		if owned {
			component = components.ChatComposerActionButtonOOB(components.PageChatFormID+"-primary-action", pluginAPI(page.InstanceID, page.ProjectID, "/chat/stop"), page.ExecID != "", page.ExecID)
		} else {
			component, err = h.taskThreadComposerActionComponent(ctx, task)
		}
	default:
		return result, authz.ErrDenied
	}
	if err != nil {
		return result, err
	}
	return h.renderLiveSnapshot(ctx, component, result)
}

func (h *Handler) renderLiveSnapshot(ctx context.Context, component templ.Component, result taskSnapshot) (taskSnapshot, error) {
	ctx = templateui.WithMessageAuthors(ctx, h.authEnabled())
	if h.localBackend != nil {
		ctx = templateui.WithLocalComposerEnabled(ctx, h.localBackend.Mode() == "on")
	}
	ctx = layout.WithDesktopMode(h.withTaskMachineContext(ctx), h.desktopMode)
	var html strings.Builder
	if err := component.Render(ctx, &html); err != nil {
		return result, err
	}
	result.HTML = html.String()
	return result, nil
}

func (state *taskTranscriptState) setExecutionRevisions(executions []models.Execution, expectedID string) int {
	index := -1
	state.Pairs = make([]string, len(executions))
	for i, exec := range executions {
		state.Pairs[i] = components.ChatExecutionRevision(exec)
		if exec.ID != expectedID {
			continue
		}
		index = i
		state.ExpectedStatus = exec.Status
		state.OutputHash = transcriptHash(exec.Output)
		if exec.Status == models.ExecFailed && exec.ErrorMessage != "" {
			state.ErrorHash = transcriptHash("Error: " + exec.ErrorMessage)
		}
	}
	return index
}
