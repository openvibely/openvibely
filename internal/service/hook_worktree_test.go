package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/lifecycle"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestWorkerLifecycleHooksStayInTaskProjectAndOrganization(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.NoError(t, env.Fixtures.SeedOrganizationOwner(ctx, "other", models.BootstrapUserID))
	other := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "other"})
	sibling := &models.Project{Name: "Sibling"}
	require.NoError(t, env.Projects.Create(ctx, sibling))
	task := models.Task{Title: "Task", ProjectID: "default", Category: models.CategoryActive, Status: models.StatusRunning}
	require.NoError(t, env.Tasks.Create(ctx, &task))

	addHook := func(ctx context.Context, name, projectID string) string {
		t.Helper()
		agent := &models.Agent{Name: name, ProjectID: projectID, Enabled: true}
		if projectID != "" {
			agent.Scope = models.AgentScopeProject
		}
		require.NoError(t, env.Agents.Create(ctx, agent))
		hook := &models.AgentLifecycleHook{
			AgentID: agent.ID, When: models.LifecycleBeforeRun, SkillKey: "local_context",
			OutputContract: models.OutputContractContextBlock, Blocking: true, Enabled: true,
		}
		require.NoError(t, env.Lifecycle.CreateHook(ctx, hook))
		return hook.ID
	}
	orgHook := addHook(ctx, "Organization hook", "")
	projectHook := addHook(ctx, "Project hook", task.ProjectID)
	siblingHook := addHook(ctx, "Sibling hook", sibling.ID)
	foreignHook := addHook(other, "Foreign hook", "")

	worker := NewWorkerService(nil, 0, env.Projects)
	worker.SetLifecycleAgentRepo(env.Agents)
	worker.SetLifecycleRunner(lifecycle.NewRunner(env.Lifecycle, routeHookInvokerFunc(func(_ context.Context, _ models.AgentLifecycleHook, _ lifecycle.HookInput) (json.RawMessage, error) {
		return contextBlockPayload("local"), nil
	}), nil))
	result := worker.runLifecycleSlot(ctx, models.LifecycleBeforeRun, task, "run", nil, llmcontracts.ChatContext{})
	var hookIDs []string
	for _, output := range result.Outputs {
		hookIDs = append(hookIDs, output.HookID)
	}
	require.Contains(t, hookIDs, orgHook)
	require.Contains(t, hookIDs, projectHook)
	require.NotContains(t, hookIDs, siblingHook)
	require.NotContains(t, hookIDs, foreignHook)
}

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
	ctx := testOrgContext(t)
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

func TestPrepareLifecycleTurnTracksChangesOnFirstProjectHookSync(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	repo := createTestGitRepo(t)
	project := &models.Project{Name: "First sync", RepoPath: repo}
	require.NoError(t, env.Projects.Create(ctx, project))
	task := models.Task{ProjectID: project.ID, Title: "Edit", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &task))

	dir := filepath.Join(repo, ".openvibely", "agents", "validator")
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILLS.md"), []byte(`---
kind: openvibely.agent_skill
version: 1
agent:
  key: validator
  name: Validator
  enabled: true
  scope: project
  project_id: `+project.ID+`
lifecycle_hooks:
  after_complete:
    enabled: true
    skill: validate_change
    output_contract: activity_summary
    condition: changed
---
# Validate changes
`), 0644))
	syncer := NewAgentLibraryMaintenanceService(env.Tasks, nil, env.Agents)
	syncer.SetLifecycleRepo(env.Lifecycle)
	syncer.SetAgentsRootPath(t.TempDir())
	worker := NewWorkerService(nil, 0, env.Projects)
	worker.SetTaskRepo(env.Tasks)
	worker.SetAgentRootSyncService(syncer)
	worker.SetLifecycleAgentRepo(env.Agents)
	worker.SetLifecycleRepo(env.Lifecycle)
	worker.SetLifecycleRunner(lifecycle.NewRunner(env.Lifecycle, nil, nil))

	turn := worker.PrepareLifecycleTurn(ctx, task)
	CaptureHookBaseline(turn.Ctx, repo, "first")
	baseline := turn.Ctx.Value(hookBaselineKey{}).(*hookBaseline)
	require.False(t, baseline.changed(ctx))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("first edit\n"), 0644))
	require.True(t, baseline.changed(ctx))
}
