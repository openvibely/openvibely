package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/labstack/echo/v4"

	"github.com/openvibely/openvibely/internal/auth"
	customauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
)

type managedAccountTransport func(*http.Request) (*http.Response, error)

func (f managedAccountTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestManagedRemoteDiscoveryUsesAccountReferenceAndDisconnects(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	h, e, repo := setupTestHandler(t)
	owner := oauthActorContext(t.Context(), models.BootstrapUserID)
	cfg := &models.LLMConfig{Name: "OV account", Provider: models.ProviderOpenAICompatible, Model: "test"}
	managedinference.Configure(cfg)
	cfg.OAuthAccessToken = "ovi_access"
	cfg.OAuthRefreshToken = "account-refresh"
	cfg.OAuthExpiresAt = time.Now().Add(time.Hour).UnixMilli()
	cfg.CustomAuthStateJSON = customauth.MarshalState(customauth.State{WorkspaceActor: models.BootstrapUserID, Workspace: &customauth.Workspace{ID: "workspace-one", URL: "https://alice.openvibely.ai", Status: "ready"}})
	_, err := repo.CreateProviderConnection(owner, cfg, "OV account")
	require.NoError(t, err)
	cfg, err = repo.GetByID(owner, cfg.ID)
	require.NoError(t, err)
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	servers, err := h.loadSavedServers(t.Context())
	require.NoError(t, err)
	require.Len(t, servers, 1)
	server := servers[0]
	t.Cleanup(func() { h.remoteSessions.dropServer(t.Context(), server.ID) })
	require.Equal(t, accountRemoteAuth, server.AuthType)
	require.Equal(t, cfg.OAuthConnectionID, server.AccountConnectionID)
	raw, _ := json.Marshal(server)
	require.NotContains(t, string(raw), cfg.OAuthAccessToken)
	require.NotContains(t, string(raw), cfg.OAuthRefreshToken)
	require.NotNil(t, h.remoteSessions.get(models.BootstrapUserID, server.ID))
	header := http.Header{"Cookie": {"must-not-leak"}}
	require.NoError(t, h.managedRemoteHeader(server, models.DefaultOrgID)(t.Context(), header))
	require.Equal(t, "Bearer ovi_access", header.Get("Authorization"))
	require.Empty(t, header.Get("Cookie"))
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	again, err := h.loadSavedServers(t.Context())
	require.NoError(t, err)
	require.Len(t, again, 1)
	require.Equal(t, server.ID, again[0].ID)
	// Managed entries cannot be customized/deleted, but can be paused and
	// reconnected without changing their identity or dropping account tokens.
	request := func(method, path, actor string, form url.Values) *httptest.ResponseRecorder {
		req := serversRequest(method, path, form)
		req = req.WithContext(models.WithPrincipal(req.Context(), models.Principal{UserID: actor}))
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	edit := request(http.MethodPost, "/servers/"+server.ID, models.BootstrapUserID, url.Values{"name": {"Renamed"}, "url": {server.URL}, "enabled": {"true"}})
	require.Equal(t, http.StatusForbidden, edit.Code, edit.Body.String())
	deleted := request(http.MethodDelete, "/servers/"+server.ID, models.BootstrapUserID, nil)
	require.Equal(t, http.StatusForbidden, deleted.Code, deleted.Body.String())
	disconnected := request(http.MethodPost, "/servers/"+server.ID+"/disconnect", models.BootstrapUserID, nil)
	require.Equal(t, http.StatusOK, disconnected.Code, disconnected.Body.String())
	require.Contains(t, disconnected.Body.String(), ">Reconnect</button>")
	require.NotContains(t, disconnected.Body.String(), ">Edit</button>")
	require.NotContains(t, disconnected.Body.String(), ">Delete</button>")
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	paused, err := h.findSavedServer(t.Context(), server.ID)
	require.NoError(t, err)
	require.False(t, paused.Enabled)
	require.Equal(t, "Cloud", paused.Name)
	require.Nil(t, h.remoteSessions.get(models.BootstrapUserID, server.ID))
	forbidden := request(http.MethodPost, "/servers/"+server.ID+"/connect", "another-user", nil)
	require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, forbidden.Code)
	paused, err = h.findSavedServer(t.Context(), server.ID)
	require.NoError(t, err)
	require.False(t, paused.Enabled)
	connected := request(http.MethodPost, "/servers/"+server.ID+"/connect", models.BootstrapUserID, nil)
	require.Equal(t, http.StatusOK, connected.Code, connected.Body.String())
	require.Contains(t, connected.Body.String(), ">Disconnect</button>")
	require.NotContains(t, connected.Body.String(), ">Disconnected</span>")
	require.Contains(t, connected.Header().Get("HX-Trigger"), "Connecting to Cloud")
	require.NotContains(t, connected.Body.String(), ">Edit</button>")
	require.NotContains(t, connected.Body.String(), ">Delete</button>")
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	servers, err = h.loadSavedServers(t.Context())
	require.NoError(t, err)
	require.Len(t, servers, 1)
	require.Equal(t, server.ID, servers[0].ID)
	require.True(t, servers[0].Enabled)
	require.NotNil(t, h.remoteSessions.get(models.BootstrapUserID, server.ID))
	// Ordinary token rotation must be observed by the next request, without copying credentials.
	ok, err := repo.UpdateLinkedOAuthConnectionTokensIfRevision(owner, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider, "ovi_rotated", "refresh-rotated", cfg.OAuthExpiresAt)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, h.managedRemoteHeader(server, models.DefaultOrgID)(t.Context(), header))
	require.Equal(t, "Bearer ovi_rotated", header.Get("Authorization"))
	// Metadata writes are conditional on the current token, including through a refresh.
	require.NoError(t, customauth.PersistWorkspace(owner, repo, *cfg, customauth.TokenSet{AccessToken: "ovi_access", WorkspacePresent: true}))
	current, err := repo.GetByID(owner, cfg.ID)
	require.NoError(t, err)
	state, err := customauth.ParseState(current.CustomAuthStateJSON)
	require.NoError(t, err)
	require.NotNil(t, state.Workspace)
	revoked := false
	h.managedAccountClient = &http.Client{Transport: managedAccountTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "https://openvibely.ai/oauth/revoke", r.URL.String())
		require.NoError(t, r.ParseForm())
		require.Equal(t, "refresh-rotated", r.Form.Get("token"))
		revoked = true
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	ok, err = h.disconnectAccount(owner, current)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, revoked)
	require.Nil(t, h.remoteSessions.get(models.BootstrapUserID, server.ID))
	require.Error(t, h.managedRemoteHeader(server, models.DefaultOrgID)(t.Context(), http.Header{}))
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	servers, err = h.loadSavedServers(t.Context())
	require.NoError(t, err)
	require.Empty(t, servers)
}

