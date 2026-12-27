package handler

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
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
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

// Inspect peer frames before the receiving store expands them back into a list.
func TestRemoteBoardDeltaWire(t *testing.T) {
	tc := NewStoreTestContext(t)
	e := echo.New()
	e.GET("/events/ws", func(c echo.Context) error {
		r := c.Request()
		c.SetRequest(r.WithContext(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})))
		return tc.handler.LiveWebSocket(c)
	})
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	tc.handler.SetRemote(nil, &remote.Executor{Stores: tc.stores.Stores, Authorizer: &authz.Authorizer{Store: tc.stores.Stores.ProjectAccess}})
	ctx := targetOwnerContext(t)
	add := func(name string) *models.Task {
		return createAutomationLiveBoardTask(t, ctx, tc.taskRepo, "default", name, models.CategoryBacklog)
	}
	add("unchanged")
	task := add("original")
	var args bytes.Buffer
	enc := gob.NewEncoder(&args)
	for _, v := range []string{models.AllProjectsID, "", "", ""} {
		require.NoError(t, enc.Encode(false))
		require.NoError(t, enc.Encode(v))
	}
	base := ""
	read := remote.Read{Store: "Tasks", Method: "ListBoardByProjectWithCategorySorts", Args: args.Bytes(), Scope: []string{"default"}, BoardBase: &base}
	client := dialLive(t, srv.URL)
	fetch := func(count int, snapshot bool) *remote.BoardDelta {
		t.Helper()
		client.send(t, liveCommand{Op: "read", ID: "board", Read: &read})
		data, err := json.Marshal(client.next(t, "board", "result").Data)
		require.NoError(t, err)
		var res remote.Result
		require.NoError(t, json.Unmarshal(data, &res))
		require.Empty(t, res.Error)
		var rows []models.Task
		if len(res.Values) > 0 {
			require.NoError(t, remote.Decode(res.Values, &rows))
		}
		require.Len(t, rows, count)
		if count == 0 {
			require.Empty(t, res.Values)
		}
		if count == 1 {
			require.Equal(t, task.ID, rows[0].ID)
			require.Equal(t, task.Title, rows[0].Title)
		}
		if read.BoardBase == nil {
			require.Nil(t, res.BoardDelta)
			return nil
		}
		require.NotNil(t, res.BoardDelta)
		if snapshot {
			require.Empty(t, res.BoardDelta.Base)
		} else {
			require.Equal(t, base, res.BoardDelta.Base)
		}
		require.NotEmpty(t, res.BoardDelta.Version)
		base = res.BoardDelta.Version
		return res.BoardDelta
	}
	fetch(2, true)
	fetch(0, false)
	task.Title = "renamed"
	require.NoError(t, tc.taskRepo.Update(ctx, task))
	fetch(1, false)
	task = add("created")
	fetch(1, false)
	require.NoError(t, tc.taskRepo.Delete(ctx, task.ID))
	require.Equal(t, []string{task.ID}, fetch(0, false).Removed)
	base = "missed-response"
	fetch(2, true)
	client = dialLive(t, srv.URL)
	fetch(2, true)
	read.BoardBase = nil
	fetch(2, true)
}

func TestRemoteBoardDeltaSharedProject(t *testing.T) {
	h, e := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	local := createProject(t, h, "Local")
	peer := createProject(t, owner, "Peer")
	other := createProject(t, owner, "Unrelated")
	localTask := createTask(t, h, local.ID, "local")
	remoteTask := createTask(t, owner, peer.ID, "remote")
	createTask(t, owner, other.ID, "never included")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Peer"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code)
	sid := savedServerID(t, h)
	require.Eventually(t, func() bool {
		conn := h.remoteHub().Get(models.BootstrapUserID, sid)
		return conn != nil && conn.Connected()
	}, 5*time.Second, 20*time.Millisecond)
	ctx = models.WithScopeProjects(ctx, []string{local.ID, remoteid.ID(sid, peer.ID)})
	list := func(t *testing.T) map[string]string {
		t.Helper()
		rows, err := h.taskRepo.ListBoardByProjectWithCategorySorts(ctx, models.SharedProjectID("example/repo"), "", "", "")
		require.NoError(t, err)
		got := map[string]string{}
		for _, row := range rows {
			got[row.ID] = row.Title
		}
		return got
	}
	want := map[string]string{localTask.ID: "local", remoteid.ID(sid, remoteTask.ID): "remote"}
	require.Equal(t, want, list(t))
	remoteTask.Title = "renamed"
	require.NoError(t, owner.taskRepo.Update(ctx, remoteTask))
	want[remoteid.ID(sid, remoteTask.ID)] = "renamed"
	t.Run("concurrent windows", func(t *testing.T) {
		for range 3 {
			t.Run("read", func(t *testing.T) {
				t.Parallel()
				require.Equal(t, want, list(t))
			})
		}
	})
	require.NoError(t, owner.taskRepo.Delete(ctx, remoteTask.ID))
	require.Equal(t, map[string]string{localTask.ID: "local"}, list(t))
}

