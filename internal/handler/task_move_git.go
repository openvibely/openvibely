package handler

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/repokey"
	"github.com/openvibely/openvibely/internal/service"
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
	ref := "refs/openvibely/transfers/" + s.TransferID
	if _, err = moveGit(ctx, dir, nil, "update-ref", ref, s.Worktree); err != nil {
		return err
	}
	defer moveGit(context.WithoutCancel(ctx), dir, nil, "update-ref", "-d", ref)
	// The published base comes from the destination clone; only local history
	// and the two snapshots need to cross the connection.
	args := []string{"bundle", "create", filepath.Join(temp, "code.bundle"), ref}
	remoteName, remoteErr := taskMoveRemote(ctx, dir, s.RepoURL)
	bases := []string{}
	if remoteErr == nil && remoteName != "" {
		// Every ref under this matching remote represents published history.
		// This also works when its symbolic HEAD has never been configured.
		refs, refErr := moveGit(ctx, dir, nil, "for-each-ref", "--format=%(objectname)", "refs/remotes/"+remoteName+"/")
		if refErr != nil {
			return refErr
		}
		seen := map[string]bool{}
		for _, sha := range strings.Fields(refs) {
			base, baseErr := moveGit(ctx, dir, nil, "merge-base", "HEAD", sha)
			if baseErr == nil && !seen[base] {
				seen[base] = true
				bases = append(bases, base)
				args = append(args, "^"+base)
			}
		}
		if len(bases) == 0 {
			return fmt.Errorf("Cannot find shared published history for matching Git remote %q; fetch that remote before switching servers", remoteName)
		}
	}
	if remoteErr != nil {
		return remoteErr
	}
	log.Printf("[task-handoff] stage=bundle-create task=%s transfer=%s head=%s remote=%s excluded_bases=%v full_history=%t", s.Task.ID, s.TransferID, s.Head, remoteName, bases, len(bases) == 0)
	if _, err = moveGit(ctx, dir, nil, args...); err != nil {
		return err
	}
	info, err := os.Stat(filepath.Join(temp, "code.bundle"))
	if err != nil {
		return err
	}
	log.Printf("[task-handoff] stage=bundle-size task=%s transfer=%s bytes=%d limit_bytes=%d exceeds_limit=%t", s.Task.ID, s.TransferID, info.Size(), taskMoveLimit, info.Size() > taskMoveLimit)
	if info.Size() > taskMoveLimit {
		return fmt.Errorf("Task code exceeds the 100 MB transfer limit; push large commits before switching servers")
	}
	return nil
}

func restoreTaskGit(ctx context.Context, repo, bundle, path, branch string, s models.TaskMoveSnapshot, existingBranch ...string) error {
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
		remoteName, remoteErr := taskMoveRemote(ctx, repo, s.RepoURL)
		if remoteErr != nil {
			return remoteErr
		}
		if remoteName == "" {
			return fmt.Errorf("Cannot fetch missing transfer commits: no Git remote matches the project repository")
		}
		if _, fetchErr := moveGit(ctx, repo, nil, "fetch", remoteName); fetchErr != nil {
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
		// Recheck ownership under the repository mutation lease.
		if err := verifyTaskCheckout(ctx, repo, path); err != nil {
			return err
		}
		got, err := moveGit(ctx, path, nil, "symbolic-ref", "--short", "HEAD")
		expected := branch
		if len(existingBranch) > 0 {
			expected = existingBranch[0]
		}
		if err != nil || got != expected {
			return fmt.Errorf("Transfer checkout already exists and belongs to another branch")
		}
		if got != branch {
			// Ownership was checked above; keep the incoming PR head branch.
			if _, err := moveGit(ctx, path, nil, "checkout", "-f", "-B", branch, s.Head); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	} else {
		if err := service.CreateTaskCheckout(ctx, repo, path, branch, s.Head); err != nil {
			return err
		}
	}
	// The incoming state is authoritative, including deletions. Reset tracked
	// files and remove destination-only files, just like a fresh checkout.
	if _, err := moveGit(ctx, path, nil, "reset", "--hard", s.Worktree); err != nil {
		return err
	}
	if _, err := moveGit(ctx, path, nil, "clean", "-ffdx"); err != nil {
		return err
	}
	if _, err := moveGit(ctx, path, nil, "read-tree", s.Index); err != nil {
		return err
	}
	_, err := moveGit(ctx, path, nil, "update-ref", "HEAD", s.Head)
	return err
}

// Check repository and worktree identity before destructive restoration.
func verifyTaskCheckout(ctx context.Context, repo, path string) error {
	canonical := func(dir string, args ...string) (string, error) {
		value, err := moveGit(ctx, dir, nil, args...)
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(value)
	}
	expected, err := canonical(repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	actual, err := canonical(path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	root, err := canonical(path, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	checkout, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if expected != actual || root != checkout {
		return fmt.Errorf("Transfer checkout belongs to another repository")
	}
	return nil
}

// Reuse only the task's standard initial/follow-up directories. A matching
// branch alone is not permission to overwrite an unrelated checkout.
func findTaskMoveCheckout(ctx context.Context, repo, taskID, branch string) (string, error) {
	worktrees, err := service.ListGitWorktreesContext(ctx, repo)
	if err != nil {
		return "", err
	}
	for _, worktree := range worktrees {
		if worktree.Branch != branch {
			continue
		}
		name := filepath.Base(worktree.Path)
		base := "task_" + taskID
		validName := name == base
		if suffix, ok := strings.CutPrefix(name, base+"_followup_"); ok && suffix != "" {
			validName = strings.Trim(suffix, "0123456789") == ""
		}
		parent, parentErr := filepath.EvalSymlinks(filepath.Dir(worktree.Path))
		expected, expectedErr := filepath.EvalSymlinks(filepath.Join(repo, ".worktrees"))
		if worktree.IsMain || !validName || parentErr != nil || expectedErr != nil || parent != expected {
			return "", fmt.Errorf("Transfer branch is checked out outside this task's worktrees")
		}
		return worktree.Path, nil
	}
	return "", nil
}

// taskMoveRemote matches repository identity rather than assuming a remote name.
func taskMoveRemote(ctx context.Context, dir, repoURL string) (string, error) {
	key := repokey.Normalize(repoURL)
	if strings.TrimSpace(repoURL) == "" {
		return "", nil
	}
	remotes, err := moveGit(ctx, dir, nil, "remote")
	if err != nil {
		return "", err
	}
	for _, name := range strings.Fields(remotes) {
		url, err := moveGit(ctx, dir, nil, "remote", "get-url", name)
		if err != nil {
			return "", err
		}
		if (key != "" && repokey.Normalize(url) == key) || url == repoURL {
			return name, nil
		}
	}
	return "", nil
}
