package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestSharedDefinitionHTTPRequiresCurrentOrgAdmin(t *testing.T) {
	tc := NewStoreTestContext(t)
	h, ctx := tc.handler, t.Context()
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	h.authMode = auth.AuthModeLocal
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, token, "agent-manager", "long-password-value", "")
	require.NoError(t, err)
	project := createProject(t, h, "Agent scope")
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, "maintainer"))
	routes := []struct{ method, path string }{
		{"DELETE", "/channels/bulk"},
		{"POST", "/channels/x/authorized-users"}, {"DELETE", "/channels/x/authorized-users/:id"},
		{"POST", "/channels/telegram"}, {"POST", "/channels/telegram/test"}, {"POST", "/channels/telegram/remove"}, {"POST", "/channels/telegram/send-responses"},
		{"POST", "/channels/github/configure"}, {"GET", "/channels/github/connect"}, {"POST", "/channels/github/disconnect"}, {"POST", "/channels/github/remove"},
		{"POST", "/channels/slack/configure"}, {"GET", "/channels/slack/connect"}, {"POST", "/channels/slack/disconnect"}, {"POST", "/channels/slack/remove"}, {"POST", "/channels/slack/test"},
		{"POST", "/channels/discord/configure"}, {"POST", "/channels/discord/remove"}, {"POST", "/channels/discord/test"},
		{"POST", "/channels/x/remove"},
		{"POST", "/channels/email/configure"}, {"POST", "/channels/email/remove"}, {"POST", "/channels/email/test"},
		{"GET", "/agents"}, {"POST", "/agents"}, {"POST", "/agents/generate"},
		{"GET", "/agents/id/json"}, {"PUT", "/agents/id"}, {"DELETE", "/agents/id"},
		{"DELETE", "/agents/bulk"}, {"PUT", "/agents/id/lifecycle-hooks"},
		{"POST", "/agents/id/skills"}, {"POST", "/agents/plugins/install"}, {"POST", "/agents/plugins/uninstall"},
		{"GET", "/providers/id/reconnect"}, {"POST", "/providers/preview"},
		{"GET", "/models"}, {"POST", "/models"}, {"PUT", "/models/id"}, {"POST", "/models/id"},
		{"GET", "/models/id/edit-details"}, {"DELETE", "/models/bulk"}, {"DELETE", "/models/id"},
		{"POST", "/models/oauth-connections/id/rename"}, {"POST", "/models/oauth-connections/id/models"}, {"POST", "/models/oauth-connections/id/delete"},
		{"POST", "/models/oauth/setup"}, {"DELETE", "/models/oauth/setup"}, {"GET", "/models/oauth/setup/status"}, {"GET", "/models/oauth/setup/models"},
		{"GET", "/models/id/oauth/initiate"}, {"POST", "/models/id/oauth/disconnect"}, {"POST", "/models/oauth/manual-complete"},
		{"GET", "/models/id/oauth/status"}, {"GET", "/models/openai-compatible/available"}, {"GET", "/models/ollama/available"}, {"GET", "/models/ollama/context"},
		{"GET", "/skills"}, {"POST", "/skills"}, {"POST", "/skills/import"},
		{"GET", "/skills/item/details"}, {"PUT", "/skills/item"},
		{"POST", "/skills/item/enabled"}, {"POST", "/skills/item/always_use"},
		{"DELETE", "/skills/bulk"}, {"DELETE", "/skills/item"}, {"POST", "/skills/dependency-preview"},
	}
	e := echo.New()
	e.Use(h.projectAccessBoundary)
	calls := 0
	for _, route := range routes {
		e.Add(route.method, route.path, func(c echo.Context) error { calls++; return c.NoContent(204) })
	}
	request := func(method, path string, p models.Principal) int {
		req := httptest.NewRequest(method, path, nil).WithContext(ctx)
		if p.UserID != "" {
			req = req.WithContext(models.WithPrincipal(ctx, p))
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}
	principal := user.Principal
	principal.Role = "owner"
	for _, route := range routes {
		want := 404
		if route.method == "GET" && (route.path == "/models" || route.path == "/agents" || route.path == "/skills") {
			want = 403
		}
		require.Equal(t, want, request(route.method, route.path, principal), route.path)
	}
	require.Zero(t, calls, "project maintainer cannot read or change shared definitions")
	require.NoError(t, tc.stores.Organizations.ChangeMember(ctx, models.BootstrapUserID, user.UserID, "admin", false))
	for _, route := range routes {
		require.Equal(t, 204, request(route.method, route.path, principal))
	}
	require.Equal(t, len(routes), calls)
	require.NoError(t, tc.stores.Organizations.ChangeMember(ctx, models.BootstrapUserID, user.UserID, "member", false))
	for _, route := range routes {
		want := 404
		if route.method == "GET" && (route.path == "/models" || route.path == "/agents" || route.path == "/skills") {
			want = 403
		}
		require.Equal(t, want, request(route.method, route.path, principal), route.path)
	}
	require.Equal(t, len(routes), calls)
	require.NoError(t, tc.stores.Organizations.ChangeMember(ctx, models.BootstrapUserID, user.UserID, "admin", true))
	for _, route := range routes {
		require.Equal(t, 404, request(route.method, route.path, principal), "removed admin: %s", route.path)
	}
	require.Equal(t, len(routes), calls)
	require.Equal(t, 404, request("POST", "/agents", models.Principal{}))
	h.authMode = auth.AuthModeDisabled
	for _, route := range routes {
		require.Equal(t, 204, request(route.method, route.path, models.Principal{}))
	}
	// A real mutation handler must be unreachable after demotion, even when its
	// dependencies are missing. This includes plugin filesystem operations.
	e.POST("/agents/plugins/install", h.InstallPlugin)
	require.Equal(t, 404, request("POST", "/agents/plugins/install", principal))
}

