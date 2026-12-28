package handler

import (
	"context"
	"net/url"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func (c *liveTestClient) ui(t *testing.T, cmd liveCommand, code int) any {
	t.Helper()
	cmd.Op = "ui"
	c.send(t, cmd)
	result := c.next(t, cmd.ID, "ui_result").Data.(map[string]any)
	require.Equal(t, float64(code), result["status"], "%s: %v", cmd.Mode, result)
	return result["value"]
}

func TestLiveUICommands(t *testing.T) {
	tc, server := liveTestServer(t)
	task := createTask(t, tc.handler, "default", "Live task", func(tk *models.Task) { tk.Category = models.CategoryBacklog })
	tc.handler.SetLifecycleRepo(tc.stores.Lifecycle)
	agent := &models.Agent{Name: "Lifecycle", SystemPrompt: "test"}
	require.NoError(t, tc.stores.Agents.Create(targetOwnerContext(t), agent))
	execution := &models.LifecycleExecution{TaskID: task.ID, AgentID: agent.ID, When: models.LifecycleAfterComplete, SkillKey: "summary", Status: models.LifecycleExecCompleted}
	require.NoError(t, tc.stores.Lifecycle.CreateExecution(targetOwnerContext(t), execution))
	tc.handler.systemReady = true
	client := dialLive(t, server.URL)
	cmd := liveCommand{ID: "ui-1", Mode: "property", ProjectID: task.ProjectID, TaskID: task.ID, Fields: url.Values{"field": {"priority"}, "value": {"4"}}}
	client.ui(t, cmd, 200)
	cmd.Fields.Set("value", "1")
	client.ui(t, cmd, 400)
	cmd.ID = "ui-2"
	cmd.Fields.Set("value", "9")
	client.ui(t, cmd, 400)
	cmd.ID = "ui-3"
	cmd.ProjectID = "another"
	cmd.Fields.Set("value", "1")
	client.ui(t, cmd, 404)
	saved, err := tc.handler.taskRepo.GetByID(targetOwnerContext(t), task.ID)
	require.NoError(t, err)
	require.EqualValues(t, 4, saved.Priority)
	cmd.ProjectID = task.ProjectID
	cmd.ID = "ui-4"
	cmd.Mode = "presence"
	cmd.Fields = url.Values{"task_id": {task.ID}}
	require.Contains(t, client.ui(t, cmd, 200).(map[string]any)["titles"], task.ID)
	cmd.ID = "ui-5"
	cmd.Mode = "summary"
	require.NotNil(t, client.ui(t, cmd, 200))
	cmd.ID = "ui-6"
	cmd.Mode = "lifecycle"
	cmd.Fields = url.Values{"limit": {"2"}}
	require.NotNil(t, client.ui(t, cmd, 200))
	client.ui(t, liveCommand{ID: "ui-7", Mode: "update_status"}, 204)
	client.ui(t, liveCommand{ID: "ui-8", Mode: "servers"}, 200)
	client.ui(t, liveCommand{ID: "ui-9", Mode: "/tasks/delete"}, 400)
	require.Equal(t, true, client.ui(t, liveCommand{ID: "ui-10", Mode: "health"}, 200).(map[string]any)["ready"])
	cmd.ID = "ui-11"
	cmd.Mode = "lifecycle_execution"
	cmd.ExecID = execution.ID
	require.Equal(t, execution.ID, client.ui(t, cmd, 200).(map[string]any)["id"])
}

func TestLiveUIGitTargets(t *testing.T) {
	tc, server := liveTestServer(t)
	h := tc.handler
	project := &models.Project{Name: "Fork", RepoPath: createHandlerTestGitRepo(t), RepoURL: "https://github.com/contributor/fork"}
	require.NoError(t, h.projectSvc.Create(targetOwnerContext(t), project))
	h.SetGitHubService(&changesGitHubProvider{fakeGitHubService: &fakeGitHubService{resolveRepoFn: func(_ context.Context, raw, path string) (*service.GitHubRepoRef, error) {
		ref, err := service.ParseGitHubRepoURL(raw)
		return &ref, err
	}}})
	client := dialLive(t, server.URL)
	cmd := liveCommand{ID: "ui-1", Mode: "git_targets", ProjectID: project.ID}
	first := client.ui(t, cmd, 200).(map[string]any)
	require.Equal(t, project.RepoURL, first["project_default"])
	require.NotContains(t, first, "preferences")
	repos := first["repositories"].([]any)
	require.Len(t, repos, 2)
	require.Equal(t, "maintainer/original", repos[0].(map[string]any)["name"])
	require.Equal(t, "trunk", repos[0].(map[string]any)["default_branch"])
	require.Equal(t, "main", repos[1].(map[string]any)["default_branch"])

	project.AutoPRTargetURL = "https://github.com/maintainer/original"
	require.NoError(t, h.projectRepo.UpdateSettings(targetOwnerContext(t), project))
	cmd.ID = "ui-2"
	require.Equal(t, project.AutoPRTargetURL, client.ui(t, cmd, 200).(map[string]any)["project_default"])
	cmd.ID, cmd.ProjectID = "ui-3", "missing-project"
	client.ui(t, cmd, 404)
}

func TestLiveUIGitProperties(t *testing.T) {
	tc, server := liveTestServer(t)
	task := createTask(t, tc.handler, "default", "Inspector Git", func(tk *models.Task) { tk.Category = models.CategoryBacklog })
	client := dialLive(t, server.URL)
	save := func(id, field, value string, status int) {
		t.Helper()
		client.ui(t, liveCommand{ID: id, Mode: "property", ProjectID: task.ProjectID, TaskID: task.ID, Fields: url.Values{"field": {field}, "value": {value}}}, status)
	}
	save("ui-1", "git_auto_action", "create_pr", 200)
	save("ui-2", "git_auto_trigger", "goal_achieved", 200)
	save("ui-3", "merge_target_branch", "release", 200)
	save("ui-4", "git_auto_action", "invalid", 400)
	save("ui-5", "auto_pr_target", "project", 200)
	saved, err := tc.handler.taskRepo.GetByID(targetOwnerContext(t), task.ID)
	require.NoError(t, err)
	require.Equal(t, "create_pr", saved.GitAutoAction)
	require.Equal(t, "goal_achieved", saved.GitAutoTrigger)
	require.Equal(t, "release", saved.MergeTargetBranch)
	require.Equal(t, "project", saved.AutoPRTarget())
}

func TestLiveUIRunCancel(t *testing.T) {
	tc, server := liveTestServer(t)
	model := createAgent(t, tc.handler.llmConfigRepo)
	task := createTask(t, tc.handler, "default", "Run task", func(tk *models.Task) { tk.Category = models.CategoryBacklog; tk.AgentID = &model.ID })
	client := dialLive(t, server.URL)
	cmd := liveCommand{ID: "ui-1", Mode: "run", ProjectID: task.ProjectID, TaskID: task.ID}
	client.ui(t, cmd, 204)
	cmd.ID = "ui-2"
	cmd.Mode = "cancel"
	client.ui(t, cmd, 204)
	saved, err := tc.handler.taskRepo.GetByID(targetOwnerContext(t), task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCancelled, saved.Status)
}

func TestLiveGitActionPreferences(t *testing.T) {
	tc, server := liveTestServer(t)
	h := tc.handler
	project := &models.Project{Name: "Git", RepoPath: createHandlerTestGitRepo(t)}
	require.NoError(t, h.projectSvc.Create(targetOwnerContext(t), project))
	task := createTask(t, h, project.ID, "One")
	reader, writer := dialLive(t, server.URL), dialLive(t, server.URL)
	reader.send(t, liveCommand{Op: "live", ID: "watch", TaskState: true, ProjectID: project.ID, TaskID: task.ID})
	reader.next(t, "watch", "subscribed")
	cmd := liveCommand{ID: "ui-1", TaskID: task.ID, ProjectID: project.ID, Mode: "git_settings"}
	require.Equal(t, "merge", writer.ui(t, cmd, 200).(map[string]any)["preferences"].(map[string]any)["method"])
	cmd.Mode = "git_save"
	cmd.Fields = url.Values{"preferences": {`{"mode":"local","method":"squash","local_branch":"main","picker_id":"abcd1234abcd1234abcd1234abcd1234"}`}}
	cmd.ID = "ui-2"
	cmd.ProjectID = "wrong"
	writer.ui(t, cmd, 404)
	cmd.ID = "ui-3"
	cmd.ProjectID = project.ID
	writer.ui(t, cmd, 204)
	event := reader.next(t, "watch", "git_action_changed").Data.(map[string]any)
	require.Equal(t, task.ID, event["task_id"])
	require.Equal(t, "abcd1234abcd1234abcd1234abcd1234", event["picker_id"])
	prefs := event["preferences"].(map[string]any)
	require.Equal(t, "squash", prefs["method"])
	require.Equal(t, "main", prefs["local_branch"])
	cmd.ID = "ui-1"
	cmd.Mode = "git_settings"
	cmd.Fields = nil
	require.Equal(t, "squash", reader.ui(t, cmd, 200).(map[string]any)["preferences"].(map[string]any)["method"])
	cmd.ID = "ui-2"
	cmd.Mode = "git_local"
	cmd.Fields = url.Values{"target": {"main"}}
	require.Equal(t, "main", reader.ui(t, cmd, 200).(map[string]any)["target"])
	cmd.ID = "ui-3"
	cmd.Mode = "git_branches"
	cmd.Fields = url.Values{"page": {"10001"}}
	reader.ui(t, cmd, 400)
}
