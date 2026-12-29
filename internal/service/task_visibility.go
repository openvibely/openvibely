package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

var ErrTaskPurgeCleanup = errors.New("permanent deletion committed with cleanup errors")
var ErrTaskHidden = errors.New("restore the task before running it")
var ErrTaskVisibilityChanged = errors.New("task state changed, refresh and try again")

// SetHiddenTaskStopHooks authorizes runtime cancellation before it touches any
// worker and connects the owner server's pending inputs and execution streams.
func (s *TaskService) SetHiddenTaskStopHooks(authorize func(context.Context, string) error, stop func(context.Context, string, int64) error) {
	s.authorizeHiddenTaskStop = authorize
	s.stopHiddenTaskInputs = stop
}

func (s *TaskService) ListHiddenTasks(ctx context.Context, projectID string, trash bool) ([]models.Task, error) {
	return s.repo.ListHiddenTasks(ctx, projectID, trash)
}

func (s *TaskService) lifecycleTask(ctx context.Context, id string) (*models.Task, error) {
	if selected, ok := persistence.TaskVisibilitySelection(ctx); ok && selected.ID == id {
		return &selected, nil
	}
	task, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, ErrTaskNotFoundInProject
	}
	return task, nil
}

func (s *TaskService) SetTaskPinned(ctx context.Context, id string, pinned bool) error {
	task, err := s.lifecycleTask(ctx, id)
	if err != nil {
		return err
	}
	return s.repo.SetTaskPinned(ctx, task.ProjectID, id, pinned)
}

func (s *TaskService) ArchiveTask(ctx context.Context, id string) error {
	return s.changeVisibility(ctx, id, "archive")
}

func (s *TaskService) TrashTask(ctx context.Context, id string) error {
	return s.changeVisibility(ctx, id, "trash")
}

func (s *TaskService) RestoreTask(ctx context.Context, id string) error {
	return s.changeVisibility(ctx, id, "restore")
}

// MoveHiddenTask uses the explicit Details destination instead of the previous location.
func (s *TaskService) MoveHiddenTask(ctx context.Context, id string, destination models.TaskCategory) error {
	if destination == models.CategoryActive {
		task, err := s.lifecycleTask(ctx, id)
		if err != nil {
			return err
		}
		if !task.Hidden() {
			return ErrTaskVisibilityChanged
		}
		return s.QueueTaskFromDetails(ctx, task)
	}
	return s.changeVisibility(ctx, id, "move:"+string(destination))
}

// QueueTaskFromDetails is the single-task equivalent of a drop into Kanban's Queued lane.
func (s *TaskService) QueueTaskFromDetails(ctx context.Context, task *models.Task) error {
	if task.Hidden() && s.reserveBulkDeletion != nil {
		release, ok := s.reserveBulkDeletion(task.ID)
		if !ok {
			return ErrTaskVisibilityChanged
		}
		defer release()
	}
	ctx = persistence.WithTaskVisibilitySelection(ctx, task)
	move := persistence.ActiveLaneTaskMove{ID: task.ID, ExpectedCategory: task.Category, ExpectedStatus: task.Status}
	err := s.MoveTasksToActiveLane(ctx, task.ProjectID, []persistence.ActiveLaneTaskMove{move}, models.StatusPending)
	if errors.Is(err, ErrActiveLaneLifecycleRouted) {
		return nil
	}
	return err
}

func (s *TaskService) changeVisibility(ctx context.Context, id, action string) error {
	task, err := s.lifecycleTask(ctx, id)
	if err != nil {
		return err
	}
	changed, err := s.changeObservedVisibility(ctx, task, action)
	if err == nil && !changed {
		return ErrTaskVisibilityChanged
	}
	return err
}

func (s *TaskService) TrashObservedTask(ctx context.Context, task *models.Task) (bool, error) {
	return s.changeObservedVisibility(ctx, task, "trash")
}

