package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openvibely/openvibely/internal/agentlibrary"
	"github.com/openvibely/openvibely/internal/agentskills"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/lifecycle"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/memory"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/openvibely/openvibely/pkg/agenttools"
)

var ErrTaskAlreadyQueuedOrRunning = errors.New("task is already queued or running")

type preparedAutomationDispatch struct {
	Envelope          models.AutomationDispatchEnvelope
	ExecutionID       string
	NativePublication bool
}

type WorkerService struct {
	slotMu           sync.Mutex
	slotReleased     chan struct{}
	capacityWatchers sync.Map // chan struct{} -> struct{}
	runIdentities    persistence.RunIdentityStore
	runOrganizations persistence.OrganizationStore
	runAccess        persistence.ProjectAccessStore
	runAuthOff       bool
	llmSvc           *LLMService
	projectRepo      persistence.ProjectStore
	taskRepo         persistence.TaskStore
	llmConfigRepo    persistence.LLMConfigStore

	mu         sync.Mutex
	numWorkers int                                   // max parallel tasks (global limit)
	queue      []models.Task                         // FIFO task queue
	pending    map[string]bool                       // task IDs in queue or running (dedup)
	reserved   map[string]string                     // queued ordinary execution ID keyed by task ID
	prepared   map[string]preparedAutomationDispatch // prepared Automation dispatches keyed by task ID
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup

	cancelMu               sync.Mutex
	cancelFuncs            map[string]context.CancelFunc // taskID -> cancel func for running tasks
	cancelRegistrationIDs  map[string]uint64
	nextCancelRegistration uint64
	cancellationRequested  map[string]bool // taskID -> user stop/cancel requested before durable status is visible

	// Per-project concurrency tracking
	projectRunning sync.Map // projectID -> *int32 (atomic counter)
	totalRunning   int32    // atomic counter of total running tasks

	// Per-model concurrency tracking
	modelRunning sync.Map // agentConfigID -> *int32 (atomic counter)

	// Test observability: tasks are sent here on Submit so tests can verify submissions
	submitted chan models.Task

	// onTaskComplete, when set, is invoked after every task completion
	// (success or failure) for low-level post-completion side effects.
	// Agent/model-driven behavior should prefer lifecycle hooks. Errors thrown
	// by the callback are logged but never affect task status.
	onTaskComplete func(ctx context.Context, task models.Task, executionErr error)

	// lifecycleRunner, when set, runs route_task/before_run/after_complete hook
	// slots around task execution per runbook §Runner Changes.
	lifecycleRunner *lifecycle.Runner

	globalSkillRoot                  string
	agentRepo                        persistence.AgentStore
	lifecycleRepo                    persistence.LifecycleStore
	execRepo                         persistence.ExecutionStore
	skillAnalyticsRepo               persistence.SkillAnalyticsStore
	mutationRecorder                 func(models.Task) agentlibrary.MutationRecorder
	agentRootSyncService             *AgentLibraryMaintenanceService
	taskGoalSvc                      *TaskGoalService
	automationRepo                   persistence.AutomationStore
	hookToolProvider                 HookToolProvider
	afterCompleteRuntimeToolProvider func(context.Context, models.Task) *llmcontracts.RuntimeTools
	beforeOrdinaryTaskClaim          func(models.Task)       // deterministic pre-claim test barrier
	afterOrdinaryTaskClaim           func(models.Task)       // deterministic persisted-claim test barrier
	beforeReservedTaskClaim          func(models.Task) error // deterministic reserved-claim retry test barrier
	beforeQueuedAutomationTaskClaim  func(models.Task)       // deterministic prepared-dispatch test barrier
	currentCatalog                   atomic.Value            // stores *agentskills.Catalog for hook skill resolution
	admissionOpen                    func() bool
	updateTracker                    *update.WorkTracker
}

// SetLifecycleRunner attaches the lifecycle runner so the worker can invoke
// before_run hooks ahead of task execution and after_complete hooks once
// execution finishes. Optional: when unset the worker behaves exactly as
// before.
func (w *WorkerService) SetLifecycleRunner(r *lifecycle.Runner) {
	w.lifecycleRunner = r
	if r != nil {
		r.SetInputCustomizer(w.lifecycleHookInput)
		r.SetExecutionStartedObserver(w.recordLifecycleHookSkillSelected)
	}
}

func (w *WorkerService) SetLifecycleSkillRoot(root string) {
	w.globalSkillRoot = root
}

func (w *WorkerService) SetLifecycleAgentRepo(repo persistence.AgentStore) {
	w.agentRepo = repo
}

func (w *WorkerService) SetLifecycleRepo(repo persistence.LifecycleStore) {
	w.lifecycleRepo = repo
}

func (w *WorkerService) SetExecutionRepo(repo persistence.ExecutionStore) {
	w.execRepo = repo
}

func (w *WorkerService) SetLifecycleMutationRecorderFactory(fn func(models.Task) agentlibrary.MutationRecorder) {
	w.mutationRecorder = fn
}

func (w *WorkerService) SetAgentRootSyncService(svc *AgentLibraryMaintenanceService) {
	w.agentRootSyncService = svc
}

func (w *WorkerService) SetTaskGoalService(svc *TaskGoalService) {
	w.taskGoalSvc = svc
}

func (w *WorkerService) SetAutomationRepo(repo persistence.AutomationStore) {
	w.automationRepo = repo
}

type HookToolProvider func(context.Context, models.Task, *models.Agent, models.LifecycleWhen) *llmcontracts.RuntimeTools

func (w *WorkerService) SetHookToolProvider(fn HookToolProvider) { w.hookToolProvider = fn }
func (w *WorkerService) SetAfterCompleteRuntimeToolProvider(fn func(context.Context, models.Task) *llmcontracts.RuntimeTools) {
	w.afterCompleteRuntimeToolProvider = fn
}

func (w *WorkerService) CurrentLifecycleCatalog() *agentskills.Catalog {
	if v := w.currentCatalog.Load(); v != nil {
		if c, ok := v.(*agentskills.Catalog); ok {
			return c
		}
	}
	return nil
}

// SetOnTaskComplete registers a callback invoked after every task completion.
// Prefer lifecycle hooks for agent/model-driven post-completion behavior; use
// this only for low-level side effects that should not block the worker pool.
func (w *WorkerService) SetOnTaskComplete(fn func(ctx context.Context, task models.Task, executionErr error)) {
	w.onTaskComplete = fn
}

// hasGlobalWorkerCapacity reports whether another task may dispatch. A limit of
// zero is the canonical representation for an unlimited global worker pool.
func hasGlobalWorkerCapacity(maxWorkers, running int) bool {
	return maxWorkers <= 0 || running < maxWorkers
}

func NewWorkerService(llmSvc *LLMService, numWorkers int, projectRepo persistence.ProjectStore) *WorkerService {
	return &WorkerService{
		llmSvc:                llmSvc,
		projectRepo:           projectRepo,
		numWorkers:            numWorkers,
		pending:               make(map[string]bool),
		reserved:              make(map[string]string),
		prepared:              make(map[string]preparedAutomationDispatch),
		cancelFuncs:           make(map[string]context.CancelFunc),
		cancelRegistrationIDs: make(map[string]uint64),
		cancellationRequested: make(map[string]bool),
		submitted:             make(chan models.Task, 100),
	}
}

// SetTaskRepo sets the task repo for checking task status before re-queuing.
// Called after construction to avoid circular dependencies.
func (w *WorkerService) SetTaskRepo(taskRepo persistence.TaskStore) {
	w.taskRepo = taskRepo
}

// SetProjectRepo sets the project repo for per-project worker limit lookups.
// Called after construction when the project repo isn't available at construction time.
func (w *WorkerService) SetProjectRepo(projectRepo persistence.ProjectStore) {
	w.projectRepo = projectRepo
}

// SetLLMConfigRepo sets the LLM config repo for per-model worker pool lookups.
func (w *WorkerService) SetLLMConfigRepo(llmConfigRepo persistence.LLMConfigStore) {
	w.llmConfigRepo = llmConfigRepo
}

func (w *WorkerService) SetUpdateWorkTracker(tracker *update.WorkTracker) { w.updateTracker = tracker }

func (w *WorkerService) SetAdmissionGate(open func() bool) {
	w.mu.Lock()
	w.admissionOpen = open
	w.mu.Unlock()
}

