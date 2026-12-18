package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func (ws *WorktreeService) SetGitWorker(worker *WorkerService) { ws.gitWorker = worker }
func (s *SwarmService) SetGitService(ws *WorktreeService)      { s.gitService = ws }

// Automation graphs own their Git operations. A swarm's parent is eligible
// only once the merger has integrated the current generation.
func (ws *WorktreeService) standaloneGit(ctx context.Context, t *models.Task) (bool, error) {
	if persistence.IsAutomationTaskCreatedVia(t.CreatedVia) || models.IsSwarmChildRole(t.SwarmRole) {
		return false, nil
	}
	if t.SwarmRole == models.SwarmRoleParent {
		cfg, err := models.ParseSwarmConfig(t.SwarmConfig)
		if err != nil || !cfg.MergerEnabled || cfg.Generation <= 0 || cfg.MergedGeneration != cfg.Generation {
			return false, err
		}
	}
	if ws.llmSvc != nil && ws.llmSvc.automationRepo != nil {
		a, err := ws.llmSvc.automationRepo.ContextForTask(ctx, t.ProjectID, t.ID)
		return len(a.Bindings) == 0, err
	}
	return true, nil
}

// RunCompletedGit handles already finalized runs. Worker auto-merge runs
// before terminal status under its existing finalization guard.
func (ws *WorktreeService) RunCompletedGit(ctx context.Context, id, executionID string, mergeHandled bool) {
	if ws.taskRepo == nil {
		return
	}
	t, err := ws.taskRepo.GetByID(ctx, id)
	if err != nil || t == nil || t.Status != models.StatusCompleted {
		return
	}
	if t.GitAutoAction == models.GitCreatePR {
		if executionID != "" && t.GitAutoRun != executionID {
			return
		}
		ws.publishCompleted(ctx, t, false)
		return
	}
	if t.AutoMerge && !mergeHandled {
		ws.autoMergeTask(ctx, id, automaticMergeTrigger{executionID: executionID})
	} else if t.AutoMergeOnGoalAchieved && !t.AutoMerge {
		ws.ReconcileGoalAutoMerge(ctx, id)
	}
}

func (ws *WorktreeService) RetryGitPublication(ctx context.Context, t *models.Task) {
	if t.GitAutoError != "" {
		ws.publishCompleted(ctx, t, true)
	}
}

// Re-read the token inside the same repository lock used by manual PRs.
// A new execution, worktree move or settings change cancels the old intent.
func (ws *WorktreeService) publishCompleted(ctx context.Context, t *models.Task, retry bool) {
	if t.GitAutoRun == "" || t.GitAutoAction != models.GitCreatePR || t.Status != models.StatusCompleted || (!retry && t.GitAutoError != "") || ws.projectRepo == nil {
		return
	}
	p, err := ws.projectRepo.GetByID(ctx, t.ProjectID)
	if err != nil || p == nil || p.RepoPath == "" {
		return
	}
	err = WithRepositoryMutation(p.RepoPath, func() error {
		fresh, err := ws.taskRepo.GetByID(ctx, t.ID)
		if err != nil || fresh == nil || fresh.GitAutoRun != t.GitAutoRun || fresh.Status != models.StatusCompleted || fresh.ProjectID != p.ID || fresh.GitAutoError != t.GitAutoError {
			return err
		}
		allowed, err := ws.standaloneGit(ctx, fresh)
		if err != nil {
			return err
		}
		if !allowed {
			return ws.taskRepo.FinishGitPublication(ctx, t.ID, t.GitAutoRun, "")
		}
		if ws.gitWorker != nil {
			ctx, err = ws.gitWorker.executionPrincipalContext(ctx, *fresh, fresh.GitAutoRun)
			if err != nil {
				return ws.taskRepo.FinishGitPublication(ctx, t.ID, t.GitAutoRun, "Check Git automation permissions.")
			}
		}
		if fresh.GitAutoTrigger == models.GitGoal {
			if ws.taskGoalSvc == nil {
				return nil
			}
			goal, err := ws.taskGoalSvc.GetGoal(ctx, t.ID)
			if err != nil || goal == nil || goal.Status != models.TaskGoalStatusAchieved {
				return err
			}
			if err = ws.taskGoalSvc.authorizeGoalRun(ctx, goal); err != nil {
				return ws.taskRepo.FinishGitPublication(ctx, t.ID, t.GitAutoRun, "Goal authorization failed. Check project permissions.")
			}
		}
		message := ""
		if err = ws.publishTaskBranch(ctx, p, fresh); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			message = err.Error()
		}
		return ws.taskRepo.FinishGitPublication(ctx, t.ID, t.GitAutoRun, message)
	})
	if err != nil && ctx.Err() == nil {
		applog.Infof("[worktree] task %s publication still pending: %v", t.ID, err)
	}
}

