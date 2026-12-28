package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestComposerDestinationModelOptions(t *testing.T) {
	ctx := targetOwnerContext(t)
	hub := &remote.Hub{}
	t.Cleanup(hub.Shutdown)
	local := teststores.New(t)
	wrapped := remote.Wrap(local.Stores, &remote.Router{Hub: hub})
	env := wireTestHandler(t, wrapped, testHandlerOptions{})
	h, e := env.Handler, env.Echo
	h.SetRemote(hub, nil)
	srv, _, owner := fakeRemoteOV(t, "secret")
	project := &models.Project{Name: "Remote destination", RepoPath: t.TempDir()}
	require.NoError(t, owner.remoteExecutor.Stores.Projects.Create(ctx, project))
	lm := &models.LLMConfig{Name: "Only on desktop", Provider: models.ProviderOpenAI, Model: "gpt-6.1-sol"}
	rm := &models.LLMConfig{Name: "Only on remote", Provider: models.ProviderOpenAI, Model: lm.Model}
	require.NoError(t, local.Stores.LLMConfigs.Create(ctx, lm))
	require.NoError(t, owner.remoteExecutor.Stores.LLMConfigs.Create(ctx, rm))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Remote 1"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return len(hub.Servers(models.BootstrapUserID)) == 1 }, 5*time.Second, 20*time.Millisecond)
	sid := savedServerID(t, h)
	require.Eventually(t, func() bool { return hub.Get(models.BootstrapUserID, sid).Connected() }, 5*time.Second, 20*time.Millisecond)
	get := func(id string) *httptest.ResponseRecorder {
		r := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/tasks/new?model_options=1&project_id="+url.QueryEscape(id), nil)
		e.ServeHTTP(r, req)
		return r
	}
	localAgent := &models.Agent{Name: "Local selectable agent", Key: "local-agent", Scope: models.AgentScopeGlobal, Enabled: true, SelectableAsPrimary: true}
	remoteAgent := &models.Agent{Name: "Remote selectable agent", Key: "remote-agent", Scope: models.AgentScopeGlobal, Enabled: true, SelectableAsPrimary: true}
	require.NoError(t, local.Stores.Agents.Create(ctx, localAgent))
	require.NoError(t, owner.remoteExecutor.Stores.Agents.Create(ctx, remoteAgent))
	h.SetAgentRepo(wrapped.Agents)
	owner.SetAgentRepo(owner.remoteExecutor.Stores.Agents)
	getAgents := func(id string) *httptest.ResponseRecorder {
		r := httptest.NewRecorder()
		e.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/tasks/new?agent_options=1&project_id="+url.QueryEscape(id), nil))
		return r
	}
	ar := getAgents(remoteid.ID(sid, project.ID))
	require.Equal(t, http.StatusOK, ar.Code, ar.Body.String())
	require.Contains(t, ar.Body.String(), remoteid.ID(sid, remoteAgent.ID))
	require.NotContains(t, ar.Body.String(), localAgent.Name)
	ar = getAgents("default")
	require.Equal(t, http.StatusOK, ar.Code, ar.Body.String())
	require.Contains(t, ar.Body.String(), localAgent.Name)
	require.NotContains(t, ar.Body.String(), remoteAgent.Name)
	r := get(remoteid.ID(sid, project.ID))
	require.Equal(t, http.StatusOK, r.Code, r.Body.String())
	require.Contains(t, r.Body.String(), rm.Name)
	require.Contains(t, r.Body.String(), remoteid.ID(sid, rm.ID))
	require.NotContains(t, r.Body.String(), lm.Name)
	require.NotContains(t, r.Body.String(), "task-detail-content")
	r = get("default")
	require.Equal(t, http.StatusOK, r.Code, r.Body.String())
	require.Contains(t, r.Body.String(), lm.Name)
	require.NotContains(t, r.Body.String(), rm.Name)

	getCatalog := func(server, project string) *httptest.ResponseRecorder {
		r := httptest.NewRecorder()
		query := url.Values{"server_id": {server}}
		if project != "" {
			query.Set("project_id", project)
		}
		e.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/conversation/model-options?"+query.Encode(), nil))
		return r
	}
	for _, projectID := range []string{"", remoteid.ID(sid, project.ID)} {
		r = getCatalog(sid, projectID)
		require.Equal(t, http.StatusOK, r.Code, r.Body.String())
		require.Contains(t, r.Body.String(), remoteid.ID(sid, rm.ID))
		require.NotContains(t, r.Body.String(), lm.Name)
	}
	r = getCatalog("local", "")
	require.Equal(t, http.StatusOK, r.Code, r.Body.String())
	require.Contains(t, r.Body.String(), lm.Name)
	require.NotContains(t, r.Body.String(), rm.Name)
	// Existing remote tasks save their own settings on the peer. Only the hub
	// remembers the selection, under this signed-in user's remote server key.
	task := createTask(t, owner, project.ID, "Remote preference", backlog)
	endpoint := "/conversation/model-settings?project_id=" + remoteid.ID(sid, project.ID) + "&task_id=" + remoteid.ID(sid, task.ID)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, endpoint, url.Values{"agent_id": {remoteid.ID(sid, rm.ID)}, "remember_model": {"true"}, "remember_effort": {"true"}, "reasoning_effort": {"high"}}))
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	stored, err := owner.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, &rm.ID, stored.AgentID)
	// A remote picker receives its catalog via the same browser socket, with
	// the hub's preferences. Provider changes travel back through the peer hub.
	e.GET("/events/ws", h.LiveWebSocket)
	browser := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { e.ServeHTTP(w, signedIn(r)) }))
	defer browser.Close()
	client := dialLive(t, browser.URL)
	localTask := createTask(t, h, "default", "Pending move", backlog)
	pref := liveCommand{ID: "ui-1", Mode: "server_preference", Fields: url.Values{"user": {models.BootstrapUserID}, "task_id": {localTask.ID}, "destination": {sid}}}
	otherWindow := dialLive(t, browser.URL)
	otherWindow.send(t, liveCommand{Op: "server_catalog", ID: "peer"})
	otherWindow.next(t, "peer", "server_catalog")
	client.ui(t, pref, 204)
	otherWindow.next(t, "peer", "server_preferences_changed")
	read := liveCommand{ID: "ui-1", Mode: "server_preferences", Fields: url.Values{"task_id": {localTask.ID}}}
	require.Equal(t, sid, otherWindow.ui(t, read, 200).(map[string]any)[localTask.ID])
	for _, key := range []string{localTask.ID, ""} {
		value, err := h.settingsRepo.Get(ctx, taskServerKey(ctx, key))
		require.NoError(t, err)
		require.Equal(t, sid, value)
	}
	checkPicker := func(id, dest string) {
		view := httptest.NewRecorder()
		e.ServeHTTP(view, serversRequest(http.MethodGet, "/tasks/"+id+"?tab=chat", nil))
		require.Equal(t, 200, view.Code)
		require.Contains(t, view.Body.String(), `data-task-server-switch data-preferred-server="`+dest+`"`)
	}
	checkPicker(localTask.ID, sid)
	pref.ID = "ui-2"
	pref.Fields.Set("destination", "local")
	client.ui(t, pref, 204)
	value, err := h.settingsRepo.Get(ctx, taskServerKey(ctx, localTask.ID))
	require.NoError(t, err)
	require.Empty(t, value)
	checkPicker(localTask.ID, "")
	pref.ID = "ui-3"
	pref.Fields.Set("task_id", remoteid.ID(sid, task.ID))
	client.ui(t, pref, 204)
	value, err = h.settingsRepo.Get(ctx, taskServerKey(ctx, remoteid.ID(sid, task.ID)))
	require.NoError(t, err)
	require.Equal(t, "local", value)
	checkPicker(remoteid.ID(sid, task.ID), "local")
	pref.ID = "ui-4"
	pref.Fields.Set("user", "other")
	client.ui(t, pref, 400)
	client.send(t, liveCommand{Op: "task_catalog", ID: "task_catalog", ServerID: sid})
	snapshot := client.next(t, "task_catalog", "task_catalog").Data.(map[string]any)
	require.Contains(t, catalogJSON(t, snapshot), remoteid.ID(sid, rm.ID))
	require.NotContains(t, catalogJSON(t, snapshot), lm.Name)
	require.Contains(t, snapshot["options"], "high")
	require.Equal(t, remoteid.ID(sid, rm.ID), snapshot["selected"])
	require.Equal(t, "default", taskCatalogSnapshot(t, e, "default", "")["selected"])
	added := &models.LLMConfig{Name: "Discovered later", Provider: models.ProviderOpenAI, Model: "gpt-5.5"}
	require.NoError(t, owner.remoteExecutor.Stores.LLMConfigs.Create(ctx, added))
	owner.broadcastProviderCatalog()
	require.Contains(t, catalogJSON(t, client.next(t, "task_catalog", "task_catalog").Data.(map[string]any)), remoteid.ID(sid, added.ID))
	save := &liveModelSave{User: models.BootstrapUserID, RememberEffort: true}
	save.AgentID, save.Effort = remoteid.ID(sid, rm.ID), "medium"
	client.send(t, liveCommand{Op: "task_model_save", ID: "remote-model", ServerID: sid, ProjectID: remoteid.ID(sid, project.ID), TaskID: remoteid.ID(sid, task.ID), ModelSave: save})
	require.Equal(t, true, client.next(t, "remote-model", "task_model_saved").Data.(map[string]any)["ok"])
	updated, err := owner.taskRepo.TaskModelSettings(ctx, task.ID, rm.ID)
	require.NoError(t, err)
	require.Equal(t, "medium", updated.Effort)
	boardTask, err := h.taskSvc.BoardTask(ctx, remoteid.ID(sid, project.ID), remoteid.ID(sid, task.ID))
	require.NoError(t, err)
	require.NotNil(t, boardTask)
	require.Equal(t, "medium", boardTask.BoardModelEffort)
	client.send(t, liveCommand{Op: "server_catalog", ID: "destinations"})
	catalog := func() any { return client.next(t, "destinations", "server_catalog").Data.(map[string]any)["servers"] }
	require.Equal(t, []any{map[string]any{"id": sid, "name": "Remote 1"}}, catalog())
	peer, err := owner.settingsRepo.Get(ctx, taskModelKey(""))
	require.NoError(t, err)
	require.Empty(t, peer)
	hub.Close(models.BootstrapUserID, sid)
	h.remoteSessions.serverChanged(models.BootstrapUserID, sid)
	require.Empty(t, catalog())
	client.conn.CloseNow()
	r = getCatalog(sid, "")
	require.NotEqual(t, http.StatusOK, r.Code)
	require.NotContains(t, r.Body.String(), lm.Name)

	ar = getAgents(remoteid.ID(sid, project.ID))
	require.NotEqual(t, http.StatusOK, ar.Code)
	require.NotContains(t, ar.Body.String(), localAgent.Name)
	r = get(remoteid.ID(sid, project.ID))
	require.NotEqual(t, http.StatusOK, r.Code)
	require.NotContains(t, r.Body.String(), lm.Name)
}
