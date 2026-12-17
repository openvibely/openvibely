package handler

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/taskmention"
	"github.com/stretchr/testify/require"
)

func TestTaskMentionScopeAndDelivery(t *testing.T) {
	h, e, agents := setupTestHandler(t)
	agent := createAgent(t, agents)
	project := createProject(t, h, "Mentions")
	target := createTask(t, h, project.ID, "Tab expansion")
	foreign := createTask(t, h, createProject(t, h, "Separate").ID, "Private task")
	ctx := context.Background()
	for _, chat := range []bool{true, false} {
		name := "Running task"
		if chat {
			name = "Running chat"
		}
		task := createTask(t, h, project.ID, name, func(task *models.Task) {
			task.AgentID = &agent.ID
			task.Category = models.CategoryActive
			if chat {
				task.Category = models.CategoryChat
			}
			task.Status = models.StatusRunning
		})
		turn := createExec(t, h, task.ID, agent.ID, func(exec *models.Execution) { exec.Status = models.ExecRunning; exec.IsFollowup = !chat })
		routes := []string{"/tasks/" + task.ID + "/thread", "/tasks/" + task.ID + "/thread/steer"}
		if chat {
			routes = []string{"/chat/send?project_id=" + project.ID, "/chat/steer?project_id=" + project.ID}
		}
		for _, route := range routes {
			form := url.Values{"expected_turn_id": {turn.ID}, "agent_id": {agent.ID}}
			for _, bad := range []string{taskmention.Link("other", foreign.ID), taskmention.Link("hidden", task.ID+"missing"), "[bad](ov://task/../x)"} {
				form.Set("message", bad)
				rec := htmxPost(e, route, form)
				require.Equal(t, http.StatusBadRequest, rec.Code, route+rec.Body.String())
				require.NotContains(t, rec.Body.String(), foreign.Title)
			}
			form.Set("message", "Review "+taskmention.Link("stale", target.ID))
			rec := htmxPost(e, route, form)
			require.Equal(t, http.StatusOK, rec.Code, route+rec.Body.String())
			require.Contains(t, rec.Body.String(), `data-task-mention="`+target.ID+`">@Tab expansion</button>`)
			require.NotContains(t, rec.Body.String(), "stale")
		}
	}
	queued, err := h.threadInputRepo.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)
	require.NotEmpty(t, queued)
	stored := "Review " + taskmention.Link(target.Title, target.ID)
	require.Equal(t, stored, queued[0].Content)
	history := []models.Execution{{PromptSent: stored}}
	require.Equal(t, "Review [Task: Tab expansion, task_id="+target.ID+"]", historyForModel(history)[0].PromptSent)
	require.Equal(t, stored, history[0].PromptSent)
}

func TestTaskMentionReplayHistory(t *testing.T) {
	const link = "[Tab expansion](ov://task/t1)"
	history := []models.Execution{{PromptSent: "ordinary prompt", ReplayMessages: []models.ExecutionReplayMessage{
		{UserContent: "Review " + link, AssistantContent: link},
		{UserContent: "`" + link + "`"},
	}}}
	result := historyForModel(history)
	require.Equal(t, "Review [Task: Tab expansion, task_id=t1]", result[0].ReplayMessages[0].UserContent)
	require.Equal(t, link, result[0].ReplayMessages[0].AssistantContent)
	require.Equal(t, "`[Task: Tab expansion, task_id=t1]`", result[0].ReplayMessages[1].UserContent)
	require.Equal(t, "Review "+link, history[0].ReplayMessages[0].UserContent)
}