func TestHostedAccountAuthChecksControlPlaneAndInstance(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "true")
	t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://openvibely.ai")
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "workspace-agent")
	h, _, _ := setupTestHandler(t)
	h.authMode = auth.AuthModeHostedSSO
	h.hostedSSOInstanceID = "workspace-one"
	status, instance := http.StatusOK, "workspace-one"
	h.managedAccountClient = &http.Client{Transport: managedAccountTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "https://openvibely.ai/api/workspace-account", r.URL.String())
		require.Equal(t, "Bearer ovi_account", r.Header.Get("Authorization"))
		require.Equal(t, "workspace-agent", r.Header.Get("X-OpenVibely-Workspace-Agent"))
		body, _ := json.Marshal(map[string]any{"subject": "alice", "email": "alice@example.com", "instance_id": instance, "expires_at": time.Now().Add(time.Minute).Unix()})
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
	})}
	r := httptest.NewRequest("GET", "https://alice.openvibely.ai/auth/me", nil)
	r.Header.Set("Authorization", "Bearer ovi_account")
	require.NotNil(t, h.recognizeSession(r, time.Now()).hostedClaims)
	instance = "another-workspace"
	require.Nil(t, h.recognizeSession(r, time.Now()).hostedClaims)
	instance = "workspace-one"
	status = 401
	require.Nil(t, h.recognizeSession(r, time.Now()).hostedClaims)
	// Identity headers alone never authenticate direct access to the app.
	r.Header.Del("Authorization")
	r.Header.Set("X-OpenVibely-User", "alice")
	require.Nil(t, h.recognizeSession(r, time.Now()).hostedClaims)
}

