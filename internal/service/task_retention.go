package service

import (
	"context"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/update"
)

const (
	taskArchiveInactivity = 7 * 24 * time.Hour
	taskTrashRetention    = 14 * 24 * time.Hour
)

func (s *SchedulerService) runTaskRetention(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		s.checkTaskRetention(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *SchedulerService) checkTaskRetention(ctx context.Context) {
	if s.updateTracker != nil {
		done, err := s.updateTracker.Start(update.WorkAutomation)
		if err != nil {
			return
		}
		defer done()
	}
	s.taskSvc.runTaskRetention(persistence.WithServerMaintenance(ctx), s.now().UTC())
}

// A scan is only a snapshot. Both writes recheck eligibility at the original
// cutoff so a concurrent pin, edit or restore can invalidate the candidate.
func (s *TaskService) runTaskRetention(ctx context.Context, now time.Time) {
	archiveBefore := now.Add(-taskArchiveInactivity)
	tasks, err := s.repo.ListAutoArchiveCandidates(ctx, archiveBefore)
	if err != nil {
		applog.Infof("[scheduler] listing tasks for automatic archive: %v", err)
	} else {
		for _, task := range tasks {
			if ctx.Err() != nil {
				return
			}
			if err := s.autoArchiveTask(ctx, task.ProjectID, task.ID, archiveBefore); err != nil {
				applog.Infof("[scheduler] archiving task %s: %v", task.ID, err)
			}
		}
	}
	if ctx.Err() != nil {
		return
	}
	purgeBefore := now.Add(-taskTrashRetention)
	expired, err := s.repo.ListExpiredTrash(ctx, purgeBefore)
	if err != nil {
		applog.Infof("[scheduler] listing expired trash: %v", err)
		return
	}
	for _, task := range expired {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.PurgeTrashedTask(ctx, task.ProjectID, task.ID, purgeBefore); err != nil {
			applog.Infof("[scheduler] purging expired task %s: %v", task.ID, err)
		}
	}
}

func (s *TaskService) autoArchiveTask(ctx context.Context, projectID, taskID string, cutoff time.Time) error {
	if s.reserveBulkDeletion != nil {
		release, ok := s.reserveBulkDeletion(taskID)
		if !ok {
			return nil
		}
		defer release()
	}
	defer persistence.LockTaskLifecycle(taskID)()
	task, err := s.repo.GetByIDForProject(ctx, projectID, taskID)
	if err != nil || task == nil || !readyForAutoArchive(ctx, task) {
		return err
	}
	_, err = s.repo.AutoArchiveTask(ctx, projectID, taskID, cutoff)
	return err
}

// A retained branch can acquire new commits or edits after OV records a merge.
// If the checkout cannot be verified, leave the task visible.
func readyForAutoArchive(ctx context.Context, task *models.Task) bool {
	if task.WorktreePath == "" && task.WorktreeBranch == "" {
		return true
	}
	if task.WorktreePath == "" || task.WorktreeBranch == "" || task.MergeStatus != models.MergeStatusMerged {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	target := task.MergeTargetBranch
	if target == "" {
		target = GetDefaultBranchContext(ctx, task.WorktreePath)
	}
	if models.IsSelfTarget(task.WorktreeBranch, target) || models.ValidateGitTarget(target) != nil {
		return false
	}
	dirty, ok := worktreeDirtyState(ctx, task.WorktreePath)
	return ok && !dirty && worktreeHeadMergedIntoTarget(ctx, task.WorktreePath, target)
}
