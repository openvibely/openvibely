package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestLiveQueueFallbackForOlderOwner(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/tasks/task/thread", nil)
	req.Header.Set("X-OpenVibely-Live-Queue", "task")
	rec := httptest.NewRecorder()
	ctx := echo.New().NewContext(req, rec)
	// A response from an older owner omits QueuePublished.
	result := threadSendResult{Queued: &models.ThreadInput{TaskID: "task"}}
	require.False(t, acknowledgeLiveQueue(ctx, result.Queued.TaskID, result.QueuePublished))
	require.Empty(t, rec.Header().Get("X-OpenVibely-Queued"))
}

func TestRemoteOpenTaskReceivesDirectFollowup(t *testing.T) {
	for _, source := range []string{"web", "socket", "review", "swarm", "channel"} {
		t.Run(source, func(t *testing.T) { testRemoteDirectFollowup(t, source) })
	}
}

func testRemoteDirectFollowup(t *testing.T, source string) {
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	viewer, e := setupHubHandler(t)
	viewer.broadcaster = events.NewBroadcaster()
	viewer.remoteHub().OnTask = viewer.broadcaster.Publish
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.broadcaster = events.NewBroadcaster()
	// Hold the worker so a later running or completion event cannot mask a missed start.
	var started string
	owner.startStreamingResponseOverride = func(p streamingResponseParams) error {
		started = p.ExecID
		if p.updateWorkDone != nil {
			p.updateWorkDone()
		}
		return nil
	}
	project := &models.Project{Name: "Followup project"}
	require.NoError(t, owner.projectSvc.Create(ctx, project))
	agent := createAgent(t, owner.llmConfigRepo)
	task := &models.Task{ProjectID: project.ID, Title: "Completed task", Prompt: "First turn", Category: models.CategoryCompleted, Status: models.StatusCompleted, AgentID: &agent.ID}
	if source == "swarm" {
		parent := createTask(t, owner, project.ID, "Swarm parent", func(parent *models.Task) {
			parent.SwarmRole = models.SwarmRoleParent
			parent.Category, parent.Status = models.CategoryCompleted, models.StatusCompleted
		})
		task.SwarmRole, task.ParentTaskID = models.SwarmRoleWorker, &parent.ID
	}
	require.NoError(t, owner.taskRepo.Create(ctx, task))
	createExec(t, owner, task.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecCompleted })
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Owner"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return owner.broadcaster.SubscriberCount() > 0 }, 5*time.Second, 20*time.Millisecond)
	sid := savedServerID(t, viewer)
	taskID, projectID := remoteid.ID(sid, task.ID), remoteid.ID(sid, project.ID)

	viewerServer := httptest.NewServer(e)
	t.Cleanup(viewerServer.Close)
	client := dialLive(t, viewerServer.URL)
	client.send(t, liveCommand{Op: "live", ID: "project", ProjectID: projectID, TaskState: true})
	client.next(t, "project", "subscribed")
	client.send(t, liveCommand{Op: "live", ID: "open", ProjectID: projectID, TaskOnly: true, TaskID: taskID, Timing: true})
	client.next(t, "open", "subscribed")

	local, err := owner.broadcaster.SubscribeProject(project.ID)
	require.NoError(t, err)
	defer owner.broadcaster.Unsubscribe(local)
	ref := TaskRef{TaskID: task.ID}
	const message = "Second turn"
	if source == "review" {
		owner.SetReviewCommentRepo(owner.remoteExecutor.Stores.ReviewComments)
	}
	send := func() {
		t.Helper()
		switch source {
		case "socket":
			writer := dialLive(t, viewerServer.URL)
			writer.ui(t, liveCommand{ID: "ui-1", Mode: "task_message", TaskID: taskID, ProjectID: projectID, Fields: url.Values{"message": {message}, "agent_id": {remoteid.ID(sid, agent.ID)}}}, 204)
		case "web":
			_, err := actThreadSend(owner, ctx, threadSendArgs{TaskRef: ref, AgentID: agent.ID, Message: message})
			require.NoError(t, err)
		case "review":
			_, err := actAddReview(owner, ctx, addReviewArgs{TaskRef: ref, FilePath: "main.go", LineNumber: "1", CommentText: message})
			require.NoError(t, err)
			toast, err := actSubmitReview(owner, ctx, ref)
			require.NoError(t, err)
			require.Empty(t, toast)
		case "swarm":
			_, err := actSwarmFollowup(owner, ctx, swarmFollowupArgs{TaskRef: ref, AgentID: agent.ID, Message: message})
			require.NoError(t, err)
		case "channel":
			exec := createExec(t, owner, task.ID, agent.ID, func(ex *models.Execution) {
				ex.PromptSent = message
				ex.IsFollowup = true
			})
			owner.StartChannelTaskRun(ctx, service.ChannelTaskRunRequest{
				ExecID: exec.ID, TaskID: task.ID, ProjectID: project.ID,
				Message: message, Agent: *agent, Surface: "slack",
				ReplyContext: service.ChannelReplyContext{Source: models.TaskOriginSlack},
			})
		}
	}
	send()
	require.NotEmpty(t, started)
	// Channel messages are admitted upstream. The other paths must queue a
	// second submission behind this turn without publishing another start.
	var queuedID string
	if source != "channel" {
		if source == "web" {
			// Queue via the viewing server while the owner is still running.
			req := serversRequest(http.MethodPost, "/tasks/"+taskID+"/thread", url.Values{"message": {message}})
			req.Header.Set("X-OpenVibely-Live-Queue", taskID)
			ack := httptest.NewRecorder()
			e.ServeHTTP(ack, req.WithContext(ctx))
			require.Equal(t, http.StatusNoContent, ack.Code, ack.Body.String())
			require.Equal(t, "1", ack.Header().Get("X-OpenVibely-Queued"))
			require.Empty(t, ack.Body.String())
		} else {
			send()
		}
		pending, err := owner.threadInputRepo.ListPendingForTask(ctx, task.ID)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		queuedID = pending[0].ID
	}
	var starts []string
	for len(local) > 0 {
		if ev := <-local; ev.Type == events.TaskThreadExecutionStarted {
			starts = append(starts, ev.ExecID)
		}
	}
	require.Equal(t, []string{started}, starts)
	start := client.next(t, "project", string(events.TaskThreadExecutionStarted)).Data.(map[string]any)
	require.Equal(t, taskID, start["task_id"])
	execID := remoteid.ID(sid, started)
	require.Equal(t, execID, start["exec_id"])
	if queuedID != "" {
		queued := client.next(t, "project", string(events.TaskThreadInputQueued)).Data.(map[string]any)
		require.Equal(t, taskID, queued["task_id"])
		require.Equal(t, remoteid.ID(sid, queuedID), queued["pending_input_id"])
		require.Contains(t, queued["message"], message)
	}
	client.send(t, liveCommand{ID: "followup", Op: "task_snapshot", Mode: "execution", TaskID: taskID, ProjectID: projectID, ExecID: execID})
	snapshot := client.next(t, "followup", "done").Data.(map[string]any)
	require.Contains(t, snapshot["html"], execID)
	require.Contains(t, snapshot["html"], message)
	require.Contains(t, snapshot["html"], `id="task-thread-form-primary-action"`)
}

