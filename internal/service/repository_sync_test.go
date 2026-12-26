package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/pkg/gitidentity"
	"github.com/stretchr/testify/require"
)

func syncFixture(t *testing.T) (*WorktreeService, *models.Project, string) {
	t.Helper()
	db := teststores.New(t)
	remote := createTestGitRepo(t)
	p := &models.Project{Name: "CI", RepoPath: cloneTestGitRepo(t, remote)}
	require.NoError(t, db.Projects.Create(testOrgContext(t), p))
	return NewWorktreeService(db.Tasks, db.Projects, db.Settings), p, remote
}

func TestRepositorySyncTimestampAfterRepositoryChange(t *testing.T) {
	ctx := testOrgContext(t)
	ws, p, _ := syncFixture(t)
	p.RepoURL = "https://github.com/example/a"
	require.NoError(t, ws.projectRepo.UpdateSettings(ctx, p))
	o, err := ws.RepositorySyncOptions(ctx, p)
	require.NoError(t, err)
	at, err := ws.SyncRepository(ctx, p, o.Settings)
	require.NoError(t, err)
	require.Positive(t, at)
	o, err = ws.RepositorySyncOptions(ctx, p)
	require.NoError(t, err)
	require.Equal(t, at, o.LastSync)

	// Managed checkouts reuse the same directory and origin/main.
	p.RepoURL = "https://github.com/example/b"
	o, err = ws.RepositorySyncOptions(ctx, p)
	require.NoError(t, err)
	require.Zero(t, o.LastSync)
}

type failingSyncTimestampStore struct {
	persistence.SettingsStore
	attemptedKey string
}

func (s *failingSyncTimestampStore) Set(_ context.Context, key, value string) error {
	s.attemptedKey = key
	return errors.New("timestamp write failed")
}

func TestRepositorySyncTimestampFailureAllowsTaskStartup(t *testing.T) {
	ctx := testOrgContext(t)
	ws, p, remote := syncFixture(t)
	settings := &failingSyncTimestampStore{SettingsStore: ws.settingsRepo}
	ws.settingsRepo = settings
	p.RepositorySync = models.RepositorySync{Mode: models.SyncFastForward, Remote: "origin", Branch: "main", Trigger: models.SyncBeforeTask}
	require.NoError(t, ws.projectRepo.UpdateSettings(ctx, p))
	writeAndCommitTestFile(t, remote, "change", "remote", "change")
	task := &models.Task{ProjectID: p.ID, Title: "sync", Status: models.StatusPending, Category: models.CategoryActive, Prompt: "sync", Priority: 1}
	require.NoError(t, ws.taskRepo.Create(ctx, task))

	dir, _, err := ws.SetupWorktree(ctx, task, p.RepoPath)
	require.Equal(t, "repository_sync.last."+p.ID, settings.attemptedKey)
	require.NoError(t, err)
	require.Equal(t, gitRevParseTest(t, remote, "HEAD"), gitRevParseTest(t, dir, "HEAD"))
}

func TestRepositorySyncTaskStartup(t *testing.T) {
	ctx := testOrgContext(t)
	ws, p, remote := syncFixture(t)
	dir := p.RepoPath
	runGitTest(t, dir, "remote", "add", "upstream", remote)
	o, err := ws.RepositorySyncOptions(ctx, p)
	require.NoError(t, err)
	require.Equal(t, models.RepositorySync{Mode: "ff", Remote: "origin", Branch: "main", Trigger: "manual"}, o.Settings)
	require.Equal(t, []string{"origin", "upstream"}, o.Remotes)
	old := gitRevParseTest(t, dir, "HEAD")
	writeAndCommitTestFile(t, remote, "change", "remote", "change")
	want := gitRevParseTest(t, remote, "HEAD")
	newTask := func(name string) *models.Task {
		task := &models.Task{ProjectID: p.ID, Title: name, Status: models.StatusPending, Category: models.CategoryActive, Prompt: "sync", Priority: 1}
		require.NoError(t, ws.taskRepo.Create(ctx, task))
		return task
	}
	first, _, err := ws.SetupWorktree(ctx, newTask("manual"), dir)
	require.NoError(t, err)
	require.Equal(t, old, gitRevParseTest(t, first, "HEAD"))
	p.RepositorySync = o.Settings
	p.RepositorySync.Remote = "upstream"
	p.RepositorySync.Trigger = models.SyncBeforeTask
	require.NoError(t, ws.projectRepo.UpdateSettings(ctx, p))
	task := newTask("automatic")
	second, _, err := ws.SetupWorktree(ctx, task, dir)
	require.NoError(t, err)
	require.Equal(t, want, gitRevParseTest(t, second, "HEAD"))
	require.Equal(t, want, gitRevParseTest(t, dir, "HEAD"))
	require.Equal(t, old, gitRevParseTest(t, first, "HEAD"))
	o, err = ws.RepositorySyncOptions(ctx, p)
	require.NoError(t, err)
	require.Positive(t, o.LastSync)
	require.Equal(t, []string{"main"}, o.Branches)
	runGitTest(t, dir, "remote", "remove", "upstream")
	failed := newTask("offline")
	failed.CreatedVia = models.TaskOriginWebhook
	_, _, err = ws.SetupWorktree(ctx, failed, dir)
	require.ErrorContains(t, err, "repository sync")
	require.NoDirExists(t, TaskWorktreePath(dir, failed.ID))
}

