package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/pkg/gitidentity"
)

// LocalChangesBranches returns local heads for both task actions and project sync.
func LocalChangesBranches(ctx context.Context, path string) ([]string, error) {
	output, err := exec.CommandContext(ctx, "git", "-C", path, "for-each-ref", "--format=%(refname:strip=2)", "refs/heads/").Output()
	if err != nil {
		return nil, fmt.Errorf("listing local branches: %w", err)
	}
	branches := []string{}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if line != "" {
			branches = append(branches, line)
		}
	}
	return branches, nil
}

type RepositorySyncOptions struct {
	Settings models.RepositorySync `json:"settings"`
	Remotes  []string              `json:"remotes" remote:"raw"`
	Branches []string              `json:"branches" remote:"raw"`
	LastSync int64                 `json:"last_sync"`
	Warning  string                `json:"warning,omitempty"`
}

func syncableBranch(branch string) bool {
	return branch != "" && !strings.HasPrefix(branch, "-") && !strings.HasPrefix(branch, "task/") && branch != "HEAD"
}

// Only offer existing local branches. Remote refs are checked by an explicit
// fetch when syncing, so opening settings works without network access.
func repositoryOptions(ctx context.Context, p *models.Project) (RepositorySyncOptions, error) {
	var o RepositorySyncOptions
	if p.RepoPath == "" || !IsGitRepoContext(ctx, p.RepoPath) {
		return o, errors.New("A Git checkout is required for repository sync.")
	}
	// Never let a project rooted in a subdirectory reset its parent repository.
	prefix, err := exec.CommandContext(ctx, "git", "-C", p.RepoPath, "rev-parse", "--show-prefix").Output()
	if err != nil || strings.TrimSuffix(string(prefix), "\n") != "" {
		return o, errors.New("Project path must be the Git checkout root.")
	}
	remotes, err := repositoryRemotes(ctx, p.RepoPath, func(ctx context.Context, dir string, _ []string, args ...string) ([]byte, error) {
		cmd := gitidentity.Command(ctx, args...)
		cmd.Dir = dir
		return cmd.Output()
	})
	if err != nil {
		return o, errors.New("Could not list Git remotes. Check the project's remote configuration.")
	}
	branches, err := LocalChangesBranches(ctx, p.RepoPath)
	if err != nil {
		return o, errors.New("Could not list local branches.")
	}
	o.Branches = slices.DeleteFunc(branches, func(b string) bool { return !syncableBranch(b) })
	if len(o.Branches) == 0 {
		return o, errors.New("Create a local branch before configuring sync.")
	}
	o.Remotes = remotes
	o.Settings = p.RepositorySync
	if o.Settings.Trigger == "" {
		branch := GetDefaultBranchContext(ctx, p.RepoPath)
		if !slices.Contains(o.Branches, branch) {
			branch = GetCurrentBranch(p.RepoPath)
			if !slices.Contains(o.Branches, branch) {
				branch = o.Branches[0]
			}
		}
		o.Settings = models.RepositorySync{Mode: models.SyncFastForward, Remote: remotes[0], Branch: branch, Trigger: models.SyncManual}
	}
	return o, nil
}

func ValidateRepositorySync(ctx context.Context, p *models.Project, s models.RepositorySync) error {
	if (s.Mode != models.SyncFastForward && s.Mode != models.SyncMirror) || (s.Trigger != models.SyncManual && s.Trigger != models.SyncBeforeTask) {
		return errors.New("Invalid repository sync mode or trigger.")
	}
	o, err := repositoryOptions(ctx, p)
	if err != nil {
		return err
	}
	if !slices.Contains(o.Remotes, s.Remote) || strings.HasPrefix(s.Remote, "-") || strings.ContainsAny(s.Remote, ":/\\") || s.Remote == "." || !slices.Contains(o.Branches, s.Branch) {
		return errors.New("Select a configured remote and an existing local branch outside task/.")
	}
	return nil
}

