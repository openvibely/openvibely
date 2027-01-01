package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/openvibely/openvibely/internal/httpretry"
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
	if err := ws.checkSharedWriters(ctx, t); err != nil {
		return false, err
	}
	if t.LegacySwarmParent() {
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

// A goal, model call or repository lock can defer publication beyond the
// originating execution. Recheck its participants when the action runs.
func (ws *WorktreeService) checkGitParticipants(ctx context.Context, executionID string) error {
	if executionID != "" && ws.llmSvc != nil && ws.llmSvc.threadInputRepo != nil && CheckSteeringParticipants(ctx, ws.llmSvc.threadInputRepo, executionID) != nil {
		return errors.New("Could not verify Git permissions for execution participants.")
	}
	return nil
}

// FinalizeGit is the single automatic Git boundary. The caller owns terminal
// execution reporting. A pending goal is recorded by the success transaction.
func (ws *WorktreeService) FinalizeGit(ctx context.Context, id string, e *models.Execution, commitErr error) error {
	return ws.finalizeGit(ctx, id, e, commitErr, false)
}

func (ws *WorktreeService) finalizeGit(ctx context.Context, id string, e *models.Execution, commitErr error, deferred bool) error {
	t, err := ws.taskRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if t == nil {
		return errors.New("Task missing during Git finalization.")
	}
	if e == nil || e.ID == "" {
		return errors.New("Missing execution for Git finalization.")
	}
	if deferred && (t.Status != models.StatusCompleted || t.GitAutoRun != e.ID) {
		return nil
	}
	if t.HoldSharedGit() || models.IsSwarmChildRole(t.SwarmRole) || t.Category == models.CategoryChat {
		return nil
	}
	var issue *persistence.AutomationGitHubIssueTaskProvenance
	if ws.llmSvc != nil && ws.llmSvc.automationRepo != nil {
		issue, err = ws.llmSvc.automationRepo.GitHubIssueTaskProvenance(ctx, t.ProjectID, id)
		if err != nil {
			return err
		}
	}
	if issue != nil {
		t.GitAutoAction, t.GitAutoTrigger = models.GitCreatePR, models.GitCompletion
	} else {
		if !t.HasGitAutomation() {
			return nil
		}
		allowed, err := ws.standaloneGit(ctx, t)
		if err != nil || !allowed {
			return err
		}
	}
	// Only a successful commit can wait for a goal. Record commit failures
	// through the normal Git failure path even when the goal is still pending.
	checkGoal := t.GitAutoTrigger == models.GitGoal && commitErr == nil
	// Deferred runs claim the achieved goal before checking the execution user
	// so a revoked permission is recorded against the correct run.
	if !deferred && ws.gitWorker != nil && checkGoal {
		ctx, err = ws.gitWorker.executionPrincipalContext(ctx, *t, e.ID)
		if err != nil {
			return errors.New("Check Git automation permissions.")
		}
	}
	trigger := automaticMergeTrigger{executionID: e.ID}
	if checkGoal {
		if ws.taskGoalSvc == nil {
			return errors.New("Goal service unavailable for Git automation.")
		}
		var goal *models.TaskGoal
		if deferred {
			// Internal eligibility check only. Re-read with authorization after claiming.
			goal, err = ws.taskGoalSvc.repo.GetByTaskID(ctx, id)
		} else {
			goal, err = ws.taskGoalSvc.GetGoal(ctx, id)
		}
		if err != nil {
			return err
		}
		if goal == nil || goal.Status != models.TaskGoalStatusAchieved {
			return nil
		}
		trigger.goalTriggered = true
		trigger.goalID = goal.GoalID
	}
	if err = ws.taskRepo.BeginGitAction(ctx, id, e.ID, e.Output, e.TokensUsed, e.DurationMs, deferred); err != nil {
		return err
	}
	t.GitAutoRun = e.ID
	err = func() error {
		if commitErr != nil {
			return errors.New("Could not commit task changes. Check the worktree and Git identity.")
		}
		if t.WorktreePath == "" || t.WorktreeBranch == "" {
			return errors.New("Git automation requires a task worktree. Check the project repository.")
		}
		if ws.gitWorker != nil && (deferred || !trigger.goalTriggered) {
			principalCtx, err := ws.gitWorker.executionPrincipalContext(ctx, *t, e.ID)
			if errors.Is(err, persistence.ErrProjectDenied) {
				return errors.New("Git automation requires Edit permission on this project.")
			}
			if err != nil {
				return errors.New("Check Git automation permissions.")
			}
			ctx = principalCtx
		}
		if trigger.goalTriggered {
			goal, err := ws.taskGoalSvc.GetGoal(ctx, id)
			if err != nil || goal == nil || goal.GoalID != trigger.goalID || goal.Status != models.TaskGoalStatusAchieved {
				return errors.New("Task goal changed during Git finalization.")
			}
			if err = ws.taskGoalSvc.authorizeGoalRun(ctx, goal); err != nil {
				return errors.New("Goal-triggered Git automation requires Edit permission for both the goal owner and the task runner.")
			}
		}
		if t.GitAutoAction == models.GitMerge {
			if err := ws.checkGitParticipants(ctx, e.ID); err != nil {
				return err
			}
			return ws.autoMergeTask(ctx, id, trigger)
		}
		p, err := ws.projectRepo.GetByID(ctx, t.ProjectID)
		if err != nil || p == nil || p.RepoPath == "" {
			return errors.New("Check the project repository path.")
		}
		// Prepare the range under the writer lock, release it for the model call,
		// then repeat publication checks before using the generated content.
		var draft prDraft
		publish := func() error {
			if err := ws.checkGitParticipants(ctx, e.ID); err != nil {
				return err
			}
			fresh, err := ws.taskRepo.GetByID(ctx, id)
			if err != nil || fresh == nil || fresh.Status != models.StatusRunning || fresh.GitAutoRun != e.ID || fresh.ProjectID != t.ProjectID || fresh.WorktreeBranch != t.WorktreeBranch || fresh.WorktreePath != t.WorktreePath || fresh.MergeTargetBranch != t.MergeTargetBranch || issue == nil && (fresh.GitAutoAction != t.GitAutoAction || fresh.GitAutoTrigger != t.GitAutoTrigger) {
				return errors.New("Task or publication settings changed.")
			}
			publication := *t // workflow resolution may override the base and worktree path
			// A repository edit may have committed just before BeginGitAction locked it.
			publication.AutoPRTargetURL = fresh.AutoPRTargetURL
			return ws.publishTaskBranch(ctx, p, &publication, issue, &draft)
		}
		if err := WithRepositoryMutation(p.RepoPath, publish); err != nil || draft.base == "" {
			return err
		}
		ws.llmSvc.generatePRContent(ctx, t, e, &draft)
		return WithRepositoryMutation(p.RepoPath, publish)
	}()
	if err != nil {
		if errors.Is(err, ErrMergeInProgress) {
			err = errors.New("Repository busy. Retry the Git action after the current operation finishes.")
		}
		_ = ws.taskRepo.FinishGitPublication(ctx, id, e.ID, err.Error())
	}
	if deferred {
		status := models.StatusCompleted
		if err != nil {
			status = models.StatusFailed
		}
		if statusErr := ws.taskRepo.UpdateStatus(ctx, id, status); statusErr != nil {
			return statusErr
		}
		if err == nil && t.GitAutoAction == models.GitMerge {
			fresh, _ := ws.taskRepo.GetByID(ctx, id)
			ws.cleanupCompletedMerge(ctx, fresh)
		}
	}
	return err
}

// ReconcilePendingGit closes the gap between checking the goal and saving the
// pending execution. Only the transaction that claims that execution can act.
func (ws *WorktreeService) ReconcilePendingGit(ctx context.Context, id string) {
	t, err := ws.taskRepo.GetByID(ctx, id)
	if err == nil && t != nil && t.Status == models.StatusCompleted {
		if t.GitAutoRun == "" {
			ws.cleanupCompletedMerge(ctx, t)
			return
		}
		ws.finishDeferredGit(ctx, t)
	}
}

// A goal can be evaluated after the model execution finished. Only claim the
// saved execution, never a later run or a manual status change.
func (ws *WorktreeService) finishDeferredGit(ctx context.Context, t *models.Task) {
	if t.Status != models.StatusCompleted || t.GitAutoRun == "" || t.GitAutoError != "" {
		return
	}
	_ = ws.finalizeGit(ctx, t.ID, &models.Execution{ID: t.GitAutoRun}, nil, true)
}

// RecoverGitActions runs before orphaned model executions are reset at startup.
func (ws *WorktreeService) RecoverGitActions(ctx context.Context) error {
	tasks, err := ws.taskRepo.ListWithWorktrees(ctx)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.Status != models.StatusRunning || t.GitAutoRun == "" {
			continue
		}
		e, err := ws.llmSvc.execRepo.GetByID(ctx, t.GitAutoRun)
		if err != nil {
			return err
		}
		if e == nil || e.TaskID != t.ID {
			continue
		}
		reason := t.GitAutoError
		switch e.Status {
		case models.ExecFailed:
			// The worker already saved the failure. Only finish the task status update.
		case models.ExecRunning, models.ExecCompleted:
			if reason == "" {
				if err = ws.FinalizeGit(ctx, t.ID, e, nil); err != nil {
					reason = err.Error()
				}
			}
		default:
			continue
		}
		status, execStatus := models.StatusCompleted, models.ExecCompleted
		if e.Status == models.ExecFailed || reason != "" {
			status, execStatus = models.StatusFailed, models.ExecFailed
		}
		if e.Status == models.ExecRunning {
			if err = ws.llmSvc.execRepo.Complete(ctx, e.ID, execStatus, e.Output, reason, e.TokensUsed, e.DurationMs); err != nil {
				return err
			}
		}
		if err = ws.taskRepo.UpdateStatus(ctx, t.ID, status); err != nil {
			return err
		}
		fresh, err := ws.taskRepo.GetByID(ctx, t.ID)
		if err != nil {
			return err
		}
		if status == models.StatusCompleted {
			ws.cleanupCompletedMerge(ctx, fresh)
		}
		if fresh != nil && fresh.Category == models.CategoryActive {
			if err = ws.taskRepo.UpdateCategory(ctx, t.ID, models.CategoryCompleted); err != nil {
				return err
			}
		}
	}
	return nil
}