func TestRepositorySyncMirrorAndFastForward(t *testing.T) {
	ctx := testOrgContext(t)
	ws, p, remote := syncFixture(t)
	dir := p.RepoPath
	o, err := ws.RepositorySyncOptions(ctx, p)
	require.NoError(t, err)
	s := o.Settings
	writeAndCommitTestFile(t, remote, "new", "file", "remote")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("dirty"), 0644))
	_, err = ws.SyncRepository(ctx, p, s)
	require.ErrorContains(t, err, "stash")
	runGitTest(t, dir, "commit", "-am", "local")
	old := gitRevParseTest(t, dir, "HEAD")
	_, err = ws.SyncRepository(ctx, p, s)
	require.ErrorContains(t, err, "diverged")
	require.Equal(t, old, gitRevParseTest(t, dir, "HEAD"))
	s.Mode = models.SyncMirror
	_, err = ws.SyncRepository(ctx, p, s)
	require.NoError(t, err)
	require.Equal(t, gitRevParseTest(t, remote, "HEAD"), gitRevParseTest(t, dir, "HEAD"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("pending"), 0644))
	_, err = ws.SyncRepository(ctx, p, s)
	require.NoError(t, err)
	require.Empty(t, runGitTest(t, dir, "status", "--porcelain"))
}

func TestRepositorySyncGuardrails(t *testing.T) {
	ctx := testOrgContext(t)
	ws, p, remote := syncFixture(t)
	dir := p.RepoPath
	o, err := ws.RepositorySyncOptions(ctx, p)
	require.NoError(t, err)
	s := o.Settings
	s.Mode = "invalid"
	_, err = ws.SyncRepository(ctx, p, s)
	require.Error(t, err)
	s.Mode = models.SyncMirror
	s.Remote = "--upload-pack=anything"
	_, err = ws.SyncRepository(ctx, p, s)
	require.Error(t, err)
	s.Remote = "origin"
	s.Branch = "task/active"
	runGitTest(t, dir, "branch", s.Branch)
	_, err = ws.SyncRepository(ctx, p, s)
	require.Error(t, err)
	s.Branch = "main"
	runGitTest(t, dir, "switch", "-c", "feature")
	old := gitRevParseTest(t, dir, "HEAD")
	writeAndCommitTestFile(t, remote, "new", "file", "remote")
	other := filepath.Join(t.TempDir(), "other")
	runGitTest(t, dir, "worktree", "add", other, "main")
	_, err = ws.SyncRepository(ctx, p, s)
	require.ErrorContains(t, err, "another worktree")
	require.Equal(t, old, gitRevParseTest(t, other, "HEAD"))
	runGitTest(t, dir, "worktree", "remove", other)
	_, err = ws.SyncRepository(ctx, p, s)
	require.NoError(t, err)
	require.Equal(t, old, gitRevParseTest(t, dir, "HEAD"))
	require.Equal(t, gitRevParseTest(t, remote, "HEAD"), gitRevParseTest(t, dir, "main"))
}

func TestRepositorySyncConcurrentTasks(t *testing.T) {
	ctx := testOrgContext(t)
	ws, p, remote := syncFixture(t)
	p.RepositorySync = models.RepositorySync{Mode: "ff", Trigger: "before_task", Remote: "origin", Branch: "main"}
	require.NoError(t, ws.projectRepo.UpdateSettings(ctx, p))
	writeAndCommitTestFile(t, remote, "new", "remote", "change")
	want := gitRevParseTest(t, remote, "HEAD")
	type result struct {
		dir string
		err error
	}
	done := make(chan result, 2)
	for _, name := range []string{"a", "b"} {
		task := &models.Task{ProjectID: p.ID, Title: name, Status: models.StatusPending, Category: models.CategoryActive, Priority: 1, Prompt: "test"}
		require.NoError(t, ws.taskRepo.Create(ctx, task))
		go func() { dir, _, err := ws.SetupWorktree(ctx, task, p.RepoPath); done <- result{dir, err} }()
	}
	for range 2 {
		r := <-done
		require.NoError(t, r.err)
		require.Equal(t, want, gitRevParseTest(t, r.dir, "HEAD"))
	}
}

