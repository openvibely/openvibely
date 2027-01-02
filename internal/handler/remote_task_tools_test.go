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
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/taskmention"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type countingPeerTaskStore struct {
	persistence.TaskStore
	lookups int
}

func (s *countingPeerTaskStore) GetByIDForProject(ctx context.Context, projectID, taskID string) (*models.Task, error) {
	s.lookups++
	return s.TaskStore.GetByIDForProject(ctx, projectID, taskID)
}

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
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	old := taskmention.Link(there.Title, peer.ID+"/"+remoteid.ID("0123456789abcdef", there.ID))
	moved := models.TaskMoveSnapshot{
		Task: models.Task{ProjectID: "other-source", Prompt: old},
		Executions: []models.TaskMoveExecution{{
			Execution: models.Execution{PromptSent: old},
			Replay:    []models.ExecutionReplayMessage{{UserContent: old}},
		}},
	}
	h.remapMovedMentions(ctx, local.ID, &moved)
	pending := taskmention.Link(there.Title, "pending-"+peer.ID+"/"+there.ID)
	require.Equal(t, pending, moved.Task.Prompt)
	require.Equal(t, "@Remote task", taskmention.Prompt(pending))
	require.Equal(t, "@Remote task", h.mentionRenderer(ctx, local.ID)(pending))
	handlers := h.chatActionHandlers(streamingResponseParams{ProjectID: local.ID, IsTaskFollowup: true, TaskID: here.ID}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
	call := func(name, body string) string {
		t.Helper()
		out, err := handlers[name](ctx, json.RawMessage(body))
		require.NoError(t, err, name)
		return out
	}
	localModel := createAgent(t, h.llmConfigRepo)
	createExec(t, h, here.ID, localModel.ID, func(x *models.Execution) {
		x.IsFollowup = true
		x.Status = models.ExecCompleted
		x.PromptSent = "Review " + moved.Executions[0].Execution.PromptSent
	})
	localThread := `{"task_id":"` + here.ID + `"}`
	offline := call("view_task_thread", localThread)
	require.Contains(t, offline, "Review @Remote task")
	require.NotContains(t, offline, there.ID)
	// Both executors stay alive while a project copy comes online.
	initial := h.llmSvc.TaskActionRuntimeTools(ctx, *here)
	follow := h.chatActionExecutor(streamingResponseParams{ProjectID: local.ID, TaskID: here.ID, IsTaskFollowup: true}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
	executors := []llmcontracts.RuntimeToolExecutor{initial.Executor, follow}
	search := func(exec llmcontracts.RuntimeToolExecutor) string {
		t.Helper()
		out, handled, failed, err := exec(ctx, "list_tasks", json.RawMessage(`{"query":"Remote task"}`))
		require.NoError(t, err)
		require.True(t, handled && !failed, out)
		return out
	}
	for _, exec := range executors {
		require.Contains(t, search(exec), `"total":0`)
		require.Contains(t, search(exec), `"duplicate_noop":true`)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Oldmac"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	id := remoteid.ID(sid, there.ID)
	wrong := remoteid.ID(sid, unrelated.ID)

	require.Eventually(t, func() bool { return len(h.taskPeerProjects(ctx, local.ID)) == 1 }, 5*time.Second, 20*time.Millisecond)
	for _, exec := range executors {
		require.Contains(t, search(exec), id)
	}
	t.Run("one remote task lookup per thread read", func(t *testing.T) {
		store := &countingPeerTaskStore{TaskStore: h.taskRepo}
		h.taskRepo = store
		defer func() { h.taskRepo = store.TaskStore }()
		input := json.RawMessage(`{"task_id":"` + id + `"}`)
		for _, exec := range executors {
			for range 2 {
				store.lookups = 0
				out, handled, failed, err := exec(ctx, "view_task_thread", input)
				require.NoError(t, err)
				require.True(t, handled && !failed, out)
				require.Contains(t, out, "Remote conversation text")
				require.Equal(t, 1, store.lookups)
			}
		}
	})
	t.Run("history transferred offline recovers after connecting", func(t *testing.T) {
		render := h.mentionRenderer(ctx, local.ID)
		want := "[Task: Remote task, task_id=" + id + "]"
		require.Contains(t, call("view_task_thread", localThread), "Review "+want)
		require.Equal(t, want, render(moved.Task.Prompt))
		saved, err := h.canonicalTaskMentions(ctx, local.ID, moved.Task.Prompt)
		require.NoError(t, err)
		require.Equal(t, taskmention.Link(there.Title, peer.ID+"/"+id), saved)
		turn := moved.Executions[0].Execution
		turn.ReplayMessages = moved.Executions[0].Replay
		history := historyForModel([]models.Execution{turn}, render)
		require.Equal(t, want, history[0].PromptSent)
		require.Equal(t, want, history[0].ReplayMessages[0].UserContent)
		require.Equal(t, pending, turn.ReplayMessages[0].UserContent)
		h.remapMovedMentions(ctx, local.ID, &moved)
		require.Equal(t, taskmention.Link(there.Title, peer.ID+"/"+id), moved.Task.Prompt)
	})
	t.Run("moved history uses the receiving computer's alias", func(t *testing.T) {
		oldID := remoteid.ID("0123456789abcdef", there.ID)
		prompt := taskmention.Link("Old title", peer.ID+"/"+oldID) + " " + taskmention.Link("Unknown", oldID) + " " + taskmention.Link("Unrelated", unrelated.ProjectID+"/"+wrong)
		snapshot := models.TaskMoveSnapshot{Task: models.Task{ProjectID: "other-source", Prompt: prompt}}
		h.remapMovedMentions(ctx, local.ID, &snapshot)
		require.Equal(t, "[Task: Old title, task_id="+id+"] @Unknown @Unrelated", h.mentionRenderer(ctx, local.ID)(snapshot.Task.Prompt))
	})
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
	t.Run("automation can use authorized project copies", func(t *testing.T) {
		ac := models.AutomationContext{ProjectID: local.ID, Bindings: []models.AutomationBinding{{AutomationID: "auto-a"}}}
		auto := service.WithAutomationContext(ctx, ac)
		rt := h.llmSvc.TaskActionRuntimeTools(auto, *here)
		output, handled, failed, err := rt.Executor(auto, "list_tasks", json.RawMessage(`{}`))
		require.NoError(t, err)
		require.True(t, handled && !failed)
		require.Contains(t, output, here.ID)
		require.Contains(t, output, id)
		require.NotContains(t, output, unrelated.Title)
		thread, _, _, err := rt.Executor(auto, "view_task_thread", json.RawMessage(`{"task_id":"`+id+`"}`))
		require.NoError(t, err)
		require.Contains(t, thread, "Remote conversation text")

		follow := h.chatActionHandlers(streamingResponseParams{ProjectID: local.ID, TaskID: here.ID, IsTaskFollowup: true, AutomationContext: &ac}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
		target := createTask(t, owner, peer.ID, "Automation target", backlog)
		edit := func(taskID string) error {
			_, err := follow["edit_task"](auto, json.RawMessage(`{"id":"`+taskID+`","title":"Edited by automation"}`))
			return err
		}
		require.Error(t, edit(wrong))
		require.NoError(t, edit(remoteid.ID(sid, target.ID)))
		updated, err := owner.taskRepo.GetByID(ctx, target.ID)
		require.NoError(t, err)
		require.Equal(t, "Edited by automation", updated.Title)
	})
	running := createTask(t, owner, peer.ID, "Running remote", func(task *models.Task) { task.Status = models.StatusRunning; task.AgentID = &model.ID })
	createOwnerExecution(t, owner, running.ID, model.ID, func(x *models.Execution) { x.Status = models.ExecRunning; x.IsFollowup = true })
	runningID := remoteid.ID(sid, running.ID)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+runningID+"/thread", url.Values{"message": {"Review " + back}, "agent_id": {remoteid.ID(sid, model.ID)}}).WithContext(ctx))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `data-task-mention="`+backID+`"`)
	require.Contains(t, rec.Body.String(), `data-origin-project="`+local.ID+`"`)
	require.Contains(t, call("send_to_task", `{"task_id":"`+runningID+`","message":"remote follow-up"}`), runningID)
	t.Run("mailbox receipt preserves the server-qualified task ID", func(t *testing.T) {
		out := call("send_to_task", `{"task_id":"`+runningID+`","message":"remote update","mode":"message"}`)
		mail, err := persistence.MailboxFor(owner.taskRepo).TaskMail(ctx, running.ID, 0, true)
		require.NoError(t, err)
		require.Len(t, mail, 1)
		require.Equal(t, "remote update", mail[0].Body)
		var receipt struct {
			TaskID    string `json:"task_id"`
			MessageID int64  `json:"message_id"`
			Mode      string `json:"mode"`
			Status    string `json:"status"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &receipt))
		require.Equal(t, runningID, receipt.TaskID)
		require.Equal(t, mail[0].ID, receipt.MessageID)
		require.Equal(t, "message", receipt.Mode)
		require.Equal(t, "stored", receipt.Status)
	})
	steered := call("send_to_task", `{"task_id":"`+runningID+`","message":"remote correction","mode":"steer"}`)
	require.Contains(t, steered, `"mode":"steer"`)
	require.NotContains(t, steered, "queued_message_id")
	pendingSteer, err := owner.threadInputRepo.ListPendingForTask(ctx, running.ID)
	require.NoError(t, err)
	require.NotEmpty(t, pendingSteer)
	correction := pendingSteer[len(pendingSteer)-1]
	require.Equal(t, models.ThreadInputModeSteering, correction.InputMode)
	require.Equal(t, "remote correction", correction.Content)
	require.Contains(t, steered, correction.ID)
	_, err = owner.threadInputRepo.CloseWorkerSteering(ctx, correction.RunExecutionID)
	require.NoError(t, err)
	late := call("send_to_task", `{"task_id":"`+runningID+`","message":"late correction","mode":"steer"}`)
	require.Contains(t, late, `"status":"queued"`)
	require.Contains(t, late, `"queued_message_id"`)
	target := createTask(t, owner, peer.ID, "Remote prompt", backlog)
	targetID := remoteid.ID(sid, target.ID)
	write := func(name, text string) error {
		t.Helper()
		fields := map[string]string{"task_id": runningID, "message": text}
		if name == "edit_task" {
			fields = map[string]string{"id": targetID, "prompt": text}
		}
		input, err := json.Marshal(fields)
		require.NoError(t, err)
		_, err = handlers[name](ctx, input)
		return err
	}
	current, err := h.taskRepo.GetByID(ctx, here.ID)
	require.NoError(t, err)
	want := "Review " + taskmention.Link(current.Title, local.ID+"/"+backID) + " and " + taskmention.Link(edited.Title, there.ID)
	t.Run("remote writes translate source and destination mentions", func(t *testing.T) {
		require.NoError(t, write("edit_task", "Review "+stored))
		saved, err := owner.taskRepo.GetByID(ctx, target.ID)
		require.NoError(t, err)
		require.Equal(t, want, saved.Prompt)
		require.NoError(t, write("send_to_task", "Review "+taskmention.Prompt(stored)))
		queue, err := owner.threadInputRepo.ListPendingForTask(ctx, running.ID)
		require.NoError(t, err)
		require.NotEmpty(t, queue)
		require.Equal(t, want, queue[len(queue)-1].Content)
		require.Error(t, write("edit_task", taskmention.Link("Unrelated", wrong)))
	})
	t.Run("remote reads and writes resolve a third computer independently", func(t *testing.T) {
		third, _, laptop := newPeer()
		copyProject := createProject(t, third, "Laptop copy")
		setRepoURL(t, third, copyProject.ID, repo)
		linked := createTask(t, third, copyProject.ID, "Laptop task")
		foreignID := remoteid.ID("0123456789abcdef", linked.ID)
		prompt := taskmention.Link("Sibling", there.ID) + " and " + taskmention.Link("Home", local.ID+"/"+backID)
		source := createTask(t, owner, peer.ID, "References", func(task *models.Task) { task.Prompt = prompt })
		createExec(t, owner, source.ID, model.ID, func(x *models.Execution) {
			x.Status = models.ExecCompleted
			x.StartedAt = time.Now().Add(-time.Minute)
		})
		createExec(t, owner, source.ID, model.ID, func(x *models.Execution) {
			x.IsFollowup = true
			x.Status = models.ExecCompleted
			x.PromptSent = taskmention.Link("Laptop", copyProject.ID+"/"+foreignID) + " and " + taskmention.Link("Hidden", unrelated.ID)
		})
		ref := `{"task_id":"` + remoteid.ID(sid, source.ID) + `"`
		first := call("view_task_thread", ref+`}`)
		require.Contains(t, first, "[Task: Sibling, task_id="+id+"] and [Task: Home, task_id="+here.ID+"]")
		require.Contains(t, first, "@Laptop and @Hidden")
		require.NotContains(t, first, "ov://task/")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Laptop"}, "url": {laptop.URL}, "username": {"alice"}, "password": {"secret"}}))
		require.Equal(t, 200, rec.Code, rec.Body.String())
		var laptopID string
		require.Eventually(t, func() bool {
			for _, project := range h.taskPeerProjects(ctx, local.ID) {
				if server, raw, ok := remoteid.Split(project.ProjectID); ok && raw == copyProject.ID {
					laptopID = remoteid.ID(server, linked.ID)
					return true
				}
			}
			return false
		}, 5*time.Second, 20*time.Millisecond)
		page := call("view_task_thread", ref+`,"offset":1,"limit":1}`)
		require.Contains(t, page, "[Task: Laptop, task_id="+laptopID+"] and @Hidden")
		require.NotContains(t, page, foreignID)
		require.NotContains(t, page, unrelated.ID)
		laptopLink := taskmention.Link(linked.Title, laptopID)
		require.Error(t, write("send_to_task", laptopLink), "Oldmac has no connection to Laptop yet")
		rec = httptest.NewRecorder()
		other.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Laptop from Oldmac"}, "url": {laptop.URL}, "username": {"alice"}, "password": {"secret"}}))
		require.Equal(t, 200, rec.Code, rec.Body.String())
		require.Eventually(t, func() bool { return len(owner.taskPeerProjects(ctx, peer.ID)) == 2 }, 5*time.Second, 20*time.Millisecond)
		require.NoError(t, write("send_to_task", laptopLink))
		queue, err := owner.threadInputRepo.ListPendingForTask(ctx, running.ID)
		require.NoError(t, err)
		require.NotEmpty(t, queue)
		expected, err := owner.canonicalTaskMentions(ctx, peer.ID, taskmention.Link(linked.Title, copyProject.ID+"/"+linked.ID))
		require.NoError(t, err)
		require.Equal(t, expected, queue[len(queue)-1].Content)
	})
	before, err := owner.threadInputRepo.ListPendingForTask(ctx, running.ID)
	require.NoError(t, err)
	owner.remoteHub().Shutdown()
	t.Run("missing return connection blocks both writes", func(t *testing.T) {
		for _, name := range []string{"edit_task", "send_to_task"} {
			require.Error(t, write(name, "Unavailable "+taskmention.Link(here.Title, here.ID)))
		}
		saved, err := owner.taskRepo.GetByID(ctx, target.ID)
		require.NoError(t, err)
		require.Equal(t, want, saved.Prompt)
		after, err := owner.threadInputRepo.ListPendingForTask(ctx, running.ID)
		require.NoError(t, err)
		require.Len(t, after, len(before))
	})
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+runningID+"/thread", url.Values{"message": {"Review " + back}, "agent_id": {remoteid.ID(sid, model.ID)}}).WithContext(ctx))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "Remote task unavailable")
	h.remoteHub().Shutdown()
	_, err = h.canonicalTaskMentions(ctx, local.ID, mixed)
	require.Error(t, err)
}