func TestSharedDefinitionHTTPBlocksRealMutations(t *testing.T) {
	tc := NewStoreTestContext(t)
	h, ctx := tc.handler, t.Context()
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, token, "skill-reader", "long-password-value", "")
	require.NoError(t, err)
	e := echo.New()
	e.Use(h.projectAccessBoundary)
	e.POST("/models", h.CreateModel)
	e.POST("/models/oauth/setup", h.BeginModelOAuthSetup)
	e.POST("/models/oauth/manual-complete", h.OAuthManualComplete)
	e.POST("/channels/telegram", h.handleTelegramSave)
	e.POST("/channels/github/configure", h.handleGitHubConfigure)
	e.POST("/channels/email/configure", h.handleEmailConfigure)
	e.POST("/skills", h.CreateSkill)
	e.POST("/skills/import", h.ImportSkillPackage)
	e.POST("/skills/dependency-preview", h.PreviewSkillDependencies)
	for _, path := range []string{"/channels/telegram", "/channels/github/configure", "/channels/email/configure", "/models", "/models/oauth/setup", "/models/oauth/manual-complete", "/skills", "/skills/import", "/skills/dependency-preview"} {
		req := httptest.NewRequest("POST", path, nil).WithContext(models.WithPrincipal(ctx, user.Principal))
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, 404, rec.Code, path)
	}
}

func pluginAdminFixture(t *testing.T) (*Handler, models.Principal, models.Principal) {
	t.Helper()
	tc := NewStoreTestContext(t)
	h, ctx := tc.handler, t.Context()
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	h.authMode = auth.AuthModeLocal
	require.NoError(t, tc.stores.Organizations.InitializeServerAdmin(ctx, true))
	token, err := org.Invite(ctx, models.BootstrapUserID, "admin")
	require.NoError(t, err)
	user, err := org.Accept(ctx, token, "orgmanager", "long-password-value", "")
	require.NoError(t, err)
	admin := user.Principal
	admin.IsServerAdmin = true // stale flag must be ignored
	owner := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}
	return h, admin, owner
}

func TestPluginMarketplaceChangesRequireServerAdmin(t *testing.T) {
	h, admin, owner := pluginAdminFixture(t)
	e := echo.New()
	e.Use(h.projectAccessBoundary)
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/agents/plugins/marketplaces"},
		{http.MethodPost, "/agents/plugins/marketplaces/:name/update"},
		{http.MethodDelete, "/agents/plugins/marketplaces/:name"},
		{http.MethodPost, "/agents/plugins/marketplaces/reset-defaults"},
	} {
		e.Add(route.method, route.path, func(c echo.Context) error { return c.NoContent(http.StatusNoContent) })
		path := strings.Replace(route.path, ":name", "community", 1)
		for _, tc := range []struct {
			actor models.Principal
			want  int
		}{{admin, http.StatusNotFound}, {owner, http.StatusNoContent}} {
			rec := httptest.NewRecorder()
			ctx := models.WithPrincipal(t.Context(), tc.actor)
			e.ServeHTTP(rec, httptest.NewRequest(route.method, path, nil).WithContext(ctx))
			require.Equal(t, tc.want, rec.Code, path)
		}
	}
}