func TestRemoteOpenTaskPanelChanges(t *testing.T) {
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	b := events.NewBroadcaster()
	srv, _, owner := fakeRemoteOV(t, "secret", teststores.WithBroadcaster(b))
	owner.broadcaster = b
	owner.SetTaskGoalService(service.NewTaskGoalService(owner.remoteExecutor.Stores.TaskGoals, owner.taskRepo, b))
	project := &models.Project{Name: "Panel project"}
	require.NoError(t, owner.projectSvc.Create(ctx, project))
	task := createTask(t, owner, project.ID, "Panel task", func(task *models.Task) { task.Category = models.CategoryBacklog })
	hub := &remote.Hub{}
	stores := remote.Wrap(teststores.New(t).Stores, &remote.Router{Hub: hub})
	env := wireTestHandler(t, stores, testHandlerOptions{broadcaster: events.NewBroadcaster(), taskGoals: true})
	env.Handler.SetReviewCommentRepo(stores.ReviewComments)
	env.Handler.SetRemote(hub, nil)
	hub.OnTask = env.Handler.broadcaster.Publish
	t.Cleanup(hub.Shutdown)
	rec := httptest.NewRecorder()
	env.Echo.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Owner"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return b.SubscriberCount() > 0 }, 5*time.Second, 20*time.Millisecond)
	sid := savedServerID(t, env.Handler)
	taskID, projectID := remoteid.ID(sid, task.ID), remoteid.ID(sid, project.ID)
	server := httptest.NewServer(env.Echo)
	t.Cleanup(server.Close)
	client := dialLive(t, server.URL)
	client.ui(t, liveCommand{ID: "ui-1", Mode: "property", TaskID: taskID, ProjectID: projectID, Fields: url.Values{"field": {"tag"}, "value": {"live"}}}, 200)
	saved, readErr := owner.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, readErr)
	require.Equal(t, models.TaskTag("live"), saved.Tag)
	client.ui(t, liveCommand{ID: "ui-2", Mode: "presence", ProjectID: projectID, Fields: url.Values{"task_id": {taskID}}}, 200)
	client.ui(t, liveCommand{ID: "ui-3", Mode: "property", TaskID: taskID, ProjectID: projectID, Fields: url.Values{"field": {"merge_target_branch"}, "value": {"release"}}}, 200)
	saved, readErr = owner.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, readErr)
	require.Equal(t, "release", saved.MergeTargetBranch)
	client.send(t, liveCommand{Op: "live", ID: "project", ProjectID: projectID, TaskState: true})
	client.next(t, "project", "subscribed")
	check := func(event events.TaskEventType, mode, expected string) {
		t.Helper()
		frame := client.next(t, "project", string(event)).Data.(map[string]any)
		require.Equal(t, taskID, frame["task_id"])
		client.send(t, liveCommand{ID: mode, Op: "task_snapshot", Mode: mode, TaskID: taskID, ProjectID: projectID})
		require.Contains(t, client.next(t, mode, "done").Data.(map[string]any)["html"], expected)
	}
	_, err := owner.taskGoalSvc.SetGoal(ctx, task.ID, "Shared objective", service.GoalOptions{Actor: "user"})
	require.NoError(t, err)
	check(events.TaskGoalUpdated, "goal", "Shared objective")
	_, err = actTaskChain(owner, ctx, taskChainArgs{TaskRef: TaskRef{TaskID: task.ID}, Form: chainForm{Enabled: true, Trigger: "on_completion"}})
	require.NoError(t, err)
	check(events.TaskChainChanged, "chain", `data-configured="true"`)
	schedule := &models.Schedule{TaskID: task.ID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
	require.NoError(t, owner.scheduleRepo.Create(ctx, schedule))
	check(events.TaskScheduleChanged, "schedule", remoteid.ID(sid, schedule.ID))
	reviews := owner.remoteExecutor.Stores.ReviewComments
	comment := &models.ReviewComment{TaskID: task.ID, FilePath: "main.go", LineNumber: 1, LineType: "new", CommentText: "Original review", ReviewedBy: "user"}
	require.NoError(t, reviews.Create(ctx, comment))
	check(events.TaskReviewsChanged, "reviews", remoteid.ID(sid, comment.ID))
	require.NoError(t, reviews.UpdateTextForProject(ctx, project.ID, comment.ID, "Updated review"))
	check(events.TaskReviewsChanged, "reviews", "Updated review")
	require.NoError(t, reviews.DeleteForProject(ctx, project.ID, comment.ID))
	check(events.TaskReviewsChanged, "reviews", `data-comment-count="0"`)
}

