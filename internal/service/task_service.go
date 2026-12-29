package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/attachmentsession"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/pkg/filecontent"
)

var ErrDuplicateTask = errors.New("task with this name already exists in this project")
var ErrTaskTitleRequired = errors.New("task title is required")
var ErrTaskPromptRequired = errors.New("task prompt is required")
var ErrInvalidTaskPriority = errors.New("task priority must be between 1 and 4")
var ErrTaskNotFoundInProject = errors.New("task not found in project")
var ErrTaskProjectScopeRequired = errors.New("project_id is required")
var ErrTaskStillStopping = errors.New("Task is still stopping. Try again in a moment.")

var ErrActiveLaneLifecycleRouted = errors.New("task activation was routed to its lifecycle owner")
var ErrTaskCancellationSuperseded = errors.New("task cancellation was superseded by a newer run")

type TaskService struct {
	agentSavedHook                    func(*models.Agent)
	taskChainChangedHook              func(context.Context, *models.Task)
	taskInputQueuedHook               func(models.ThreadInput)
	reserveBulkDeletion               func(string) (func(), bool)
	authorizeHiddenTaskStop           func(context.Context, string) error
	stopHiddenTaskInputs              func(context.Context, string, int64) error
	videoThumbnails                   filecontent.VideoThumbnails
	computerSvc                       *ProjectComputerService
	repo                              persistence.TaskStore
	uploadsDir                        string
	workerSvc                         *WorkerService
	agentRepo                         persistence.AgentStore
	goalSvc                           *TaskGoalService
	swarmSvc                          *SwarmService
	queuedTaskThreadFollowupHook      func(context.Context, string) (bool, error)
	failedTaskThreadFollowupRetryHook func(context.Context, string) (bool, error)
	updateCategoryTaskLoader          func(context.Context, string) (*models.Task, error)
	beforePendingSessionRemoval       func(string)
	beforeActiveLaneLifecycleRoute    func()
}

func NewTaskService(repo persistence.TaskStore, _ persistence.AttachmentStore, workerSvc *WorkerService) *TaskService {
	return &TaskService{
		repo:      repo,
		workerSvc: workerSvc,
	}
}

func (s *TaskService) CancelVideoThumbnails(ids ...string) {
	s.videoThumbnails.CancelTasks(ids...)
}

func (s *TaskService) VideoThumbnail(ctx context.Context, taskID, path string) ([]byte, error) {
	return s.videoThumbnails.Get(ctx, taskID, path, func(work context.Context) error {
		task, err := s.repo.GetThreadRenderMetadata(work, taskID)
		if err != nil {
			return err
		}
		if task == nil {
			return ErrTaskNotFoundInProject
		}
		return nil
	})
}

// SetBulkDeletionReservation coordinates board cleanup with active task transfers.
func (s *TaskService) SetBulkDeletionReservation(reserve func(string) (func(), bool)) {
	s.reserveBulkDeletion = reserve
}

func (s *TaskService) SetDeletionUploadsDir(uploadsDir string) {
	s.uploadsDir = uploadsDir
}

func (s *TaskService) SetAgentRepo(agentRepo persistence.AgentStore) {
	s.agentRepo = agentRepo
}

func (s *TaskService) SetTaskGoalService(goalSvc *TaskGoalService) {
	s.goalSvc = goalSvc
}

func (s *TaskService) SetSwarmService(swarmSvc *SwarmService) {
	s.swarmSvc = swarmSvc
}

// PruneQueuedWork refreshes the worker queue after an Automation lifecycle
// transition demotes pending work without going through a task edit endpoint.
func (s *TaskService) PruneQueuedWork() {
	if s != nil && s.workerSvc != nil {
		s.workerSvc.PruneQueuedWork()
	}
}

func (s *TaskService) resumeGoalStoppedByUser(ctx context.Context, taskID string, actor string) {
	if s.goalSvc == nil || taskID == "" {
		return
	}
	goal, err := s.goalSvc.ResumeGoalStoppedByUser(ctx, taskID, actor)
	if err != nil {
		applog.Infof("[task-svc] task=%s error resuming user-stopped goal for start: %v", taskID, err)
		return
	}
	if goal != nil {
		applog.Infof("[task-svc] task=%s goal=%s resumed user-stopped goal for start", taskID, goal.GoalID)
	}
}

// resumeGoalAfterFollowup handles hooks that release the admission lock before
// returning. A newer Stop must keep its goal pause, even after cleanup finishes.
func (s *TaskService) resumeGoalAfterFollowup(ctx context.Context, taskID string) {
	unlock := persistence.LockTaskLifecycle(taskID)
	defer unlock()
	if s.workerSvc.IsCancellationRequested(taskID) {
		return
	}
	task, err := s.repo.GetByID(ctx, taskID)
	if err != nil || task == nil || task.Status == models.StatusCancelled {
		return
	}
	s.resumeGoalStoppedByUser(ctx, taskID, "user")
}

func (s *TaskService) submitActivatedTask(ctx context.Context, task models.Task, actor string) error {
	if s.workerSvc != nil {
		s.workerSvc.ClearCancellationRequested(task.ID)
	}
	s.resumeGoalStoppedByUser(ctx, task.ID, actor)
	if task.LegacySwarmParent() {
		if s.swarmSvc == nil {
			return errors.New("swarm service unavailable")
		}
		applog.Infof("[task-svc] activating swarm parent id=%s via planner start", task.ID)
		return s.swarmSvc.StartPlanner(ctx, task.ID)
	}
	if s.workerSvc == nil {
		return errors.New("worker service unavailable")
	}
	return s.workerSvc.SubmitAs(ctx, task)
}

func (s *TaskService) SetAgentSavedHook(hook func(*models.Agent)) {
	s.agentSavedHook = hook
}

func (s *TaskService) notifyAgentSaved(agent *models.Agent) {
	if s != nil && s.agentSavedHook != nil {
		s.agentSavedHook(agent)
	}
}

func (s *TaskService) SetTaskChainChangedHook(hook func(context.Context, *models.Task)) {
	s.taskChainChangedHook = hook
}

func (s *TaskService) SetTaskInputQueuedHook(hook func(models.ThreadInput)) {
	s.taskInputQueuedHook = hook
}

func (s *TaskService) notifyTaskInputQueued(input models.ThreadInput) {
	if s != nil && s.taskInputQueuedHook != nil {
		s.taskInputQueuedHook(input)
	}
}

func (s *TaskService) SetQueuedTaskThreadFollowupHook(hook func(context.Context, string) (bool, error)) {
	s.queuedTaskThreadFollowupHook = hook
}

func (s *TaskService) SetFailedTaskThreadFollowupRetryHook(hook func(context.Context, string) (bool, error)) {
	s.failedTaskThreadFollowupRetryHook = hook
}

func (s *TaskService) ListByProject(ctx context.Context, projectID, category string) ([]models.Task, error) {
	return s.ListByProjectWithSort(ctx, projectID, category, "")
}

// ListChatContextByProject returns only the task fields consumed by external
// channel Chat context. The repository projection bounds prompt text and never
// returns a row suitable for full-record updates or execution. Active terminal
// rows are normalized from the same projected metadata without full hydration.
func (s *TaskService) ListChatContextByProject(ctx context.Context, projectID string) ([]models.Task, error) {
	rows, err := s.repo.ListChatContextByProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if !chatContextRowsNeedTerminalNormalization(rows) {
		return chatContextTasksFromRows(rows), nil
	}
	if _, err := s.repo.NormalizeProjectedActiveTerminalTasks(ctx, projectID); err != nil {
		return nil, fmt.Errorf("normalizing chat context terminal tasks: %w", err)
	}
	rows, err = s.repo.ListChatContextByProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return chatContextTasksFromRows(rows), nil
}

func chatContextRowsNeedTerminalNormalization(rows []persistence.ChatTaskContextRow) bool {
	for _, row := range rows {
		if row.Category == models.CategoryActive && (row.Status == models.StatusFailed || row.Status == models.StatusCancelled) {
			return true
		}
	}
	return false
}

func chatContextTasksFromRows(rows []persistence.ChatTaskContextRow) []models.Task {
	tasks := make([]models.Task, 0, len(rows))
	for _, row := range rows {
		tasks = append(tasks, models.Task{
			ID:           row.ID,
			Title:        row.Title,
			Category:     row.Category,
			Priority:     row.Priority,
			Status:       row.Status,
			Prompt:       row.PromptPreview,
			AgentID:      row.AgentID,
			Tag:          row.Tag,
			ParentTaskID: row.ParentTaskID,
			ChainConfig:  row.ChainConfig,
		})
	}
	return tasks
}

