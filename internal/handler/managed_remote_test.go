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
	"github.com/stretchr/testify/require"
)

type managedAccountTransport func(*http.Request) (*http.Response, error)

func (f managedAccountTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestManagedRemoteDiscoveryUsesAccountReferenceAndDisconnects(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	h, _, repo := setupTestHandler(t)
	cfg := &models.LLMConfig{Name: "OV account", Provider: models.ProviderOpenAICompatible, Model: "test"}
	managedinference.Configure(cfg)
	cfg.OAuthAccessToken = "ovi_access"
	cfg.OAuthRefreshToken = "account-refresh"
	cfg.OAuthExpiresAt = time.Now().Add(time.Hour).UnixMilli()
	cfg.CustomAuthStateJSON = customauth.MarshalState(customauth.State{WorkspaceActor: models.BootstrapUserID, Workspace: &customauth.Workspace{ID: "workspace-one", URL: "https://alice.openvibely.ai", Status: "ready"}})
	require.NoError(t, repo.Create(t.Context(), cfg))
	_, err := repo.AttachProviderConnection(t.Context(), cfg.ID, "OV account")
	require.NoError(t, err)
	cfg, err = repo.GetByID(t.Context(), cfg.ID)
	require.NoError(t, err)
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	servers, err := h.loadSavedServers(t.Context())
	require.NoError(t, err)
	require.Len(t, servers, 1)
	server := servers[0]
	t.Cleanup(func() { h.remoteSessions.dropServer(server.ID) })
	require.Equal(t, accountRemoteAuth, server.AuthType)
	require.Equal(t, cfg.OAuthConnectionID, server.AccountConnectionID)
	raw, _ := json.Marshal(server)
	require.NotContains(t, string(raw), cfg.OAuthAccessToken)
	require.NotContains(t, string(raw), cfg.OAuthRefreshToken)
	require.NotNil(t, h.remoteSessions.get(models.BootstrapUserID, server.ID))
	header := http.Header{"Cookie": {"must-not-leak"}}
	require.NoError(t, h.managedRemoteHeader(server)(t.Context(), header))
	require.Equal(t, "Bearer ovi_access", header.Get("Authorization"))
	require.Empty(t, header.Get("Cookie"))
	require.NoError(t, h.syncManagedRemotes(t.Context()))
	again, err := h.loadSavedServers(t.Context())
	require.NoError(t, err)
	require.Len(t, again, 1)
	require.Equal(t, server.ID, again[0].ID)
	// Ordinary token rotation must be observed by the next request, without copying credentials.
	ok, err := repo.UpdateLinkedOAuthConnectionTokensIfRevision(t.Context(), cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider, "ovi_rotated", "refresh-rotated", cfg.OAuthExpiresAt)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, h.managedRemoteHeader(server)(t.Context(), header))
	require.Equal(t, "Bearer ovi_rotated", header.Get("Authorization"))
	// Metadata writes are conditional on the current token, including through a refresh.
	require.NoError(t, customauth.PersistWorkspace(t.Context(), repo, *cfg, customauth.TokenSet{AccessToken: "ovi_access", WorkspacePresent: true}))
	current, err := repo.GetByID(t.Context(), cfg.ID)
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
	ok, err = h.disconnectAccount(t.Context(), current)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, revoked)
	require.Nil(t, h.remoteSessions.get(models.BootstrapUserID, server.ID))
	require.Error(t, h.managedRemoteHeader(server)(t.Context(), http.Header{}))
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
	h.managedAccountClient = &http.Client{Transport: managedAccountTransport(func(r *http.Request) (*http.Response, error) {
		status := 200
		if revoked.Load() {
			status = 401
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