func (ws *WorktreeService) publishTaskBranch(ctx context.Context, p *models.Project, t *models.Task) error {
	s := ws.llmSvc
	if s == nil || s.githubIssueRuntime == nil || s.taskPullRequestRepo == nil {
		return errors.New("Connect GitHub to create a pull request.")
	}
	var err error
	if s.gitCredentials != nil {
		ctx, err = s.gitCredentials.TaskGitContext(ctx, t.ID, t.GitAutoRun)
		if err != nil {
			return errors.New("Check Git credentials.")
		}
	}
	dir := t.WorktreePath
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(p.RepoPath, dir)
	}
	trees, err := ListGitWorktreesContext(ctx, p.RepoPath)
	matched := false
	if info, e := os.Stat(dir); e == nil && err == nil {
		for _, tree := range trees {
			if tree.IsMain || tree.Branch != t.WorktreeBranch {
				continue
			}
			if other, e := os.Stat(tree.Path); e == nil && os.SameFile(info, other) {
				matched = true
				break
			}
		}
	}
	if !matched {
		return errors.New("Task branch or worktree changed. Check the worktree.")
	}
	t.WorktreePath = dir
	if dirty, e := GitStatusPorcelain(ctx, dir); e != nil || strings.TrimSpace(dirty) != "" {
		return errors.New("Commit pending changes before publishing.")
	}
	existing, err := s.taskPullRequestRepo.GetByTaskID(ctx, t.ID)
	if err != nil {
		return errors.New("Could not check the linked PR.")
	}
	opts := OpenTaskPullRequestOptions{Base: t.MergeTargetBranch}
	if existing != nil {
		if !IsOpenPullRequestState(existing.PRState) || (opts.Base != "" && existing.BaseBranch != "" && opts.Base != existing.BaseBranch) {
			return errors.New("Check the linked PR state and target branch.")
		}
		opts.RequireExistingOpenPR = existing.PRNumber
		opts.expectedHeadSHA = strings.TrimSpace(existing.PublishedHeadSHA)
		if opts.expectedHeadSHA == "" {
			return errors.New("Cannot verify the last published PR commit. Review the remote branch before publishing.")
		}
		if opts.Base == "" {
			opts.Base = existing.BaseBranch
		}
		head, e := defaultRunGit(ctx, dir, nil, "rev-parse", "HEAD")
		if e == nil && strings.TrimSpace(string(head)) == existing.PublishedHeadSHA && !existing.NeedsRepublish {
			return nil
		}
	}
	if opts.Base == "" {
		opts.Base = GetDefaultBranchContext(ctx, p.RepoPath)
	}
	if opts.Base == "" || models.IsSelfTarget(t.WorktreeBranch, opts.Base) || models.ValidateGitTarget(opts.Base) != nil {
		return errors.New("Select a valid target branch.")
	}
	stat, err := defaultRunGit(ctx, dir, nil, "diff", "--shortstat", "refs/heads/"+opts.Base+"...HEAD", "--")
	if err != nil {
		return errors.New("Check that the target branch exists locally.")
	}
	if existing == nil {
		if len(strings.TrimSpace(string(stat))) == 0 {
			return nil
		}
		opts.preserveExistingBody = true
		validation := "Task completed with a clean worktree."
		if _, err := defaultRunGit(ctx, dir, nil, "diff", "--check", "refs/heads/"+opts.Base+"...HEAD", "--"); err == nil {
			validation += " `git diff --check` passed."
		} else {
			validation += " `git diff --check` did not pass."
		}
		opts.Body = fmt.Sprintf("## Summary\n%s\n\n%s\n\n## Validation\n%s", t.Title, strings.TrimSpace(string(stat)), validation)
	}
	current, err := ws.taskRepo.GetByID(ctx, t.ID)
	if err != nil || current == nil || current.GitAutoRun != t.GitAutoRun || current.Status != models.StatusCompleted {
		return errors.New("Task or publication settings changed.")
	}
	github := guardGitHubRuntimeProvider(githubIssueRuntimeOptions{
		GitHub:      s.githubIssueRuntime,
		WorkerSvc:   ws.gitWorker,
		ProjectID:   p.ID,
		TaskRepo:    ws.taskRepo,
		TaskID:      t.ID,
		ExecutionID: t.GitAutoRun,
	})
	_, err = NewTaskPullRequestService(github, s.taskPullRequestRepo).SetTaskCommitStatRepo(s.taskCommitStatRepo).openForTask(ctx, p, t, opts)
	if errors.Is(err, errRemotePRChanged) {
		return errRemotePRChanged
	}
	if err != nil {
		return errors.New("PR publication failed. Check GitHub access, branch and linked PR.")
	}
	return nil
}