func TestRemoteBoardReconcileAfterMissedRename(t *testing.T) {
	h, e := setupHubHandler(t)
	// Leave OnTask disconnected. Relaying the burst can also overflow the
	// local all-projects queue, which correctly requests a full snapshot.
	h.broadcaster = events.NewBroadcaster()
	srv, _, owner := fakeRemoteOV(t, "secret")
	// Separate the live feed from the store so the rename has no ordinary event.
	owner.broadcaster = events.NewBroadcaster()
	project := createProject(t, owner, "Target")
	other := createProject(t, owner, "Other")
	task := createTask(t, owner, project.ID, "first title")
	createTask(t, owner, project.ID, "unchanged")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Peer"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code)
	sid := savedServerID(t, h)
	require.Eventually(t, func() bool { return owner.broadcaster.SubscriberCount() > 0 }, 5*time.Second, 20*time.Millisecond)
	_, next := watchTaskState(t, h, remoteid.ID(sid, project.ID))
	_, all := watchTaskState(t, h, models.AllProjectsID)
	id := remoteid.ID(sid, task.ID)
	require.Equal(t, "first title", next().Tasks[id].Title)
	require.Equal(t, "first title", all().Tasks[id].Title)
	task.Title = "second title"
	require.NoError(t, owner.taskRepo.Update(targetOwnerContext(t), task))
	// File events cannot invalidate a task view. Overflowing the peer queue
	// must recover the missed rename through the socket-wide reconcile frame.
	for range 5000 {
		owner.broadcaster.Publish(events.TaskEvent{Type: events.TaskFilesChanged, ProjectID: other.ID})
	}
	for _, read := range []func() taskPatch{next, all} {
		patch := read()
		require.False(t, patch.Snapshot)
		require.Len(t, patch.Tasks, 1)
		require.Equal(t, "second title", patch.Tasks[id].Title)
	}
}

func TestRemoteBoardOwnerBadges(t *testing.T) {
	h, e := setupHubHandler(t)
	h.broadcaster = events.NewBroadcaster()
	h.remoteHub().OnTask = h.broadcaster.Publish
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.broadcaster = events.NewBroadcaster()
	ctx := targetOwnerContext(t)
	reads := &countingBoardStore{TaskStore: owner.remoteExecutor.Stores.Tasks}
	owner.remoteExecutor.Stores.Tasks = reads
	local := createProject(t, h, "Local")
	peer := createProject(t, owner, "Peer")
	for handler, project := range map[*Handler]*models.Project{h: local, owner: peer} {
		setRepoURL(t, handler, project.ID, "https://github.com/acme/foo.git")
	}
	localModel := createAgent(t, h.llmConfigRepo, func(a *models.LLMConfig) { a.Model = "local_model" })
	first := createAgent(t, owner.llmConfigRepo, func(a *models.LLMConfig) { a.Model = "owner_model" })
	second := createAgent(t, owner.llmConfigRepo, func(a *models.LLMConfig) { a.Model = "updated_model"; a.Name = "Second"; a.IsDefault = false })
	agent := &models.Agent{Name: "Peer agent", SystemPrompt: "test", Enabled: true, SelectableAsPrimary: true}
	h.SetAgentRepo(remote.Wrap(teststores.New(t).Stores, &remote.Router{Hub: h.remoteHub()}).Agents)
	require.NoError(t, owner.remoteExecutor.Stores.Agents.Create(ctx, agent))
	localTask := createTask(t, h, local.ID, "Local default")
	defaultTask := createTask(t, owner, peer.ID, "Peer default")
	task := createTask(t, owner, peer.ID, "Peer explicit", func(task *models.Task) { task.AgentID = &first.ID; task.AgentDefinitionID = &agent.ID })
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Peer"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code)
	sid := savedServerID(t, h)
	require.Eventually(t, func() bool {
		return owner.broadcaster.SubscriberCount() > 0 && len(h.sharedProjects(ctx, h.remoteServerGroups(ctx))) == 1
	}, 5*time.Second, 20*time.Millisecond)
	id := remoteid.ID(sid, task.ID)
	e.Use(h.remoteRouting)
	var readers []func() taskPatch
	for _, scope := range []string{remoteid.ID(sid, peer.ID), models.AllProjectsID, models.SharedProjectID("github.com/acme/foo")} {
		req := serversRequest(http.MethodGet, "/tasks?project_id="+url.QueryEscape(scope), nil)
		req.Header.Set("HX-Target", "kanban-board")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req.WithContext(models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})))
		require.Equal(t, http.StatusOK, rec.Code, scope)
		require.Contains(t, rec.Body.String(), first.Model, scope)
		require.Contains(t, rec.Body.String(), agent.Name, scope)

		_, read := watchTaskState(t, h, scope)
		readers = append(readers, read)
		snapshot := read()
		require.Contains(t, snapshot.Tasks[id].Model, first.Model, scope)
		require.Contains(t, snapshot.Tasks[id].Agent, agent.Name, scope)
		require.Contains(t, snapshot.Tasks[remoteid.ID(sid, defaultTask.ID)].Model, first.Model, scope)
		if models.IsAggregateProject(scope) {
			require.Contains(t, snapshot.Tasks[localTask.ID].Model, localModel.Model, scope)
		}
	}
	before := reads.lists.Load()
	require.NoError(t, owner.taskRepo.UpdateAgentID(ctx, task.ID, second.ID))
	owner.broadcaster.Publish(events.TaskEvent{Type: events.TaskProjectionChanged, TaskID: task.ID, ProjectID: peer.ID})
	for _, read := range readers {
		patch := read()
		require.Len(t, patch.Tasks, 1)
		require.Contains(t, patch.Tasks[id].Model, second.Model)
		require.Contains(t, patch.Tasks[id].Agent, agent.Name)
	}
	require.Equal(t, int32(len(readers)), reads.singles.Load())
	require.NoError(t, owner.taskRepo.Delete(ctx, task.ID))
	owner.broadcaster.Publish(events.TaskEvent{Type: events.TaskProjectionChanged, TaskID: task.ID, ProjectID: peer.ID})
	for _, read := range readers {
		require.Equal(t, []string{id}, read().Removed)
	}
	require.Equal(t, before, reads.lists.Load())
}