func TestRepositorySyncIdentity(t *testing.T) {
	ctx := testOrgContext(t)
	ws, p, remote := syncFixture(t)
	writeAndCommitTestFile(t, remote, "change", "remote", "change")
	o, err := ws.RepositorySyncOptions(ctx, p)
	require.NoError(t, err)
	rt, err := gitidentity.Prepare(t.TempDir())
	require.NoError(t, err)
	ctx = gitidentity.WithRuntime(ctx, rt)
	denied := gitidentity.WithResolver(ctx, func(context.Context) (gitidentity.Identity, error) {
		return gitidentity.Identity{}, errors.New("private credential error")
	})
	before := gitRevParseTest(t, p.RepoPath, "HEAD")
	_, err = ws.SyncRepository(denied, p, o.Settings)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private credential")
	require.Equal(t, before, gitRevParseTest(t, p.RepoPath, "HEAD"))
	ctx = gitidentity.WithResolver(ctx, func(context.Context) (gitidentity.Identity, error) {
		return gitidentity.Identity{Name: "User", Email: "user@example.org", Host: "github.com", Token: "fixture"}, nil
	})
	_, err = ws.SyncRepository(ctx, p, o.Settings)
	require.NoError(t, err)
	require.Equal(t, gitRevParseTest(t, remote, "HEAD"), gitRevParseTest(t, p.RepoPath, "HEAD"))
}

func TestRepositorySyncAndReplacementSerialize(t *testing.T) {
	ctx, cancel := context.WithTimeout(testOrgContext(t), 10*time.Second)
	defer cancel()
	ws, p, remote := syncFixture(t)
	root := t.TempDir()
	p.RepoPath = filepath.Join(root, p.ID)
	p.RepoURL = "https://github.com/example/old"
	require.NoError(t, exec.Command("git", "clone", remote, p.RepoPath).Run())
	require.NoError(t, ws.projectRepo.UpdateSettings(ctx, p))
	require.NoError(t, ws.settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT))
	require.NoError(t, ws.settingsRepo.Set(ctx, GitHubSettingPAT, "fixture"))
	gh := NewGitHubService(ws.settingsRepo, "", "", "", root)
	ws.SetSyncCredentials(gh)
	selection := models.RepositorySync{Mode: models.SyncMirror, Remote: "origin", Branch: "main", Trigger: models.SyncManual}
	const next = "https://github.com/example/new"
	// During fetch preparation a replacement must wait, even with a different URL.
	checked := false
	gh.runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		require.Equal(t, "remote", args[0])
		if !checked {
			checked = true
			waiting, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			defer stop()
			err := gh.RecloneProjectRepoAndSave(waiting, p.ID, p.RepoPath, next, func(string, string) error { return nil })
			require.ErrorIs(t, err, context.DeadlineExceeded)
		}
		return defaultRunGit(ctx, dir, env, args...)
	}
	_, err := ws.SyncRepository(ctx, p, selection)
	require.NoError(t, err)
	require.True(t, checked)

	gh.runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		require.Equal(t, "clone", args[0])
		return exec.CommandContext(ctx, "git", "clone", remote, args[2]).CombinedOutput()
	}
	readme := filepath.Join(p.RepoPath, "README.md")
	require.NoError(t, os.WriteFile(readme, []byte("old work"), 0644))
	saveErr := errors.New("save failed")
	err = gh.RecloneProjectRepoAndSave(ctx, p.ID, p.RepoPath, next, func(string, string) error { return saveErr })
	require.ErrorIs(t, err, saveErr)
	data, err := os.ReadFile(readme)
	require.NoError(t, err)
	require.Equal(t, "old work", string(data))

	// The new checkout is in place but its URL has not been persisted yet.
	done := make(chan error, 1)
	err = gh.RecloneProjectRepoAndSave(ctx, p.ID, p.RepoPath, next, func(path, url string) error {
		require.NoError(t, os.WriteFile(readme, []byte("new work"), 0644))
		go func() { _, err := ws.SyncRepository(ctx, p, selection); done <- err }()
		select {
		case err := <-done:
			t.Fatalf("sync ran during replacement: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		updated := *p
		updated.RepoPath, updated.RepoURL = path, url
		return ws.projectRepo.UpdateSettings(ctx, &updated)
	})
	require.NoError(t, err)
	select {
	case err := <-done:
		require.ErrorContains(t, err, "Repository changed")
	case <-ctx.Done():
		t.Fatal("sync did not resume")
	}
	data, err = os.ReadFile(readme)
	require.NoError(t, err)
	require.Equal(t, "new work", string(data))
}
