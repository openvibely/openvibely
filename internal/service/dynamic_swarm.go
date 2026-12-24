package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/chatcontrol"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func (s *LLMService) spawnWorker(ctx context.Context, caller models.Task, execID string, input json.RawMessage) (string, error) {
	var a struct {
		TaskCreationRequest
		ServerID string `json:"server_id"`
	}
	if err := chatcontrol.DecodeRuntimeToolInput(input, &a); err != nil {
		return "", err
	}
	if caller.SharedWorker() || caller.LegacySwarmParent() || execID == "" || s.execRepo == nil || s.taskSvc == nil || s.taskSvc.workerSvc == nil {
		return "", errors.New("worker creation requires an active lead execution")
	}
	if a.ServerID != "" || a.Agent != "" || a.AgentDefinitionID != "" || a.Chain != nil || a.Goal != "" || a.AutoMerge || a.AutoMergeOnGoalAchieved || a.MergeTargetBranch != "" || (a.GitAutoAction != "" && a.GitAutoAction != "off") || a.GitAutoTrigger != "" || (a.Category != "" && a.Category != "active") || a.SourceGitHubIssueNumber != 0 || a.SourceGitHubRepoURL != "" {
		return "", errors.New("workers run locally under the lead. Specify title, prompt and optional priority, tag, agent_id or effort only")
	}
	if w := s.taskSvc.workerSvc; w.runAccess != nil {
		if err := w.checkRunPermission(ctx, caller); err != nil {
			return "", err
		}
	}
	exec, err := s.execRepo.GetByID(persistence.WithExecutionMetadata(ctx), execID)
	if err != nil {
		return "", err
	}
	if exec == nil || exec.TaskID != caller.ID || exec.Status != models.ExecRunning {
		return "", errors.New("caller execution is no longer running")
	}
	if a.AgentID == "" {
		a.AgentID = exec.AgentConfigID
	}
	if a.AgentID != exec.AgentConfigID || a.Effort != "" {
		if s.llmConfigRepo == nil {
			return "", errors.New("worker model unavailable")
		}
		model, err := s.llmConfigRepo.GetByID(ctx, a.AgentID)
		if err != nil || model == nil {
			return "", errors.New("unknown worker model")
		}
		if a.Effort != "" && !models.ValidConversationEffort(*model, a.Effort) {
			return "", errors.New("unsupported worker effort for selected model")
		}
	}
	child := models.Task{
		ProjectID: caller.ProjectID, ParentTaskID: &caller.ID,
		SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm,
		Title: a.Title, Prompt: a.Prompt, Priority: a.Priority, Tag: models.TaskTag(a.Tag),
		AgentID: &a.AgentID, WorkerEffort: a.Effort,
	}
	if err := s.taskSvc.Create(ctx, &child); err != nil {
		return "", err
	}
	return taskToolJSON(map[string]any{"task_id": child.ID, "lead_id": caller.ID, "title": child.Title})
}

func taskToolJSON(v any) (string, error) { b, err := json.Marshal(v); return string(b), err }

func (s *LLMService) swarmTarget(ctx context.Context, caller models.Task, id string) (*models.Task, error) {
	if s.taskRepo == nil || id == "" || id == caller.ID {
		return nil, errors.New("provide another task ID")
	}
	target, err := s.taskRepo.GetTaskForSwarmInspection(ctx, caller.ProjectID, id, "")
	if err != nil {
		return nil, err
	}
	if target == nil || target.ProjectID != caller.ProjectID || target.ID != id {
		return nil, errors.New("unknown task in current project")
	}
	if caller.SharedWorker() && target.ID != *caller.ParentTaskID && !(target.SharedWorker() && *target.ParentTaskID == *caller.ParentTaskID) {
		return nil, errors.New("worker can only access its lead and siblings")
	}
	return target, nil
}