func TestManagedRemoteRejectsDestinationAndAccountChanges(t *testing.T) {
	for _, target := range []string{"http://alice.openvibely.ai", "https://evil.test", "https://openvibely.ai.evil.test", "https://alice.openvibely.ai@evil.test", "https://alice.openvibely.ai:1234", "https://alice.openvibely.ai/path", "https://alice.openvibely.ai?token=secret"} {
		require.False(t, customauth.ValidWorkspace(&customauth.Workspace{ID: "workspace", URL: target}), target)
	}
	require.True(t, customauth.ValidWorkspace(&customauth.Workspace{ID: "workspace", URL: "https://alice.openvibely.ai"}))
}

func TestHostedAccountLiveSocketStopsAfterRevocation(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "true")
	t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://openvibely.ai")
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "workspace-agent")
	h, _, _ := setupTestHandler(t)
	h.authMode = auth.AuthModeHostedSSO
	h.hostedSSOInstanceID = "workspace-one"
	var revoked atomic.Bool
	var originalExpired atomic.Bool
	renewed := make(chan struct{}, 1)
	h.managedAccountClient = &http.Client{Transport: managedAccountTransport(func(r *http.Request) (*http.Response, error) {
		status := 200
		if revoked.Load() || (originalExpired.Load() && r.Header.Get("Authorization") != "Bearer ovi_refreshed") {
			status = 401
		}
		if r.Header.Get("Authorization") == "Bearer ovi_refreshed" {
			select {
			case renewed <- struct{}{}:
			default:
			}
		}
		body, _ := json.Marshal(map[string]any{"subject": "alice", "email": "alice@example.com", "instance_id": "workspace-one", "expires_at": time.Now().Add(time.Hour).Unix()})
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
	})}
	e := echo.New()
	e.Use(h.AuthMiddleware())
	e.GET("/events/ws", h.LiveWebSocket)
	server := httptest.NewTLSServer(e)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, strings.Replace(server.URL, "https", "wss", 1)+"/events/ws", &websocket.DialOptions{HTTPClient: server.Client(), HTTPHeader: http.Header{"Origin": {server.URL}, "Authorization": {"Bearer ovi_account"}}})
	require.NoError(t, err)
	defer conn.CloseNow()
	var frame liveFrame
	require.NoError(t, wsjson.Read(ctx, conn, &frame))
	require.Equal(t, "ready", frame.Event)
	require.NoError(t, wsjson.Write(ctx, conn, map[string]string{"op": "reauth", "access_token": "ovi_refreshed"}))
	select {
	case <-renewed:
	case <-ctx.Done():
		t.Fatal("renewal was not validated")
	}
	originalExpired.Store(true)
	require.NoError(t, wsjson.Write(ctx, conn, map[string]string{"op": "read", "id": "after-renewal"}))
	for {
		require.NoError(t, wsjson.Read(ctx, conn, &frame), "renewal must preserve the same socket")
		if frame.ID == "after-renewal" {
			break
		}
	}
	revoked.Store(true)
	for wsjson.Read(ctx, conn, &frame) == nil {
		require.Equal(t, "system_update", frame.Event)
	}
	require.NoError(t, ctx.Err(), "revoked account must close without waiting for token expiry")
}

