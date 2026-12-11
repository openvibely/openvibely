package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/repokey"
)

const taskMoveLimit = 100 << 20

func moveGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// snapshotTaskGit uses a private index and temporary ref. The user's HEAD,
// index, worktree and branch are never changed, even when export fails.
func snapshotTaskGit(ctx context.Context, dir, temp string, s *models.TaskMoveSnapshot) error {
	return snapshotTaskGitWithBundle(ctx, dir, temp, s, true)
}

func snapshotTaskGitWithBundle(ctx context.Context, dir, temp string, s *models.TaskMoveSnapshot, bundle bool) error {
	if unresolved, err := moveGit(ctx, dir, nil, "ls-files", "-u"); err != nil {
		return err
	} else if unresolved != "" {
		return fmt.Errorf("Resolve Git conflicts before switching servers")
	}
	if modules, err := moveGit(ctx, dir, nil, "ls-files", "--stage"); err != nil {
		return err
	} else {
		for _, line := range strings.Split(modules, "\n") {
			if strings.HasPrefix(line, "160000 ") {
				return fmt.Errorf("Moving tasks with Git submodules is not supported yet")
			}
		}
	}
	// LFS content lives outside the Git objects in the bundle. Refuse it rather
	// than silently transferring pointers without their content.

	tracked, err := moveGit(ctx, dir, nil, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	attributes := exec.CommandContext(ctx, "git", "check-attr", "--stdin", "-z", "filter")
	attributes.Dir = dir
	attributes.Stdin = strings.NewReader(tracked)
	checked, err := attributes.Output()
	if err != nil {
		return fmt.Errorf("Checking Git file filters: %w", err)
	}
	values := strings.Split(string(checked), "\x00")
	for i := 2; i < len(values); i += 3 {
		if values[i] == "lfs" {
			return fmt.Errorf("Moving tasks with Git LFS is not supported yet")
		}
	}
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		p, err := moveGit(ctx, dir, nil, "rev-parse", "--git-path", marker)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if _, err := os.Stat(p); err == nil {
			return fmt.Errorf("Finish the Git operation before switching servers")
		}
	}
	s.Head, err = moveGit(ctx, dir, nil, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	index, err := moveGit(ctx, dir, nil, "rev-parse", "--git-path", "index")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(index) {
		index = filepath.Join(dir, index)
	}
	data, err := os.ReadFile(index)
	if err != nil {
		return err
	}
	private := filepath.Join(temp, "index")
	if err := os.WriteFile(private, data, 0600); err != nil {
		return err
	}
	env := []string{"GIT_INDEX_FILE=" + private, "GIT_AUTHOR_NAME=OpenVibely", "GIT_AUTHOR_EMAIL=transfer@openvibely.local", "GIT_COMMITTER_NAME=OpenVibely", "GIT_COMMITTER_EMAIL=transfer@openvibely.local"}
	tree, err := moveGit(ctx, dir, env, "write-tree")
	if err != nil {
		return err
	}
	s.Index, err = moveGit(ctx, dir, env, "commit-tree", tree, "-p", s.Head, "-m", "Task transfer index")
	if err != nil {
		return err
	}
	if _, err = moveGit(ctx, dir, env, "add", "-A", "--", "."); err != nil {
		return err
	}
	tree, err = moveGit(ctx, dir, env, "write-tree")
	if err != nil {
		return err
	}

	stagedFiles, err := moveGit(ctx, dir, env, "ls-files", "--stage")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(stagedFiles, "\n") {
		if strings.HasPrefix(line, "160000 ") {
			return fmt.Errorf("Moving nested Git repositories or submodules is not supported yet")
		}
	}
	s.Worktree, err = moveGit(ctx, dir, env, "commit-tree", tree, "-p", s.Index, "-m", "Task transfer worktree")
	if err != nil {
		return err
	}
	if !bundle {
		return nil
	}
	ref := "refs/openvibely/transfers/" + s.TransferID
	if _, err = moveGit(ctx, dir, nil, "update-ref", ref, s.Worktree); err != nil {
		return err
	}
	defer moveGit(context.WithoutCancel(ctx), dir, nil, "update-ref", "-d", ref)
	// The published base comes from the destination clone; only local history
	// and the two snapshots need to cross the connection.
	args := []string{"bundle", "create", filepath.Join(temp, "code.bundle"), ref}
	if origin, e := moveGit(ctx, dir, nil, "remote", "get-url", "origin"); e == nil && repokey.Normalize(origin) == repokey.Normalize(s.RepoURL) {
		if base, e := moveGit(ctx, dir, nil, "merge-base", "HEAD", "refs/remotes/origin/HEAD"); e == nil {
			args = append(args, "^"+base)
		}
	}
	if _, err = moveGit(ctx, dir, nil, args...); err != nil {
		return err
	}
	info, err := os.Stat(filepath.Join(temp, "code.bundle"))
	if err != nil {
		return err
	}
	if info.Size() > taskMoveLimit {
		return fmt.Errorf("Task code exceeds the 100 MB transfer limit; push large commits before switching servers")
	}
	return nil
}

func restoreTaskGit(ctx context.Context, repo, bundle, path, branch string, s models.TaskMoveSnapshot) error {
	for _, sha := range []string{s.Head, s.Index, s.Worktree} {
		if len(sha) != 40 && len(sha) != 64 {
			return fmt.Errorf("Invalid transfer commit")
		}
		for _, c := range sha {
			if !strings.ContainsRune("0123456789abcdef", c) {
				return fmt.Errorf("Invalid transfer commit")
			}
		}
	}
	if _, err := moveGit(ctx, repo, nil, "bundle", "verify", bundle); err != nil {
		// Existing checkouts may predate the source's published base.
		if _, fetchErr := moveGit(ctx, repo, nil, "fetch", "origin"); fetchErr != nil {
			return fmt.Errorf("Fetching destination repository: %w", fetchErr)
		}
		if _, verifyErr := moveGit(ctx, repo, nil, "bundle", "verify", bundle); verifyErr != nil {
			return verifyErr
		}
	}
	if _, err := moveGit(ctx, repo, nil, "fetch", "--no-tags", bundle, "refs/openvibely/transfers/"+s.TransferID); err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		// An unfinished import may be retried, but it must still own this checkout.
		got, err := moveGit(ctx, path, nil, "symbolic-ref", "--short", "HEAD")
		if err != nil || got != branch {
			return fmt.Errorf("Transfer checkout already exists and belongs to another branch")
		}
	} else if !os.IsNotExist(err) {
		return err
	} else {
		args := []string{"worktree", "add", "-b", branch, path, s.Head}
		if existing, e := moveGit(ctx, repo, nil, "rev-parse", "--verify", "refs/heads/"+branch); e == nil {
			if existing != s.Head {
				return fmt.Errorf("Transfer branch changed; cannot overwrite it")
			}
			args = []string{"worktree", "add", path, branch}
		}
		if _, err := moveGit(ctx, repo, nil, args...); err != nil {
			return err
		}
	}
	// Include old untracked files in the temporary checkout index so files removed
	// on the other server are removed here too. The incoming index is restored below.
	// The caller verified this checkout against its handoff baseline before importing.
	ignored, err := moveGit(ctx, path, nil, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	incoming, err := moveGit(ctx, path, nil, "ls-tree", "-r", "--name-only", "-z", s.Worktree)
	if err != nil {
		return err
	}
	for _, old := range strings.Split(ignored, "\x00") {
		if old == "" {
			continue
		}
		for _, next := range strings.Split(incoming, "\x00") {
			if next != "" && (old == next || strings.HasPrefix(old, next+"/") || strings.HasPrefix(next, old+"/")) {
				return fmt.Errorf("Incoming code would overwrite an ignored file: %s", old)
			}
		}
	}
	if _, err := moveGit(ctx, path, nil, "add", "-A", "--", "."); err != nil {
		return err
	}
	if _, err := moveGit(ctx, path, nil, "read-tree", "--reset", "-u", s.Worktree); err != nil {
		return err
	}
	if _, err := moveGit(ctx, path, nil, "read-tree", s.Index); err != nil {
		return err
	}
	_, err = moveGit(ctx, path, nil, "update-ref", "HEAD", s.Head)
	return err
}

// A baseline records precisely what this machine last handed off. Returning work
// may replace it only if no one independently edited the inactive checkout.
func handoffBaselinePath(taskID, worktree string) string {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(worktree)))[:16]
	return filepath.Join(uploadsDir, "task-handoff-baselines", taskID+"-"+key+".json")
}

