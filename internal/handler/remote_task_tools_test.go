package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/taskmention"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestPeerTaskTools(t *testing.T) {
	newPeer := func() (*Handler, *echo.Echo, *httptest.Server) {
		stores := teststores.New(t).Stores
		hub := &remote.Hub{}
		wrapped := remote.Wrap(stores, &remote.Router{Hub: hub})
		env := wireTestHandler(t, wrapped, testHandlerOptions{})
		env.LLMSvc.SetTaskService(env.TaskSvc)
		env.WorkerSvc.SetRunAuthorization(stores.RunIdentities, stores.Organizations, stores.ProjectAccess, true)
		access := &authz.Authorizer{Store: stores.ProjectAccess}
		env.Handler.SetProjectAccessService(service.NewProjectAccessService(wrapped.ProjectAccess))
		env.Handler.SetRemote(hub, &remote.Executor{Stores: stores, Projects: authz.NewProjectStore(stores.Projects, access), Authorizer: access})
		srv, _ := serveTestOV(t, "secret", env.Echo)
		t.Cleanup(hub.Shutdown)
		return env.Handler, env.Echo, srv
	}
	h, e, home := newPeer()
	owner, other, srv := newPeer()
	local := createProject(t, h, "Local copy")
	peer := createProject(t, owner, "Remote copy")
	const repo = "https://github.com/acme/peer-tools.git"
	setRepoURL(t, h, local.ID, repo)
	setRepoURL(t, owner, peer.ID, repo)
	here := createTask(t, h, local.ID, "Local task")
	there := createTask(t, owner, peer.ID, "Remote task")
	unrelated := createTask(t, owner, createProject(t, owner, "Other").ID, "unrelated private title")
	model := createAgent(t, owner.llmConfigRepo)
	createExec(t, owner, there.ID, model.ID, func(x *models.Execution) {
		x.IsFollowup = true
		x.PromptSent = "Remote conversation text"
		x.Status = models.ExecCompleted
	})
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Oldmac"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	id := remoteid.ID(sid, there.ID)
	wrong := remoteid.ID(sid, unrelated.ID)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	require.Eventually(t, func() bool { return len(h.taskPeerProjects(ctx, local.ID)) == 1 }, 5*time.Second, 20*time.Millisecond)
	mixed := taskmention.Link(here.Title, here.ID) + " and " + taskmention.Link("stale", id)
	stored, err := h.canonicalTaskMentions(ctx, local.ID, mixed)
	require.NoError(t, err)
	require.Contains(t, stored, taskmention.Link(there.Title, peer.ID+"/"+id))
	viaProject, err := h.canonicalTaskMentions(ctx, local.ID, taskmention.Link("unknown", peer.ID+"/"+there.ID))
	require.NoError(t, err)
	require.Contains(t, stored, viaProject)
	_, err = h.canonicalTaskMentions(ctx, local.ID, taskmention.Link("bad", unrelated.ProjectID+"/"+id))
	require.Error(t, err)
	_, err = h.canonicalTaskMentions(ctx, remoteid.ID(sid, peer.ID), taskmention.Link(here.Title, local.ID+"/"+here.ID))
	require.Error(t, err, "the peer has no return connection")
	rec = httptest.NewRecorder()
	other.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Home"}, "url": {home.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	backID := remoteid.ID(savedServerID(t, owner), here.ID)
	require.Eventually(t, func() bool { return len(owner.taskPeerProjects(ctx, peer.ID)) == 1 }, 5*time.Second, 20*time.Millisecond)
	back := taskmention.Link("stale", local.ID+"/"+here.ID)
	_, err = h.canonicalTaskMentions(ctx, remoteid.ID(sid, peer.ID), back)
	require.NoError(t, err)
	canonical, err := owner.canonicalTaskMentions(ctx, peer.ID, back)
	require.NoError(t, err)
	require.Equal(t, taskmention.Link(here.Title, local.ID+"/"+backID), canonical)
	reverse := owner.chatActionHandlers(streamingResponseParams{ProjectID: peer.ID}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceAPI)
	thread, err := reverse["view_task_thread"](ctx, json.RawMessage(`{"task_id":"`+backID+`"}`))
	require.NoError(t, err)
	require.Contains(t, thread, here.Title)
	require.Contains(t, taskmention.Prompt(stored), "task_id="+id)
	_, err = h.canonicalTaskMentions(ctx, local.ID, taskmention.Link("bad", wrong))
	require.Error(t, err)
	handlers := h.chatActionHandlers(streamingResponseParams{ProjectID: local.ID, IsTaskFollowup: true, TaskID: here.ID}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
	call := func(name, body string) string {
		t.Helper()
		out, err := handlers[name](ctx, json.RawMessage(body))
		require.NoError(t, err, name)
		return out
	}
	denied := models.WithPrincipal(ctx, models.Principal{UserID: "no-project-access"})
	_, err = handlers["list_tasks"](denied, json.RawMessage(`{}`))
	require.Error(t, err)
	_, err = handlers["view_task_thread"](denied, json.RawMessage(`{"task_id":"`+id+`"}`))
	require.Error(t, err)
	_, err = runPeerTaskWrite(owner, denied, peerTaskWrite{TaskRef: TaskRef{TaskID: there.ID, ProjectID: peer.ID}, Name: "edit_task", Input: json.RawMessage(`{"id":"` + there.ID + `","title":"Denied"}`)})
	require.Error(t, err)
	list := call("list_tasks", `{}`)
	require.Contains(t, list, id)
	require.Contains(t, list, here.ID)
	require.NotContains(t, list, unrelated.Title)
	require.Contains(t, call("list_tasks", `{"offset":1,"limit":1}`), id)
	for _, tool := range []string{"view_task_thread", "send_to_task", "view_swarm", "execute_tasks", "edit_task"} {
		_, err = handlers[tool](ctx, json.RawMessage(`{"task_id":"`+wrong+`","id":"`+wrong+`"}`))
		require.Error(t, err, tool)
	}
	require.Contains(t, call("view_task_thread", `{"task_id":"`+id+`"}`), "Remote conversation text")
	require.Contains(t, call("view_swarm", `{"task_id":"`+id+`"}`), id)
	parent := createTask(t, owner, peer.ID, "Remote swarm", func(task *models.Task) {
		task.Category = models.CategoryBacklog
		task.SwarmRole = models.SwarmRoleParent
	})
	child := createTask(t, owner, peer.ID, "Remote worker", func(task *models.Task) {
		task.Category = models.CategoryBacklog
		task.ParentTaskID = &parent.ID
		task.SwarmRole = models.SwarmRoleWorker
	})
	swarm := call("view_swarm", `{"task_id":"`+remoteid.ID(sid, child.ID)+`"}`)
	require.Contains(t, swarm, remoteid.ID(sid, parent.ID))
	require.Contains(t, swarm, remoteid.ID(sid, child.ID))
	require.NotContains(t, call("execute_tasks", `{"min_priority":1}`), there.Title)
	_, err = handlers["cancel_task"](ctx, json.RawMessage(`{"task_id":"`+id+`"}`))
	require.Error(t, err)
	require.Contains(t, call("edit_task", `{"id":"`+id+`","title":"Edited remotely"}`), id)
	edited, err := owner.taskRepo.GetByID(ctx, there.ID)
	require.NoError(t, err)
	require.Equal(t, "Edited remotely", edited.Title)
	_, err = handlers["execute_tasks"](ctx, json.RawMessage(`{"task_id":"`+id+`","tags":["feature"]}`))
	require.Error(t, err)
	executed := call("execute_tasks", `{"task_id":"`+id+`"}`)
	require.Contains(t, executed, "[TASK_ID:"+id+"]")
	require.Contains(t, executed, "task_id="+id)
	t.Run("initial task runtime", func(t *testing.T) {
		// Exercise the composite executor, including the service-owned tools.
		rt := h.llmSvc.TaskActionRuntimeTools(ctx, *here)
		require.NotNil(t, rt)
		invoke := func(name, input string) string {
			t.Helper()
			output, handled, failed, err := rt.Executor(ctx, name, json.RawMessage(input))
			require.NoError(t, err, name)
			require.True(t, handled && !failed, output)
			return output
		}
		require.Contains(t, invoke("list_tasks", `{}`), id)
		_, _, _, err := rt.Executor(denied, "list_tasks", json.RawMessage(`{}`))
		require.Error(t, err)
		require.NotContains(t, invoke("execute_tasks", `{"min_priority":1}`), edited.Title)
		require.Contains(t, invoke("view_swarm", `{"task_id":"`+remoteid.ID(sid, child.ID)+`"}`), remoteid.ID(sid, parent.ID))
		target := createTask(t, owner, peer.ID, "Initial remote target", backlog)
		targetID := remoteid.ID(sid, target.ID)
		require.Contains(t, invoke("edit_task", `{"id":"`+targetID+`","title":"Edited on first turn"}`), targetID)
		require.Contains(t, invoke("execute_tasks", `{"task_id":"`+targetID+`"}`), "[TASK_ID:"+targetID+"]")
		require.Contains(t, invoke("edit_task", `{"id":"`+here.ID+`","title":"Local edit"}`), here.ID)
	})
	t.Run("automation stays local", func(t *testing.T) {
		auto := service.WithAutomationContext(ctx, models.AutomationContext{ProjectID: local.ID, OriginTask: true})
		rt := h.llmSvc.TaskActionRuntimeTools(auto, *here)
		output, handled, failed, err := rt.Executor(auto, "list_tasks", json.RawMessage(`{}`))
		require.NoError(t, err)
		require.True(t, handled && !failed)
		require.Contains(t, output, here.ID)
		require.NotContains(t, output, id)
		_, handled, failed, err = rt.Executor(auto, "view_task_thread", json.RawMessage(`{"task_id":"`+id+`"}`))
		require.Error(t, err)
		require.True(t, handled && failed)
	})
	t.Run("automation remote access follows the saved setting", func(t *testing.T) {
		binding := models.AutomationBinding{AutomationID: "auto-a"}
		ac := models.AutomationContext{ProjectID: local.ID, Bindings: []models.AutomationBinding{binding}}
		auto := service.WithAutomationContext(ctx, ac)
		rt := h.llmSvc.TaskActionRuntimeTools(auto, *here)
		follow := h.chatActionHandlers(streamingResponseParams{ProjectID: local.ID, TaskID: here.ID, IsTaskFollowup: true, AutomationContext: &ac}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
		key := automationRemoteTasksKey(local.ID, binding.AutomationID)
		for _, state := range []string{"", "true", "false"} {
			if state != "" {
				require.NoError(t, h.settingsRepo.Set(ctx, key, state))
			}
			output, handled, failed, err := rt.Executor(auto, "list_tasks", json.RawMessage(`{}`))
			require.NoError(t, err)
			require.True(t, handled && !failed)
			require.Contains(t, output, here.ID)
			input := json.RawMessage(`{"task_id":"` + id + `"}`)
			thread, _, _, readErr := rt.Executor(auto, "view_task_thread", input)
			swarm, swarmErr := follow["view_swarm"](auto, input)
			if state == "true" {
				require.Contains(t, output, id)
				require.NoError(t, readErr)
				require.Contains(t, thread, "Remote conversation text")
				require.NoError(t, swarmErr)
				require.Contains(t, swarm, id)
				mixed := models.AutomationContext{ProjectID: local.ID, Bindings: []models.AutomationBinding{binding, {AutomationID: "auto-b"}}}
				require.False(t, h.canUsePeerTasks(auto, local.ID, &mixed))
			} else {
				require.NotContains(t, output, id)
				require.Error(t, readErr)
				require.Error(t, swarmErr)
			}
		}
	})
	running := createTask(t, owner, peer.ID, "Running remote", func(task *models.Task) { task.Status = models.StatusRunning; task.AgentID = &model.ID })
	createExec(t, owner, running.ID, model.ID, func(x *models.Execution) { x.Status = models.ExecRunning; x.IsFollowup = true })
	runningID := remoteid.ID(sid, running.ID)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+runningID+"/thread", url.Values{"message": {"Review " + back}, "agent_id": {remoteid.ID(sid, model.ID)}}).WithContext(ctx))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `data-task-mention="`+backID+`"`)
	require.Contains(t, rec.Body.String(), `data-origin-project="`+local.ID+`"`)
	require.Contains(t, call("send_to_task", `{"task_id":"`+runningID+`","message":"remote follow-up"}`), runningID)
	owner.remoteHub().Shutdown()
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+runningID+"/thread", url.Values{"message": {"Review " + back}, "agent_id": {remoteid.ID(sid, model.ID)}}).WithContext(ctx))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "Remote task unavailable")
	h.remoteHub().Shutdown()
	_, err = h.canonicalTaskMentions(ctx, local.ID, mixed)
	require.Error(t, err)
}
