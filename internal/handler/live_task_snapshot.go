package handler

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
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
			}
			if !send(liveFrame{Event: "task_timing", Data: data}) {
				return
			}
			break
		}
	}
}

type taskSnapshot struct {
	HTML   string               `json:"html,omitempty"`
	TurnID string               `json:"turnID,omitempty"`
	State  *taskTranscriptState `json:"state,omitempty"`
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

// The project feed already carries inspector fields. Only request missing
// conversation content, scoped to the authorized owner and mounted task.
func (h *Handler) readTaskSnapshot(ctx context.Context, cmd liveCommand) (taskSnapshot, error) {
	var result taskSnapshot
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
	owned, err := h.taskRepo.IsPageConversation(ctx, cmd.TaskID)
	if err != nil {
		return result, err
	}
	if owned {
		return result, authz.ErrDenied
	}
	if h.projectAccessSvc != nil {
		if err := h.projectAccessSvc.ChatResourceAllowed(ctx, "task", cmd.TaskID); err != nil {
			return result, err
		}
	}
	// Use the owning task for the composer stop target, including swarm roles.
	task, err := h.taskRepo.GetByIDForProject(ctx, cmd.ProjectID, cmd.TaskID)
	if err != nil {
		return result, err
	}
	if task == nil || task.ProjectID != cmd.ProjectID || task.Category == models.CategoryChat || task.Category == models.CategoryPageChat {
		return result, authz.ErrDenied
	}
	var component templ.Component
	switch cmd.Mode {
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
			Pairs: make([]string, len(executions)),
		}
		result.State = state
		index := -1
		for i, exec := range executions {
			state.Pairs[i] = components.ChatExecutionRevision(exec)
			if exec.ID == cmd.ExecID {
				index = i
			}
		}
		if index < 0 {
			if cmd.Mode == "revision" {
				return result, nil
			}
			return taskSnapshot{}, errors.New("execution outside task window")
		}
		exec := executions[index]
		state.ExpectedStatus = exec.Status
		state.OutputHash = transcriptHash(exec.Output)
		if cmd.Mode == "revision" {
			if exec.Status == models.ExecFailed && exec.ErrorMessage != "" {
				state.ErrorHash = transcriptHash("Error: " + exec.ErrorMessage)
			}
			return result, nil
		}
		attachments := h.loadMessageAttachmentsForTask(ctx, task, []models.Execution{exec}, "TaskExecutionStart")
		component = components.TaskExecutionStart(task, executions, index, earlier, attachments)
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
		component = components.ChatComposerQueuedInputRowsForTask(inputs, components.TaskQueuedSteerEndpoint, cmd.TaskID)
	case "composer":
		component, err = h.taskThreadComposerActionComponent(ctx, task)
	default:
		return result, authz.ErrDenied
	}
	if err != nil {
		return result, err
	}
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
