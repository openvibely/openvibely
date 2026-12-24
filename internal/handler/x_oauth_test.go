package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/xfixture"
	"github.com/stretchr/testify/require"
)

func TestXOAuthAccountsHTTP(t *testing.T) {
	for _, origin := range []string{"http://127.0.0.1:9111", "https://ov.example.org"} {
		t.Run(origin, func(t *testing.T) { testXHTTP(t, origin) })
	}
}
func testXHTTP(t *testing.T, origin string) {
	h, e, _, env := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Accounts")
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	db := env.ChannelConnections.(persistence.XStore)
	m := channel.NewManager(3, db)
	defer m.Shutdown(ctx)
	router := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.ConfigureConnections(db, m, db.Authorize)
	h.SetChannelMessageRouter(router)
	s := service.NewXService(service.XCredentials{}, env.Settings, env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, nil)
	s.SetRuntime(nil, nil, nil, nil, nil, nil, nil, router)
	s.SetRepositories(env.XAuth, nil, nil, nil, nil)
	api := new(xfixture.API)
	h.SetXAccounts(service.NewXAccounts(db, s, xfixture.Key, origin+"/channels/x/oauth/callback", api))
	call := func(path, body string, cookie *http.Cookie, status int) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, origin+"/channels/x/"+path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetPath(req.URL.Path)
		if err := h.xAccountsAPI(c); err != nil {
			e.HTTPErrorHandler(err, c)
		}
		require.Equal(t, status, rec.Code, rec.Body.String())
		for _, secret := range []string{"private-secret", "access-", "refresh-", "code_verifier"} {
			require.NotContains(t, rec.Body.String(), secret)
		}
		return rec
	}
	query := "?project_id=" + p.ID
	for _, id := range []string{"11", "22"} {
		rec := call("oauth/start"+query, `{"Client":"app","Secret":"private-secret","AppCap":1000,"Cap":100,"Estimate":1,"AutomationConsent":true,"Scopes":["tweet.write"]}`, nil, 200)
		var start struct{ URL string }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &start))
		u, err := url.Parse(start.URL)
		require.NoError(t, err)
		q := u.Query()
		require.Equal(t, "S256", q.Get("code_challenge_method"))
		api.Bind(id, q.Get("code_challenge"))
		cb := "oauth/callback?code=" + id + "&state=" + q.Get("state")
		cookie := rec.Result().Cookies()[0]
		require.True(t, cookie.HttpOnly)
		require.Equal(t, strings.HasPrefix(origin, "https:"), cookie.Secure)
		call(cb, "", nil, 400)
		call(cb, "", cookie, 200)
		call(cb, "", cookie, 403)
	}
	_, errList := h.xAccounts.List(ctx, p.ID)
	require.NoError(t, errList)
	var accounts []service.XStatus
	require.NoError(t, json.Unmarshal(call("accounts"+query, "", nil, 200).Body.Bytes(), &accounts))
	require.Len(t, accounts, 2)
	_, err := db.Resolve(ctx, p.ID, "x", "")
	require.Error(t, err)
	change := channel.Changes{Provider: "x"}
	snap, err := db.Permissions(ctx, p.ID, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	for field, mode := range map[string]string{"actions.send": "allow", "actions.thread": "allow", "outbound.account": "all"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: field, Op: "mode", Mode: mode})
	}
	_, err = db.Permissions(ctx, p.ID, []channel.Changes{change}, true)
	require.NoError(t, err)
	for _, v := range accounts {
		c := v.Connection
		require.Eventually(t, func() bool { return m.Status(c.ID, time.Hour).State == "ready" }, 3*time.Second, 10*time.Millisecond)
		call("action"+query, `{"operation":"thread","parts":["first `+c.Account+`","last `+c.Account+`"],"connection_id":"`+c.ID+`"}`, nil, 200)
		require.Contains(t, api.Writes, c.Account+":first "+c.Account)
		require.Contains(t, api.Writes, c.Account+":last "+c.Account)
		call("action"+query, `{"operation":"like","connection_id":"`+c.ID+`"}`, nil, 403)
	}
	id := accounts[0].Connection.ID
	call("accounts"+query, `{"Operation":"test","Connection":"`+id+`","Revision":1}`, nil, 200)
	call("accounts"+query, `{"Operation":"disconnect","Connection":"`+id+`","Revision":1}`, nil, 200)
	call("accounts"+query, `{"Operation":"enable","Connection":"`+id+`","Revision":2}`, nil, 409)
	other := accounts[1].Connection.ID
	require.Eventually(t, func() bool { return m.Status(other, time.Hour).State == "ready" }, time.Second*3, time.Millisecond*10)
	o, err := db.Resolve(ctx, p.ID, "x", "")
	require.NoError(t, err)
	require.Equal(t, other, o.ConnectionID)
}
