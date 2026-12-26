package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
)

// switchableRemote fronts a fake remote OV with a proxy that can be taken
// offline, which also cuts its open sockets.
type switchableRemote struct {
	*httptest.Server
	offline atomic.Bool
	hang    atomic.Bool
	mu      sync.Mutex
	conns   map[*http.Request]context.CancelFunc
}

func newSwitchableRemote(t *testing.T, target string) *switchableRemote {
	t.Helper()
	u, err := url.Parse(target)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(u)
	s := &switchableRemote{conns: map[*http.Request]context.CancelFunc{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.hang.Load() {
			<-r.Context().Done()
			return
		}
		if s.offline.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		s.mu.Lock()
		s.conns[r] = cancel
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.conns, r)
			s.mu.Unlock()
			cancel()
		}()
		proxy.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *switchableRemote) setOffline(off bool) {
	s.offline.Store(off)
	if !off {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cancel := range s.conns {
		cancel()
	}
	s.Server.CloseClientConnections()
}

func TestSharedProjectTabSurvivesOfflineMachine(t *testing.T) {
	h, e := setupHubHandler(t)
	backend, _, owner := fakeRemoteOV(t, "secret")
	box := newSwitchableRemote(t, backend.URL)
	const repo = "https://github.com/acme/foo.git"

	localProject := createProject(t, h, "Foo")
	setRepoURL(t, h, localProject.ID, repo)
	createTask(t, h, localProject.ID, "Local shared task")
	remoteProject := createProject(t, owner, "Foo")
	setRepoURL(t, owner, remoteProject.ID, repo)
	createTask(t, owner, remoteProject.ID, "Remote shared task")

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box"}, "url": {box.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	ctx := targetOwnerContext(t)
	require.Eventually(t, func() bool { return len(h.sharedProjects(ctx, h.remoteServerGroups(ctx))) == 1 }, 5*time.Second, 50*time.Millisecond)
	sharedID := h.sharedProjects(ctx, h.remoteServerGroups(ctx))[0].ID

	get := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(httptest.NewRequest(http.MethodGet, target, nil)))
		return rec
	}
	pin := func() string {
		req := httptest.NewRequest(http.MethodPost, "/ui/preferences", strings.NewReader(`{"pinned_project_ids":["`+sharedID+`"]}`))
		rec := httptest.NewRecorder()
		ec := echo.New()
		c := ec.NewContext(signedIn(req), rec)
		require.NoError(t, h.SaveUIPreferences(c))
		got, err := h.settingsRepo.Get(ctx, uiPreferencePinnedProjectIDsKey)
		require.NoError(t, err)
		return got
	}
	require.Equal(t, `["`+sharedID+`"]`, pin())

	box.setOffline(true)
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(ctx)) == 0 }, 10*time.Second, 50*time.Millisecond, "Box should count as offline")

	remoteID := remoteid.ID(savedServerID(t, h), remoteProject.ID)
	for _, option := range []string{"model_options", "agent_options"} {
		for _, htmx := range []bool{false, true} {
			request := signedIn(httptest.NewRequest(http.MethodGet, "/tasks/new?"+option+"=1&project_id="+remoteID, nil))
			if htmx {
				request.Header.Set("HX-Request", "true")
			}
			response := httptest.NewRecorder()
			e.ServeHTTP(response, request)
			require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
			require.Empty(t, response.Header().Get("Location"), "destination options must never redirect to Local")
		}
	}
	for _, path := range []string{"/tasks", "/tasks/new"} {
		page := get(path + "?project_id=" + remoteID)
		require.Equal(t, http.StatusFound, page.Code, page.Body.String())
		require.Equal(t, path+"?project_id="+localProject.ID, page.Header().Get("Location"))
	}
	request := signedIn(httptest.NewRequest(http.MethodGet, "/tasks/sidebar?project_id="+remoteID, nil))
	request.Header.Set("HX-Request", "true")
	sidebar := httptest.NewRecorder()
	e.ServeHTTP(sidebar, request)
	require.Equal(t, http.StatusOK, sidebar.Code)
	require.Contains(t, sidebar.Body.String(), "Local shared task")
	require.NotContains(t, sidebar.Body.String(), "Connecting to")

	redirect := get("/tasks?project_id=" + sharedID)
	require.Equal(t, http.StatusFound, redirect.Code, "with one copy left the tab shows that copy")
	require.Equal(t, "/tasks?project_id="+localProject.ID, redirect.Header().Get("Location"))
	require.Equal(t, `["`+sharedID+`"]`, pin(), "the pin stays while one copy is reachable")

	page := get("/tasks?project_id=" + localProject.ID)
	require.Equal(t, http.StatusOK, page.Code)
	body := page.Body.String()
	require.Contains(t, body, "Local shared task")
	require.NotContains(t, body, "Remote shared task")
	require.Contains(t, body, `data-pinned-projects="[&#34;`+sharedID+`&#34;]"`, "the open tab is still listed")
	require.Contains(t, body, `data-project-tab="`+sharedID+`"`)
	require.Contains(t, body, `aria-selected="true" tabindex="0" data-project-tab="`+sharedID+`"`, "the local copy's page selects the repository tab")
	require.NotContains(t, body, "data-shared-project-group", "+ list offers no combined entry with one copy")
	require.Equal(t, 1, strings.Count(body, `data-searchable-selector-id="`+localProject.ID+`"`), "+ lists Foo once")

	box.setOffline(false)
	require.Eventually(t, func() bool {
		return strings.Contains(get("/tasks?project_id="+sharedID).Body.String(), "Remote shared task")
	}, 20*time.Second, 100*time.Millisecond, "Box's tasks come back in the same tab")

	require.Equal(t, http.StatusNotFound, get("/tasks?project_id="+models.SharedProjectID("github.com/nobody/none")).Code)
}

