package service

import (
	"context"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/update"
)

// staleQueuedTaskTimeout is how long a task can stay in "queued" status before
// the scheduler considers it orphaned and resets it to "pending". The "queued"
// status is set by thread follow-ups; if the goroutine handling the follow-up
// crashes, the task would be stuck in "queued" forever without this recovery.
const staleQueuedTaskTimeout = 10 * time.Minute

// SchedulerService manages scheduled task execution.
// On startup, it immediately checks for missed schedules (tasks that were scheduled
// to run while the app was down) and executes them. For repeating schedules, only
// one execution occurs on startup, and the next_run is calculated from the current
// time (not catching up on all missed occurrences).
type SwarmPlannerStarter interface {
	StartPlanner(ctx context.Context, parentTaskID string) error
	StartPlannerForScheduledRun(ctx context.Context, parentTaskID string, startsNewContext bool) error
}

type SchedulerService struct {
	scheduleRepo   persistence.ScheduleStore
	taskRepo       persistence.TaskStore
	automationRepo persistence.AutomationStore
	workerSvc      *WorkerService
	taskSvc        *TaskService
	worktreeSvc    *WorktreeService
	swarmStarter   SwarmPlannerStarter
	interval       time.Duration
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	lastCleanupAt  time.Time
	updateTracker  *update.WorkTracker
	now            func() time.Time
}

func NewSchedulerService(scheduleRepo persistence.ScheduleStore, taskRepo persistence.TaskStore, workerSvc *WorkerService) *SchedulerService {
	return &SchedulerService{
		scheduleRepo: scheduleRepo,
		taskRepo:     taskRepo,
		workerSvc:    workerSvc,
		interval:     5 * time.Second,
		now:          time.Now,
	}
}

func (s *SchedulerService) SetTaskService(tasks *TaskService) {
	s.taskSvc = tasks
}

func (s *SchedulerService) SetAutomationRepo(repo persistence.AutomationStore) {
	s.automationRepo = repo
}

func (s *SchedulerService) SetUpdateWorkTracker(tracker *update.WorkTracker) {
	s.updateTracker = tracker
}

func (s *SchedulerService) SetWorktreeService(wts *WorktreeService) {
	s.worktreeSvc = wts
}

func (s *SchedulerService) SetSwarmPlannerStarter(starter SwarmPlannerStarter) {
	s.swarmStarter = starter
}

func (s *SchedulerService) Start(ctx context.Context) {
	schedulerCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.run(schedulerCtx)
	}()
	// Permanent cleanup can touch the filesystem. Keep it off the dispatch loop.
	if s.taskSvc != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.runTaskRetention(schedulerCtx, time.Hour)
		}()
	}
	applog.Infof("[scheduler] started, checking every %s", s.interval)
}

func (s *SchedulerService) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
	applog.Infof("[scheduler] stopped")
}

func (s *SchedulerService) run(ctx context.Context) {
	// Check immediately on startup to catch any missed schedules
	applog.Infof("[scheduler] initial check on startup (catching up on any missed schedules)")
	s.checkDueTasks(ctx)
	s.checkActiveTasks(ctx)
	s.checkWorktreeCleanup(ctx)

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			applog.Infof("[scheduler] context cancelled, exiting run loop")
			return
		case t := <-ticker.C:
			applog.Debugf("[scheduler] tick at %s, checking due tasks and active tasks", t.Format("15:04:05"))
			s.checkDueTasks(ctx)
			s.checkActiveTasks(ctx)

			// Run worktree cleanup every 5 minutes to avoid excessive checks
			if s.worktreeSvc != nil && time.Since(s.lastCleanupAt) >= 5*time.Minute {
				s.checkWorktreeCleanup(ctx)
			}
		}
	}
}

