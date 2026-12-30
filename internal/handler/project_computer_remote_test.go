package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

// A desktop uses Remote 1's project computer: settings, status, buttons, live
// status and the screen all come from Remote 1.
func TestRemoteProjectComputerRunsOnRemote(t *testing.T) {
	ctx, cancel := context.WithTimeout(targetOwnerContext(t), 20*time.Second)
	defer cancel()
	screen := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"binary"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			kind, data, err := conn.Read(ctx)
			if err != nil || conn.Write(ctx, kind, append([]byte("echo:"), data...)) != nil {
				return
			}
		}
	}))
	defer screen.Close()

	h, e := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.computerSvc = service.NewProjectComputerService(owner.projectRepo, liveComputerFixture{service.ComputerConnection{Endpoint: screen.URL, Token: "test"}})
	project := createProject(t, owner, "Project 1")
	require.NoError(t, owner.projectRepo.Computers().Configure(ctx, project.ID, "local"))
	require.NoError(t, owner.computerSvc.SetEnabled(ctx, project.ID, true))

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Remote 1"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	server := savedServerID(t, h)
	require.Eventually(t, func() bool {
		return h.remoteSignedIn(ctx, server) && !h.remoteDown(ctx, server)
	}, 5*time.Second, 50*time.Millisecond)
	remoteProject := remoteid.ID(server, project.ID)

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodGet, "/projects/"+remoteProject+"/edit", nil).WithContext(models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, IsServerAdmin: true})))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Regexp(t, `name="computer_enabled"[^>]*checked`, rec.Body.String())

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodGet, "/projects/"+remoteProject+"/computer", nil))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodGet, "/projects/"+remoteid.ID(server, "missing")+"/computer", nil))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodGet, "/projects/"+remoteProject+"/computer/status", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"enabled":true}`, rec.Body.String())

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/projects/"+remoteProject+"/computer/time-zone", url.Values{"time_zone": {"Europe/Paris"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	state, err := owner.computerSvc.Get(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, "Europe/Paris", state.TimeZone)

	desktop := httptest.NewServer(e)
	defer desktop.Close()
	ws := strings.Replace(desktop.URL, "http", "ws", 1)
	live, _, err := websocket.Dial(ctx, ws+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {desktop.URL}}})
	require.NoError(t, err)
	defer live.CloseNow()
	require.NoError(t, wsjson.Write(ctx, live, liveCommand{Op: "computer", ID: "c1", ProjectID: remoteProject, ViewerID: "viewer-1"}))
	for {
		var frame struct {
			ID, Event string
			Data      map[string]any
		}
		require.NoError(t, wsjson.Read(ctx, live, &frame))
		if frame.ID != "c1" || frame.Event == "subscribed" {
			continue
		}
		require.Equal(t, "computer_status", frame.Event)
		require.Equal(t, remoteProject, frame.Data["project_id"])
		require.Equal(t, "Europe/Paris", frame.Data["time_zone"])
		require.NotContains(t, frame.Data, "stream_url")
		break
	}

	view, _, err := websocket.Dial(ctx, ws+"/projects/"+remoteProject+"/computer/stream/view", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {desktop.URL}}, Subprotocols: []string{"binary"}})
	require.NoError(t, err)
	defer view.CloseNow()
	require.NoError(t, view.Write(ctx, websocket.MessageBinary, []byte("ping")))
	_, data, err := view.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, "echo:ping", string(data))

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/projects/"+remoteProject+"/computer/disable", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	state, err = owner.computerSvc.Get(ctx, project.ID)
	require.NoError(t, err)
	require.False(t, state.Enabled)
}

// When the sign-in to Remote 1 expires, every computer request asks the user
// to sign in again instead of failing with a generic error.
func TestRemoteProjectComputerAsksToReconnectWhenSignedOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(targetOwnerContext(t), 20*time.Second)
	defer cancel()
	h, e := setupHubHandler(t)
	srv, revoked, owner := fakeRemoteOV(t, "secret")
	owner.computerSvc = service.NewProjectComputerService(owner.projectRepo, liveComputerFixture{})
	project := createProject(t, owner, "Project 1")

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Remote 1"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	server := savedServerID(t, h)
	require.Eventually(t, func() bool {
		return h.remoteSignedIn(ctx, server) && !h.remoteDown(ctx, server)
	}, 5*time.Second, 50*time.Millisecond)
	remoteProject := remoteid.ID(server, project.ID)
	reconnect := "/servers?reconnect=" + server

	// Remote 1 refuses the screen connection, so the desktop learns the sign-in expired.
	revoked.Store(true)
	desktop := httptest.NewServer(e)
	defer desktop.Close()
	ws := strings.Replace(desktop.URL, "http", "ws", 1)
	_, resp, err := websocket.Dial(ctx, ws+"/projects/"+remoteProject+"/computer/stream/view", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {desktop.URL}}, Subprotocols: []string{"binary"}})
	require.Error(t, err)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.False(t, h.remoteSignedIn(ctx, server))

	for _, req := range []*http.Request{
		serversRequest(http.MethodGet, "/projects/"+remoteProject+"/computer", nil),
		serversRequest(http.MethodPost, "/projects/"+remoteProject+"/computer/start", url.Values{}),
	} {
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, bootstrapRequest(req))
		require.Equal(t, http.StatusUnauthorized, rec.Code, req.URL.Path)
		require.Equal(t, reconnect, rec.Header().Get("HX-Redirect"), req.URL.Path)
	}

	teach := httptest.NewRequest(http.MethodPost, "/projects/"+remoteProject+"/computer/teach", strings.NewReader(`{"goal":"Open the site"}`))
	teach.Header.Set("Origin", "http://example.com")
	teach.Header.Set("Accept", "application/x-ndjson")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, teach)
	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), reconnect)

	live, _, err := websocket.Dial(ctx, ws+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {desktop.URL}}})
	require.NoError(t, err)
	defer live.CloseNow()
	require.NoError(t, wsjson.Write(ctx, live, liveCommand{Op: "computer", ID: "c1", ProjectID: remoteProject, ViewerID: "viewer-1"}))
	for {
		var frame struct {
			ID, Event string
			Data      map[string]any
		}
		require.NoError(t, wsjson.Read(ctx, live, &frame))
		if frame.ID != "c1" {
			continue
		}
		require.Equal(t, "error", frame.Event)
		require.Equal(t, reconnect, frame.Data["reconnect"])
		break
	}
}

func TestComputerSettingsIgnoresRemoteNavigationButRejectsRemoteSave(t *testing.T) {
	h, e := setupHubHandler(t)
	h.computerSvc = service.NewProjectComputerService(h.projectRepo, handlerComputerProvisioner{})
	local := createProject(t, h, "Local computer settings")
	remoteProject := remoteid.ID("abcdef0123456789", "project")
	for _, selection := range []string{remoteProject, models.SharedProjectID("example/repo")} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, serversRequest(method, "/settings/computer?project_id="+url.QueryEscape(selection), url.Values{"idle_minutes": {"88"}}))
			if method == http.MethodGet {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), local.Name)
				require.NotContains(t, rec.Body.String(), "value=\""+selection+"\"")
			} else {
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			}
		}
	}
	require.NoError(t, h.settingsRepo.Set(targetOwnerContext(t), uiPreferenceSelectedProjectIDKey, remoteProject))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodGet, "/settings/computer", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), local.Name)
	require.NotContains(t, rec.Body.String(), "value=\""+remoteProject+"\"")
}

func TestRemoteProjectEditUsesOwningServerPermissions(t *testing.T) {
	ctx := targetOwnerContext(t)
	hub, app := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.computerSvc = service.NewProjectComputerService(owner.projectRepo, liveComputerFixture{})
	stores := owner.remoteExecutor.Stores
	org := service.NewOrganizationService(stores.Organizations, "secret")
	owner.SetOrganizationService(org)
	owner.SetProjectAccessService(service.NewProjectAccessService(stores.ProjectAccess))
	require.NoError(t, org.Bootstrap(ctx, "alice", "alice-long-password", true))
	const alice = models.BootstrapUserID
	token, err := org.Invite(ctx, alice, "member")
	require.NoError(t, err)
	bob, err := org.Accept(ctx, token, "bob", "bob-long-password", "")
	require.NoError(t, err)
	require.NoError(t, org.Store.SetServerAdmin(ctx, alice, bob.UserID, true))
	project := createProject(t, owner, "Original")
	policy, err := stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), project.ID)
	require.NoError(t, err)
	policy.OwnerUserID = bob.UserID
	require.NoError(t, stores.ProjectAccess.Update(testOrgContext(t), alice, *policy))
	require.NoError(t, stores.ProjectAccess.SetMember(models.WithPrincipal(ctx, bob.Principal), bob.UserID, project.ID, alice, "maintainer"))
	require.NoError(t, owner.workerRepo.SetMaxWorkers(testOrgContext(t), 7))
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Remote"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	server := savedServerID(t, hub)
	require.Eventually(t, func() bool { return hub.remoteSignedIn(ctx, server) && !hub.remoteDown(ctx, server) }, 5*time.Second, 50*time.Millisecond)
	localStores := remote.Wrap(teststores.New(t).Stores, &remote.Router{Hub: hub.remoteHub()})
	hub.SetProjectAccessService(service.NewProjectAccessService(localStores.ProjectAccess))
	local := service.NewOrganizationService(localStores.Organizations, "local")
	hub.SetOrganizationService(local)
	path := "/projects/" + remoteid.ID(server, project.ID)
	limitPath := "/workers" + path + "/limit"
	request := func(method, target string, localAdmin bool, form url.Values) *httptest.ResponseRecorder {
		req := serversRequest(method, target, form).WithContext(models.WithPrincipal(ctx, models.Principal{UserID: alice, IsServerAdmin: localAdmin}))
		res := httptest.NewRecorder()
		app.ServeHTTP(res, req)
		return res
	}
	rec = request("GET", path+"/edit", false, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Regexp(t, `name="max_workers"[^>]*max="7"`, rec.Body.String())
	require.Contains(t, rec.Body.String(), `name="computer_setting_present"`)
	require.Equal(t, 404, request("GET", "/api/capacity/global", false, nil).Code)
	rec = request("POST", limitPath, false, url.Values{"max_workers": {"3"}})
	require.Equal(t, 200, rec.Code, rec.Body.String())
	rec = request("POST", path+"/computer/time-zone", false, url.Values{"time_zone": {"Europe/Paris"}})
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.NoError(t, local.Bootstrap(ctx, "", "", false))
	require.Equal(t, 200, request("GET", "/api/capacity/global", true, nil).Code)
	require.NoError(t, org.Store.SetServerAdmin(ctx, alice, alice, false))
	require.Equal(t, 404, request("POST", limitPath, true, url.Values{"max_workers": {"5"}}).Code)
	require.Equal(t, 404, request("POST", path+"/computer/time-zone", true, url.Values{"time_zone": {"UTC"}}).Code)
	state, err := owner.computerSvc.Get(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, "Europe/Paris", state.TimeZone)
	rec = request("GET", path+"/edit", true, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	for _, field := range []string{"max_workers", "computer_setting_present", "computer_enabled"} {
		require.NotRegexp(t, `<input[^>]*name="`+field+`"`, rec.Body.String())
	}
	rec = request("PUT", path, true, url.Values{"name": {"Renamed"}, "repo_source": {"local"}})
	require.Equal(t, 200, rec.Code, rec.Body.String())
	updated, err := owner.projectRepo.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, "Renamed", updated.Name)
	require.NotNil(t, updated.MaxWorkers)
	require.Equal(t, 3, *updated.MaxWorkers)
}

func TestRemoteProjectGitHubSelection(t *testing.T) {
	ctx := targetOwnerContext(t)
	hub, app := setupHubHandler(t)
	srv, _, host := fakeRemoteOV(t, "secret")
	stores := host.remoteExecutor.Stores
	db := stores.ChannelConnections.(interface {
		persistence.ChannelStore
		SaveGitHubCredential(context.Context, persistence.GitHubCredential) error
		SelectedGitHub(context.Context, string) (string, error)
	})
	github := service.NewGitHubService(stores.Settings, "", "", "", "")
	router := service.NewChannelMessageRouter(stores.ChannelTargets, stores.Settings)
	router.ConfigureConnections(db, nil, db.Authorize)
	router.OpenNative(nil, github, "")
	github.SetChannelMessageRouter(router)
	host.SetPersonalGitHubService(github)
	host.SetGitHubService(github)
	project := createProject(t, host, "Hosted project")
	project.RepoURL = "https://github.com/team/backend"
	for _, c := range []channel.Connection{
		{ID: persistence.NewID(), DisplayName: "Host token", Scope: "github.com", Config: `{"Named":1,"API":"https://api.github.com"}`},
		{ID: persistence.NewID(), DisplayName: "Host enterprise", Scope: "git.example.org", Config: `{"Named":1,"API":"https://git.example.org/api/v3"}`},
	} {
		c.OwnerKind, c.OwnerID, c.Enabled, c.Account = "user", models.BootstrapUserID, true, c.ID
		require.NoError(t, db.SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: c, Secret: "host-only-secret", AuthorEmail: "private@example.org", Default: c.Scope != "github.com"}))
	}
	var selected, other string
	for _, c := range github.GitHubChannels(ctx, project.ID) {
		if c.Default {
			other = c.ID
		} else {
			selected = c.ID
		}
	}
	require.NotEmpty(t, selected)
	require.NotEmpty(t, other)
	bound, err := github.SelectGitHubChannel(ctx, project.ID, "", selected, "")
	require.NoError(t, err)
	require.NoError(t, host.projectRepo.UpdateSettings(bound, project))
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("POST", "/servers", url.Values{"name": {"Remote"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code)
	server := savedServerID(t, hub)
	require.Eventually(t, func() bool { return hub.remoteSignedIn(ctx, server) && !hub.remoteDown(ctx, server) }, 5*time.Second, 50*time.Millisecond)
	path := "/projects/" + remoteid.ID(server, project.ID)
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("GET", path+"/edit", nil).WithContext(ctx))
	require.Equal(t, 200, rec.Code)
	body := rec.Body.String()
	require.Contains(t, body, `name="github_connection_id"`)
	require.Contains(t, body, `value="`+selected+`" selected`)
	require.Contains(t, body, `value="`+other+`"`)
	require.Contains(t, body, "Host enterprise")
	require.NotContains(t, body, "host-only-secret")
	require.NotContains(t, body, "private@example.org")
	form := url.Values{"name": {"Edited"}, "repo_source": {"github"}, "repo_url": {project.RepoURL}, "github_original_id": {selected}, "github_connection_id": {other}}
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("PUT", path, form).WithContext(ctx))
	require.Equal(t, 204, rec.Code, rec.Body.String())
	require.Contains(t, rec.Header().Get("HX-Trigger"), "different server")

	// Another tab saves a new selection while the original dialog stays open.
	newer := channel.Connection{ID: persistence.NewID(), DisplayName: "New token", Scope: "github.com", Config: `{"Named":1,"API":"https://api.github.com"}`, OwnerKind: "user", OwnerID: models.BootstrapUserID, Enabled: true}
	newer.Account = newer.ID
	require.NoError(t, db.SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: newer, Secret: "new-secret"}))
	changed, err := github.SelectGitHubChannel(ctx, project.ID, "", newer.ID, selected)
	require.NoError(t, err)
	require.NoError(t, host.projectRepo.UpdateSettings(changed, project))
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("PUT", path, form).WithContext(ctx))
	require.Equal(t, 204, rec.Code)
	require.Contains(t, rec.Header().Get("HX-Trigger"), "Reopen Project Settings")

	// Editing only the name should leave the newer selection alone.
	form.Set("github_connection_id", selected)
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("PUT", path, form).WithContext(ctx))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	saved, err := db.SelectedGitHub(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, newer.ID, saved)

	// Clearing a connection on a local checkout is an explicit, stale-checked edit.
	host.SetLocalRepoPathEnabled(true)
	form.Set("repo_source", "local")
	form.Set("repo_path", t.TempDir())
	form.Set("github_connection_id", "")
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("PUT", path, form).WithContext(ctx))
	require.Equal(t, 204, rec.Code)
	require.Contains(t, rec.Header().Get("HX-Trigger"), "Reopen Project Settings")
	form.Set("github_original_id", newer.ID)
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("PUT", path, form).WithContext(ctx))
	require.Equal(t, 200, rec.Code, rec.Header().Get("HX-Trigger"))
	saved, err = db.SelectedGitHub(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, saved)
	local, err := host.projectRepo.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, local.RepoURL)
	require.Equal(t, form.Get("repo_path"), local.RepoPath)

	// A dialog opened with None must not carry a newly assigned token to a different checkout.
	form.Set("github_original_id", "")
	changed, err = github.SelectGitHubChannel(ctx, project.ID, "", newer.ID, "")
	require.NoError(t, err)
	require.NoError(t, host.projectRepo.UpdateSettings(changed, local))
	form.Set("repo_path", t.TempDir())
	for _, picker := range []bool{true, false} {
		if !picker {
			form.Del("github_connection_id") // No connections were available when the form opened.
		}
		rec = httptest.NewRecorder()
		app.ServeHTTP(rec, serversRequest("PUT", path, form).WithContext(ctx))
		require.Equal(t, 204, rec.Code, rec.Body.String())
		require.Contains(t, rec.Header().Get("HX-Trigger"), "Reopen Project Settings")
	}
	current, err := host.projectRepo.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, local.RepoPath, current.RepoPath)
	saved, err = db.SelectedGitHub(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, newer.ID, saved)

	// A different user's private token is represented by the OV owner alone.
	org := service.NewOrganizationService(stores.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	bob, err := org.Accept(ctx, invite, "bob", "bob-long-password", "")
	require.NoError(t, err)
	require.NoError(t, stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, bob.UserID, "maintainer"))
	bobCtx := models.WithPrincipal(ctx, bob.Principal)
	private := newer
	private.ID = persistence.NewID()
	private.Account, private.OwnerID, private.DisplayName = private.ID, bob.UserID, "Private token name"
	require.NoError(t, db.SaveGitHubCredential(bobCtx, persistence.GitHubCredential{Connection: private, Secret: "bob-private-secret"}))
	var previous string
	for _, option := range github.GitHubChannels(bobCtx, project.ID) {
		if option.Selected {
			previous = option.ID
		}
	}
	changed, err = github.SelectGitHubChannel(bobCtx, project.ID, "", private.ID, previous)
	require.NoError(t, err)
	require.NoError(t, host.projectRepo.UpdateSettings(changed, current))
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("GET", path+"/edit", nil).WithContext(ctx))
	require.Equal(t, 200, rec.Code)
	body = rec.Body.String()
	require.Contains(t, body, "@bob")
	for _, hidden := range []string{private.ID, private.DisplayName, "bob-private-secret", "(disconnected)"} {
		require.NotContains(t, body, hidden)
	}
	match := regexp.MustCompile(`name="github_original_id" value="([^"]+)"`).FindStringSubmatch(body)
	require.Len(t, match, 2)
	require.Contains(t, body, `value="`+match[1]+`" selected disabled`)
	form.Set("github_original_id", match[1])
	form.Set("repo_path", current.RepoPath)
	form.Set("name", "Unrelated edit")
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("PUT", path, form).WithContext(ctx))
	require.Equal(t, 200, rec.Code, rec.Header().Get("HX-Trigger"))
	saved, err = db.SelectedGitHub(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, private.ID, saved)
	// Explicitly selecting None clears the private assignment, but cannot replay the stale edit.
	form.Set("github_connection_id", "")
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("PUT", path, form).WithContext(ctx))
	require.Equal(t, 200, rec.Code, rec.Header().Get("HX-Trigger"))
	saved, err = db.SelectedGitHub(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, saved)
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest("PUT", path, form).WithContext(ctx))
	require.Contains(t, rec.Header().Get("HX-Trigger"), "Reopen Project Settings")
}
