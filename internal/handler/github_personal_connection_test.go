package handler

import (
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
}