// Apply after composing the ordinary task tools, including follow-up runtimes.
func (s *LLMService) WithSwarmTools(rt *llmcontracts.RuntimeTools, t models.Task, executions ...string) *llmcontracts.RuntimeTools {
	if rt == nil || t.ID == "" || t.Category == models.CategoryChat {
		return rt
	}
	id := ""
	if len(executions) > 0 {
		id = executions[0]
	}
	policy := chatcontrol.TaskToolNames(t.CreatedVia)
	for _, d := range chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, true) {
		if (d.Name == "wait_for_task" || d.Name == "cancel_task") && policy[d.Name] && !rt.HasDefinition(d.Name) {
			rt.Definitions = append(rt.Definitions, d)
		}
	}
	allowed := func(name string) bool {
		if !t.SharedWorker() || chatcontrol.Get(name) == nil {
			return true
		}
		switch name {
		case "view_swarm", "send_to_task", "view_task_thread", "wait_for_task":
			return true
		}
		return false
	}
	defs := rt.Definitions[:0]
	for _, d := range rt.Definitions {
		if allowed(d.Name) {
			if d.Name == "cancel_task" {
				d.Description = "Stop one of your own swarm workers by task_id. Other workers continue."
			}
			defs = append(defs, d)
		}
	}
	rt.Definitions = defs
	var notified sync.Map
	base := rt.Executor
	rt.Executor = func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
		n := strings.ToLower(strings.TrimSpace(name))
		done := func(out string, err error) (string, bool, bool, error) { return out, true, err != nil, err }
		if !allowed(n) {
			return done("", errors.New("tool unavailable to swarm workers"))
		}
		var ref struct {
			ID    string `json:"task_id"`
			Title string
			Swarm bool
		}
		switch n {
		case "create_task", "view_swarm", "cancel_task", "send_to_task", "view_task_thread", "wait_for_task":
			if !rt.HasDefinition(n) {
				return "", false, false, nil
			}
			if err := chatcontrol.DecodeRuntimeToolInput(input, &ref); err != nil {
				return done("", err)
			}
		}
		switch n {
		case "create_task":
			if ref.Swarm {
				return done(s.spawnWorker(ctx, t, id, input))
			}
		case "view_swarm":
			if t.SharedWorker() || ref.ID == "current" || ref.ID == "" && ref.Title == "" {
				input, _ = json.Marshal(map[string]string{"task_id": t.ID})
				return done(ExecuteViewSwarmTool(ctx, s.taskRepo, t.ProjectID, input))
			}
		case "send_to_task", "view_task_thread":
			if t.SharedWorker() {
				if ref.Title != "" {
					return done("", errors.New("use task_id within this swarm"))
				}
				if _, err := s.swarmTarget(ctx, t, ref.ID); err != nil {
					return done("", err)
				}
			}
		case "cancel_task":
			if s.taskSvc != nil && s.taskSvc.workerSvc != nil && s.taskSvc.workerSvc.runAccess != nil {
				if err := s.taskSvc.workerSvc.checkRunPermission(ctx, t); err != nil {
					return done("", err)
				}
			}
			target, err := s.swarmTarget(ctx, t, ref.ID)
			if err != nil || !target.SharedWorker() || *target.ParentTaskID != t.ID || ref.Title != "" {
				return done("", errors.New("can only cancel your own worker by ID"))
			}
			return done(runChannelCancelTaskAction(ctx, channelTaskActionHandlerOptions{ProjectID: t.ProjectID, TaskRepo: s.taskRepo, TaskSvc: s.taskSvc, ExecRepo: s.execRepo, ThreadInputRepo: s.threadInputRepo}, input))
		case "wait_for_task":
			return done(s.waitForTask(ctx, t, input, &notified))
		}
		return base(ctx, name, input)
	}
	return rt
}

type waitLeaseKey struct{}
type waitLease struct {
	mu             sync.Mutex
	pool           *WorkerService
	project, model string
	owned          *bool
}

func (w *WorkerService) WithWaitCapacity(ctx context.Context, project, model string, owned *bool) context.Context {
	return context.WithValue(ctx, waitLeaseKey{}, &waitLease{pool: w, project: project, model: model, owned: owned})
}

// Surrender reservations only while the model is suspended. The execution's
// normal deferred release must not release another task's slot on cancellation.
func whileWaiting(ctx context.Context, until time.Time, check func() (bool, error)) (err error) {
	lease, _ := ctx.Value(waitLeaseKey{}).(*waitLease)
	if lease != nil {
		lease.mu.Lock()
		defer lease.mu.Unlock()
	}
	if done, e := check(); done || e != nil {
		return e
	}
	if lease != nil && *lease.owned {
		*lease.owned = false
		lease.pool.ReleaseWorkerSlots(lease.project, lease.model)
		lease.pool.DispatchNext()
		defer func() {
			if e := lease.pool.acquireWorkerSlots(ctx, lease.project, lease.model, false); e != nil {
				err = e
			} else {
				*lease.owned = true
			}
		}()
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		delay := 350 * time.Millisecond
		if !until.IsZero() {
			if left := time.Until(until); left < delay {
				delay = left
			}
		}
		timer.Reset(delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			llmcontracts.NotifyActivity(ctx)
			if done, e := check(); done || e != nil {
				return e
			}
		}
	}
}