func TestSharedProjectGoneWhenNoCopyIsReachable(t *testing.T) {
	h, e := setupHubHandler(t)
	p := createProject(t, h, "Foo")
	setRepoURL(t, h, p.ID, "https://github.com/acme/foo.git")
	groups := h.repoGroups(targetOwnerContext(t), nil)
	require.Len(t, groups, 1)
	require.False(t, groups[0].Combined())
	id := groups[0].ID

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, signedIn(httptest.NewRequest(http.MethodGet, "/tasks?project_id="+id, nil)))
	require.Equal(t, http.StatusFound, rec.Code, "a one-copy repository link opens that copy")
	require.Equal(t, "/tasks?project_id="+p.ID, rec.Header().Get("Location"))

	setRepoURL(t, h, p.ID, "")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, signedIn(httptest.NewRequest(http.MethodGet, "/tasks?project_id="+id, nil)))
	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestLivePagesHearWhenRemoteServerChanges(t *testing.T) {
	h, e := setupHubHandler(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})))
	}))
	t.Cleanup(server.Close)
	client := dialLive(t, server.URL)
	h.remoteSessions.serverChanged(models.BootstrapUserID, "box")
	data := client.next(t, "", "servers_changed").Data.(map[string]any)
	require.Equal(t, true, data["board_refresh"])
	require.Contains(t, data, "statuses")
}