func (s *TaskService) ListBreadcrumbSelector(ctx context.Context, projectID, search, currentID string, scheduleOnly bool, limit int) ([]models.BreadcrumbSelectorItem, error) {
	return s.repo.ListBreadcrumbSelector(ctx, projectID, search, currentID, scheduleOnly, limit)
}

func (s *TaskService) ListByProjectWithSort(ctx context.Context, projectID, category string, sortBy string) ([]models.Task, error) {
	return s.ListByProjectWithCategorySorts(ctx, projectID, category, sortBy, "")
}

func (s *TaskService) ListByProjectWithCategorySorts(ctx context.Context, projectID, category string, backlogSort string, completedSort string) ([]models.Task, error) {
	applog.Infof("[task-svc] ListByProjectWithCategorySorts project=%s category=%q backlog_sort=%s completed_sort=%s",
		projectID, category, backlogSort, completedSort)
	tasks, err := s.repo.ListByProjectWithCategorySorts(ctx, projectID, category, backlogSort, completedSort)
	if err != nil {
		applog.Infof("[task-svc] ListByProjectWithCategorySorts error: %v", err)
		return nil, err
	}
	if moved, moveErr := s.normalizeActiveTerminalTasks(ctx, tasks); moveErr != nil {
		applog.Infof("[task-svc] ListByProjectWithCategorySorts error normalizing active terminal tasks: %v", moveErr)
		return nil, moveErr
	} else if moved > 0 {
		tasks, err = s.repo.ListByProjectWithCategorySorts(ctx, projectID, category, backlogSort, completedSort)
		if err != nil {
			applog.Infof("[task-svc] ListByProjectWithCategorySorts error reloading after normalization: %v", err)
			return nil, err
		}
	}
	applog.Infof("[task-svc] ListByProjectWithCategorySorts returned %d tasks", len(tasks))
	if models.IsAggregateProject(projectID) {
		models.SortTasksWithCategorySorts(tasks, category, backlogSort, completedSort)
	}
	return tasks, nil
}

func (s *TaskService) ListBoardByProjectWithCategorySorts(ctx context.Context, projectID, category string, backlogSort string, completedSort string) ([]models.Task, error) {
	applog.Debugf("[task-svc] ListBoardByProjectWithCategorySorts project=%s category=%q backlog_sort=%s completed_sort=%s",
		projectID, category, backlogSort, completedSort)
	tasks, err := s.repo.ListBoardByProjectWithCategorySorts(ctx, projectID, category, backlogSort, completedSort)
	if err != nil {
		applog.Infof("[task-svc] ListBoardByProjectWithCategorySorts error: %v", err)
		return nil, err
	}
	if moved, moveErr := s.normalizeActiveTerminalTasks(ctx, tasks); moveErr != nil {
		applog.Infof("[task-svc] ListBoardByProjectWithCategorySorts error normalizing active terminal tasks: %v", moveErr)
		return nil, moveErr
	} else if moved > 0 {
		tasks, err = s.repo.ListBoardByProjectWithCategorySorts(ctx, projectID, category, backlogSort, completedSort)
		if err != nil {
			applog.Infof("[task-svc] ListBoardByProjectWithCategorySorts error reloading after normalization: %v", err)
			return nil, err
		}
	}
	for i := range tasks {
		s.markScheduledQueueWait(&tasks[i])
	}
	applog.Debugf("[task-svc] ListBoardByProjectWithCategorySorts returned %d tasks", len(tasks))
	if models.IsAggregateProject(projectID) {
		models.SortTasksWithCategorySorts(tasks, category, backlogSort, completedSort)
	}
	return tasks, nil
}

// ListTaskReferences returns the compact project catalog used by reference
// selectors. It preserves the board's terminal-active normalization without
// hydrating the board/detail projection.
func (s *TaskService) ListTaskReferences(ctx context.Context, projectID string) ([]persistence.TaskReference, error) {
	references, err := s.repo.ListTaskReferences(ctx, projectID)
	if err != nil {
		return nil, err
	}
	moved := 0
	for _, reference := range references {
		if reference.RestoredActive || reference.Category != models.CategoryActive ||
			(reference.Status != models.StatusFailed && reference.Status != models.StatusCancelled) {
			continue
		}
		if err := s.repo.UpdateCategory(ctx, reference.ID, models.CategoryBacklog); err != nil {
			return nil, fmt.Errorf("normalizing task reference %s: %w", reference.ID, err)
		}
		moved++
	}
	if moved == 0 {
		return references, nil
	}
	return s.repo.ListTaskReferences(ctx, projectID)
}

func (s *TaskService) BoardTask(ctx context.Context, projectID, id string) (*models.Task, error) {
	t, err := s.repo.GetBoardTaskForProject(ctx, projectID, id)
	if err != nil || t == nil {
		return t, err
	}
	if moved, err := s.normalizeActiveTerminalTasks(ctx, []models.Task{*t}); err != nil {
		return nil, err
	} else if moved != 0 {
		return s.repo.GetBoardTaskForProject(ctx, projectID, id)
	}
	s.markScheduledQueueWait(t)
	return t, nil
}

// A task queued before its schedule was added has no calendar reservation.
// Pending alone also describes an idle timer, so check the worker pool.
func (s *TaskService) markScheduledQueueWait(t *models.Task) {
	if t.Category == models.CategoryScheduled && t.Status == models.StatusPending && !t.WorkerCapacityQueued && !t.AutomationCapacityQueued && s.workerSvc != nil {
		t.WorkerCapacityQueued = s.workerSvc.hasPendingTask(t.ID)
	}
}

// A queued task can acquire a schedule after submission. In that case only
// the worker pool knows about the immediate run. Calendar and automation
// requests can also be waiting for submission in the database.
func (s *TaskService) scheduledRunPending(ctx context.Context, id string) (bool, error) {
	if s.workerSvc != nil && s.workerSvc.hasPendingTask(id) {
		return true, nil
	}
	return s.repo.HasPendingAutomationDispatch(ctx, id)
}

func (s *TaskService) normalizeActiveTerminalTasks(ctx context.Context, tasks []models.Task) (int, error) {
	moved := 0
	for _, task := range tasks {
		if task.Hidden() || task.RestoredActive || task.Category != models.CategoryActive {
			continue
		}
		if task.Status != models.StatusFailed && task.Status != models.StatusCancelled {
			continue
		}
		if err := s.repo.UpdateCategory(ctx, task.ID, models.CategoryBacklog); err != nil {
			return moved, fmt.Errorf("moving terminal active task %s to backlog: %w", task.ID, err)
		}
		moved++
	}
	return moved, nil
}

func (s *TaskService) GetByID(ctx context.Context, id string) (*models.Task, error) {
	return s.repo.GetByID(ctx, id)
}

// ValidateTaskIDsForProject preflights every selected task against the project
// before a batch category mutation can perform any side effects.
func (s *TaskService) ValidateTaskIDsForProject(ctx context.Context, projectID string, ids []string) error {
	for _, id := range ids {
		var task *models.Task
		var err error
		if models.IsAggregateProject(projectID) {
			task, err = s.repo.GetByID(ctx, id)
			if err == nil && task != nil && !models.InScope(ctx, task.ProjectID) {
				task = nil
			}
		} else {
			task, err = s.repo.GetByIDForProject(ctx, projectID, id)
		}
		if err != nil {
			return fmt.Errorf("validating task %s for project %s: %w", id, projectID, err)
		}
		pageOwned, err := s.repo.IsPageConversation(ctx, id)
		if err != nil {
			return err
		}
		if task == nil || task.Category == models.CategoryChat || pageOwned {
			return fmt.Errorf("%w: %s", ErrTaskNotFoundInProject, id)
		}
		if task.Hidden() {
			return ErrTaskHidden
		}
	}
	return nil
}

func (s *TaskService) GetThreadRenderMetadata(ctx context.Context, id string) (*models.Task, error) {
	return s.repo.GetThreadRenderMetadata(ctx, id)
}

func (s *TaskService) GetDetailActionMetadata(ctx context.Context, id string) (*models.TaskDetailActionMetadata, error) {
	return s.repo.GetDetailActionMetadata(ctx, id)
}

func (s *TaskService) Create(ctx context.Context, t *models.Task) error {
	return s.CreateWithGoal(ctx, t, "")
}

// SubmitSavedAutomationTask admits a runnable root only after its saved graph
// and Automation provenance are durable.
func (s *TaskService) SubmitSavedAutomationTask(task models.Task) {
	if s == nil || s.workerSvc == nil || task.Category != models.CategoryActive || task.Status == models.StatusBlocked || task.ParentTaskID != nil {
		return
	}
	s.workerSvc.Submit(task)
}

const defaultTaskPriority = 2

