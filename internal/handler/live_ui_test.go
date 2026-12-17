package handler

import (
	"net/url"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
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
	require.NoError(t, tc.stores.Agents.Create(t.Context(), agent))
	execution := &models.LifecycleExecution{TaskID: task.ID, AgentID: agent.ID, When: models.LifecycleAfterComplete, SkillKey: "summary", Status: models.LifecycleExecCompleted}
	require.NoError(t, tc.stores.Lifecycle.CreateExecution(t.Context(), execution))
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
	saved, err := tc.handler.taskRepo.GetByID(t.Context(), task.ID)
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
	saved, err := tc.handler.taskRepo.GetByID(t.Context(), task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCancelled, saved.Status)
}
