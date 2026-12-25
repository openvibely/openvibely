package handler

import (
	"net/http"
	"testing"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/stretchr/testify/require"
)

func TestLiveWebSocketProjectChatSnapshots(t *testing.T) {
	tc, server := liveTestServer(t)
	task := tc.CreateTask("default").WithCategory(models.CategoryChat).Build()
	agent, err := tc.llmConfigRepo.GetDefault(targetOwnerContext(t))
	require.NoError(t, err)
	exec := tc.CreateExecution(task.ID, agent.ID).WithPromptSent("project chat turn").WithStatus(models.ExecRunning).Build()
	question, err := tc.handler.chatInputRequests.create(task.ProjectID, exec.ID, []chatInputRequestQuestion{{
		ID: "continue", Question: "Continue?", Options: []chatInputRequestOption{{Label: "Yes", Description: "Continue"}, {Label: "No", Description: "Stop"}},
	}})
	require.NoError(t, err)
	client := dialLive(t, server.URL)
	cmd := liveCommand{Op: "task_snapshot", Chat: true, ProjectID: task.ProjectID, ExecID: exec.ID}
	for _, mode := range []string{"thread", "execution", "revision", "composer", "queue", "questions"} {
		cmd.ID, cmd.Mode = mode, mode
		client.send(t, cmd)
		data := client.next(t, mode, "done").Data.(map[string]any)
		switch mode {
		case "thread":
			require.Contains(t, data["html"], "project chat turn")
			require.Contains(t, data["html"], `id="chat-form-primary-action"`)
			require.Contains(t, data["html"], `data-active-turn-id="`+exec.ID+`"`)
			require.Contains(t, data["html"], `hx-swap-oob="outerHTML"`)
			require.NotContains(t, data["html"], `id="chat-form"`)
		case "execution":
			require.Contains(t, data["html"], `data-active-turn-id="`+exec.ID+`"`)
			require.NotContains(t, data["html"], "project chat turn")
			require.NotEmpty(t, data["state"].(map[string]any)["revision"])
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

func TestLiveWebSocketTaskQuestions(t *testing.T) {
	tc, server := liveTestServer(t)
	task := tc.CreateTask("default").Build()
	other := tc.CreateTask("default").WithTitle("Other").Build()
	agent, err := tc.llmConfigRepo.GetDefault(targetOwnerContext(t))
	require.NoError(t, err)
	exec := tc.CreateExecution(task.ID, agent.ID).Build()
	question, err := tc.handler.chatInputRequests.create(task.ProjectID, exec.ID, []chatInputRequestQuestion{{
		ID: "continue", Question: "Continue?", Options: []chatInputRequestOption{{Label: "Yes", Description: "Continue"}, {Label: "No", Description: "Stop"}},
	}})
	require.NoError(t, err)
	require.NoError(t, tc.handler.persistChatInputRequest(targetOwnerContext(t), question))
	client := dialLive(t, server.URL)
	cmd := liveCommand{Op: "task_snapshot", ID: "allowed", Mode: "questions", ProjectID: task.ProjectID, TaskID: task.ID, ExecID: exec.ID}
	client.send(t, cmd)
	require.Contains(t, client.next(t, cmd.ID, "done").Data.(map[string]any)["html"], question.ID)
	require.NoError(t, tc.handler.persistChatInputRequestResolution(targetOwnerContext(t), question.ID, task.ProjectID, nil))
	cmd.ID = "resolved"
	client.send(t, cmd)
	require.Empty(t, client.next(t, cmd.ID, "done").Data.(map[string]any)["html"])
	cmd.ID, cmd.TaskID = "other", other.ID
	client.send(t, cmd)
	require.Equal(t, "access blocked", client.next(t, cmd.ID, "error").Data)
}

func TestLiveJSONEventUpdates(t *testing.T) {
	tc, s := liveTestServer(t)
	c := dialLive(t, s.URL)
	agent, err := tc.llmConfigRepo.GetDefault(targetOwnerContext(t))
	require.NoError(t, err)
	task := tc.CreateTask("default").WithCategory(models.CategoryCompleted).Build()
	c.send(t, liveCommand{ID: "view", Op: "live", ProjectID: "default", PromptTaskIDs: []string{task.ID}, TaskState: true, ChatWindow: 5})
	c.next(t, "view", "subscribed")
	run := tc.CreateExecution(task.ID, agent.ID).WithPromptSent("task prompt").WithStatus(models.ExecRunning).Build()
	tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskThreadExecutionStarted, ProjectID: "default", TaskID: task.ID, ExecID: run.ID})
	ref := c.next(t, "view", string(events.TaskThreadExecutionStarted)).PromptReference
	require.NotNil(t, ref)
	require.Equal(t, run.ID, ref.ID)
	chat := tc.CreateTask("default").WithTitle("Chat prompts").WithCategory(models.CategoryChat).Build()
	turn := tc.CreateExecution(chat.ID, agent.ID).WithPromptSent("chat prompt").WithStatus(models.ExecCompleted).Build()
	ev := events.ChatEvent{Type: events.ChatNewMessage, ProjectID: "default", TaskID: chat.ID, ExecID: turn.ID}
	tc.handler.chatBroadcaster.Publish(ev)
	require.Nil(t, c.next(t, "view", string(ev.Type)).PromptReference, "uncached Chat")
	c.send(t, liveCommand{ID: "view", Op: "set_prompt_tasks", PromptTaskIDs: []string{""}})
	c.send(t, liveCommand{ID: "barrier", Op: "live", ProjectID: "default"})
	c.next(t, "barrier", "subscribed")
	c.send(t, liveCommand{ID: "barrier", Op: "unsubscribe"})
	tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskThreadExecutionStarted, ProjectID: "default", TaskID: task.ID, ExecID: run.ID})
	require.Nil(t, c.next(t, "view", string(events.TaskThreadExecutionStarted)).PromptReference, "evicted task")
	tc.handler.chatBroadcaster.Publish(ev)
	ref = c.next(t, "view", string(ev.Type)).PromptReference
	require.NotNil(t, ref)
	require.Equal(t, turn.ID, ref.ID)
	ev.Type = events.ChatResponseDone
	tc.handler.chatBroadcaster.Publish(ev)
	frame := c.next(t, "view", string(ev.Type))
	require.Equal(t, 5, frame.ChatWindow)
	require.NotNil(t, frame.ChatState)
	require.NotEmpty(t, frame.ChatState.Revision)
	require.Len(t, frame.ChatState.Pairs, 1)
	// Wait for a subsequent subscription to confirm the command was processed
	// before publishing the next completion on the original subscription.
	for _, limit := range []int{0, 10} {
		c.send(t, liveCommand{ID: "view", Op: "set_chat_window", ChatWindow: limit})
		c.send(t, liveCommand{ID: "barrier", Op: "live", ProjectID: "default"})
		c.next(t, "barrier", "subscribed")
		c.send(t, liveCommand{ID: "barrier", Op: "unsubscribe"})
		tc.handler.chatBroadcaster.Publish(ev)
		frame = c.next(t, "view", string(ev.Type))
		require.Equal(t, limit, frame.ChatWindow)
		require.Equal(t, limit > 0, frame.ChatState != nil)
	}
	ev.IsTaskFollowup = true
	tc.handler.chatBroadcaster.Publish(ev)
	require.Nil(t, c.next(t, "view", string(ev.Type)).ChatState)
}