func normalizeTaskTitleAndPrompt(t *models.Task) error {
	t.Title = strings.TrimSpace(t.Title)
	t.Prompt = strings.TrimSpace(t.Prompt)
	if t.Title == "" {
		return ErrTaskTitleRequired
	}
	if t.Prompt == "" {
		return ErrTaskPromptRequired
	}
	return nil
}

func validateTaskPriority(priority int) error {
	if priority < 1 || priority > 4 {
		return ErrInvalidTaskPriority
	}
	return nil
}

func normalizeTaskCreatePriority(t *models.Task) {
	if err := validateTaskPriority(t.Priority); err != nil {
		t.Priority = defaultTaskPriority
	}
}

func (s *TaskService) CreateWithGoal(ctx context.Context, t *models.Task, objective string) error {
	return s.CreateWithGoalAndCallback(ctx, t, objective, nil)
}

// CreateWithGoalAndCallback persists a task and its optional goal before
// invoking the worker. The callback is committed atomically with the task so
// channel-specific metadata is complete before active-task admission.
func (s *TaskService) CreateWithGoalAndCallback(ctx context.Context, t *models.Task, objective string, callback func(persistence.Tx) error) error {
	if err := normalizeTaskTitleAndPrompt(t); err != nil {
		return err
	}
	var tagErr error
	t.Tag, tagErr = models.NormalizeTaskTag(string(t.Tag))
	if tagErr != nil {
		return tagErr
	}
	normalizeTaskCreatePriority(t)
	if t.Status == "" {
		t.Status = models.StatusPending
	}
	if t.Category == "" {
		t.Category = models.CategoryActive
	}
	objective = strings.TrimSpace(objective)
	if objective != "" && len(objective) > MaxTaskGoalLength {
		return ErrTaskGoalTooLong
	}
	applog.Infof("[task-svc] Create title=%q category=%s status=%s project=%s goal=%v",
		t.Title, t.Category, t.Status, t.ProjectID, objective != "")

	var goal *models.TaskGoal
	if objective != "" {
		goal = &models.TaskGoal{
			GoalID:    persistence.NewID(),
			Objective: objective,
			Status:    models.TaskGoalStatusActive,
			Reason:    "set at task creation",
		}
	}
	if t.SharedWorker() {
		// Serialize promotion and submission with Stop's role check and queue purge.
		unlock := persistence.LockTaskLifecycle(*t.ParentTaskID)
		defer unlock()
	}
	if err := s.repo.CreateWithGoalAndCallback(ctx, t, goal, callback); err != nil {
		if errors.Is(err, persistence.ErrDuplicateTask) {
			applog.Infof("[task-svc] Create duplicate task title=%q", t.Title)
			return ErrDuplicateTask
		}
		applog.Infof("[task-svc] Create error: %v", err)
		return err
	}
	applog.Infof("[task-svc] Create success id=%s", t.ID)
	if goal != nil && s.goalSvc != nil {
		s.goalSvc.publishGoalEvent(ctx, events.TaskGoalUpdated, goal)
	}

	// Auto-submit if created in Active category (blocked tasks wait for parent to activate them)
	if t.Category == models.CategoryActive && t.Status != models.StatusBlocked && s.workerSvc != nil {
		applog.Infof("[task-svc] Create auto-submitting active task id=%s to worker pool", t.ID)
		if err := s.workerSvc.SubmitAs(ctx, *t); err != nil {
			if t.SharedWorker() && t.Status == models.StatusPending {
				// The scheduler retries saved active workers. A creation error could prompt the lead to spawn a duplicate.
				applog.Infof("[task-svc] Worker %s pending scheduler retry after submission failed: %v", t.ID, err)
				return nil
			}
			if t.CreatedVia == models.TaskOriginWebhook && t.SwarmRole == "" {
				s.failWebhookStartup(ctx, t, err)
				return nil
			}
			return err
		}
	}
	return nil
}

// The webhook task has committed. Returning a creation error now would invite
// the sender to retry and create a second task, even if recording the failure fails.
func (s *TaskService) failWebhookStartup(ctx context.Context, task *models.Task, cause error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	applog.Infof("[webhook] task %s failed to start: %v", task.ID, cause)
	changed, err := s.repo.FailWebhookStartup(ctx, task.ID, "Failed to start task: "+cause.Error())
	if err != nil {
		applog.Infof("[webhook] could not record startup failure for %s: %v", task.ID, err)
	} else if changed {
		task.Status = models.StatusFailed
		if task.LegacySwarmParent() {
			task.SwarmStatus = "failed"
		}
	}
}

func (s *TaskService) Update(ctx context.Context, t *models.Task) error {
	return s.updateTask(ctx, t, s.repo.Update)
}

func (s *TaskService) UpdateChainConfig(ctx context.Context, id, config string) error {
	if err := s.requireBoardTask(ctx, id); err != nil {
		return err
	}
	return s.repo.UpdateDetailProperty(ctx, id, "chain_config", config)
}

func (s *TaskService) updateTask(ctx context.Context, t *models.Task, save func(context.Context, *models.Task) error) error {
	if err := s.requireBoardTask(ctx, t.ID); err != nil {
		return err
	}
	if err := normalizeTaskTitleAndPrompt(t); err != nil {
		return err
	}
	if err := validateTaskPriority(t.Priority); err != nil {
		return err
	}
	stored, err := s.repo.GetByID(ctx, t.ID)
	if err != nil {
		return err
	}
	if stored != nil && stored.Tag != t.Tag {
		t.Tag, err = models.NormalizeTaskTag(string(t.Tag))
		if err != nil {
			return err
		}
	}
	applog.Infof("[task-svc] Update id=%s title=%q category=%s", t.ID, t.Title, t.Category)
	if err := save(ctx, t); err != nil {
		if errors.Is(err, persistence.ErrDuplicateTask) {
			applog.Infof("[task-svc] Update duplicate task title=%q", t.Title)
			return ErrDuplicateTask
		}
		return err
	}
	return nil
}

func (s *TaskService) pauseGoalOnStop(ctx context.Context, id string) {
	if s.goalSvc != nil {
		if err := s.goalSvc.PauseActiveGoalStoppedByUser(ctx, id); err != nil && !errors.Is(err, ErrTaskGoalNotFound) {
			applog.Infof("[task-svc] pauseGoalOnStop error pausing active goal after user stop id=%s: %v", id, err)
		}
	}
}

func (s *TaskService) cancelActiveTaskWork(ctx context.Context, id string) error {
	if s.workerSvc != nil {
		s.workerSvc.MarkCancellationRequested(id)
	}
	s.pauseGoalOnStop(ctx, id)
	if s.workerSvc != nil {
		s.workerSvc.CancelRunningTask(id)
		if err := s.workerSvc.CancelQueuedTask(context.WithoutCancel(ctx), id, "Automation task was cancelled by the user"); err != nil {
			applog.Infof("[task-svc] cancelActiveTaskWork error cancelling queued Automation dispatch id=%s: %v", id, err)
			return err
		}
	}
	// Purge the old queue before making the task eligible for a manual rerun.
	// A task-ID-only purge after this status update could remove new work.
	if err := s.repo.UpdateStatus(ctx, id, models.StatusCancelled); err != nil {
		applog.Infof("[task-svc] cancelActiveTaskWork error marking active task cancelled id=%s: %v", id, err)
		return err
	}
	return nil
}