// ReconcilePendingTasks offers durably pending active tasks to the worker queue.
// This repairs tasks that were persisted before a worker restart or whose initial
// submission was missed. Swarm parents remain scheduler-owned so they can enter
// the planner path instead of ordinary task execution.
func (w *WorkerService) ReconcilePendingTasks(ctx context.Context) {
	if w == nil || w.taskRepo == nil {
		return
	}

	admissions, err := w.taskRepo.ListActivePendingAdmissions(ctx)
	if err != nil {
		applog.Infof("[worker] pending task reconciliation failed: %v", err)
		return
	}
	for _, admission := range admissions {
		if admission.SwarmRole == models.SwarmRoleParent && admission.SwarmStatus != models.DynamicSwarm {
			continue
		}
		w.Submit(models.Task{
			ID:                admission.ID,
			ProjectID:         admission.ProjectID,
			Title:             admission.Title,
			Category:          admission.Category,
			Priority:          admission.Priority,
			Status:            admission.Status,
			AgentID:           admission.AgentID,
			AgentDefinitionID: admission.AgentDefinitionID,
			ParentTaskID:      admission.ParentTaskID,
			SwarmRole:         admission.SwarmRole,
			SwarmStatus:       admission.SwarmStatus,
		})
	}
}

// ResumeDispatch offers all queued and durably pending work for admission after a drain ends.
func (w *WorkerService) ResumeDispatch() {
	w.ReconcilePendingTasks(context.Background())
	w.dispatchNext()
}

func (w *WorkerService) ReconcileReservedTasks(ctx context.Context) {
	if w == nil || w.taskRepo == nil {
		return
	}
	admissions, err := w.taskRepo.ListReservedActiveLaneAdmissions(persistence.WithServerMaintenance(ctx))
	if err != nil {
		applog.Infof("[worker] reserved task reconciliation failed: %v", err)
		return
	}
	for _, admission := range admissions {
		w.SubmitReserved(admission.Task, admission.ExecutionID)
	}
}

func (w *WorkerService) retryReservedAdmission(task models.Task, executionID string) {
	w.mu.Lock()
	ctx := w.ctx
	w.mu.Unlock()
	if ctx == nil || executionID == "" {
		return
	}
	go func() {
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			w.SubmitReserved(task, executionID)
		}
	}()
}

func (w *WorkerService) Start(ctx context.Context) {
	w.mu.Lock()
	w.ctx, w.cancel = context.WithCancel(ctx)
	applog.Infof("[worker] started with %d max parallel tasks", w.numWorkers)
	w.mu.Unlock()
	w.ReconcileReservedTasks(ctx)
}

func (w *WorkerService) Stop() {
	w.mu.Lock()
	if w.cancel != nil {
		w.cancel()
	}
	w.mu.Unlock()

	w.wg.Wait()
	applog.Infof("[worker] all tasks stopped")
}

// Resize changes the max number of parallel tasks.
// If capacity increased, queued tasks are dispatched immediately.
func (w *WorkerService) Resize(n int) {
	w.mu.Lock()
	old := w.numWorkers
	w.numWorkers = n
	w.capacityChanged()
	w.mu.Unlock()

	applog.Infof("[worker] Resize %d -> %d max parallel tasks", old, n)
	if (n <= 0 && old > 0) || n > old {
		w.dispatchNext()
	}
}

// Submit adds a task to the queue and tries to dispatch it.
// If global/project/model capacity is full, the task waits in the queue
// until a slot opens (triggered by task completion or resize).
func (w *WorkerService) Submit(task models.Task) {
	// Chat tasks bypass the worker pool
	if task.Category == models.CategoryChat {
		applog.Infof("[worker] Submit skipping chat task id=%s (chat tasks bypass worker pool)", task.ID)
		return
	}

	w.mu.Lock()
	if w.pending[task.ID] {
		w.mu.Unlock()
		applog.Infof("[worker] Submit skipping duplicate task id=%s title=%q", task.ID, task.Title)
		return
	}
	w.pending[task.ID] = true
	w.queue = append(w.queue, task)
	w.capacityChanged()
	w.mu.Unlock()

	// Notify test observers (non-blocking)
	select {
	case w.submitted <- task:
	default:
	}

	w.dispatchNext()
}

// SubmitReserved offers a task whose ordinary queued execution was created in
// the same durable transaction as its running-lane board move.
func (w *WorkerService) SubmitReserved(task models.Task, executionID string) {
	if task.Category == models.CategoryChat || executionID == "" {
		return
	}
	w.mu.Lock()
	if w.pending == nil {
		w.pending = make(map[string]bool)
	}
	if w.reserved == nil {
		w.reserved = make(map[string]string)
	}
	if w.pending[task.ID] {
		for i := range w.queue {
			if w.queue[i].ID == task.ID {
				w.queue[i] = task
				w.reserved[task.ID] = executionID
				w.mu.Unlock()
				w.dispatchNext()
				return
			}
		}
		// The ordinary entry was concurrently dequeued. Its pending-state claim
		// will fail against this transaction's running status, so retain the
		// durable reservation as the sole runnable queue entry.
		w.reserved[task.ID] = executionID
		w.queue = append(w.queue, task)
		w.capacityChanged()
		w.mu.Unlock()
		w.dispatchNext()
		return
	}
	w.pending[task.ID] = true
	w.reserved[task.ID] = executionID
	w.queue = append(w.queue, task)
	w.capacityChanged()
	w.mu.Unlock()
	select {
	case w.submitted <- task:
	default:
	}
	w.dispatchNext()
}

// SubmitPrepared adapts a durably claimed Automation dispatch into the existing
// worker queue. It owns no execution, capacity, lifecycle, or completion path of
// its own; those remain in WorkerService and LLMService.
func (w *WorkerService) SubmitPrepared(envelope models.AutomationDispatchEnvelope, executionID string) error {
	if envelope.DispatchID == "" || envelope.Task.ID == "" {
		return fmt.Errorf("complete prepared automation dispatch is required")
	}
	if envelope.Task.Category == models.CategoryChat {
		return fmt.Errorf("automation dispatch cannot target a chat task")
	}
	native, err := w.publishingInbox(context.Background(), envelope.Task.ProjectID, envelope.Context)
	if err != nil {
		return fmt.Errorf("checking automation dispatch capacity requirements: %w", err)
	}
	w.mu.Lock()
	if w.pending[envelope.Task.ID] {
		w.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrTaskAlreadyQueuedOrRunning, envelope.Task.ID)
	}
	w.pending[envelope.Task.ID] = true
	w.prepared[envelope.Task.ID] = preparedAutomationDispatch{Envelope: envelope, ExecutionID: executionID, NativePublication: native}
	w.queue = append(w.queue, envelope.Task)
	w.capacityChanged()
	w.mu.Unlock()
	select {
	case w.submitted <- envelope.Task:
	default:
	}
	w.dispatchNext()
	return nil
}