// Hold the admission gate across selection, stopping the observed run and the
// visibility write. The repository rechecks the selection in its transaction.
func (s *TaskService) changeObservedVisibility(ctx context.Context, observed *models.Task, action string) (bool, error) {
	if observed == nil || strings.TrimSpace(observed.ProjectID) == "" {
		return false, ErrTaskProjectScopeRequired
	}
	id := observed.ID
	transferID, state, explicit := persistence.TaskDeletionTransfer(ctx, id)
	if !explicit && s.reserveBulkDeletion != nil {
		release, ok := s.reserveBulkDeletion(id)
		if !ok {
			return false, nil
		}
		defer release()
	}
	defer persistence.LockTaskLifecycle(id)()
	current, err := s.repo.GetByIDForProject(ctx, observed.ProjectID, id)
	if err != nil || current == nil {
		return false, err
	}
	if current.Category == models.CategoryChat || current.Category == models.CategoryPageChat || !models.InScope(ctx, current.ProjectID) {
		return false, ErrTaskNotFoundInProject
	}
	if current.Category != observed.Category || current.Status != observed.Status ||
		!current.UpdatedAt.Equal(observed.UpdatedAt) || !sameTaskTimestamp(current.ArchivedAt, observed.ArchivedAt) ||
		!sameTaskTimestamp(current.TrashedAt, observed.TrashedAt) {
		return false, nil
	}
	move, err := s.repo.GetTaskMove(ctx, id)
	if err != nil {
		return false, err
	}
	if move != nil && !explicit {
		return false, nil
	}
	if (move != nil && (move.ID != transferID || move.State != state)) || (move == nil && transferID != "") {
		return false, persistence.ErrTaskMoveChanged
	}
	if action == "archive" || action == "trash" {
		if current.TrashedAt != nil || (action == "archive" && current.ArchivedAt != nil) {
			return false, nil
		}
		running := models.TaskIsUserCancellable(current)
		if current.Category == models.CategoryScheduled && current.Status == models.StatusPending {
			running, err = s.repo.HasPendingAutomationDispatch(ctx, id)
			if err != nil {
				return false, err
			}
		}
		if running {
			if err := s.stopTaskBeforeHiding(ctx, current); err != nil {
				return false, err
			}
			// A stopped schedule keeps its lane. Never hide an intervening run.
			current, err = s.repo.GetByIDForProject(ctx, observed.ProjectID, id)
			if err != nil || current == nil || current.Status != models.StatusCancelled || (current.Category != models.CategoryBacklog && !(observed.Category == models.CategoryScheduled && current.Category == models.CategoryScheduled)) || current.Hidden() {
				return false, err
			}
		}
	}
	return s.repo.SetTaskVisibility(persistence.WithTaskVisibilitySelection(ctx, current), current.ProjectID, id, action)
}

// The caller holds the lifecycle lock from selection through the visibility write.
func (s *TaskService) stopTaskBeforeHiding(ctx context.Context, current *models.Task) error {
	id := current.ID
	// An aggregate board may contain projects with read-only access.
	if s.authorizeHiddenTaskStop != nil {
		if err := s.authorizeHiddenTaskStop(ctx, current.ProjectID); err != nil {
			return err
		}
	}
	cutoff, err := s.repo.TaskExecutionHistoryCutoff(ctx, id)
	if err != nil {
		return err
	}
	if current.SwarmRole == models.SwarmRoleParent && s.swarmSvc != nil {
		if err := s.swarmSvc.cancelSwarmLocked(ctx, id); err != nil {
			return err
		}
	}
	if err := s.cancelToBacklogLocked(ctx, id); err != nil {
		return err
	}
	if s.stopHiddenTaskInputs != nil {
		if err := s.stopHiddenTaskInputs(context.WithoutCancel(ctx), id, cutoff); err != nil {
			return err
		}
	}
	return nil
}

func sameTaskTimestamp(a, b *time.Time) bool { return a == b || (a != nil && b != nil && a.Equal(*b)) }

func (s *TaskService) TrashByCategory(ctx context.Context, projectID string, category models.TaskCategory) (int, error) {
	tasks, err := s.repo.ListByProject(ctx, projectID, string(category))
	if err != nil {
		return 0, err
	}
	count := 0
	var failures []error
	for i := range tasks {
		task := &tasks[i]
		if task.Hidden() || task.Category != category || (task.ParentTaskID != nil && models.IsSwarmChildRole(task.SwarmRole)) {
			continue
		}
		changed, err := s.TrashObservedTask(ctx, task)
		if err != nil {
			failures = append(failures, fmt.Errorf("trashing task %s: %w", task.ID, err))
		}
		if changed {
			count++
		}
	}
	return count, errors.Join(failures...)
}

func (s *TaskService) PurgeTask(ctx context.Context, id string) error {
	task, err := s.lifecycleTask(ctx, id)
	if err != nil {
		return err
	}
	if task.TrashedAt == nil {
		return ErrTaskVisibilityChanged
	}
	deleted, err := s.PurgeTrashedTask(ctx, task.ProjectID, id, *task.TrashedAt)
	if deleted && err != nil {
		return fmt.Errorf("%w: %w", ErrTaskPurgeCleanup, err)
	}
	if err == nil && !deleted {
		return ErrTaskVisibilityChanged
	}
	return err
}

// PurgeTrashedTask checks the project, trash state and retention cutoff together
// with cleanup capture. A task restored since selection is skipped.
func (s *TaskService) PurgeTrashedTask(ctx context.Context, projectID, id string, cutoff time.Time) (bool, error) {
	if strings.TrimSpace(projectID) == "" || models.IsAggregateProject(projectID) {
		return false, ErrTaskProjectScopeRequired
	}
	if s.reserveBulkDeletion != nil {
		release, ok := s.reserveBulkDeletion(id)
		if !ok {
			return false, nil
		}
		defer release()
	}
	defer persistence.LockTaskLifecycle(id)()
	manifest, deleted, err := s.repo.DeleteWithCleanupManifestIfTrashed(ctx, projectID, id, cutoff, func(manifest persistence.TaskDeletionManifest) error {
		return s.prepareDeletion(manifest, append([]string{id}, manifest.SwarmChildTaskIDs...))
	})
	if err != nil || !deleted {
		return false, err
	}
	_, err = s.finishTaskDeletion(ctx, id, projectID, manifest)
	return true, err
}