func TestManagedRemoteHTTPSUsesCurrentBearer(t *testing.T) {
	requests := make(chan http.Header, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	base, err := url.Parse(server.URL)
	require.NoError(t, err)
	token := "first"
	session := &remoteSession{base: base, jar: newRemoteJar(), authorize: func(ctx context.Context, headers http.Header) error {
		headers.Del("Cookie")
		headers.Set("Authorization", "Bearer "+token)
		return nil
	}}
	session.jar.SetCookies(base, []*http.Cookie{{Name: "old-session", Value: "cookie"}})
	remotes := &remoteSessions{client: server.Client()}
	for _, current := range []string{"first", "refreshed"} {
		token = current
		resp, err := remotes.do(t.Context(), session, "/auth/me")
		require.NoError(t, err)
		resp.Body.Close()
		headers := <-requests
		require.Equal(t, "Bearer "+current, headers.Get("Authorization"))
		require.Empty(t, headers.Get("Cookie"))
	}
}

func TestHostedAccountSocketRenewalPreservesIdentityAndExpiry(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "true")
	t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://openvibely.ai")
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "workspace-agent")
	h, _, _ := setupTestHandler(t)
	h.authMode = auth.AuthModeHostedSSO
	h.hostedSSOInstanceID = "workspace-one"
	oldExpired, revoked := false, false
	h.managedAccountClient = &http.Client{Transport: managedAccountTransport(func(r *http.Request) (*http.Response, error) {
		status, subject, expiry := 200, "alice", time.Now().Add(time.Hour).Unix()
		token := r.Header.Get("Authorization")
		if revoked || (oldExpired && token == "Bearer ovi_old") {
			status = 401
		}
		if token == "Bearer ovi_other" {
			subject = "bob"
		}
		if token == "Bearer ovi_expired" {
			expiry = time.Now().Add(-time.Second).Unix()
		}
		body, _ := json.Marshal(map[string]any{"subject": subject, "email": "alice@example.com", "instance_id": "workspace-one", "expires_at": expiry})
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
	})}
	r := httptest.NewRequest("GET", "/events/ws", nil)
	r.Header.Set("Authorization", "Bearer ovi_old")
	a := h.newHostedSocketAuth(r)
	require.True(t, a.valid())
	require.False(t, a.renew("ovi_other"))
	require.False(t, a.renew("ovi_expired"))
	require.True(t, a.renew("ovi_new"))
	oldExpired = true
	require.True(t, a.valid(), "replacement must survive original token expiry")
	require.Equal(t, "Bearer ovi_old", r.Header.Get("Authorization"), "handshake request must remain immutable")
	revoked = true
	require.False(t, a.valid(), "revocation must still terminate authorization")
}