// dispatchNext scans the queue FIFO and dispatches tasks that have available
// global, project, and model slots. Called after Submit, task completion, and Resize.
func (w *WorkerService) dispatchNext() {
	w.mu.Lock()
	defer w.mu.Unlock()

	i := 0
	for i < len(w.queue) {
		task := w.queue[i]
		prepared, isPrepared := w.prepared[task.ID]
		reservedExecutionID := w.reserved[task.ID]
		ordinaryReserved := reservedExecutionID != ""

		// Prune stale tasks before checking capacity. A full global pool must not
		// keep cancelled, demoted, or otherwise invalid queue entries alive forever.
		if w.taskRepo != nil {
			maintenance := persistence.WithServerMaintenance(context.Background())
			dbTask, err := w.taskRepo.GetByID(maintenance, task.ID)
			validStatus := dbTask != nil && dbTask.Status == models.StatusPending
			if ordinaryReserved {
				// Calendar reservations wait in pending; board reservations wait in running.
				// The reservation transaction validates the exact owner at dispatch.
				validStatus = dbTask != nil && (dbTask.Status == models.StatusPending || dbTask.Status == models.StatusRunning)
			} else if isPrepared && prepared.ExecutionID != "" {
				validStatus = dbTask != nil && dbTask.Status == models.StatusRunning
			}
			if err != nil || dbTask == nil || !validStatus ||
				(dbTask.Category != models.CategoryActive && dbTask.Category != models.CategoryScheduled) {
				if ordinaryReserved && w.execRepo != nil {
					if cancelErr := w.cancelQueuedOrdinaryAndPublish(maintenance, task.ID, "Task was cancelled or is no longer runnable"); cancelErr != nil {
						applog.Infof("[worker] cancelling stale reserved task=%s failed: %v", task.ID, cancelErr)
					}
				}
				w.queue = append(w.queue[:i], w.queue[i+1:]...)
				w.capacityChanged()
				if isPrepared && w.automationRepo != nil {
					if cancelErr := w.cancelDispatchesAndPublish(context.Background(), w.automationRepo, task.ID, "Automation task was cancelled or is no longer runnable"); cancelErr != nil {
						applog.Infof("[worker] cancelling queued automation task=%s failed: %v", task.ID, cancelErr)
					}
				}
				delete(w.pending, task.ID)
				delete(w.reserved, task.ID)
				delete(w.prepared, task.ID)
				applog.Infof("[worker] pruned stale task=%s %q from queue", task.ID, task.Title)
				continue
			}
			if !isPrepared || prepared.ExecutionID == "" {
				// Queued submissions are admission hints keyed by Task ID. The
				// persisted Task is authoritative at dispatch time so queued work
				// cannot run replaced prompt, Agent, or topology data. The scheduled
				// occurrence's context boundary is runtime-only, so preserve it for
				// ordinary submissions across the persisted task refresh.
				startsNewContext := task.StartsNewContext
				task = *dbTask
				if !isPrepared {
					task.StartsNewContext = startsNewContext
				}
			}

			// Dependency gating: chained tasks must wait for parent to reach terminal state.
			// Swarm child tasks are grouped under an active parent and run independently.
			if dbTask.ParentTaskID != nil && *dbTask.ParentTaskID != "" && !models.IsSwarmChildRole(dbTask.SwarmRole) {
				parentTask, parentErr := w.taskRepo.GetByID(persistence.WithServerMaintenance(context.Background()), *dbTask.ParentTaskID)
				if parentErr == nil && parentTask != nil && !models.IsTerminalStatus(parentTask.Status) {
					applog.Infof("[worker] dependency gate: task=%s %q waiting on parent=%s (status=%s)",
						task.ID, task.Title, *dbTask.ParentTaskID, parentTask.Status)
					i++ // skip, re-check on next dispatch loop
					continue
				}
			}
		}

		// A worker may be stopped or draining while stale entries are still
		// cleaned above. Do not admit new work until it is started and open.
		if w.ctx == nil || (w.admissionOpen != nil && !w.admissionOpen()) {
			return
		}

		var agentConfigID string
		if !prepared.NativePublication {
			agentConfigID = w.resolveAgentConfigID(w.ctx, task)
		}
		if !w.tryAcquireWorkerSlotsLocked(task.ProjectID, agentConfigID) {
			i++ // skip this task, try the next project/model pool
			continue
		}

		// Reserve update active-work accounting synchronously before launching the
		// goroutine so a concurrently starting drain cannot observe a false zero.
		workDone := func() {}
		if w.updateTracker != nil {
			var err error
			workDone, err = w.updateTracker.Start(update.WorkTask)
			if err != nil {
				w.releaseProjectSlot(task.ProjectID)
				w.releaseModelSlot(agentConfigID)
				return
			}
		}

		// Remove from queue (shift remaining)
		w.queue = append(w.queue[:i], w.queue[i+1:]...)
		w.capacityChanged()
		delete(w.reserved, task.ID)
		delete(w.prepared, task.ID)

		// Dispatch
		w.wg.Add(1)
		go w.executeTask(task, agentConfigID, prepared, isPrepared, reservedExecutionID, workDone)
	}
}