// DefaultAutoPRBranch resolves the Default branch choice for both the Git
// settings editors and publication when a task has no explicit target.
func DefaultAutoPRBranch(ctx context.Context, settings persistence.SettingsStore, project *models.Project) (string, error) {
	if settings != nil {
		branch, err := settings.Get(ctx, "worktree_merge_target")
		if err != nil || branch != "" {
			return branch, err
		}
	}
	if sync := project.RepositorySync; sync.Trigger == models.SyncBeforeTask && sync.Branch != "" {
		return sync.Branch, nil
	}
	if project.RepoPath == "" {
		return "", nil
	}
	return GetDefaultBranchContext(ctx, project.RepoPath), nil
}

func (ws *WorktreeService) publishTaskBranch(ctx context.Context, p *models.Project, t *models.Task, issue *persistence.AutomationGitHubIssueTaskProvenance, draft *prDraft) error {
	s := ws.llmSvc
	if s == nil || s.taskPullRequestRepo == nil || (issue != nil && s.githubIssueRuntime == nil) {
		return errors.New("Connect GitHub to create a pull request.")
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
	// Unchanged follow-ups need no local base. Issue workflows may still need
	// to recover review registration for an already published commit.
	if issue == nil && taskHeadAlreadyPublished(ctx, dir, existing) {
		return nil
	}
	// The latest linked PR can be a manual publication to another destination.
	opts := OpenTaskPullRequestOptions{Base: t.MergeTargetBranch, TargetRepoURL: p.AutoPRTargetURL, automatic: true}
	if t.AutoPRTargetURL != nil {
		opts.TargetRepoURL = *t.AutoPRTargetURL
	}
	runtime := githubIssueRuntimeOptions{GitHub: s.githubIssueRuntime, WorkerSvc: ws.gitWorker, ProjectID: p.ID, TaskRepo: ws.taskRepo, TaskID: t.ID, ExecutionID: t.GitAutoRun, AutomationRepo: s.automationRepo, ProjectRepo: ws.projectRepo}
	runtime.GitHub = guardGitHubRuntimeProvider(runtime)
	var req GitHubIssueActionRequest
	if issue != nil {
		a, err := s.automationRepo.ContextForTask(ctx, p.ID, t.ID)
		if err != nil {
			return err
		}
		a.ProjectID = p.ID
		a.OriginTask = true
		ctx = WithAutomationExecution(WithAutomationContext(ctx, a), t.ID, t.GitAutoRun)
		req.Base = opts.Base
		ok, err := applyAutomationPullRequestConfiguration(ctx, runtime, t, &req, true)
		if err != nil || !ok {
			return errors.New("Check the active workflow and Open Pull Request node permissions.")
		}
		source, err := automationGitHubSDLCSourceIssue(ctx, runtime, p, t)
		if err != nil {
			return errors.New("Could not verify the workflow's source GitHub issue.")
		}
		req.IssueNumber, req.IssueURL = source.Number, source.URL
		opts.Base, opts.Draft, opts.IssueNumber, opts.IssueURL = req.Base, req.Draft, &req.IssueNumber, req.IssueURL
		t.MergeTargetBranch = req.Base
	}
	if opts.Base == "" {
		opts.Base, err = DefaultAutoPRBranch(ctx, ws.settingsRepo, p)
		if err != nil {
			return errors.New("Could not read the default Auto-PR branch.")
		}
		if draft.base != "" && draft.base != opts.Base {
			return errors.New("The default Auto-PR branch changed. Review the target branch and retry.")
		}
	}
	if opts.Base == "" || models.IsSelfTarget(t.WorktreeBranch, opts.Base) || models.ValidateGitTarget(opts.Base) != nil {
		return errors.New("Select a valid target branch.")
	}
	stat, err := defaultRunGit(ctx, dir, nil, "diff", "--shortstat", "refs/heads/"+opts.Base+"...HEAD", "--")
	if err != nil {
		return errors.New("Check that the target branch exists locally.")
	}
	hasChanges := strings.TrimSpace(string(stat)) != ""
	prepareDraft := func() error {
		if !hasChanges {
			if issue != nil {
				return errors.New("No changes to publish for the linked GitHub issue.")
			}
			return nil
		}
		if s.githubIssueRuntime == nil {
			return errors.New("Connect GitHub to create a pull request.")
		}
		*draft = prepareAutomaticPR(ctx, t, opts.Base, string(stat), issue != nil)
		return nil
	}
	if (existing == nil && draft.base == "") || (draft.base != "" && !hasChanges) {
		return prepareDraft()
	}
	if draft.base != "" {
		opts.Title, opts.Body = draft.Title, draft.Body
		if issue != nil {
			opts.Body += fmt.Sprintf("\n\nCloses #%d", req.IssueNumber)
			if err := validateGitHubSDLCReviewPRBody(opts.Body, req.IssueNumber); err != nil {
				return err
			}
		}
	}
	if s.githubIssueRuntime == nil {
		return errors.New("Connect GitHub to create a pull request.")
	}
	if s.gitCredentials != nil {
		ctx, err = s.gitCredentials.TaskGitContext(ctx, t.ID, t.GitAutoRun)
		if err != nil {
			return errors.New("Check Git credentials.")
		}
	}
	current, err := ws.taskRepo.GetByID(ctx, t.ID)
	if err != nil || current == nil || current.GitAutoRun != t.GitAutoRun || current.Status != models.StatusRunning {
		return errors.New("Task or publication settings changed.")
	}
	// A project edit during draft generation must not publish to a stale destination.
	freshProject, err := ws.projectRepo.GetByID(ctx, p.ID)
	if err != nil || freshProject == nil || freshProject.RepoPath != p.RepoPath || freshProject.RepoURL != p.RepoURL || (t.AutoPRTargetURL == nil && freshProject.AutoPRTargetURL != p.AutoPRTargetURL) {
		return errors.New("Project repository or Auto-PR repository changed. Review Project Settings before retrying.")
	}
	result, err := NewTaskPullRequestService(runtime.GitHub, s.taskPullRequestRepo).SetTaskCommitStatRepo(s.taskCommitStatRepo).openForTask(ctx, p, t, opts)
	if errors.Is(err, errPublicationUnchanged) {
		if issue == nil || existing == nil {
			return nil
		}
		// Recover the published PR for this issue even if the default branch changed.
		// A reused workflow PR has its own identity because View PR can point elsewhere.
		if existing.ReusedReviewID == "" && (existing.IssueNumber == nil || *existing.IssueNumber != req.IssueNumber ||
			existing.IssueURL != req.IssueURL) {
			return nil
		}
		return resumeGitHubPullRequestReview(ctx, runtime, p, t, issue.AutomationID, req, existing)
	}
	if errors.Is(err, errReplacementDraftNeeded) {
		return prepareDraft()
	}
	if errors.Is(err, errRemoteBranchExists) {
		return errRemoteBranchExists
	}
	if errors.Is(err, errRemotePRChanged) {
		return errRemotePRChanged
	}
	if err != nil {
		var failure *gitPublicationError
		if errors.As(err, &failure) {
			return failure
		}
		return errors.New("Could not start PR publication. Check the task branch and repository configuration.")
	}
	if result == nil || result.Record == nil || result.PullRequest == nil || !IsOpenPullRequestState(result.PullRequest.State) || result.Record.PublishedHeadSHA == "" || result.PullRequest.HeadSHA != result.Record.PublishedHeadSHA {
		return errors.New("Could not verify the published GitHub pull request.")
	}
	if issue != nil {
		repo, err := resolveAutomationProjectGitHubRepository(ctx, runtime.GitHub, p)
		if err != nil {
			return errors.New("Could not verify the workflow repository.")
		}
		if err = recordGitHubPullRequestOpened(ctx, runtime, repo, t, req, result); err != nil {
			return errors.New("Could not record the PR for human review.")
		}
		s.clearGitHubPublicationGoalBlocker(t.ID, result)
	}
	return nil
}

// Never include raw provider errors, response bodies or Git output in task history.
type gitPublicationError struct {
	message string
	cause   error
}

func (e *gitPublicationError) Unwrap() error { return e.cause }

func (e *gitPublicationError) Error() string {
	var response *httpretry.ResponseError
	var network net.Error
	switch {
	case errors.Is(e.cause, context.Canceled):
		return e.message + " The operation was canceled."
	case errors.Is(e.cause, context.DeadlineExceeded):
		return e.message + " The operation timed out."
	case errors.Is(e.cause, persistence.ErrProjectDenied):
		return e.message + " OpenVibely denied access. Check that the task runner has Edit permission on this project."
	case errors.As(e.cause, &response):
		message := fmt.Sprintf("%s GitHub returned HTTP %d.", e.message, response.StatusCode)
		switch response.StatusCode {
		case 401:
			return message + " Reconnect GitHub to refresh your credentials."
		case 403:
			if response.Header.Get("X-RateLimit-Remaining") == "0" || response.Header.Get("Retry-After") != "" {
				return message + " Wait for the rate limit to reset before retrying."
			}
			return message + " Check repository permissions for the connected GitHub account or app."
		case 404:
			return message + " The resource is missing or inaccessible to the GitHub connection."
		case 422:
			detail := strings.ToLower(response.Error())
			switch {
			case strings.Contains(detail, "no commits between"):
				return message + " GitHub found no commits between the base and task branches."
			case strings.Contains(detail, "pull request already exists"):
				return message + " A PR already exists for this branch."
			}
			return message + " GitHub rejected the request. Check the source and target branches."
		case 429:
			return message + " Wait for the rate limit to reset before retrying."
		}
		if response.StatusCode >= 500 {
			return message + " Retry when GitHub is available."
		}
		return message
	case errors.As(e.cause, &network):
		if network.Timeout() {
			return e.message + " The network request timed out."
		}
		return e.message + " Check the network connection to GitHub."
	}
	return e.message
}