type syncRecord struct {
	Fingerprint, Remote, Branch string
	At                          int64
}

func (ws *WorktreeService) RepositorySyncOptions(ctx context.Context, p *models.Project) (RepositorySyncOptions, error) {
	o, err := repositoryOptions(ctx, p)
	if err != nil {
		// A removed remote must not strand the project in automatic mode.
		if p.RepositorySync.Trigger == models.SyncBeforeTask {
			return RepositorySyncOptions{Settings: p.RepositorySync, Warning: err.Error()}, nil
		}
		return o, err
	}
	if ws.settingsRepo != nil {
		raw, _ := ws.settingsRepo.Get(ctx, "repository_sync.last."+p.ID)
		var r syncRecord
		if json.Unmarshal([]byte(raw), &r) == nil && r.Fingerprint == p.RepositorySyncFingerprint() && r.Remote == o.Settings.Remote && r.Branch == o.Settings.Branch {
			o.LastSync = r.At
		}
	}
	return o, nil
}

// SyncRepository executes the displayed selection without saving form edits.
func (ws *WorktreeService) SyncRepository(ctx context.Context, p *models.Project, s models.RepositorySync) (int64, error) {
	var at int64
	if p.RepoPath == "" {
		return 0, errors.New("No project repository configured.")
	}
	err := ws.WithRepositoryMutation(p.RepoPath, func() error {
		var err error
		at, err = ws.syncRepositoryLocked(ctx, p, s)
		return err
	})
	return at, err
}