type handoffBaseline struct{ Head, IndexTree, WorktreeTree string }

func gitHandoffBaseline(ctx context.Context, worktree string, s models.TaskMoveSnapshot) (handoffBaseline, error) {
	b := handoffBaseline{Head: s.Head}
	var err error
	b.IndexTree, err = moveGit(ctx, worktree, nil, "rev-parse", s.Index+"^{tree}")
	if err != nil {
		return b, err
	}
	b.WorktreeTree, err = moveGit(ctx, worktree, nil, "rev-parse", s.Worktree+"^{tree}")
	return b, err
}
func saveHandoffBaseline(ctx context.Context, taskID, worktree string, snapshot models.TaskMoveSnapshot) error {
	path := handoffBaselinePath(taskID, worktree)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	baseline, err := gitHandoffBaseline(ctx, worktree, snapshot)
	if err != nil {
		return err
	}
	data, err := json.Marshal(baseline)
	if err != nil {
		return err
	}
	if err = os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
func verifyHandoffBaseline(ctx context.Context, taskID, worktree string) error {
	data, err := os.ReadFile(handoffBaselinePath(taskID, worktree))
	if err != nil {
		return fmt.Errorf("Cannot verify the original worktree before returning: %w", err)
	}
	var baseline handoffBaseline
	if err = json.Unmarshal(data, &baseline); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "ov-handoff-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	current := models.TaskMoveSnapshot{TransferID: generateSessionID()}
	if err = snapshotTaskGitWithBundle(ctx, worktree, dir, &current, false); err != nil {
		return err
	}
	actual, err := gitHandoffBaseline(ctx, worktree, current)
	if err != nil {
		return err
	}
	if baseline != actual {
		return fmt.Errorf("The destination worktree changed independently. Resolve or save those edits before switching servers; no files were overwritten")
	}
	return nil
}