func TestBoxOnlyTabWaitsForItsServer(t *testing.T) {
	h, e := setupHubHandler(t)
	backend, _, owner := fakeRemoteOV(t, "secret")
	box := newSwitchableRemote(t, backend.URL)
	remoteProject := createProject(t, owner, "Foo")
	createTask(t, owner, remoteProject.ID, "Remote task")
	local := createProject(t, h, "Bar")

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box"}, "url": {box.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	foo := remoteid.ID(savedServerID(t, h), remoteProject.ID)

	ctx := targetOwnerContext(t)
	get := func(target string) *httptest.ResponseRecorder {
		req := signedIn(httptest.NewRequest(http.MethodGet, target, nil))
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	catalog := func() string { return get("/ui/project-catalog?current=" + foo).Body.String() }
	require.Eventually(t, func() bool { return strings.Contains(catalog(), `value="`+foo+`"`) }, 5*time.Second, 50*time.Millisecond)
	body := catalog()
	require.Contains(t, body, `value="`+local.ID+`"`)
	require.Contains(t, body, `data-searchable-selector-id="`+foo+`"`, "+ list offers Box's Foo")
	require.Contains(t, body, `id="project-catalog-shared"`)

	pin := func(ids string) string {
		req := httptest.NewRequest(http.MethodPost, "/ui/preferences", strings.NewReader(`{"pinned_project_ids":`+ids+`}`))
		c := echo.New().NewContext(signedIn(req), httptest.NewRecorder())
		require.NoError(t, h.SaveUIPreferences(c))
		got, err := h.settingsRepo.Get(ctx, uiPreferencePinnedProjectIDsKey)
		require.NoError(t, err)
		return got
	}
	both := `["` + foo + `","` + local.ID + `"]`
	require.Equal(t, both, pin(both))

	box.setOffline(true)
	require.Eventually(t, func() bool { return !strings.Contains(catalog(), `value="`+foo+`"`) }, 10*time.Second, 50*time.Millisecond, "+ list drops Box's Foo while Box is down")
	require.Equal(t, both, pin(both), "Box's tab is kept while Box is down")

	page := get("/tasks?project_id=" + foo)
	require.Equal(t, http.StatusOK, page.Code, "Box's tab waits instead of redirecting")
	require.Contains(t, page.Body.String(), "data-server-waiting")
	require.Contains(t, page.Body.String(), `data-pinned-projects="[&#34;`+foo+`&#34;,&#34;`+local.ID+`&#34;]"`)

	box.setOffline(false)
	require.Eventually(t, func() bool {
		return strings.Contains(get("/tasks?project_id="+foo).Body.String(), "Remote task")
	}, 20*time.Second, 100*time.Millisecond, "Box's tab loads once Box is back")
	require.Contains(t, catalog(), `value="`+foo+`"`)
}

func TestFirstPagesDoNotWaitForSavedServers(t *testing.T) {
	h, e := setupHubHandler(t)
	backend, _, owner := fakeRemoteOV(t, "secret")
	box := newSwitchableRemote(t, backend.URL)
	const repo = "https://github.com/acme/foo.git"
	local := createProject(t, h, "Foo")
	setRepoURL(t, h, local.ID, repo)
	createTask(t, h, local.ID, "Local task")
	remoteProject := createProject(t, owner, "Foo")
	setRepoURL(t, owner, remoteProject.ID, repo)
	remoteOnly := createProject(t, owner, "Bar")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box"}, "url": {box.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	server := savedServerID(t, h)
	ctx := targetOwnerContext(t)
	require.Eventually(t, func() bool { return len(h.sharedProjects(ctx, h.remoteServerGroups(ctx))) == 1 }, 5*time.Second, 50*time.Millisecond)
	sharedID := h.sharedProjects(ctx, h.remoteServerGroups(ctx))[0].ID

	// Simulate a restart while Box accepts connections but never answers.
	h.remoteHub().Close(models.BootstrapUserID, server)
	h.remoteSessions.Lock()
	delete(h.remoteSessions.entries, remoteSessionKey{userID: models.BootstrapUserID, serverID: server})
	h.remoteSessions.Unlock()
	box.hang.Store(true)
	restoreCtx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	h.StartRemoteRestore(restoreCtx)
	require.True(t, h.restoring())

	get := func(target string) *httptest.ResponseRecorder {
		t.Helper()
		req := signedIn(httptest.NewRequest(http.MethodGet, target, nil))
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		start := time.Now()
		e.ServeHTTP(rec, req)
		require.Less(t, time.Since(start), time.Second, target)
		return rec
	}
	page := get("/tasks?project_id=" + local.ID)
	require.Equal(t, http.StatusOK, page.Code)
	require.Contains(t, page.Body.String(), "Local task")

	page = get("/tasks?project_id=" + remoteid.ID(server, remoteOnly.ID))
	require.Equal(t, http.StatusOK, page.Code)
	require.Contains(t, page.Body.String(), "data-server-waiting")

	page = get("/tasks?project_id=" + sharedID)
	require.Equal(t, http.StatusFound, page.Code, "the repository tab opens the local copy")
	require.Equal(t, "/tasks?project_id="+local.ID, page.Header().Get("Location"))
	require.True(t, h.restoring(), "Box is still being restored")
}

func TestServersPageShowsOfflineWhenConnectionIsDown(t *testing.T) {
	h, e := setupHubHandler(t)
	backend, _, _ := fakeRemoteOV(t, "secret")
	box := newSwitchableRemote(t, backend.URL)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box"}, "url": {box.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	status := func() string {
		servers, err := h.serverViews(ctx)
		require.NoError(t, err)
		require.Len(t, servers, 1)
		return servers[0].Status
	}
	require.Eventually(t, func() bool { return status() == pages.ServerStatusConnected }, 5*time.Second, 50*time.Millisecond)
	box.setOffline(true)
	require.Eventually(t, func() bool { return status() == pages.ServerStatusOffline }, 10*time.Second, 50*time.Millisecond)
	box.setOffline(false)
	require.Eventually(t, func() bool { return status() == pages.ServerStatusConnected }, 20*time.Second, 100*time.Millisecond)
}

