package handler

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"html"
	"image"
	"image/jpeg"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestAccountProfile(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	ctx := t.Context()
	svc := tc.handler.organizationSvc
	invite, err := svc.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := svc.Accept(ctx, invite, "nico-mercer", "long-member-password", "")
	require.NoError(t, err)
	token, err := svc.NewSession(ctx, member.UserID, time.Hour)
	require.NoError(t, err)
	cookie := &http.Cookie{Name: auth.DefaultCookieName, Value: token}
	const path = "/settings/account"
	require.Equal(t, 302, orgRequest(e, "GET", path, nil, nil).Code)
	page := orgRequest(e, "GET", path, nil, cookie)
	require.Equal(t, 200, page.Code)
	require.Contains(t, page.Body.String(), `id="account-settings-content"`)
	require.Contains(t, page.Body.String(), `data-change`)
	form := url.Values{"action": {"profile"}, "user_id": {models.BootstrapUserID}, "display_name": {" Nico Mercer "}}
	save := func() int { return orgRequest(e, "POST", path, form, cookie).Code }
	require.Equal(t, 403, save())
	form.Set("user_id", member.UserID)
	form.Set("photo", "invalid")
	require.Equal(t, 400, save())
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil))
	form.Set("photo", base64.StdEncoding.EncodeToString(buf.Bytes()))
	require.Equal(t, 204, save())
	me := func() map[string]any {
		var data map[string]any
		r := orgRequest(e, "GET", "/auth/me", nil, cookie)
		require.Equal(t, 200, r.Code)
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &data))
		return data
	}
	data := me()
	require.Equal(t, "Nico Mercer", data["display"])
	require.Equal(t, "nico-mercer", data["username"])
	require.Equal(t, "member", data["role"])
	require.Equal(t, "My Organization", data["org_name"])
	require.Equal(t, map[string]any{"create_path": "/organization/create", "memberships": []any{map[string]any{"id": data["org_id"], "name": "My Organization", "role": "member"}}}, data["org_menu"])
	require.NotEmpty(t, data["photo"])
	owner := orgCookie(t, orgRequest(e, "POST", "/login", url.Values{"username": {"alice"}, "password": {"alice-password-long"}}, nil))
	profiles := func() string {
		page := orgRequest(e, "GET", "/organization", nil, owner)
		require.Equal(t, 200, page.Code)
		return html.UnescapeString(page.Body.String())
	}
	require.Contains(t, profiles(), `data-photo="`+data["photo"].(string)+`"`)
	require.Equal(t, 200, orgRequest(e, "POST", "/organization/create", url.Values{"name": {"Other"}}, owner).Code)
	require.NotContains(t, profiles(), "Nico Mercer")
	require.NotContains(t, profiles(), data["photo"].(string))
	form.Del("photo")
	form.Set("display_name", "")
	require.Equal(t, 204, save())
	require.Equal(t, data["photo"], me()["photo"])
	form.Set("photo", "")
	require.Equal(t, 204, save())
	require.Empty(t, me()["photo"])
	require.Equal(t, "nico-mercer", me()["display"])
}

func TestAccountPassword(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	watch := tc.handler.organizationSvc.WatchMembership(models.BootstrapUserID, models.DefaultOrgID)
	defer watch.Close()
	login := func(password string) *http.Cookie {
		return orgCookie(t, orgRequest(e, "POST", "/login", url.Values{"username": {"alice"}, "password": {password}}, nil))
	}
	cookie, other := login("alice-password-long"), login("alice-password-long")
	form := url.Values{"action": {"password"}, "user_id": {models.BootstrapUserID}, "current": {"wrong"}, "password": {"another-password"}, "confirm": {"another-password"}}
	change := func() int { return orgRequest(e, "POST", "/settings/account", form, cookie).Code }
	require.Equal(t, 400, change())
	require.Empty(t, watch.Drain())
	form.Set("current", "alice-password-long")
	require.Equal(t, 204, change())
	changes := watch.Drain()
	require.Len(t, changes, 1)
	require.Equal(t, models.BootstrapUserID, changes[0].UserID)
	require.True(t, changes[0].CloseConnections)
	require.Equal(t, 200, orgRequest(e, "GET", "/auth/me", nil, cookie).Code)
	require.Equal(t, 401, orgRequest(e, "GET", "/auth/me", nil, other).Code)
	login("another-password")
}

func TestAccountAuthOff(t *testing.T) {
	_, e := organizationTestApp(t, false)
	page := orgRequest(e, "GET", "/settings/account", nil, nil)
	require.Equal(t, 200, page.Code)
	require.NotContains(t, page.Body.String(), `id="account-password-title"`)
	require.Equal(t, 403, orgRequest(e, "POST", "/settings/account", url.Values{"user_id": {models.BootstrapUserID}, "action": {"password"}}, nil).Code)
}
