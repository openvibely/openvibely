package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/xfixture"
	"github.com/stretchr/testify/require"
)

func TestXOAuthAccountsHTTP(t *testing.T) {
	for _, origin := range []string{"http://127.0.0.1:9111", "https://ov.example.org"} {
		t.Run(origin, func(t *testing.T) { testXHTTP(t, origin, "GET /2/activity/stream") })
	}
}
func TestBrowserFunctional_XPermissionSenderBrowser(t *testing.T) {
	testXHTTP(t, "http://127.0.0.1:9111", "permissions browser")
}
func TestXOAuthInheritedSenderFailure(t *testing.T) {
	testXHTTP(t, "http://127.0.0.1:9111", "sender verification")
}
func TestXSettingsAssignments(t *testing.T) {
	testXHTTP(t, "http://127.0.0.1:9111", "settings")
}
func TestXOAuthBrowserReloadFailure(t *testing.T) {
	testXHTTP(t, "http://127.0.0.1:9111", "reload failed")
}
func TestXOutboundTargetAccounts(t *testing.T) {
	testXHTTP(t, "http://127.0.0.1:9111", "targets")
}
func TestXPostingOnlyReconnectHTTP(t *testing.T) {
	testXHTTP(t, "http://127.0.0.1:9111", "revoked")
}
func TestXFailedPollingStatusHTTP(t *testing.T) {
	testXHTTP(t, "http://127.0.0.1:9111", "failed poll")
}
func TestXStreamThrottleHTTP(t *testing.T) {
	testXHTTP(t, "https://ov.example.org", "throttle")
}
func TestXPermanentStreamRejectionHTTP(t *testing.T) {
	for _, endpoint := range []string{"GET /2/activity/stream", "GET /2/activity/subscriptions", "POST /2/activity/subscriptions"} {
		t.Run(endpoint, func(t *testing.T) { testXHTTP(t, "https://ov.example.org", "400 "+endpoint) })
	}
}
func TestXSubscriptionDeniedHTTP(t *testing.T) {
	for _, method := range []string{"GET", "POST"} {
		t.Run(method, func(t *testing.T) { testXHTTP(t, "https://ov.example.org", method+" /2/activity/subscriptions") })
	}
}
func testXHTTP(t *testing.T, origin, failure string) {
	throttle := failure == "throttle"
	h, e, _, env := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Accounts")
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	// Seed the legacy target before connecting either account.
	var legacyTargetID string
	if failure == "targets" {
		legacyTargetID = persistence.NewID()
		old := models.ChannelTarget{ID: legacyTargetID, ProjectID: p.ID, Platform: "x", TargetKind: "account", TargetID: "me", Name: "news"}
		require.NoError(t, env.ChannelTargets.ReplaceProjectTargets(ctx, p.ID, []models.ChannelTarget{old}))
	}
	db := env.ChannelConnections.(persistence.XStore)
	m := channel.NewManager(3, db)
	defer m.Shutdown(ctx)
	router := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.ConfigureConnections(db, m, db.Authorize)
	h.SetChannelMessageRouter(router)
	s := service.NewXService(env.Settings, env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, nil)
	s.SetRuntime(nil, nil, nil, nil, nil, nil, nil, router)
	s.SetRepositories(env.XAuth, nil, nil)
	api := &xfixture.API{Streams: make(chan *io.PipeWriter, 2)}
	var deny, failRevoke, failRemoval atomic.Bool
	deny.Store(true)
	live := events.NewBroadcaster()
	sub, err := live.SubscribeProject(p.ID)
	require.NoError(t, err)
	defer live.Unsubscribe(sub)
	bearer := ""
	if strings.HasPrefix(origin, "https:") {
		bearer = "app-bearer"
	}
	var polls, refreshed, unsubscribed, revoked sync.Map
	var rotated atomic.Bool
	var newStreams, handleLookups, idLookups atomic.Int32
	api.Hook = func(req *http.Request) (int, string) {
		switch req.URL.Path {
		case "/2/users/by/username/jimbob":
			handleLookups.Add(1)
		case "/2/users/77":
			idLookups.Add(1)
		}
		if failure == "sender verification" && req.URL.Path == "/2/users/77" && req.Header.Get("Authorization") == "Bearer access-22" {
			return 404, `{}`
		}
		if req.URL.Path == "/2/media/upload/initialize" {
			return 400, `{}`
		}
		if req.URL.Path == "/2/oauth2/revoke" {
			revoked.Store(req.FormValue("token"), true)
			if failRevoke.Load() {
				return 503, `{}`
			}
		}
		if req.Method == "DELETE" && strings.HasPrefix(req.URL.Path, "/2/activity/subscriptions/") {
			if failRemoval.Load() {
				return 503, "{}"
			}
			unsubscribed.Store(strings.TrimPrefix(req.URL.Path, "/2/activity/subscriptions/"), true)
		}
		if req.URL.Path == "/2/oauth2/token" && req.FormValue("grant_type") == "refresh_token" {
			if failure == "revoked" && req.FormValue("refresh_token") == "refresh-11" {
				return 400, `{"error":"invalid_grant"}`
			}
			client, secret, ok := req.BasicAuth()
			if failure != "revoked" && (!ok || client != "app" || secret != "replacement-secret") {
				return 401, "{}"
			}
			refreshed.Store(req.FormValue("refresh_token"), true)
		}
		if req.URL.Path == "/2/activity/stream" && rotated.Load() {
			if req.Header.Get("Authorization") != "Bearer replacement-bearer" {
				return 403, "{}"
			}
			newStreams.Add(1)
		}
		if deny.Load() {
			if throttle && req.URL.Path == "/2/activity/stream" {
				return 429, `{"limit_scope":"app","retry_after":90}`
			}
			if "400 "+req.Method+" "+req.URL.Path == failure {
				return 400, "{}"
			}
			if req.Method+" "+req.URL.Path == failure {
				return 403, "{}"
			}
		}
		if strings.HasSuffix(req.URL.Path, "/mentions") {
			account := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer access-")
			if req.URL.Path != "/2/users/"+account+"/mentions" || req.URL.Query().Get("start_time") == "" {
				t.Error("incorrect poll")
			}
			polls.Store(account, true)
			if failure == "failed poll" {
				return 503, "{}"
			}
			return 200, `{"data":[]}`
		}
		if bearer == "" && !rotated.Load() && strings.HasPrefix(req.URL.Path, "/2/activity/") {
			t.Error("unexpected activity request")
		}
		return 0, ""
	}
	h.SetXAccounts(service.OpenXAccounts(t.Context(), db, s, origin+"/channels/x/oauth/callback", xfixture.LoadKey, api))
	h.xAccounts.SetAlertService(service.NewAlertService(env.Alerts, live))
	call := func(path, body string, cookie *http.Cookie, status int) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, origin+"/channels/x/"+path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		if (failure == "settings" || failure == "reload failed" || failure == "sender verification") && strings.HasPrefix(path, "oauth/callback") && status == 200 {
			req.Header.Set("Accept", "text/html")
		}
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
		for _, secret := range []string{"replacement-secret", "replacement-bearer", "private-secret", "access-", "refresh-", "code_verifier"} {
			require.NotContains(t, rec.Body.String(), secret)
		}
		return rec
	}
	query := "?project_id=" + p.ID
	connect := func(id, existing string, scopes []string) {
		t.Helper()
		options := `"Intake":true`
		if failure == "revoked" {
			options = `"Intake":false`
		}
		if existing != "" {
			options += `,"Connection":"` + existing + `","Revision":1`
		}
		encoded, err := json.Marshal(scopes)
		require.NoError(t, err)
		rec := call("oauth/start"+query, `{"Client":"app",`+options+`,"AppBearer":"`+bearer+`","Secret":"private-secret","AppCap":1000,"Cap":100,"Estimate":1,"AutomationConsent":true,"Scopes":`+string(encoded)+`}`, nil, 200)
		var start struct{ URL string }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &start))
		u, err := url.Parse(start.URL)
		require.NoError(t, err)
		q := u.Query()
		require.ElementsMatch(t, strings.Fields("tweet.read users.read offline.access tweet.write media"), strings.Fields(q.Get("scope")))
		require.Equal(t, "S256", q.Get("code_challenge_method"))
		api.Bind(id, q.Get("code_challenge"))
		cb := "oauth/callback?code=" + id + "&state=" + q.Get("state")
		cookie := rec.Result().Cookies()[0]
		require.True(t, cookie.HttpOnly)
		require.Equal(t, strings.HasPrefix(origin, "https:"), cookie.Secure)
		call(cb, "", nil, 400)
		if failure == "reload failed" {
			require.NoError(t, m.Shutdown(ctx))
		}
		callback := call(cb, "", cookie, 200)
		if failure == "sender verification" && id == "22" {
			require.Contains(t, callback.Body.String(), `"status":"sender_verification_failed"`)
		}
		if failure == "reload failed" {
			accounts, err := h.xAccounts.List(ctx, p.ID)
			require.NoError(t, err)
			require.Len(t, accounts, 1)
			require.Contains(t, callback.Body.String(), `"id":"`+accounts[0].Connection.ID+`"`)
			require.Contains(t, callback.Body.String(), `"status":"reload_failed"`)
			// Reusing the consumed state fails before any grant can be saved.
			require.Contains(t, call(cb, "", cookie, 200).Body.String(), `"status":"authorization_failed"`)
		}
		if failure == "settings" {
			require.Contains(t, callback.Body.String(), `"status":"connected"`)
			require.Contains(t, callback.Body.String(), "ov-x-result")
			require.NotContains(t, callback.Body.String(), q.Get("state"))
		}
		call(cb, "", cookie, 403)
	}
	requested := []string{"tweet.write", "media"}
	connect("11", "", requested)
	if failure == "sender verification" {
		changes := []channel.Changes{{Provider: "x"}}
		rows, err := router.Permissions(ctx, p.ID, changes, false)
		require.NoError(t, err)
		changes[0].Version = rows[0].Version
		changes[0].Edits = []channel.Edit{
			{IDs: []string{""}, Field: "inbound.account", Op: "mode", Mode: "all"},
			{IDs: []string{""}, Field: "inbound.sender", Op: "mode", Mode: "list"},
			{IDs: []string{""}, Field: "inbound.sender", Op: "add", Members: []channel.Member{{ID: "77", RunAs: models.BootstrapUserID}}},
		}
		// An older connection can have a binding without a shared identity.
		a := rows[0].Accounts[0]
		proof := channel.BotProof{Connection: a.ID, Field: "inbound.sender", ID: "77", Revision: a.Revision}
		_, err = env.ChannelConnections.Permissions(channel.WithBotProofs(ctx, map[channel.BotProof]bool{proof: true}), p.ID, changes, true)
		require.NoError(t, err)
		connect("22", "", requested)
		accounts, err := h.xAccounts.List(ctx, p.ID)
		require.NoError(t, err)
		require.Len(t, accounts, 2)
		for _, a := range accounts {
			listening, err := db.XListening(ctx, a.Connection.ID)
			require.NoError(t, err)
			require.Equal(t, a.Connection.Account == "11", listening)
		}
		return
	}
	if failure == "permissions browser" {
		chrome := findChromeForBrowserTest(t)
		if chrome == "" || testing.Short() {
			t.Skip("requires Chrome")
		}
		access := service.NewProjectAccessService(env.ProjectAccess)
		h.SetOrganizationService(service.NewOrganizationService(env.Organizations, "test"))
		h.SetProjectAccessService(access)
		router.SetProjectAuthorization(access, false)
		actor, _ := models.PrincipalFromContext(ctx)
		checkPermissionsBrowser(t, chrome, e, actor, p.ID, permissionBrowserCommon+`
   const field=key=>Array.from(root.querySelectorAll('.cp-field')).find(f=>JSON.parse(f.dataset.fieldId)[2]===key);
   const send=async()=>{
    field('inbound.sender').click();
    assert(!q('[aria-label="Run as for Allow all"]'),'shared user');
    q('.cp-popup input').value='@jimbob';click('Add');
    await wait(()=>q('[aria-label="Run as for 77"]'));
    assert(!q('[aria-label="Run as for 77"]').value,'unexpected mapping');
    pick('Run as for 77','local-owner');click('Access list');
    await wait(()=>!q('[data-save]').hidden);
   };
   await send(); q('[data-cancel]').click();
   await wait(()=>q('[data-save]').hidden);
   await send(); click('Save changes');await wait(()=>q('[data-save]').hidden);
   field('inbound.sender').click();assert(q('[aria-label="Run as for 77"]').value==='local-owner','lost mapping');click('Done');
   for(const [key,id] of [['inbound.account','11'],['outbound.account','me'],['outbound.user','77'],['outbound.public','77']]){
    if(key==='outbound.account')click('Outbound');
    field(key).click(); const input=q('.cp-popup input');
    if(key.endsWith('account'))assert(input.value===id && input.readOnly,'OAuth subject');
    else input.value=key==='outbound.user'?'77':'@jimbob';
    click('Add');await wait(()=>q('[aria-label="Remove '+id+'"]'));
    click('Access list');await wait(()=>!q('[data-save]').hidden);
    click('Save changes');await wait(()=>q('[data-save]').hidden);
   }
   click('Inbound');click('Defaults');field('inbound.sender').click();
   q('.cp-popup input').value='@jimbob';click('Add');
   await wait(()=>q('[aria-label="Run as for 77"]'));
   click('Access list');await wait(()=>!q('[data-save]').hidden);
   click('Save changes');await wait(()=>q('[data-save]').hidden);
   field('inbound.sender').click();
   assert(q('[aria-label="Run as for 77"]').value==='local-owner','default sender missing');
   assert(!q('.cp-popup .text-warning'),'unused defaults marked unverified');
   q('[aria-label="Remove 77"]').click();
   q('.cp-popup input').value='@jimbob';click('Add');
   await wait(()=>q('[aria-label="Run as for 77"]'));
   assert(q('[aria-label="Run as for 77"]').value==='local-owner','refresh lost mapping');
   click('Done');await wait(()=>!q('[data-save]').hidden);
   click('Save changes');await wait(()=>q('[data-save]').hidden);
   click('Accounts');assert(field('inbound.sender').getAttribute('aria-description').includes('List overridden'),'missing X sender override');
   field('inbound.sender').click();click('Reset list to default (1)');await wait(()=>!q('[data-save]').hidden);
   click('Save changes');await wait(()=>q('[data-save]').hidden);
   field('inbound.sender').click();assert(q('[aria-label="Run as for 77"]').value==='local-owner','missing inherited sender');
   pick('Run as for 77','');pick('Run as for 77','local-owner');click('Done');await wait(()=>!root.inert);
   assert(q('[data-save]').hidden,'reverted X Run as staged an account override');
  `)
		require.EqualValues(t, 5, handleLookups.Load(), "each handle entry must resolve live, including after Cancel")
		require.Zero(t, idLookups.Load(), "the verified ID must be reused on Save and across lists")
		snap, err := db.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x"}}, false)
		require.NoError(t, err)
		require.Len(t, snap[0].Defaults["inbound.sender"].Members, 1)
		require.True(t, snap[0].Accounts[0].Values["inbound.sender"].InheritsList)
		for _, key := range []string{"inbound.sender", "inbound.account", "outbound.account", "outbound.user", "outbound.public"} {
			v := snap[0].Accounts[0].Values[key]
			require.Equal(t, "list", v.Mode, key)
			require.Len(t, v.Members, 1, key)
		}
		return
	}
	if failure == "reload failed" {
		return
	}
	if failure == "targets" {
		h.SetChannelTargetRepo(env.ChannelTargets)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/channels/outbound-targets"+query, nil).WithContext(ctx)
		require.NoError(t, h.handleOutboundTargetsFragment(e.NewContext(req, rec)))
		require.Contains(t, rec.Body.String(), `selected>@user11</option>`)
	}
	connect("22", "", requested)
	_, errList := h.xAccounts.List(ctx, p.ID)
	require.NoError(t, errList)
	var accounts []service.XStatus
	require.NoError(t, json.Unmarshal(call("accounts"+query, "", nil, 200).Body.Bytes(), &accounts))
	require.Len(t, accounts, 2)
	if failure == "all projects deletion" || failure == "all projects cleanup failure" {
		failRevoke.Store(failure == "all projects cleanup failure")
		checkAllProjectsChannelBulkDelete(t, h, e, env, p.ID, accounts, &revoked, failRevoke.Load())
		return
	}
	if failure == "settings" {
		other := createProject(t, h, "Assigned project")
		// No accounts are assigned here yet. Only the organization app limit is shared.
		lookup := `{"Operation":"lookup_app","Client":"app"}`
		path := "accounts?project_id=" + other.ID
		require.JSONEq(t, `{"AppCap":1000}`, call(path, lookup, nil, 200).Body.String())
		require.JSONEq(t, `{"AppCap":0}`, call(path, `{"Operation":"lookup_app","Client":"new"}`, nil, 200).Body.String())
		call("accounts?project_id=missing", lookup, nil, 403)
		call("oauth/start?project_id="+other.ID, `{"Client":"app","AppCap":1000,"Cap":100,"Estimate":1}`, nil, 200)
		h.SetOrganizationService(service.NewOrganizationService(env.Organizations, "test"))
		h.SetProjectAccessService(service.NewProjectAccessService(env.ProjectAccess))
		now := time.Now().Unix()
		for _, id := range []string{"editor", "maintainer", "viewer", "outside", "admin"} {
			role := "member"
			if id == "admin" {
				role = "admin"
			}
			require.NoError(t, env.Organizations.CreateInvitation(ctx, models.BootstrapUserID, id, id, role, now+600))
			_, err := env.Organizations.AcceptInvitation(ctx, id, now, models.Account{UserID: id, Username: id, PasswordHash: "fixture"}, "", "")
			require.NoError(t, err)
		}
		require.NoError(t, env.ProjectAccess.SetMembers(ctx, models.BootstrapUserID, p.ID, map[string]string{"editor": "editor", "maintainer": "maintainer", "viewer": "viewer"}))
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, other.ID, "outside", "editor"))
		req := httptest.NewRequest("GET", "/channels"+query, nil).WithContext(ctx)
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		require.NoError(t, h.handleChannels(e.NewContext(req, rec)))
		body := rec.Body.String()
		require.NotContains(t, body, "data-x-authors")
		require.NotContains(t, body, "data-x-verify")
		rec = httptest.NewRecorder()
		require.NoError(t, h.channelPermissions(e.NewContext(httptest.NewRequest("GET", "/channels/permissions"+query, nil).WithContext(ctx), rec)))
		_, authorHTML, found := strings.Cut(rec.Body.String(), `<template data-x-users>`)
		require.True(t, found)
		options, _, _ := strings.Cut(authorHTML, "</template>")
		for _, id := range []string{models.BootstrapUserID, "admin", "maintainer", "editor"} {
			require.Contains(t, options, `data-user="`+id+`"`)
		}
		require.NotContains(t, options, `data-user="viewer"`)
		require.NotContains(t, options, `data-user="outside"`)
		require.Contains(t, body, `value="viewer"`, "other channels retain organization options")
		disabled := models.ChannelSenderOptions{Actor: models.Principal{Role: "owner"}, Users: []models.OrgUser{
			{Principal: models.Principal{UserID: "editor"}, Disabled: true},
		}}
		eligible, err := h.xAuthorOptions(models.WithChannelSenderOptions(ctx, disabled), p.ID)
		require.NoError(t, err)
		require.Empty(t, eligible)
		require.Equal(t, 1, strings.Count(body, `id="x_config_modal"`))
		require.Equal(t, 1, strings.Count(body, `data-x-form class=`))
		require.Contains(t, body, `onclick="openXConfigModal()"`)
		for _, a := range accounts {
			require.Contains(t, body, `data-card-select-id="channel:x:1:`+a.Connection.ID+":"+a.AssignmentSetRevision+`"`)
		}
		op := service.XManage{Operation: "assignment", Project: other.ID, Connection: accounts[0].Connection.ID, Revision: 1}
		apply := func(status int) {
			b, err := json.Marshal(op)
			require.NoError(t, err)
			call("accounts"+query, string(b), nil, status)
		}
		apply(200)
		op.Operation, op.Project = "save_settings", ""
		op.Settings = &persistence.XSettings{Assignments: []persistence.XAssignmentEdit{{Project: other.ID, Active: true}}}
		apply(200)
		apply(409)
		list, err := h.xAccounts.List(ctx, other.ID)
		require.NoError(t, err)
		require.Len(t, list, 1)
		require.Equal(t, op.Connection, list[0].Connection.ID)
		sharedRevision := list[0].AssignmentSetRevision
		op.Settings.Assignments[0] = persistence.XAssignmentEdit{Project: other.ID, Revision: list[0].Assignment.Revision}
		apply(200)
		list, err = h.xAccounts.List(ctx, other.ID)
		require.NoError(t, err)
		require.Empty(t, list)
		list, err = h.xAccounts.List(ctx, p.ID)
		require.NoError(t, err)
		require.Len(t, list, 2)
		for _, revision := range []string{accounts[0].AssignmentSetRevision, sharedRevision} {
			call("accounts"+query, `{"Operation":"disconnect","Connection":"`+op.Connection+`","Revision":1,"AssignmentSetRevision":"`+revision+`"}`, nil, 409)
		}
		// A stale destination must roll back the default and shared cap too.
		before, err := db.XLoad(ctx, op.Connection)
		require.NoError(t, err)
		enabled := false
		op.AppRevision, op.AppCap = accounts[0].AppRevision, 1200
		op.Settings = &persistence.XSettings{Enabled: &enabled, Assignments: []persistence.XAssignmentEdit{
			{Project: p.ID, Active: true, Default: true, Revision: accounts[0].Assignment.Revision},
			{Project: other.ID, Active: true, Revision: 1},
		}}
		apply(409)
		unchanged, err := db.XLoad(ctx, op.Connection)
		require.NoError(t, err)
		require.True(t, unchanged.C.Enabled)
		require.Equal(t, before.AppCap, unchanged.AppCap)
		op.Settings.Assignments[1].Revision = 2
		apply(200)
		after, err := db.XLoad(ctx, op.Connection)
		require.NoError(t, err)
		require.False(t, after.C.Enabled)
		require.Equal(t, op.AppCap, after.AppCap)
		require.Equal(t, before.Version, after.Version)
		a, err := db.Assignment(ctx, p.ID, op.Connection)
		require.NoError(t, err)
		require.True(t, a.Default)
		enabled = true
		op.Revision = after.C.Revision
		op.AppRevision, op.AppCap = "", 0
		op.Settings.Assignments = []persistence.XAssignmentEdit{{Project: other.ID, Revision: 3}}
		apply(200)
		after, err = db.XLoad(ctx, op.Connection)
		require.NoError(t, err)
		require.True(t, after.C.Enabled)
		a, err = db.Assignment(ctx, other.ID, op.Connection)
		require.NoError(t, err)
		require.False(t, a.Active)
		// Author-only changes are scoped to the selected project and keep the grant intact.
		op.Revision = after.C.Revision
		op.Settings = &persistence.XSettings{AddAuthors: []persistence.XAuthor{{XUserID: "77", ApplicationUserID: models.BootstrapUserID}}}
		apply(200)
		authors, err := env.XAuth.ListByProject(ctx, p.ID)
		require.NoError(t, err)
		require.Len(t, authors, 1)
		require.Equal(t, models.BootstrapUserID, authors[0].VerifiedBy)
		op.Settings.RemoveAuthors = []string{authors[0].ID}
		op.Settings.AddAuthors[0].ApplicationUserID = "missing"
		apply(403)
		retained, err := env.XAuth.ListByProject(ctx, p.ID)
		require.NoError(t, err)
		require.Equal(t, authors, retained)
		op.Settings.AddAuthors = nil
		apply(200)
		apply(409)
		authors, err = env.XAuth.ListByProject(ctx, p.ID)
		require.NoError(t, err)
		require.Empty(t, authors)
		saved, err := db.XLoad(ctx, op.Connection)
		require.NoError(t, err)
		require.Equal(t, after.Version, saved.Version)
		require.Equal(t, after.C.Revision, saved.C.Revision)
		return
	}
	if failure == "revoked" {
		var id string
		var saved []string
		for _, a := range accounts {
			if a.Connection.Account == "11" {
				id = a.Connection.ID
				saved = a.Options.Scopes
			}
			require.Eventually(t, func() bool { return m.Status(a.Connection.ID, time.Hour).State == "ready" }, 3*time.Second, 10*time.Millisecond)
		}
		for range 2 {
			require.NoError(t, h.xAccounts.RefreshGrants(ctx, 3*time.Hour))
		}
		list, err := h.xAccounts.List(ctx, p.ID)
		require.NoError(t, err)
		for _, a := range list {
			require.Equal(t, a.Connection.Account != "11", a.Connected())
		}
		rows, err := env.Alerts.ListByProject(ctx, p.ID, 10)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Contains(t, rows[0].Title, "@user11")
		select {
		case ev := <-sub:
			require.Equal(t, "x_reauthorize", ev.AlertSource)
			require.Equal(t, "warning", ev.AlertSeverity)
		case <-time.After(time.Second):
			t.Fatal("missing reconnect toast")
		}
		require.Empty(t, sub)
		req := httptest.NewRequest("GET", "/channels"+query, nil).WithContext(ctx)
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		require.NoError(t, h.handleChannels(e.NewContext(req, rec)))
		require.Equal(t, 1, strings.Count(rec.Body.String(), `badge badge-warning">Reconnect required`))
		require.Contains(t, saved, "offline.access")
		connect("11", id, saved)
		call("oauth/start"+query, `{"Client":"app","Cap":100,"Estimate":1,"AutomationConsent":true,"Scopes":["offline.access","unsupported"]}`, nil, 403)
		rows, err = env.Alerts.ListByProject(ctx, p.ID, 10)
		require.NoError(t, err)
		require.Empty(t, rows)
		require.Eventually(t, func() bool {
			current, e := h.xAccounts.List(ctx, p.ID)
			return e == nil && len(current) == 2 && current[0].Connected() && current[1].Connected()
		}, 3*time.Second, 10*time.Millisecond)
		return
	}
	_, err = db.Resolve(ctx, p.ID, "x", "")
	require.Error(t, err)
	require.NoError(t, env.XAuth.Create(ctx, &models.XAuthorizedUser{ProjectID: p.ID, XUserID: "77", ApplicationUserID: models.BootstrapUserID}))
	for _, v := range accounts {
		o, err := db.Resolve(ctx, p.ID, "x", v.Connection.ID)
		require.NoError(t, err)
		require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: "77", RunAs: models.BootstrapUserID}, false))
	}
	change := channel.Changes{Provider: "x"}
	snap, err := db.Permissions(ctx, p.ID, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	for field, mode := range map[string]string{"inbound.sender": "all", "inbound.account": "all", "actions.send": "allow", "actions.thread": "allow", "actions.media": "allow", "outbound.account": "all"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: field, Op: "mode", Mode: mode})
	}
	_, err = db.Permissions(ctx, p.ID, []channel.Changes{change}, true)
	require.NoError(t, err)
	for _, v := range accounts {
		polls.Delete(v.Connection.Account)
		require.NoError(t, m.Reconnect(v.Connection.ID))
	}
	require.Eventually(t, func() bool { _, first := polls.Load("11"); _, second := polls.Load("22"); return first && second }, 3*time.Second, 10*time.Millisecond)
	if failure == "failed poll" {
		require.Eventually(t, func() bool {
			status := h.xProjectStatus(ctx, p.ID)
			return status.Configured && !status.Connected && strings.Count(status.LastError, "Mention poll failed") == 2
		}, 3*time.Second, 10*time.Millisecond)
		return
	}
	require.Eventually(t, func() bool {
		status := h.xProjectStatus(ctx, p.ID)
		return status.Connected && status.Running && (bearer != "" || status.LastError == "")
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, json.Unmarshal(call("accounts"+query, "", nil, 200).Body.Bytes(), &accounts))
	if failure == "targets" {
		form := url.Values{
			"project_id": {p.ID}, "target_row_id": {legacyTargetID, ""}, "target_platform": {"x", "x"},
			"target_name": {"news", "support"}, "target_target_id": {"me", "me"},
			"target_thread_id": {"", ""}, "target_is_home": {"true", "false"}, "target_default_subject": {"", ""},
		}
		save := func(first, second string, success bool) string {
			t.Helper()
			form["target_connection_id"] = []string{first, second}
			req := httptest.NewRequest("POST", "/channels/send-message-explicit-targets", strings.NewReader(form.Encode())).WithContext(ctx)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			require.NoError(t, h.handleSendMessageExplicitTargets(e.NewContext(req, rec)))
			require.Equal(t, success, rec.Header().Get("HX-Trigger") == "outbound-targets-card-refresh", rec.Body.String())
			return rec.Body.String()
		}
		a, b := accounts[0].Connection, accounts[1].Connection
		save(a.ID, "", false)
		save(a.ID, "other-project", false)
		save(a.ID, a.ID, false)
		body := save(a.ID, b.ID, true)
		require.NotContains(t, body, `selected>@user`)
		for i, name := range form["target_name"] {
			c := accounts[i].Connection
			require.Contains(t, body, `name="target_connection_id" value="`+c.ID+`"`)
			saved, err := env.ChannelTargets.FindByName(ctx, p.ID, "x", name)
			require.NoError(t, err)
			require.Equal(t, c.ID, saved.ConnectionID)
			form["target_row_id"][i] = saved.ID
			if i == 0 {
				require.Equal(t, legacyTargetID, saved.ID)
			}
			result := router.Send(ctx, p.ID, service.SendMessageRequest{Target: "x:#" + name, Message: name})
			require.True(t, result.OK, result.Error)
			require.Equal(t, c.Account+":"+name, api.Writes[i])
		}
		draft := url.Values{"project_id": {p.ID}, "target_platform": {"x"}, "target_target_id": {"me"}, "target_connection_id": {b.ID}}
		req := httptest.NewRequest("POST", "/channels/outbound-targets/test-draft", strings.NewReader(draft.Encode())).WithContext(ctx)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		require.NoError(t, h.handleOutboundTargetDraftTest(e.NewContext(req, rec)))
		require.Contains(t, rec.Body.String(), "Test sent")
		require.Equal(t, b.Account+":Test message from OpenVibely", api.Writes[2])
		save(b.ID, a.ID, true)
		save(a.ID, a.ID, false) // A duplicate must leave the swapped bindings intact.
		for i, name := range form["target_name"] {
			saved, err := env.ChannelTargets.FindByName(ctx, p.ID, "x", name)
			require.NoError(t, err)
			require.Equal(t, form["target_row_id"][i], saved.ID)
			require.Equal(t, i == 0, saved.Home)
			result := router.Send(ctx, p.ID, service.SendMessageRequest{Target: "x:#" + name, Message: "after swap"})
			require.True(t, result.OK, result.Error)
			require.Equal(t, accounts[1-i].Connection.Account+":after swap", api.Writes[3+i])
		}
		call("accounts"+query, `{"Operation":"disable","Connection":"`+b.ID+`","Revision":1}`, nil, 200)
		res := router.Send(ctx, p.ID, service.SendMessageRequest{Target: "x:#news", Message: "should not send"})
		require.False(t, res.OK)
		require.Len(t, api.Writes, 5)
		return
	}
	for _, v := range accounts {
		require.True(t, v.Polling)
		require.True(t, v.PollHealthy)
		require.False(t, v.Streaming)
		if strings.HasPrefix(failure, "400 ") {
			require.Zero(t, v.StreamRetryAt)
			require.Contains(t, v.Problem, "rejected")
			continue
		}
		require.Equal(t, bearer != "", v.StreamRetryAt > 0)
		if !throttle && bearer != "" {
			require.Greater(t, v.StreamRetryAt, time.Now().Add(14*time.Minute).Unix())
		}
		c := v.Connection
		require.Eventually(t, func() bool { return m.Status(c.ID, time.Hour).State == "ready" }, 3*time.Second, 10*time.Millisecond)
		call("action"+query, `{"operation":"thread","operation_id":"launch","parts":["first `+c.Account+`","last `+c.Account+`"],"connection_id":"`+c.ID+`"}`, nil, 200)
		require.Contains(t, api.Writes, c.Account+":first "+c.Account)
		require.Contains(t, api.Writes, c.Account+":last "+c.Account)
		before := len(api.Writes)
		call("action"+query, `{"operation":"thread","operation_id":"launch","parts":["changed `+c.Account+`","other `+c.Account+`"],"connection_id":"`+c.ID+`"}`, nil, 200)
		require.Len(t, api.Writes, before+2)
		require.JSONEq(t, "[]", call("accounts"+query, `{"Operation":"uncertain","Connection":"`+c.ID+`","Revision":1}`, nil, 200).Body.String())
		call("accounts"+query, `{"Operation":"reconcile","Connection":"`+c.ID+`","Revision":1,"Attempt":"unknown","Outcome":"not_sent"}`, nil, 409)
		upload := call("action"+query, `{"operation":"media","connection_id":"`+c.ID+`","text":"photo","media":"iVBORw0KGgo="}`, nil, http.StatusBadGateway)
		require.Contains(t, upload.Body.String(), "Media upload failed. Post was not sent.")
		require.Len(t, api.Writes, before+2)
		call("action"+query, `{"operation":"like","connection_id":"`+c.ID+`"}`, nil, 403)
	}
	if strings.HasPrefix(failure, "400 ") {
		return
	}
	alerts, err := env.Alerts.ListByProject(ctx, p.ID, 10)
	require.NoError(t, err)
	if throttle {
		require.Empty(t, alerts)
		for _, v := range accounts {
			require.Zero(t, v.Paused)
			require.Greater(t, v.RateLimits["GET /activity/stream"], time.Now().Unix()+60)
		}
		return
	}
	if bearer == "" {
		require.Empty(t, alerts)
		require.Empty(t, sub)
	} else {
		require.Len(t, alerts, 2)
		for range 2 {
			select {
			case ev := <-sub:
				require.Equal(t, events.AlertCreated, ev.Type)
				require.Equal(t, "x_stream_auth", ev.AlertSource)
				require.Equal(t, "warning", ev.AlertSeverity)
				require.Contains(t, ev.AlertTitle, "polling")
			case <-time.After(time.Second):
				t.Fatal("missing stream toast")
			}
		}
		// A repeated denial must keep the same alerts without another toast.
		for _, v := range accounts {
			polls.Delete(v.Connection.Account)
			require.NoError(t, m.Reconnect(v.Connection.ID))
			require.Eventually(t, func() bool { _, ok := polls.Load(v.Connection.Account); return ok }, 3*time.Second, 10*time.Millisecond)
		}
		require.Empty(t, sub)
		deny.Store(false)
		for _, v := range accounts {
			require.NoError(t, m.Reconnect(v.Connection.ID))
		}
		require.Eventually(t, func() bool { rows, e := env.Alerts.ListByProject(ctx, p.ID, 10); return e == nil && len(rows) == 0 }, 3*time.Second, 10*time.Millisecond)
	}
	id := accounts[0].Connection.ID
	// Rotate through one account, including when the app started without a bearer.
	require.NotEmpty(t, accounts[0].AppRevision)
	require.Equal(t, accounts[0].AppRevision, accounts[1].AppRevision)
	rotate := func(connection, version, patch string, status int) string {
		resp := call("accounts"+query, `{"Operation":"rotate_app","Connection":"`+connection+`","Revision":1,"AppRevision":"`+version+`",`+patch+`}`, nil, status)
		if status != 200 {
			return ""
		}
		var v struct{ AppRevision string }
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &v))
		require.NotEmpty(t, v.AppRevision)
		return v.AppRevision
	}
	before := make(map[string]persistence.XGrant)
	for _, v := range accounts {
		g, e := db.XLoad(ctx, v.Connection.ID)
		require.NoError(t, e)
		before[v.Connection.ID] = g
	}
	pending := call("oauth/start"+query, `{"Client":"app","Cap":100,"Estimate":1}`, nil, 200)
	var start struct{ URL string }
	require.NoError(t, json.Unmarshal(pending.Body.Bytes(), &start))
	urlForConsent, err := url.Parse(start.URL)
	require.NoError(t, err)
	rev := accounts[0].AppRevision
	rotate(id, rev, `"Secret":""`, 403)
	rotate(id, rev, `"AppBearer":"invalid token"`, 403)
	deny.Store(false)
	api.SetStreamBearer("replacement-bearer")
	rotated.Store(true)
	next := rotate(id, rev, `"AppBearer":"replacement-bearer"`, 200)
	require.NotEqual(t, rev, next)
	call("oauth/callback?code=33&state="+urlForConsent.Query().Get("state"), "", pending.Result().Cookies()[0], 409)
	rotate(accounts[1].Connection.ID, rev, `"Secret":"stale"`, 409)
	require.Eventually(t, func() bool {
		list, err := h.xAccounts.List(ctx, p.ID)
		return err == nil && len(list) == 2 && list[0].Streaming && list[1].Streaming && newStreams.Load() == 1
	}, 5*time.Second, 10*time.Millisecond)
	status := h.xProjectStatus(ctx, p.ID)
	require.True(t, status.Connected && status.Running)
	final := rotate(accounts[1].Connection.ID, next, `"Secret":"replacement-secret"`, 200)
	require.NotEqual(t, next, final)
	for key, old := range before {
		after, e := db.XLoad(ctx, key)
		require.NoError(t, e)
		require.Equal(t, old.Token, after.Token)
		require.Equal(t, old.C.Revision, after.C.Revision)
		require.Equal(t, old.AppCap, after.AppCap)
		require.NotEqual(t, old.App, after.App)
		require.NotContains(t, string(after.App), "replacement-")
	}
	setCap := func(version string, cap string, status int) {
		call("accounts"+query, `{"Operation":"set_app_cap","Connection":"`+id+`","Revision":1,"AppRevision":"`+version+`","AppCap":`+cap+`}`, nil, status)
	}
	setCap(final, "0", 403)
	setCap(final, "2000", 200)
	setCap(final, "3000", 409)
	for key := range before {
		updated, err := db.XLoad(ctx, key)
		require.NoError(t, err)
		require.EqualValues(t, 2000, updated.AppCap)
		require.Equal(t, before[key].Cap, updated.Cap)
	}
	require.NoError(t, h.xAccounts.RefreshGrants(ctx, 3*time.Hour))
	for _, v := range accounts {
		_, ok := refreshed.Load("refresh-" + v.Connection.Account)
		require.True(t, ok)
	}
	require.EqualValues(t, 1, newStreams.Load())
	call("accounts"+query, `{"Operation":"test","Connection":"`+id+`","Revision":1}`, nil, 200)
	if failure == "GET /2/activity/subscriptions" {
		warnings, err := live.SubscribeProject(p.ID)
		require.NoError(t, err)
		defer live.Unsubscribe(warnings)
		worker, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); h.xAccounts.RunDisabledCleanup(worker) }()
		defer func() { cancel(); <-done }()
		failRemoval.Store(true)
		rec := call("accounts"+query, `{"Operation":"disable","Connection":"`+id+`","Revision":1}`, nil, 200)
		require.JSONEq(t, `{"disabled":true,"unsubscribed":false}`, rec.Body.String())
		select {
		case ev := <-warnings:
			require.Equal(t, "x_stream_budget", ev.AlertSource)
			require.Equal(t, "warning", ev.AlertSeverity)
		case <-time.After(time.Second):
			t.Fatal("missing removal warning")
		}
		failRemoval.Store(false)
		require.Eventually(t, func() bool {
			g, e := db.XLoad(ctx, id)
			rows, err := env.Alerts.ListByProject(ctx, p.ID, 10)
			return e == nil && !g.C.Enabled && g.Subscription == "" && err == nil && len(rows) == 0
		}, 4*time.Second, 10*time.Millisecond)
		list, err := h.xAccounts.List(ctx, p.ID)
		require.NoError(t, err)
		require.True(t, list[1].Streaming)
		require.EqualValues(t, 1, newStreams.Load())
		return
	}
	if failure == "GET /2/activity/stream" {
		renderCards := func() string {
			req := httptest.NewRequest("GET", "/channels"+query, nil).WithContext(ctx)
			req.Header.Set("HX-Request", "true")
			rec := httptest.NewRecorder()
			require.NoError(t, h.handleChannels(e.NewContext(req, rec)))
			return rec.Body.String()
		}
		selection := "channel:x:1:" + id + ":" + accounts[0].AssignmentSetRevision
		other := "channel:x:1:" + accounts[1].Connection.ID + ":" + accounts[1].AssignmentSetRevision
		cards := renderCards()
		require.True(t, strings.Contains(cards, `data-card-select-id="`+selection+`"`) && strings.Contains(cards, `data-card-select-id="`+other+`"`))
		require.Equal(t, 2, strings.Count(cards, `data-x-delete`))
		require.NotContains(t, cards, `data-channel-delete-url="/channels/x/remove?`)
		require.False(t, strings.Contains(cards, `data-card-select-id="channel:x"`))
		bulk := func(ids ...string) error {
			body, _ := json.Marshal(map[string][]string{"ids": ids})
			req := httptest.NewRequest("DELETE", "/channels/bulk"+query, strings.NewReader(string(body))).WithContext(ctx)
			return h.handleChannelsBulkDelete(e.NewContext(req, httptest.NewRecorder()))
		}
		require.Error(t, bulk(selection, strings.Replace(other, "channel:x:1:", "channel:x:2:", 1)))
		require.True(t, strings.Contains(renderCards(), selection))
		if bearer == "" {
			require.NoError(t, bulk(selection))
		} else {
			req := httptest.NewRequest("POST", "/channels/x/remove"+query+"&selection="+url.QueryEscape(selection), nil).WithContext(ctx)
			req.Header.Set("HX-Request", "true")
			require.NoError(t, h.handleXRemove(e.NewContext(req, httptest.NewRecorder())))
		}
		cards = renderCards()
		require.False(t, strings.Contains(cards, selection))
		require.True(t, strings.Contains(cards, other))
		remaining := h.xProjectStatus(ctx, p.ID)
		require.Equal(t, accounts[1].Connection.DisplayName, remaining.Username)
		_, ok := revoked.Load("refresh-" + accounts[0].Connection.Account)
		require.True(t, ok)
		_, ok = unsubscribed.Load(accounts[0].Connection.Account)
		require.True(t, ok)
		_, ok = revoked.Load("refresh-" + accounts[1].Connection.Account)
		require.False(t, ok)
		_, ok = unsubscribed.Load(accounts[1].Connection.Account)
		require.False(t, ok)
	} else {
		call("accounts"+query, `{"Operation":"disconnect","Connection":"`+id+`","Revision":1}`, nil, 200)
	}
	call("accounts"+query, `{"Operation":"enable","Connection":"`+id+`","Revision":2}`, nil, 409)
	other := accounts[1].Connection.ID
	require.Eventually(t, func() bool { return m.Status(other, time.Hour).State == "ready" }, time.Second*3, time.Millisecond*10)
	o, err := db.Resolve(ctx, p.ID, "x", "")
	require.NoError(t, err)
	require.Equal(t, other, o.ConnectionID)
	if failure == "GET /2/activity/stream" && bearer != "" {
		failRevoke.Store(true)
		req := httptest.NewRequest("POST", "/channels/x/remove"+query+"&selection="+url.QueryEscape("channel:x:1:"+other+":"+accounts[1].AssignmentSetRevision), nil).WithContext(ctx)
		err := h.handleXRemove(e.NewContext(req, httptest.NewRecorder()))
		require.ErrorContains(t, err, "disconnected locally")
		grant, err := db.XLoad(ctx, other)
		require.NoError(t, err)
		require.Empty(t, grant.Token)
		require.False(t, grant.C.Enabled)
	}
}

