package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func subscribeDiscovery(t *testing.T, server string) *liveTestClient {
	t.Helper()
	c := dialLive(t, server)
	c.send(t, liveCommand{Op: "execution_discovery", ID: "background"})
	c.next(t, "background", "subscribed")
	return c
}

func nextDiscovery(t *testing.T, c *liveTestClient) executionDiscovery {
	t.Helper()
	f := c.next(t, "background", "running_executions")
	data, err := json.Marshal(f.Data)
	require.NoError(t, err)
	require.NotContains(t, string(data), "private")
	var delta executionDiscovery
	require.NoError(t, json.Unmarshal(data, &delta))
	return delta
}

func TestExecutionDiscovery(t *testing.T) {
	h, e, configs := setupTestHandler(t)
	h.broadcaster = events.NewBroadcaster()
	h.chatBroadcaster = events.NewChatBroadcaster()
	agent := createAgent(t, configs)
	project := createProject(t, h, "Unopened")
	task := createTask(t, h, project.ID, "Task")
	chat := createTask(t, h, createProject(t, h, "Other").ID, "Chat", func(task *models.Task) { task.Category = models.CategoryChat })
	server := httptest.NewServer(e)
	defer server.Close()
	c := subscribeDiscovery(t, server.URL)
	require.Empty(t, nextDiscovery(t, c).Items)
	run := createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecQueued; ex.PromptSent = "private" })
	h.broadcaster.Publish(events.TaskEvent{Type: events.TaskThreadExecutionStarted, ProjectID: project.ID, TaskID: task.ID})
	first := nextDiscovery(t, c)
	require.Len(t, first.Items, 1)
	require.Equal(t, run.ID, first.Items[0].ID)
	message := createExec(t, h, chat.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning })
	h.chatBroadcaster.Publish(events.ChatEvent{Type: events.ChatNewMessage, ProjectID: chat.ProjectID, Message: "private"})
	delta := nextDiscovery(t, c)
	require.Len(t, delta.Items, 1)
	require.Equal(t, message.ID, delta.Items[0].ID)
	require.NoError(t, h.execRepo.Complete(targetOwnerContext(t), run.ID, models.ExecCompleted, "private", "", 0, 0))
	h.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: project.ID, TaskID: task.ID})
	delta = nextDiscovery(t, c)
	require.Empty(t, delta.Items)
	require.Equal(t, []string{run.ID}, delta.Removed)
	c.conn.CloseNow()
	c = subscribeDiscovery(t, server.URL)
	recovered := nextDiscovery(t, c)
	require.Len(t, recovered.Items, 1)
	require.Equal(t, message.ID, recovered.Items[0].ID)
}

func TestExecutionDiscoveryRemoteGrouped(t *testing.T) {
	viewer, e := setupHubHandler(t)
	viewer.broadcaster = events.NewBroadcaster()
	viewer.remoteHub().OnTask = viewer.broadcaster.Publish
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.broadcaster = events.NewBroadcaster()
	owner.chatBroadcaster = events.NewChatBroadcaster()
	local := createProject(t, viewer, "Local")
	project := createProject(t, owner, "Remote")
	const repo = "https://github.com/acme/discovery.git"
	setRepoURL(t, viewer, local.ID, repo)
	setRepoURL(t, owner, project.ID, repo)
	agent := createAgent(t, owner.llmConfigRepo)
	task := createTask(t, owner, project.ID, "Task")
	chat := createTask(t, owner, project.ID, "Chat", func(task *models.Task) { task.Category = models.CategoryChat })
	running := func(ex *models.Execution) { ex.Status = models.ExecRunning }
	run := createExec(t, owner, task.ID, agent.ID, running)
	server := httptest.NewServer(e)
	defer server.Close()
	c := subscribeDiscovery(t, server.URL)
	require.Empty(t, nextDiscovery(t, c).Items)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Owner"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sid := savedServerID(t, viewer)
	check := func(id string) {
		t.Helper()
		delta := nextDiscovery(t, c)
		require.Len(t, delta.Items, 1)
		require.Equal(t, sid, delta.Server)
		require.Equal(t, remoteid.ID(sid, id), delta.Items[0].ID)
		require.Equal(t, remoteid.ID(sid, project.ID), delta.Items[0].ProjectID)
	}
	check(run.ID)
	require.Eventually(t, func() bool { return owner.chatBroadcaster.SubscriberCount() > 0 }, 5*time.Second, 10*time.Millisecond)
	message := createExec(t, owner, chat.ID, agent.ID, running)
	owner.chatBroadcaster.Publish(events.ChatEvent{Type: events.ChatNewMessage, ProjectID: project.ID, Message: "private"})
	check(message.ID)
	another := createExec(t, owner, task.ID, agent.ID, running)
	owner.broadcaster.Publish(events.TaskEvent{Type: events.TaskThreadExecutionStarted, ProjectID: project.ID, TaskID: task.ID})
	check(another.ID)

	// Keep the browser connected, but replace the peer socket. The next list
	// must include the execution started during the gap without a start event.
	user := principalUserID(targetOwnerContext(t))
	session := viewer.remoteSessions.get(user, sid)
	require.NotNil(t, session)
	viewer.remoteHub().Close(user, sid)
	viewer.remoteSessions.serverChanged(user, sid)
	require.Len(t, nextDiscovery(t, c).Removed, 3)
	missed := createExec(t, owner, task.ID, agent.ID, running)
	viewer.remoteHub().Connect(user, sid, session.base, session.jar, func() {})
	recovered := nextDiscovery(t, c)
	require.Len(t, recovered.Items, 4)
	var ids []string
	for _, item := range recovered.Items {
		ids = append(ids, item.ID)
	}
	require.Contains(t, ids, remoteid.ID(sid, missed.ID))
}

func TestExecutionDiscoveryPersonalChat(t *testing.T) {
	h, e, configs, stores := setupTestHandlerWithStores(t)
	agent := createAgent(t, configs)
	ctx := t.Context()
	org := service.NewOrganizationService(stores.Organizations, "secret")
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	bob, err := org.Accept(ctx, token, "discovery-bob", "bob-password-long", "")
	require.NoError(t, err)
	h.SetProjectAccessService(service.NewProjectAccessService(stores.ProjectAccess))
	personal := func(p models.Principal) string {
		c := models.WithPrincipal(ctx, p)
		task := &models.Task{ProjectID: models.AllProjectsID, Title: "personal-" + p.UserID, Category: models.CategoryChat, Status: models.StatusRunning, AgentID: &agent.ID}
		require.NoError(t, h.taskRepo.Create(c, task))
		ex := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "private"}
		require.NoError(t, h.execRepo.Create(c, ex))
		return ex.ID
	}
	personal(models.Principal{UserID: models.BootstrapUserID})
	mine := personal(bob.Principal)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), bob.Principal)))
	}))
	defer server.Close()
	delta := nextDiscovery(t, subscribeDiscovery(t, server.URL))
	require.Len(t, delta.Items, 1)
	require.Equal(t, mine, delta.Items[0].ID)
}