func (s *TaskService) MoveTasksToActiveLane(ctx context.Context, projectID string, moves []persistence.ActiveLaneTaskMove, status models.TaskStatus) error {
	if s.workerSvc == nil {
		return errors.New("worker service unavailable")
	}
	// Hold each task's admission gate from the durable board move through worker
	// submission. Otherwise an older Stop can purge a newly submitted rerun.
	ids := make([]string, 0, len(moves))
	seen := make(map[string]bool, len(moves))
	for _, move := range moves {
		if !seen[move.ID] {
			ids = append(ids, move.ID)
			seen[move.ID] = true
		}
	}
	sort.Strings(ids)
	unlocks := make([]func(), 0, len(ids))
	for _, id := range ids {
		unlocks = append(unlocks, persistence.LockTaskLifecycle(id))
	}
	release := func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
		unlocks = nil
	}
	defer release()
	for _, move := range moves {
		if s.workerSvc.IsTaskStopping(move.ID) {
			return ErrTaskStillStopping
		}
	}
	// A committed Active move is recoverable by the scheduler even if worker
	// submission fails. Authorize the whole selection before making it runnable.
	if s.workerSvc.runIdentities != nil {
		var err error
		ctx, err = s.workerSvc.submissionContext(ctx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			task, err := s.repo.GetByID(ctx, id)
			if err != nil {
				return err
			}
			if task == nil || (!models.IsAggregateProject(projectID) && task.ProjectID != projectID) {
				return ErrTaskNotFoundInProject
			}
			if err := s.workerSvc.checkRunPermission(ctx, *task); err != nil {
				return err
			}
		}
	}
	admissions, err := s.repo.MoveTasksToActiveLane(ctx, projectID, moves, status)
	if errors.Is(err, persistence.ErrActiveLaneLifecycleOwned) && len(moves) == 1 {
		release() // lifecycle routing can reenter RunTask for this task
		move := moves[0]
		routeCtx := persistence.WithActiveLaneExpectedState(ctx, move)
		if s.beforeActiveLaneLifecycleRoute != nil {
			s.beforeActiveLaneLifecycleRoute()
		}
		var routeErr error
		if selected, ok := persistence.TaskVisibilitySelection(ctx); ok && selected.ID == move.ID && selected.Hidden() {
			routeErr = s.routeActiveTask(routeCtx, &selected)
		} else if move.ExpectedCategory == models.CategoryActive || move.ExpectedStatus == models.StatusFailed {
			routeErr = s.RunTask(routeCtx, move.ID)
		} else {
			routeErr = s.UpdateCategory(routeCtx, move.ID, models.CategoryActive)
		}
		if routeErr != nil {
			return routeErr
		}
		return ErrActiveLaneLifecycleRouted
	}
	if err != nil {
		return err
	}
	for _, admission := range admissions {
		task := admission.Task
		s.workerSvc.ClearCancellationRequested(task.ID)
		s.resumeGoalStoppedByUser(ctx, task.ID, "user")
		if status == models.StatusRunning {
			s.workerSvc.SubmitReserved(task, admission.ExecutionID)
		} else {
			if err := s.workerSvc.SubmitAs(ctx, task); err != nil {
				return err
			}
		}
	}
	return nil
}

// Admit pending work through its owner instead of replaying the original task.
func (s *TaskService) routeActiveTask(ctx context.Context, task *models.Task) error {
	id := task.ID
	if s.queuedTaskThreadFollowupHook != nil {
		handled, hookErr := s.queuedTaskThreadFollowupHook(ctx, id)
		if hookErr != nil {
			return hookErr
		}
		if handled {
			s.resumeGoalAfterFollowup(ctx, id)
			return nil
		}
	}
	if s.failedTaskThreadFollowupRetryHook != nil {
		handled, hookErr := s.failedTaskThreadFollowupRetryHook(ctx, id)
		if hookErr != nil {
			return hookErr
		}
		if handled {
			s.resumeGoalAfterFollowup(ctx, id)
			return nil
		}
	}
	if task.LegacySwarmParent() && s.swarmSvc != nil {
		if startErr := s.swarmSvc.StartPlanner(ctx, id); startErr != nil {
			return startErr
		}
		s.resumeGoalAfterFollowup(ctx, id)
		return nil
	}
	return fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, id)
}

func (s *TaskService) UpdateCategory(ctx context.Context, id string, category models.TaskCategory) error {
	if err := s.requireBoardTask(ctx, id); err != nil {
		return err
	}
	ctx = s.workerSvc.TaskActivationContext(ctx)
	unlock := persistence.LockTaskLifecycle(id)
	release := func() {
		if unlock != nil {
			unlock()
			unlock = nil
		}
	}
	defer release()
	if category == models.CategoryActive {
		if err := persistence.CheckTaskActivation(ctx, id); err != nil {
			return err
		}
	}
	applog.Infof("[task-svc] UpdateCategory id=%s -> %s", id, category)
	var previousTask *models.Task
	var err error
	previousTask, err = s.repo.GetByID(ctx, id)
	if err != nil {
		applog.Infof("[task-svc] UpdateCategory error fetching previous task state: %v", err)
		return err
	}
	if previousTask != nil && previousTask.Hidden() {
		return ErrTaskHidden
	}
	if category != models.CategoryActive && previousTask != nil && previousTask.SwarmRole == models.SwarmRoleParent && s.swarmSvc != nil {
		// Keep child callbacks out from the board write through cancellation.
		// Refresh after acquiring the gate: a callback may have finished while
		// we waited, changing whether this parent still has cancellable work.
		s.swarmSvc.orchestration.Lock()
		defer s.swarmSvc.orchestration.Unlock()
		previousTask, err = s.repo.GetByID(ctx, id)
		if err != nil {
			return err
		}
	}
	if _, guarded := persistence.ActiveLaneExpectedState(ctx, id); guarded && category == models.CategoryActive {
		release()
		if previousTask == nil {
			return fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, id)
		}
		return s.routeActiveTask(ctx, previousTask)
	}
	rollbackActivation := func(activationErr error) error {
		if category != models.CategoryActive || previousTask == nil || errors.Is(activationErr, ErrTaskStillStopping) {
			return activationErr
		}
		// Never restore an old snapshot over a Stop that won admission.
		if unlock == nil {
			unlock = persistence.LockTaskLifecycle(id)
		}
		if err := persistence.CheckTaskActivation(ctx, id); err != nil {
			return errors.Join(activationErr, err)
		}
		rollbackCtx := context.WithoutCancel(ctx)
		if err := s.repo.RestoreBoardState(rollbackCtx, *previousTask); err != nil {
			return errors.Join(activationErr, fmt.Errorf("restoring task board state: %w", err))
		}
		applog.Infof("[task-svc] UpdateCategory rolled back failed activation id=%s category=%s status=%s", id, previousTask.Category, previousTask.Status)
		return activationErr
	}
	moveCtx := ctx
	if _, selected := persistence.TaskVisibilitySelection(ctx); !selected && previousTask != nil && previousTask.Category != category {
		// Recheck schedule ownership and visibility in the board write transaction.
		moveCtx = persistence.WithTaskVisibilitySelection(ctx, previousTask)
	}
	if err := s.repo.UpdateCategory(moveCtx, id, category); err != nil {
		applog.Infof("[task-svc] UpdateCategory error: %v", err)
		return err
	}
	taskLoader := s.repo.GetByID
	if s.updateCategoryTaskLoader != nil {
		taskLoader = s.updateCategoryTaskLoader
	}
	task, err := taskLoader(ctx, id)
	if err != nil {
		applog.Infof("[task-svc] UpdateCategory error fetching task: %v", err)
		return rollbackActivation(err)
	}
	if task == nil {
		return nil
	}
	if category == models.CategoryActive && previousTask != nil && previousTask.Category == models.CategoryActive &&
		(previousTask.Status == models.StatusPending || previousTask.Status == models.StatusQueued || previousTask.Status == models.StatusRunning) {
		applog.Infof("[task-svc] UpdateCategory active no-op id=%s status=%s", id, previousTask.Status)
		return nil
	}

	// If moved AWAY from a runnable category while running or queued, cancel
	// the execution to release project/model capacity or abort the queued wait.
	// Pending work also has to be removed from the worker queue; Automation
	// pending dispatches are cancelled durably by CancelQueuedTask.
	isCancellableSwarmParent := previousTask != nil && previousTask.SwarmRole == models.SwarmRoleParent && models.TaskIsUserCancellable(previousTask)
	isCancellableRunnableWork := previousTask != nil && previousTask.Category != category &&
		(previousTask.Category == models.CategoryActive || previousTask.Category == models.CategoryScheduled) &&
		(isCancellableSwarmParent || previousTask.Status == models.StatusRunning || previousTask.Status == models.StatusQueued || (previousTask.Status == models.StatusPending && models.IsSwarmChildRole(previousTask.SwarmRole)))
	isPendingRunnableWork := previousTask != nil && previousTask.Status == models.StatusPending &&
		(previousTask.Category == models.CategoryActive || previousTask.Category == models.CategoryScheduled)
	if category != models.CategoryActive && isCancellableRunnableWork {
		applog.Infof("[task-svc] UpdateCategory cancelling runnable task id=%s status=%s (moved to %s)", id, previousTask.Status, category)
		if isCancellableSwarmParent && s.swarmSvc != nil {
			// Both gates are held from before the board write.
			if err := s.swarmSvc.cancelSwarmUnderOrchestrationLock(ctx, id); err != nil {
				return err
			}
		}
		if err := s.cancelActiveTaskWork(ctx, id); err != nil {
			return err
		}
		if s.swarmSvc != nil && models.IsSwarmChildRole(previousTask.SwarmRole) {
			// Release the child gate before taking the parent gate in finalization.
			if previousTask.SharedWorker() {
				release()
			}
			if err := s.swarmSvc.OnChildCompleted(ctx, id); err != nil {
				applog.Infof("[task-svc] UpdateCategory error notifying swarm child cancellation id=%s: %v", id, err)
				return err
			}
		}
		applog.Infof("[task-svc] UpdateCategory cancelled runnable task id=%s and kept requested category=%s", id, category)
	}
	if category != models.CategoryActive && !isCancellableRunnableWork && isPendingRunnableWork && s.workerSvc != nil {
		if err := s.workerSvc.CancelQueuedTask(context.WithoutCancel(ctx), id, "Automation task was moved out of a runnable category"); err != nil {
			applog.Infof("[task-svc] UpdateCategory error cancelling queued Automation dispatch id=%s: %v", id, err)
			return err
		}
	}
	// If moved to Active, prefer a pending task-thread follow-up over rerunning the original prompt.
	// ClaimTask provides atomic guard against double execution for normal task runs.
	if category == models.CategoryActive {
		release()
		if s.queuedTaskThreadFollowupHook != nil {
			handled, err := s.queuedTaskThreadFollowupHook(ctx, id)
			if err != nil {
				applog.Infof("[task-svc] UpdateCategory queued task-thread follow-up promotion failed id=%s: %v", id, err)
				return rollbackActivation(err)
			}
			if handled {
				s.resumeGoalAfterFollowup(ctx, id)
				applog.Infof("[task-svc] UpdateCategory promoted queued task-thread follow-up id=%s", id)
				return nil
			}
		}
		if s.failedTaskThreadFollowupRetryHook != nil {
			handled, err := s.failedTaskThreadFollowupRetryHook(ctx, id)
			if err != nil {
				applog.Infof("[task-svc] UpdateCategory failed task-thread follow-up retry failed id=%s: %v", id, err)
				return rollbackActivation(err)
			}
			if handled {
				s.resumeGoalAfterFollowup(ctx, id)
				applog.Infof("[task-svc] UpdateCategory retried failed task-thread follow-up id=%s", id)
				return nil
			}
		}
		applog.Infof("[task-svc] UpdateCategory resetting status to pending and activating id=%s (was %s)", id, task.Status)
		unlock = persistence.LockTaskLifecycle(id)
		if err := persistence.CheckTaskActivation(ctx, id); err != nil {
			return err
		}
		// Category editing and follow-up hooks ran outside the gate. A Stop may
		// have completed meanwhile, so restore Active from current durable state
		// before submitting this deliberate manual activation.
		task, err = s.repo.GetByID(ctx, id)
		if err != nil || task == nil {
			if err == nil {
				err = fmt.Errorf("task not found: %s", id)
			}
			return rollbackActivation(err)
		}
		if task.Category != models.CategoryActive {
			if err := s.repo.UpdateCategory(ctx, id, models.CategoryActive); err != nil {
				return rollbackActivation(err)
			}
			task.Category = models.CategoryActive
		}
		if err := s.repo.UpdateStatus(ctx, id, models.StatusPending); err != nil {
			return rollbackActivation(err)
		}
		task.Status = models.StatusPending
		if err := s.submitActivatedTask(ctx, *task, "user"); err != nil {
			return rollbackActivation(err)
		}
		return nil
	}
	return nil
}

