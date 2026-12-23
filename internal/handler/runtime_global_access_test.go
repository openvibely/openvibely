package handler

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/stretchr/testify/require"
)

func TestGlobalRuntimeToolsRequireCurrentOrgAdmin(t *testing.T) {
	tc := NewStoreTestContext(t)
	h, ctx := tc.handler, t.Context()
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	require.NoError(t, org.Bootstrap(ctx, "alice", "alice-password-long", true))
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, token, "global-tools-user", "long-password-value", "")
	require.NoError(t, err)
	project := createProject(t, h, "Global tools")
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, "maintainer"))
	names := []string{"view_settings", "list_channels", "view_system_update", "list_models", "get_model", "list_agents", "create_agent", "update_agent"}
	calls := 0
	handlers := map[string]chatcontrol.RuntimeActionHandler{}
	for _, name := range names {
		handlers[name] = func(context.Context, json.RawMessage) (string, error) { calls++; return "ok", nil }
	}
	h.authorizeProjectRuntimeHandlers(project.ID, handlers)
	principal := user.Principal
	principal.Role = "owner" // forged/stale claim is not authority
	userCtx := models.WithPrincipal(ctx, principal)
	for _, name := range names {
		_, err := handlers[name](userCtx, json.RawMessage(`{}`))
		require.ErrorIs(t, err, authz.ErrDenied, name)
	}
	require.Zero(t, calls)
	require.NoError(t, tc.stores.Organizations.ChangeMember(ctx, models.BootstrapUserID, user.UserID, "admin", false))
	_, err = handlers["view_system_update"](userCtx, json.RawMessage(`{}`))
	require.ErrorIs(t, err, authz.ErrDenied)
	require.NoError(t, org.Store.SetServerAdmin(ctx, models.BootstrapUserID, user.UserID, true))
	for _, name := range names {
		_, err := handlers[name](userCtx, json.RawMessage(`{}`))
		require.NoError(t, err, name)
	}
	require.Equal(t, len(names), calls)
	require.NoError(t, tc.stores.Organizations.ChangeMember(ctx, models.BootstrapUserID, user.UserID, "member", false))
	require.NoError(t, org.Store.SetServerAdmin(ctx, models.BootstrapUserID, user.UserID, false))
	for _, name := range names {
		_, err := handlers[name](userCtx, json.RawMessage(`{}`))
		require.ErrorIs(t, err, authz.ErrDenied, name)
	}
	require.Equal(t, len(names), calls, "existing handlers must recheck demotion")
	h.authMode = auth.AuthModeLocal
	_, err = handlers["view_settings"](ctx, json.RawMessage(`{}`))
	require.ErrorIs(t, err, authz.ErrDenied)
	h.authMode = auth.AuthModeDisabled
	_, err = handlers["view_settings"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)
}

func TestViewSettingsGlobalWorkerLimitRequiresCurrentServerAdmin(t *testing.T) {
	tc := NewStoreTestContext(t)
	h, ctx := tc.handler, t.Context()
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	h.authMode = auth.AuthModeLocal
	require.NoError(t, org.Bootstrap(ctx, "alice", "alice-password-long", true))
	token, err := org.Invite(ctx, models.BootstrapUserID, "admin")
	require.NoError(t, err)
	user, err := org.Accept(ctx, token, "bob", "bob-password-long", "")
	require.NoError(t, err)
	require.NoError(t, h.workerRepo.SetMaxWorkers(ctx, 7))
	require.NoError(t, org.Store.SetServerAdmin(ctx, models.BootstrapUserID, user.UserID, true))
	user, err = org.Store.UserByID(ctx, user.UserID)
	require.NoError(t, err)
	userCtx := models.WithPrincipal(ctx, user.Principal)
	require.Contains(t, h.executeViewSettings(userCtx), "Global max workers:** 7")
	require.NoError(t, org.Store.SetServerAdmin(ctx, models.BootstrapUserID, user.UserID, false))
	settings := h.executeViewSettings(userCtx)
	require.NotContains(t, settings, "Global max workers")
	require.Contains(t, settings, "Configured models")
	require.Contains(t, settings, "Per-project worker limits")
}

func TestWebChatCreateProjectWorkerLimitAuthModes(t *testing.T) {
	tc := NewStoreTestContext(t)
	h, ctx := tc.handler, t.Context()
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	require.NoError(t, org.Bootstrap(ctx, "", "", false))
	h.SetOrganizationService(org)
	clones := 0
	h.SetGitHubService(&fakeGitHubService{cloneFn: func(ctx context.Context, id, url string) (string, string, error) {
		clones++
		return "/repos/" + id, url, nil
	}})
	run := h.chatActionExecutor(streamingResponseParams{ProjectID: "default"}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
	input := json.RawMessage(`{"name":"Limited","repo_url":"https://github.com/acme/widgets","max_workers":1}`)
	h.SetAuthMode(auth.AuthModeHostedSSO)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, IsServerAdmin: true})
	out, _, _, err := run(owner, "create_project", input)
	require.NoError(t, err)
	require.Contains(t, out, "Server admin")
	require.Zero(t, clones)
	h.SetAuthMode(auth.AuthModeDisabled)
	out, _, _, err = run(ctx, "create_project", input)
	require.NoError(t, err)
	require.Contains(t, out, `"ok":true`)
	require.Equal(t, 1, clones)
}