func TestPluginInstallationRequiresServerAdmin(t *testing.T) {
	h, admin, owner := pluginAdminFixture(t)
	ctx := t.Context()
	calls := stubPluginOperations(t)
	e := echo.New()
	e.Use(h.projectAccessBoundary)
	e.POST("/agents/plugins/install", h.InstallPlugin)
	e.POST("/agents/plugins/uninstall", h.UninstallPlugin)
	for _, op := range []string{"install", "uninstall"} {
		path := "/agents/plugins/" + op
		for _, tc := range []struct {
			p    models.Principal
			want int
		}{{admin, 404}, {owner, 200}} {
			actor := models.WithPrincipal(ctx, tc.p)
			rec := httptest.NewRecorder()
			before := calls.Load()
			e.ServeHTTP(rec, pluginRequest(path).WithContext(actor))
			require.Equal(t, tc.want, rec.Code)
			_, _, err := serverActions["plugin.operation"].owner(h, actor, pluginOperationArgs{Operation: op})
			if tc.want == 200 {
				require.Equal(t, before+1, calls.Load())
				require.NoError(t, err)
			} else {
				require.Equal(t, before, calls.Load())
				require.Error(t, err)
			}
		}
	}
}

func pluginRequest(path string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"plugin_id":"reviewer@team"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://example.com")
	return req
}

func stubPluginOperations(t *testing.T) *atomic.Int32 {
	install, uninstall, discover := installPluginFn, uninstallPluginFn, discoverPluginStateFn
	ensure, reconcile := ensurePluginMCPRunningFn, reconcilePluginMCPRunningFn
	t.Cleanup(func() {
		installPluginFn, uninstallPluginFn, discoverPluginStateFn = install, uninstall, discover
		ensurePluginMCPRunningFn, reconcilePluginMCPRunningFn = ensure, reconcile
	})
	var calls atomic.Int32
	discoverPluginStateFn = func(context.Context) (models.PluginState, error) { return models.PluginState{}, nil }
	installPluginFn = func(context.Context, string, string) error { calls.Add(1); return nil }
	uninstallPluginFn = func(context.Context, string) error { calls.Add(1); return nil }
	ensurePluginMCPRunningFn = func(context.Context, []string, string) error { return nil }
	reconcilePluginMCPRunningFn = func(context.Context, string) error { return nil }
	return &calls
}

func TestRemotePluginInstallationRequiresDestinationServerAdmin(t *testing.T) {
	calls := stubPluginOperations(t)
	hub := &remote.Hub{}
	t.Cleanup(hub.Shutdown)
	local := teststores.New(t)
	env := wireTestHandler(t, remote.Wrap(local.Stores, &remote.Router{Hub: hub}), testHandlerOptions{})
	h, e := env.Handler, env.Echo
	h.SetRemote(hub, nil)
	wireStreamingIdentity(h, local.Stores)
	srv, _, owner := fakeRemoteOV(t, "secret")
	stores := owner.remoteExecutor.Stores
	owner.SetOrganizationService(service.NewOrganizationService(stores.Organizations, "secret"))
	project := &models.Project{Name: "Remote"}
	require.NoError(t, stores.Projects.Create(targetOwnerContext(t), project))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest("POST", "/servers", url.Values{"name": {"Remote"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return len(hub.Servers(models.BootstrapUserID)) == 1 }, 5*time.Second, 20*time.Millisecond)
	target := remoteid.ID(savedServerID(t, h), project.ID)
	require.Error(t, h.requireServerAdmin(targetOwnerContext(t)))
	for _, allowed := range []bool{false, true} {
		if allowed {
			require.NoError(t, stores.Organizations.InitializeServerAdmin(t.Context(), true))
		}
		for _, op := range []string{"install", "uninstall"} {
			before := calls.Load()
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, bootstrapRequest(pluginRequest("/agents/plugins/"+op+"?scope=project&agent_project_id="+target)))
			if allowed {
				require.Equal(t, 200, rec.Code, rec.Body.String())
				require.Equal(t, before+1, calls.Load())
			} else {
				require.GreaterOrEqual(t, rec.Code, 400)
				require.Equal(t, before, calls.Load())
			}
		}
	}
}
