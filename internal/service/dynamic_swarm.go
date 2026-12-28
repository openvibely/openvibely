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
	"github.com/openvibely/openvibely/internal/events"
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
	// The lead keeps its reservation during tool calls. Reject only limits
	// that make parallel execution impossible, not a temporarily busy pool.
	pool := s.taskSvc.workerSvc
	switch {
	case pool.NumWorkers() == 1:
		return "", errors.New("the global worker limit is 1. Continue without a worker or raise the limit")
	case pool.getProjectMaxWorkers(caller.ProjectID) == 1:
		return "", errors.New("the project worker limit is 1. Continue without a worker or raise the limit")
	case a.AgentID == exec.AgentConfigID && pool.getModelMaxWorkers(a.AgentID) == 1:
		return "", errors.New("the lead's model worker limit is 1. Choose a different model or continue without a worker")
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
	return taskToolJSON(map[string]any{"task_id": child.ID, "lead_id": caller.ID, "title": child.Title, "status": child.Status})
}

func taskToolJSON(v any) (string, error) { b, err := json.Marshal(v); return string(b), err }

var errSwarmTargetMissing = errors.New("unknown task in current project")

func (s *LLMService) swarmTarget(ctx context.Context, caller models.Task, id string) (*models.Task, error) {
	if s.taskRepo == nil || id == "" || id == caller.ID {
		return nil, errors.New("provide another task ID")
	}
	target, err := s.taskRepo.GetTaskForSwarmInspection(ctx, caller.ProjectID, id, "")
	if err != nil {
		return nil, err
	}
	if target == nil || target.ProjectID != caller.ProjectID || target.ID != id {
		return nil, errSwarmTargetMissing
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
			return done(s.waitForTask(ctx, t, input, &notified, id))
		}
		return base(ctx, name, input)
	}
	return rt
}

type waitLeaseKey struct{}
type waitLease struct {
	pool           *WorkerService
	project, model string
	owned          *bool
}

func (w *WorkerService) WithWaitCapacity(ctx context.Context, project, model string, owned *bool) context.Context {
	return context.WithValue(ctx, waitLeaseKey{}, &waitLease{pool: w, project: project, model: model, owned: owned})
}

type taskWakeups struct {
	events events.Subscriber
	steer  <-chan struct{}
}

// Subscribe before the first snapshot so an update in between cannot be lost.
func (s *LLMService) watchTaskEvents(project, execID string) (taskWakeups, func()) {
	var w taskWakeups
	var stopSteering func()
	if execID != "" && s.threadInputRepo != nil {
		w.steer, stopSteering = s.threadInputRepo.SubscribeSteeringWakeups(execID)
	}
	b := s.broadcaster
	if box := persistence.MailboxFor(s.taskRepo); box != nil && box.TaskEvents() != nil {
		b = box.TaskEvents()
	}
	if b != nil {
		w.events, _ = b.SubscribeTaskView(project)
	}
	return w, func() {
		if w.events != nil {
			b.Unsubscribe(w.events)
		}
		if stopSteering != nil {
			stopSteering()
		}
	}
}

// A tool wait keeps the caller's slots so a timeout or message can return
// immediately, even if other tasks are queued for the same model.
func whileWaiting(ctx context.Context, until time.Time, w taskWakeups, check func() (bool, error)) error {
	if done, err := check(); done || err != nil {
		return err
	}
	// Keep the provider inactivity watchdog alive. A store without a live
	// broadcaster (including subscriber exhaustion) gets a fallback recheck.
	interval := 10 * time.Second
	if w.events == nil {
		interval = time.Second
	}
	heartbeat := time.NewTicker(interval)
	defer heartbeat.Stop()
	var deadline <-chan time.Time
	if !until.IsZero() {
		timer := time.NewTimer(time.Until(until))
		defer timer.Stop()
		deadline = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
		case <-w.steer:
		case _, open := <-w.events:
			if !open {
				w.events = nil
			}
		case <-heartbeat.C:
			llmcontracts.NotifyActivity(ctx)
			if w.events != nil {
				continue
			}
		}
		if done, e := check(); done || e != nil {
			return e
		}
	}
}

func (s *LLMService) watchedTaskStatus(ctx context.Context, caller models.Task, id string) (models.TaskStatus, error) {
	target, err := s.swarmTarget(ctx, caller, id)
	if err == nil {
		return target.Status, nil
	}
	if caller.ID == "" || !errors.Is(err, errSwarmTargetMissing) {
		return "", err
	}
	// Deletion preserves the worker's terminal notice. Leave it for normal delivery.
	box := persistence.MailboxFor(s.taskRepo)
	if box == nil {
		return "", err
	}
	items, readErr := box.TaskMail(ctx, caller.ID, 0, false)
	if readErr != nil {
		return "", readErr
	}
	for _, item := range slices.Backward(items) {
		status := models.TaskStatus(item.Kind)
		if item.Sender == id && models.IsTerminalStatus(status) {
			return status, nil
		}
	}
	return "", err
}

