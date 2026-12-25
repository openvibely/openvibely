package service

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type identityXAPI struct {
	*fakeXAPI
	calls int
}

func (a *identityXAPI) Me(ctx context.Context) (XUser, error) { a.calls++; return a.fakeXAPI.Me(ctx) }

func TestXRequestAndRestartIdentity(t *testing.T) {
	env := teststores.New(t)
	ctx, svc, settings, _, _, _, _ := setupXServiceTestWithStores(t, env)
	worker := &WorkerService{}
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, false)
	svc.SetCredentialAuthorization(worker)
	api := &identityXAPI{fakeXAPI: &fakeXAPI{me: XUser{ID: "bot"}}}
	svc.SetAPI(api)
	_, err := svc.TestConnection(ctx)
	require.ErrorIs(t, err, authz.ErrDenied)
	require.ErrorIs(t, svc.Start(), authz.ErrDenied)
	require.Zero(t, api.calls)
	org := NewOrganizationService(env.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "admin")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "installer", "long-password-value", "")
	require.NoError(t, err)
	actor := models.WithPrincipal(ctx, user.Principal)
	_, err = svc.TestConnection(actor)
	require.NoError(t, err)
	require.NoError(t, settings.Set(actor, XSettingRunAsUserID, user.UserID))
	// A fresh process resolves the saved user without a browser identity.
	restored := NewXService(svc.credentials, settings, nil, nil, nil, nil, nil, nil)
	restored.SetCredentialAuthorization(worker)
	restored.SetAPI(api)
	runCtx, err := restored.startupPrincipal(ctx)
	require.NoError(t, err)
	principal, ok := models.PrincipalFromContext(runCtx)
	require.True(t, ok)
	require.Equal(t, user.UserID, principal.UserID)
	require.NoError(t, env.Organizations.ChangeMember(ctx, models.BootstrapUserID, user.UserID, "member", false))
	before := api.calls
	// An owner's request cannot substitute for the saved installer's revoked role.
	_, err = restored.startupPrincipal(models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID}))
	require.ErrorIs(t, err, authz.ErrDenied)
	require.ErrorIs(t, restored.Start(), authz.ErrDenied)
	require.ErrorIs(t, svc.StartVerified(XUser{ID: "bot"}), authz.ErrDenied)

	require.Equal(t, before, api.calls)
	require.False(t, svc.Status().Running)
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, true)
	// Auth-off does not replace an explicitly saved, revoked installer.
	_, err = restored.startupPrincipal(ctx)
	require.ErrorIs(t, err, authz.ErrDenied)
	require.NoError(t, settings.Set(ctx, XSettingRunAsUserID, ""))
	runCtx, err = restored.startupPrincipal(ctx)
	require.NoError(t, err)
	principal, ok = models.PrincipalFromContext(runCtx)
	require.True(t, ok)
	require.Equal(t, models.BootstrapUserID, principal.UserID)
}

func TestXIngressDoesNotInheritInstallerIdentity(t *testing.T) {
	env := teststores.New(t)
	ctx, svc, _, _, _, project, _ := setupXServiceTestWithStores(t, env)
	member := discordTestMember(t, env, "sender")
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, member, "editor"))
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	owner, r, _, _ := setupXReceiver(t, env, svc, project.ID, member)
	var runs int
	svc.channelChatRunner = func(_ context.Context, req ChannelChatRunRequest) {
		runs++
		e, err := env.Executions.GetByID(owner, req.ExecID)
		require.NoError(t, err)
		require.Equal(t, member, e.AuthorUserID)
	}
	send := func(id, author string) {
		t.Helper()
		require.NoError(t, r.acceptMention(owner, "poll", XTweet{ID: id, AuthorID: author, Text: "hello"}, persistence.XMention{}))
	}
	send("100", "88")
	require.Zero(t, runs)
	send("101", "77")
	require.Equal(t, 1, runs)
	require.NoError(t, env.Organizations.ChangeMember(ctx, models.BootstrapUserID, member, "member", true))
	send("102", "77")
	cursor, _, err := r.db.Checkpoint(owner, r.c.ID)
	require.NoError(t, err)
	require.Equal(t, "101", cursor)
}