func (ws *WorktreeService) syncRepositoryLocked(ctx context.Context, p *models.Project, s models.RepositorySync) (int64, error) {
	// A managed checkout can be swapped at the same path while we wait.
	// Hold the clone lock from the identity check through the Git update.
	if ws.syncCredentials != nil {
		unlock, err := ws.syncCredentials.lockProjectClone(ctx, p.ID)
		if err != nil {
			return 0, err
		}
		defer unlock()
	}
	if ws.projectRepo != nil {
		current, err := ws.projectRepo.GetByID(ctx, p.ID)
		if err != nil {
			return 0, err
		}
		if current == nil || current.RepositorySyncFingerprint() != p.RepositorySyncFingerprint() {
			return 0, errors.New("Repository changed. Reopen Project Settings.")
		}
	}
	if err := ValidateRepositorySync(ctx, p, s); err != nil {
		return 0, err
	}
	dir := p.RepoPath
	ref := "refs/heads/" + s.Branch
	tracking := "refs/remotes/" + s.Remote + "/" + s.Branch
	fetchRemote := s.Remote
	// Explicit refmap prevents local fetch configuration from updating additional refs.
	if ws.syncCredentials != nil {
		selected, err := ws.syncCredentials.projectCredential(ctx, p.ID)
		if err != nil {
			return 0, err
		}
		if n := selectedGitHub(selected); n != nil && p.RepoURL == "" {
			// A token authenticates HTTPS, even if the local checkout uses SSH.
			remote, err := ws.syncCredentials.localGitHubRemote(ctx, dir, s.Remote)
			if err != nil {
				return 0, err
			}
			if err := n.configure(remote); err != nil {
				return 0, err
			}
			fetchRemote = remote.CloneURL
		}
		if selectedGitHub(selected) != nil || !gitidentity.Configured(ctx) {
			ctx = ws.syncCredentials.GitContext(selected)
		}
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	if creds := ws.syncCredentials; creds != nil && !gitidentity.Configured(fetchCtx) {
		env = append(env, creds.gitAuthEnvForRemote(fetchCtx, dir, s.Remote)...)
	}
	if _, err := defaultRunGit(fetchCtx, dir, env, "fetch", "--no-tags", "--no-prune", "--no-recurse-submodules", "--no-write-fetch-head", "--refmap=", "--", fetchRemote, "+"+ref+":"+tracking); err != nil {
		if fetchCtx.Err() != nil {
			return 0, fetchCtx.Err()
		}
		// Fetch diagnostics may include credential-bearing URLs.
		return 0, fmt.Errorf("Could not fetch %s/%s. Check the remote branch and Git credentials.", s.Remote, s.Branch)
	}
	if err := applyRepositorySync(ctx, dir, ref, tracking, s); err != nil {
		return 0, err
	}
	at := time.Now().Unix()
	if ws.settingsRepo != nil {
		data, _ := json.Marshal(syncRecord{Fingerprint: p.RepositorySyncFingerprint(), Remote: s.Remote, Branch: s.Branch, At: at})
		if err := ws.settingsRepo.Set(ctx, "repository_sync.last."+p.ID, string(data)); err != nil {
			applog.Infof("[worktree] repository synced but could not save timestamp for project %s: %v", p.ID, err)
		}
	}
	return at, nil
}

func applyRepositorySync(ctx context.Context, dir, ref, tracking string, s models.RepositorySync) error {
	git := func(args ...string) (string, error) {
		cmd := gitidentity.Command(ctx, args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		return strings.TrimSuffix(string(out), "\n"), err
	}
	old, err := git("rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return errors.New("Local branch no longer exists.")
	}
	tip, err := git("rev-parse", "--verify", tracking+"^{commit}")
	if err != nil {
		return errors.New("Cannot resolve the fetched branch.")
	}
	if s.Mode == models.SyncFastForward {
		if _, err := git("merge-base", "--is-ancestor", old, tip); err != nil {
			return errors.New("Local commits are ahead of or diverged from the remote. Fast-forward stopped.")
		}
	}
	trees, err := ListGitWorktreesContext(ctx, dir)
	if err != nil {
		return errors.New("Cannot verify Git worktrees.")
	}
	// An in-progress rebase can temporarily detach HEAD. Never move its branch.
	gitDir, err := git("rev-parse", "--absolute-git-dir")
	if err != nil {
		return errors.New("Cannot check repository state.")
	}
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sequencer", "BISECT_LOG"} {
		if _, err := os.Stat(filepath.Join(gitDir, name)); !os.IsNotExist(err) {
			return errors.New("Finish the current Git operation before syncing.")
		}
	}
	checkedOut := false
	for _, tree := range trees {
		if tree.Branch == s.Branch {
			if !tree.IsMain {
				return errors.New("Branch is checked out in another worktree.")
			}
			checkedOut = true
		}
	}
	if !slices.ContainsFunc(trees, func(tree WorktreeInfo) bool { return tree.IsMain }) {
		return errors.New("Cannot identify the project checkout.")
	}
	if !checkedOut {
		// Leave the current checkout alone. Compare the previous tip atomically.
		if _, err := git("update-ref", "--no-deref", ref, tip, old); err != nil {
			return errors.New("Local branch changed during sync. Retry.")
		}
		return nil
	}
	head, err := git("symbolic-ref", "--quiet", "HEAD")
	if err != nil || head != ref {
		return errors.New("Checkout changed during sync. Retry.")
	}
	if paths, err := git("ls-files", "--", ".worktrees"); err != nil || paths != "" {
		return errors.New("Cannot reset tracked task worktrees.")
	}
	if paths, err := git("ls-tree", tip, "--", ".worktrees"); err != nil || paths != "" {
		return errors.New("Cannot safely update the task worktree directory.")
	}
	if s.Mode == models.SyncMirror {
		if _, err := git("reset", "--hard", "--no-recurse-submodules", tip); err != nil {
			return errors.New("Could not reset the local branch. Check the checkout.")
		}
	} else {
		if status, err := git("status", "--porcelain", "--untracked-files=no"); err != nil || status != "" {
			return errors.New("Commit or stash tracked changes before syncing.")
		}
		if _, err := git("merge", "--ff-only", "--no-squash", "--no-autostash", "--no-overwrite-ignore", tip); err != nil {
			return errors.New("Fast-forward failed. Check the checkout for conflicting files.")
		}
	}
	return nil
}