func (w *WorkerService) executeTask(task models.Task, agentConfigID string, prepared preparedAutomationDispatch, isPrepared bool, reservedExecutionID string, workDone func()) {
	defer w.wg.Done()
	defer workDone()

	applog.Infof("[worker] executing task=%s %q (project: %s, model: %s)", task.ID, task.Title, task.ProjectID, agentConfigID)

	taskCtx, taskCancel := context.WithCancel(w.ctx)
	if w.updateTracker != nil {
		taskCtx = w.updateTracker.AdmittedContext(taskCtx)
	}
	if isPrepared {
		taskCtx = WithAutomationContext(taskCtx, prepared.Envelope.Context)
		if prepared.ExecutionID != "" {
			taskCtx = withPreparedAutomationExecution(taskCtx, prepared.ExecutionID)
			taskCtx = withTaskPreClaimed(taskCtx)
		}
	}
	cancelRegistration := w.RegisterCancelOwned(task.ID, taskCancel)

	var executionErr error
	var preparedTerminalStatus models.ExecutionStatus
	var preparedTerminalMessage string
	ordinaryReserved := reservedExecutionID != ""
	retryReserved := false
	claimed := w.taskRepo == nil || ordinaryReserved || (isPrepared && prepared.ExecutionID != "")
	completionAttempted := w.taskRepo == nil || ordinaryReserved || (isPrepared && prepared.ExecutionID != "")
	logOutcome := true
	capacityAcquired := true

	defer func() {
		if r := recover(); r != nil {
			executionErr = fmt.Errorf("panic: %v", r)
			completionAttempted = true
			applog.Infof("[worker] task panic task=%s %q: %v", task.ID, task.Title, r)
			if claimed {
				w.failRunningExecutionsAfterPanic(persistence.WithServerMaintenance(context.Background()), task.ID, executionErr)
			}
			if claimed && w.taskRepo != nil {
				current, getErr := w.taskRepo.GetByID(persistence.WithServerMaintenance(context.Background()), task.ID)
				if getErr != nil {
					applog.Infof("[worker] task=%s status lookup after panic failed: %v", task.ID, getErr)
				} else if current != nil && current.Status == models.StatusRunning {
					if updateErr := w.taskRepo.UpdateStatus(context.WithoutCancel(taskCtx), task.ID, models.StatusFailed); updateErr != nil {
						applog.Infof("[worker] task=%s failed status update after panic: %v", task.ID, updateErr)
					}
				}
			}
		}

		wasCancelled := errors.Is(taskCtx.Err(), context.Canceled)
		defer w.DeregisterCancelOwned(task.ID, cancelRegistration)
		taskCancel()

		// Remove from pending AFTER execution so scheduler doesn't re-submit during execution.
		w.mu.Lock()
		delete(w.pending, task.ID)
		w.mu.Unlock()

		// Release slots only while this execution owns them. A model transfer
		// temporarily releases all capacity while waiting for the new model.
		if capacityAcquired {
			w.releaseProjectSlot(task.ProjectID)
			w.releaseModelSlot(agentConfigID)
			capacityAcquired = false
		}
		if retryReserved {
			w.retryReservedAdmission(task, reservedExecutionID)
		}

		if isPrepared && prepared.ExecutionID != "" && w.automationRepo != nil {
			status := preparedTerminalStatus
			message := preparedTerminalMessage
			if status == "" {
				status = models.ExecFailed
				message = "automation execution did not reach a terminal state"
				if executionErr != nil {
					message = executionErr.Error()
				}
				if wasCancelled {
					status = models.ExecCancelled
					message = "automation task cancelled during execution setup"
				}
				execRepo := w.execRepo
				if execRepo == nil && w.llmSvc != nil {
					execRepo = w.llmSvc.execRepo
				}
				if execRepo != nil {
					if current, err := execRepo.GetByID(persistence.WithExecutionPayload(context.WithoutCancel(taskCtx), persistence.ExecutionError), prepared.ExecutionID); err == nil && current != nil {
						switch current.Status {
						case models.ExecCompleted, models.ExecFailed, models.ExecCancelled:
							status = current.Status
							message = current.ErrorMessage
						}
					}
				}
			}
			if err := w.automationRepo.CompleteDispatch(context.Background(), prepared.Envelope.DispatchID, prepared.ExecutionID, status, message); err != nil {
				applog.Infof("[worker] automation dispatch completion failed dispatch=%s execution=%s: %v", prepared.Envelope.DispatchID, prepared.ExecutionID, err)
			}
		}

		if logOutcome {
			if executionErr != nil {
				applog.Infof("[worker] task failed task=%s %q: %v", task.ID, task.Title, executionErr)
			} else {
				applog.Infof("[worker] task completed task=%s %q", task.ID, task.Title)
			}
		}

		if completionAttempted && w.onTaskComplete != nil {
			// Run the post-completion callback in a goroutine so heavy side
			// effects never block worker dispatch.
			go func(t models.Task, runErr error) {
				defer func() {
					if r := recover(); r != nil {
						applog.Infof("[worker] onTaskComplete panic for task=%s: %v", t.ID, r)
					}
				}()
				// The run has ended, but the callback still acts as its initiator.
				ctx := context.WithoutCancel(taskCtx)
				if w.runIdentities != nil && models.IsSwarmChildRole(t.SwarmRole) {
					if err := w.checkRunPermission(ctx, t); err != nil {
						applog.Infof("[worker] skipping swarm completion task=%s: %v", t.ID, err)
						return
					}
				}
				w.onTaskComplete(ctx, t, runErr)
			}(task, executionErr)
		}

		// Task finished, slot freed — dispatch next queued task.
		w.dispatchNext()
	}()

	closeOnAccessError := func(actor context.Context, expected models.ExecutionStatus, cause error) {
		changed, err := CloseExecutionOnAccessError(actor, w.taskRepo, task.ID, reservedExecutionID, expected, cause)
		if err != nil {
			applog.Infof("[worker] closing task after access check for %s execution %s: %v", task.ID, reservedExecutionID, err)
			retryReserved = ordinaryReserved && expected == models.ExecQueued
		} else if changed {
			status, message := persistence.AccessErrorOutcome(cause)
			if reservedExecutionID != "" {
				w.llmSvc.publishExecutionTerminal(reservedExecutionID, status, message)
			}
			if status == models.ExecFailed {
				w.llmSvc.promoteQueuedTaskThreadAfterCompletion(task.ID)
			}
			// A failed child still needs parent reconciliation. The deferred
			// callback rechecks the initiator's access before running.
			if expected == models.ExecRunning && status == models.ExecFailed && models.IsSwarmChildRole(task.SwarmRole) {
				completionAttempted = true
			}
		}
	}

	if w.runIdentities != nil {
		authorizationExecutionID := reservedExecutionID
		if isPrepared {
			authorizationExecutionID = prepared.ExecutionID
		}
		var authorizedCtx context.Context
		var err error
		if isPrepared {
			authorizedCtx, err = w.automationPrincipalContext(taskCtx, prepared.Envelope, authorizationExecutionID)
		} else {
			authorizedCtx, err = w.executionPrincipalContext(taskCtx, task, authorizationExecutionID)
		}
		if err != nil {
			executionErr = fmt.Errorf("task execution authorization: %w", err)
			if !isPrepared && w.taskRepo != nil && (errors.Is(err, persistence.ErrProjectDenied) || errors.Is(err, persistence.ErrOrgDenied)) {
				closeOnAccessError(authorizedCtx, models.ExecQueued, err)
			} else if ordinaryReserved {
				retryReserved = taskCtx.Err() == nil
			}
			completionAttempted = false
			return
		}
		taskCtx = authorizedCtx
	}

	// Claim the task BEFORE running lifecycle hooks so the kanban board
	// reflects the task as "running" while route_task/before_run hooks
	// execute. Without this pre-claim the task would stay visually stuck in
	// the queued sub-zone of the active dropzone during early lifecycle
	// hooks (which may call the LLM and take noticeable time). The atomic
	// dispatch claim publishes a TaskStatusChanged event so Tasks updates live,
	// while returning the exact Task/current-graph state admitted by that claim.
	// If claim fails (task already running/completed/cancelled), skip — the
	// task either was already promoted or shouldn't run.
	if isPrepared && prepared.ExecutionID == "" {
		if w.beforeQueuedAutomationTaskClaim != nil {
			w.beforeQueuedAutomationTaskClaim(task)
		}
		claim, claimErr := w.taskRepo.ClaimQueuedAutomationDispatch(taskCtx, prepared.Envelope.DispatchID)
		if claimErr != nil {
			applog.Infof("[worker] queued automation task=%s claim failed: %v", task.ID, claimErr)
			if errors.Is(claimErr, persistence.ErrAutomationTaskBusy) && w.automationRepo != nil {
				if cancelErr := w.cancelDispatchesAndPublish(context.Background(), w.automationRepo, task.ID, "Automation task is no longer runnable"); cancelErr != nil {
					applog.Infof("[worker] cancelling rejected automation task=%s failed: %v", task.ID, cancelErr)
				}
			}
			logOutcome = false
			return
		}
		prepared.ExecutionID = claim.Execution.ID
		claimed = true
		completionAttempted = true
		task = claim.Task
		taskCtx = withPreparedAutomationExecution(taskCtx, claim.Execution.ID)
		taskCtx = withTaskPreClaimed(taskCtx)
		if w.runIdentities != nil {
			authorizedCtx, err := w.executionPrincipalContext(taskCtx, claim.Task, claim.Execution.ID)
			if err != nil {
				executionErr = err
				return
			}
			taskCtx = authorizedCtx
		}

		// Capacity was reserved from the queue refresh. If the Task assignment
		// changed before the atomic claim, transfer the model reservation before
		// lifecycle hooks or provider execution use the admitted Task.
		var claimedAgentConfigID string
		if !prepared.NativePublication {
			claimedAgentConfigID = w.resolveAgentConfigID(taskCtx, task)
		}
		if claimedAgentConfigID != agentConfigID {
			w.releaseProjectSlot(task.ProjectID)
			w.releaseModelSlot(agentConfigID)
			capacityAcquired = false
			agentConfigID = ""
			// The revised model may remain saturated while unrelated queued
			// work can use the released global/project capacity.
			w.dispatchNext()
			if err := w.acquireWorkerSlots(taskCtx, task.ProjectID, claimedAgentConfigID, false); err != nil {
				executionErr = fmt.Errorf("acquiring claimed automation task capacity: %w", err)
				preparedTerminalStatus = models.ExecFailed
				preparedTerminalMessage = executionErr.Error()
				if errors.Is(err, context.Canceled) {
					preparedTerminalStatus = models.ExecCancelled
					preparedTerminalMessage = "automation task cancelled during capacity transfer"
				}
				return
			}
			agentConfigID = claimedAgentConfigID
			capacityAcquired = true
		}
	}
	if w.taskRepo != nil && ordinaryReserved {
		if w.beforeReservedTaskClaim != nil {
			if claimErr := w.beforeReservedTaskClaim(task); claimErr != nil {
				applog.Infof("[worker] reserved task=%s pre-claim failed: %v", task.ID, claimErr)
				retryReserved = taskCtx.Err() == nil
				claimed = false
				completionAttempted = false
				logOutcome = false
				return
			}
		}
		dispatchClaim, admitted, claimErr := w.taskRepo.ClaimReservedTaskForDispatch(taskCtx, task.ID, reservedExecutionID)
		if claimErr != nil {
			applog.Infof("[worker] reserved task=%s validation failed: %v", task.ID, claimErr)
			retryReserved = taskCtx.Err() == nil
			claimed = false
			completionAttempted = false
			logOutcome = false
			return
		}
		if !admitted {
			applog.Infof("[worker] reserved task=%s no longer runnable, skipping", task.ID)
			claimed = false
			completionAttempted = false
			logOutcome = false
			return
		}
		claimed = true
		completionAttempted = true
		task = dispatchClaim.Task
		if len(dispatchClaim.AutomationContext.Bindings) > 0 || dispatchClaim.AutomationContext.OriginTask {
			taskCtx = WithAutomationContext(taskCtx, dispatchClaim.AutomationContext)
		}
		claimedAgentConfigID := w.resolveAgentConfigID(taskCtx, task)
		if claimedAgentConfigID != agentConfigID {
			w.releaseProjectSlot(task.ProjectID)
			w.releaseModelSlot(agentConfigID)
			capacityAcquired = false
			agentConfigID = ""
			w.dispatchNext()
			if err := w.acquireWorkerSlots(taskCtx, task.ProjectID, claimedAgentConfigID, false); err != nil {
				executionErr = fmt.Errorf("acquiring preclaimed task capacity: %w", err)
				if updateErr := w.taskRepo.UpdateStatus(context.WithoutCancel(taskCtx), task.ID, models.StatusFailed); updateErr != nil {
					applog.Infof("[worker] task=%s failed status update after preclaimed capacity error: %v", task.ID, updateErr)
				}
				return
			}
			agentConfigID = claimedAgentConfigID
			capacityAcquired = true
		}
		taskCtx = withPreparedTaskExecution(taskCtx, reservedExecutionID)
		taskCtx = withTaskPreClaimed(taskCtx)
	} else if w.taskRepo != nil && !isPrepared {
		if w.beforeOrdinaryTaskClaim != nil {
			w.beforeOrdinaryTaskClaim(task)
		}
		dispatchClaim, claimedTask, claimErr := w.taskRepo.ClaimTaskForDispatch(taskCtx, task.ID)
		if claimErr != nil {
			applog.Infof("[worker] task=%s claim failed: %v", task.ID, claimErr)
			logOutcome = false
			return
		}
		if !claimedTask {
			applog.Infof("[worker] task=%s not admitted at dispatch (already running, terminal, or no longer runnable), skipping", task.ID)
			logOutcome = false
			return
		}
		claimed = true
		completionAttempted = true
		if w.afterOrdinaryTaskClaim != nil {
			w.afterOrdinaryTaskClaim(dispatchClaim.Task)
		}
		startsNewContext := task.StartsNewContext
		task = dispatchClaim.Task
		task.StartsNewContext = startsNewContext
		if len(dispatchClaim.AutomationContext.Bindings) > 0 || dispatchClaim.AutomationContext.OriginTask {
			taskCtx = WithAutomationContext(taskCtx, dispatchClaim.AutomationContext)
		}
		// Capacity was reserved from the preliminary queue snapshot. If Save
		// changed the selected Agent before the atomic claim, transfer that
		// reservation before executing the authoritative Task.
		claimedAgentConfigID := w.resolveAgentConfigID(taskCtx, task)
		if claimedAgentConfigID != agentConfigID {
			w.releaseProjectSlot(task.ProjectID)
			w.releaseModelSlot(agentConfigID)
			capacityAcquired = false
			agentConfigID = ""
			// The revised model may remain saturated while unrelated queued
			// work can use the released global/project capacity.
			w.dispatchNext()
			if err := w.acquireWorkerSlots(taskCtx, task.ProjectID, claimedAgentConfigID, false); err != nil {
				executionErr = fmt.Errorf("acquiring claimed task capacity: %w", err)
				if updateErr := w.taskRepo.UpdateStatus(context.WithoutCancel(taskCtx), task.ID, models.StatusFailed); updateErr != nil {
					applog.Infof("[worker] task=%s failed status update after capacity error: %v", task.ID, updateErr)
				}
				return
			}
			agentConfigID = claimedAgentConfigID
			capacityAcquired = true
		}
		// Tag the context so executeTaskWithAgent knows the task has
		// already been claimed and won't skip it as "already running".
		taskCtx = withTaskPreClaimed(taskCtx)
	} else if isPrepared {
		task.Status = models.StatusRunning
	}

	if w.runIdentities != nil {
		taskCtx = context.WithValue(taskCtx, runGuardKey{}, w)
		if err := w.checkRunPermission(taskCtx, task); err != nil {
			executionErr = err
			completionAttempted = false
			if !isPrepared && w.taskRepo != nil {
				closeOnAccessError(taskCtx, models.ExecRunning, err)
			}
			return
		}
	}
	if isPrepared {
		if handled, err := w.runNativeSchedule(taskCtx, task); handled {
			executionErr = err
			if err == nil {
				preparedTerminalStatus = models.ExecCompleted
			}
			return
		}
		if prepared.NativePublication {
			executionErr = errors.New("publishing inbox no longer connected to Publish to Channel")
			return
		}
	}
	turn := w.PrepareLifecycleTurn(taskCtx, task)
	taskCtx = w.WithWaitCapacity(turn.Ctx, task.ProjectID, agentConfigID, &capacityAcquired)

	var chatContext llmcontracts.ChatContext
	_, chatContext, executionErr = w.llmSvc.executeTaskWithChatContext(taskCtx, task)

	afterCompleteErr := executionErr
	if taskCtx.Err() != nil {
		afterCompleteErr = taskCtx.Err()
	}
	if errors.Is(executionErr, authz.ErrDenied) || w.runIdentities != nil && w.checkRunPermission(context.WithoutCancel(taskCtx), task) != nil {
		completionAttempted = false
		return
	}
	turn.AfterComplete(afterCompleteErr, chatContext)
}

