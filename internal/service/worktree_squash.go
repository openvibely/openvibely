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
)

// Check before auto-committing. A stale worktree path must never cause us to
// commit or rewrite another checkout. Linked PRs are also checked by the handler.
func validateSquashBranch(ctx context.Context, task *models.Task, repo, target string) error {
	dir, branch := task.WorktreePath, task.WorktreeBranch
	if branch == target || target == "" {
		return errors.New("squash requires a separate local target branch")
	}
	if _, err := gitOutput(repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
		return errors.New("squash requires an existing local task branch")
	}
	if _, err := gitOutput(repo, "show-ref", "--verify", "--quiet", squashBackupRef(task)); err == nil {
		return fmt.Errorf("a previous squash needs recovery at %s", squashBackupRef(task))
	}
	if dir != "" {
		if canonicalRepositoryMutationKey(ctx, dir) != canonicalRepositoryMutationKey(ctx, repo) || GetCurrentBranch(dir) != branch {
			return errors.New("squash requires the task worktree to be on its expected branch in this repository")
		}
		gitDir, err := gitOutput(dir, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return err
		}
		for _, marker := range []string{"MERGE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer"} {
			if _, err := os.Stat(filepath.Join(strings.TrimSpace(string(gitDir)), marker)); !os.IsNotExist(err) {
				return fmt.Errorf("cannot squash while another Git operation is active (%s)", marker)
			}
		}
	}
	refs, err := gitOutput(repo, "for-each-ref", "--format=%(refname) %(upstream)", "refs/heads/"+branch, "refs/remotes/")
	if err != nil {
		return fmt.Errorf("checking whether task branch was published: %w", err)
	}
	for _, line := range strings.Split(string(refs), "\n") {
		ref, upstream, _ := strings.Cut(line, " ")
		if task.HasOpenPullRequest || (ref == "refs/heads/"+branch && upstream != "") || (strings.HasPrefix(ref, "refs/remotes/") && strings.HasSuffix(ref, "/"+branch)) {
			return errors.New("squash rewrites task history. This branch appears to be published. Use a merge commit instead")
		}
	}
	return nil
}

func squashBackupRef(task *models.Task) string {
	return "refs/openvibely/squash-backup/" + task.ID
}