func TestSharedLiveEventsFlowWhileCopiesReload(t *testing.T) {
	h, e := setupHubHandler(t)
	h.broadcaster = events.NewBroadcaster()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.ServeHTTP(w, signedIn(r))
	}))
	t.Cleanup(server.Close)
	a := createProject(t, h, "Foo")
	b := createProject(t, h, "Foo")
	setRepoURL(t, h, a.ID, "https://github.com/acme/foo.git")
	setRepoURL(t, h, b.ID, "https://github.com/acme/foo.git")
	sharedID := models.SharedProjectID("github.com/acme/foo")

	release := make(chan struct{})
	reloads := make(chan struct{}, 4)
	load := liveMembers
	liveMembers = func(ctx context.Context, h *Handler, projectID string) map[string]bool {
		select {
		case reloads <- struct{}{}:
		default:
		}
		if len(reloads) > 1 {
			<-release
		}
		return load(ctx, h, projectID)
	}

	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "live", ProjectID: sharedID})
	client.next(t, "live", "subscribed")

	h.remoteSessions.serverChanged(models.BootstrapUserID, "box")
	require.Eventually(t, func() bool { return len(reloads) == 2 }, 5*time.Second, 10*time.Millisecond, "reload started")
	for i := 0; i < 30; i++ {
		h.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: a.ID, TaskID: fmt.Sprint(i)})
		f := client.next(t, "live", string(events.TaskStatusChanged))
		require.Contains(t, string(mustJSON(t, f.Data)), `"task_id":"`+fmt.Sprint(i)+`"`, "event delivered during the reload")
	}
	close(release)
	client.conn.CloseNow()
	server.Close()
	require.Eventually(t, func() bool { return h.liveSubscriptionCount.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
	liveMembers = load
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return data
}

func TestSavedSharedProjectWaitsForItsOnlyServer(t *testing.T) {
	h, e := setupHubHandler(t)
	backend, _, owner := fakeRemoteOV(t, "secret")
	box := newSwitchableRemote(t, backend.URL)
	remoteProject := createProject(t, owner, "Foo")
	setRepoURL(t, owner, remoteProject.ID, "https://github.com/acme/foo.git")
	createTask(t, owner, remoteProject.ID, "Remote task")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box"}, "url": {box.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	ctx := targetOwnerContext(t)
	require.Eventually(t, func() bool { return len(h.repoGroups(ctx, h.remoteServerGroups(ctx))) == 1 }, 5*time.Second, 50*time.Millisecond)
	sharedID := models.SharedProjectID("github.com/acme/foo")
	require.NoError(t, h.settingsRepo.Set(ctx, uiPreferenceSelectedProjectIDKey, sharedID))

	get := func() *httptest.ResponseRecorder {
		req := signedIn(httptest.NewRequest(http.MethodGet, "/tasks", nil))
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	box.setOffline(true)
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(ctx)) == 0 }, 10*time.Second, 50*time.Millisecond)
	serverID := savedServerID(t, h)
	availability := h.workspaceAvailability(ctx, h.remoteServerGroups(ctx))
	require.Contains(t, availability.WaitingServers, serverID)
	require.True(t, availability.RepositoriesPending)
	page := get()
	require.Equal(t, http.StatusOK, page.Code, "the saved repository waits instead of 404")
	require.Contains(t, page.Body.String(), "data-server-waiting")
	require.Contains(t, page.Body.String(), "Connecting to Box")

	nav := httptest.NewRecorder()
	e.ServeHTTP(nav, serversRequest(http.MethodGet, "/plugin-pages/nav?project_id="+sharedID, nil))
	require.Equal(t, http.StatusOK, nav.Code)
	require.Empty(t, nav.Header().Get("HX-Redirect"))
	require.Empty(t, nav.Body.String(), "the sidebar must not receive the workspace waiting screen")

	box.setOffline(false)
	require.Eventually(t, func() bool {
		rec := get()
		return rec.Code == http.StatusFound && rec.Header().Get("Location") == "/tasks?project_id="+remoteid.ID(savedServerID(t, h), remoteProject.ID)
	}, 20*time.Second, 100*time.Millisecond, "the repository opens Box's copy once Box is back")

	// Routing may resume from a cached list before the fresh snapshot arrives.
	require.Eventually(t, func() bool {
		availability := h.workspaceAvailability(ctx, h.remoteServerGroups(ctx))
		return availability != nil && len(availability.WaitingServers) == 0 && !availability.RepositoriesPending
	}, 5*time.Second, 50*time.Millisecond, "fresh server catalog should finish workspace recovery")

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodDelete, "/servers/"+serverID, nil))
	availability = h.workspaceAvailability(ctx, h.remoteServerGroups(ctx))
	require.Empty(t, availability.WaitingServers)
	require.False(t, availability.RepositoriesPending)
	missing := httptest.NewRequest(http.MethodGet, "/tasks?project_id="+models.SharedProjectID("github.com/nobody/none"), nil)
	missing.Header.Set("Accept", "text/html")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, signedIn(missing))
	require.Equal(t, http.StatusNotFound, rec.Code, "with every server connected an unknown repository is not found")
}

