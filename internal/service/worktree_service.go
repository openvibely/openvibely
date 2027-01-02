package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/openvibely/openvibely/internal/applog"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmgitdiff "github.com/openvibely/openvibely/internal/llm/gitdiff"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/util"
	"github.com/openvibely/openvibely/pkg/agenttools"
	"github.com/openvibely/openvibely/pkg/gitidentity"
)

// ErrMergeInProgress is returned when another repository merge, rebase, or
// conflict-recovery mutation is already in progress.
var ErrMergeInProgress = errors.New("repository merge, rebase, or conflict recovery already in progress")

// ErrMergeEligibilityChanged is returned when live task/Git state becomes
// ineligible after the request's initial check but before lease-held mutation.
var ErrMergeEligibilityChanged = errors.New("merge eligibility changed before mutation")

var repositoryWriterLocks sync.Map // canonical Git common directory -> *sync.Mutex

func repositoryWriterLock(key string) *sync.Mutex {
	value, _ := repositoryWriterLocks.LoadOrStore(key, &sync.Mutex{})
	return value.(*sync.Mutex)
}

// Worktree lifecycle locks exclude readers only during creation/removal, not
// during repository writers that may wait for remote or model responses.
// Writers acquire the repository mutation lock before this lock; readers must
// never acquire the repository mutation lock while holding a lifecycle lock.
var worktreeLifecycleLocks sync.Map // canonical Git common directory -> *sync.RWMutex

func worktreeLifecycleLock(repoDir string) *sync.RWMutex {
	value, _ := worktreeLifecycleLocks.LoadOrStore(canonicalRepositoryMutationKey(context.Background(), repoDir), &sync.RWMutex{})
	return value.(*sync.RWMutex)
}

// WithRepositoryMutation serializes every repository-scoped Git writer using
// the same canonical common-directory identity as merge/rebase recovery leases.
func WithRepositoryMutation(repoDir string, mutate func() error) error {
	lock := repositoryWriterLock(canonicalRepositoryMutationKey(context.Background(), repoDir))
	lock.Lock()
	defer lock.Unlock()
	return mutate()
}

func (ws *WorktreeService) WithRepositoryMutation(repoDir string, mutate func() error) error {
	return WithRepositoryMutation(repoDir, mutate)
}

// WorktreeService manages git worktrees for task isolation.
type WorktreeService struct {
	gitWorker       *WorkerService
	syncCredentials *GitHubService
	taskRepo        persistence.TaskStore
	projectRepo     persistence.ProjectStore
	settingsRepo    persistence.SettingsStore
	llmSvc          *LLMService
	taskGoalSvc     *TaskGoalService
	onAutoMerge     func(ctx context.Context, taskID, repoDir, targetBranch string)
}

// repositoryMutationLeases is process-wide because handler, worker, and
// scheduler wiring can hold separate WorktreeService instances while targeting
// the same Git repository.
var repositoryMutationLeases sync.Map // canonical Git common directory -> *atomic.Bool

func NewWorktreeService(taskRepo persistence.TaskStore, projectRepo persistence.ProjectStore, settingsRepo persistence.SettingsStore) *WorktreeService {
	return &WorktreeService{
		taskRepo:     taskRepo,
		projectRepo:  projectRepo,
		settingsRepo: settingsRepo,
	}
}

// SetSyncCredentials supplies the owning server's Git identity for repository fetches.
func (ws *WorktreeService) SetSyncCredentials(github *GitHubService) { ws.syncCredentials = github }

// SetLLMService sets the LLM service for AI-assisted conflict resolution.
func (ws *WorktreeService) SetLLMService(llmSvc *LLMService) {
	ws.llmSvc = llmSvc
}

// SetTaskGoalService enables lease-held goal-state validation for goal-triggered merges.
func (ws *WorktreeService) SetTaskGoalService(taskGoalSvc *TaskGoalService) {
	ws.taskGoalSvc = taskGoalSvc
}

// SetAutoMergeHandler registers the owner notification for verified automatic merges.
func (ws *WorktreeService) SetAutoMergeHandler(handler func(ctx context.Context, taskID, repoDir, targetBranch string)) {
	ws.onAutoMerge = handler
}

// slugify creates a branch-name-safe slug from a string.
func slugify(s string) string {
	s = strings.ToLower(s)
	s = regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(s, "-")
	s = regexp.MustCompile(`-+`).ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 50 {
		s = s[:50]
	}
	return s
}

// IsGitRepo checks if the given directory is inside a git repository.
func IsGitRepo(dir string) bool {
	return IsGitRepoContext(context.Background(), dir)
}

// IsGitRepoContext checks if the given directory is inside a git repository.
func IsGitRepoContext(ctx context.Context, dir string) bool {
	if dir == "" {
		return false
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--is-inside-work-tree")
	cmd.Dir = dir
	return cmd.Run() == nil
}

// GetDefaultBranch returns the name of the default branch (main or master).
func GetDefaultBranch(repoDir string) string {
	return GetDefaultBranchContext(context.Background(), repoDir)
}

// GetDefaultBranchContext returns the name of the default branch (main or master).
func GetDefaultBranchContext(ctx context.Context, repoDir string) string {
	cmd := exec.CommandContext(ctx, "git", "symbolic-ref", "refs/remotes/origin/HEAD", "--short")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err == nil {
		branch := strings.TrimSpace(string(out))
		// Strip "origin/" prefix
		parts := strings.SplitN(branch, "/", 2)
		if len(parts) == 2 {
			return parts[1]
		}
		return branch
	}
	// Fallback: check if main or master branch exists
	for _, name := range []string{"main", "master"} {
		checkCmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "refs/heads/"+name)
		checkCmd.Dir = repoDir
		if checkCmd.Run() == nil {
			return name
		}
	}
	return "main"
}

// GetCurrentBranch returns the current branch name.
func GetCurrentBranch(repoDir string) string {
	cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func GitStatusPorcelain(ctx context.Context, repoDir string) (string, error) {
	cmd := diffGitCommand(ctx, "status", "--porcelain")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// SetupWorktree creates a git worktree for a task.
// For chained tasks with lineage metadata (BaseCommitSHA/BaseBranch), the worktree
// is created from the parent's commit SHA so child tasks inherit parent code changes.
// Returns the worktree path and branch name, or error.
func (ws *WorktreeService) SetupWorktree(ctx context.Context, task *models.Task, repoDir string) (worktreePath string, branchName string, err error) {
	if task.SharedWorker() {
		dir, err := ws.SharedDirectory(ctx, task)
		return dir, "", err
	}
	return ws.setupWorktree(ctx, task, repoDir, false)
}

// SetupFollowupWorktree resolves the worktree for a task-thread follow-up. Terminal
// merged/stale tasks continue from the current merge target on a fresh follow-up
// branch instead of trying to merge current target back into the historical branch.
// The returned skipStartupSync flag is true when the new branch was just created
// from the current target and therefore does not need startup auto-sync.
func (ws *WorktreeService) SetupFollowupWorktree(ctx context.Context, task *models.Task, repoDir string) (worktreePath string, branchName string, skipStartupSync bool, err error) {
	if task.SharedWorker() {
		dir, err := ws.SharedDirectory(ctx, task)
		return dir, "", true, err
	}
	if repoDir == "" || !IsGitRepo(repoDir) {
		return "", "", false, fmt.Errorf("not a git repository: %s", repoDir)
	}

	if ws.shouldReuseStoredFollowupWorktree(ctx, task, repoDir) {
		applog.Infof("[worktree] reusing stored follow-up worktree task=%s path=%s branch=%s", task.ID, task.WorktreePath, task.WorktreeBranch)
		if updateErr := ws.taskRepo.UpdateWorktreeInfo(ctx, task.ID, task.WorktreePath, task.WorktreeBranch); updateErr != nil {
			applog.Infof("[worktree] error updating stored follow-up worktree info: %v", updateErr)
		}
		return task.WorktreePath, task.WorktreeBranch, false, nil
	}

	if ws.shouldContinueFollowupFromCurrentTarget(task, repoDir) {
		wtPath, wtBranch, setupErr := ws.setupWorktree(ctx, task, repoDir, true)
		return wtPath, wtBranch, true, setupErr
	}

	wtPath, wtBranch, setupErr := ws.SetupWorktree(ctx, task, repoDir)
	return wtPath, wtBranch, false, setupErr
}

func (ws *WorktreeService) setupWorktree(ctx context.Context, task *models.Task, repoDir string, continueFromCurrentTarget bool) (worktreePath string, branchName string, err error) {
	err = ws.WithRepositoryMutation(repoDir, func() error {
		// Keep fetch, target update and creation under the same writer lock.
		// Network waits must not hold the worktree lifecycle lock.
		syncBranch := ""
		if ws.projectRepo != nil && task.ProjectID != "" {
			project, loadErr := ws.projectRepo.GetByID(ctx, task.ProjectID)
			if loadErr != nil {
				return fmt.Errorf("loading repository sync settings: %w", loadErr)
			}
			if project != nil && project.RepositorySync.Trigger == models.SyncBeforeTask {
				if project.RepoPath != repoDir {
					return errors.New("project checkout changed before sync")
				}
				if _, syncErr := ws.syncRepositoryLocked(ctx, project, project.RepositorySync); syncErr != nil {
					return fmt.Errorf("repository sync: %w", syncErr)
				}
				syncBranch = project.RepositorySync.Branch
			}
		}
		var setupErr error
		worktreePath, branchName, setupErr = ws.setupWorktreeUnlocked(ctx, task, repoDir, continueFromCurrentTarget, syncBranch)
		return setupErr
	})
	return worktreePath, branchName, err
}

// TaskWorktreeBranch is the standard initial branch name for a task.
func TaskWorktreeBranch(task *models.Task) string {
	if task == nil || len(task.ID) < 8 {
		return ""
	}
	slug := slugify(task.Title)
	if slug == "" {
		slug = task.ID[:8]
	}
	return fmt.Sprintf("task/%s-%s", task.ID[:8], slug)
}

func TaskWorktreePath(repoDir, taskID string) string {
	return filepath.Join(repoDir, ".worktrees", "task_"+taskID)
}

// CreateTaskCheckout creates a task checkout at baseRef, or reuses its existing
// branch. Callers serialize repository mutations and validate checkout ownership.
func CreateTaskCheckout(ctx context.Context, repoDir, worktreePath, branchName, baseRef string) error {
	// Check if branch already exists
	checkBranch := exec.Command("git", "rev-parse", "--verify", "refs/heads/"+branchName)
	checkBranch.Dir = repoDir
	branchExists := checkBranch.Run() == nil

	if branchExists {
		// Branch exists, create worktree pointing to it
		cmd := exec.Command("git", "worktree", "add", worktreePath, branchName)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("creating worktree for existing branch: %w: %s", err, string(out))
		}
	} else {
		// Creating a new branch requires a real commit. Existing task branches and
		// worktrees remain reusable even if their original base was renamed later.
		verifyBase := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--quiet", baseRef+"^{commit}")
		verifyBase.Dir = repoDir
		out, verifyErr := verifyBase.CombinedOutput()
		if verifyErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return fmt.Errorf("verifying worktree base %q: %w", baseRef, ctxErr)
			}
			if exitErr, ok := verifyErr.(*exec.ExitError); ok && exitErr.ExitCode() == 1 && strings.TrimSpace(string(out)) == "" {
				return fmt.Errorf("repository has no commit for worktree base %q; create an initial local commit before running coding tasks", baseRef)
			}
			return fmt.Errorf("verifying worktree base %q: %w: %s", baseRef, verifyErr, strings.TrimSpace(string(out)))
		}

		// Create new branch from the resolved base ref
		cmd := exec.Command("git", "worktree", "add", "-b", branchName, worktreePath, baseRef)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("creating worktree from base %s: %w: %s", baseRef, err, string(out))
		}
	}

	return nil
}

func (ws *WorktreeService) setupWorktreeUnlocked(ctx context.Context, task *models.Task, repoDir string, continueFromCurrentTarget bool, syncBranch string) (worktreePath string, branchName string, err error) {
	lock := worktreeLifecycleLock(repoDir)
	lock.Lock()
	defer lock.Unlock()
	if repoDir == "" || !IsGitRepo(repoDir) {
		return "", "", fmt.Errorf("not a git repository: %s", repoDir)
	}

	baseRef := ws.resolveWorktreeBaseRef(ctx, task, repoDir, continueFromCurrentTarget)
	if syncBranch != "" && task.BaseCommitSHA == "" && task.BaseBranch == "" && task.MergeTargetBranch == "" && ws.getGlobalMergeTarget(ctx) == "" {
		baseRef = syncBranch
	}
	if baseRef == "" {
		return "", "", fmt.Errorf("could not resolve base ref for task %s", task.ID)
	}

	// If this is a chained task and we couldn't resolve lineage, log a clear error
	if !continueFromCurrentTarget && task.ParentTaskID != nil && task.BaseCommitSHA != "" && baseRef != task.BaseCommitSHA {
		applog.Infof("[worktree] WARNING: chained task %s could not use parent lineage SHA %s, using fallback base %s", task.ID, task.BaseCommitSHA, baseRef)
	}

	// Create branch name from task
	branchName = TaskWorktreeBranch(task)
	if continueFromCurrentTarget {
		branchName = fmt.Sprintf("task/%s-followup-%d", task.ID[:8], time.Now().UnixNano())
	}

	// Worktree directory
	worktreePath = TaskWorktreePath(repoDir, task.ID)
	if continueFromCurrentTarget {
		worktreePath = filepath.Join(repoDir, ".worktrees", fmt.Sprintf("task_%s_followup_%d", task.ID, time.Now().UnixNano()))
	}

	// Check if worktree already exists
	if !continueFromCurrentTarget {
		if storedPath, storedBranch, ok := ws.existingStoredWorktree(task); ok {
			applog.Infof("[worktree] stored worktree already exists at %s, reusing", storedPath)
			if updateErr := ws.taskRepo.UpdateWorktreeInfo(ctx, task.ID, storedPath, storedBranch); updateErr != nil {
				applog.Infof("[worktree] error updating worktree info: %v", updateErr)
			}
			return storedPath, storedBranch, nil
		}
		if _, err := os.Stat(worktreePath); err == nil {
			applog.Infof("[worktree] worktree already exists at %s, reusing", worktreePath)
			if updateErr := ws.taskRepo.UpdateWorktreeInfo(ctx, task.ID, worktreePath, branchName); updateErr != nil {
				applog.Infof("[worktree] error updating worktree info: %v", updateErr)
			}
			return worktreePath, branchName, nil
		}
	}

	// Keep lineage commits intact and disambiguate named bases from tags.
	checkoutRef := baseRef
	if continueFromCurrentTarget || baseRef != task.BaseCommitSHA {
		checkoutRef = "refs/heads/" + baseRef
	}
	if err := CreateTaskCheckout(ctx, repoDir, worktreePath, branchName, checkoutRef); err != nil {
		return "", "", err
	}

	applog.Infof("[worktree] created worktree at %s on branch %s (base: %s) for task %s (lineage_depth=%d)", worktreePath, branchName, baseRef, task.ID, task.LineageDepth)

	// Update task record with worktree info
	if updateErr := ws.taskRepo.UpdateWorktreeInfo(ctx, task.ID, worktreePath, branchName); updateErr != nil {
		applog.Infof("[worktree] error updating worktree info: %v", updateErr)
	}
	if task.MergeTargetBranch == "" {
		mergeTarget := baseRef
		if !continueFromCurrentTarget && task.BaseBranch != "" {
			// Use parent's branch as merge target so changes merge back correctly.
			mergeTarget = task.BaseBranch
		}
		task.MergeTargetBranch = mergeTarget
		if updateErr := ws.taskRepo.UpdateMergeTargetBranch(ctx, task.ID, mergeTarget); updateErr != nil {
			applog.Infof("[worktree] error setting merge target branch: %v", updateErr)
		}
	}

	return worktreePath, branchName, nil
}

func (ws *WorktreeService) resolveWorktreeBaseRef(ctx context.Context, task *models.Task, repoDir string, continueFromCurrentTarget bool) string {
	if continueFromCurrentTarget {
		baseRef := task.MergeTargetBranch
		if baseRef == "" {
			baseRef = ws.getGlobalMergeTarget(ctx)
		}
		if baseRef == "" {
			baseRef = GetDefaultBranch(repoDir)
		}
		return baseRef
	}

	// Determine the base ref to branch from.
	// Priority for chained tasks: BaseCommitSHA > BaseBranch > MergeTargetBranch > global > default
	baseRef := ""
	if task.BaseCommitSHA != "" {
		// Verify the SHA exists in the repo
		checkSHA := exec.Command("git", "cat-file", "-t", task.BaseCommitSHA)
		checkSHA.Dir = repoDir
		if checkSHA.Run() == nil {
			baseRef = task.BaseCommitSHA
			applog.Infof("[worktree] using lineage commit SHA %s as base for task %s (depth=%d)", baseRef, task.ID, task.LineageDepth)
		} else {
			applog.Infof("[worktree] lineage commit SHA %s not found in repo for task %s, falling back", task.BaseCommitSHA, task.ID)
		}
	}
	if baseRef == "" && task.BaseBranch != "" {
		// Verify the branch exists
		checkBr := exec.Command("git", "rev-parse", "--verify", "refs/heads/"+task.BaseBranch)
		checkBr.Dir = repoDir
		if checkBr.Run() == nil {
			baseRef = task.BaseBranch
			applog.Infof("[worktree] using lineage branch %s as base for task %s (depth=%d)", baseRef, task.ID, task.LineageDepth)
		} else {
			applog.Infof("[worktree] lineage branch %s not found in repo for task %s, falling back", task.BaseBranch, task.ID)
		}
	}

	// Standard fallback chain for non-chained tasks or if lineage refs not found
	if baseRef == "" {
		baseRef = task.MergeTargetBranch
		if baseRef == "" {
			baseRef = ws.getGlobalMergeTarget(ctx)
		}
		if baseRef == "" {
			baseRef = GetDefaultBranch(repoDir)
		}
	}
	return baseRef
}

func (ws *WorktreeService) existingStoredWorktree(task *models.Task) (string, string, bool) {
	if task.WorktreePath == "" || task.WorktreeBranch == "" {
		return "", "", false
	}
	if _, err := os.Stat(task.WorktreePath); err != nil {
		return "", "", false
	}
	return task.WorktreePath, task.WorktreeBranch, true
}

func (ws *WorktreeService) shouldContinueFollowupFromCurrentTarget(task *models.Task, repoDir string) bool {
	// Cleanup clears both fields, and follow-up admission may already have
	// queued the lead. Restore from the target just as SharedDirectory does.
	if task != nil && task.SwarmRole == models.SwarmRoleParent && task.SwarmStatus == models.DynamicSwarm && task.WorktreePath == "" && task.WorktreeBranch == "" {
		return true
	}
	if task == nil || !models.IsTerminalStatus(task.Status) {
		return false
	}
	if task.MergeStatus == models.MergeStatusMerged || task.MergeStatus == models.MergeStatusConflict {
		return true
	}
	return task.WorktreeBranch != "" && ws.isBranchTipMergedIntoTarget(repoDir, task.WorktreeBranch, task.MergeTargetBranch)
}

func (ws *WorktreeService) shouldReuseStoredFollowupWorktree(ctx context.Context, task *models.Task, repoDir string) bool {
	if task == nil || task.WorktreePath == "" || task.WorktreeBranch == "" || !strings.Contains(task.WorktreeBranch, "-followup-") {
		return false
	}
	if _, err := os.Stat(task.WorktreePath); err != nil {
		return false
	}
	status, err := GitStatusPorcelain(ctx, task.WorktreePath)
	if err != nil {
		return false
	}
	if strings.TrimSpace(status) != "" {
		return true
	}
	if task.MergeStatus == models.MergeStatusMerged || task.MergeStatus == models.MergeStatusConflict {
		return !ws.branchHasCommitsBeyondTarget(repoDir, task.WorktreeBranch, task.MergeTargetBranch)
	}
	return true
}

