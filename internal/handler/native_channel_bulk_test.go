package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite"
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

func TestAllProjectsChannelBulkDelete(t *testing.T) {
	for _, scenario := range []string{"all projects deletion", "all projects cleanup failure"} {
		t.Run(scenario, func(t *testing.T) { testXHTTP(t, "http://127.0.0.1:9111", scenario) })
	}
}

// Reuse the OAuth fixture so the selected X grants are real encrypted test grants.
func checkAllProjectsChannelBulkDelete(t *testing.T, h *Handler, e *echo.Echo, env *teststores.Env, projectID string, accounts []service.XStatus, revoked *sync.Map, failRevoke bool) {
	ctx := targetOwnerContext(t)
	h.SetAuthMode(auth.AuthModeLocal)
	h.SetOrganizationService(service.NewOrganizationService(env.Organizations, "fixture"))
	h.SetProjectAccessService(service.NewProjectAccessService(env.ProjectAccess))
	router := h.channelMessageRouter
	other := createProject(t, h, "Other")
	store := env.ChannelConnections.(*sqlite.ChannelStore)
	github := service.NewGitHubService(env.Settings, "", "", "", "")
	github.SetPersonalConnections(env.GitHubConnections)
	github.SetChannelMessageRouter(router)
	router.OpenNative(nil, github, "")
	router.SetProjectAuthorization(h.projectAccessSvc, false)
	h.SetWebhookRepo(env.Webhooks)
	mail := teststores.AssignMailbox(t, store, other.ID)
	named := channel.Connection{ID: "work", OwnerKind: "user", OwnerID: models.BootstrapUserID, Scope: "git.example.org", Account: "pat:work", DisplayName: "Work", Config: `{"API":"https://git.example.org/api/v3","Named":1}`}
	require.NoError(t, store.SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: named}))
	keys := []string{"channel:account:1:work", "channel:account:1:" + mail}
	for _, provider := range []string{"slack", "discord", "telegram"} {
		bot := channel.Connection{ID: provider, Provider: provider, OwnerKind: "organization", OwnerID: models.DefaultOrgID, Scope: "T1", Account: "B1", CredentialRef: "channel_bots", Enabled: true}
		require.NoError(t, store.Save(ctx, bot, 0))
		require.NoError(t, store.Assign(ctx, projectID, bot.ID, true, false, 0))
		require.NoError(t, store.Assign(ctx, other.ID, bot.ID, true, false, 0))
		keys = append(keys, "channel:account:1:"+bot.ID)
	}
	firstX := len(keys)
	for _, account := range accounts {
		require.NotEmpty(t, account.AssignmentSetRevision)
		keys = append(keys, "channel:x:1:"+account.Connection.ID+":"+account.AssignmentSetRevision)
	}
	for _, project := range []string{projectID, other.ID} {
		w := &models.WebhookEndpoint{ProjectID: project, Name: project}
		require.NoError(t, env.Webhooks.Create(ctx, w))
		keys = append(keys, "channel:endpoint:"+w.ID)
	}
	page := "?project_id=" + models.AllProjectsID
	cards := func() string {
		req := httptest.NewRequest("GET", "/channels"+page, nil).WithContext(ctx)
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}
	remove := func(ids []string, status int) string {
		t.Helper()
		body, err := json.Marshal(bulkIDsRequest{IDs: ids})
		require.NoError(t, err)
		req := httptest.NewRequest("DELETE", "/channels/bulk"+page, strings.NewReader(string(body))).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	unchanged := func() {
		html := cards()
		for _, key := range keys {
			require.Equal(t, 1, strings.Count(html, `data-card-select-id="`+key+`"`), key)
		}
		for _, account := range accounts {
			_, ok := revoked.Load("refresh-" + account.Connection.Account)
			require.False(t, ok)
		}
	}
	unchanged()
	remove(append(keys, "channel:endpoint:missing-webhook"), 409)
	stale := append([]string(nil), keys...)
	stale[0] = "channel:account:2:work"
	remove(stale, 409)
	stale[0] = keys[0]
	stale[firstX] = strings.Replace(keys[firstX], "channel:x:1:", "channel:x:2:", 1)
	remove(stale, 409)
	unchanged()
	// Another admin assigns the first X account after the cards were loaded.
	require.NoError(t, store.Assign(ctx, other.ID, accounts[0].Connection.ID, true, false, 0))
	require.Contains(t, remove(keys, http.StatusConflict), "Refresh Channels")
	req := httptest.NewRequest(http.MethodPost, "/channels/x/remove"+page+"&selection="+url.QueryEscape(keys[firstX]), nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	updated, err := store.XAssignmentSetRevision(ctx, accounts[0].Connection.ID)
	require.NoError(t, err)
	require.NotEqual(t, accounts[0].AssignmentSetRevision, updated)
	keys[firstX] = "channel:x:1:" + accounts[0].Connection.ID + ":" + updated
	unchanged()
	if failRevoke {
		body := remove(keys, http.StatusBadGateway)
		require.Contains(t, body, `"local_deleted":true`)
		require.Contains(t, body, "Local deletion completed")
		require.Contains(t, body, "revoke app access on X")
	} else {
		require.JSONEq(t, `{"deleted":9}`, remove(keys, http.StatusOK))
	}
	html := cards()
	for _, key := range keys {
		require.Zero(t, strings.Count(html, `data-card-select-id="`+key+`"`), key)
	}
	for _, account := range accounts {
		g, err := store.XLoad(ctx, account.Connection.ID)
		require.NoError(t, err)
		require.Empty(t, g.Token)
		_, ok := revoked.Load("refresh-" + account.Connection.Account)
		require.True(t, ok)
	}
}