func TestSharedProjectOfflineFallbackUsesRemainingRemoteModels(t *testing.T) {
	h, e := setupHubHandler(t)
	backend, _, owner := fakeRemoteOV(t, "secret")
	box := newSwitchableRemote(t, backend.URL)
	p := createProject(t, owner, "Foo")
	setRepoURL(t, owner, p.ID, "https://github.com/acme/fallback.git")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"A"}, "url": {box.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code)
	sid := savedServerID(t, h)
	backend2, _, owner2 := fakeRemoteOV(t, "secret")
	p2 := createProject(t, owner2, "Foo")
	setRepoURL(t, owner2, p2.ID, "https://github.com/acme/fallback.git")
	model := createAgent(t, owner2.llmConfigRepo)
	localModel := createAgent(t, h.llmConfigRepo)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"B"}, "url": {backend2.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code)
	ctx := targetOwnerContext(t)
	require.Eventually(t, func() bool { return len(h.sharedProjects(ctx, h.remoteServerGroups(ctx))) == 1 }, 5*time.Second, 20*time.Millisecond)
	box.setOffline(true)
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(ctx)) == 1 }, 10*time.Second, 20*time.Millisecond)
	target := h.offlineWorkspace(ctx, sid, remoteid.ID(sid, p.ID))
	require.NotEmpty(t, target)
	targetServer, ok := remoteid.ServerOf(target)
	require.True(t, ok)
	require.NotEqual(t, sid, targetServer)
	require.Equal(t, remoteid.ID(targetServer, p2.ID), target)
	request := signedIn(httptest.NewRequest(http.MethodGet, "/tasks/new?project_id="+remoteid.ID(sid, p.ID), nil))
	request.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, request)
	require.Equal(t, 200, rec.Code)
	options := newTaskCatalogHTML(t, h, e, rec.Body.String(), target)
	require.Contains(t, options, remoteid.ID(targetServer, model.ID), "remaining remote's model must be present")
	require.NotContains(t, options, localModel.ID, "local models must not leak into the remote catalog")
	require.NotContains(t, rec.Body.String(), localModel.ID, "local models must not leak into the remote form")
}

func TestSharedLiveDeliversChatInputRequestsFromMemberProjects(t *testing.T) {
	h, e := setupHubHandler(t)
	h.chatBroadcaster = events.NewChatBroadcaster()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.ServeHTTP(w, signedIn(r))
	}))
	t.Cleanup(server.Close)
	a := createProject(t, h, "Foo local")
	b := createProject(t, h, "Foo copy")
	other := createProject(t, h, "Unrelated")
	for _, id := range []string{a.ID, b.ID} {
		setRepoURL(t, h, id, "https://github.com/acme/foo.git")
	}
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "live", ProjectID: models.SharedProjectID("github.com/acme/foo")})
	client.next(t, "live", "subscribed")

	for _, eventType := range []events.ChatEventType{events.ChatUserInputRequested, events.ChatUserInputResolved} {
		// An unrelated event must not leak through the aggregate subscription.
		h.chatBroadcaster.Publish(events.ChatEvent{Type: eventType, ProjectID: other.ID})
		for _, projectID := range []string{a.ID, b.ID} {
			h.chatBroadcaster.Publish(events.ChatEvent{Type: eventType, ProjectID: projectID, ExecID: "exec-question", InputRequest: &events.ChatInputRequestEvent{ID: "question", Completed: eventType == events.ChatUserInputResolved}})
			frame := client.next(t, "live", string(eventType))
			data := frame.Data.(map[string]any)
			require.Equal(t, projectID, data["project_id"])
			require.Equal(t, "question", data["input_request"].(map[string]any)["id"])
		}
	}
}