// WaitForProjectTask waits from chat where there is no caller task or worker slot.
func WaitForProjectTask(ctx context.Context, repo persistence.TaskStore, project string, input json.RawMessage) (string, error) {
	return (&LLMService{taskRepo: repo}).waitForTask(ctx, models.Task{ProjectID: project}, input, nil)
}

func (s *LLMService) waitForTask(ctx context.Context, t models.Task, input json.RawMessage, notified *sync.Map) (string, error) {
	var a struct {
		ID      string   `json:"task_id"`
		IDs     []string `json:"task_ids"`
		Timeout int      `json:"timeout_ms"`
	}
	if err := chatcontrol.DecodeRuntimeToolInput(input, &a); err != nil {
		return "", err
	}
	if a.ID != "" && len(a.IDs) == 0 {
		a.IDs = []string{a.ID}
	} else if a.ID != "" || len(a.IDs) == 0 || len(a.IDs) > 64 {
		return "", errors.New("specify task_id or 1-64 task_ids")
	}
	if a.Timeout == 0 {
		a.Timeout = 60000
	}
	if a.Timeout < 1 || a.Timeout > 300000 {
		return "", errors.New("timeout_ms must be 1-300000")
	}
	until := time.Now().Add(time.Duration(a.Timeout) * time.Millisecond)
	var result any
	err := whileWaiting(ctx, until, func() (bool, error) {
		if !time.Now().Before(until) {
			result = map[string]string{"event": "timeout"}
			return true, nil
		}
		for _, id := range a.IDs {
			target, err := s.swarmTarget(ctx, t, id)
			if err != nil {
				return false, err
			}
			switch target.Status {
			case models.StatusFailed, models.StatusCompleted, models.StatusCancelled:
				if result == nil {
					result = buildSwarmTaskSummary(*target)
				}
			}
		}
		if result != nil {
			return true, nil
		}
		if s.threadInputRepo != nil && notified != nil {
			items, err := s.threadInputRepo.ListPendingForTask(ctx, t.ID)
			if err != nil {
				return false, err
			}
			for _, item := range items {
				sender, fromTask := strings.CutPrefix(item.OriginAgent, "task:")
				if (fromTask && !slices.Contains(a.IDs, sender)) || (!fromTask && item.InputMode != models.ThreadInputModeSteering) {
					continue
				}
				if !fromTask {
					sender = ""
				}
				if _, seen := notified.LoadOrStore(item.ID, true); seen {
					continue
				}
				result = map[string]string{"event": "message", "sender_task_id": sender, "message": item.Content}
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return "", err
	}
	return taskToolJSON(result)
}

func (s *LLMService) AwaitSharedWorkers(ctx context.Context, t models.Task) error {
	if s.taskRepo == nil || t.SwarmRole != models.SwarmRoleParent || t.SwarmStatus != models.DynamicSwarm {
		return nil
	}
	return whileWaiting(ctx, time.Time{}, func() (bool, error) {
		children, err := s.taskRepo.ListSwarmChildrenForInspection(ctx, t.ProjectID, t.ID)
		if err != nil {
			return false, fmt.Errorf("check active workers: %w", err)
		}
		for _, child := range children {
			if child.ReservesWorkerSlot() {
				return false, nil
			}
		}
		return true, nil
	})
}

func SwarmInstructions(t models.Task) string {
	if t.SwarmRole != "" && t.SwarmStatus != models.DynamicSwarm {
		return ""
	}
	if t.SharedWorker() {
		return fmt.Sprintf("\nYou are worker %s under lead %s. Share the lead's working directory. Stay within the assigned files, preserve other edits, and never commit, switch branches, merge, push, open pull requests or clean up the worktree. Use view_swarm to discover assignments and send_to_task for coordination with the lead or siblings. Report outcomes and blockers in your final response. Do not delegate.", t.ID, *t.ParentTaskID)
	}
	return "\nOnly delegate when explicitly requested or authorized by project instructions. Use create_task with swarm=true for parallel work in this task's checkout. Give each worker a self-contained assignment with distinct file ownership, since it starts with fresh context. Coordinate via view_swarm and send_to_task. Use wait_for_task and inspect results before finalizing. Arrange any requested review. Only the lead manages Git."
}