func (w *WorkerService) failRunningExecutionsAfterPanic(ctx context.Context, taskID string, panicErr error) {
	execRepo := w.execRepo
	if execRepo == nil && w.llmSvc != nil {
		execRepo = w.llmSvc.execRepo
	}
	if execRepo == nil {
		return
	}
	execs, err := execRepo.ListByTask(persistence.WithExecutionMetadata(ctx), taskID)
	if err != nil {
		applog.Infof("[worker] task=%s execution lookup after panic failed: %v", taskID, err)
		return
	}
	errMsg := "panic during task execution"
	if panicErr != nil {
		errMsg = panicErr.Error()
	}
	now := time.Now()
	for _, exec := range execs {
		if exec.Status != models.ExecRunning {
			continue
		}
		durationMs := now.Sub(exec.StartedAt).Milliseconds()
		if durationMs < 0 {
			durationMs = 0
		}
		if completeErr := execRepo.Complete(ctx, exec.ID, models.ExecFailed, "", errMsg, exec.TokensUsed, durationMs); completeErr != nil {
			applog.Infof("[worker] task=%s execution=%s failed completion after panic failed: %v", taskID, exec.ID, completeErr)
		} else {
			w.llmSvc.publishExecutionTerminal(exec.ID, models.ExecFailed, errMsg)
		}
	}
}

// runLifecycleSlot dispatches the lifecycle runner for the supplied slot if
// one is configured. Errors are logged; they never affect task status. The
// task struct is mapped into a HookInput shape the runner can consume.
func (w *WorkerService) runLifecycleSlot(ctx context.Context, when models.LifecycleWhen, task models.Task, taskRunID string, runErr error, chatContext llmcontracts.ChatContext) lifecycle.SlotResult {
	return w.runLifecycleSlotFiltered(ctx, when, task, taskRunID, runErr, chatContext, nil)
}

func (w *WorkerService) runLifecycleSlotFiltered(ctx context.Context, when models.LifecycleWhen, task models.Task, taskRunID string, runErr error, chatContext llmcontracts.ChatContext, include func(models.AgentLifecycleHook) bool) lifecycle.SlotResult {
	return w.runLifecycleSlotWithExtras(ctx, when, task, taskRunID, runErr, chatContext, nil, include)
}

func (w *WorkerService) runLifecycleSlotWithExtras(ctx context.Context, when models.LifecycleWhen, task models.Task, taskRunID string, runErr error, chatContext llmcontracts.ChatContext, extras map[string]any, include func(models.AgentLifecycleHook) bool) lifecycle.SlotResult {
	if w.lifecycleRunner == nil {
		return lifecycle.SlotResult{When: when}
	}
	if taskRunID == "" {
		taskRunID = newLifecycleTaskRunID(task.ID)
	}
	baseExtras := copyExtras(extras)
	turn := lifecycleTurnFromContext(ctx)
	taskPrompt := task.Prompt
	if turn.TaskThreadTurn && turn.TurnPrompt != "" {
		taskPrompt = turn.TurnPrompt
		baseExtras = withHookExtra(baseExtras, "original_task_prompt", task.Prompt)
	}
	if references := attachedFileReferences(ctx); references != "" {
		taskPrompt += "\n" + references
	} else if !turn.TaskThreadTurn && w.llmSvc != nil && w.llmSvc.attachmentRepo != nil {
		if attachments, err := w.llmSvc.attachmentRepo.ListByTask(ctx, task.ID); err == nil {
			taskPrompt += "\n" + TaskAttachmentReferences(attachments)
		}
	}
	in := lifecycle.HookInput{
		When:       when,
		TaskID:     task.ID,
		TaskRunID:  taskRunID,
		ProjectID:  task.ProjectID,
		TaskTitle:  promptSafeTaskTitle(task),
		TaskPrompt: taskPrompt,
		WorkDir:    projectRepoPath(ctx, w.projectRepo, task.ProjectID),
		Extras:     baseExtras,
	}
	if task.AgentDefinitionID != nil {
		in.ActiveModeAgent = *task.AgentDefinitionID
	}
	if runErr != nil {
		if in.Extras == nil {
			in.Extras = make(map[string]any)
		}
		in.Extras[lifecycle.ExecutionErrorKey] = runErr.Error()
	}
	if when == models.LifecycleAfterComplete {
		if in.Extras == nil {
			in.Extras = make(map[string]any)
		}
		snapshot := w.buildLearningSnapshot(ctx, task, taskRunID, runErr)
		in.Extras[lifecycle.ConversationTranscriptKey] = chatContext
		in.Extras[lifecycle.LearningSnapshotKey] = snapshot
		in.Extras[lifecycle.AssignedAgentKey] = assignedAgentIdentity(snapshot)
		if goal := w.evaluableTaskGoal(ctx, task.ID); goal != nil {
			in.Extras[lifecycle.TaskGoalKey] = goal
		}
	}
	originalInclude := include
	include = func(h models.AgentLifecycleHook) bool {
		policy, err := models.ParseHookPolicy(h.RunPolicyJSON, h.When)
		if err != nil || !policy.Matches(runErr, turn.Changed) {
			return false
		}
		if policy.WorkingDirectory == "worktree" && (w.taskRepo == nil || w.agentRepo == nil) {
			return false
		}
		if w.agentRepo != nil {
			agent, err := w.agentRepo.GetByID(ctx, h.AgentID)
			if err != nil || agent == nil || !agent.Enabled || agent.ArchivedAt != nil || agent.GeneratedStatus == models.AgentStatusArchived {
				return false
			}
			if obsoleteCuratorHook(agent.SystemKind, h) {
				return false
			}
			if agent.ProjectID != "" && agent.ProjectID != task.ProjectID {
				return false
			}
			if policy.WorkingDirectory == "worktree" && agent.SystemKind != "" {
				return false
			}
			if agent.SystemKind == models.AgentSystemKindSkillCurator && h.When == models.LifecycleAfterComplete {
				permissions := projectManagedPermissions(ctx, w.projectRepo, task.ProjectID)
				if !permissions.ReadSkills || !permissions.WriteSkills {
					return false
				}
			}

		}
		return originalInclude == nil || originalInclude(h)
	}
	result, err := w.lifecycleRunner.RunSlotFiltered(ctx, when, in, include)
	if err != nil {
		applog.Infof("[worker] lifecycle %s failed for task=%s: %v", when, task.ID, err)
		return lifecycle.SlotResult{When: when}
	}
	return result
}

