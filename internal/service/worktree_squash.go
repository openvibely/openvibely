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
	// A retained task branch may no longer have a checkout.
	if task.WorktreePath == "" {
		dir, e := os.MkdirTemp("", "openvibely-squash-*")
		if e != nil {
			return nil, e
		}
		if out, e := gitOutputContext(ctx, repo, "worktree", "add", "--", dir, task.WorktreeBranch); e != nil {
			_ = os.Remove(dir)
			return nil, fmt.Errorf("checking out task branch for squash: %s: %w", out, e)
		}
		defer func() {
			if out, e := gitOutput(repo, "worktree", "remove", dir); e != nil {
				applog.Infof("[worktree] retained temporary squash worktree %s: %s", dir, out)
			}
		}()
		copyTask := *task
		copyTask.WorktreePath = dir
		task = &copyTask
	}
	dir := task.WorktreePath
	if status, e := GitStatusPorcelain(ctx, dir); e != nil || status != "" {
		return nil, errors.New("squash requires a clean task worktree after auto-commit")
	}
	original, err := gitCommitSHA(dir, "HEAD")
	if err != nil {
		return nil, err
	}
	targetRef := "refs/heads/" + target
	base, err := gitCommitSHA(repo, targetRef+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("resolving squash target %s: %w", target, err)
	}
	backup := squashBackupRef(task)
	if out, e := gitOutput(dir, "update-ref", backup, original, ""); e != nil {
		return nil, fmt.Errorf("cannot create squash recovery ref %s: %s: %w", backup, out, e)
	}
	tip := original
	softReset := false
	defer func() {
		if err != nil {
			if restoreErr := restoreSquash(dir, task.WorktreeBranch, original, tip, base, softReset); restoreErr != nil {
				err = fmt.Errorf("%w (recovery failed: %v, original task preserved at %s)", err, restoreErr, backup)
				return
			}
		}
		if out, e := gitOutput(dir, "update-ref", "-d", backup, original); e != nil {
			applog.Infof("[worktree] could not remove squash recovery ref %s: %s", backup, out)
		}
	}()
	if _, e := gitOutput(dir, "merge-base", "--is-ancestor", base, original); e != nil {
		// Pin the target and keep rebase.updateRefs from moving other task branches.
		if out, e := gitOutputContext(ctx, dir, "rebase", "--no-update-refs", "--no-autostash", base); e != nil {
			conflict = len(ActiveConflictFiles(dir)) > 0
			// A hook or cancellation can interrupt rebase without conflict files.
			// The preflight excluded an operation already in progress.
			_ = AbortRebase(dir)
			return nil, fmt.Errorf("squash rebase failed: %s: %w", strings.TrimSpace(string(out)), e)
		}
		tip, err = gitCommitSHA(dir, "HEAD")
		if err != nil {
			return nil, err
		}
	}
	tree, err := gitCommitSHA(dir, tip+"^{tree}")
	if err != nil {
		return nil, err
	}
	baseTree, err := gitCommitSHA(dir, base+"^{tree}")
	if err != nil {
		return nil, err
	}
	if tree == baseTree {
		return nil, errors.New("no task changes to squash")
	}
	if status, e := GitStatusPorcelain(ctx, dir); e != nil || status != "" || GetCurrentBranch(dir) != task.WorktreeBranch {
		return nil, errors.New("task worktree changed during squash")
	}
	if out, e := gitOutputContext(ctx, dir, "reset", "--soft", base); e != nil {
		return nil, fmt.Errorf("preparing squash: %s: %w", out, e)
	}
	softReset = true
	if out, e := gitOutputContext(ctx, dir, "commit", "-m", "Squash merge task: "+task.Title); e != nil {
		return nil, fmt.Errorf("squash commit failed: %s: %w", strings.TrimSpace(string(out)), e)
	}
	softReset = false
	tip, err = gitCommitSHA(dir, "HEAD")
	if err != nil {
		return nil, err
	}
	if committedTree, e := gitCommitSHA(dir, tip+"^{tree}"); e != nil || committedTree != tree {
		return nil, errors.New("squash commit differs from the task contents")
	}
	if current, e := gitCommitSHA(repo, targetRef); e != nil || current != base {
		return nil, errors.New("squash target moved during merge. Retry with the latest target")
	}
	result, err = ws.advanceTarget(cleanup, task, repo, target, base, tip, "--no-overwrite-ignore", tip)
	if err != nil {
		return result, fmt.Errorf("%s: %w", result.ErrorMessage, err)
	}
	if ws.llmSvc != nil {
		if e := ws.llmSvc.RecordTaskCommitStat(cleanup, task, nil, dir, tip); e != nil {
			applog.Infof("[task-commit-stats] recording squash %s: %v", tip, e)
		}
	}
	return result, nil
}

// Undo only our own ref moves. Never discard unrelated edits or a new commit.
func restoreSquash(dir, branch, original, tip, base string, softReset bool) error {
	if GetCurrentBranch(dir) != branch {
		return errors.New("task branch changed during squash")
	}
	current, err := gitCommitSHA(dir, "HEAD")
	if err != nil {
		return err
	}
	if softReset && current == base {
		if out, e := gitOutput(dir, "reset", "--soft", tip); e != nil {
			return fmt.Errorf("restoring pre-commit state: %s: %w", out, e)
		}
		current = tip
	}
	if current == original {
		return nil
	}
	if current != tip {
		return errors.New("task HEAD changed during squash")
	}
	if out, e := gitOutput(dir, "reset", "--keep", original); e != nil {
		return fmt.Errorf("restoring task branch: %s: %w", out, e)
	}
	return nil
}