func (ws *WorktreeService) isBranchTipMergedIntoTarget(repoDir, branchName, targetBranch string) bool {
	if branchName == "" {
		return false
	}
	if targetBranch == "" {
		targetBranch = GetDefaultBranch(repoDir)
	}
	if models.IsSelfTarget(branchName, targetBranch) {
		return false
	}
	cmd := exec.Command("git", "merge-base", "--is-ancestor", "refs/heads/"+branchName, "refs/heads/"+targetBranch)
	cmd.Dir = repoDir
	return cmd.Run() == nil
}

func (ws *WorktreeService) branchHasCommitsBeyondTarget(repoDir, branchName, targetBranch string) bool {
	if branchName == "" {
		return false
	}
	if targetBranch == "" {
		targetBranch = GetDefaultBranch(repoDir)
	}
	cmd := exec.Command("git", "rev-list", "--count", fmt.Sprintf("refs/heads/%s..refs/heads/%s", targetBranch, branchName))
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != "0"
}

func worktreeHasActiveMerge(worktreePath string) bool {
	if worktreePath == "" {
		return false
	}
	cmd := exec.Command("git", "rev-parse", "--git-path", "MERGE_HEAD")
	cmd.Dir = worktreePath
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	mergeHeadPath := strings.TrimSpace(string(out))
	if !filepath.IsAbs(mergeHeadPath) {
		mergeHeadPath = filepath.Join(worktreePath, mergeHeadPath)
	}
	_, statErr := os.Stat(mergeHeadPath)
	return statErr == nil
}

func worktreeHasConflictFiles(worktreePath string) bool {
	return len(detectConflicts(worktreePath)) > 0
}

func (ws *WorktreeService) recordMergeConflict(ctx context.Context, task *models.Task, active bool) {
	if ws.taskRepo == nil || task == nil {
		return
	}
	if err := ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusConflict); err != nil {
		applog.Infof("[worktree] error recording merge conflict status for task %s: %v", task.ID, err)
	}
	var err error
	if active {
		err = ws.taskRepo.SetActiveMergeConflictOwner(ctx, task.ProjectID, task.ID)
	} else {
		err = ws.taskRepo.ClearActiveMergeConflictOwner(ctx, task.ID)
	}
	if err != nil {
		applog.Infof("[worktree] error recording active merge conflict ownership for task %s: %v", task.ID, err)
	}
}

func (ws *WorktreeService) clearMergeConflictOwner(ctx context.Context, taskID string) {
	if ws.taskRepo == nil || taskID == "" {
		return
	}
	if err := ws.taskRepo.ClearActiveMergeConflictOwner(ctx, taskID); err != nil {
		applog.Infof("[worktree] error clearing active merge conflict ownership for task %s: %v", taskID, err)
	}
}

func (ws *WorktreeService) clearStaleConflictStatusIfClean(ctx context.Context, task *models.Task) {
	if task == nil || task.MergeStatus != models.MergeStatusConflict || task.WorktreePath == "" || ws.taskRepo == nil {
		return
	}
	status, err := GitStatusPorcelain(ctx, task.WorktreePath)
	if err != nil || strings.TrimSpace(status) != "" || worktreeHasActiveMerge(task.WorktreePath) || worktreeHasConflictFiles(task.WorktreePath) {
		return
	}
	if err := ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusPending); err != nil {
		applog.Infof("[worktree] error clearing stale conflict status for task %s: %v", task.ID, err)
		return
	}
	task.MergeStatus = models.MergeStatusPending
	applog.Infof("[worktree] cleared stale conflict status for task %s after clean aborted merge state", task.ID)
}

// StartupSyncConflictError reports a startup merge conflict that Git aborted
// successfully, leaving the task worktree safe for the follow-up agent to use.
type StartupSyncConflictError struct {
	TargetBranch  string
	TaskBranch    string
	WorktreePath  string
	ConflictFiles []string
}

func (e *StartupSyncConflictError) Error() string {
	return fmt.Sprintf("startup auto-merge conflict while merging %s into %s (conflicts: %s); merge was aborted and conflict resolution is required in %s", e.TargetBranch, e.TaskBranch, strings.Join(e.ConflictFiles, ", "), e.WorktreePath)
}

// StartupSyncConflictContext turns an aborted startup merge conflict into
// recovery instructions for an agent that can continue in the clean,
// preserved task worktree.
func StartupSyncConflictContext(conflict *StartupSyncConflictError) string {
	if conflict == nil {
		return ""
	}
	return fmt.Sprintf("# Worktree Sync Warning\n\nStartup sync could not merge %s into %s because Git reported conflicts in: %s. The merge was aborted before this turn started, so the preserved worktree is clean but may be behind or diverged from %s. Before handling the task, run the merge in %s, resolve the conflicts while preserving both the task changes and current target changes, then build, test, and commit the resolution. Sync error: %v", conflict.TargetBranch, conflict.TaskBranch, strings.Join(conflict.ConflictFiles, ", "), conflict.TargetBranch, conflict.WorktreePath, conflict)
}

// SyncWorktreeFromMainAtStart updates a task branch with the latest local
// merge target/default branch before task execution begins. It only runs when
// the worktree is clean and does not implicitly fetch or merge remote branches.
func (ws *WorktreeService) SyncWorktreeFromMainAtStart(ctx context.Context, task *models.Task, repoDir string) error {
	if task != nil && task.SwarmStatus == models.DynamicSwarm {
		return nil
	}
	return ws.WithRepositoryMutation(repoDir, func() error {
		return ws.syncWorktreeFromMainAtStartUnlocked(ctx, task, repoDir)
	})
}

func (ws *WorktreeService) syncWorktreeFromMainAtStartUnlocked(ctx context.Context, task *models.Task, repoDir string) error {
	if ws.llmSvc != nil {
		ctx = ws.llmSvc.gitContext(ctx)
	}
	if task == nil || task.WorktreePath == "" {
		return nil
	}

	runGit := func(dir string, args ...string) ([]byte, error) {
		cmdCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		for attempt := 0; ; attempt++ {
			cmd := gitidentity.Command(cmdCtx, args...)
			cmd.Dir = dir
			cmd.Env = append(cmd.Env,
				"GIT_TERMINAL_PROMPT=0",
				"GIT_ASKPASS=true",
				"SSH_ASKPASS=true",
			)
			if len(args) > 0 && args[0] == "status" {
				cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0")
			}
			out, err := cmd.CombinedOutput()
			// Another Git process may briefly own the index. Retry only this
			// contention error after 1s and 2s, without deleting a lock owned by
			// another process.
			if err == nil || attempt >= 2 || !strings.Contains(string(out), "index.lock") || !strings.Contains(string(out), "File exists") {
				return out, err
			}
			timer := time.NewTimer(time.Duration(attempt+1) * time.Second)
			select {
			case <-cmdCtx.Done():
				timer.Stop()
				return out, cmdCtx.Err()
			case <-timer.C:
			}
		}
	}

	currentBranch := GetCurrentBranch(task.WorktreePath)
	if currentBranch == "" {
		currentBranch = task.WorktreeBranch
	}
	applog.Infof("[worktree] startup auto-merge check task=%s worktree=%s branch=%s", task.ID, task.WorktreePath, currentBranch)

	statusOut, statusErr := runGit(task.WorktreePath, "status", "--porcelain")
	if statusErr != nil {
		applog.Infof("[worktree] startup auto-merge failed task=%s unable to read git status: %v", task.ID, statusErr)
		return fmt.Errorf("could not check worktree status in %s: %w: %s", task.WorktreePath, statusErr, strings.TrimSpace(string(statusOut)))
	}
	if strings.TrimSpace(string(statusOut)) != "" {
		applog.Infof("[worktree] startup auto-merge skipped task=%s branch=%s reason=dirty_worktree", task.ID, currentBranch)
		return nil
	}
	ws.clearStaleConflictStatusIfClean(ctx, task)

	syncBranch := task.MergeTargetBranch
	if syncBranch == "" {
		if _, err := runGit(repoDir, "show-ref", "--verify", "--quiet", "refs/heads/main"); err == nil {
			syncBranch = "main"
		} else {
			syncBranch = GetDefaultBranch(repoDir)
		}
	}

	mergeSource := syncBranch
	applog.Infof("[worktree] startup auto-merge task=%s using local %s", task.ID, mergeSource)

	mergeOut, mergeErr := runGit(task.WorktreePath, "merge", "--no-edit", "refs/heads/"+mergeSource)
	mergeMsg := strings.TrimSpace(string(mergeOut))
	if mergeErr != nil {
		conflictFiles := detectConflicts(task.WorktreePath)
		if len(conflictFiles) > 0 {
			abortErr := abortMergeLocked(task.WorktreePath)
			ws.recordMergeConflict(ctx, task, false)
			conflictErr := &StartupSyncConflictError{
				TargetBranch:  mergeSource,
				TaskBranch:    currentBranch,
				WorktreePath:  task.WorktreePath,
				ConflictFiles: append([]string(nil), conflictFiles...),
			}
			if abortErr != nil {
				err := fmt.Errorf("%s; additionally, git merge --abort failed: %v", conflictErr, abortErr)
				applog.Infof("[worktree] startup auto-merge failed task=%s reason=conflict details=%s", task.ID, err)
				return err
			}
			applog.Infof("[worktree] startup auto-merge failed task=%s reason=conflict details=%s", task.ID, conflictErr)
			return conflictErr
		}

		if mergeMsg == "" {
			mergeMsg = mergeErr.Error()
		}
		applog.Infof("[worktree] startup auto-merge failed task=%s branch=%s source=%s error=%s", task.ID, currentBranch, mergeSource, mergeMsg)
		return fmt.Errorf("startup auto-merge failed while merging %s into %s: %s", mergeSource, currentBranch, mergeMsg)
	}

	if mergeMsg == "" {
		mergeMsg = "already up to date"
	}
	applog.Infof("[worktree] startup auto-merge ran task=%s branch=%s source=%s result=%s", task.ID, currentBranch, mergeSource, mergeMsg)
	return nil
}

type WorktreeCommitPhase string

const (
	WorktreeCommitPhaseInitial  WorktreeCommitPhase = "initial"
	WorktreeCommitPhaseFollowup WorktreeCommitPhase = "followup"
	WorktreeCommitPhaseMerge    WorktreeCommitPhase = "merge-prep"
)

type WorktreeCommitMessageContext struct {
	Phase       WorktreeCommitPhase
	TaskTitle   string
	TurnIntent  string
	Summary     string
	DiffSummary string
}

type WorktreeTaskOutputFinalizationOptions struct {
	TurnIntent    string
	Summary       string
	Agent         *models.LLMConfig
	LLMService    *LLMService
	DiffSummary   string
	SkipSummarize bool
}

type WorktreeTaskOutputFinalizationResult struct {
	Finalized      bool
	WorktreeBranch string
	TargetBranch   string
	DiffOutput     string
	CommitError    error
}

// BuildWorktreeCommitMessage builds a descriptive commit message from the
// current uncommitted worktree diff. If an LLM summary produced from the actual
// diff is available, it wins; otherwise the fallback is deterministic from the
// changed paths/statuses and never from stale task text.
func BuildWorktreeCommitMessage(worktreePath string, ctx WorktreeCommitMessageContext) string {
	if subject := worktreeChangeSubject(worktreePath, ctx.DiffSummary); subject != "" {
		return subject
	}
	return fallbackCommitSummary(ctx.Phase)
}

func worktreeChangeSubject(worktreePath, diffSummary string) string {
	if summaries := summarizeCommitIntents(diffSummary); len(summaries) > 0 {
		return summaries[0]
	}
	return summarizeCommitChanges(collectWorktreeCommitChanges(worktreePath))
}

type worktreeCommitChange struct {
	Path   string
	Status string
}

func collectWorktreeCommitChanges(worktreePath string) []worktreeCommitChange {
	status := collectWorktreeCommitStatus(worktreePath)
	if status == "" {
		return nil
	}
	changes := make([]worktreeCommitChange, 0)
	for _, line := range strings.Split(status, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		status := strings.TrimSpace(line[:minInt(2, len(line))])
		path := strings.TrimSpace(line[minInt(3, len(line)):])
		if strings.Contains(path, " -> ") {
			parts := strings.Split(path, " -> ")
			path = parts[len(parts)-1]
		}
		path = strings.Trim(path, `"`)
		if path == "" {
			continue
		}
		changes = append(changes, worktreeCommitChange{Path: path, Status: status})
	}
	return changes
}

func collectWorktreeCommitStatus(worktreePath string) string {
	if worktreePath == "" {
		return ""
	}
	cmd := diffGitCommand(context.Background(), "status", "--porcelain", "--untracked-files=all")
	cmd.Dir = worktreePath
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(out), "\r\n")
}

func BuildWorktreeCommitDiffContext(worktreePath string) string {
	status := collectWorktreeCommitStatus(worktreePath)
	if status == "" {
		return ""
	}
	parts := []string{"Changed files and statuses:\n" + status}
	if diff := collectGitDiff(worktreePath, "diff", "--unified=3", "--", "."); diff != "" {
		parts = append(parts, "Diff hunks:\n"+diff)
	}
	if stagedDiff := collectGitDiff(worktreePath, "diff", "--cached", "--unified=3", "--", "."); stagedDiff != "" {
		parts = append(parts, "Staged diff hunks:\n"+stagedDiff)
	}
	if untracked := collectUntrackedFileSnippets(worktreePath, status); untracked != "" {
		parts = append(parts, "Untracked file snippets:\n"+untracked)
	}
	return truncateCommitDiffContext(strings.Join(parts, "\n\n"))
}

func collectGitDiff(worktreePath string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = worktreePath
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func collectUntrackedFileSnippets(worktreePath string, status string) string {
	const maxFiles = 5
	snippets := make([]string, 0)
	for _, line := range strings.Split(status, "\n") {
		if !strings.HasPrefix(line, "??") {
			continue
		}
		path := strings.TrimSpace(line[minInt(3, len(line)):])
		path = strings.Trim(path, `"`)
		if path == "" || strings.Contains(path, "..") || filepath.IsAbs(path) {
			continue
		}
		fullPath := filepath.Join(worktreePath, path)
		info, err := os.Lstat(fullPath)
		if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 64*1024 {
			continue
		}
		if !isResolvedPathInside(worktreePath, fullPath) {
			continue
		}
		data, err := os.ReadFile(fullPath)
		if err != nil || !looksTextForCommitSummary(data) {
			continue
		}
		content := strings.TrimSpace(string(data))
		if content == "" {
			continue
		}
		snippets = append(snippets, fmt.Sprintf("--- %s ---\n%s", path, truncateCommitSnippet(content, 2000)))
		if len(snippets) >= maxFiles {
			break
		}
	}
	return strings.Join(snippets, "\n\n")
}

func isResolvedPathInside(root string, path string) bool {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedPath)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func looksTextForCommitSummary(data []byte) bool {
	for _, b := range data {
		if b == 0 {
			return false
		}
	}
	return true
}

func truncateCommitSnippet(value string, max int) string {
	value = strings.Join(strings.Fields(value), " ")
	if len(value) <= max {
		return value
	}
	return strings.TrimSpace(value[:max])
}

func truncateCommitDiffContext(value string) string {
	const maxLen = 12000
	value = strings.TrimSpace(value)
	if len(value) <= maxLen {
		return value
	}
	return strings.TrimSpace(value[:maxLen]) + "\n[diff truncated]"
}

func summarizeCommitIntents(values ...string) []string {
	summaries := make([]string, 0, len(values))
	seen := make(map[string]bool)
	for _, value := range values {
		for _, summary := range summarizeCommitIntentLines(value) {
			key := strings.ToLower(summary)
			if seen[key] {
				continue
			}
			seen[key] = true
			summaries = append(summaries, summary)
		}
	}
	return summaries
}

func summarizeCommitIntentLines(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	value = strings.ReplaceAll(value, "\r\n", "\n")
	for _, prefix := range []string{"IMPORTANT:", "TASK CREATION:", "---", "RESPONSE FORMAT REQUIREMENT:"} {
		if idx := strings.Index(value, prefix); idx > 0 {
			value = strings.TrimSpace(value[:idx])
		}
	}
	summaries := make([]string, 0, 1)
	for _, line := range strings.Split(value, "\n") {
		line = cleanCommitSubject(line)
		if line == "" || isCommitSubjectBoilerplate(line) {
			continue
		}
		summaries = append(summaries, truncateCommitSubject(line))
		if len(summaries) >= 3 {
			break
		}
	}
	return summaries
}

func cleanCommitSubject(value string) string {
	value = strings.TrimSpace(value)
	value = strings.Trim(value, "`*_#:-. ")
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	lower := strings.ToLower(value)
	for _, prefix := range []string{"please ", "can you ", "could you ", "would you ", "task: ", "title: "} {
		if strings.HasPrefix(lower, prefix) {
			value = strings.TrimSpace(value[len(prefix):])
			lower = strings.ToLower(value)
		}
	}
	value = stripConventionalCommitPrefix(value)
	value = strings.TrimSuffix(value, ".")
	if value == "" {
		return ""
	}
	return uppercaseInitial(value)
}

func isCommitSubjectBoilerplate(value string) bool {
	trimmed := strings.TrimSpace(value)
	if regexp.MustCompile(`(?i)^\[status:\s*(success|failed|needs_followup)(\s*\|[^\]]*)?\]$`).MatchString(trimmed) {
		return true
	}
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "status:") ||
		strings.HasPrefix(lower, "using tool") ||
		strings.HasPrefix(lower, "tool ") ||
		strings.HasPrefix(lower, "create_task") ||
		strings.HasPrefix(lower, "changed files:") ||
		strings.HasPrefix(lower, "files changed:") ||
		strings.HasPrefix(lower, "modified files:") ||
		strings.HasPrefix(lower, "status failed") ||
		strings.HasPrefix(lower, "status success") ||
		strings.HasPrefix(lower, "status needs_followup")
}

func uppercaseInitial(value string) string {
	if value == "" {
		return ""
	}
	first, size := utf8.DecodeRuneInString(value)
	if first == utf8.RuneError && size == 0 {
		return value
	}
	return string(unicode.ToUpper(first)) + value[size:]
}

func truncateCommitSubject(value string) string {
	const maxLen = 72
	value = strings.Join(strings.Fields(value), " ")
	if len(value) <= maxLen {
		return value
	}
	cut := strings.LastIndex(value[:maxLen], " ")
	if cut < 40 {
		return util.TruncateWithSuffix(value, maxLen, "")
	}
	return strings.TrimSpace(value[:cut])
}

func fallbackCommitSummary(phase WorktreeCommitPhase) string {
	switch phase {
	case WorktreeCommitPhaseFollowup:
		return "Refine changes"
	case WorktreeCommitPhaseMerge:
		return "Prepare changes for merge"
	default:
		return "Update changes"
	}
}

func stripConventionalCommitPrefix(value string) string {
	trimmed := strings.TrimSpace(value)
	stripped := regexp.MustCompile(`(?i)^(build|chore|ci|docs|feat|fix|perf|refactor|revert|style|test)(\([^)]+\))?!?:\s+`).ReplaceAllString(trimmed, "")
	if stripped == "" {
		return trimmed
	}
	return strings.TrimSpace(stripped)
}

func summarizeCommitChanges(changes []worktreeCommitChange) string {
	if len(changes) == 0 {
		return ""
	}
	verb := commitChangeVerb(changes)
	if len(changes) == 1 {
		return fmt.Sprintf("%s %s", verb, changeLabel(changes[0].Path))
	}
	return fmt.Sprintf("%s %s", verb, commonChangeLabel(changes))
}