func (s *TaskService) UpdateStatus(ctx context.Context, id string, status models.TaskStatus) error {
	applog.Infof("[task-svc] UpdateStatus id=%s -> %s", id, status)
	if status == models.StatusRunning {
		applog.Infof("[task-svc] UpdateStatus routing running request through worker admission id=%s", id)
		return s.RunTask(ctx, id)
	}
	if status == models.StatusPending {
		unlock := persistence.LockTaskLifecycle(id)
		defer unlock()
		if s.workerSvc.IsTaskStopping(id) {
			return ErrTaskStillStopping
		}
		task, err := s.repo.GetByID(ctx, id)
		if err != nil {
			return err
		}
		if task != nil && task.Hidden() {
			return ErrTaskHidden
		}
	}
	if err := s.repo.UpdateStatus(ctx, id, status); err != nil {
		applog.Infof("[task-svc] UpdateStatus error: %v", err)
		return err
	}
	if status == models.StatusPending {
		task, err := s.repo.GetByID(ctx, id)
		if err != nil {
			applog.Infof("[task-svc] UpdateStatus error fetching task: %v", err)
			return err
		}
		if task != nil && (task.Category == models.CategoryActive || task.Category == models.CategoryScheduled) && s.workerSvc != nil {
			s.workerSvc.ClearCancellationRequested(id)
		}
		if task != nil && task.Category == models.CategoryActive {
			if status == models.StatusPending {
				applog.Infof("[task-svc] UpdateStatus activating pending active task id=%s", id)
				return s.submitActivatedTask(ctx, *task, "user")
			}
			s.resumeGoalStoppedByUser(ctx, id, "user")
		}
	}
	return nil
}

// DeleteWithResult reports whether the task was committed as deleted even
// when a subsequent file or desktop cleanup operation failed.
func (s *TaskService) DeleteWithResult(ctx context.Context, id string) (bool, error) {
	applog.Infof("[task-svc] Delete id=%s", id)
	ids, err := s.deleteTask(ctx, id, "", "")
	return len(ids) > 0, err
}

// DeleteObservedTask skips tasks whose project, category, or status changed since selection.
func (s *TaskService) DeleteObservedTask(ctx context.Context, task *models.Task) error {
	if task == nil || strings.TrimSpace(task.ProjectID) == "" {
		return ErrTaskProjectScopeRequired
	}
	_, err := s.deleteTask(ctx, task.ID, task.ProjectID, task.Category, task)
	return err
}

func (s *TaskService) validateDeletion(manifest persistence.TaskDeletionManifest) error {
	if len(manifest.PendingUploadSessionIDs) > 0 && strings.TrimSpace(s.uploadsDir) == "" {
		return errors.New("uploads directory is not configured for pending upload cleanup")
	}
	return nil
}

func (s *TaskService) cancelDeletionTasks(taskIDs []string) {
	if s.workerSvc != nil {
		for _, taskID := range taskIDs {
			s.workerSvc.CancelRunningTask(taskID)
		}
	}
}

func (s *TaskService) cleanupDeletedProjectRuntime(ctx context.Context, taskIDs []string) error {
	if s.workerSvc == nil {
		return nil
	}
	var cleanupErrors []error
	for _, taskID := range taskIDs {
		s.workerSvc.CancelRunningTask(taskID)
		if err := s.workerSvc.cancelQueuedTask(context.WithoutCancel(ctx), taskID, "Project deleted", true); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("canceling queued task %s after project deletion: %w", taskID, err))
		}
	}
	return errors.Join(cleanupErrors...)
}

func (s *TaskService) prepareDeletion(manifest persistence.TaskDeletionManifest, taskIDs []string) error {
	if err := s.validateDeletion(manifest); err != nil {
		return err
	}
	s.cancelDeletionTasks(taskIDs)
	return nil
}

// ChecklistDirectory uses the owning server's upload root, including during moves.
func (s *TaskService) ChecklistDirectory(taskID string) string {
	return filepath.Join(s.uploadsDir, taskID, "checklist")
}

