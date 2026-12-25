package service

import (
	"context"
	"errors"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// A follow-up can outlive the lead. Refresh the combined diff when all workers
// stop, and only commit a successful batch under the lead's identity.
func (s *SwarmService) finalizeIdleLead(ctx context.Context, child *models.Task) error {
	ws := s.gitService
	if ws == nil || ws.projectRepo == nil || s.execRepo == nil {
		return nil
	}
	id := *child.ParentTaskID
	unlock := persistence.LockTaskLifecycle(id)
	defer unlock()
	idle, err := sharedWorkersIdle(ctx, s.taskRepo, &models.Task{ID: id, ProjectID: child.ProjectID})
	if err != nil || !idle {
		return err
	}
	// Read the outcome after observing the last terminal transition.
	lead, err := s.taskRepo.GetByID(ctx, id)
	if err != nil || lead == nil || lead.ProjectID != child.ProjectID || lead.Status != models.StatusCompleted || lead.SwarmStatus != models.DynamicSwarm || lead.SwarmRole != models.SwarmRoleParent || lead.WorktreePath == "" || lead.WorktreeBranch == "" {
		return err
	}
	project, err := ws.projectRepo.GetByID(ctx, lead.ProjectID)
	if err != nil || project == nil || project.RepoPath == "" {
		return err
	}
	exec, err := s.execRepo.GetLatestCompletedByTask(ctx, id)
	if err != nil || exec == nil {
		return err
	}
	// Concurrent completion callbacks can both observe an idle swarm.
	dirty, err := GitStatusPorcelain(ctx, lead.WorktreePath)
	if err != nil || dirty == "" {
		return err
	}
	if GetCurrentBranch(lead.WorktreePath) != lead.WorktreeBranch {
		return errors.New("shared worktree branch changed")
	}
	result := ws.FinalizeTaskOutputChanges(ctx, lead, exec, project.RepoPath, WorktreeTaskOutputFinalizationOptions{SkipSummarize: true, TurnIntent: child.Title})
	if result.CommitError != nil {
		_ = s.taskRepo.UpdateMergeStatus(ctx, id, models.MergeStatusFailed)
		return result.CommitError
	}
	if err = s.execRepo.UpdateDiffOutput(ctx, exec.ID, result.DiffOutput); err != nil {
		return err
	}
	if ws.llmSvc != nil {
		PublishDiffSnapshotIfChanged(ctx, nil, ws.llmSvc.fileChangeBroadcaster, &DiffSnapshotState{}, id, exec.ID, result.DiffOutput, true)
	}
	if lead.HoldSharedGit() {
		return nil
	}
	if err = s.taskRepo.UpdateMergeStatus(ctx, id, models.MergeStatusPending); err != nil {
		return err
	}
	if !lead.HasGitAutomation() {
		return nil
	}
	// Use the normal Git action and goal checks with the completed lead's run.
	if err = s.taskRepo.UpdateStatus(ctx, id, models.StatusRunning); err != nil {
		return err
	}
	if err = ws.FinalizeGit(ctx, id, exec, nil); err != nil {
		_ = s.taskRepo.UpdateStatus(ctx, id, models.StatusFailed)
		return err
	}
	if err = s.taskRepo.CompleteManagedGitRun(ctx, id, exec.ID); err != nil {
		return err
	}
	ws.ReconcilePendingGit(ctx, id)
	return nil
}
