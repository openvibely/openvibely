package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/stretchr/testify/require"
)

func TestLiveWebSocketProjectChatSnapshots(t *testing.T) {
	tc, server := liveTestServer(t)
	task := tc.CreateTask("default").WithCategory(models.CategoryChat).Build()
	agent, err := tc.llmConfigRepo.GetDefault(context.Background())
	require.NoError(t, err)
	exec := tc.CreateExecution(task.ID, agent.ID).WithPromptSent("project chat turn").Build()
	question, err := tc.handler.chatInputRequests.create(task.ProjectID, exec.ID, []chatInputRequestQuestion{{
		ID: "continue", Question: "Continue?", Options: []chatInputRequestOption{{Label: "Yes", Description: "Continue"}, {Label: "No", Description: "Stop"}},
	}})
	require.NoError(t, err)
	client := dialLive(t, server.URL)
	cmd := liveCommand{Op: "task_snapshot", Chat: true, ProjectID: task.ProjectID, ExecID: exec.ID}
	for _, mode := range []string{"thread", "revision", "composer", "queue", "questions"} {
		cmd.ID, cmd.Mode = mode, mode
		client.send(t, cmd)
		data := client.next(t, mode, "done").Data.(map[string]any)
		switch mode {
		case "thread":
			require.Contains(t, data["html"], "project chat turn")
			require.NotContains(t, data["html"], `id="chat-form"`)
		case "revision":
			require.NotContains(t, data, "html")
			require.NotEmpty(t, data["state"].(map[string]any)["outputHash"])
		case "composer":
			require.Contains(t, data["html"], "chat-form-primary-action")
		case "questions":
			require.Contains(t, data["html"], question.ID)
		case "queue":
			require.Contains(t, data["html"], "pending-thread-inputs")
		}
	}
	cmd.ID, cmd.TaskID, cmd.Mode = "mixed", task.ID, "thread"
	client.send(t, cmd)
	require.Equal(t, "access blocked", client.next(t, cmd.ID, "error").Data)
}

func TestLiveWebSocketPageChatSnapshots(t *testing.T) {
	env := setupPluginPages(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	in := env.inA
	rec := env.do(t, http.MethodPost, "/api/plugin-pages/"+in.ID+"/chat?project_id="+in.ProjectID, "message=page-turn", map[string]string{"HX-Request": "true", "Content-Type": "application/x-www-form-urlencoded"})
	require.Equal(t, 200, rec.Code)
	turn := env.starts[0]
	cmd := liveCommand{Op: "task_snapshot", ProjectID: in.ProjectID, InstanceID: in.ID, TaskID: turn.TaskID, ExecID: turn.ExecID}
	for _, mode := range []string{"thread", "execution", "revision", "queue", "questions", "composer"} {
		cmd.Mode = mode
		snap, err := env.h.readTaskSnapshot(ctx, cmd)
		require.NoError(t, err, mode)
		switch mode {
		case "thread", "execution", "composer":
			require.Contains(t, snap.HTML, "/api/plugin-pages/"+in.ID+"/chat/stop", mode)
		case "revision":
			require.Empty(t, snap.HTML)
			require.NotEmpty(t, snap.State.Revision)
		}
	}
	cmd.Mode = "questions"
	cmd.ExecID = remoteid.ID("0123456789abcdef", "other-execution")
	_, err := env.h.readTaskSnapshot(ctx, cmd)
	require.ErrorIs(t, err, authz.ErrDenied)
	cmd.ExecID = "missing"
	_, err = env.h.readTaskSnapshot(ctx, cmd)
	require.ErrorIs(t, err, authz.ErrDenied)
	cmd.Mode = "thread"
	cmd.TaskID = "different-task"
	_, err = env.h.readTaskSnapshot(ctx, cmd)
	require.ErrorIs(t, err, authz.ErrDenied)
	cmd.InstanceID = ""
	cmd.TaskID = turn.TaskID
	_, err = env.h.readTaskSnapshot(ctx, cmd)
	require.ErrorIs(t, err, authz.ErrDenied)
}
