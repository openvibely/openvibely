package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/stretchr/testify/require"
)

func TestServerAdministrationAndNavigation(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	ctx := t.Context()
	h := tc.handler
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := h.organizationSvc
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, token, "bob", "bob-password-long", "")
	require.NoError(t, err)
	login := func(name string) *http.Cookie {
		return orgCookie(t, orgRequest(e, "POST", "/login", url.Values{"username": {name}, "password": {name + "-password-long"}}, nil))
	}
	alice, bob := login("alice"), login("bob")
	nav := func(cookie *http.Cookie, visible bool) {
		t.Helper()
		rec := orgRequest(e, "GET", "/settings/account", nil, cookie)
		require.Equal(t, 200, rec.Code)
		for _, path := range []string{"/settings/server", "/settings/updates", "/settings/computer", "/workers"} {
			link := `data-nav-base="` + path + `"`
			if visible {
				require.Contains(t, rec.Body.String(), link)
			} else {
				require.NotContains(t, rec.Body.String(), link)
			}
		}
	}
	change := func(cookie *http.Cookie, id, action string) int {
		return orgRequest(e, "POST", "/settings/server", url.Values{"user_id": {id}, "action": {action}}, cookie).Code
	}
	nav(alice, true)
	nav(bob, false)
	page := orgRequest(e, "GET", "/settings/server", nil, alice)
	require.Equal(t, 200, page.Code)
	require.Contains(t, page.Body.String(), `id="server-admin-content"`)
	require.Contains(t, page.Body.String(), ">bob</option>")
	require.Equal(t, 409, change(alice, models.BootstrapUserID, "demote"))
	require.Equal(t, 404, change(alice, "missing", "promote"))
	require.Equal(t, 404, change(bob, user.UserID, "promote"))
	req := httptest.NewRequest("POST", "http://example.com/settings/server?action=promote&user_id="+user.UserID, nil)
	req.AddCookie(alice)
	req.Header.Set("Origin", "https://other.example")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, 403, rec.Code)
	require.Equal(t, 303, change(alice, user.UserID, "promote"))
	nav(bob, true)
	require.Equal(t, 403, orgRequest(e, "POST", "/organization", url.Values{"name": {"Other"}}, bob).Code)
	require.Equal(t, 303, change(bob, models.BootstrapUserID, "demote"))
	nav(alice, false)
	for _, path := range []string{"/workers", "/settings/workers"} {
		require.Equal(t, http.StatusForbidden, orgRequest(e, "GET", path, nil, alice).Code, path)
	}
	for _, path := range []string{"/settings/server", "/settings/updates", "/settings/computer"} {
		require.Equal(t, 404, orgRequest(e, "GET", path, nil, alice).Code, path)
	}
	for _, path := range []string{"/workers", "/settings/updates", "/settings/computer", "/api/system/update/apply", "/api/system/update/cancel"} {
		require.Equal(t, 404, orgRequest(e, "POST", path, nil, alice).Code, path)
	}
	require.Equal(t, 409, orgRequest(e, "POST", "/organization/members/"+user.UserID, url.Values{"action": {"remove"}}, alice).Code)
	require.Equal(t, 409, change(bob, user.UserID, "demote"))
	require.Equal(t, 303, change(bob, models.BootstrapUserID, "promote"))
	require.Equal(t, 303, change(bob, user.UserID, "demote"))
	nav(bob, false)
}

func TestServerAdminAuthOffAndHosted(t *testing.T) {
	tc, e := organizationTestApp(t, false)
	page := orgRequest(e, "GET", "/settings/server", nil, nil)
	require.Equal(t, 200, page.Code)
	require.Contains(t, page.Body.String(), "Authentication is off")
	require.Equal(t, 404, orgRequest(e, "POST", "/settings/server", nil, nil).Code)
	h := tc.handler
	h.SetAuthMode(auth.AuthModeHostedSSO)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", IsServerAdmin: true})
	require.ErrorIs(t, h.requireServerAdmin(ctx), authz.ErrDenied)
	hosted := NewStoreTestContext(t)
	owner, err := hosted.stores.Organizations.BindHostedOwner(t.Context(), "tenant", "tenant@example.com")
	require.NoError(t, err)
	require.False(t, owner.IsServerAdmin)
	require.Equal(t, "owner", owner.Role)
}
