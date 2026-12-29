package handler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestPersonalGitHubModalAndHandlersIsolateMembers(t *testing.T) {
	h, e, _, stores := setupTestHandlerWithStores(t)
	h.authMode = auth.AuthModeLocal
	org := service.NewOrganizationService(stores.Organizations, "secret")
	h.SetOrganizationService(org)
	h.SetProjectAccessService(service.NewProjectAccessService(stores.ProjectAccess))
	github := service.NewGitHubService(stores.Settings, "", "", "", "")
	github.SetCredentialAuthorization(stores.Organizations, false)
	github.SetPersonalConnections(stores.GitHubConnections)
	router := service.NewChannelMessageRouter(stores.ChannelTargets, stores.Settings)
	db := stores.ChannelConnections.(*sqlite.ChannelStore)
	router.ConfigureConnections(db, nil, db.Authorize)
	router.OpenNative(nil, github, "")
	github.SetChannelMessageRouter(router)
	h.SetChannelMessageRouter(router)
	h.SetPersonalGitHubService(github)
	h.SetGitHubService(github)
	invite := func(name string) models.Principal {
		token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
		require.NoError(t, err)
		user, err := org.Accept(t.Context(), token, name, "long-password-value", "")
		require.NoError(t, err)
		return user.Principal
	}
	alice, bob := invite("alice-github"), invite("bob-github")
	call := func(actor models.Principal, method, path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode())).WithContext(models.WithPrincipal(t.Context(), actor))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	aliceCtx := models.WithPrincipal(t.Context(), alice)
	const enterprise = "https://git.example.org/api/v3"
	ok, err := stores.GitHubConnections.SaveOwn(aliceCtx, models.GitHubConnection{PAT: "alice-secret", APIEndpoint: enterprise}, 0)
	require.NoError(t, err)
	require.True(t, ok)
	named := channel.Connection{ID: "work", OwnerKind: "user", OwnerID: alice.UserID, Scope: "git.example.org", Account: "pat:work", DisplayName: "Alice work", Enabled: true, Config: `{"API":"https://git.example.org/api/v3","Named":1}`}
	require.NoError(t, db.SaveGitHubCredential(aliceCtx, persistence.GitHubCredential{Connection: named, Secret: "alice-named", AuthorEmail: "alice@example.com"}))
	form := url.Values{"github_auth_mode": {"pat"}, "github_revision": {"1"}, "github_pat": {"other"}, "github_api_endpoint": {enterprise}}
	require.Equal(t, 400, call(alice, "POST", "/channels/github/configure", form).Code)
	require.Equal(t, 400, call(alice, "POST", "/channels/github/identity", nil).Code)
	for _, actor := range []models.Principal{alice, bob} {
		response := call(actor, "GET", "/channels?project_id=__all_projects__", nil)
		require.Equal(t, 200, response.Code, response.Body.String())
		require.NotContains(t, response.Body.String(), "alice-secret")
		require.NotContains(t, response.Body.String(), "alice-named")
		require.NotContains(t, response.Body.String(), "/channels/github/remove")
		require.NotContains(t, response.Body.String(), "/channels/github/disconnect")
		require.Contains(t, response.Body.String(), `name="github_author_name"`)
		if actor.UserID == bob.UserID {
			require.NotContains(t, response.Body.String(), "alice@example.com")
			require.NotContains(t, response.Body.String(), `data-card-select-id="channel:account:1:work"`)
		} else {
			require.Contains(t, response.Body.String(), `data-card-select-id="channel:account:1:work"`)
			require.Contains(t, response.Body.String(), `data-github-delete`)
		}
	}
	for _, actor := range []models.Principal{alice, bob} {
		for _, path := range []string{"remove", "disconnect"} {
			require.Equal(t, 404, call(actor, "POST", "/channels/github/"+path, nil).Code)
		}
	}
	form.Set("github_named", "1")
	form.Set("github_connection_id", named.ID)
	form.Set("github_name", named.DisplayName)
	form.Set("github_disconnect", "1")
	require.Equal(t, 400, call(bob, "POST", "/channels/github/configure", form).Code)
	before, err := db.GitHubCredential(aliceCtx, named.ID)
	require.NoError(t, err)
	require.Equal(t, "alice-named", before.Secret)
	response := call(alice, "POST", "/channels/github/configure", form)
	require.Equal(t, 200, response.Code, response.Body.String())
	assertChannelsRefreshTrigger(t, response)
	require.Equal(t, 400, call(alice, "POST", "/channels/github/configure", form).Code)
	after, err := db.GitHubCredential(aliceCtx, named.ID)
	require.NoError(t, err)
	require.Empty(t, after.Secret)
	require.False(t, after.Connection.Enabled)
	c, err := stores.GitHubConnections.GetOwn(aliceCtx)
	require.NoError(t, err)
	require.Equal(t, "alice-secret", c.PAT)
	require.Equal(t, enterprise, c.APIEndpoint)
	other, err := stores.GitHubConnections.GetOwn(models.WithPrincipal(t.Context(), bob))
	require.NoError(t, err)
	require.Empty(t, other.PAT)

	t.Run("delete named connections", func(t *testing.T) {
		owner := targetOwnerContext(t)
		bobCtx := models.WithPrincipal(t.Context(), bob)
		create := func(ctx context.Context, id, kind, ownerID string) {
			t.Helper()
			c := named
			c.ID, c.DisplayName, c.OwnerKind, c.OwnerID, c.Account = id, id, kind, ownerID, "pat:"+id
			if kind == "organization" {
				c.Account = "app:42"
			}
			require.NoError(t, db.SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: c, Secret: "synthetic-" + id}))
		}
		create(aliceCtx, "first", "user", alice.UserID)
		create(aliceCtx, "second", "user", alice.UserID)
		create(bobCtx, "private", "user", bob.UserID)
		create(owner, "shared", "organization", models.DefaultOrgID)
		bot := channel.Connection{ID: "bot", Provider: "slack", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Scope: "T1", Account: "B1", CredentialRef: "channel_bots", Enabled: true}
		require.NoError(t, db.Save(owner, bot, 0))
		removeFrom := func(endpoint string, ctx context.Context, want int, ids ...string) {
			t.Helper()
			body, err := json.Marshal(bulkIDsRequest{IDs: ids})
			require.NoError(t, err)
			req := httptest.NewRequest("DELETE", endpoint+"?project_id="+models.AllProjectsID, bytes.NewReader(body)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			require.Equal(t, want, rec.Code, rec.Body.String())
		}
		remove := func(ctx context.Context, want int, ids ...string) {
			t.Helper()
			removeFrom("/channels/github/bulk", ctx, want, ids...)
		}
		const first, second, shared, private = "channel:account:1:first", "channel:account:1:second", "channel:account:1:shared", "channel:account:1:private"
		remove(aliceCtx, 409, first, shared)
		remove(aliceCtx, 409, first, private)
		remove(aliceCtx, 409, first, "channel:account:1:work") // stale before disconnect
		remove(aliceCtx, 400, first, "webhook")
		remove(owner, 409, shared, "channel:account:1:bot")
		remove(owner, 409, shared, private)
		// The All Projects collection still requires an administrator and must
		// recheck the actual owner of each personal token in a mixed batch.
		removeFrom("/channels/bulk", aliceCtx, 404, "channel:account:1:bot", first) // Non-admin routes are hidden.
		removeFrom("/channels/bulk", owner, 404, "channel:account:1:bot", private)  // The access boundary masks ErrProjectDenied.
		admin, _ := models.PrincipalFromContext(owner)
		require.Contains(t, call(admin, "GET", "/channels?project_id="+models.AllProjectsID, nil).Body.String(), `data-card-select-id="channel:account:1:bot"`)
		require.NotContains(t, call(alice, "GET", "/channels?project_id="+models.AllProjectsID, nil).Body.String(), `data-card-select-id="channel:account:1:bot"`)
		for id, ctx := range map[string]context.Context{"first": aliceCtx, "second": aliceCtx, "shared": owner, "private": bobCtx} {
			v, err := db.GitHubCredential(ctx, id)
			require.NoError(t, err)
			require.Equal(t, "synthetic-"+id, v.Secret)
		}
		removeFrom("/channels/bulk", owner, 200, "channel:account:1:bot")
		remove(aliceCtx, 200, "channel:account:2:work")
		remove(aliceCtx, 200, first, second)
		remove(owner, 200, shared)
		for id, ctx := range map[string]context.Context{"work": aliceCtx, "first": aliceCtx, "second": aliceCtx, "shared": owner} {
			_, err := db.GitHubCredential(ctx, id)
			require.ErrorIs(t, err, sql.ErrNoRows)
		}
		remove(aliceCtx, 409, first)
		v, err := db.GitHubCredential(bobCtx, "private")
		require.NoError(t, err)
		require.Equal(t, "synthetic-private", v.Secret)
	})
}