// checkDueTasks finds scheduled tasks whose next_run has passed and submits them.
func (s *SchedulerService) checkDueTasks(ctx context.Context) {
	if s.updateTracker != nil {
		done, err := s.updateTracker.Start(update.WorkAutomation)
		if err != nil {
			return
		}
		defer done()
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	applog.Debugf("[scheduler] checkDueTasks now=%s", now.Format("2006-01-02 15:04:05"))

	s.dispatchCalendarAdmissions(ctx)

	// Inventory spans organizations. Restore the saved actor before admission.
	inventory := persistence.WithServerMaintenance(ctx)
	schedules, err := s.scheduleRepo.ListDue(inventory, now)
	if err != nil {
		applog.Infof("[scheduler] checkDueTasks error listing due schedules: %v", err)
		return
	}
	if len(schedules) == 0 {
		applog.Debugf("[scheduler] checkDueTasks found 0 due schedules")
	} else {
		applog.Infof("[scheduler] checkDueTasks found %d due schedules", len(schedules))
	}

	for _, sched := range schedules {
		ctx := ctx
		task, err := s.taskRepo.GetByID(inventory, sched.TaskID)
		if err != nil {
			applog.Infof("[scheduler] checkDueTasks error getting task %s: %v", sched.TaskID, err)
			continue
		}
		if task == nil {
			applog.Infof("[scheduler] checkDueTasks deleting orphaned schedule=%s missing_task=%s", sched.ID, sched.TaskID)
			if err := s.scheduleRepo.DeleteOrphan(ctx, sched.ID, sched.TaskID); err != nil {
				applog.Infof("[scheduler] checkDueTasks error deleting orphaned schedule %s: %v", sched.ID, err)
			}
			continue
		}

		if task.Hidden() {
			continue
		}

		if s.workerSvc != nil {
			authorizedCtx, authErr := s.workerSvc.schedulePrincipalContext(ctx, *task, sched.ID)
			if authErr != nil {
				applog.Infof("[scheduler] schedule=%s authorization denied: %v", sched.ID, authErr)
				continue
			}
			ctx = authorizedCtx
		}

		suppressed, err := s.scheduleRepo.AdvanceSuppressedOccurrence(ctx, sched, now)
		if err != nil {
			applog.Infof("[scheduler] advancing exclusions schedule=%s: %v", sched.ID, err)
			continue
		}
		if suppressed {
			continue
		}

		if err := models.ValidateScheduleRepeatInterval(sched.RepeatInterval); err != nil {
			applog.Infof("[scheduler] skipping invalid schedule %s: %v", sched.ID, err)
			continue
		}
		if s.automationRepo != nil {
			owner, ownerErr := s.automationRepo.GetTriggerOwner(ctx, sched.ID)
			if ownerErr != nil {
				applog.Infof("[scheduler] automation trigger owner lookup failed schedule=%s: %v", sched.ID, ownerErr)
				continue
			}
			if owner != nil {
				nextRun := sched.ComputeNextRun(now)
				invocation, dispatch, claimErr := s.automationRepo.ClaimScheduledOccurrence(ctx, sched, now, nextRun)
				if claimErr != nil {
					if claimErr != persistence.ErrAutomationScheduleChanged {
						applog.Infof("[scheduler] automation occurrence claim failed schedule=%s automation=%s: %v", sched.ID, owner.AutomationID, claimErr)
					}
					continue
				}
				if invocation != nil {
					applog.Infof("[scheduler] automation occurrence claimed automation=%s invocation=%s status=%s dispatch=%v", owner.AutomationID, invocation.ID, invocation.Status, dispatch != nil)
				}
				continue
			}
		}

		// Skip if task is already running. Reconcile missed recurring occurrences
		// so the schedule does not immediately re-run when the current execution ends.
		if task.Status == "running" {
			if sched.RepeatType != models.RepeatOnce {
				nextRun, err := s.scheduleRepo.AdvanceRecurringIfCurrent(ctx, sched, now)
				if err != nil {
					applog.Infof("[scheduler] checkDueTasks error advancing running recurring schedule %s: %v", sched.ID, err)
				} else if nextRun != nil {
					applog.Infof("[scheduler] checkDueTasks advanced running recurring schedule %s next_run=%s", sched.ID, nextRun.Format("2006-01-02 15:04:05"))
				}
			}
			applog.Infof("[scheduler] checkDueTasks skipping task %s (already running)", task.ID)
			continue
		}

		// A one-time occurrence is consumed once its dispatch time reaches or
		// passes next_run. A stale one-time next_run that no longer matches the
		// occurrence anchor is also consumed. A converted recurrence sets both
		// fields to its pending occurrence, so earlier recurring history remains valid.
		if sched.RepeatType == models.RepeatOnce && sched.LastRun != nil && sched.NextRun != nil {
			occurrenceMatchesAnchor := sched.RunAt.Equal(*sched.NextRun)
			if !occurrenceMatchesAnchor || !sched.LastRun.Before(*sched.NextRun) {
				applog.Infof("[scheduler] checkDueTasks skipping one-time schedule %s (already dispatched at %s)", sched.ID, sched.LastRun.UTC().Format(time.RFC3339))
				continue
			}
		}

		nextRun := sched.ComputeNextRun(now)
		claimed, err := s.taskRepo.AdmitScheduledCalendarOccurrence(ctx, sched, now, nextRun)
		if err != nil {
			applog.Infof("[scheduler] claiming schedule=%s: %v", sched.ID, err)
			continue
		}
		if claimed {
			applog.Infof("[scheduler] durably admitted schedule=%s task=%s", sched.ID, sched.TaskID)
		}
	}
	s.dispatchCalendarAdmissions(ctx)
}

// Durable admissions survive a process exit between schedule advancement and submission.
func (s *SchedulerService) dispatchCalendarAdmissions(ctx context.Context) {
	admissions, err := s.scheduleRepo.ListCalendarAdmissions(persistence.WithServerMaintenance(ctx))
	if err != nil {
		applog.Infof("[scheduler] loading calendar admissions: %v", err)
		return
	}
	for _, admission := range admissions {
		ctx := ctx
		task := admission.Task
		if task.LegacySwarmParent() && s.swarmStarter != nil {
			if s.workerSvc != nil {
				authorizedCtx, authErr := s.workerSvc.userRunPrincipalContext(ctx, task, admission.RunAsUserID)
				if authErr != nil {
					applog.Infof("[scheduler] admitted planner=%s authorization denied: %v", task.ID, authErr)
					continue
				}
				ctx = authorizedCtx
			}
			if err := s.swarmStarter.StartPlannerForScheduledRun(ctx, task.ID, task.StartsNewContext); err != nil {
				applog.Infof("[scheduler] starting admitted planner task=%s: %v", task.ID, err)
				continue
			}
		} else if admission.ExecutionID != "" && s.workerSvc != nil {
			s.workerSvc.ClearCancellationRequested(task.ID)
			s.workerSvc.SubmitReserved(task, admission.ExecutionID)
		}
	}
}

// checkActiveTasks finds tasks in the Active category that are pending and auto-submits them.
// Also recovers stale "queued" tasks (orphaned by crashed thread follow-up goroutines).
func (s *SchedulerService) checkActiveTasks(ctx context.Context) {
	admissions, err := s.taskRepo.ListActivePendingAdmissions(ctx)
	if err != nil {
		applog.Infof("[scheduler] checkActiveTasks error: %v", err)
		return
	}

	if len(admissions) > 0 {
		applog.Infof("[scheduler] checkActiveTasks found %d pending active tasks", len(admissions))
	}

	for _, admission := range admissions {
		if admission.SwarmRole == models.SwarmRoleParent && admission.SwarmStatus != models.DynamicSwarm && s.swarmStarter != nil {
			applog.Infof("[scheduler] checkActiveTasks starting swarm planner task id=%s title=%q project=%s",
				admission.ID, admission.Title, admission.ProjectID)
			if err := s.swarmStarter.StartPlanner(persistence.WithServerMaintenance(ctx), admission.ID); err != nil {
				applog.Infof("[scheduler] checkActiveTasks error starting swarm planner task=%s: %v", admission.ID, err)
			}
			continue
		}
		applog.Infof("[scheduler] checkActiveTasks auto-submitting task id=%s title=%q project=%s",
			admission.ID, admission.Title, admission.ProjectID)
		s.workerSvc.Submit(models.Task{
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

	// Recover stale queued tasks. The "queued" status is set by TaskThreadSend
	// for thread follow-ups that block waiting for worker slots. If the goroutine
	// crashes or times out without updating the status, the task is orphaned.
	// Reset these to "pending" so the scheduler can re-submit them.
	staleTasks, err := s.taskRepo.ListStaleQueuedTasks(ctx, staleQueuedTaskTimeout)
	if err != nil {
		applog.Infof("[scheduler] checkActiveTasks error listing stale queued tasks: %v", err)
		return
	}
	for _, task := range staleTasks {
		claimed, err := s.taskRepo.ReclaimStaleQueuedTask(ctx, task.ID, staleQueuedTaskTimeout)
		if err != nil {
			applog.Infof("[scheduler] checkActiveTasks error reclaiming stale task %s: %v", task.ID, err)
			continue
		}
		if !claimed {
			continue
		}
		applog.Infof("[scheduler] checkActiveTasks recovering stale queued task id=%s title=%q (queued for >%s)",
			task.ID, task.Title, staleQueuedTaskTimeout)
		task.Status = models.StatusPending
		if task.LegacySwarmParent() && s.swarmStarter != nil {
			applog.Infof("[scheduler] checkActiveTasks starting swarm planner for recovered stale queued task id=%s title=%q project=%s",
				task.ID, task.Title, task.ProjectID)
			if err := s.swarmStarter.StartPlanner(persistence.WithServerMaintenance(ctx), task.ID); err != nil {
				applog.Infof("[scheduler] checkActiveTasks error starting swarm planner task=%s: %v", task.ID, err)
			}
			continue
		}
		s.workerSvc.Submit(task)
	}
}

// checkWorktreeCleanup scans for merged worktrees and cleans them up automatically.
// This handles cases where branches are manually merged outside of auto-merge.
func (s *SchedulerService) checkWorktreeCleanup(ctx context.Context) {
	if s.worktreeSvc == nil {
		return
	}

	s.lastCleanupAt = time.Now()
	if err := s.worktreeSvc.CleanupMergedWorktrees(persistence.WithServerMaintenance(ctx)); err != nil {
		applog.Infof("[scheduler] checkWorktreeCleanup error: %v", err)
	}
}
