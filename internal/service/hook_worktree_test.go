package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/lifecycle"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestHookCheckoutReadOnlyAndTurnChanges(t *testing.T) {
	repo := createTestGitRepo(t)
	const taskID = "1234567890abcdef1234567890abcdef"
	path := TaskWorktreePath(repo, taskID) + "_followup_123"
	task := models.Task{ID: taskID, WorktreePath: path, WorktreeBranch: "task/abc", MergeTargetBranch: "main"}
	b := &hookBaseline{track: true}
	ctx := context.WithValue(context.Background(), hookBaselineKey{}, b)
	require.False(t, hookCheckout(ctx, repo, &task))
	runGitTest(t, repo, "worktree", "add", "-b", task.WorktreeBranch, path, "main")
	require.True(t, hookCheckout(ctx, repo, &task))
	CaptureHookBaseline(ctx, path, "first")
	require.False(t, b.changed(ctx))
	require.NoError(t, os.WriteFile(filepath.Join(path, "README.md"), []byte("updated\n"), 0644))
	require.True(t, b.changed(ctx))
	runGitTest(t, path, "commit", "-am", "edit")
	require.True(t, b.changed(ctx))
	CaptureHookBaseline(ctx, path, "second")
	require.False(t, b.changed(ctx))
	require.NoError(t, os.WriteFile(filepath.Join(path, "extra"), []byte("draft"), 0644))
	require.True(t, b.changed(ctx))
	CaptureHookBaseline(ctx, path, "third")
	require.False(t, b.changed(ctx))
	runGitTest(t, path, "add", "extra")
	runGitTest(t, path, "commit", "-m", "save existing draft")
	require.False(t, b.changed(ctx))
	rt := hookWorktreeTools(repo, task, &models.Agent{Tools: []string{"Read", "Glob", "Grep", "worktree_diff", "Write", "Bash"}})
	require.Len(t, rt.Definitions, 4)
	text, handled, _, err := rt.Executor(ctx, "read_file", []byte(`{"file_path":"README.md"}`))
	require.NoError(t, err)
	require.True(t, handled)
	require.Contains(t, text, "updated")
	diff, _, _, err := rt.Executor(ctx, "worktree_diff", nil)
	require.NoError(t, err)
	require.Contains(t, diff, "updated")
	require.NoError(t, os.Symlink(filepath.Join(repo, "README.md"), filepath.Join(path, "escape")))
	diff, _, _, err = rt.Executor(ctx, "worktree_diff", nil)
	require.NoError(t, err)
	require.NotContains(t, diff, "b/escape")
	for _, s := range []string{`{"file_path":"escape"}`, `{"file_path":"../README.md"}`} {
		_, _, _, err = rt.Executor(ctx, "read_file", []byte(s))
		require.Error(t, err)
	}
	_, handled, _, _ = rt.Executor(ctx, "write_file", nil)
	require.False(t, handled)
}

func TestHookPolicyConditions(t *testing.T) {
	for name, want := range map[string][]bool{"always": {true, true, true}, "success": {true, true, false}, "changed": {false, true, false}, "failure": {false, false, true}} {
		p, err := models.ParseHookPolicy(`{"condition":"`+name+`"}`, models.LifecycleAfterComplete)
		require.NoError(t, err)
		require.Equal(t, want, []bool{p.Matches(nil, false), p.Matches(nil, true), p.Matches(errors.New("failed"), true)})
	}
	_, err := models.ParseHookPolicy(`{"condition":"changed"}`, models.LifecycleBeforeRun)
	require.Error(t, err)
}

func TestHookWorktreePermissions(t *testing.T) {
	ctx := t.Context()
	env := teststores.New(t)
	repo := createTestGitRepo(t)
	a := &models.Agent{Name: "custom", Enabled: true, Tools: []string{"Read", "Write", "worktree_diff"}}
	require.NoError(t, env.Agents.Create(ctx, a))
	task := models.Task{Title: "source", ProjectID: "default", Category: models.CategoryActive, Status: models.StatusCompleted, Priority: 2, WorktreeBranch: "task/example"}
	require.NoError(t, env.Tasks.Create(ctx, &task))
	task.WorktreePath = TaskWorktreePath(repo, task.ID)
	require.NoError(t, env.Tasks.UpdateWorktreeInfo(ctx, task.ID, task.WorktreePath, task.WorktreeBranch))
	hook := models.AgentLifecycleHook{AgentID: a.ID, When: models.LifecycleAfterComplete, RunPolicyJSON: `{"working_directory":"worktree"}`}
	in := lifecycle.HookInput{TaskID: task.ID, ProjectID: task.ProjectID, WorkDir: repo}
	worker := WorkerService{taskRepo: env.Tasks, agentRepo: env.Agents}
	run := func() lifecycle.HookInput { return worker.customizeHookTools(ctx, hook, in) }
	hook.PermissionsJSON = `{"read_repository_files":true}`
	require.True(t, run().Skip)
	runGitTest(t, repo, "worktree", "add", "-b", task.WorktreeBranch, task.WorktreePath, "main")
	got := run()
	require.False(t, got.Skip)
	require.True(t, got.ReadOnlyCheckout)
	require.Equal(t, task.WorktreePath, got.WorkDir)
	require.True(t, got.Tools.HasDefinition("read_file"))
	require.False(t, got.Tools.HasDefinition("write_file"))
	hook.PermissionsJSON = `{"read_repository_files":false}`
	require.True(t, run().Skip)
}