func TestRemoteAgentChanges(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	b := events.NewBroadcaster()
	srv, _, owner := fakeRemoteOV(t, "secret", teststores.WithBroadcaster(b))
	owner.broadcaster = b
	owner.SetAgentRepo(owner.remoteExecutor.Stores.Agents)
	owner.SetAgentSkillRoot(t.TempDir())
	project := &models.Project{Name: "Agent project", RepoPath: t.TempDir()}
	require.NoError(t, owner.projectSvc.Create(ctx, project))

	hub := &remote.Hub{}
	stores := remote.Wrap(teststores.New(t).Stores, &remote.Router{Hub: hub})
	env := wireTestHandler(t, stores, testHandlerOptions{broadcaster: events.NewBroadcaster()})
	env.Handler.SetAgentRepo(stores.Agents)
	env.Handler.SetRemote(hub, nil)
	hub.OnTask = env.Handler.broadcaster.Publish
	t.Cleanup(hub.Shutdown)
	rec := httptest.NewRecorder()
	env.Echo.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Owner"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return b.SubscriberCount() > 0 }, 5*time.Second, 20*time.Millisecond)
	sid := savedServerID(t, env.Handler)
	projectID := remoteid.ID(sid, project.ID)
	server := httptest.NewServer(env.Echo)
	t.Cleanup(server.Close)
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "project", ProjectID: projectID, TaskState: true})
	client.next(t, "project", "subscribed")
	check := func() {
		t.Helper()
		data := client.next(t, "project", string(events.AgentsChanged)).Data.(map[string]any)
		require.Equal(t, projectID, data["project_id"])
	}
	args := agentSaveArgs{ProjectID: project.ID, AgentProjectID: project.ID, Model: "inherit", Values: url.Values{"name": {"Shared Agent"}, "scope": {"project"}, "system_prompt": {"Test"}, "tools_json": {`["Read"]`}, "plugins_json": {"[]"}, "skills_json": {"[]"}, "mcp_servers_json": {"[]"}}}
	created, err := actAgentSave(owner, ctx, args)
	require.NoError(t, err)
	check()
	args.ID = created.ID
	args.Values.Set("description", "New description")
	_, err = actAgentSave(owner, ctx, args)
	require.NoError(t, err)
	check()
	require.NoError(t, owner.deleteAgents(ctx, project.ID, []string{created.ID}, false))
	check()
}