func promptSafeTaskTitle(task models.Task) string {
	if task.Category == models.CategoryScheduled {
		switch task.Title {
		case agentLibraryMaintenanceTaskTitle:
			return "Skill Library Maintenance"
		case memoryConsolidationTaskTitle:
			return "Memory Consolidation"
		}
	}
	return task.Title
}

func (w *WorkerService) lifecycleHookInput(ctx context.Context, hook models.AgentLifecycleHook, input lifecycle.HookInput) lifecycle.HookInput {
	input = w.customizeHookTools(ctx, hook, input)
	switch hook.When {
	case models.LifecycleRouteTask:
		return w.routeHookInput(ctx, hook, input)
	case models.LifecycleAfterComplete:
		return w.afterCompleteHookInput(ctx, hook, input)
	default:
		return input
	}
}

func (w *WorkerService) routeHookInput(ctx context.Context, hook models.AgentLifecycleHook, input lifecycle.HookInput) lifecycle.HookInput {
	input.Extras = withoutRouteIndexes(input.Extras)
	switch hook.OutputContract {
	case models.OutputContractSelectedSkills:
		if turn := lifecycleTurnFromContext(ctx); turn.SkillIndex != "" {
			input.Extras = withHookExtra(input.Extras, "available_skills", turn.SkillIndex)
		}
	case models.OutputContractSelectedMemories:
		input.Extras = withHookExtra(input.Extras, "available_memories", w.availableMemoryIndex(ctx, models.Task{ID: input.TaskID, ProjectID: input.ProjectID}))
	}
	return input
}

// afterCompleteHookInput narrows the shared after-complete extras to the
// context blocks the hook declared in its agent declaration. The slot builds
// one payload for every hook, so without this each hook pays for blocks its
// skill never reads.
//
// A hook that declares no payload receives everything, which is the default
// for user-created agents and for any declaration written before payload
// selection existed. Blocks reporting the outcome of the turn itself are
// delivered even when undeclared (see lifecycle.AlwaysDelivered), so a hook
// can never mistake a failed execution for a successful one.
func (w *WorkerService) afterCompleteHookInput(_ context.Context, hook models.AgentLifecycleHook, input lifecycle.HookInput) lifecycle.HookInput {
	payload := lifecycle.ParseHookPayload(hook.PayloadJSON)
	if payload.SelectsAllBlocks() || len(input.Extras) == 0 {
		return input
	}
	extras := make(map[string]any, len(payload.Blocks))
	for key, value := range input.Extras {
		if payload.Allows(key) {
			extras[key] = value
		}
	}
	input.Extras = extras
	return input
}

func copyExtras(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func withoutRouteIndexes(in map[string]any) map[string]any {
	out := copyExtras(in)
	if out == nil {
		return nil
	}
	delete(out, "available_skills")
	delete(out, "available_memories")
	return out
}

func withHookExtra(extras map[string]any, key string, value any) map[string]any {
	if extras == nil {
		extras = make(map[string]any)
	}
	extras[key] = value
	return extras
}

func (w *WorkerService) availableMemoryIndex(ctx context.Context, task models.Task) string {
	index, _ := w.readMemoryIndex(ctx, task)
	return index
}

func (w *WorkerService) readMemoryIndex(ctx context.Context, task models.Task) (string, error) {
	if w == nil || w.projectRepo == nil || task.ProjectID == "" {
		return "", nil
	}
	dir := projectMemoryDir(ctx, projectRepoPath(ctx, w.projectRepo, task.ProjectID))
	if dir == "" {
		return "", nil
	}
	path := filepath.Join(dir, memory.IndexFileName)
	data, err := agenttools.RunFileRead(ctx, func(ctx context.Context) ([]byte, error) { return agenttools.ReadRegularFile(ctx, path) })
	if err != nil {
		if !os.IsNotExist(err) {
			applog.Infof("[worker] read memory index failed task=%s path=%s: %v", task.ID, path, err)
			return "", err
		}
		return "", nil
	}
	return string(data), nil
}

// WatchCapacity coalesces updates without blocking dispatch or taking the queue lock.
func (w *WorkerService) WatchCapacity() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	w.capacityWatchers.Store(ch, struct{}{})
	return ch, func() { w.capacityWatchers.Delete(ch) }
}

func (w *WorkerService) capacityChanged() {
	w.capacityWatchers.Range(func(key, _ any) bool {
		select {
		case key.(chan struct{}) <- struct{}{}:
		default:
		}
		return true
	})
}

func (w *WorkerService) hasPendingTask(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pending[id]
}

func (w *WorkerService) QueueSize() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.queue)
}

func (w *WorkerService) NumWorkers() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.numWorkers
}

// TotalRunning returns the number of tasks currently being executed across all projects.
func (w *WorkerService) TotalRunning() int {
	return int(atomic.LoadInt32(&w.totalRunning))
}

// ProjectRunning returns the number of tasks currently being executed for a specific project.
func (w *WorkerService) ProjectRunning(projectID string) int {
	if counterI, ok := w.projectRunning.Load(projectID); ok {
		counter := counterI.(*int32)
		return int(atomic.LoadInt32(counter))
	}
	return 0
}

// MarkCancellationRequested records an in-process user stop/cancel intent before
// the durable task status may be visible. Lifecycle-origin continuation tools use
// this to reject stale work during the narrow cancellation transition window.
func (w *WorkerService) MarkCancellationRequested(taskID string) {
	if w == nil || taskID == "" {
		return
	}
	w.cancelMu.Lock()
	if w.cancellationRequested == nil {
		w.cancellationRequested = make(map[string]bool)
	}
	w.cancellationRequested[taskID] = true
	w.cancelMu.Unlock()
}

// ClearCancellationRequested clears stale stop intent when a task is deliberately
// activated for a new run.
func (w *WorkerService) ClearCancellationRequested(taskID string) {
	if w == nil || taskID == "" {
		return
	}
	w.cancelMu.Lock()
	delete(w.cancellationRequested, taskID)
	w.cancelMu.Unlock()
}

// IsCancellationRequested reports whether a user stop/cancel intent has been
// observed before durable task status catches up.
func (w *WorkerService) IsCancellationRequested(taskID string) bool {
	if w == nil || taskID == "" {
		return false
	}
	w.cancelMu.Lock()
	requested := w.cancellationRequested[taskID]
	w.cancelMu.Unlock()
	return requested
}

// TaskAdmissionContext clears stale cancellation intent only after a new
// execution is committed while its admission still holds the lifecycle lock.
func (w *WorkerService) TaskAdmissionContext(ctx context.Context) context.Context {
	return persistence.WithTaskAdmissionCallback(ctx, w.ClearCancellationRequested)
}

// TaskActivationContext carries the stopping check to the owner of each
// activation transaction, where it can run under the task lifecycle lock.
func (w *WorkerService) TaskActivationContext(ctx context.Context) context.Context {
	return persistence.WithTaskActivationCheck(w.TaskAdmissionContext(ctx), func(taskID string) error {
		if w.IsTaskStopping(taskID) {
			return ErrTaskStillStopping
		}
		return nil
	})
}

// IsTaskStopping keeps manual restarts out until the cancelled run has
// deregistered after cleanup. A stale stop marker alone must not block a retry.
func (w *WorkerService) IsTaskStopping(taskID string) bool {
	if w == nil {
		return false
	}
	w.cancelMu.Lock()
	defer w.cancelMu.Unlock()
	_, registered := w.cancelRegistrationIDs[taskID]
	return registered && w.cancellationRequested[taskID]
}

// RegisterCancel stores a cancel function for a running task so it can be
// cancelled later via CancelRunningTask. This is also used by chat tasks
// that bypass the worker pool.
func (w *WorkerService) RegisterCancel(taskID string, cancel context.CancelFunc) {
	w.RegisterCancelOwned(taskID, cancel)
}

// RegisterCancelOwned returns a registration ID that lets a completed turn
// remove only its own callback, even if a follow-up has since replaced it.
func (w *WorkerService) RegisterCancelOwned(taskID string, cancel context.CancelFunc) uint64 {
	w.cancelMu.Lock()
	w.nextCancelRegistration++
	id := w.nextCancelRegistration
	if w.cancelFuncs == nil {
		w.cancelFuncs = make(map[string]context.CancelFunc)
	}
	if w.cancelRegistrationIDs == nil {
		w.cancelRegistrationIDs = make(map[string]uint64)
	}
	w.cancelFuncs[taskID] = cancel
	w.cancelRegistrationIDs[taskID] = id
	w.cancelMu.Unlock()
	return id
}