func commitChangeVerb(changes []worktreeCommitChange) string {
	verb := "Update"
	for _, change := range changes {
		if strings.HasPrefix(change.Status, "A") || strings.HasPrefix(change.Status, "??") {
			return "Add"
		}
		if strings.HasPrefix(change.Status, "D") {
			verb = "Remove"
		}
	}
	return verb
}

func commonChangeLabel(changes []worktreeCommitChange) string {
	if len(changes) == 0 {
		return "changes"
	}
	if label := commonDirectoryLabel(changes); label != "" {
		return label
	}
	if label := commonBaseWordLabel(changes); label != "" {
		return label
	}
	return fmt.Sprintf("%d files", len(changes))
}

func commonDirectoryLabel(changes []worktreeCommitChange) string {
	firstDir := filepath.Dir(changes[0].Path)
	if firstDir == "." || firstDir == "" {
		return ""
	}
	for _, change := range changes[1:] {
		if filepath.Dir(change.Path) != firstDir {
			return ""
		}
	}
	return fmt.Sprintf("%s files", pathLabel(firstDir))
}

func commonBaseWordLabel(changes []worktreeCommitChange) string {
	counts := make(map[string]int)
	for _, change := range changes {
		seenForPath := make(map[string]bool)
		for _, token := range pathTokens(change.Path) {
			if seenForPath[token] {
				continue
			}
			seenForPath[token] = true
			counts[token]++
		}
	}
	for _, token := range pathTokens(changes[0].Path) {
		if counts[token] == len(changes) {
			return pluralizeCommitLabel(token)
		}
	}
	return ""
}

func changeLabel(path string) string {
	base := filepath.Base(path)
	if base == "." || base == string(filepath.Separator) || base == "" {
		return "files"
	}
	lowerBase := strings.ToLower(base)
	if lowerBase == "readme.md" {
		return "README.md"
	}
	if lowerBase == "go.mod" || lowerBase == "go.sum" || lowerBase == "makefile" {
		return base
	}
	ext := strings.ToLower(filepath.Ext(base))
	name := strings.TrimSuffix(base, filepath.Ext(base))
	label := pathLabel(name)
	if label == "" {
		return base
	}
	if label == "tests" {
		if parent := pathLabel(filepath.Base(filepath.Dir(path))); parent != "" && parent != "tests" {
			label = parent + " " + label
		}
	}
	if ext == ".templ" && !strings.HasSuffix(label, " template") {
		label += " template"
	}
	return label
}

func pathLabel(value string) string {
	words := pathWords(value)
	if len(words) == 0 {
		return ""
	}
	if len(words) > 1 && words[len(words)-1] == "test" {
		words = append(words[:len(words)-1], "tests")
	}
	return strings.Join(words, " ")
}

func pathWords(value string) []string {
	parts := splitPathTokens(value)
	words := make([]string, 0, len(parts))
	for _, part := range parts {
		if isPathTokenNoise(part) {
			continue
		}
		words = append(words, part)
	}
	return words
}

func pathTokens(path string) []string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	tokens := make([]string, 0)
	for _, token := range splitPathTokens(path) {
		if !isPathTokenNoise(token) {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

func splitPathTokens(value string) []string {
	fields := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	tokens := make([]string, 0, len(fields))
	for _, field := range fields {
		if len(field) >= 3 {
			tokens = append(tokens, field)
		}
	}
	return tokens
}

func isPathTokenNoise(value string) bool {
	switch value {
	case "go", "mod", "sum", "md", "templ", "tmpl", "html", "ts", "tsx", "js", "jsx", "css", "json", "yaml", "yml":
		return true
	default:
		return false
	}
}

func pluralizeCommitLabel(value string) string {
	if value == "" {
		return "files"
	}
	if strings.HasSuffix(value, "s") {
		return value
	}
	return value + "s"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// CommitWorktreeChanges stages and commits all changes in the worktree.
func CommitWorktreeChanges(worktreePath string, message string) error {
	return CommitWorktreeChangesContext(context.Background(), worktreePath, message)
}

func CommitWorktreeChangesContext(ctx context.Context, worktreePath string, message string) error {
	if strings.TrimSpace(message) == "" {
		return fmt.Errorf("empty commit message")
	}

	// Check for changes
	out, err := GitStatusPorcelain(ctx, worktreePath)
	if err != nil {
		return fmt.Errorf("checking git status: %w", err)
	}
	if len(strings.TrimSpace(out)) == 0 {
		return nil // no changes
	}

	// Supply identity to this process only; never write shared repository config.
	if err := gitidentity.RequireCommit(ctx); err != nil {
		return err
	}
	// Stage all changes
	addCmd := gitidentity.Command(ctx, "add", "-A")
	addCmd.Dir = worktreePath
	if out, err := addCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("staging changes: %w: %s", err, string(out))
	}

	// Commit
	commitArgs := []string{}
	// Personal contexts resolve identity and bot defaults in the shared wrapper.
	if !gitidentity.Configured(ctx) {
		// Preserve legacy Git identity, with process-local
		// defaults only for missing fields. Never modify repository config.
		for _, field := range [][2]string{{"user.name", "OpenVibely Bot"}, {"user.email", "bot@openvibely.ai"}} {
			query := exec.CommandContext(ctx, "git", "config", "--get", field[0])
			query.Dir = worktreePath
			value, _ := query.Output()
			if strings.TrimSpace(string(value)) == "" {
				commitArgs = append(commitArgs, "-c", field[0]+"="+field[1])
			}
		}
	}
	commitArgs = append(commitArgs, "commit", "-m", message)
	commitCmd := gitidentity.Command(ctx, commitArgs...)
	commitCmd.Dir = worktreePath
	if out, err := commitCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("committing changes: %w: %s", err, string(out))
	}

	return nil
}

// MergeResult holds the result of a merge operation.
type MergeResult struct {
	Success       bool
	MergeCommit   string
	ConflictFiles []string
	ErrorMessage  string
}

// RebaseResult holds the result of rebasing a task branch onto its target branch.
type RebaseResult struct {
	Success       bool
	UpToDate      bool
	RebasedHead   string
	ConflictFiles []string
	ErrorMessage  string
}

// SameRepositoryMutationScope reports whether two paths are serialized by the
// same canonical repository mutation lease.
func SameRepositoryMutationScope(first, second string) bool {
	if strings.TrimSpace(first) == "" || strings.TrimSpace(second) == "" {
		return false
	}
	return canonicalRepositoryMutationKey(context.Background(), first) == canonicalRepositoryMutationKey(context.Background(), second)
}

func canonicalRepositoryMutationKey(ctx context.Context, repoDir string) string {
	key := filepath.Clean(repoDir)
	if absolute, err := filepath.Abs(key); err == nil {
		key = absolute
	}
	if resolved, err := filepath.EvalSymlinks(key); err == nil {
		key = resolved
	}

	cmd := diffGitCommand(ctx, "rev-parse", "--git-common-dir")
	cmd.Dir = key
	if out, err := cmd.Output(); err == nil {
		commonDir := strings.TrimSpace(string(out))
		if commonDir != "" {
			if !filepath.IsAbs(commonDir) {
				commonDir = filepath.Join(key, commonDir)
			}
			if absolute, absErr := filepath.Abs(commonDir); absErr == nil {
				commonDir = absolute
			}
			if resolved, resolveErr := filepath.EvalSymlinks(commonDir); resolveErr == nil {
				commonDir = resolved
			}
			return filepath.Clean(commonDir)
		}
	}
	return filepath.Clean(key)
}

func beginRepositoryMutation(repoDir string) (string, bool) {
	key := canonicalRepositoryMutationKey(context.Background(), repoDir)
	value, _ := repositoryMutationLeases.LoadOrStore(key, &atomic.Bool{})
	if !value.(*atomic.Bool).CompareAndSwap(false, true) {
		return key, false
	}
	repositoryWriterLock(key).Lock()
	return key, true
}

func endRepositoryMutation(key string) {
	repositoryWriterLock(key).Unlock()
	if value, ok := repositoryMutationLeases.Load(key); ok {
		value.(*atomic.Bool).Store(false)
	}
}

// MergeBranch merges the task branch into the target branch.
// mergeType: "merge" (merge commit), "ff" (fast-forward only), "squash"
func (ws *WorktreeService) MergeBranch(ctx context.Context, task *models.Task, repoDir string, mergeType string) (*MergeResult, error) {
	return ws.MergeBranchValidated(ctx, task, repoDir, mergeType, nil)
}

// MergeBranchValidated acquires the repository merge lease and then runs
// validate immediately before any Git or task-status mutation. Handler callers
// use this to close the render/check-to-mutation race with live eligibility and
// ancestry state; internal callers without additional policy use MergeBranch.
func (ws *WorktreeService) MergeBranchValidated(ctx context.Context, task *models.Task, repoDir string, mergeType string, validate func() error) (*MergeResult, error) {
	if task.SwarmStatus == models.DynamicSwarm && task.SwarmRole == models.SwarmRoleParent {
		unlock := persistence.LockTaskLifecycle(task.ID)
		defer unlock()
	}
	return ws.mergeBranchValidated(ctx, task, repoDir, mergeType, validate)
}

// Automatic merges already hold the lead lifecycle lock during finalization.
func (ws *WorktreeService) mergeBranchValidated(ctx context.Context, task *models.Task, repoDir string, mergeType string, validate func() error) (*MergeResult, error) {
	leaseKey, acquired := beginRepositoryMutation(repoDir)
	if !acquired {
		return &MergeResult{ErrorMessage: ErrMergeInProgress.Error()}, ErrMergeInProgress
	}
	defer endRepositoryMutation(leaseKey)
	if validate != nil {
		if err := validate(); err != nil {
			return &MergeResult{ErrorMessage: err.Error()}, err
		}
	}
	if err := ws.CheckSharedMerge(ctx, task); err != nil {
		return &MergeResult{ErrorMessage: err.Error()}, fmt.Errorf("%w: %w", ErrMergeEligibilityChanged, err)
	}
	if len(ActiveConflictFiles(repoDir)) > 0 {
		err := fmt.Errorf("a repository merge conflict is already active")
		return &MergeResult{ErrorMessage: err.Error()}, err
	}
	return ws.mergeBranchLocked(ctx, task, repoDir, mergeType)
}

func (ws *WorktreeService) mergeBranchLocked(ctx context.Context, task *models.Task, repoDir string, mergeType string) (*MergeResult, error) {
	if ws.llmSvc != nil {
		ctx = ws.llmSvc.gitContext(ctx)
	}
	if task.WorktreeBranch == "" {
		return nil, fmt.Errorf("task has no worktree branch")
	}

	targetBranch := task.MergeTargetBranch
	if targetBranch == "" {
		targetBranch = GetDefaultBranch(repoDir)
	}

	if models.IsSelfTarget(task.WorktreeBranch, targetBranch) {
		return nil, fmt.Errorf("target cannot be the task branch")
	}

	// Require a local branch before changing either checkout. A target can disappear after selection.
	if _, err := defaultRunGit(ctx, repoDir, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+targetBranch); err != nil {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		msg := fmt.Sprintf("cannot verify local target branch %q", targetBranch)
		return &MergeResult{ErrorMessage: msg}, fmt.Errorf("%s: %w", msg, err)
	}

	// First, commit any uncommitted changes in the worktree for merge modes
	// that create a merge/squash commit. Fast-forward task-worktree merges must
	// reject dirty worktrees so the rebase and ref update operate on committed
	// task branch state only.
	if task.WorktreePath != "" && mergeType != "ff" {
		commitCtx := WorktreeCommitMessageContext{
			Phase:     WorktreeCommitPhaseMerge,
			TaskTitle: task.Title,
		}
		if ws.llmSvc != nil && task.AgentID != nil {
			commitCtx.DiffSummary = ws.llmSvc.SummarizeWorktreeCommitDiffForAgentID(WithDirectUsageProject(ctx, task.ProjectID), task.WorktreePath, *task.AgentID, commitCtx)
		}
		message := BuildWorktreeCommitMessage(task.WorktreePath, commitCtx)
		var err error
		if ws.llmSvc != nil {
			err = ws.llmSvc.CommitTaskWorktreeChanges(ctx, task, nil, task.WorktreePath, message)
		} else {
			err = CommitWorktreeChangesContext(ctx, task.WorktreePath, message)
		}
		if err != nil {
			_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
			return &MergeResult{ErrorMessage: err.Error()}, fmt.Errorf("auto-commit before merge failed: %w", err)
		}
	}

	// Update merge status to pending
	_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusPending)
	ws.clearMergeConflictOwner(ctx, task.ID)

	if mergeType == "ff" && task.WorktreePath != "" {
		return ws.fastForwardTaskWorktreeToTarget(ctx, task, repoDir, targetBranch)
	}

	var stagedBeforeSquash map[string]bool
	if mergeType == "squash" {
		var err error
		stagedBeforeSquash, err = StagedPaths(repoDir)
		if err != nil {
			_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
			return &MergeResult{ErrorMessage: fmt.Sprintf("checking staged files before squash: %s", err.Error())}, fmt.Errorf("checking staged files before squash: %w", err)
		}
	}

	// Never interpret a vanished branch as a path or create it from a remote.
	checkoutCmd := exec.CommandContext(ctx, "git", "switch", "--no-guess", "--", targetBranch)
	checkoutCmd.Dir = repoDir
	if out, err := checkoutCmd.CombinedOutput(); err != nil {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		return &MergeResult{ErrorMessage: fmt.Sprintf("checkout target: %s", string(out))}, fmt.Errorf("checkout target branch: %w", err)
	}
	targetBeforeMerge, _ := gitCommitSHA(repoDir, "HEAD")

	// Build merge command based on type
	sourceRef := "refs/heads/" + task.WorktreeBranch
	var mergeArgs []string
	switch mergeType {
	case "ff":
		mergeArgs = []string{"merge", "--ff-only", sourceRef}
	case "squash":
		mergeArgs = []string{"merge", "--squash", sourceRef}
	default:
		mergeArgs = []string{"merge", "--no-ff", "-m", fmt.Sprintf("Merge task: %s", task.Title), sourceRef}
	}

	mergeCmd := gitidentity.Command(ctx, mergeArgs...)
	mergeCmd.Dir = repoDir
	mergeOut, mergeErr := mergeCmd.CombinedOutput()

	if mergeErr != nil {
		// Check if it's a conflict
		conflictFiles := detectConflicts(repoDir)
		if len(conflictFiles) > 0 {
			if mergeType == "squash" {
				// A squash conflict has no MERGE_HEAD, so advertising `git merge
				// --abort` would strand the recovery UI. Restore only paths added by
				// this squash attempt, preserving unrelated pre-existing staged work,
				// and return a retryable conflict state instead.
				squashPaths, pathErr := SquashMergePaths(repoDir, stagedBeforeSquash)
				if pathErr == nil {
					squashPaths = appendUniquePaths(squashPaths, conflictFiles...)
					pathErr = ResetSquashMergeChanges(repoDir, squashPaths)
				}
				if pathErr == nil {
					mergeErrMsg := strings.TrimSpace(string(mergeOut))
					ws.recordMergeConflict(ctx, task, false)
					return &MergeResult{ErrorMessage: mergeErrMsg}, fmt.Errorf("squash merge conflicted and was restored: %w", mergeErr)
				}
				applog.Infof("[worktree] failed to restore squash conflict for task %s: %v", task.ID, pathErr)
			}
			ws.recordMergeConflict(ctx, task, true)
			return &MergeResult{
				ConflictFiles: conflictFiles,
				ErrorMessage:  string(mergeOut),
			}, nil
		}
		mergeErrMsg := strings.TrimSpace(string(mergeOut))
		if mergeType == "ff" && strings.Contains(strings.ToLower(mergeErrMsg), "not possible to fast-forward") {
			mergeErrMsg = fmt.Sprintf("fast-forward merge requires branch update from %s. The app attempted to auto-rebase when possible. If this task has no worktree path or still failed, open the task worktree and rebase onto %s, then retry", targetBranch, targetBranch)
		}
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		return &MergeResult{ErrorMessage: mergeErrMsg}, fmt.Errorf("merge failed: %w", mergeErr)
	}

	// For squash merge, commit only the paths introduced by the squash result.
	// This allows unrelated user-staged changes to remain staged without being
	// accidentally included in the app-created squash commit.
	if mergeType == "squash" {
		squashPaths, pathErr := SquashMergePaths(repoDir, stagedBeforeSquash)
		if pathErr != nil {
			_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
			return &MergeResult{ErrorMessage: fmt.Sprintf("checking squash merge paths: %s", pathErr.Error())}, fmt.Errorf("checking squash merge paths: %w", pathErr)
		}
		commitArgs := append([]string{"commit", "-m", fmt.Sprintf("Squash merge task: %s", task.Title), "--only", "--"}, squashPaths...)
		commitCmd := gitidentity.Command(ctx, commitArgs...)
		commitCmd.Dir = repoDir
		if out, err := commitCmd.CombinedOutput(); err != nil {
			commitErrMsg := strings.TrimSpace(string(out))
			if commitErrMsg == "" {
				commitErrMsg = err.Error()
			}
			if resetErr := ResetSquashMergeChanges(repoDir, squashPaths); resetErr != nil {
				commitErrMsg = fmt.Sprintf("%s; additionally failed to restore squash merge changes: %v", commitErrMsg, resetErr)
			}
			_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
			return &MergeResult{ErrorMessage: fmt.Sprintf("squash commit failed: %s", commitErrMsg)}, fmt.Errorf("squash commit failed: %w", err)
		}
	}

	// Get merge commit hash
	hashCmd := exec.Command("git", "rev-parse", "HEAD")
	hashCmd.Dir = repoDir
	hashOut, _ := hashCmd.Output()
	mergeCommit := strings.TrimSpace(string(hashOut))
	if ws.llmSvc != nil && mergeCommit != "" && mergeCommit != targetBeforeMerge {
		if err := ws.llmSvc.RecordTaskCommitStat(ctx, task, nil, repoDir, mergeCommit); err != nil {
			applog.Infof("[task-commit-stats] error recording app merge commit stat task=%s sha=%s: %v", task.ID, mergeCommit, err)
		}
	}

	_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusMerged)

	return &MergeResult{
		Success:     true,
		MergeCommit: mergeCommit,
	}, nil
}

// RebaseBranch rebases the task worktree branch onto its target branch without merging it.
func (ws *WorktreeService) RebaseBranch(ctx context.Context, task *models.Task, repoDir string) (*RebaseResult, error) {
	return ws.RebaseBranchValidated(ctx, task, repoDir, nil)
}

// RebaseBranchValidated serializes rebase with every merge/rebase mutation for
// the same Git repository and validates live handler policy under that lease.
func (ws *WorktreeService) RebaseBranchValidated(ctx context.Context, task *models.Task, repoDir string, validate func() error) (*RebaseResult, error) {
	leaseKey, acquired := beginRepositoryMutation(repoDir)
	if !acquired {
		return &RebaseResult{ErrorMessage: ErrMergeInProgress.Error()}, ErrMergeInProgress
	}
	defer endRepositoryMutation(leaseKey)
	if validate != nil {
		if err := validate(); err != nil {
			return &RebaseResult{ErrorMessage: err.Error()}, err
		}
	}
	return ws.rebaseBranchLocked(ctx, task, repoDir)
}