// squashTaskBranch runs under the repository lease. The backup is created
// after auto-commit so an unsuccessful squash also preserves the user's edits.
func (ws *WorktreeService) squashTaskBranch(ctx context.Context, task *models.Task, repo, target string) (result *MergeResult, err error) {
	conflict := false
	cleanup := context.WithoutCancel(ctx)
	defer func() {
		if err == nil {
			return
		}
		if conflict {
			ws.recordMergeConflict(cleanup, task, false)
		} else {
			_ = ws.taskRepo.UpdateMergeStatus(cleanup, task.ID, models.MergeStatusFailed)
		}
		result = &MergeResult{ErrorMessage: err.Error()}
	}()
	dir := task.WorktreePath
	if dir == "" {
		var remove func()
		dir, remove, err = temporarySquashCheckout(ctx, repo, task.WorktreeBranch)
		if err != nil {
			return nil, err
		}
		defer remove()
	}
	base, err := gitCommitSHA(repo, "refs/heads/"+target+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("resolving squash target %s: %w", target, err)
	}
	targetDir, err := findWorktreeForBranch(repo, target)
	if err != nil {
		return nil, err
	}
	if targetDir == "" {
		var remove func()
		targetDir, remove, err = temporarySquashCheckout(ctx, repo, target)
		if err != nil {
			return nil, err
		}
		defer remove()
	}
	targetUnchanged := func() bool {
		head, e := gitCommitSHA(targetDir, "HEAD")
		return e == nil && head == base && GetCurrentBranch(targetDir) == target
	}
	if !targetUnchanged() {
		return nil, errors.New("squash target changed before merge")
	}
	if HasActiveMerge(targetDir) || len(ActiveConflictFiles(targetDir)) > 0 {
		return nil, errors.New("cannot squash during an active target merge")
	}
	original, err := gitCommitSHA(dir, "HEAD")
	if err != nil {
		return nil, err
	}
	checkTask := func() error {
		if head, e := gitCommitSHA(dir, "HEAD"); e != nil || head != original || GetCurrentBranch(dir) != task.WorktreeBranch {
			return errors.New("task branch changed during squash")
		}
		if status, e := gitOutput(dir, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none"); e != nil || len(status) != 0 {
			return errors.New("squash requires a clean task worktree")
		}
		return nil
	}
	if err := checkTask(); err != nil {
		return nil, err
	}
	backup := squashBackupRef(task)
	if out, e := gitOutput(dir, "update-ref", backup, original, ""); e != nil {
		return nil, fmt.Errorf("cannot create squash recovery ref %s: %s: %w", backup, out, e)
	}
	// Once the target commit exists, never roll it back or discard a late task
	// edit. Retain the recovery ref until both branches agree.
	committed := false
	defer func() {
		if err != nil && committed {
			err = fmt.Errorf("target %s was committed but task synchronization failed (original task saved at %s): %w", target, backup, err)
			return
		}
		if out, e := gitOutput(dir, "update-ref", "-d", backup, original); e != nil {
			applog.Infof("[worktree] could not remove squash recovery ref %s: %s", backup, out)
		}
	}()
	// Combine final trees, without replaying commits that Git might skip as
	// previously cherry-picked even when the target later reverted them.
	before, err := StagedPaths(targetDir)
	if err != nil {
		return nil, err
	}
	out, mergeErr := gitOutputContext(ctx, targetDir, "merge", "--squash", "--no-autostash", "--no-overwrite-ignore", original)
	after, err := StagedPaths(targetDir)
	if err != nil {
		return nil, err
	}
	var paths []string
	for path := range after {
		if !before[path] {
			paths = append(paths, path)
		}
	}
	if mergeErr != nil {
		files := ActiveConflictFiles(targetDir)
		conflict = len(files) > 0
		paths = appendUniquePaths(paths, files...)
	}
	if !targetUnchanged() {
		return nil, errors.New("squash target changed during merge. Check the target index before retrying")
	}
	if len(paths) > 0 {
		defer func() {
			if !committed && err != nil && targetUnchanged() {
				err = errors.Join(err, ResetSquashMergeChanges(targetDir, paths))
			}
		}()
	}
	if mergeErr != nil {
		return nil, fmt.Errorf("squash merge failed: %s: %w", out, mergeErr)
	}
	if len(paths) == 0 {
		return nil, errors.New("no task changes to squash")
	}
	if err := checkTask(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := append([]string{"--literal-pathspecs", "commit", "-m", "Squash merge task: " + task.Title, "--only", "--"}, paths...)
	if out, e := gitOutputContext(cleanup, targetDir, args...); e != nil {
		return nil, fmt.Errorf("squash commit failed: %s: %w", strings.TrimSpace(string(out)), e)
	}
	committed = true
	tip, err := gitCommitSHA(targetDir, "HEAD")
	if err != nil {
		return nil, err
	}
	if parent, e := gitCommitSHA(targetDir, tip+"^"); e != nil || parent != base || GetCurrentBranch(targetDir) != target {
		return nil, errors.New("unexpected target history after squash")
	}
	if err := checkTask(); err != nil {
		return nil, err
	}
	if out, e := gitOutput(dir, "reset", "--hard", tip); e != nil {
		return nil, fmt.Errorf("resetting task to %s: %s: %w", tip, out, e)
	}
	if ws.llmSvc != nil {
		if e := ws.llmSvc.RecordTaskCommitStat(cleanup, task, nil, targetDir, tip); e != nil {
			applog.Infof("[task-commit-stats] recording squash %s: %v", tip, e)
		}
	}
	_ = ws.taskRepo.UpdateMergeStatus(cleanup, task.ID, models.MergeStatusMerged)
	return &MergeResult{Success: true, MergeCommit: tip}, nil
}

// Use a separate checkout for a retained branch without switching the user's repository.
func temporarySquashCheckout(ctx context.Context, repo, branch string) (string, func(), error) {
	dir, err := os.MkdirTemp("", "openvibely-squash-*")
	if err != nil {
		return "", nil, err
	}
	if out, e := gitOutputContext(ctx, repo, "worktree", "add", "--", dir, branch); e != nil {
		_ = os.Remove(dir)
		return "", nil, fmt.Errorf("checking out %s for squash: %s: %w", branch, out, e)
	}
	return dir, func() {
		if out, e := gitOutput(repo, "worktree", "remove", dir); e != nil {
			applog.Infof("[worktree] retained temporary squash worktree %s: %s", dir, out)
		}
	}, nil
}