func (w *WorkerService) DeregisterCancelOwned(taskID string, registrationID uint64) {
	w.cancelMu.Lock()
	if currentID, ok := w.cancelRegistrationIDs[taskID]; ok && currentID == registrationID {
		delete(w.cancelFuncs, taskID)
		delete(w.cancelRegistrationIDs, taskID)
	}
	w.cancelMu.Unlock()
}

// CancelRunningTask cancels the context for a running task, which kills the
// CLI process via exec.CommandContext. Returns true if the task was found and cancelled.
func (w *WorkerService) CancelRunningTask(taskID string) bool {
	w.cancelMu.Lock()
	cancel, ok := w.cancelFuncs[taskID]
	if ok {
		delete(w.cancelFuncs, taskID)
		// Keep registration ownership until the run deregisters after cleanup.
	}
	w.cancelMu.Unlock()

	if ok {
		applog.Infof("[worker] CancelRunningTask killing task=%s", taskID)
		cancel()
		return true
	}
	applog.Infof("[worker] CancelRunningTask task=%s not found in running tasks", taskID)
	return false
}

// CancelQueuedTask removes queued worker work for a task and terminalizes any
// associated Automation dispatch state. It is safe to call after a running task
// cancellation as well: the durable operation only touches unfinished dispatches
// and the running worker's cancellation path remains authoritative.
func (w *WorkerService) CancelQueuedTask(ctx context.Context, taskID, message string) error {
	return w.cancelQueuedTask(ctx, taskID, message, false)
}

func (w *WorkerService) cancelQueuedTask(ctx context.Context, taskID, message string, projectDeleted bool) error {
	if w == nil || taskID == "" {
		return nil
	}
	w.mu.Lock()
	// Keep the reservation dispatchable if the durable cancellation is denied.
	// Project deletion already removed the task and its executions.
	if !projectDeleted && w.reserved[taskID] != "" && w.execRepo != nil {
		if err := w.cancelQueuedOrdinaryAndPublish(context.WithoutCancel(ctx), taskID, message); err != nil {
			w.mu.Unlock()
			return err
		}
	}
	removed := false
	for i := 0; i < len(w.queue); {
		if w.queue[i].ID != taskID {
			i++
			continue
		}
		w.queue = append(w.queue[:i], w.queue[i+1:]...)
		w.capacityChanged()
		removed = true
	}
	if removed {
		delete(w.pending, taskID)
		delete(w.reserved, taskID)
		delete(w.prepared, taskID)
	}
	w.mu.Unlock()

	if w.automationRepo != nil {
		if err := w.cancelDispatchesAndPublish(context.WithoutCancel(ctx), w.automationRepo, taskID, message); err != nil {
			return err
		}
	}
	if removed {
		w.dispatchNext()
	}
	return nil
}

// PruneQueuedWork rechecks queued tasks against durable status/category and is
// used after lifecycle changes that demote Automation work without a task edit.
func (w *WorkerService) PruneQueuedWork() {
	if w != nil {
		w.dispatchNext()
	}
}

// tryAcquireProjectSlot attempts to acquire a concurrency slot for the given project.
// Returns true if the task can execute, false if the project's max_workers limit is reached.
func (w *WorkerService) tryAcquireProjectSlot(projectID string) bool {
	maxWorkers := w.getProjectMaxWorkers(projectID)

	// Get or create counter for this project
	actual, _ := w.projectRunning.LoadOrStore(projectID, new(int32))
	counter := actual.(*int32)

	if maxWorkers > 0 {
		for {
			current := atomic.LoadInt32(counter)
			if int(current) >= maxWorkers {
				return false
			}
			if atomic.CompareAndSwapInt32(counter, current, current+1) {
				atomic.AddInt32(&w.totalRunning, 1)
				w.capacityChanged()
				return true
			}
		}
	}

	// No per-project limit, just track the counter
	atomic.AddInt32(counter, 1)
	atomic.AddInt32(&w.totalRunning, 1)
	w.capacityChanged()
	return true
}

// releaseProjectSlot releases a concurrency slot after task completion.
func (w *WorkerService) releaseProjectSlot(projectID string) {
	w.undoProjectSlot(projectID)
	w.notifySlotRelease()
}

func (w *WorkerService) undoProjectSlot(projectID string) {
	if counterI, ok := w.projectRunning.Load(projectID); ok {
		counter := counterI.(*int32)
		atomic.AddInt32(counter, -1)
	}
	atomic.AddInt32(&w.totalRunning, -1)
	w.capacityChanged()
}

// getProjectMaxWorkers returns the max_workers setting for a project.
// Returns 0 if no limit is set (nil max_workers).
func (w *WorkerService) getProjectMaxWorkers(projectID string) int {
	if w.projectRepo == nil {
		return 0
	}
	reader, ok := w.projectRepo.(persistence.ProjectWorkerLimitReader)
	if !ok {
		return 0
	}
	limit, err := reader.ProjectWorkerLimit(persistence.WithServerMaintenance(context.Background()), projectID)
	if err != nil {
		return 0
	}
	return limit
}

// resolveAgentConfigID determines which agent config ID will be used for a task.
// It mirrors the resolution logic in LLMService.ExecuteTask.
func (w *WorkerService) resolveAgentConfigID(ctx context.Context, task models.Task) string {
	if _, identified := models.PrincipalFromContext(ctx); !identified {
		if resolver, ok := w.runIdentities.(runScopeStore); ok {
			project, org, err := resolver.RunScope(ctx, "task", task.ID)
			if err != nil || project != task.ProjectID || org == "" {
				return ""
			}
			ctx = persistence.WithMaintenanceOrg(ctx, org)
		}
	}
	if task.AgentID == nil && task.ModelSelection == models.TaskModelAuto && task.UsesStandardTaskModel() && w.llmConfigRepo != nil {
		id, _ := AutoModelID(ctx, w.llmConfigRepo, task.Prompt, false)
		return id
	}
	// Priority 1: Task's assigned agent
	if task.AgentID != nil && *task.AgentID != "" {
		if w.llmConfigRepo != nil {
			exists, err := w.llmConfigRepo.ExistsByID(ctx, *task.AgentID)
			if err == nil && exists {
				return *task.AgentID
			}
		}
	}
	// Priority 2: Project default agent
	if task.ProjectID != "" && w.projectRepo != nil {
		id, err := w.projectRepo.GetDefaultAgentConfigID(ctx, task.ProjectID)
		if err == nil && id != nil && *id != "" {
			return *id
		}
	}
	// Priority 3: Global default agent
	if w.llmConfigRepo != nil {
		id, err := w.llmConfigRepo.GetDefaultID(ctx)
		if err == nil && id != nil {
			return *id
		}
	}
	return ""
}

// tryAcquireModelSlot attempts to acquire a concurrency slot for the given model config.
// Returns true if the task can execute, false if the model's max_workers limit is reached.
func (w *WorkerService) tryAcquireModelSlot(agentConfigID string) bool {
	if agentConfigID == "" {
		return true
	}
	maxWorkers := w.getModelMaxWorkers(agentConfigID)
	if maxWorkers <= 0 {
		// No per-model limit, just track the counter
		actual, _ := w.modelRunning.LoadOrStore(agentConfigID, new(int32))
		counter := actual.(*int32)
		atomic.AddInt32(counter, 1)
		w.capacityChanged()
		return true
	}

	actual, _ := w.modelRunning.LoadOrStore(agentConfigID, new(int32))
	counter := actual.(*int32)

	for {
		current := atomic.LoadInt32(counter)
		if int(current) >= maxWorkers {
			return false
		}
		if atomic.CompareAndSwapInt32(counter, current, current+1) {
			w.capacityChanged()
			return true
		}
	}
}

// releaseModelSlot releases a concurrency slot after task completion.
func (w *WorkerService) releaseModelSlot(agentConfigID string) {
	if agentConfigID == "" {
		return
	}
	if counterI, ok := w.modelRunning.Load(agentConfigID); ok {
		counter := counterI.(*int32)
		atomic.AddInt32(counter, -1)
		w.capacityChanged()
		w.notifySlotRelease()
	}
}

// getModelMaxWorkers returns the max_workers setting for a model config.
// Returns 0 if no limit is set.
func (w *WorkerService) getModelMaxWorkers(agentConfigID string) int {
	limit, _ := w.modelWorkerLimits(agentConfigID)
	return limit
}
func (w *WorkerService) modelWorkerLimits(id string) (int, int) {
	reader, ok := w.llmConfigRepo.(persistence.ModelWorkerLimitsReader)
	if !ok || id == "" {
		return 0, 0
	}
	limit, timeout, err := reader.ModelWorkerLimits(persistence.WithServerMaintenance(context.Background()), id)
	if err != nil {
		return 0, 0
	}
	return limit, timeout
}