func (s *TaskService) cleanupChecklistFiles(ids []string) error {
	if s.uploadsDir == "" {
		return nil
	}
	var failures []error
	for _, id := range ids {
		if remoteid.IsEntityID(id) {
			if err := os.RemoveAll(s.ChecklistDirectory(id)); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

func (s *TaskService) cleanupDeletionFiles(manifest persistence.TaskDeletionManifest) error {
	var cleanupErrors []error
	removeFile := func(kind, path string) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			applog.Infof("[task-svc] deletion cleanup error removing %s %s: %v", kind, path, err)
			cleanupErrors = append(cleanupErrors, fmt.Errorf("removing %s %s: %w", kind, path, err))
		} else {
			filecontent.RemoveVideoThumbnail(path)
		}
	}
	for _, path := range manifest.GeneratedPreviewSources {
		filecontent.RemoveVideoThumbnail(path)
	}
	for _, path := range manifest.TaskAttachmentPaths {
		removeFile("attachment", path)
	}
	for _, path := range manifest.ExecutionAttachmentPaths {
		removeFile("execution attachment", path)
	}
	for _, sessionID := range manifest.PendingUploadSessionIDs {
		path := filepath.Join(s.uploadsDir, "chat", "pending", sessionID)
		unlockSession := attachmentsession.Lock(sessionID)
		if s.beforePendingSessionRemoval != nil {
			s.beforePendingSessionRemoval(sessionID)
		}
		removeErr := os.RemoveAll(path)
		unlockSession()
		if removeErr != nil {
			applog.Infof("[task-svc] deletion cleanup error removing pending uploads %s: %v", path, removeErr)
			cleanupErrors = append(cleanupErrors, fmt.Errorf("removing pending uploads %s: %w", path, removeErr))
		}
	}
	return errors.Join(cleanupErrors...)
}

func (s *TaskService) deleteTask(ctx context.Context, id, projectID string, category models.TaskCategory, observed ...*models.Task) ([]string, error) {
	// Category and observed-state deletes come from bulk actions. Reserve each
	// task separately before touching its runtime or database state.
	if projectID != "" && s.reserveBulkDeletion != nil {
		release, ok := s.reserveBulkDeletion(id)
		if !ok {
			return nil, nil
		}
		defer release()
	}
	computerProjectID := ""
	if s.computerSvc != nil {
		if task, err := s.repo.GetByID(ctx, id); err == nil && task != nil {
			computerProjectID = task.ProjectID
		}
	}
	prepareDelete := func(manifest persistence.TaskDeletionManifest) error {
		taskIDs := append([]string{id}, manifest.SwarmChildTaskIDs...)
		return s.prepareDeletion(manifest, taskIDs)
	}
	var (
		manifest persistence.TaskDeletionManifest
		deleted  bool
		err      error
	)
	if len(observed) > 0 && observed[0] != nil {
		manifest, deleted, err = s.repo.DeleteWithCleanupManifestIfObserved(ctx, observed[0], prepareDelete)
	} else if projectID == "" && category == "" {
		manifest, deleted, err = s.repo.DeleteWithCleanupManifest(ctx, id, prepareDelete)
	} else {
		manifest, deleted, err = s.repo.DeleteWithCleanupManifestIfCategory(ctx, id, projectID, category, prepareDelete)
	}
	if err != nil || !deleted {
		return nil, err
	}

	return s.finishTaskDeletion(ctx, id, computerProjectID, manifest)
}

func (s *TaskService) finishTaskDeletion(ctx context.Context, id, computerProjectID string, manifest persistence.TaskDeletionManifest) ([]string, error) {
	deletedIDs := manifest.TaskIDs
	if len(deletedIDs) == 0 {
		deletedIDs = []string{id}
	}
	if len(deletedIDs) > 1 && s.workerSvc != nil {
		// Running tasks were cancelled before commit. Prune queued swarm work
		// only after commit because dispatch rechecks task state in SQLite.
		s.workerSvc.PruneQueuedWork()
	}
	s.videoThumbnails.CancelTasks(deletedIDs...)
	var computerCleanupErrors []error
	if computerProjectID != "" && s.computerSvc != nil {
		for _, taskID := range append([]string{id}, manifest.SwarmChildTaskIDs...) {
			if err := s.computerSvc.CloseTaskDesktop(ctx, computerProjectID, taskID); err != nil {
				computerCleanupErrors = append(computerCleanupErrors, fmt.Errorf("desktop cleanup failed: %w", err))
			}
		}
	}
	// The transaction reserves the sole database connection from cleanup capture
	// through deletion. A concurrent upload metadata write therefore either lands
	// in the manifest first or fails after the task rows disappear and rolls back
	// its newly published file. Filesystem and git work remain outside SQLite.
	if err := s.cleanupChecklistFiles(deletedIDs); err != nil {
		computerCleanupErrors = append(computerCleanupErrors, err)
	}
	if err := s.cleanupDeletionFiles(manifest); err != nil {
		computerCleanupErrors = append(computerCleanupErrors, err)
	}
	if err := errors.Join(computerCleanupErrors...); err != nil {
		return deletedIDs, fmt.Errorf("task deleted but %w", err)
	}

	applog.Infof("[task-svc] Delete success id=%s (deleted %d task attachments, %d execution attachments, %d pending upload sessions)", id, len(manifest.TaskAttachmentPaths), len(manifest.ExecutionAttachmentPaths), len(manifest.PendingUploadSessionIDs))
	return deletedIDs, nil
}

func (s *TaskService) RunTask(ctx context.Context, id string) error {
	if err := s.requireBoardTask(ctx, id); err != nil {
		return err
	}
	ctx = s.workerSvc.TaskActivationContext(ctx)
	applog.Infof("[task-svc] RunTask id=%s", id)
	task, err := s.repo.GetByID(ctx, id)
	if err != nil {
		applog.Infof("[task-svc] RunTask error fetching: %v", err)
		return err
	}
	if task == nil {
		applog.Infof("[task-svc] RunTask not found id=%s", id)
		return fmt.Errorf("task not found: %s", id)
	}
	if task.Hidden() {
		return ErrTaskHidden
	}
	// Use board activation for shared workers. It checks capacity atomically
	// when setting pending and restores the previous lane on rejection.
	if task.SharedWorker() {
		return s.UpdateCategory(ctx, id, models.CategoryActive)
	}
	if _, guarded := persistence.ActiveLaneExpectedState(ctx, id); guarded {
		return s.routeActiveTask(ctx, task)
	}
	if s.queuedTaskThreadFollowupHook != nil {
		handled, err := s.queuedTaskThreadFollowupHook(ctx, id)
		if err != nil {
			applog.Infof("[task-svc] RunTask queued task-thread follow-up promotion failed id=%s: %v", id, err)
			return err
		}
		if handled {
			s.resumeGoalAfterFollowup(ctx, id)
			applog.Infof("[task-svc] RunTask promoted queued task-thread follow-up id=%s", id)
			return nil
		}
	}
	if s.failedTaskThreadFollowupRetryHook != nil {
		handled, err := s.failedTaskThreadFollowupRetryHook(ctx, id)
		if err != nil {
			applog.Infof("[task-svc] RunTask failed task-thread follow-up retry failed id=%s: %v", id, err)
			return err
		}
		if handled {
			s.resumeGoalAfterFollowup(ctx, id)
			applog.Infof("[task-svc] RunTask retried failed task-thread follow-up id=%s", id)
			return nil
		}
	}

	// Move to active category if not already active (e.g., task is in backlog).
	// This must happen before submission so the UI reflects the move immediately.
	unlock := persistence.LockTaskLifecycle(id)
	defer unlock()
	if err := persistence.CheckTaskActivation(ctx, id); err != nil {
		return err
	}
	// The task may have changed while the hook and model selection ran. Reload it
	// under the same gate that protects cancellation's callback and queue purge.
	task, err = s.repo.GetByID(ctx, id)
	if err != nil || task == nil {
		if err == nil {
			err = fmt.Errorf("task not found: %s", id)
		}
		return err
	}
	if task.Hidden() {
		return ErrTaskHidden
	}
	if task.Category != models.CategoryActive && task.Category != models.CategoryScheduled {
		if err := s.repo.UpdateCategory(ctx, id, models.CategoryActive); err != nil {
			applog.Infof("[task-svc] RunTask error updating category: %v", err)
			return fmt.Errorf("update category: %w", err)
		}
		task.Category = models.CategoryActive
	}

	if task.Category == models.CategoryScheduled && !task.LegacySwarmParent() {
		if s.workerSvc == nil {
			return errors.New("worker service unavailable")
		}
		if s.workerSvc.runIdentities != nil {
			ctx, err = s.workerSvc.submissionContext(ctx)
			if err != nil {
				return err
			}
			if err := s.workerSvc.checkRunPermission(ctx, *task); err != nil {
				return err
			}
		}
		admission, err := s.repo.ReserveScheduledRun(ctx, id)
		if err != nil || admission == nil {
			return err
		}
		s.workerSvc.ClearCancellationRequested(id)
		s.resumeGoalStoppedByUser(ctx, id, "user")
		s.workerSvc.SubmitReserved(admission.Task, admission.ExecutionID)
		return nil
	}

	updated, err := s.repo.SetPendingIfNotRunningOrQueued(ctx, id)
	if err != nil {
		applog.Infof("[task-svc] RunTask guarded pending update error: %v", err)
		return fmt.Errorf("set pending with guard: %w", err)
	}
	if !updated {
		applog.Infof("[task-svc] RunTask no-op id=%s current_status=%s (already running/queued)", id, task.Status)
		return nil
	}

	applog.Infof("[task-svc] RunTask activating id=%s title=%q", id, task.Title)
	task.Status = models.StatusPending
	return s.submitActivatedTask(ctx, *task, "user")
}

func (s *TaskService) CancelTask(ctx context.Context, id string) error {
	observed, cutoff, err := s.ObserveTaskCancellation(ctx, id)
	if err != nil {
		return err
	}
	if observed == nil {
		return fmt.Errorf("task not found: %s", id)
	}
	return s.CancelTaskObserved(ctx, observed, cutoff)
}

// ObserveTaskCancellation captures task state and execution admission under
// one gate. Splitting these reads can pair an old running task with a newer
// follow-up's history cutoff, allowing the older Stop to cancel that turn.
func (s *TaskService) ObserveTaskCancellation(ctx context.Context, id string) (*models.Task, int64, error) {
	unlock := persistence.LockTaskLifecycle(id)
	defer unlock()
	observed, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	if observed == nil {
		return nil, 0, nil
	}
	cutoff, err := s.repo.TaskExecutionHistoryCutoff(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	if observed.Category == models.CategoryScheduled && observed.Status == models.StatusPending {
		observed.WorkerCapacityQueued, err = s.scheduledRunPending(ctx, id)
		if err != nil {
			return nil, 0, err
		}
	}
	return observed, cutoff, nil
}

// CancelTaskObserved stops only the run observed by the caller. A later
// follow-up must not inherit an older Stop's callback, status or queue purge.
func (s *TaskService) CancelTaskObserved(ctx context.Context, observed *models.Task, cutoff int64) error {
	return s.CancelTaskObservedWithPending(ctx, observed, cutoff, nil)
}

// CancelTaskObservedWithPending performs any pending-input sweep only after
// confirming that the observed run still owns this task. Queued task-thread
// admissions share the same gate, so a new follow-up cannot enter the sweep.
func (s *TaskService) CancelTaskObservedWithPending(ctx context.Context, observed *models.Task, cutoff int64, cancelPending func() error) error {
	if observed == nil {
		return fmt.Errorf("task not found")
	}
	id := observed.ID
	unlock := persistence.LockTaskLifecycle(id)
	defer unlock()
	currentCutoff, err := s.repo.TaskExecutionHistoryCutoff(ctx, id)
	if err != nil {
		return err
	}
	current, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if current == nil {
		return fmt.Errorf("task not found: %s", id)
	}
	if currentCutoff > cutoff || current.Status != observed.Status {
		return ErrTaskCancellationSuperseded
	}
	// The first worker can promote the same running turn after Stop observed it.
	if current.SwarmRole == models.SwarmRoleParent && current.SwarmStatus == models.DynamicSwarm && s.swarmSvc != nil {
		return s.swarmSvc.cancelSwarmObservedLocked(ctx, observed, current, cancelPending)
	}
	if cancelPending != nil {
		if s.workerSvc != nil {
			s.workerSvc.MarkCancellationRequested(id)
		}
		if err := cancelPending(); err != nil {
			applog.Infof("[task-svc] CancelTask pending input sweep task=%s: %v", id, err)
		}
	}
	return s.cancelTaskLocked(ctx, id)
}

func (s *TaskService) cancelTaskLocked(ctx context.Context, id string) error {
	applog.Infof("[task-svc] CancelTask id=%s", id)
	task, err := s.repo.GetByID(ctx, id)
	if err != nil {
		applog.Infof("[task-svc] CancelTask error fetching: %v", err)
		return err
	}
	if task == nil {
		applog.Infof("[task-svc] CancelTask not found id=%s", id)
		return fmt.Errorf("task not found: %s", id)
	}
	pendingDispatch := false
	if task.Status == models.StatusPending && task.Category == models.CategoryScheduled {
		pendingDispatch, err = s.scheduledRunPending(ctx, id)
		if err != nil {
			applog.Infof("[task-svc] CancelTask error checking Automation dispatch id=%s: %v", id, err)
			return err
		}
	}
	if task.Status != models.StatusRunning && task.Status != models.StatusQueued &&
		!(task.Status == models.StatusPending && (task.Category == models.CategoryActive || pendingDispatch)) {
		applog.Infof("[task-svc] CancelTask task not cancellable id=%s status=%s category=%s", id, task.Status, task.Category)
		return fmt.Errorf("task is not running, queued, or active pending")
	}

	return s.cancelToBacklogLocked(ctx, id)
}

func (s *TaskService) cancelToBacklogLocked(ctx context.Context, id string) error {
	// Kill the running CLI process or cancel a queued follow-up waiting for a worker slot.
	// This must happen BEFORE updating the DB status so the worker/handler sees
	// context.Canceled and marks the execution as cancelled (not failed).
	if err := s.cancelActiveTaskWork(ctx, id); err != nil {
		return err
	}

	// Move cancelled tasks to backlog so they remain visible in the kanban board
	// and can be re-run later. Status stays "cancelled" to reflect what happened.
	moved, err := s.repo.MoveCancelledToBacklogIfStillCancelled(ctx, id)
	if err != nil {
		applog.Infof("[task-svc] CancelTask error moving to backlog: %v", err)
		return fmt.Errorf("move cancelled task to backlog: %w", err)
	}
	if moved {
		applog.Infof("[task-svc] CancelTask moved to backlog id=%s", id)
	} else {
		applog.Infof("[task-svc] CancelTask preserved reactivated task id=%s", id)
	}

	applog.Infof("[task-svc] CancelTask success id=%s", id)
	return nil
}

func (s *TaskService) CountByProjectAndCategory(ctx context.Context, projectID string) (map[string]int, error) {
	return s.repo.CountByProjectAndCategory(ctx, projectID)
}

func (s *TaskService) MoveCompletedActiveToCompleted(ctx context.Context, projectID string) (int, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return 0, ErrTaskProjectScopeRequired
	}
	applog.Infof("[task-svc] MoveCompletedActiveToCompleted project=%s", projectID)
	count, err := s.repo.MoveCompletedActiveToCompleted(ctx, projectID)
	if err != nil {
		applog.Infof("[task-svc] MoveCompletedActiveToCompleted error: %v", err)
		return 0, err
	}
	applog.Infof("[task-svc] MoveCompletedActiveToCompleted moved %d tasks", count)
	return count, nil
}

func (s *TaskService) DeleteAllCompleted(ctx context.Context, projectID string) (int, error) {
	return s.deleteAllByCategory(ctx, projectID, models.CategoryCompleted)
}

func (s *TaskService) DeleteAllBacklog(ctx context.Context, projectID string) (int, error) {
	return s.deleteAllByCategory(ctx, projectID, models.CategoryBacklog)
}

func (s *TaskService) DeleteAllChat(ctx context.Context, projectID string) (int, error) {
	return s.deleteAllByCategory(ctx, projectID, models.CategoryChat)
}

func (s *TaskService) deleteAllByCategory(ctx context.Context, projectID string, category models.TaskCategory) (int, error) {
	applog.Infof("[task-svc] delete all category=%s project=%s", category, projectID)
	tasks, err := s.repo.ListByProject(ctx, projectID, string(category))
	if err != nil {
		return 0, fmt.Errorf("listing %s tasks: %w", category, err)
	}

	var deletionErrors []error
	removed := make(map[string]bool)
	for _, task := range tasks {
		// Grouped children belong to their lead, even across board categories.
		if task.ParentTaskID != nil && models.IsSwarmChildRole(task.SwarmRole) {
			continue
		}
		ids, deleteErr := s.deleteTask(ctx, task.ID, task.ProjectID, category)
		for _, id := range ids {
			removed[id] = true
		}
		if deleteErr != nil {
			deletionErrors = append(deletionErrors, fmt.Errorf("deleting task %s: %w", task.ID, deleteErr))
		}
	}
	// Count cascaded deletions only within the original category, in either order.
	deleted := 0
	for _, task := range tasks {
		if removed[task.ID] {
			deleted++
		}
	}
	if err := errors.Join(deletionErrors...); err != nil {
		return deleted, err
	}
	applog.Infof("[task-svc] deleted %d category=%s tasks for project=%s", deleted, category, projectID)
	return deleted, nil
}

func (s *TaskService) ActivateAllBacklog(ctx context.Context, projectID string) (int, error) {
	applog.Infof("[task-svc] ActivateAllBacklog called for project=%s", projectID)

	// Update all backlog tasks to active category with pending status
	count, err := s.repo.ActivateAllBacklog(ctx, projectID)
	if err != nil {
		applog.Infof("[task-svc] ActivateAllBacklog error: %v", err)
		return 0, err
	}

	// Submit the activated tasks to the worker pool
	if count > 0 {
		activeTasks, err := s.repo.ListByProject(ctx, projectID, string(models.CategoryActive))
		if err != nil {
			applog.Infof("[task-svc] ActivateAllBacklog error listing active tasks: %v", err)
			// Don't fail the operation if we can't list tasks for submission
		} else {
			for _, task := range activeTasks {
				if task.Status == models.StatusPending {
					if err := s.submitActivatedTask(ctx, task, "user"); err != nil {
						applog.Infof("[task-svc] ActivateAllBacklog error activating task %s: %v", task.ID, err)
					}
				}
			}
		}
	}

	applog.Infof("[task-svc] ActivateAllBacklog activated %d tasks for project %s", count, projectID)
	return count, nil
}

func (s *TaskService) GetTasksWithSchedulesByProject(ctx context.Context, projectID string) ([]persistence.TaskWithSchedule, error) {
	applog.Infof("[task-svc] GetTasksWithSchedulesByProject project=%s", projectID)
	tasks, err := s.repo.ListWithSchedulesByProject(ctx, projectID)
	if err != nil {
		applog.Infof("[task-svc] GetTasksWithSchedulesByProject error: %v", err)
		return nil, err
	}
	applog.Infof("[task-svc] GetTasksWithSchedulesByProject returned %d tasks", len(tasks))
	return tasks, nil
}

func (s *TaskService) ReorderTaskRelative(ctx context.Context, taskID, anchorID string, before bool, projectScope string) error {
	return s.repo.ReorderTaskRelative(ctx, taskID, anchorID, before, projectScope)
}

func (s *TaskService) ReorderTask(ctx context.Context, taskID string, newPosition int, projectScope ...string) error {
	applog.Infof("[task-svc] ReorderTask id=%s position=%d", taskID, newPosition)
	if err := s.repo.ReorderTask(ctx, taskID, newPosition, projectScope...); err != nil {
		applog.Infof("[task-svc] ReorderTask error: %v", err)
		return err
	}
	applog.Infof("[task-svc] ReorderTask success id=%s", taskID)
	return nil
}

// ExecuteBacklogTasks activates and executes backlog tasks, optionally filtered by priority.
// Tasks are moved to active category and submitted to the worker pool.
// If priority is 0, all eligible backlog tasks are executed.
// Returns the list of tasks submitted and the count.
func (s *TaskService) ExecuteBacklogTasks(ctx context.Context, projectID string, priority int) ([]models.Task, int, error) {
	applog.Infof("[task-svc] ExecuteBacklogTasks project=%s priority=%d", projectID, priority)

	tasks, err := s.repo.ListBacklogByPriority(ctx, projectID, priority)
	if err != nil {
		applog.Infof("[task-svc] ExecuteBacklogTasks error listing tasks: %v", err)
		return nil, 0, fmt.Errorf("listing backlog tasks: %w", err)
	}

	if len(tasks) == 0 {
		applog.Infof("[task-svc] ExecuteBacklogTasks no eligible tasks found")
		return []models.Task{}, 0, nil
	}

	applog.Infof("[task-svc] ExecuteBacklogTasks found %d eligible tasks", len(tasks))

	submitted := 0
	for _, task := range tasks {
		// Move to active category
		if err := s.repo.UpdateCategory(ctx, task.ID, models.CategoryActive); err != nil {
			applog.Infof("[task-svc] ExecuteBacklogTasks error updating category for task %s: %v", task.ID, err)
			continue
		}
		task.Category = models.CategoryActive

		// Reset status to pending if needed
		if task.Status != models.StatusPending {
			if err := s.repo.UpdateStatus(ctx, task.ID, models.StatusPending); err != nil {
				applog.Infof("[task-svc] ExecuteBacklogTasks error updating status for task %s: %v", task.ID, err)
				continue
			}
			task.Status = models.StatusPending
		}

		// Activate task execution or swarm planning.
		if err := s.submitActivatedTask(ctx, task, "user"); err != nil {
			applog.Infof("[task-svc] ExecuteBacklogTasks error activating task %s: %v", task.ID, err)
			continue
		}
		submitted++
	}

	applog.Infof("[task-svc] ExecuteBacklogTasks submitted %d tasks for execution", submitted)
	return tasks, submitted, nil
}

// CountBacklogByPriority returns priority -> count for eligible backlog tasks.
func (s *TaskService) CountBacklogByPriority(ctx context.Context, projectID string) (map[int]int, error) {
	return s.repo.CountBacklogByPriority(ctx, projectID)
}

// ExecuteTasksByTags activates and executes tasks matching the specified tags and/or priority filters.
// Tags may be empty to match all tasks (priority-only filtering).
// Completed tasks are excluded by default unless includeCompleted is true.
// Returns the list of tasks that were activated and the count of tasks submitted.
func (s *TaskService) ExecuteTasksByTags(ctx context.Context, tags []models.TaskTag, projectID string, minPriority int, includeCompleted bool) ([]models.Task, int, error) {
	normalized := make([]models.TaskTag, len(tags))
	for i, tag := range tags {
		var err error
		normalized[i], err = models.NormalizeTaskTag(string(tag))
		if err != nil {
			return nil, 0, err
		}
	}
	tags = normalized
	applog.Infof("[task-svc] ExecuteTasksByTags tags=%v project=%s minPriority=%d includeCompleted=%v", tags, projectID, minPriority, includeCompleted)

	// Find matching tasks in backlog/active by default.
	// Completed status/category is opt-in only to avoid accidental mass re-runs.
	var allTasks []models.Task
	categoriesToSearch := []models.TaskCategory{models.CategoryBacklog, models.CategoryActive}
	statusesToSearch := []models.TaskStatus{models.StatusPending, models.StatusFailed, models.StatusCancelled, models.StatusBlocked}
	if includeCompleted {
		categoriesToSearch = append(categoriesToSearch, models.CategoryCompleted)
		statusesToSearch = append(statusesToSearch, models.StatusCompleted)
	}
	for _, status := range statusesToSearch {
		for _, category := range categoriesToSearch {
			tasks, err := s.repo.ListByTags(ctx, tags, projectID, category, minPriority, status)
			if err != nil {
				applog.Infof("[task-svc] ExecuteTasksByTags error listing %s tasks: %v", category, err)
				return nil, 0, fmt.Errorf("listing %s tasks: %w", category, err)
			}
			// Only the parent can schedule its stages in generation order.
			// A child's own tag or priority can match even when its parent does not.
			for _, task := range tasks {
				if !models.IsSwarmChildRole(task.SwarmRole) {
					allTasks = append(allTasks, task)
				}
			}
		}
	}

	if len(allTasks) == 0 {
		applog.Infof("[task-svc] ExecuteTasksByTags no matching tasks found")
		return []models.Task{}, 0, nil
	}

	applog.Infof("[task-svc] ExecuteTasksByTags found %d matching tasks", len(allTasks))

	// Move backlog tasks to active and reset status to pending
	submitted := 0
	for _, task := range allTasks {
		if task.Status == models.StatusBlocked && task.SwarmRole != models.SwarmRoleParent {
			continue
		}
		// A completed swarm needs a new generation before any activation writes.
		// Starting its existing planner would retain the applied-plan marker and
		// allow completed children from the previous run to finish the parent.
		if task.LegacySwarmParent() && task.Status == models.StatusCompleted {
			if s.swarmSvc == nil {
				applog.Infof("[task-svc] ExecuteTasksByTags cannot rerun swarm %s: swarm service unavailable", task.ID)
				continue
			}
			if err := s.swarmSvc.HandleParentFollowup(ctx, task.ID, "Rerun the swarm against the current inputs. Require fresh execution of all workers and enabled review and merge stages."); err != nil {
				applog.Infof("[task-svc] ExecuteTasksByTags error rerunning swarm %s: %v", task.ID, err)
				continue
			}
			s.resumeGoalStoppedByUser(ctx, task.ID, "user")
			submitted++
			continue
		}
		needsStatusUpdate := task.Status != models.StatusPending
		needsCategoryUpdate := task.Category != models.CategoryActive

		// Update category if needed
		if needsCategoryUpdate {
			if err := s.repo.UpdateCategory(ctx, task.ID, models.CategoryActive); err != nil {
				applog.Infof("[task-svc] ExecuteTasksByTags error updating category for task %s: %v", task.ID, err)
				continue
			}
			task.Category = models.CategoryActive
			applog.Infof("[task-svc] ExecuteTasksByTags moved task %s to active", task.ID)
		}

		// Update status if needed (reset failed/cancelled tasks to pending)
		if needsStatusUpdate {
			if err := s.repo.UpdateStatus(ctx, task.ID, models.StatusPending); err != nil {
				applog.Infof("[task-svc] ExecuteTasksByTags error updating status for task %s: %v", task.ID, err)
				continue
			}
			task.Status = models.StatusPending
			applog.Infof("[task-svc] ExecuteTasksByTags reset status to pending for task %s", task.ID)
		}

		// Activate task execution or swarm planning.
		if err := s.submitActivatedTask(ctx, task, "user"); err != nil {
			applog.Infof("[task-svc] ExecuteTasksByTags error activating task %s: %v", task.ID, err)
			continue
		}
		submitted++
	}

	applog.Infof("[task-svc] ExecuteTasksByTags submitted %d tasks for execution", submitted)
	return allTasks, submitted, nil
}

// Page conversation lifecycle belongs to its surface, not task-board actions.
func (s *TaskService) requireBoardTask(ctx context.Context, id string) error {
	owned, err := s.repo.IsPageConversation(ctx, id)
	if err != nil {
		return err
	}
	if owned {
		return fmt.Errorf("%w: %s", ErrTaskNotFoundInProject, id)
	}
	return nil
}

func (s *TaskService) SetProjectComputerService(computer *ProjectComputerService) {
	s.computerSvc = computer
}
