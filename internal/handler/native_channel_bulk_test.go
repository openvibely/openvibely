package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestNativeChannelsBulkDeleteHTTP(t *testing.T) {
	tc := NewStoreTestContext(t)
	h, env := tc.handler, tc.stores
	h.SetAuthMode(auth.AuthModeDisabled)
	h.SetWebhookRepo(env.Webhooks)
	db := env.ChannelConnections
	m := channel.NewManager(1, db)
	defer m.Shutdown(t.Context())
	r := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.SetProjectAuthorization(service.NewProjectAccessService(env.ProjectAccess), true)
	r.ConfigureConnections(db, m, db.Authorize)
	r.OpenNative(nil, nil, "")
	h.SetChannelMessageRouter(r)
	ctx := targetOwnerContext(t)
	p := tc.CreateProject().WithName("First").Build().ID
	other := tc.CreateProject().WithName("Second").Build().ID
	mail := teststores.AssignMailbox(t, db, p)
	require.NoError(t, db.Assign(ctx, other, mail, true, true, 0))
	bot := channel.Connection{ID: "bot", Provider: "slack", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Scope: "T1", Account: "B1", CredentialRef: "channel_bots", Enabled: true}
	require.NoError(t, db.Save(ctx, bot, 0))
	require.NoError(t, db.Assign(ctx, p, bot.ID, true, false, 0))
	own := &models.WebhookEndpoint{ProjectID: p, Name: "own"}
	foreign := &models.WebhookEndpoint{ProjectID: other, Name: "foreign"}
	require.NoError(t, env.Webhooks.Create(ctx, own))
	require.NoError(t, env.Webhooks.Create(ctx, foreign))
	remove := func(status int, ids ...string) {
		t.Helper()
		rec := serveBulkDeleteRequest(t, tc.echo, "/channels/bulk?project_id="+p, bulkIDsRequest{IDs: ids})
		require.Equal(t, status, rec.Code, rec.Body.String())
	}
	mailKey := "channel:account:1:" + mail
	botKey := "channel:account:1:bot"
	remove(400, mailKey, "channel:account:bad:bot")
	remove(409, own.ID, mailKey, "channel:account:2:bot")
	remove(409, mailKey, botKey, foreign.ID)
	require.Len(t, r.NativeAccounts(ctx, p), 2)
	_, err := db.Resolve(ctx, other, "email", mail)
	require.NoError(t, err)
	w, err := env.Webhooks.GetByID(ctx, own.ID)
	require.NoError(t, err)
	require.NotNil(t, w)
	remove(http.StatusOK, own.ID, mailKey, botKey)
	require.Empty(t, r.NativeAccounts(ctx, p))
	require.Empty(t, r.NativeAccounts(ctx, other))
	_, err = db.Resolve(ctx, other, "email", mail)
	require.ErrorIs(t, err, channel.ErrUnavailable)
	w, _ = env.Webhooks.GetByID(ctx, own.ID)
	require.Nil(t, w)
	w, err = env.Webhooks.GetByID(ctx, foreign.ID)
	require.NoError(t, err)
	require.NotNil(t, w)
	remove(409, mailKey)
}

func TestNativeChannelBulkRemovedAppCard(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	require.NoError(t, h.settingsRepo.Set(ctx, service.GitHubSettingAuthMode, service.GitHubAuthModeApp))
	hasApp := func() bool {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil).WithContext(ctx))
		require.Equal(t, http.StatusOK, rec.Code)
		require.NotContains(t, rec.Body.String(), `data-card-select-id="channel:github"`)
		return strings.Contains(rec.Body.String(), `data-channel-type="github"`)
	}
	require.False(t, hasApp(), "auth mode alone should not recreate a removed connection")
	require.NoError(t, h.settingsRepo.Set(ctx, service.GitHubSettingAppID, "42"))
	require.True(t, hasApp())
}