// AcquireModelSlot blocks until a per-model concurrency slot is available or
// the context is cancelled. Used by chat-triggered task executions.
func (w *WorkerService) AcquireModelSlot(ctx context.Context, agentConfigID string) error {
	for {
		if w.tryAcquireModelSlot(agentConfigID) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// ReleaseModelSlot releases a per-model concurrency slot after task completion.
// Public wrapper for releaseModelSlot, used by chat-triggered task executions.
func (w *WorkerService) ReleaseModelSlot(agentConfigID string) {
	w.releaseModelSlot(agentConfigID)
}

// TryAcquireModelSlot attempts to acquire a per-model concurrency slot.
// Returns true if the slot was acquired, false if the model's max_workers limit is reached.
// Used by tests to simulate model capacity being full.
func (w *WorkerService) TryAcquireModelSlot(agentConfigID string) bool {
	return w.tryAcquireModelSlot(agentConfigID)
}

// tryAcquireWorkerSlotsLocked atomically reserves the global, project, and
// model pools. The caller must hold w.mu. Releasing the project reservation on
// a model miss keeps a blocked model from consuming unrelated capacity.
func (w *WorkerService) tryAcquireWorkerSlotsLocked(projectID, agentConfigID string) bool {
	running := int(atomic.LoadInt32(&w.totalRunning))
	if !hasGlobalWorkerCapacity(w.numWorkers, running) {
		return false
	}
	if !w.tryAcquireProjectSlot(projectID) {
		return false
	}
	if !w.tryAcquireModelSlot(agentConfigID) {
		// This reservation was never available to other combined waiters.
		// Broadcasting its rollback would make blocked models wake each other.
		w.undoProjectSlot(projectID)
		return false
	}
	return true
}

func (w *WorkerService) tryAcquireWorkerSlots(projectID, agentConfigID string, respectAdmissionGate bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if respectAdmissionGate && w.admissionOpen != nil && !w.admissionOpen() {
		return false
	}
	return w.tryAcquireWorkerSlotsLocked(projectID, agentConfigID)
}

// Only real releases wake blocked follow-ups. WatchCapacity also reports
// acquisitions and temporary reservations made while checking model limits.
func (w *WorkerService) notifySlotRelease() {
	w.slotMu.Lock()
	if w.slotReleased != nil {
		close(w.slotReleased)
		w.slotReleased = nil
	}
	w.slotMu.Unlock()
}

func (w *WorkerService) acquireWorkerSlots(ctx context.Context, projectID, agentConfigID string, respectAdmissionGate bool) error {
	if w.tryAcquireWorkerSlots(projectID, agentConfigID, respectAdmissionGate) {
		return nil
	}
	// Limits and admission can also change without a worker finishing.
	retry := time.NewTicker(500 * time.Millisecond)
	defer retry.Stop()
	for {
		// Subscribe before retrying so a concurrent release cannot be missed.
		w.slotMu.Lock()
		if w.slotReleased == nil {
			w.slotReleased = make(chan struct{})
		}
		released := w.slotReleased
		w.slotMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if w.tryAcquireWorkerSlots(projectID, agentConfigID, respectAdmissionGate) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-released:
		case <-retry.C:
		}
	}
}

// AcquireWorkerSlots blocks until all worker capacity required by a task is
// available or the context is cancelled. Reserving all pools together avoids
// holding global/project capacity while waiting on a model pool.
func (w *WorkerService) AcquireWorkerSlots(ctx context.Context, projectID, agentConfigID string) error {
	// Already-counted work must be able to finish draining after admission closes.
	// It still waits for capacity and remains cancellable, like dispatched tasks.
	return w.acquireWorkerSlots(ctx, projectID, agentConfigID, !w.updateTracker.IsAdmitted(ctx))
}

// ReleaseWorkerSlots releases the project and model reservations acquired by
// AcquireWorkerSlots.
func (w *WorkerService) ReleaseWorkerSlots(projectID, agentConfigID string) {
	w.releaseProjectSlot(projectID)
	w.releaseModelSlot(agentConfigID)
}

// tryAcquireGlobalProjectSlot atomically reserves both global and project
// capacity for execution paths outside dispatchNext, such as task-thread
// follow-ups.
func (w *WorkerService) tryAcquireGlobalProjectSlot(projectID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.admissionOpen != nil && !w.admissionOpen() {
		return false
	}

	running := int(atomic.LoadInt32(&w.totalRunning))
	if !hasGlobalWorkerCapacity(w.numWorkers, running) {
		return false
	}
	return w.tryAcquireProjectSlot(projectID)
}

// TryAcquireProjectSlot attempts to acquire global and per-project concurrency
// capacity. Used by task execution paths that bypass the worker queue.
func (w *WorkerService) TryAcquireProjectSlot(projectID string) bool {
	return w.tryAcquireGlobalProjectSlot(projectID)
}

// AcquireProjectSlot blocks until global and per-project concurrency capacity
// is available or the context is cancelled. Used by task thread follow-ups that
// queue when workers are at capacity instead of failing fast.
func (w *WorkerService) AcquireProjectSlot(ctx context.Context, projectID string) error {
	for {
		if w.tryAcquireGlobalProjectSlot(projectID) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// ReleaseProjectSlot releases a per-project concurrency slot after task completion.
// Used by chat-triggered task executions that bypass the worker pool.
func (w *WorkerService) ReleaseProjectSlot(projectID string) {
	w.releaseProjectSlot(projectID)
}

// HasProjectCapacity returns true if the project has room for another worker,
// or if no per-project limit is configured. This is a read-only check (does not
// acquire a slot) for early rejection in handlers.
func (w *WorkerService) HasProjectCapacity(projectID string) bool {
	maxWorkers := w.getProjectMaxWorkers(projectID)
	if maxWorkers <= 0 {
		return true
	}
	return w.ProjectRunning(projectID) < maxWorkers
}

// HasModelCapacity returns true if the model has room for another worker,
// or if no per-model limit is configured. This is a read-only check (does not
// acquire a slot) for early rejection in handlers.
func (w *WorkerService) HasModelCapacity(agentConfigID string) bool {
	if agentConfigID == "" {
		return true
	}
	maxWorkers := w.getModelMaxWorkers(agentConfigID)
	if maxWorkers <= 0 {
		return true
	}
	return w.ModelRunning(agentConfigID) < maxWorkers
}

// GetModelWorkerTimeout returns the worker_timeout setting for a model config.
// Returns 0 if no timeout is configured or the config can't be found.
func (w *WorkerService) GetModelWorkerTimeout(agentConfigID string) time.Duration {
	_, timeout := w.modelWorkerLimits(agentConfigID)
	if timeout <= 0 || int64(timeout) > models.MaxWorkerTimeoutSeconds {
		return 0
	}
	return time.Duration(timeout) * time.Second
}

// Submitted returns a channel that receives tasks as they are submitted.
// Used by tests to verify task submissions.
func (w *WorkerService) Submitted() <-chan models.Task {
	return w.submitted
}

// DispatchNext triggers a dispatch check on the worker queue.
// Called after external slot releases (e.g., thread follow-up completion)
// to promote queued tasks that were blocked by capacity.
func (w *WorkerService) DispatchNext() {
	// Configuration saves also call DispatchNext when no queued task can run.
	w.capacityChanged()
	w.dispatchNext()
}

// ModelRunning returns the number of tasks currently being executed for a specific model.
func (w *WorkerService) ModelRunning(agentConfigID string) int {
	if counterI, ok := w.modelRunning.Load(agentConfigID); ok {
		counter := counterI.(*int32)
		return int(atomic.LoadInt32(counter))
	}
	return 0
}

func (w *WorkerService) cancelQueuedOrdinaryAndPublish(ctx context.Context, taskID, message string) error {
	ids, err := w.execRepo.CancelQueuedOrdinaryByTaskReturningIDs(ctx, taskID, message)
	if err != nil {
		return err
	}
	for _, id := range ids {
		w.llmSvc.publishExecutionTerminal(id, models.ExecCancelled, message)
	}
	return nil
}

func (w *WorkerService) cancelDispatchesAndPublish(ctx context.Context, repo persistence.AutomationStore, taskID, message string) error {
	ids, err := repo.CancelDispatchesForTaskReturningIDs(ctx, taskID, message)
	if err != nil {
		return err
	}
	for _, id := range ids {
		w.llmSvc.publishExecutionTerminal(id, models.ExecCancelled, message)
	}
	return nil
}