func TestXOAuthDesktopHandoff(t *testing.T) {
	h, e, _, env := setupTestHandlerWithStores(t)
	project := createProject(t, h, "Desktop X")
	actor := models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID}
	db := env.ChannelConnections.(persistence.XStore)
	manager := channel.NewManager(3, db)
	defer manager.Shutdown(t.Context())
	router := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.ConfigureConnections(db, manager, db.Authorize)
	s := service.NewXService(env.Settings, env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, nil)
	s.SetRuntime(nil, nil, nil, nil, nil, nil, nil, router)
	api := &xfixture.API{}
	h.SetXAccounts(service.OpenXAccounts(t.Context(), db, s, xfixture.Redirect, xfixture.LoadKey, api))
	original := openOAuthURL
	t.Cleanup(func() { openOAuthURL = original })
	var opened string
	openOAuthURL = func(link string) error { opened = link; return nil }
	call := func(target, body string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, target, strings.NewReader(body)).WithContext(models.WithPrincipal(t.Context(), actor))
		if body != "" {
			req.Header.Set("X-OpenVibely-Native-Window", "1")
			req.Header.Set("Origin", "http://localhost")
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "127.0.0.1:23456"
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetPath(req.URL.Path)
		if err := h.xAccountsAPI(c); err != nil {
			e.HTTPErrorHandler(err, c)
		}
		require.Equal(t, want, rec.Code, rec.Body.String())
		return rec
	}
	const native = "http://localhost/channels/x/oauth/"
	query := "?project_id=" + project.ID
	body := `{"Client":"app","Secret":"private-secret","AppCap":500,"Cap":100,"Estimate":1}`
	h.SetDesktopMode(false)
	call(native+"desktop"+query, body, nil, 403)
	h.SetDesktopMode(true)
	call(native+"start"+query, body, nil, 403)
	for _, cancel := range []bool{true, false} {
		start := call(native+"desktop"+query, body, nil, 200)
		require.Empty(t, start.Result().Cookies())
		var result struct{ State string }
		require.NoError(t, json.Unmarshal(start.Body.Bytes(), &result))
		require.NotEmpty(t, result.State)
		require.NotContains(t, opened, "private-secret")
		require.NotContains(t, opened, result.State)
		require.True(t, strings.HasPrefix(opened, "http://127.0.0.1:9111/channels/x/oauth/continue?ticket="))
		status := start.Body.String()
		require.Contains(t, call(native+"status"+query, status, nil, 200).Body.String(), "pending")
		call(native+"status?project_id=other", status, nil, 410)
		call(strings.Replace(opened, "127.0.0.1", "localhost", 1), "", nil, 403)
		actor.UserID = "another-user"
		call(opened, "", nil, 403)
		actor.UserID = models.BootstrapUserID
		step := call(opened, "", nil, 302)
		call(opened, "", nil, 403)
		dest, err := url.Parse(step.Header().Get("Location"))
		require.NoError(t, err)
		require.Equal(t, "x.com", dest.Host)
		require.Equal(t, result.State, dest.Query().Get("state"))
		require.Equal(t, xfixture.Redirect, dest.Query().Get("redirect_uri"))
		cookie := step.Result().Cookies()[0]
		require.True(t, cookie.HttpOnly)
		cb := xfixture.Redirect + "?state=" + result.State
		if cancel {
			cb += "&error=access_denied"
		} else {
			api.Bind("11", dest.Query().Get("code_challenge"))
			cb += "&code=11"
		}
		call(cb, "", nil, 400)
		response := call(cb, "", cookie, 200)
		call(cb, "", cookie, 403)
		require.NotContains(t, response.Body.String(), result.State)
		final := call(native+"status"+query, status, nil, 200)
		if cancel {
			require.Contains(t, final.Body.String(), "authorization_failed")
			continue
		}
		require.Contains(t, response.Body.String(), "return to OpenVibely")
		var saved struct{ Status, ID string }
		require.NoError(t, json.Unmarshal(final.Body.Bytes(), &saved))
		require.Equal(t, "connected", saved.Status)
		require.NotEmpty(t, saved.ID)
		grant, err := db.XLoad(t.Context(), saved.ID)
		require.NoError(t, err)
		require.Equal(t, "11", grant.C.Account)
	}
}