func TestAgentChangeAudience(t *testing.T) {
	b := events.NewBroadcaster()
	h := &Handler{broadcaster: b}
	first, err := b.SubscribeTaskView("first")
	require.NoError(t, err)
	defer b.Unsubscribe(first)
	second, err := b.SubscribeTaskView("second")
	require.NoError(t, err)
	defer b.Unsubscribe(second)
	project := &models.Agent{Scope: models.AgentScopeProject, ProjectID: "first"}
	h.publishAgentChanges(project, project)
	require.Len(t, first, 1)
	require.Equal(t, events.TaskEvent{Type: events.AgentsChanged, ProjectID: "first"}, <-first)
	require.Empty(t, second)
	h.publishAgentChanges(&models.Agent{Scope: models.AgentScopeGlobal})
	for _, sub := range []events.Subscriber{first, second} {
		require.Len(t, sub, 1)
		require.Equal(t, events.TaskEvent{Type: events.AgentsChanged}, <-sub)
	}

	// A project agent becoming global must still invalidate the former owner's peer views.
	h.publishAgentChanges(project, &models.Agent{Scope: models.AgentScopeGlobal})
	require.Len(t, first, 2)
	require.Equal(t, events.TaskEvent{Type: events.AgentsChanged}, <-first)
	require.Equal(t, events.TaskEvent{Type: events.AgentsChanged, ProjectID: "first"}, <-first)
	require.Len(t, second, 1)
	require.Equal(t, events.TaskEvent{Type: events.AgentsChanged}, <-second)
}