func (ws *WorktreeService) rebaseBranchLocked(ctx context.Context, task *models.Task, repoDir string) (*RebaseResult, error) {
	if ws.llmSvc != nil {
		ctx = ws.llmSvc.gitContext(ctx)
	}
	if task == nil || task.WorktreeBranch == "" {
		return nil, fmt.Errorf("task has no worktree branch")
	}
	if task.WorktreePath == "" {
		return nil, fmt.Errorf("task has no worktree path")
	}

	targetBranch := task.MergeTargetBranch
	if targetBranch == "" {
		targetBranch = GetDefaultBranch(repoDir)
	}
	if targetBranch == "" {
		targetBranch = "main"
	}

	currentBranchOut, err := gitOutput(task.WorktreePath, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		msg := "task worktree must be on the expected task branch before rebasing"
		return &RebaseResult{ErrorMessage: msg}, fmt.Errorf("%s", msg)
	}
	currentBranch := strings.TrimSpace(string(currentBranchOut))
	if currentBranch != task.WorktreeBranch {
		msg := fmt.Sprintf("task worktree is on branch %q, expected %q", currentBranch, task.WorktreeBranch)
		return &RebaseResult{ErrorMessage: msg}, fmt.Errorf("%s", msg)
	}

	statusOut, err := GitStatusPorcelain(ctx, task.WorktreePath)
	if err != nil {
		return &RebaseResult{ErrorMessage: fmt.Sprintf("checking task worktree status: %s", err.Error())}, fmt.Errorf("checking task worktree status: %w", err)
	}
	if strings.TrimSpace(statusOut) != "" {
		msg := "task worktree has uncommitted changes; commit or discard them before rebasing"
		return &RebaseResult{ErrorMessage: msg}, fmt.Errorf("%s", msg)
	}

	if out, err := gitOutput(task.WorktreePath, "merge-base", "--is-ancestor", targetBranch, "HEAD"); err == nil {
		headOut, headErr := gitOutput(task.WorktreePath, "rev-parse", "HEAD")
		if headErr != nil {
			return &RebaseResult{ErrorMessage: fmt.Sprintf("resolving task HEAD: %s", strings.TrimSpace(string(headOut)))}, fmt.Errorf("resolving task HEAD: %w", headErr)
		}
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusPending)
		return &RebaseResult{Success: true, UpToDate: true, RebasedHead: strings.TrimSpace(string(headOut))}, nil
	} else if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
		applog.Debugf("[worktree] task branch %s is behind %s before rebase: %s", task.WorktreeBranch, targetBranch, trimmed)
	}

	_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusPending)
	rebaseOut, rebaseErr := gitOutputContext(ctx, task.WorktreePath, "rebase", targetBranch)
	if rebaseErr != nil {
		conflictFiles := detectConflicts(task.WorktreePath)
		if len(conflictFiles) > 0 {
			_ = AbortRebase(task.WorktreePath)
			ws.recordMergeConflict(ctx, task, false)
			return &RebaseResult{
				Success:       false,
				ConflictFiles: conflictFiles,
				ErrorMessage:  fmt.Sprintf("Rebase onto %s encountered conflicts and was aborted. Rebase manually and resolve the conflicts, or ask the agent to reconcile with %s, then try again.", targetBranch, targetBranch),
			}, nil
		}
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		msg := strings.TrimSpace(string(rebaseOut))
		if msg == "" {
			msg = rebaseErr.Error()
		}
		return &RebaseResult{ErrorMessage: msg}, fmt.Errorf("rebase task branch onto %s failed: %w", targetBranch, rebaseErr)
	}

	headOut, err := gitOutput(task.WorktreePath, "rev-parse", "HEAD")
	if err != nil {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		return &RebaseResult{ErrorMessage: fmt.Sprintf("resolving rebased HEAD: %s", strings.TrimSpace(string(headOut)))}, fmt.Errorf("resolving rebased HEAD: %w", err)
	}
	rebasedHead := strings.TrimSpace(string(headOut))
	if ws.llmSvc != nil && rebasedHead != "" {
		ws.recordTaskCommitRange(ctx, task, task.WorktreePath, targetBranch, rebasedHead)
	}
	_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusPending)
	return &RebaseResult{Success: true, RebasedHead: rebasedHead}, nil
}

func (ws *WorktreeService) fastForwardTaskWorktreeToTarget(ctx context.Context, task *models.Task, repoDir string, targetBranch string) (*MergeResult, error) {
	currentBranchOut, err := gitOutput(task.WorktreePath, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		msg := "task worktree must be on the expected task branch before fast-forward merge"
		return &MergeResult{ErrorMessage: msg}, fmt.Errorf("%s", msg)
	}
	currentBranch := strings.TrimSpace(string(currentBranchOut))
	if currentBranch != task.WorktreeBranch {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		msg := fmt.Sprintf("task worktree is on branch %q, expected %q", currentBranch, task.WorktreeBranch)
		return &MergeResult{ErrorMessage: msg}, fmt.Errorf("%s", msg)
	}

	statusOut, err := GitStatusPorcelain(ctx, task.WorktreePath)
	if err != nil {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		return &MergeResult{ErrorMessage: fmt.Sprintf("checking task worktree status: %s", err.Error())}, fmt.Errorf("checking task worktree status: %w", err)
	}
	if strings.TrimSpace(statusOut) != "" {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		msg := "task worktree has uncommitted changes; commit or discard them before fast-forward merge"
		return &MergeResult{ErrorMessage: msg}, fmt.Errorf("%s", msg)
	}

	rebased := false
	if out, err := gitOutput(task.WorktreePath, "merge-base", "--is-ancestor", targetBranch, "HEAD"); err != nil {
		if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
			applog.Debugf("[worktree] task branch %s is not already fast-forwardable from %s before auto-rebase: %s", task.WorktreeBranch, targetBranch, trimmed)
		}
		rebaseOut, rebaseErr := gitOutputContext(ctx, task.WorktreePath, "rebase", targetBranch)
		if rebaseErr != nil {
			conflictFiles := detectConflicts(task.WorktreePath)
			if len(conflictFiles) > 0 {
				_ = AbortRebase(task.WorktreePath)
				ws.recordMergeConflict(ctx, task, false)
				return &MergeResult{
					Success:       false,
					ConflictFiles: conflictFiles,
					ErrorMessage:  fmt.Sprintf("Local fast-forward merge requires updating the task branch from %s. Auto-rebase encountered conflicts and was aborted. Rebase manually and resolve the conflicts, or ask the agent to reconcile with %s, then retry the merge.", targetBranch, targetBranch),
				}, nil
			}
			_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
			return &MergeResult{ErrorMessage: strings.TrimSpace(string(rebaseOut))}, fmt.Errorf("auto-rebase task branch onto %s failed: %w", targetBranch, rebaseErr)
		}
		rebased = true
	}

	oldTargetOut, err := gitOutput(task.WorktreePath, "rev-parse", "refs/heads/"+targetBranch)
	if err != nil {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		return &MergeResult{ErrorMessage: fmt.Sprintf("resolving target branch: %s", strings.TrimSpace(string(oldTargetOut)))}, fmt.Errorf("resolving target branch %s: %w", targetBranch, err)
	}
	oldTarget := strings.TrimSpace(string(oldTargetOut))

	newTaskOut, err := gitOutput(task.WorktreePath, "rev-parse", "HEAD")
	if err != nil {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		return &MergeResult{ErrorMessage: fmt.Sprintf("resolving task HEAD: %s", strings.TrimSpace(string(newTaskOut)))}, fmt.Errorf("resolving task HEAD: %w", err)
	}
	newTask := strings.TrimSpace(string(newTaskOut))

	if out, err := gitOutput(task.WorktreePath, "merge-base", "--is-ancestor", oldTarget, newTask); err != nil {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		msg := fmt.Sprintf("fast-forward merge requires %s to be an ancestor of task HEAD", targetBranch)
		if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
			msg = fmt.Sprintf("%s: %s", msg, trimmed)
		}
		return &MergeResult{ErrorMessage: msg}, fmt.Errorf("%s", msg)
	}
	if rebased && ws.llmSvc != nil {
		ws.recordTaskCommitRange(ctx, task, task.WorktreePath, oldTarget, newTask)
	}

	if targetWorktree, err := findWorktreeForBranch(repoDir, targetBranch); err != nil {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		return &MergeResult{ErrorMessage: err.Error()}, fmt.Errorf("finding target worktree: %w", err)
	} else if targetWorktree != "" {
		mergeOut, mergeErr := gitOutput(targetWorktree, "merge", "--ff-only", "refs/heads/"+task.WorktreeBranch)
		if mergeErr != nil {
			mergeErrMsg := strings.TrimSpace(string(mergeOut))
			if mergeErrMsg == "" {
				mergeErrMsg = mergeErr.Error()
			}
			_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
			return &MergeResult{ErrorMessage: mergeErrMsg}, fmt.Errorf("fast-forward merge in target worktree failed: %w", mergeErr)
		}

		mergedHeadOut, err := gitOutput(targetWorktree, "rev-parse", "HEAD")
		if err != nil {
			_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
			return &MergeResult{ErrorMessage: fmt.Sprintf("resolving merged target HEAD: %s", strings.TrimSpace(string(mergedHeadOut)))}, fmt.Errorf("resolving merged target HEAD: %w", err)
		}
		mergedHead := strings.TrimSpace(string(mergedHeadOut))
		if mergedHead != newTask {
			_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
			msg := fmt.Sprintf("fast-forward merge ended at %s, expected rebased task HEAD %s", mergedHead, newTask)
			return &MergeResult{ErrorMessage: msg}, fmt.Errorf("%s", msg)
		}
	} else if out, err := gitOutput(task.WorktreePath, "update-ref", "refs/heads/"+targetBranch, newTask, oldTarget); err != nil {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return &MergeResult{ErrorMessage: msg}, fmt.Errorf("updating target branch ref: %w", err)
	}

	_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusMerged)
	return &MergeResult{Success: true, MergeCommit: newTask}, nil
}

func (ws *WorktreeService) recordTaskCommitRange(ctx context.Context, task *models.Task, repoPath, baseSHA, headSHA string) {
	if ws == nil || ws.llmSvc == nil || task == nil || strings.TrimSpace(repoPath) == "" || strings.TrimSpace(baseSHA) == "" || strings.TrimSpace(headSHA) == "" {
		return
	}
	out, err := gitOutput(repoPath, "rev-list", "--reverse", baseSHA+".."+headSHA)
	if err != nil {
		applog.Infof("[task-commit-stats] error listing app rebased commits task=%s base=%s head=%s: %v", task.ID, baseSHA, headSHA, err)
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		sha := strings.TrimSpace(line)
		if sha == "" {
			continue
		}
		if err := ws.llmSvc.RecordTaskCommitStat(ctx, task, nil, repoPath, sha); err != nil {
			applog.Infof("[task-commit-stats] error recording app rebased commit stat task=%s sha=%s: %v", task.ID, sha, err)
		}
	}
}

func findWorktreeForBranch(repoDir string, branch string) (string, error) {
	worktrees, err := ListGitWorktrees(repoDir)
	if err != nil {
		return "", err
	}
	expectedRef := "refs/heads/" + branch
	for _, worktree := range worktrees {
		if worktree.Branch != branch {
			continue
		}
		out, err := gitOutput(worktree.Path, "symbolic-ref", "--quiet", "HEAD")
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(out)) == expectedRef {
			return worktree.Path, nil
		}
	}
	return "", nil
}

func AbortRebase(repoDir string) error {
	cmd := exec.Command("git", "rebase", "--abort")
	cmd.Dir = repoDir
	_, err := cmd.CombinedOutput()
	return err
}

func gitOutput(repoDir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = repoDir
	return cmd.CombinedOutput()
}

func splitNULPaths(out []byte) []string {
	parts := strings.Split(string(out), "\x00")
	paths := make([]string, 0, len(parts))
	for _, path := range parts {
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

func StagedPaths(repoDir string) (map[string]bool, error) {
	out, err := gitOutput(repoDir, "diff", "--name-only", "-z", "--cached")
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	paths := make(map[string]bool)
	for _, path := range splitNULPaths(out) {
		paths[path] = true
	}
	return paths, nil
}

func SquashMergePaths(repoDir string, stagedBefore map[string]bool) ([]string, error) {
	stagedAfter, err := StagedPaths(repoDir)
	if err != nil {
		return nil, err
	}
	var changed []string
	for path := range stagedAfter {
		if stagedBefore[path] {
			continue
		}
		changed = append(changed, path)
	}
	if len(changed) == 0 {
		return nil, fmt.Errorf("squash merge produced no staged changes")
	}
	return changed, nil
}

func appendUniquePaths(paths []string, additions ...string) []string {
	seen := make(map[string]bool, len(paths)+len(additions))
	for _, path := range paths {
		seen[path] = true
	}
	for _, path := range additions {
		if path != "" && !seen[path] {
			paths = append(paths, path)
			seen[path] = true
		}
	}
	return paths
}

// ResetSquashMergeChanges restores only files changed by a failed squash merge
// attempt. Unlike `git reset --hard`, this does not reset the whole target
// checkout or touch staged user changes that existed before the squash attempt.
func ResetSquashMergeChanges(repoDir string, squashPaths []string) error {
	if len(squashPaths) == 0 {
		return nil
	}

	args := append([]string{"restore", "--staged", "--worktree", "--source=HEAD", "--"}, squashPaths...)
	if out, err := gitOutput(repoDir, args...); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// HasActiveMerge reports whether Git has an in-progress merge in the repository,
// including the resolved-but-not-yet-committed phase where no unmerged files remain.
func HasActiveMerge(repoDir string) bool {
	return worktreeHasActiveMerge(repoDir)
}

// ActiveMergeMatchesBranch reports whether the repository's current MERGE_HEAD
// is the tip of the supplied task branch.
func ActiveMergeMatchesBranch(repoDir, branchName string) bool {
	if !worktreeHasActiveMerge(repoDir) || branchName == "" {
		return false
	}
	mergeHead, mergeErr := gitCommitSHA(repoDir, "MERGE_HEAD")
	branchHead, branchErr := gitCommitSHA(repoDir, branchName)
	return mergeErr == nil && branchErr == nil && mergeHead != "" && mergeHead == branchHead
}

func activeMergeMatchesBranchAndTarget(repoDir, branchName, targetBranch string) bool {
	if targetBranch == "" {
		targetBranch = GetDefaultBranch(repoDir)
	}
	return targetBranch != "" && ActiveMergeMatchesBranch(repoDir, branchName) && GetCurrentBranch(repoDir) == targetBranch
}

// ActiveConflictFiles returns files with active merge conflicts in the given repository.
func ActiveConflictFiles(repoDir string) []string {
	return detectConflicts(repoDir)
}

// detectConflicts returns a list of files with merge conflicts.
func detectConflicts(repoDir string) []string {
	cmd := exec.Command("git", "diff", "--name-only", "-z", "--diff-filter=U")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return splitNULPaths(out)
}

// AbortMerge serializes a low-level git merge abort with every repository
// mutation. Task-aware callers should prefer AbortMergeForTask.
func AbortMerge(repoDir string) error {
	leaseKey, acquired := beginRepositoryMutation(repoDir)
	if !acquired {
		return ErrMergeInProgress
	}
	defer endRepositoryMutation(leaseKey)
	return abortMergeLocked(repoDir)
}

func abortMergeLocked(repoDir string) error {
	cmd := exec.Command("git", "merge", "--abort")
	cmd.Dir = repoDir
	_, err := cmd.CombinedOutput()
	return err
}

// AbortMergeForTask aborts a normal merge or restores task-branch paths from a
// legacy/incomplete squash conflict, which has unmerged files but no MERGE_HEAD.
func AbortMergeForTask(repoDir, branchName, targetBranch string) error {
	return AbortMergeForTaskValidated(repoDir, branchName, targetBranch, nil)
}

// AbortMergeForTaskValidated serializes abort with every repository mutation and
// validates live conflict ownership while the canonical repository lease is held.
func AbortMergeForTaskValidated(repoDir, branchName, targetBranch string, validate func() error) error {
	leaseKey, acquired := beginRepositoryMutation(repoDir)
	if !acquired {
		return ErrMergeInProgress
	}
	defer endRepositoryMutation(leaseKey)
	if validate != nil {
		if err := validate(); err != nil {
			return err
		}
	}
	return abortMergeForTaskLocked(repoDir, branchName, targetBranch)
}

// AbortMergeForTaskValidated aborts task-owned conflict state and persists the
// resulting merge status before releasing the canonical repository lease.
func (ws *WorktreeService) AbortMergeForTaskValidated(ctx context.Context, taskID, repoDir, branchName, targetBranch string, status models.MergeStatus, validate func() error) error {
	leaseKey, acquired := beginRepositoryMutation(repoDir)
	if !acquired {
		return ErrMergeInProgress
	}
	defer endRepositoryMutation(leaseKey)
	if validate != nil {
		if err := validate(); err != nil {
			return err
		}
	}
	if err := abortMergeForTaskLocked(repoDir, branchName, targetBranch); err != nil {
		return err
	}
	if ws.taskRepo == nil {
		return fmt.Errorf("task repository not available")
	}
	if err := ws.taskRepo.UpdateMergeStatus(ctx, taskID, status); err != nil {
		return err
	}
	return ws.taskRepo.ClearActiveMergeConflictOwner(ctx, taskID)
}

func (ws *WorktreeService) validateAutoConflictRecovery(ctx context.Context, task *models.Task, repoDir string, project *models.Project, trigger automaticMergeTrigger, requireConflicts bool) error {
	if ws.taskRepo == nil || task == nil || task.ID == "" || project == nil {
		return fmt.Errorf("%w: task conflict metadata is unavailable", ErrMergeEligibilityChanged)
	}
	fresh := &models.Task{}
	if err := ws.validateAutomaticMerge(ctx, task.ID, project, repoDir, trigger, fresh); err != nil && !errors.Is(err, errAutomaticBranchAlreadyMerged) {
		return err
	}
	freshTarget := fresh.MergeTargetBranch
	if freshTarget == "" {
		freshTarget = GetDefaultBranch(repoDir)
	}
	expectedTarget := task.MergeTargetBranch
	if expectedTarget == "" {
		expectedTarget = GetDefaultBranch(repoDir)
	}
	if fresh.WorktreePath != task.WorktreePath || fresh.WorktreeBranch == "" || fresh.WorktreeBranch != task.WorktreeBranch || freshTarget == "" || freshTarget != expectedTarget {
		return fmt.Errorf("%w: task conflict metadata changed", ErrMergeEligibilityChanged)
	}
	if !activeMergeMatchesBranchAndTarget(repoDir, fresh.WorktreeBranch, freshTarget) || (requireConflicts && len(detectConflicts(repoDir)) == 0) {
		return fmt.Errorf("%w: active conflict no longer belongs to this task and target", ErrMergeEligibilityChanged)
	}
	*task = *fresh
	return nil
}

func (ws *WorktreeService) abortAutomaticMergeConflict(ctx context.Context, task *models.Task, repoDir string, project *models.Project, trigger automaticMergeTrigger) {
	// Recheck the automatic trigger inside the abort lease. If it changed, the
	// merge must not continue, but task-owned Git conflict state still needs an
	// ownership-validated abort so it cannot strand the repository.
	targetBranch := task.MergeTargetBranch
	if targetBranch == "" {
		targetBranch = GetDefaultBranch(repoDir)
	}
	var eligibilityErr error
	validateOwner := func() error {
		eligibilityErr = ws.validateAutoConflictRecovery(ctx, task, repoDir, project, trigger, false)
		if eligibilityErr == nil {
			return nil
		}
		fresh, err := ws.taskRepo.GetByID(ctx, task.ID)
		if err != nil || fresh == nil || fresh.WorktreeBranch != task.WorktreeBranch || fresh.WorktreePath != task.WorktreePath {
			return fmt.Errorf("%w: task conflict metadata changed", ErrMergeEligibilityChanged)
		}
		freshTarget := fresh.MergeTargetBranch
		if freshTarget == "" {
			freshTarget = GetDefaultBranch(repoDir)
		}
		if !activeMergeMatchesBranchAndTarget(repoDir, fresh.WorktreeBranch, freshTarget) {
			return fmt.Errorf("%w: active conflict no longer belongs to this task and target", ErrMergeEligibilityChanged)
		}
		return nil
	}
	if abortErr := ws.AbortMergeForTaskValidated(ctx, task.ID, repoDir, task.WorktreeBranch, targetBranch, models.MergeStatusPending, validateOwner); abortErr != nil {
		applog.Infof("[worktree] failed to abort unresolved auto-merge for task %s (eligibility=%v): %v", task.ID, eligibilityErr, abortErr)
	}
}

func abortMergeForTaskLocked(repoDir, branchName, targetBranch string) error {
	if HasActiveMerge(repoDir) {
		return abortMergeLocked(repoDir)
	}
	conflicts := detectConflicts(repoDir)
	if len(conflicts) == 0 {
		return fmt.Errorf("no active merge conflicts found")
	}
	out, err := gitOutput(repoDir, "diff", "--name-only", "-z", targetBranch+"..."+branchName)
	if err != nil {
		return fmt.Errorf("resolving squash conflict paths: %w: %s", err, strings.TrimSpace(string(out)))
	}
	paths := splitNULPaths(out)
	paths = appendUniquePaths(paths, conflicts...)
	if len(paths) == 0 {
		return fmt.Errorf("no task paths found for squash conflict")
	}
	return ResetSquashMergeChanges(repoDir, paths)
}

// ResolveConflictsWithAI uses the LLM service to resolve merge conflicts.
func (ws *WorktreeService) ResolveConflictsWithAI(ctx context.Context, task *models.Task, repoDir string) (*MergeResult, error) {
	return ws.ResolveConflictsWithAIValidated(ctx, task, repoDir, nil)
}

// ResolveConflictsWithAIValidated serializes AI conflict resolution with every
// repository mutation and validates live conflict ownership while the canonical
// repository lease is held.
func (ws *WorktreeService) ResolveConflictsWithAIValidated(ctx context.Context, task *models.Task, repoDir string, validate func() error) (*MergeResult, error) {
	return ws.resolveConflictsWithAIValidated(ctx, task, repoDir, validate, nil)
}

func (ws *WorktreeService) resolveConflictsWithAIValidated(ctx context.Context, task *models.Task, repoDir string, validate func() error, validateBeforeCommit func() error) (*MergeResult, error) {
	leaseKey, acquired := beginRepositoryMutation(repoDir)
	if !acquired {
		return &MergeResult{ErrorMessage: ErrMergeInProgress.Error()}, ErrMergeInProgress
	}
	defer endRepositoryMutation(leaseKey)
	if validate != nil {
		if err := validate(); err != nil {
			return &MergeResult{ErrorMessage: err.Error()}, err
		}
	}
	return ws.resolveConflictsWithAILocked(ctx, task, repoDir, validateBeforeCommit)
}

func automaticConflictResolutionRuntime(repoDir string, conflictFiles []string) *llmcontracts.RuntimeTools {
	allowed := make(map[string]struct{}, len(conflictFiles))
	for _, conflictFile := range conflictFiles {
		if normalized, err := canonicalConflictToolPath(conflictFile); err == nil {
			allowed[normalized] = struct{}{}
		}
	}
	definitions := make([]llmcontracts.RuntimeToolDefinition, 0, 3)
	for _, definition := range scopedFileDefinitions {
		switch definition.Name {
		case "read_file", "write_file", "edit_file":
			definitions = append(definitions, definition)
		}
	}
	return &llmcontracts.RuntimeTools{
		Definitions:      definitions,
		SkipDefaultTools: true,
		Filter: func(name string) (bool, bool) {
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "read_file", "write_file", "edit_file":
				return true, true
			default:
				return false, true
			}
		},
		Executor: func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
			canonicalName := strings.ToLower(strings.TrimSpace(name))
			switch canonicalName {
			case "read_file", "write_file", "edit_file":
			default:
				return "tool is not available during automatic conflict resolution", true, true, nil
			}
			var request struct {
				FilePath string `json:"file_path"`
			}
			if err := json.Unmarshal(input, &request); err != nil {
				return "", true, true, fmt.Errorf("parse input: %w", err)
			}
			path, err := validateConflictToolPath(repoDir, request.FilePath, allowed)
			if err != nil {
				return "", true, true, err
			}
			request.FilePath = path
			rewritten, err := rewriteToolFilePath(input, path)
			if err != nil {
				return "", true, true, err
			}
			out, err := agenttools.Execute(ctx, repoDir, canonicalName, rewritten)
			return out, true, err != nil, err
		},
	}
}

func rewriteToolFilePath(input json.RawMessage, path string) (json.RawMessage, error) {
	var request map[string]any
	if err := json.Unmarshal(input, &request); err != nil {
		return nil, fmt.Errorf("parse input: %w", err)
	}
	request["file_path"] = path
	rewritten, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("encode restricted file input: %w", err)
	}
	return rewritten, nil
}

