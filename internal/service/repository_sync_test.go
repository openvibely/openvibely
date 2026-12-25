package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/pkg/gitidentity"
	"github.com/stretchr/testify/require"
)

func syncFixture(t *testing.T) (*WorktreeService, *models.Project, string) {
	t.Helper()
	db := teststores.New(t)
	remote := createTestGitRepo(t)
	p := &models.Project{Name: "CI", RepoPath: cloneTestGitRepo(t, remote)}
	require.NoError(t, db.Projects.Create(t.Context(), p))
	return NewWorktreeService(db.Tasks, db.Projects, db.Settings), p, remote
}

func TestRepositorySyncTimestampAfterRepositoryChange(t *testing.T) {
	ctx := t.Context()
	ws, p, _ := syncFixture(t)
	p.RepoURL = "https://github.com/example/a"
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

func TestRepositorySyncTaskStartup(t *testing.T) {
	ctx := t.Context()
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
	ctx := t.Context()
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
	ctx := t.Context()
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
	ctx := t.Context()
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
	ctx := t.Context()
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