func TestManagedRemoteRetriesStartingWorkspaceWithoutMetadataRefresh(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	h, _, repo := setupTestHandler(t)
	var ready atomic.Bool
	attempted := make(chan struct{}, 1)
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ovi_access" {
			w.WriteHeader(401)
			return
		}
		if !ready.Load() {
			select {
			case attempted <- struct{}{}:
			default:
			}
			w.WriteHeader(503)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live"}})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		_ = wsjson.Write(r.Context(), ws, map[string]any{"event": "ready", "data": map[string]string{"version": "test"}})
		for {
			if _, _, err := ws.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	transport := backend.Client().Transport
	hub := &remote.Hub{Client: &http.Client{Transport: managedAccountTransport(func(r *http.Request) (*http.Response, error) {
		forwarded := r.Clone(r.Context())
		forwarded.URL.Scheme, forwarded.URL.Host = target.Scheme, target.Host
		forwarded.Host = target.Host
		return transport.RoundTrip(forwarded)
	})}}
	h.remoteSessions.client = hub.Client
	h.SetRemote(hub, nil)
	defer hub.Shutdown()
	owner := oauthActorContext(t.Context(), models.BootstrapUserID)
	cfg := &models.LLMConfig{Name: "OV account", Provider: models.ProviderOpenAICompatible, Model: "test"}
	managedinference.Configure(cfg)
	cfg.OAuthAccessToken = "ovi_access"
	cfg.OAuthRefreshToken = "refresh"
	cfg.OAuthExpiresAt = time.Now().Add(time.Hour).UnixMilli()
	cfg.CustomAuthStateJSON = customauth.MarshalState(customauth.State{WorkspaceActor: models.BootstrapUserID, Workspace: &customauth.Workspace{ID: "starting-workspace", URL: "https://alice.openvibely.ai", Status: "provisioning"}})
	_, err := repo.CreateProviderConnection(owner, cfg, "OV account")
	require.NoError(t, err)
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	servers, err := h.loadSavedServers(t.Context())
	require.NoError(t, err)
	require.Len(t, servers, 1)
	id := servers[0].ID
	defer h.remoteSessions.dropServer(t.Context(), id)
	conn := hub.Get(models.BootstrapUserID, id)
	require.NotNil(t, conn, "startup metadata must not prevent starting the hub")
	select {
	case <-attempted:
	case <-time.After(5 * time.Second):
		t.Fatal("connection was never attempted")
	}
	views, err := h.serverViews(t.Context())
	require.NoError(t, err)
	require.Equal(t, pages.ServerStatusStarting, views[0].Status)
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	require.Same(t, conn, hub.Get(models.BootstrapUserID, id), "reconciliation must preserve the retry loop")
	ready.Store(true)
	require.Eventually(t, conn.Connected, 8*time.Second, 20*time.Millisecond, "existing hub retry should connect")
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	require.Same(t, conn, hub.Get(models.BootstrapUserID, id))
	views, err = h.serverViews(t.Context())
	require.NoError(t, err)
	require.Equal(t, pages.ServerStatusConnected, views[0].Status)
	current, err := repo.GetByID(owner, cfg.ID)
	require.NoError(t, err)
	state, err := customauth.ParseState(current.CustomAuthStateJSON)
	require.NoError(t, err)
	require.Equal(t, "provisioning", state.Workspace.Status, "connection must not depend on refreshed metadata")
	require.Equal(t, "ovi_access", current.OAuthAccessToken)
}

type managedRemoteMembership struct {
	persistence.OrganizationStore
	unavailable atomic.Bool
}

func (m *managedRemoteMembership) UserByID(ctx context.Context, id string) (*models.OrgUser, error) {
	if m.unavailable.Load() {
		return nil, context.DeadlineExceeded
	}
	return m.OrganizationStore.UserByID(ctx, id)
}

func TestManagedRemoteUsesSigningInLocalUser(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	h, _, repo, stores := setupTestHandlerWithStores(t)
	members := &managedRemoteMembership{OrganizationStore: stores.Stores.Organizations}
	org := service.NewOrganizationService(members, "secret")
	h.SetOrganizationService(org)
	h.SetProjectAccessService(service.NewProjectAccessService(stores.Stores.ProjectAccess))
	invite, err := org.Invite(t.Context(), models.BootstrapUserID, "admin")
	require.NoError(t, err)
	user, err := org.Accept(t.Context(), invite, "hosted-admin", "long-password-value", "")
	require.NoError(t, err)
	actorCtx := oauthActorContext(t.Context(), user.UserID)
	manual := pages.SavedServer{ID: newServerID(), Name: "Manual", URL: "https://manual.example", Enabled: false}
	require.NoError(t, h.storeSavedServers(actorCtx, []pages.SavedServer{manual}))
	cfg := &models.LLMConfig{Name: "OV account", Provider: models.ProviderOpenAICompatible, Model: "test"}
	managedinference.Configure(cfg)
	cfg.OAuthAccessToken = "ovi_access"
	cfg.OAuthRefreshToken = "refresh"
	cfg.OAuthExpiresAt = time.Now().Add(time.Hour).UnixMilli()
	cfg.CustomAuthStateJSON = customauth.MarshalState(customauth.State{WorkspaceActor: user.UserID, Workspace: &customauth.Workspace{ID: "workspace-other", URL: "https://other.openvibely.ai", Status: "ready"}})
	_, err = repo.CreateProviderConnection(actorCtx, cfg, "OV account")
	require.NoError(t, err)
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	servers, err := h.loadSavedServers(actorCtx)
	require.NoError(t, err)
	require.Len(t, servers, 2)
	require.Equal(t, manual, servers[0])
	hosted := servers[1]
	t.Cleanup(func() { h.remoteSessions.dropServer(actorCtx, hosted.ID) })
	require.Equal(t, user.UserID, hosted.AccountUserID)
	require.NotNil(t, h.remoteSessions.get(user.UserID, hosted.ID))
	require.Nil(t, h.remoteSessions.get(models.BootstrapUserID, hosted.ID))
	ownerServers, err := h.loadSavedServers(t.Context())
	require.NoError(t, err)
	require.Empty(t, ownerServers)
	// Repeated background passes keep the identity and connection stable.
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	saved, err := h.findSavedServer(actorCtx, hosted.ID)
	require.NoError(t, err)
	require.NotNil(t, saved)
	// A failed role lookup must not be mistaken for a disconnected account.
	session := h.remoteSessions.get(user.UserID, hosted.ID)
	require.NotNil(t, session)
	members.unavailable.Store(true)
	require.ErrorIs(t, h.syncManagedRemotes(t.Context()), context.DeadlineExceeded)
	members.unavailable.Store(false)
	require.Same(t, session, h.remoteSessions.get(user.UserID, hosted.ID))
	saved, err = h.findSavedServer(actorCtx, hosted.ID)
	require.NoError(t, err)
	require.Equal(t, &hosted, saved)
	wrongOrg := models.WithPrincipal(t.Context(), models.Principal{UserID: user.UserID, OrgID: "other"})
	require.Error(t, session.authorize(wrongOrg, http.Header{}))
	require.NoError(t, members.ChangeMember(t.Context(), models.BootstrapUserID, user.UserID, "member", false))
	header := http.Header{}
	require.Error(t, session.authorize(t.Context(), header))
	require.Empty(t, header.Get("Authorization"))
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	require.Nil(t, h.remoteSessions.get(user.UserID, hosted.ID))
	require.NoError(t, members.ChangeMember(t.Context(), models.BootstrapUserID, user.UserID, "admin", false))
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	require.NotNil(t, h.remoteSessions.get(user.UserID, hosted.ID))
	// A user-disabled entry must stay disabled in that user's preferences.
	servers[1].Enabled = false
	require.NoError(t, h.storeSavedServers(actorCtx, servers))
	h.remoteSessions.dropServer(actorCtx, hosted.ID)
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	saved, err = h.findSavedServer(actorCtx, hosted.ID)
	require.NoError(t, err)
	require.False(t, saved.Enabled)
	require.Nil(t, h.remoteSessions.get(user.UserID, hosted.ID))
	// Removing the provider must clean up even a disconnected user's entry.
	cfg, err = repo.GetByID(actorCtx, cfg.ID)
	require.NoError(t, err)
	require.NoError(t, repo.DeleteProviderConnection(actorCtx, cfg.ProviderConnectionID))
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	servers, err = h.loadSavedServers(actorCtx)
	require.NoError(t, err)
	require.Equal(t, []pages.SavedServer{manual}, servers)
}

func TestManagedRemoteReconnectUsesLocalOrganization(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	h, _, repo, stores := setupTestHandlerWithStores(t)
	require.NoError(t, stores.Fixtures.SeedOrganizationOwner(t.Context(), "second", models.BootstrapUserID))
	h.SetOrganizationService(service.NewOrganizationService(stores.Stores.Organizations, "secret"))
	h.SetProjectAccessService(service.NewProjectAccessService(stores.Stores.ProjectAccess))
	contexts := map[string]context.Context{}
	for _, org := range []string{models.DefaultOrgID, "second"} {
		ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: org})
		contexts[org] = ctx
		cfg := &models.LLMConfig{Name: "OV account", Provider: models.ProviderOpenAICompatible, Model: "test"}
		managedinference.Configure(cfg)
		cfg.OAuthAccessToken = "ovi_" + org
		cfg.OAuthExpiresAt = time.Now().Add(time.Hour).UnixMilli()
		cfg.CustomAuthStateJSON = customauth.MarshalState(customauth.State{WorkspaceActor: models.BootstrapUserID, Workspace: &customauth.Workspace{ID: "same-cloud-workspace", URL: "https://alice.openvibely.ai", Status: "ready"}})
		_, err := repo.CreateProviderConnection(ctx, cfg, "OV account")
		require.NoError(t, err)
	}
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	ids := map[string]string{}
	for org, ctx := range contexts {
		servers, err := h.loadSavedServers(ctx)
		require.NoError(t, err)
		require.Len(t, servers, 1)
		id := servers[0].ID
		ids[org] = id
		t.Cleanup(func() { h.remoteSessions.dropServer(ctx, id) })
		h.remoteSessions.dropServer(ctx, id)
	}
	require.NotEqual(t, ids[models.DefaultOrgID], ids["second"])
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	for org, id := range ids {
		session := h.remoteSessions.get(remote.SessionOwner(contexts[org]), id)
		require.NotNil(t, session)
		header := http.Header{}
		require.NoError(t, session.authorize(t.Context(), header))
		require.Equal(t, "Bearer ovi_"+org, header.Get("Authorization"))
	}
}