func canonicalConflictToolPath(path string) (string, error) {
	if path == "" || filepath.IsAbs(path) || filepath.VolumeName(path) != "" || strings.Contains(path, `\`) {
		return "", fmt.Errorf("automatic conflict resolution requires a repository-relative conflict path")
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(path)))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != path {
		return "", fmt.Errorf("automatic conflict resolution requires an exact canonical conflict path")
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git/") {
		return "", fmt.Errorf("automatic conflict resolution cannot access Git metadata")
	}
	return clean, nil
}

func validateConflictToolPath(repoDir, requested string, allowed map[string]struct{}) (string, error) {
	path, err := canonicalConflictToolPath(requested)
	if err != nil {
		return "", err
	}
	if _, ok := allowed[path]; !ok {
		return "", fmt.Errorf("automatic conflict resolution may access only active conflict files")
	}
	root, err := filepath.Abs(repoDir)
	if err != nil {
		return "", fmt.Errorf("resolve repository root: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve repository root: %w", err)
	}
	candidate := filepath.Join(root, filepath.FromSlash(path))
	rel, err := filepath.Rel(root, candidate)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("automatic conflict resolution path escapes the repository")
	}
	current := root
	for _, component := range strings.Split(filepath.FromSlash(path), string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, statErr := os.Lstat(current)
		if statErr != nil {
			return "", fmt.Errorf("inspect conflict path: %w", statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("automatic conflict resolution rejects symlink paths")
		}
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve conflict path: %w", err)
	}
	resolvedRel, err := filepath.Rel(root, resolved)
	if err != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) || filepath.IsAbs(resolvedRel) {
		return "", fmt.Errorf("automatic conflict resolution path escapes the repository")
	}
	return path, nil
}

func containsGitConflictMarkers(content string) bool {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "<<<<<<< ") || line == "=======" || strings.HasPrefix(line, ">>>>>>> ") || strings.HasPrefix(line, "||||||| ") {
			return true
		}
	}
	return false
}

func (ws *WorktreeService) resolveConflictsWithAILocked(ctx context.Context, task *models.Task, repoDir string, validateBeforeCommit func() error) (*MergeResult, error) {
	if ws.llmSvc != nil {
		ctx = ws.llmSvc.gitContext(ctx)
	}
	if ws.llmSvc == nil {
		return nil, fmt.Errorf("LLM service not available for conflict resolution")
	}

	conflictFiles := detectConflicts(repoDir)
	if len(conflictFiles) == 0 {
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusPending)
		ws.clearMergeConflictOwner(ctx, task.ID)
		return &MergeResult{ErrorMessage: "no active merge conflicts found"}, fmt.Errorf("no active merge conflicts found")
	}

	allowedConflictPaths := make(map[string]struct{}, len(conflictFiles))
	for _, conflictFile := range conflictFiles {
		normalized, pathErr := canonicalConflictToolPath(conflictFile)
		if pathErr != nil {
			return nil, fmt.Errorf("unsafe conflict path: %w", pathErr)
		}
		allowedConflictPaths[normalized] = struct{}{}
	}

	// Build a prompt describing the conflicts only after each Git-reported path is
	// proven to be an ordinary file contained by the repository.
	var conflictDetails strings.Builder
	conflictDetails.WriteString("Please resolve the following merge conflicts. For each file, output the resolved content.\n\n")

	for _, file := range conflictFiles {
		if _, pathErr := validateConflictToolPath(repoDir, file, allowedConflictPaths); pathErr != nil {
			return nil, fmt.Errorf("unsafe conflict path: %w", pathErr)
		}
		content, err := os.ReadFile(filepath.Join(repoDir, file))
		if err != nil {
			continue
		}
		conflictDetails.WriteString(fmt.Sprintf("=== File: %s ===\n%s\n\n", file, string(content)))
	}

	conflictDetails.WriteString("\nResolve each conflict by choosing the appropriate changes or combining them intelligently. ")
	conflictDetails.WriteString("Edit only the conflicted files. Do not stage files, commit changes, or run Git commands; OpenVibely will validate and commit the resolution.")

	agent, err := ws.llmSvc.getDefaultAgentForTask(ctx, task.ProjectID)
	if err != nil || agent == nil {
		return nil, fmt.Errorf("no agent available for conflict resolution")
	}

	// Conflict resolution deliberately exposes only file-editing tools. Git state
	// remains exclusively application-owned so trigger eligibility can be checked
	// at the final mutation boundary before an integration commit is created.
	resolutionAgent := &models.Agent{
		Name:  "Automatic conflict resolver",
		Tools: []string{"Read", "Write", "Edit"},
	}
	resolutionCtx := llmcontracts.WithRuntimeTools(llmcontracts.WithoutRuntimeTools(ctx), automaticConflictResolutionRuntime(repoDir, conflictFiles))
	_, _, _, err = ws.llmSvc.callLLM(resolutionCtx, conflictDetails.String(), nil, *agent, "", repoDir, "", resolutionAgent)
	if err != nil {
		return nil, fmt.Errorf("AI conflict resolution failed: %w", err)
	}

	// Stage only marker-free paths owned by this conflict attempt. Resolved paths
	// can advance independently while unresolved paths remain in Git's unmerged
	// index so manual or automatic recovery can retry them safely.
	resolvedFiles := make([]string, 0, len(conflictFiles))
	unresolvedFiles := make([]string, 0, len(conflictFiles))
	for _, conflictFile := range conflictFiles {
		if _, pathErr := validateConflictToolPath(repoDir, conflictFile, allowedConflictPaths); pathErr != nil {
			return nil, fmt.Errorf("unsafe conflict path after model resolution: %w", pathErr)
		}
		content, readErr := os.ReadFile(filepath.Join(repoDir, conflictFile))
		if readErr != nil || containsGitConflictMarkers(string(content)) {
			unresolvedFiles = append(unresolvedFiles, conflictFile)
			continue
		}
		resolvedFiles = append(resolvedFiles, conflictFile)
	}
	if len(resolvedFiles) > 0 {
		addArgs := append([]string{"add", "--"}, resolvedFiles...)
		addCmd := exec.Command("git", addArgs...)
		addCmd.Dir = repoDir
		if out, err := addCmd.CombinedOutput(); err != nil {
			_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
			return &MergeResult{ErrorMessage: fmt.Sprintf("staging resolved conflicts failed: %s", strings.TrimSpace(string(out)))}, fmt.Errorf("staging resolved conflicts: %w", err)
		}
	}
	if len(unresolvedFiles) > 0 {
		return &MergeResult{
			ConflictFiles: unresolvedFiles,
			ErrorMessage:  "AI could not resolve all conflicts",
		}, nil
	}

	// Git also rejects malformed marker-like staged content and unsafe whitespace
	// before considering the conflict resolved or allowing the final commit.
	checkCmd := exec.Command("git", "diff", "--cached", "--check")
	checkCmd.Dir = repoDir
	if out, err := checkCmd.CombinedOutput(); err != nil {
		return &MergeResult{ConflictFiles: conflictFiles, ErrorMessage: strings.TrimSpace(string(out))}, nil
	}
	if remainingConflicts := detectConflicts(repoDir); len(remainingConflicts) > 0 {
		return &MergeResult{
			ConflictFiles: remainingConflicts,
			ErrorMessage:  "AI could not resolve all conflicts",
		}, nil
	}

	// Revalidate after application-owned staging and immediately before commit.
	if validateBeforeCommit != nil {
		if err := validateBeforeCommit(); err != nil {
			return &MergeResult{ErrorMessage: err.Error()}, err
		}
	}

	commitCmd := gitidentity.Command(ctx, "commit", "--no-edit")
	commitCmd.Dir = repoDir
	if out, err := commitCmd.CombinedOutput(); err != nil {
		commitErrMsg := strings.TrimSpace(string(out))
		if commitErrMsg == "" {
			commitErrMsg = err.Error()
		}
		_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusFailed)
		return &MergeResult{ErrorMessage: fmt.Sprintf("committing resolved merge failed: %s", commitErrMsg)}, fmt.Errorf("committing resolved merge: %w", err)
	}

	_ = ws.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusMerged)
	ws.clearMergeConflictOwner(ctx, task.ID)

	hashCmd := exec.Command("git", "rev-parse", "HEAD")
	hashCmd.Dir = repoDir
	hashOut, _ := hashCmd.Output()
	mergeCommit := strings.TrimSpace(string(hashOut))
	if ws.llmSvc != nil && mergeCommit != "" {
		if err := ws.llmSvc.RecordTaskCommitStat(ctx, task, nil, repoDir, mergeCommit); err != nil {
			applog.Infof("[task-commit-stats] error recording app conflict-resolution commit stat task=%s sha=%s: %v", task.ID, mergeCommit, err)
		}
	}

	return &MergeResult{
		Success:     true,
		MergeCommit: mergeCommit,
	}, nil
}

// CleanupWorktree removes the worktree and optionally deletes the branch.
func (ws *WorktreeService) CleanupWorktree(ctx context.Context, task *models.Task, repoDir string, deleteBranch bool) error {
	if task != nil && task.SwarmStatus == models.DynamicSwarm && task.SwarmRole == models.SwarmRoleParent {
		unlock := persistence.LockTaskLifecycle(task.ID)
		defer unlock()
		fresh, err := ws.taskRepo.GetByID(ctx, task.ID)
		if err != nil {
			return err
		}
		if fresh == nil || fresh.Hidden() || fresh.WorktreePath != task.WorktreePath || fresh.WorktreeBranch != task.WorktreeBranch || !models.IsTerminalStatus(fresh.Status) {
			return ErrMergeEligibilityChanged
		}
		task = fresh
	}
	if err := ws.checkSharedWriters(ctx, task); err != nil {
		return err
	}
	return ws.WithRepositoryMutation(repoDir, func() error {
		return ws.cleanupWorktreeUnlocked(ctx, task, repoDir, deleteBranch)
	})
}

func (ws *WorktreeService) cleanupWorktreeUnlocked(ctx context.Context, task *models.Task, repoDir string, deleteBranch bool) error {
	lock := worktreeLifecycleLock(repoDir)
	lock.Lock()
	defer lock.Unlock()
	if task.WorktreePath == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Check for uncommitted changes
	statusCmd := diffGitCommand(ctx, "status", "--porcelain")
	statusCmd.Dir = task.WorktreePath
	out, err := statusCmd.Output()
	if err == nil && len(strings.TrimSpace(string(out))) > 0 {
		return fmt.Errorf("worktree has uncommitted changes; commit or discard them first")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Remove worktree
	removeCmd := exec.CommandContext(ctx, "git", "worktree", "remove", task.WorktreePath, "--force")
	removeCmd.Dir = repoDir
	if out, err := removeCmd.CombinedOutput(); err != nil {
		applog.Infof("[worktree] error removing worktree: %s", string(out))
		if err := ctx.Err(); err != nil {
			return err
		}
		// Try manual removal as fallback
		os.RemoveAll(task.WorktreePath)
		// Prune worktree list
		pruneCmd := exec.CommandContext(ctx, "git", "worktree", "prune")
		pruneCmd.Dir = repoDir
		pruneCmd.Run()
	}

	finalizeCtx, finalizeCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer finalizeCancel()

	// Delete branch if requested, but guard against active descendants
	if deleteBranch && task.WorktreeBranch != "" {
		// Check if any descendants depend on this branch (non-terminal children)
		hasActiveDesc := false
		if ws.taskRepo != nil {
			active, descErr := ws.taskRepo.HasNonTerminalDescendants(finalizeCtx, task.ID)
			if descErr != nil {
				applog.Infof("[worktree] error checking descendants for task %s: %v", task.ID, descErr)
			} else {
				hasActiveDesc = active
			}
		}
		if hasActiveDesc {
			applog.Infof("[worktree] skipping branch deletion for task %s branch %s: has active descendants", task.ID, task.WorktreeBranch)
		} else {
			deleteCmd := exec.CommandContext(finalizeCtx, "git", "branch", "-D", task.WorktreeBranch)
			deleteCmd.Dir = repoDir
			if out, err := deleteCmd.CombinedOutput(); err != nil {
				applog.Infof("[worktree] error deleting branch %s: %s", task.WorktreeBranch, string(out))
			}
		}
	}

	// Clear worktree info from task
	if err := ws.taskRepo.ClearWorktreeInfo(finalizeCtx, task.ID); err != nil {
		applog.Infof("[worktree] error clearing worktree info: %v", err)
	}

	applog.Infof("[worktree] cleaned up worktree for task %s", task.ID)
	return nil
}

// GetWorktreeDiff returns the changes introduced on the worktree branch since
// it diverged from the target branch. This matches Git's three-dot/PR diff
// semantics, so target-only commits do not appear as reverse changes.
func GetWorktreeDiff(repoDir string, branchName string, targetBranch string) string {
	if branchName == "" || targetBranch == "" || !isGitRepoDir(context.Background(), repoDir) {
		return ""
	}
	if !gitRefExists(context.Background(), repoDir, branchName) || !gitRefExists(context.Background(), repoDir, targetBranch) {
		return ""
	}
	limiter := llmgitdiff.NewLimiter()
	cmd := exec.Command("git", "diff", "--no-color", targetBranch+"..."+branchName)
	cmd.Dir = repoDir
	if err := limiter.RunGit(cmd); err != nil {
		applog.Infof("[worktree] error getting worktree diff repo=%s target=%s branch=%s: %v", repoDir, targetBranch, branchName, err)
		return ""
	}
	return limiter.String()
}

// GetWorktreeDiffWithUncommitted returns the diff between the target/task merge
// base and the worktree working tree. This includes committed branch changes,
// staged changes, unstaged tracked changes, and synthetic diffs for untracked
// files without rendering the same tracked path once for the committed branch
// state and again for the uncommitted follow-up state.
func GetWorktreeDiffWithUncommitted(repoDir string, branchName string, targetBranch string, worktreePath string) string {
	lock := worktreeLifecycleLock(repoDir)
	lock.RLock()
	defer lock.RUnlock()
	if targetBranch == "" {
		return ""
	}
	if worktreePath != "" && isGitRepoDir(context.Background(), worktreePath) {
		limiter := llmgitdiff.NewLimiter()
		if captureWorktreeDiffAgainstTarget(limiter, worktreePath, targetBranch) {
			captureWorktreeUntracked(limiter, worktreePath)
			return limiter.String()
		}
	}
	return GetWorktreeDiff(repoDir, branchName, targetBranch)
}

// GetWorktreeDiffFileWithUncommitted returns only the requested file-index diff
// for the same target-to-current-worktree view as GetWorktreeDiffWithUncommitted.
// It resolves the changed-file order from compact name-status/untracked output,
// then runs a path-scoped git diff or synthesizes one untracked-file diff.
func GetWorktreeDiffFileWithUncommitted(ctx context.Context, repoDir string, branchName string, targetBranch string, worktreePath string, fileIndex int) (string, bool) {
	key := canonicalRepositoryMutationKey(ctx, repoDir)
	if ctx.Err() != nil {
		return "", false
	}
	value, _ := worktreeLifecycleLocks.LoadOrStore(key, &sync.RWMutex{})
	lock := value.(*sync.RWMutex)
	if !diffReadLock(ctx, lock) {
		return "", false
	}
	defer lock.RUnlock()
	if fileIndex < 0 || targetBranch == "" {
		return "", false
	}
	if worktreePath != "" && isGitRepoDir(ctx, worktreePath) && gitRefExists(ctx, worktreePath, targetBranch) {
		mergeBaseOut, err := diffGitOutput(ctx, worktreePath, "merge-base", targetBranch, "HEAD")
		if err == nil {
			mergeBase := strings.TrimSpace(string(mergeBaseOut))
			if mergeBase != "" {
				return captureWorktreeDiffFileAgainstMergeBase(ctx, worktreePath, mergeBase, fileIndex)
			}
		}
	}

	if branchName == "" || targetBranch == "" || !isGitRepoDir(ctx, repoDir) || !gitRefExists(ctx, repoDir, branchName) || !gitRefExists(ctx, repoDir, targetBranch) {
		return "", false
	}
	return captureCommittedDiffFile(ctx, repoDir, targetBranch+"..."+branchName, fileIndex)
}

// captureWorktreeDiffAgainstTarget captures tracked changes between the
// target/HEAD merge base and the worktree's current working tree, including
// staged and unstaged changes.
func captureWorktreeDiffAgainstTarget(limiter *llmgitdiff.Limiter, worktreePath, targetBranch string) bool {
	if worktreePath == "" || targetBranch == "" || !isGitRepoDir(context.Background(), worktreePath) || !gitRefExists(context.Background(), worktreePath, targetBranch) {
		return false
	}
	mergeBaseOut, err := gitOutput(worktreePath, "merge-base", targetBranch, "HEAD")
	if err != nil {
		return false
	}
	mergeBase := strings.TrimSpace(string(mergeBaseOut))
	if mergeBase == "" {
		return false
	}
	cmd := exec.Command("git", "diff", "--no-color", mergeBase)
	cmd.Dir = worktreePath
	if err := limiter.RunGit(cmd); err != nil {
		applog.Infof("[worktree] error getting live worktree diff path=%s target=%s: %v", worktreePath, targetBranch, err)
		return false
	}
	return true
}

func isGitRepoDir(ctx context.Context, dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	cmd := diffGitCommand(ctx, "rev-parse", "--is-inside-work-tree")
	cmd.Dir = dir
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func gitRefExists(ctx context.Context, repoDir, ref string) bool {
	if repoDir == "" || ref == "" {
		return false
	}
	cmd := diffGitCommand(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	cmd.Dir = repoDir
	return cmd.Run() == nil
}

type worktreeDiffFileTarget struct {
	Path      string
	Pathspecs []string
	Untracked bool
}

func captureWorktreeDiffFileAgainstMergeBase(ctx context.Context, worktreePath string, mergeBase string, fileIndex int) (string, bool) {
	targets, err := worktreeDiffFileTargets(ctx, worktreePath, mergeBase)
	if err != nil || fileIndex < 0 || fileIndex >= len(targets) {
		return "", false
	}
	target := targets[fileIndex]
	if target.Untracked {
		limiter := llmgitdiff.NewLimiter()
		limiter.AddUntracked(worktreePath, target.Path)
		diff := limiter.String()
		return diff, diff != ""
	}
	return captureTrackedDiffFile(ctx, worktreePath, mergeBase, target.Pathspecs)
}

func worktreeDiffFileTargets(ctx context.Context, worktreePath string, mergeBase string) ([]worktreeDiffFileTarget, error) {
	trackedCmd := diffGitCommand(ctx, "diff", "--name-status", mergeBase)
	trackedCmd.Dir = worktreePath
	trackedOut, err := trackedCmd.Output()
	if err != nil {
		return nil, err
	}
	targets := parseWorktreeDiffFileTargets(trackedOut)

	untrackedCmd := diffGitCommand(ctx, "ls-files", "--others", "--exclude-standard")
	untrackedCmd.Dir = worktreePath
	untrackedOut, err := untrackedCmd.Output()
	if err != nil {
		return targets, nil
	}
	for _, path := range strings.Split(strings.TrimSpace(string(untrackedOut)), "\n") {
		if path = strings.TrimSpace(path); path != "" {
			targets = append(targets, worktreeDiffFileTarget{Path: path, Pathspecs: []string{path}, Untracked: true})
		}
	}
	return targets, nil
}

type worktreeNameStatusRecord struct {
	Status     string
	Path       string
	SourcePath string
}

// parseWorktreeNameStatus decodes tracked git diff --name-status records for the
// Changes projections. Path is the destination for rename/copy records, while
// SourcePath is populated with their source path.
func parseWorktreeNameStatus(out []byte) []worktreeNameStatusRecord {
	var records []worktreeNameStatusRecord
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 2 {
			continue
		}

		record := worktreeNameStatusRecord{Status: parts[0], Path: parts[1]}
		if (strings.HasPrefix(record.Status, "R") || strings.HasPrefix(record.Status, "C")) && len(parts) >= 3 {
			record.SourcePath = parts[1]
			record.Path = parts[2]
		}
		records = append(records, record)
	}
	return records
}

func parseWorktreeDiffFileTargets(out []byte) []worktreeDiffFileTarget {
	records := parseWorktreeNameStatus(out)
	var targets []worktreeDiffFileTarget
	for _, record := range records {
		pathspecs := []string{record.Path}
		if record.SourcePath != "" {
			pathspecs = []string{record.SourcePath, record.Path}
		}
		targets = append(targets, worktreeDiffFileTarget{Path: record.Path, Pathspecs: pathspecs})
	}
	return targets
}

func captureTrackedDiffFile(ctx context.Context, worktreePath string, base string, pathspecs []string) (string, bool) {
	if len(pathspecs) == 0 {
		return "", false
	}
	args := append([]string{"diff", "--no-color", base, "--"}, pathspecs...)
	cmd := diffGitCommand(ctx, args...)
	cmd.Dir = worktreePath
	out, err := cmd.CombinedOutput()
	if err != nil {
		applog.Infof("[worktree] error getting path-scoped live worktree diff path=%s base=%s file=%s: %v: %s", worktreePath, base, strings.Join(pathspecs, ","), err, strings.TrimSpace(string(out)))
		return "", false
	}
	return string(out), strings.TrimSpace(string(out)) != ""
}

func captureCommittedDiffFile(ctx context.Context, repoDir string, revision string, fileIndex int) (string, bool) {
	targetsCmd := diffGitCommand(ctx, "diff", "--name-status", revision)
	targetsCmd.Dir = repoDir
	targetsOut, err := targetsCmd.Output()
	if err != nil {
		return "", false
	}
	targets := parseWorktreeDiffFileTargets(targetsOut)
	if fileIndex < 0 || fileIndex >= len(targets) {
		return "", false
	}
	args := append([]string{"diff", "--no-color", revision, "--"}, targets[fileIndex].Pathspecs...)
	cmd := diffGitCommand(ctx, args...)
	cmd.Dir = repoDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", false
	}
	return string(out), strings.TrimSpace(string(out)) != ""
}

// captureWorktreeUntracked adds untracked files in a worktree directory as
// synthetic unified diffs because git diff does not include them.
func captureWorktreeUntracked(limiter *llmgitdiff.Limiter, worktreePath string) {
	if worktreePath == "" {
		return
	}
	// -z: exact pathnames, split on NUL only (see gitdiff.Capture).
	untrackedCmd := exec.Command("git", "ls-files", "--others", "--exclude-standard", "-z")
	untrackedCmd.Dir = worktreePath
	untrackedOut, _ := untrackedCmd.Output()
	for _, f := range strings.Split(string(untrackedOut), "\x00") {
		if f != "" {
			limiter.AddUntracked(worktreePath, f)
		}
	}
}

// GetWorktreeFileStats returns a summary of changed files in the worktree branch.
type WorktreeFileStat struct {
	Path   string
	Status string // "added", "modified", "deleted"
}

func GetWorktreeFileStats(repoDir string, branchName string, targetBranch string) []WorktreeFileStat {
	if branchName == "" || targetBranch == "" {
		return nil
	}
	cmd := exec.Command("git", "diff", "--name-status", targetBranch+"..."+branchName)
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return parseWorktreeFileStats(out)
}

// GetWorktreeFileStatsWithUncommitted returns the file list for the same
// reviewable task output as GetWorktreeDiffWithUncommitted: merge base to the
// current worktree state. It intentionally does not merge branch-vs-target stats
// with git status (whose base is HEAD), because a post-commit revert to the
// target would then appear in the list even though it is absent from the diff.
func GetWorktreeFileStatsWithUncommitted(repoDir string, branchName string, targetBranch string, worktreePath string) []WorktreeFileStat {
	lock := worktreeLifecycleLock(repoDir)
	lock.RLock()
	defer lock.RUnlock()
	if worktreePath == "" || targetBranch == "" || !isGitRepoDir(context.Background(), worktreePath) || !gitRefExists(context.Background(), worktreePath, targetBranch) {
		return GetWorktreeFileStats(repoDir, branchName, targetBranch)
	}

	mergeBaseOut, err := gitOutput(worktreePath, "merge-base", targetBranch, "HEAD")
	if err != nil {
		return GetWorktreeFileStats(repoDir, branchName, targetBranch)
	}
	mergeBase := strings.TrimSpace(string(mergeBaseOut))
	if mergeBase == "" {
		return GetWorktreeFileStats(repoDir, branchName, targetBranch)
	}

	trackedCmd := exec.Command("git", "diff", "--name-status", mergeBase)
	trackedCmd.Dir = worktreePath
	trackedOut, err := trackedCmd.Output()
	if err != nil {
		return GetWorktreeFileStats(repoDir, branchName, targetBranch)
	}
	stats := parseWorktreeFileStats(trackedOut)

	untrackedCmd := exec.Command("git", "ls-files", "--others", "--exclude-standard")
	untrackedCmd.Dir = worktreePath
	untrackedOut, err := untrackedCmd.Output()
	if err != nil {
		return stats
	}
	for _, path := range strings.Split(strings.TrimSpace(string(untrackedOut)), "\n") {
		if path = strings.TrimSpace(path); path != "" {
			stats = mergeWorktreeFileStats(stats, []WorktreeFileStat{{Path: path, Status: "added"}})
		}
	}
	return stats
}

func parseWorktreeFileStats(out []byte) []WorktreeFileStat {
	records := parseWorktreeNameStatus(out)
	var stats []WorktreeFileStat
	for _, record := range records {
		stats = append(stats, WorktreeFileStat{Path: record.Path, Status: gitStatusToWorktreeFileStatus(record.Status)})
	}
	return stats
}

func gitStatusToWorktreeFileStatus(code string) string {
	if strings.Contains(code, "D") {
		return "deleted"
	}
	if strings.Contains(code, "A") || strings.Contains(code, "?") {
		return "added"
	}
	return "modified"
}

func mergeWorktreeFileStats(base []WorktreeFileStat, overlay []WorktreeFileStat) []WorktreeFileStat {
	if len(overlay) == 0 {
		return base
	}
	merged := make([]WorktreeFileStat, 0, len(base)+len(overlay))
	index := make(map[string]int, len(base)+len(overlay))
	for _, stat := range base {
		index[stat.Path] = len(merged)
		merged = append(merged, stat)
	}
	for _, stat := range overlay {
		if i, ok := index[stat.Path]; ok {
			merged[i] = stat
			continue
		}
		index[stat.Path] = len(merged)
		merged = append(merged, stat)
	}
	return merged
}

// getGlobalMergeTarget returns the global default merge target branch.
func (ws *WorktreeService) getGlobalMergeTarget(ctx context.Context) string {
	if ws.settingsRepo == nil {
		return ""
	}
	val, err := ws.settingsRepo.Get(ctx, "worktree_merge_target")
	if err != nil || val == "" {
		return ""
	}
	return val
}

// GetGlobalAutoMerge returns the global auto-merge default setting.
func (ws *WorktreeService) GetGlobalAutoMerge(ctx context.Context) bool {
	if ws.settingsRepo == nil {
		return false
	}
	val, err := ws.settingsRepo.Get(ctx, "worktree_auto_merge")
	if err != nil {
		return false
	}
	return val == "true"
}

// GetCleanupPolicy returns the worktree cleanup policy.
func (ws *WorktreeService) GetCleanupPolicy(ctx context.Context) string {
	if ws.settingsRepo == nil {
		return "after_merge"
	}
	val, err := ws.settingsRepo.Get(ctx, "worktree_cleanup")
	if err != nil {
		return "keep"
	}
	if val == "" {
		return "after_merge"
	}
	return val
}

// IsBranchMerged checks if a branch has been fully merged into the target branch.
// Returns true if the branch is merged (no unique commits), false otherwise.
//
// NOTE: A missing branch is treated as merged here so cleanup logic can
// reclaim worktrees whose branches were manually deleted post-merge. Callers
// that need to distinguish "branch is provably merged in git right now" from
// "branch is missing" should use IsBranchTipMergedInto instead.
func IsBranchMerged(repoDir string, branchName string, targetBranch string) bool {
	return IsBranchMergedContext(context.Background(), repoDir, branchName, targetBranch)
}

func IsBranchMergedContext(ctx context.Context, repoDir string, branchName string, targetBranch string) bool {
	if branchName == "" || targetBranch == "" || models.IsSelfTarget(branchName, targetBranch) {
		return false
	}

	// Check if branch exists
	checkCmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", branchName)
	checkCmd.Dir = repoDir
	if err := checkCmd.Run(); err != nil {
		if ctx.Err() != nil {
			return false
		}
		// Branch doesn't exist (might have been manually deleted)
		return true
	}

	// Use git merge-base --is-ancestor to check if branch is merged
	// This checks if the branch tip is reachable from target branch
	cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", branchName, targetBranch)
	cmd.Dir = repoDir
	err := cmd.Run()
	if ctx.Err() != nil {
		return false
	}

	// Exit code 0 means ancestor (merged), non-zero means not merged
	return err == nil
}

// IsBranchTipMergedInto reports whether `branchName` exists in the repo and
// its tip commit is an ancestor of `targetBranch` (i.e. the branch has been
// merged into the target). Unlike IsBranchMerged, a missing branch returns
// false so UI reconciliation does not falsely hide merge actions for tasks
// whose worktree branch was never actually created.
func IsBranchTipMergedInto(ctx context.Context, repoDir string, branchName string, targetBranch string) bool {
	if branchName == "" || targetBranch == "" || models.IsSelfTarget(branchName, targetBranch) {
		return false
	}
	if !IsGitRepoContext(ctx, repoDir) {
		return false
	}

	// Branch must exist locally to be considered merged-in-git.
	if err := diffGitCommand(ctx, "-C", repoDir, "rev-parse", "--verify", branchName).Run(); err != nil {
		return false
	}
	// Target branch must also exist; otherwise we can't compare ancestry.
	if err := diffGitCommand(ctx, "-C", repoDir, "rev-parse", "--verify", targetBranch).Run(); err != nil {
		return false
	}

	cmd := diffGitCommand(ctx, "-C", repoDir, "merge-base", "--is-ancestor", branchName, targetBranch)
	return cmd.Run() == nil
}

// IsBranchBehindTarget reports whether targetBranch has commits that are not
// reachable from branchName. It is used to decide whether a task branch can be
// usefully rebased onto its merge target.
func IsBranchBehindTarget(repoDir string, branchName string, targetBranch string) bool {
	if branchName == "" || targetBranch == "" {
		return false
	}
	if !IsGitRepo(repoDir) {
		return false
	}
	if err := exec.Command("git", "-C", repoDir, "rev-parse", "--verify", branchName).Run(); err != nil {
		return false
	}
	if err := exec.Command("git", "-C", repoDir, "rev-parse", "--verify", targetBranch).Run(); err != nil {
		return false
	}

	cmd := exec.Command("git", "-C", repoDir, "merge-base", "--is-ancestor", targetBranch, branchName)
	return cmd.Run() != nil
}

// IsBranchDivergedFromTarget reports whether both the target and task branch
// contain commits the other does not. Rebasing is useful in this state because
// there are target commits to incorporate and task commits to replay.
func IsBranchDivergedFromTarget(repoDir string, branchName string, targetBranch string) bool {
	if branchName == "" || targetBranch == "" || !IsGitRepo(repoDir) {
		return false
	}
	cmd := exec.Command("git", "-C", repoDir, "rev-list", "--left-right", "--count", targetBranch+"..."+branchName)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	counts := strings.Fields(string(out))
	if len(counts) != 2 {
		return false
	}
	targetOnly, err := strconv.Atoi(counts[0])
	if err != nil {
		return false
	}
	branchOnly, err := strconv.Atoi(counts[1])
	if err != nil {
		return false
	}
	return targetOnly > 0 && branchOnly > 0
}

var (
	errAutomaticMergeNotNeeded      = errors.New("automatic merge is no longer needed")
	errAutomaticBranchAlreadyMerged = errors.New("automatic merge branch is already merged")
)

type automaticMergeTrigger struct {
	executionID   string
	goalTriggered bool
	goalID        string
}

// AutoMergeOnGoalAchieved runs the canonical automatic merge flow after an
// exact active goal transitions to achieved. If finalization or another Git
// writer is still active, the persisted achieved goal is reconciled later.
func (ws *WorktreeService) AutoMergeOnGoalAchieved(ctx context.Context, taskID, goalID string) {
	ws.autoMergeTask(ctx, taskID, automaticMergeTrigger{goalTriggered: true, goalID: goalID})
}

// ReconcileGoalAutoMerge retries the durable current achieved goal. It is safe
// to call after task finalization and from periodic worktree maintenance.
func (ws *WorktreeService) ReconcileGoalAutoMerge(ctx context.Context, taskID string) {
	if ws.taskGoalSvc == nil {
		return
	}
	goal, err := ws.taskGoalSvc.GetGoal(ctx, taskID)
	if err != nil || goal == nil || goal.Status != models.TaskGoalStatusAchieved {
		return
	}
	ws.autoMergeTask(ctx, taskID, automaticMergeTrigger{goalTriggered: true, goalID: goal.GoalID})
}

func (ws *WorktreeService) validateAutomaticMerge(ctx context.Context, taskID string, project *models.Project, repoDir string, trigger automaticMergeTrigger, task *models.Task) error {
	if err := ws.checkGitParticipants(ctx, trigger.executionID); err != nil {
		return err
	}
	fresh, err := ws.taskRepo.GetByID(ctx, taskID)
	if err != nil || fresh == nil {
		return fmt.Errorf("%w: task could not be refreshed", ErrMergeEligibilityChanged)
	}
	if fresh.Hidden() || fresh.ProjectID != project.ID || fresh.Status == models.StatusFailed || fresh.Status == models.StatusCancelled {
		return errAutomaticMergeNotNeeded
	}
	if trigger.goalTriggered {
		if (fresh.Status != models.StatusCompleted && !(fresh.Status == models.StatusRunning && trigger.executionID != "" && fresh.GitAutoRun == trigger.executionID)) || fresh.AutoMerge || !fresh.AutoMergeOnGoalAchieved || ws.taskGoalSvc == nil {
			return errAutomaticMergeNotNeeded
		}
		goal, goalErr := ws.taskGoalSvc.GetGoal(ctx, taskID)
		if goalErr != nil || goal == nil || goal.GoalID != trigger.goalID || goal.Status != models.TaskGoalStatusAchieved {
			return errAutomaticMergeNotNeeded
		}
	} else if (fresh.Status != models.StatusRunning && fresh.Status != models.StatusCompleted) || !fresh.AutoMerge {
		return errAutomaticMergeNotNeeded
	}
	if fresh.MergeStatus == models.MergeStatusMerged && fresh.WorktreePath == "" && fresh.WorktreeBranch == "" {
		return errAutomaticMergeNotNeeded
	}
	if fresh.WorktreePath == "" || fresh.WorktreeBranch == "" {
		return fmt.Errorf("%w: task worktree is unavailable", ErrMergeEligibilityChanged)
	}
	freshProject, projectErr := ws.projectRepo.GetByID(ctx, fresh.ProjectID)
	if projectErr != nil || freshProject == nil || freshProject.RepoPath != repoDir {
		return fmt.Errorf("%w: project repository changed", ErrMergeEligibilityChanged)
	}
	*task = *fresh
	if ws.isBranchTipMergedIntoTarget(repoDir, fresh.WorktreeBranch, fresh.MergeTargetBranch) {
		status, statusErr := GitStatusPorcelain(ctx, fresh.WorktreePath)
		if statusErr != nil {
			return fmt.Errorf("%w: task worktree status is unavailable", ErrMergeEligibilityChanged)
		}
		// A reachable branch with live worktree changes is not already merged.
		// Continue through MergeBranchValidated so the canonical path commits and
		// integrates those changes before status reconciliation or cleanup.
		if strings.TrimSpace(status) == "" {
			return errAutomaticBranchAlreadyMerged
		}
	}
	return nil
}

func (ws *WorktreeService) recoverAutomaticMergeConflict(ctx context.Context, task *models.Task, repoDir string, project *models.Project, trigger automaticMergeTrigger) bool {
	validateConflictOwner := func() error {
		return ws.validateAutoConflictRecovery(ctx, task, repoDir, project, trigger, true)
	}
	validateBeforeCommit := func() error {
		return ws.validateAutoConflictRecovery(ctx, task, repoDir, project, trigger, false)
	}
	aiResult, aiErr := ws.resolveConflictsWithAIValidated(ctx, task, repoDir, validateConflictOwner, validateBeforeCommit)
	if errors.Is(aiErr, ErrMergeInProgress) {
		// The achieved goal and task metadata remain the durable retry record. Do
		// not attempt an abort through the same busy lease; periodic reconciliation
		// will resume this exact task-owned conflict after the writer releases it.
		return false
	}
	if aiErr != nil || aiResult == nil || !aiResult.Success {
		applog.Infof("[worktree] AI conflict resolution failed for task %s, aborting merge", task.ID)
		ws.abortAutomaticMergeConflict(ctx, task, repoDir, project, trigger)
		return false
	}
	return true
}

func (ws *WorktreeService) autoMergeTask(ctx context.Context, taskID string, trigger automaticMergeTrigger) error {
	if ws.taskRepo == nil {
		return nil
	}
	current, loadErr := ws.taskRepo.GetByID(ctx, taskID)
	if loadErr != nil || current == nil {
		return errors.New("Cannot load the task for automatic merge.")
	}
	// A later goal event runs outside the execution's finalization gate.
	if trigger.executionID == "" && current.SwarmStatus == models.DynamicSwarm && current.SwarmRole == models.SwarmRoleParent {
		unlock := persistence.LockTaskLifecycle(taskID)
		defer unlock()
		current, loadErr = ws.taskRepo.GetByID(ctx, taskID)
		if loadErr != nil {
			return loadErr
		}
		if current == nil || current.Status != models.StatusCompleted {
			return errAutomaticMergeNotNeeded
		}
	}
	if current.HoldSharedGit() {
		return errAutomaticMergeNotNeeded
	}
	if trigger.executionID != "" && current.GitAutoRun != "" && current.GitAutoRun != trigger.executionID {
		return errAutomaticMergeNotNeeded
	}
	if trigger.goalTriggered && trigger.executionID == "" && current.GitAutoRun != "" {
		ws.finishDeferredGit(ctx, current)
		return nil
	}
	if current.GitAutoAction == models.GitCreatePR {
		return nil
	}
	// An unrelated event must not take the repository lease from the configured trigger.
	if trigger.goalTriggered {
		if current.AutoMerge || !current.AutoMergeOnGoalAchieved {
			return nil
		}
	} else if !current.AutoMerge {
		return nil
	}
	if ok, err := ws.standaloneGit(ctx, current); err != nil || !ok {
		return err
	}
	if ws.gitWorker != nil {
		ctx, loadErr = ws.gitWorker.executionPrincipalContext(ctx, *current, trigger.executionID)
		if loadErr != nil {
			return loadErr
		}
	}
	if ws.llmSvc != nil && ws.llmSvc.gitCredentials != nil {
		var err error
		ctx, err = ws.llmSvc.gitCredentials.TaskGitContext(ctx, taskID, trigger.executionID)
		if err != nil {
			applog.Infof("[worktree] auto-merge identity unavailable for task %s", taskID)
			return err
		}
	}
	if ws.taskRepo == nil || ws.projectRepo == nil {
		return nil
	}
	task, err := ws.taskRepo.GetByID(ctx, taskID)
	if err != nil || task == nil {
		return errors.New("Cannot refresh task for automatic merge.")
	}
	if task.MergeStatus == models.MergeStatusMerged && task.WorktreePath == "" && task.WorktreeBranch == "" {
		return nil
	}
	project, err := ws.projectRepo.GetByID(ctx, task.ProjectID)
	if err != nil || project == nil || strings.TrimSpace(project.RepoPath) == "" {
		return errors.New("Check the project repository path.")
	}
	repoDir := project.RepoPath
	validate := func() error {
		return ws.validateAutomaticMerge(ctx, taskID, project, repoDir, trigger, task)
	}

	triggerName := "completion"
	if trigger.goalTriggered {
		triggerName = "goal achievement"
	}
	if HasActiveMerge(repoDir) {
		applog.Infof("[worktree] resuming active auto-merge conflict for task %s after %s", task.ID, triggerName)
		if ws.recoverAutomaticMergeConflict(ctx, task, repoDir, project, trigger) {
			ws.reconcileVerifiedMergedTask(ctx, taskID, project.ID, repoDir)
			return nil
		}
		return errors.New("Resolve the active merge conflict before retrying.")
	}
	applog.Infof("[worktree] auto-merging task %s after %s: %s -> %s", task.ID, triggerName, task.WorktreeBranch, task.MergeTargetBranch)
	result, mergeErr := ws.mergeBranchValidated(ctx, task, repoDir, "merge", validate)
	if errors.Is(mergeErr, errAutomaticBranchAlreadyMerged) {
		// An unchanged or externally merged branch needs no app merge.
		// Leave its status alone; periodic cleanup can reclaim the worktree.
		return nil
	}
	if mergeErr != nil {
		if !errors.Is(mergeErr, errAutomaticMergeNotNeeded) && !errors.Is(mergeErr, ErrMergeInProgress) {
			applog.Infof("[worktree] auto-merge failed for task %s after %s: %v", task.ID, triggerName, mergeErr)
		}
		return mergeErr
	}
	if !result.Success {
		applog.Infof("[worktree] auto-merge has conflicts for task %s, attempting AI resolution", task.ID)
		if len(result.ConflictFiles) == 0 || !ws.recoverAutomaticMergeConflict(ctx, task, repoDir, project, trigger) {
			return errors.New("Automatic merge failed. Check the target branch and resolve conflicts.")
		}
	}
	ws.reconcileVerifiedMergedTask(ctx, taskID, project.ID, repoDir)
	return nil
}

func (ws *WorktreeService) reconcileVerifiedMergedTask(ctx context.Context, taskID, projectID, repoDir string) {
	ws.reconcileMergedWorktree(ctx, taskID, projectID, repoDir, false)
}

func (ws *WorktreeService) cleanupCompletedMerge(ctx context.Context, task *models.Task) {
	if task == nil || task.GitAutoAction != models.GitMerge || task.MergeStatus != models.MergeStatusMerged || task.WorktreeBranch == "" {
		return
	}
	project, err := ws.projectRepo.GetByID(ctx, task.ProjectID)
	if err == nil && project != nil && project.RepoPath != "" {
		ws.reconcileMergedWorktree(ctx, task.ID, task.ProjectID, project.RepoPath, true)
	}
}

func (ws *WorktreeService) reconcileMergedWorktree(ctx context.Context, taskID, projectID, repoDir string, cleanupOnly bool) {
	_ = ws.WithRepositoryMutation(repoDir, func() error {
		fresh, err := ws.taskRepo.GetByID(ctx, taskID)
		if err != nil || fresh == nil || fresh.Hidden() || fresh.ProjectID != projectID || fresh.WorktreeBranch == "" {
			return errAutomaticMergeNotNeeded
		}
		project, err := ws.projectRepo.GetByID(ctx, projectID)
		if err != nil || project == nil || project.RepoPath != repoDir {
			return fmt.Errorf("%w: project repository changed", ErrMergeEligibilityChanged)
		}
		target := fresh.MergeTargetBranch
		if target == "" {
			target = GetDefaultBranch(repoDir)
		}
		if !ws.isBranchTipMergedIntoTarget(repoDir, fresh.WorktreeBranch, target) {
			return fmt.Errorf("%w: task branch is not merged", ErrMergeEligibilityChanged)
		}
		if cleanupOnly {
			if fresh.MergeStatus != models.MergeStatusMerged || fresh.GitAutoAction != models.GitMerge {
				return nil
			}
		} else {
			if err := ws.taskRepo.UpdateMergeStatus(ctx, taskID, models.MergeStatusMerged); err != nil {
				return err
			}
			if ws.onAutoMerge != nil {
				defer ws.onAutoMerge(ctx, taskID, repoDir, target)
			}
		}
		// Clearing worktree metadata also clears the execution needed by restart recovery.
		if fresh.Status != models.StatusCompleted || fresh.GitAutoRun != "" || ws.GetCleanupPolicy(ctx) != "after_merge" {
			return nil
		}
		if !matchesTaskWorktree(repoDir, fresh) {
			return ws.clearMissingWorktreeInfoUnlocked(ctx, repoDir, fresh)
		}
		return ws.cleanupWorktreeUnlocked(ctx, fresh, repoDir, true)
	})
}

func (ws *WorktreeService) FinalizeTaskOutputChanges(ctx context.Context, task *models.Task, execModel *models.Execution, repoDir string, opts WorktreeTaskOutputFinalizationOptions) WorktreeTaskOutputFinalizationResult {
	result := WorktreeTaskOutputFinalizationResult{}
	if task == nil || task.WorktreePath == "" || repoDir == "" {
		return result
	}
	if task.HoldSharedGit() {
		result.DiffOutput = SharedWorktreeDiff(task, repoDir)
		return result
	}
	if err := ws.WithRepositoryMutation(repoDir, func() error {
		result = ws.finalizeTaskOutputChangesUnlocked(ctx, task, execModel, repoDir, opts)
		return result.CommitError
	}); err != nil && result.CommitError == nil {
		result.Finalized = true
		result.CommitError = err
	}
	return result
}

// SharedWorktreeDiff includes unfinished edits without committing them.
func SharedWorktreeDiff(lead *models.Task, repoDir string) string {
	target := lead.MergeTargetBranch
	if target == "" {
		target = GetDefaultBranch(repoDir)
	}
	return GetWorktreeDiffWithUncommitted(repoDir, lead.WorktreeBranch, target, lead.WorktreePath)
}

func (ws *WorktreeService) finalizeTaskOutputChangesUnlocked(ctx context.Context, task *models.Task, execModel *models.Execution, repoDir string, opts WorktreeTaskOutputFinalizationOptions) WorktreeTaskOutputFinalizationResult {
	result := WorktreeTaskOutputFinalizationResult{Finalized: true}
	result.WorktreeBranch = GetCurrentBranch(task.WorktreePath)
	if result.WorktreeBranch == "" {
		result.WorktreeBranch = task.WorktreeBranch
	}
	result.TargetBranch = task.MergeTargetBranch
	if result.TargetBranch == "" {
		result.TargetBranch = GetDefaultBranch(repoDir)
	}

	commitCtx := WorktreeCommitMessageContext{
		Phase:       WorktreeCommitPhaseInitial,
		TaskTitle:   task.Title,
		TurnIntent:  opts.TurnIntent,
		Summary:     opts.Summary,
		DiffSummary: opts.DiffSummary,
	}
	llmSvc := opts.LLMService
	if llmSvc == nil {
		llmSvc = ws.llmSvc
	}
	if !opts.SkipSummarize && commitCtx.DiffSummary == "" && llmSvc != nil {
		if opts.Agent != nil {
			commitCtx.DiffSummary = llmSvc.SummarizeWorktreeCommitDiff(WithDirectUsageProject(ctx, task.ProjectID), task.WorktreePath, *opts.Agent, commitCtx)
		} else if task.AgentID != nil {
			commitCtx.DiffSummary = llmSvc.SummarizeWorktreeCommitDiffForAgentID(WithDirectUsageProject(ctx, task.ProjectID), task.WorktreePath, *task.AgentID, commitCtx)
		}
	}
	message := BuildWorktreeCommitMessage(task.WorktreePath, commitCtx)
	if llmSvc != nil {
		result.CommitError = llmSvc.CommitTaskWorktreeChanges(ctx, task, execModel, task.WorktreePath, message)
	} else {
		result.CommitError = CommitWorktreeChangesContext(ctx, task.WorktreePath, message)
	}

	// Persist and review the authoritative branch diff when the auto-commit succeeds
	// or the provider already committed. If the app-level commit fails, include any
	// uncommitted edits so the Changes view does not appear empty.
	if result.WorktreeBranch != "" && result.TargetBranch != "" {
		result.DiffOutput = GetWorktreeDiffWithUncommitted(repoDir, result.WorktreeBranch, result.TargetBranch, task.WorktreePath)
	}
	return result
}

// ReconcileGoalAutoMerges retries completed tasks whose durable achieved goals
// still require automatic integration. This also recovers across process restarts.
func (ws *WorktreeService) ReconcileGoalAutoMerges(ctx context.Context) error {
	if ws.taskRepo == nil {
		return nil
	}
	tasks, err := ws.taskRepo.ListWithWorktrees(ctx)
	if err != nil {
		return fmt.Errorf("listing goal auto-merge tasks: %w", err)
	}
	for i := range tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if tasks[i].GitAutoRun != "" {
			if tasks[i].SwarmStatus == models.DynamicSwarm {
				unlock := persistence.LockTaskLifecycle(tasks[i].ID)
				ws.finishDeferredGit(ctx, &tasks[i])
				unlock()
			} else {
				ws.finishDeferredGit(ctx, &tasks[i])
			}
		} else if tasks[i].Status == models.StatusCompleted && tasks[i].AutoMergeOnGoalAchieved {
			ws.ReconcileGoalAutoMerge(ctx, tasks[i].ID)
		}
	}
	return nil
}

// CleanupMergedWorktrees scans all tasks with worktrees and cleans up those
// whose branches have been merged to their target branches.
// Called periodically by the scheduler to detect manual merges.
func (ws *WorktreeService) CleanupMergedWorktrees(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ws.forCleanupOrganizations(ctx, ws.cleanupMergedWorktrees)
}

func (ws *WorktreeService) forCleanupOrganizations(ctx context.Context, cleanup func(context.Context, map[string]int) error) error {
	if !persistence.ServerMaintenance(ctx) {
		return cleanup(ctx, nil)
	}
	inventory, ok := ws.projectRepo.(persistence.WorktreeInventory)
	if !ok {
		return persistence.ErrOrgDenied
	}
	repos, err := inventory.WorktreeRepositories(ctx)
	if err != nil {
		return err
	}
	// An orphan has no task to identify its owner. Never infer ownership from
	// a project-local task list when multiple projects use the same Git repo.
	references := map[string]int{}
	for _, paths := range repos {
		for _, path := range paths {
			if path != "" {
				references[canonicalRepositoryMutationKey(ctx, path)]++
			}
		}
	}
	var failures error
	for org := range repos {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := cleanup(persistence.WithMaintenanceOrg(ctx, org), references); err != nil {
			failures = errors.Join(failures, fmt.Errorf("organization %s: %w", org, err))
		}
	}
	return failures
}

func (ws *WorktreeService) cleanupMergedWorktrees(ctx context.Context, references map[string]int) error {
	if err := ws.ReconcileGoalAutoMerges(ctx); err != nil {
		return err
	}
	// Get cleanup policy
	policy := ws.GetCleanupPolicy(ctx)
	if policy != "after_merge" {
		// Don't auto-cleanup if policy is "keep" or "manual"
		return nil
	}

	// Get all tasks with worktrees
	tasks, err := ws.taskRepo.ListWithWorktrees(ctx)
	if err != nil {
		return fmt.Errorf("listing tasks with worktrees: %w", err)
	}

	applog.Debugf("[worktree] cleanup scan: checking %d tasks with worktrees", len(tasks))

	cleanedCount := 0
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if task.GitAutoRun != "" {
			continue
		}
		// Skip tasks that are currently running or pending — their worktrees are in use
		if task.Status == models.StatusRunning || task.Status == models.StatusPending || task.Status == models.StatusQueued {
			continue
		}

		// Get the project to determine the repo directory
		project, err := ws.projectRepo.GetByID(ctx, task.ProjectID)
		if err != nil || project == nil {
			applog.Infof("[worktree] cleanup: skipping task %s (project not found)", task.ID)
			continue
		}

		repoDir := project.RepoPath
		if repoDir == "" || !IsGitRepoContext(ctx, repoDir) {
			applog.Infof("[worktree] cleanup: skipping task %s (not a git repo)", task.ID)
			continue
		}

		targetBranch := task.MergeTargetBranch
		if targetBranch == "" {
			targetBranch = ws.getGlobalMergeTarget(ctx)
		}
		if targetBranch == "" {
			targetBranch = GetDefaultBranchContext(ctx, repoDir)
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		if !matchesTaskWorktree(repoDir, &task) {
			if missingTaskWorktree(repoDir, &task) {
				err := ws.WithRepositoryMutation(repoDir, func() error {
					return ws.clearMissingWorktreeInfoUnlocked(ctx, repoDir, &task)
				})
				if err != nil {
					applog.Infof("[worktree] cleanup: failed to clear missing worktree for task %s: %v", task.ID, err)
				}
			}
			continue
		}

		// Check if branch has been merged
		if ws.isBranchTipMergedIntoTarget(repoDir, task.WorktreeBranch, targetBranch) {
			applog.Infof("[worktree] cleanup: task %s branch %s is merged to %s, cleaning up",
				task.ID, task.WorktreeBranch, targetBranch)

			// Cleanup does not establish that an app merge occurred. Preserve merge status.
			// Cleanup the worktree and delete the branch
			if err := ws.cleanupScannedWorktree(ctx, &task, repoDir); err != nil {
				applog.Infof("[worktree] cleanup: failed to cleanup task %s: %v", task.ID, err)
			} else {
				cleanedCount++
			}
		}
	}

	if cleanedCount > 0 {
		applog.Infof("[worktree] cleanup scan: cleaned up %d merged worktrees", cleanedCount)
	}

	// Also cleanup orphaned worktrees (worktrees with no corresponding task)
	if err := ctx.Err(); err != nil {
		return err
	}
	orphanedCount, err := ws.cleanupOrphanedWorktrees(ctx, references)
	if err != nil {
		applog.Infof("[worktree] cleanup: failed to cleanup orphaned worktrees: %v", err)
	} else if orphanedCount > 0 {
		applog.Infof("[worktree] cleanup scan: cleaned up %d orphaned worktrees", orphanedCount)
	}

	return nil
}

// CleanupOrphanedWorktrees removes worktrees that exist on disk but have no corresponding task in the database.
// This can happen when tasks are deleted but their worktrees weren't cleaned up.
// Returns the number of orphaned worktrees cleaned up.
func (ws *WorktreeService) CleanupOrphanedWorktrees(ctx context.Context) (int, error) {
	total := 0
	err := ws.forCleanupOrganizations(ctx, func(scoped context.Context, references map[string]int) error {
		count, err := ws.cleanupOrphanedWorktrees(scoped, references)
		total += count
		return err
	})
	return total, err
}

func (ws *WorktreeService) cleanupOrphanedWorktrees(ctx context.Context, references map[string]int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Get cleanup policy
	policy := ws.GetCleanupPolicy(ctx)
	if policy == "keep" {
		// Don't auto-cleanup if policy is "keep"
		return 0, nil
	}

	// Get all projects to check their worktrees
	projects, err := ws.projectRepo.List(ctx)
	if err != nil {
		return 0, fmt.Errorf("listing projects: %w", err)
	}

	cleanedCount := 0
	for _, project := range projects {
		if err := ctx.Err(); err != nil {
			return cleanedCount, err
		}
		if project.RepoPath == "" || !IsGitRepoContext(ctx, project.RepoPath) {
			continue
		}

		if references != nil && references[canonicalRepositoryMutationKey(ctx, project.RepoPath)] != 1 {
			continue
		}

		// List all git worktrees for this repo
		worktrees, err := ListGitWorktreesContext(ctx, project.RepoPath)
		if err != nil {
			applog.Infof("[worktree] cleanup: failed to list worktrees for project %s: %v", project.ID, err)
			continue
		}

		// Get all tasks for this project. We need both:
		// 1) knownPaths (worktree path already recorded in DB)
		// 2) knownTaskIDs (task exists but may not have worktree_path persisted yet)
		allTasks, err := ws.taskRepo.ListByProject(persistence.WithTaskInventory(ctx), project.ID, "")
		if err != nil {
			applog.Infof("[worktree] cleanup: failed to list tasks for project %s: %v", project.ID, err)
			continue
		}

		// Build maps of known paths, task IDs, and lineage branches. Cleanup is
		// intentionally conservative: any worktree/branch still referenced by task
		// metadata or chained-task lineage is treated as in-use.
		knownPaths := make(map[string]bool)
		knownTaskIDs := make(map[string]bool)
		knownLineageBranches := make(map[string]string)
		for _, task := range allTasks {
			knownTaskIDs[task.ID] = true
			if task.WorktreePath != "" {
				knownPaths[task.WorktreePath] = true
			}
			if task.WorktreeBranch != "" {
				knownLineageBranches[task.WorktreeBranch] = task.ID
			}
			if task.BaseBranch != "" {
				knownLineageBranches[task.BaseBranch] = task.ID
			}
		}

		targetBranch := ws.getGlobalMergeTarget(ctx)
		if targetBranch == "" {
			targetBranch = GetDefaultBranchContext(ctx, project.RepoPath)
		}

		// Check each worktree to see if it's orphaned
		for _, worktree := range worktrees {
			if err := ctx.Err(); err != nil {
				return cleanedCount, err
			}
			// Skip the main worktree (the original repo)
			if worktree.IsMain {
				continue
			}

			// Known in DB, not orphaned.
			if knownPaths[worktree.Path] {
				continue
			}

			// Worktree directories follow .worktrees/task_<taskID> and follow-up
			// worktrees follow .worktrees/task_<taskID>_followup_<timestamp>. If
			// the task still exists but metadata was stale or temporarily empty,
			// treat the worktree as in-use.
			taskID, ok := cleanupWorktreeTaskID(project.RepoPath, worktree.Path)
			if !ok {
				continue
			}
			if knownTaskIDs[taskID] {
				applog.Debugf("[worktree] cleanup: skipping worktree at %s because task %s still exists", worktree.Path, taskID)
				continue
			}

			if ownerID, ok := knownLineageBranches[worktree.Branch]; ok {
				applog.Debugf("[worktree] cleanup: skipping worktree at %s because branch %s is referenced by task lineage %s", worktree.Path, worktree.Branch, ownerID)
				continue
			}

			if dirty, ok := worktreeDirtyState(ctx, worktree.Path); !ok || dirty {
				applog.Debugf("[worktree] cleanup: skipping worktree at %s because dirty state is unsafe (dirty=%v ok=%v)", worktree.Path, dirty, ok)
				continue
			}

			if !worktreeHeadMergedIntoTarget(ctx, worktree.Path, targetBranch) {
				applog.Debugf("[worktree] cleanup: skipping worktree at %s because HEAD is not merged into %s", worktree.Path, targetBranch)
				continue
			}

			removed, err := ws.cleanupOrphanedWorktree(ctx, &project, worktree.Path)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return cleanedCount, ctxErr
				}
				applog.Infof("[worktree] cleanup: failed to revalidate/remove orphaned worktree %s: %v", worktree.Path, err)
				continue
			}
			if removed {
				cleanedCount++
			}
		}
	}

	return cleanedCount, nil
}

func (ws *WorktreeService) cleanupOrphanedWorktree(ctx context.Context, project *models.Project, candidatePath string) (bool, error) {
	if project == nil || strings.TrimSpace(project.RepoPath) == "" {
		return false, nil
	}
	removed := false
	err := ws.WithRepositoryMutation(project.RepoPath, func() error {
		lock := worktreeLifecycleLock(project.RepoPath)
		lock.Lock()
		defer lock.Unlock()
		worktrees, err := ListGitWorktreesContext(ctx, project.RepoPath)
		if err != nil {
			return err
		}
		var candidate *WorktreeInfo
		for i := range worktrees {
			if filepath.Clean(worktrees[i].Path) == filepath.Clean(candidatePath) {
				candidate = &worktrees[i]
				break
			}
		}
		if candidate == nil || candidate.IsMain {
			return nil
		}

		allTasks, err := ws.taskRepo.ListByProject(persistence.WithTaskInventory(ctx), project.ID, "")
		if err != nil {
			return err
		}
		knownPaths := make(map[string]bool)
		knownTaskIDs := make(map[string]bool)
		knownLineageBranches := make(map[string]string)
		for _, task := range allTasks {
			knownTaskIDs[task.ID] = true
			if task.WorktreePath != "" {
				knownPaths[filepath.Clean(task.WorktreePath)] = true
			}
			if task.WorktreeBranch != "" {
				knownLineageBranches[task.WorktreeBranch] = task.ID
			}
			if task.BaseBranch != "" {
				knownLineageBranches[task.BaseBranch] = task.ID
			}
		}
		if knownPaths[filepath.Clean(candidate.Path)] {
			return nil
		}
		taskID, ok := cleanupWorktreeTaskID(project.RepoPath, candidate.Path)
		if !ok || knownTaskIDs[taskID] {
			return nil
		}
		if _, ok := knownLineageBranches[candidate.Branch]; ok {
			return nil
		}
		if dirty, ok := worktreeDirtyState(ctx, candidate.Path); !ok || dirty {
			return nil
		}
		targetBranch := ws.getGlobalMergeTarget(ctx)
		if targetBranch == "" {
			targetBranch = GetDefaultBranchContext(ctx, project.RepoPath)
		}
		if models.IsSelfTarget(candidate.Branch, targetBranch) || !worktreeHeadMergedIntoTarget(ctx, candidate.Path, targetBranch) {
			return nil
		}
		deleteBranch := worktreeBranchSafeToDelete(ctx, project.RepoPath, candidate.Branch, targetBranch, knownLineageBranches)
		if candidate.Branch != "" && !deleteBranch {
			applog.Infof("[worktree] cleanup: orphaned worktree at %s has branch %s that is not safe to delete; removing worktree only", candidate.Path, candidate.Branch)
		}
		applog.Infof("[worktree] cleanup: found orphaned worktree at %s (branch: %s)", candidate.Path, candidate.Branch)

		cmd := exec.CommandContext(ctx, "git", "worktree", "remove", "--force", candidate.Path)
		cmd.Dir = project.RepoPath
		if output, removeErr := cmd.CombinedOutput(); removeErr != nil {
			outputText := string(output)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if strings.Contains(outputText, "cannot remove a locked working tree") {
				return nil
			}
			applog.Infof("[worktree] cleanup: git worktree remove failed, attempting manual cleanup: %v (output: %s)", removeErr, outputText)
			if err := os.RemoveAll(candidate.Path); err != nil {
				return err
			}
			pruneCmd := exec.CommandContext(ctx, "git", "worktree", "prune")
			pruneCmd.Dir = project.RepoPath
			_ = pruneCmd.Run()
		}
		if deleteBranch {
			deleteCmd := exec.CommandContext(ctx, "git", "branch", "-D", candidate.Branch)
			deleteCmd.Dir = project.RepoPath
			if out, err := deleteCmd.CombinedOutput(); err != nil {
				applog.Infof("[worktree] cleanup: failed to delete orphaned branch %s: %s", candidate.Branch, string(out))
			}
		}
		removed = true
		return nil
	})
	return removed, err
}

var cleanupWorktreeName = regexp.MustCompile(`^task_([a-f0-9]{32})(_followup_[0-9]+)?$`)

func matchesTaskWorktree(repoDir string, task *models.Task) bool {
	id, ok := cleanupWorktreeTaskID(repoDir, task.WorktreePath)
	return ok && id == task.ID
}

// A failed symlink resolution alone does not prove a worktree is gone.
// Lstat distinguishes a missing directory from a dangling symlink.
func missingTaskWorktree(repoDir string, task *models.Task) bool {
	path := task.WorktreePath
	match := cleanupWorktreeName.FindStringSubmatch(filepath.Base(path))
	root := filepath.Join(repoDir, ".worktrees")
	if match == nil || match[1] != task.ID || path != filepath.Join(root, match[0]) {
		return false
	}
	if info, err := os.Stat(repoDir); err != nil || !info.IsDir() {
		return false
	}
	info, err := os.Lstat(root)
	if err != nil {
		return os.IsNotExist(err)
	}
	if !info.IsDir() {
		return false
	}
	_, err = os.Lstat(path)
	return os.IsNotExist(err)
}

// Recheck under the repository mutation lock in case a follow-up replaced the
// checkout after the scan. Never run Git removal or branch deletion here.
func (ws *WorktreeService) clearMissingWorktreeInfoUnlocked(ctx context.Context, repoDir string, task *models.Task) error {
	fresh, err := ws.taskRepo.GetByID(ctx, task.ID)
	if err != nil || fresh == nil {
		return err
	}
	if fresh.Hidden() || fresh.ProjectID != task.ProjectID || fresh.WorktreePath != task.WorktreePath || fresh.WorktreeBranch != task.WorktreeBranch {
		return nil
	}
	if fresh.Status == models.StatusRunning || fresh.Status == models.StatusPending || fresh.Status == models.StatusQueued || !missingTaskWorktree(repoDir, fresh) {
		return nil
	}
	return ws.taskRepo.ClearWorktreeInfo(ctx, fresh.ID)
}

// Automatic cleanup only considers direct children of this repository's
// .worktrees directory. Resolve repository aliases, but reject symlinks below it.
func cleanupWorktreeTaskID(repoDir, worktreePath string) (string, bool) {
	match := cleanupWorktreeName.FindStringSubmatch(filepath.Base(worktreePath))
	parent := filepath.Dir(worktreePath)
	if match == nil || filepath.Base(parent) != ".worktrees" {
		return "", false
	}
	repo, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(worktreePath)
	if err != nil || resolved != filepath.Join(repo, ".worktrees", match[0]) {
		return "", false
	}
	return match[1], true
}

func worktreeDirtyState(ctx context.Context, worktreePath string) (dirty bool, ok bool) {
	if worktreePath == "" {
		return false, false
	}
	cmd := diffGitCommand(ctx, "status", "--porcelain", "--untracked-files=all")
	cmd.Dir = worktreePath
	out, err := cmd.Output()
	if err != nil || ctx.Err() != nil {
		return false, false
	}
	return strings.TrimSpace(string(out)) != "", true
}

func worktreeHeadMergedIntoTarget(ctx context.Context, worktreePath, targetBranch string) bool {
	if worktreePath == "" || targetBranch == "" {
		return false
	}
	cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", "HEAD", targetBranch)
	cmd.Dir = worktreePath
	return cmd.Run() == nil && ctx.Err() == nil
}

func worktreeBranchSafeToDelete(ctx context.Context, repoDir, branchName, targetBranch string, knownLineageBranches map[string]string) bool {
	if branchName == "" || targetBranch == "" || models.IsSelfTarget(branchName, targetBranch) {
		return false
	}
	if _, ok := knownLineageBranches[branchName]; ok {
		return false
	}
	checkBranch := exec.CommandContext(ctx, "git", "rev-parse", "--verify", branchName)
	checkBranch.Dir = repoDir
	if err := checkBranch.Run(); err != nil || ctx.Err() != nil {
		return false
	}
	checkTarget := exec.CommandContext(ctx, "git", "rev-parse", "--verify", targetBranch)
	checkTarget.Dir = repoDir
	if err := checkTarget.Run(); err != nil || ctx.Err() != nil {
		return false
	}
	cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", branchName, targetBranch)
	cmd.Dir = repoDir
	return cmd.Run() == nil && ctx.Err() == nil
}

// WorktreeInfo represents information about a git worktree.
type WorktreeInfo struct {
	Path   string
	Branch string
	IsMain bool
	Locked bool
}

func IsGitWorktreeLocked(repoDir, worktreePath string) bool {
	if strings.TrimSpace(repoDir) == "" || strings.TrimSpace(worktreePath) == "" {
		return false
	}
	worktrees, err := ListGitWorktrees(repoDir)
	if err != nil {
		return false
	}
	resolvedWanted, err := filepath.EvalSymlinks(worktreePath)
	if err != nil {
		resolvedWanted = filepath.Clean(worktreePath)
	}
	for _, worktree := range worktrees {
		resolvedPath, err := filepath.EvalSymlinks(worktree.Path)
		if err != nil {
			resolvedPath = filepath.Clean(worktree.Path)
		}
		if resolvedPath == resolvedWanted {
			return worktree.Locked
		}
	}
	return false
}

// ListGitWorktrees lists all worktrees for a git repository.
func ListGitWorktrees(repoDir string) ([]WorktreeInfo, error) {
	return ListGitWorktreesContext(context.Background(), repoDir)
}

// ListGitWorktreesContext lists all worktrees for a git repository.
func ListGitWorktreesContext(ctx context.Context, repoDir string) ([]WorktreeInfo, error) {
	cmd := exec.CommandContext(ctx, "git", "worktree", "list", "--porcelain")
	cmd.Dir = repoDir
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("git worktree list failed: %w (output: %s)", err, string(output))
	}

	// Resolve repoDir symlinks for comparison
	resolvedRepoDir, _ := filepath.EvalSymlinks(repoDir)
	if resolvedRepoDir == "" {
		resolvedRepoDir = repoDir
	}

	var worktrees []WorktreeInfo
	var current WorktreeInfo
	lines := strings.Split(string(output), "\n")

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			// End of a worktree entry
			if current.Path != "" {
				// Resolve symlinks for comparison
				resolvedPath, _ := filepath.EvalSymlinks(current.Path)
				if resolvedPath == "" {
					resolvedPath = current.Path
				}
				// Mark as main if this is the original repo directory
				if resolvedPath == resolvedRepoDir {
					current.IsMain = true
				}
				worktrees = append(worktrees, current)
				current = WorktreeInfo{}
			}
			continue
		}

		if strings.HasPrefix(line, "worktree ") {
			current.Path = strings.TrimPrefix(line, "worktree ")
		} else if strings.HasPrefix(line, "branch ") {
			current.Branch = strings.TrimPrefix(line, "branch ")
			// Remove "refs/heads/" prefix
			current.Branch = strings.TrimPrefix(current.Branch, "refs/heads/")
		} else if strings.HasPrefix(line, "HEAD ") && current.Branch == "" {
			// Detached HEAD, not on a branch
			current.Branch = ""
		} else if line == "locked" || strings.HasPrefix(line, "locked ") {
			current.Locked = true
		}
	}

	// Don't forget the last entry if file doesn't end with blank line
	if current.Path != "" {
		// Resolve symlinks for comparison
		resolvedPath, _ := filepath.EvalSymlinks(current.Path)
		if resolvedPath == "" {
			resolvedPath = current.Path
		}
		// Mark as main if this is the original repo directory
		if resolvedPath == resolvedRepoDir {
			current.IsMain = true
		}
		worktrees = append(worktrees, current)
	}

	return worktrees, nil
}

func gitOutputContext(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := gitidentity.Command(ctx, args...)
	cmd.Dir = dir
	return cmd.CombinedOutput()
}

// Workers never own a worktree record. Resolve the lead again on each turn.
func (ws *WorktreeService) SharedDirectory(ctx context.Context, worker *models.Task) (string, error) {
	unlock := persistence.LockTaskLifecycle(*worker.ParentTaskID)
	defer unlock()
	lead, err := ws.taskRepo.GetByID(ctx, *worker.ParentTaskID)
	if err != nil {
		return "", err
	}
	if lead == nil || lead.ProjectID != worker.ProjectID || lead.SwarmStatus != models.DynamicSwarm || lead.SwarmRole != models.SwarmRoleParent || lead.Status == models.StatusCancelled {
		return "", fmt.Errorf("shared lead worktree unavailable")
	}
	// Cleanup can remove an unchanged checkout without marking the lead merged.
	if lead.Status == models.StatusCompleted && lead.WorktreePath == "" && ws.projectRepo != nil {
		project, err := ws.projectRepo.GetByID(ctx, lead.ProjectID)
		if err != nil {
			return "", err
		}
		if project != nil {
			// Resume from the target tip, even if the lead retains its original chain commit.
			dir, _, err := ws.setupWorktree(ctx, lead, project.RepoPath, true)
			return dir, err
		}
	}
	if lead.WorktreePath == "" || !IsGitRepo(lead.WorktreePath) {
		return "", fmt.Errorf("shared lead worktree unavailable")
	}
	return lead.WorktreePath, nil
}

var errSwarmWorkersActive = errors.New("swarm workers still active")

// CheckSharedMerge is used both for merge controls and under the repository lease.
func (ws *WorktreeService) CheckSharedMerge(ctx context.Context, t *models.Task) error {
	err := ws.checkSharedWriters(ctx, t)
	if errors.Is(err, errSwarmWorkersActive) {
		return errors.New("Wait for swarm workers to finish before merging.")
	}
	return err
}

func (ws *WorktreeService) checkSharedWriters(ctx context.Context, t *models.Task) error {
	return checkSharedWriters(ctx, ws.taskRepo, t)
}

func checkSharedWriters(ctx context.Context, repo persistence.TaskStore, t *models.Task) error {
	if t == nil || t.SwarmStatus != models.DynamicSwarm {
		return nil
	}
	if t.SharedWorker() {
		return fmt.Errorf("only the lead can manage the shared worktree")
	}
	if repo == nil {
		return errors.New("cannot verify swarm worker activity")
	}
	idle, err := sharedWorkersIdle(ctx, repo, t)
	if err == nil && !idle {
		return errSwarmWorkersActive
	}
	return err
}

func sharedWorkersIdle(ctx context.Context, repo persistence.TaskStore, t *models.Task) (bool, error) {
	children, err := repo.ListSwarmChildrenForInspection(ctx, t.ProjectID, t.ID)
	if err != nil {
		return false, err
	}
	for _, child := range children {
		if child.ReservesWorkerSlot() {
			return false, nil
		}
	}
	return true, nil
}

// Revalidate after the scan and serialize removal with archive/trash. Dynamic
// leads already acquire this lock and revalidate inside CleanupWorktree.
func (ws *WorktreeService) cleanupScannedWorktree(ctx context.Context, task *models.Task, repoDir string) error {
	if task.SwarmStatus != models.DynamicSwarm || task.SwarmRole != models.SwarmRoleParent {
		defer persistence.LockTaskLifecycle(task.ID)()
		fresh, err := ws.taskRepo.GetByID(ctx, task.ID)
		if err != nil {
			return err
		}
		if fresh == nil || fresh.Hidden() || fresh.WorktreePath != task.WorktreePath || fresh.WorktreeBranch != task.WorktreeBranch || fresh.Status != task.Status {
			return ErrMergeEligibilityChanged
		}
	}
	return ws.CleanupWorktree(ctx, task, repoDir, true)
}