// WaitForProjectTask waits from chat where there is no caller task or worker slot.
func WaitForProjectTask(ctx context.Context, repo persistence.TaskStore, project string, input json.RawMessage) (string, error) {
	return (&LLMService{taskRepo: repo}).waitForTask(ctx, models.Task{ProjectID: project}, input, nil, "")
}

func (s *LLMService) waitForTask(ctx context.Context, t models.Task, input json.RawMessage, notified *sync.Map, execID string) (string, error) {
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
	w, stop := s.watchTaskEvents(t.ProjectID, execID)
	defer stop()
	err := whileWaiting(ctx, until, w, func() (bool, error) {
		if !time.Now().Before(until) {
			result = map[string]string{"event": "timeout"}
			return true, nil
		}
		for _, id := range a.IDs {
			status, err := s.watchedTaskStatus(ctx, t, id)
			if err != nil {
				return false, err
			}
			if result == nil && models.IsTerminalStatus(status) {
				result = map[string]any{"event": "status", "task_id": id, "status": status}
			}
		}
		if result != nil {
			return true, nil
		}
		if notified != nil {
			if box := persistence.MailboxFor(s.taskRepo); box != nil {
				items, err := box.TaskMail(ctx, t.ID, pendingMailID(ctx), false)
				if err != nil {
					return false, err
				}
				for _, item := range items {
					if item.Sender != "" && !slices.Contains(a.IDs, item.Sender) {
						continue
					}
					if _, seen := notified.LoadOrStore(item.ID, true); !seen {
						result = item
						return true, nil
					}
				}
			}
			if s.threadInputRepo != nil {
				items, err := s.threadInputRepo.ListPendingForTask(ctx, t.ID)
				if err != nil {
					return false, err
				}
				for _, item := range items {
					if item.InputMode != models.ThreadInputModeSteering {
						continue
					}
					if _, seen := notified.LoadOrStore(item.ID, true); !seen {
						result = map[string]string{"event": "steering"}
						return true, nil
					}
				}
			}
		}
		return false, nil
	})
	if err != nil {
		return "", err
	}
	return taskToolJSON(result)
}

// Only yield after the model has finished. Queued workers must be able to
// drain even if limits were reduced or several leads finished together.
func waitForIdleWorkers(ctx context.Context, w taskWakeups, idle func() (bool, error)) (err error) {
	if done, err := idle(); done || err != nil {
		return err
	}
	lease, _ := ctx.Value(waitLeaseKey{}).(*waitLease)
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
	return whileWaiting(ctx, time.Time{}, w, idle)
}

// LockSharedFinalization waits without holding the admission gate. A worker
// may start while we reacquire an execution slot, so check again under the gate.
func (s *LLMService) LockSharedFinalization(ctx context.Context, t *models.Task) (func(), error) {
	w, stop := s.watchTaskEvents(t.ProjectID, "")
	defer stop()
	idle := func() (bool, error) { return sharedWorkersIdle(ctx, s.taskRepo, t) }
	for {
		if err := waitForIdleWorkers(ctx, w, idle); err != nil {
			return nil, err
		}
		unlock := persistence.LockTaskLifecycle(t.ID)
		ok, err := idle()
		if ok && err == nil {
			current, loadErr := s.taskRepo.GetByID(ctx, t.ID)
			if loadErr == nil && current != nil && current.Status != models.StatusCancelled {
				t.SwarmConfig = current.SwarmConfig
				return unlock, nil
			}
			err = loadErr
			if err == nil {
				err = context.Canceled
			}
		}
		unlock()
		if err != nil {
			return nil, err
		}
	}
}

func SwarmInstructions(t models.Task) string {
	if t.SwarmRole != "" && t.SwarmStatus != models.DynamicSwarm {
		return ""
	}
	const shared = " All swarm members share one worktree. File changes are immediately visible to everyone. Task mailbox entries are informational updates from other tasks and do not start a turn. Use send_to_task mode=message to share information."
	if t.SharedWorker() {
		return fmt.Sprintf("\nYou are worker %s under lead %s.", t.ID, *t.ParentTaskID) + shared +
			" Use view_swarm to discover assignments. Stay within your assigned files, preserve other edits, and never commit, switch branches, merge, push, open pull requests or clean up the worktree. Do not delegate. Your final response goes automatically to the lead. Include results, checks and blockers."
	}
	return "\nOnly delegate when explicitly requested or authorized by project instructions. Use create_task with swarm=true to lead parallel work. Give each worker a self-contained assignment with distinct file ownership, since it starts with fresh context." + shared +
		" Use view_swarm to check assignments and send_to_task mode=queue to assign additional work. Use wait_for_task for notifications. The mailbox delivers completed workers' final responses and failure or cancellation notices. Review results, investigate missing reports with view_task_thread, and verify the combined changes before finalizing. Arrange any requested review. Only the lead manages Git."
}
