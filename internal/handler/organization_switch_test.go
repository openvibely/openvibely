package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/builtinskills"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
)

func TestOrganizationNameUnicodeLimit(t *testing.T) {
	_, e := organizationTestApp(t, true)
	cookie := orgCookie(t, orgRequest(e, "POST", "/login", url.Values{"username": {"alice"}, "password": {"alice-password-long"}}, nil))
	for _, char := range []string{"é", "界", "😀"} {
		for _, tc := range []struct {
			path, name string
			status     int
		}{
			{"/organization/create", strings.Repeat(char, 100), http.StatusOK},
			{"/organization", strings.Repeat(char, 99) + "Z", http.StatusSeeOther},
		} {
			name := tc.name
			post := func(value string) int {
				return orgRequest(e, "POST", tc.path, url.Values{"name": {value}}, cookie).Code
			}
			require.Equal(t, http.StatusBadRequest, post(name+char))
			require.Equal(t, tc.status, post(" "+name+" "))
			require.Contains(t, orgRequest(e, "GET", "/auth/me", nil, cookie).Body.String(), `"org_name":"`+name+`"`)
		}
	}
}

func TestOrganizationCreationInstallsStandaloneSkills(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	h := tc.handler
	root := t.TempDir()
	h.SetAgentSkillRoot(root)
	require.NoError(t, builtinskills.SyncTo(root))
	cookie := orgCookie(t, orgRequest(e, "POST", "/login", url.Values{"username": {"alice"}, "password": {"alice-password-long"}}, nil))
	skills := func() (string, []string) {
		t.Helper()
		user, err := h.organizationSvc.Session(t.Context(), cookie.Value)
		require.NoError(t, err)
		require.NotNil(t, user)
		ctx := models.WithPrincipal(t.Context(), user.Principal)
		req := httptest.NewRequestWithContext(ctx, "GET", "/skills", nil)
		cards, err := h.listStandaloneSkillsInProject(e.NewContext(req, httptest.NewRecorder()))
		require.NoError(t, err)
		var handles []string
		for _, card := range cards {
			handles = append(handles, card.Handle)
		}
		return user.OrgID, handles
	}
	original, bundled := skills()
	require.Len(t, bundled, 6)
	created := orgRequest(e, "POST", "/organization/create", url.Values{"name": {"Studio"}}, cookie)
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	current, installed := skills()
	require.NotEqual(t, original, current)
	require.ElementsMatch(t, bundled, installed)
}

func TestOrganizationRemovalKeepsOtherTabSignedIn(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	s := tc.handler.organizationSvc
	owner := orgCookie(t, orgRequest(e, "POST", "/login", url.Values{"username": {"alice"}, "password": {"alice-password-long"}}, nil))
	invite, err := s.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	bob := orgCookie(t, orgRequest(e, "POST", "/invite", url.Values{"token": {invite}, "username": {"bob"}, "password": {"bobs-long-password"}}, nil))
	require.Equal(t, http.StatusOK, orgRequest(e, "POST", "/organization/create", url.Values{"name": {"Studio"}}, bob).Code)
	studio, err := s.Session(t.Context(), bob.Value)
	require.NoError(t, err)
	require.NotNil(t, studio)
	require.Equal(t, http.StatusOK, orgRequest(e, "POST", "/organization/switch", url.Values{"org_id": {models.DefaultOrgID}}, bob).Code)
	require.Equal(t, http.StatusSeeOther, orgRequest(e, "POST", "/organization/members/"+studio.UserID, url.Values{"action": {"remove"}}, owner).Code)

	// Reuse the same browser cookie for both tabs and a fresh visit.
	removed := orgRequest(e, "GET", "/auth/me?ov_org=default", nil, bob)
	require.Equal(t, http.StatusForbidden, removed.Code)
	require.Equal(t, studio.OrgID, removed.Header().Get("X-OV-Fallback-Org"))
	for _, path := range []string{"/auth/me?ov_org=" + studio.OrgID, "/auth/me"} {
		me := orgRequest(e, "GET", path, nil, bob)
		require.Equal(t, http.StatusOK, me.Code)
		require.Contains(t, me.Body.String(), `"org_id":"`+studio.OrgID+`"`)
	}
}

func TestOrganizationSwitchAndInvite(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	s := tc.handler.organizationSvc
	invite, err := s.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	bob := orgCookie(t, orgRequest(e, "POST", "/invite", url.Values{"token": {invite}, "username": {"bob"}, "password": {"bobs-long-password"}}, nil))
	session := func(c *http.Cookie) *models.OrgUser {
		u, err := s.Session(t.Context(), c.Value)
		require.NoError(t, err)
		require.NotNil(t, u)
		return u
	}
	first := session(bob)
	require.Equal(t, "member", first.Role)
	firstCtx := models.WithPrincipal(t.Context(), first.Principal)
	require.NoError(t, tc.settingsRepo.SetMany(firstCtx, map[string]string{"ui.theme": "dark", "ui.selected_project_id": "removed", "ui.workspace_tabs": "old"}))
	otherToken, err := s.NewSession(firstCtx, first.UserID, time.Hour)
	require.NoError(t, err)
	post := func(path string, form url.Values) *httptest.ResponseRecorder {
		return orgRequest(e, "POST", path, form, bob)
	}
	crossOrigin := httptest.NewRequest("POST", "http://example.com/organization/create?name=wrong", nil)
	crossOrigin.Header.Set("Origin", "https://other.example.com")
	crossOrigin.AddCookie(bob)
	denied := httptest.NewRecorder()
	e.ServeHTTP(denied, crossOrigin)
	require.Equal(t, 403, denied.Code)
	require.Equal(t, 400, post("/organization/create", url.Values{"name": {"  "}}).Code)
	create := post("/organization/create", url.Values{"name": {" Studio "}, "role": {"admin"}})
	require.Equal(t, 200, create.Code, create.Body.String())
	second := session(bob)
	require.NotEqual(t, first.OrgID, second.OrgID)
	require.False(t, second.IsServerAdmin)
	require.Equal(t, "owner", second.Role)
	require.Equal(t, first.OrgID, session(&http.Cookie{Value: otherToken}).OrgID)
	secondCtx := models.WithPrincipal(t.Context(), second.Principal)
	prefs, err := tc.settingsRepo.GetMany(secondCtx, []string{"ui.theme", "ui.workspace_tabs", "ui.selected_project_id"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"ui.theme": "dark"}, prefs)
	// A late create from the first workspace must roll back both rows.
	_, err = s.SelectOrganization(firstCtx, bob.Value, "", "Stale")
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
	memberships, err := s.Store.Memberships(secondCtx)
	require.NoError(t, err)
	require.Len(t, memberships, 2)
	req := httptest.NewRequest("POST", "/ui/preferences", strings.NewReader(`{"pinned_project_ids":[]}`))
	req.AddCookie(bob)
	req.Header.Set("X-Preference-User-ID", first.UserID)
	req.Header.Set("X-Workspace-Org-ID", first.OrgID)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, 409, rec.Code)
	project := &models.Project{Name: "Studio project"}
	require.NoError(t, tc.projectRepo.Create(secondCtx, project))
	save := httptest.NewRequest("POST", "/ui/preferences", strings.NewReader(`{"project_id":"`+project.ID+`","workspace_tabs":{"version":1,"selected":"studio-tab","tabs":[{"id":"studio-tab","kind":"project","project_id":"`+project.ID+`"}]}}`))
	save.Header.Set("X-Preference-User-ID", first.UserID)
	save.Header.Set("X-Workspace-Org-ID", second.OrgID)
	save.AddCookie(bob)
	saved := httptest.NewRecorder()
	e.ServeHTTP(saved, save)
	require.Equal(t, 204, saved.Code, saved.Body.String())
	switchTo := func(id string) int { return post("/organization/switch", url.Values{"org_id": {id}}).Code }
	require.NoError(t, tc.stores.Fixtures.SeedOrganizationOwner(t.Context(), "private", models.BootstrapUserID))
	for _, id := range []string{"private", "missing"} {
		require.Equal(t, 403, switchTo(id))
		require.Equal(t, second.OrgID, session(bob).OrgID)
	}
	require.Equal(t, 200, switchTo(first.OrgID))
	require.Equal(t, "member", session(bob).Role)
	require.Equal(t, 403, post("/organization", url.Values{"name": {"No"}}).Code)
	require.Equal(t, 403, orgRequest(e, "GET", "/organization?ov_org=private", nil, bob).Code)
	require.Equal(t, 403, orgRequest(e, "GET", "/auth/me?ov_org=missing", nil, bob).Code)
	require.Equal(t, 400, orgRequest(e, "GET", "/organization?ov_org=default&ov_org=private", nil, bob).Code)
	fallback := orgRequest(e, "GET", "/tasks?resume=organization", nil, bob)
	require.Equal(t, 200, fallback.Code)
	require.NotContains(t, fallback.Body.String(), "studio-tab")
	require.NotContains(t, fallback.Body.String(), project.ID)
	require.Equal(t, 200, switchTo(second.OrgID))
	require.Equal(t, 403, post("/organization?ov_org=default", url.Values{"name": {"No"}}).Code)
	require.Contains(t, orgRequest(e, "GET", "/auth/me?ov_org=default", nil, bob).Body.String(), `"role":"member"`)
	require.NotContains(t, orgRequest(e, "GET", "/tasks?ov_org=default&resume=organization", nil, bob).Body.String(), "studio-tab")
	restored := orgRequest(e, "GET", "/tasks?resume=organization", nil, bob)
	require.Equal(t, 200, restored.Code)
	require.Contains(t, restored.Body.String(), "studio-tab")
	require.Contains(t, restored.Body.String(), project.ID)
	login := func(name, password string) *http.Cookie {
		return orgCookie(t, orgRequest(e, "POST", "/login", url.Values{"username": {name}, "password": {password}}, nil))
	}
	require.Equal(t, second.OrgID, session(login("bob", "bobs-long-password")).OrgID)
	alice := login("alice", "alice-password-long")
	for _, existing := range []bool{false, true} {
		token, err := s.Invite(secondCtx, second.UserID, "admin")
		require.NoError(t, err)
		form := url.Values{"token": {token}, "org_id": {"default"}}
		var cookie *http.Cookie
		if existing {
			cookie = alice
		} else {
			form.Set("username", "casey")
			form.Set("password", "casey-long-password")
		}
		page := orgRequest(e, "GET", "/invite?token="+token, nil, cookie)
		require.Contains(t, page.Body.String(), "Join Studio")
		join := orgRequest(e, "POST", "/invite", form, cookie)
		require.Equal(t, 303, join.Code, join.Body.String())
		require.Equal(t, "/organization?resume=organization", join.Header().Get("Location"))
		if !existing {
			cookie = orgCookie(t, join)
			require.Equal(t, second.OrgID, session(login("casey", "casey-long-password")).OrgID)
		}
		joined := session(cookie)
		require.Equal(t, second.OrgID, joined.OrgID)
		require.Equal(t, "admin", joined.Role)
		require.Equal(t, 400, orgRequest(e, "POST", "/invite", form, cookie).Code)
		if existing {
			require.Equal(t, 200, orgRequest(e, "POST", "/organization/switch", url.Values{"org_id": {"default"}}, alice).Code)
			require.Equal(t, "owner", session(alice).Role)
			require.NoError(t, s.Store.ChangeMember(secondCtx, second.UserID, joined.UserID, "", true))
			require.Equal(t, 403, orgRequest(e, "POST", "/organization/switch", url.Values{"org_id": {second.OrgID}}, alice).Code)
			require.Equal(t, first.OrgID, session(alice).OrgID)
		}
	}

	// Alice last selected the default organization. Rejoin Studio with her
	// password in a separate browser, then sign in again without a cookie.
	token, err := s.Invite(secondCtx, second.UserID, "member")
	require.NoError(t, err)
	join := orgRequest(e, "POST", "/invite", url.Values{"token": {token}, "username": {"alice"}, "password": {"alice-password-long"}}, nil)
	require.Equal(t, second.OrgID, session(orgCookie(t, join)).OrgID)
	require.Equal(t, second.OrgID, session(login("alice", "alice-password-long")).OrgID)
	require.Equal(t, first.OrgID, session(alice).OrgID)
}

func TestOrganizationAuthOffSelection(t *testing.T) {
	tc, e := organizationTestApp(t, false)
	result := orgRequest(e, "POST", "/organization/create", url.Values{"name": {"Local studio"}}, nil)
	require.Equal(t, 200, result.Code)
	cookie := result.Result().Cookies()[0]
	require.Equal(t, workspaceCookie, cookie.Name)
	require.Contains(t, orgRequest(e, "GET", "/auth/me", nil, cookie).Body.String(), `"org_name":"Local studio"`)
	require.NotContains(t, orgRequest(e, "GET", "/auth/me", nil, nil).Body.String(), `"org_name":"Local studio"`)
	require.Contains(t, orgRequest(e, "GET", "/auth/me?ov_org=default", nil, cookie).Body.String(), `"org_id":"default"`)
	require.Equal(t, 403, orgRequest(e, "GET", "/auth/me?ov_org=missing", nil, cookie).Code)
	u, err := tc.handler.organizationSvc.Session(t.Context(), cookie.Value)
	require.NoError(t, err)
	require.Nil(t, u)
	require.Equal(t, 200, orgRequest(e, "POST", "/organization/switch", url.Values{"org_id": {"default"}}, cookie).Code)
}

func TestBrowserFunctional_OrganizationSwitchBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	tc, e := organizationTestApp(t, true)
	s := tc.handler.organizationSvc
	token, err := s.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := s.Accept(t.Context(), token, "bob", "bob-long-password", "")
	require.NoError(t, err)
	ctx := models.WithPrincipal(t.Context(), user.Principal)
	require.NoError(t, s.Store.UpdateProfile(ctx, user.UserID, "Bob Jones", nil))
	project := &models.Project{Name: "First workspace project"}
	require.NoError(t, tc.projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Accessible task", Category: models.CategoryActive, Status: models.StatusPending}
	require.NoError(t, tc.taskRepo.Create(ctx, task))
	require.NoError(t, tc.stores.ProjectAccess.SetMember(t.Context(), models.BootstrapUserID, "default", user.UserID, "viewer"))
	invite, err := s.Invite(t.Context(), models.BootstrapUserID, "admin")
	require.NoError(t, err)
	offline := pages.SavedServer{ID: "1234567890abcdef", Name: "Offline", URL: "http://127.0.0.1:1", Enabled: true}
	require.NoError(t, tc.handler.storeSavedServers(ctx, []pages.SavedServer{offline}))
	remoteProject := remoteid.ID(offline.ID, "project")
	removedProject := remoteid.ID("aaaaaaaaaaaaaaaa", "project")
	shared := models.SharedProjectID("github.com/acme/offline")
	state, err := json.Marshal(models.WorkspaceTabs{Version: 1, Selected: "restored", Tabs: []models.WorkspaceTab{
		{ID: "restored", Kind: "project", ProjectID: project.ID},
		{ID: "another", Kind: "project", ProjectID: "default"},
		{ID: "offline", Kind: "project", ProjectID: remoteProject},
		{ID: "shared", Kind: "project", ProjectID: shared},
		{ID: "removed-server", Kind: "project", ProjectID: removedProject},
		{ID: "pair", Kind: "split", Tasks: []models.WorkspaceTaskRef{
			{TaskID: remoteid.ID(offline.ID, "keep"), ProjectID: remoteProject},
			{TaskID: remoteid.ID("aaaaaaaaaaaaaaaa", "drop"), ProjectID: removedProject},
		}},
		{ID: "accessible", Kind: "task", Tasks: []models.WorkspaceTaskRef{{TaskID: task.ID, ProjectID: project.ID, Title: task.Title}}},
		{ID: "stale", Kind: "task", Tasks: []models.WorkspaceTaskRef{{TaskID: "old", ProjectID: "removed", Title: "Revoked task"}}},
	}})
	require.NoError(t, err)
	pins, err := json.Marshal([]string{project.ID, "default", remoteProject, shared, removedProject})
	require.NoError(t, err)
	require.NoError(t, tc.settingsRepo.SetMany(ctx, map[string]string{"ui.selected_project_id": project.ID, "ui.workspace_tabs": string(state), "ui.pinned_project_ids": string(pins)}))
	owner := orgCookie(t, orgRequest(e, "POST", "/login", url.Values{"username": {"alice"}, "password": {"alice-password-long"}}, nil))
	runLiveBrowser(t, handlerTestChromePath(t), "/fixture", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fixture/remove" && r.Method == http.MethodPost {
			result := orgRequest(e, "POST", "/organization/members/"+user.UserID, url.Values{"action": {"remove"}}, owner)
			w.WriteHeader(result.Code)
			return
		}
		if r.URL.Path != "/fixture" {
			e.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<!doctype html><iframe width="1200" height="780" src="/login"></iframe><script>
 (async()=>{
 const f=document.querySelector('iframe'),win=()=>f.contentWindow,q=s=>f.contentDocument.querySelector(s);
 const wait=async (fn,label)=>{for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,35))}throw Error(label+' '+win().location.href+' '+f.contentDocument.body.innerText.slice(0,300))};
 const ready=async name=>wait(()=>win().currentAccount?.org_name===name && q('#account-org-list button'),'account '+name);
 const assert=(v,m)=>{if(!v)throw Error(m)};
 const open=()=>q('#sidebar-user-menu-trigger').click();
 const project='`+project.ID+`';
 try {
 await wait(()=>q('form[action="/login"]'),'login form');
 q('[name=username]').value='bob';
 q('[name=password]').value='bob-long-password';
 q('form[action="/login"]').requestSubmit();
 await ready('My Organization');assert(q('#account-org-search').hidden,'single search');
 assert(win().location.pathname==='/tasks/new','login destination');
 assert(q('#project-selector').value===project,'initial project');
 await wait(()=>win().openVibelyTaskTabs,'initial tabs');
 assert(!win().openVibelyTaskTabs.snapshot().tabs.some(t=>t.id==='stale'),'revoked task');
 const reloadSaved=async()=>{
   await wait(()=>!Object.keys(localStorage).some(k=>k.endsWith('.project-preference-outbox.workspace_tabs')),'tab save');
   const previous=f.contentDocument;
   win().location.reload();
   await wait(()=>f.contentDocument!==previous && win().openVibelyTaskTabs,'ordinary reload');
   await ready('My Organization');
   return win().openVibelyTaskTabs.snapshot().tabs;
 };
 const restored=await reloadSaved();
 assert(!restored.some(t=>t.id==='stale'),'revoked task returned after reload');
 assert(restored.some(t=>t.id==='accessible'),'accessible task lost after login');
 assert(!JSON.stringify(restored).includes('`+removedProject+`'),'removed server restored');
 assert(restored.some(t=>t.id==='offline') && restored.some(t=>t.id==='shared'),'offline tabs lost');
 const pair=restored.find(t=>t.id==='pair');
 assert(pair?.kind==='task' && pair.tasks[0].project_id==='`+remoteProject+`','offline task lost');
 const pins=JSON.parse(q('#desktop-project-titlebar').dataset.pinnedProjects);
 assert(pins.includes('`+shared+`') && pins.includes('`+remoteProject+`') && !pins.includes('`+removedProject+`'),'saved pins');
 open();q('#account-org-create').click();
 q('#account-org-dialog .ov-modal-close').click();
 assert(!q('#account-org-dialog').open,'create dialog did not close');
 open();q('#account-org-create').click();const input=q('#account-org-dialog input');
 const editName=value=>{input.value=value;input.dispatchEvent(new (win().Event)('input',{bubbles:true}))};
 editName('😀'.repeat(101));assert(!input.checkValidity(),'long name accepted');
 editName('😀'.repeat(100));assert(input.checkValidity() && input.maxLength===-1,'valid emoji name rejected');
 const checkDiscard=async action=>{
   const before=win().currentAccount.org_id;
   const modal=q('#app_confirm_modal');
   const checkCancel=async (editor,kind)=>{
     editor.value='unsaved edit';
     f.contentDocument.body.append(editor);
     action();
     assert(modal.open && q('#app_confirm_message').textContent.includes('unsaved '+kind),'missing '+kind+' prompt');
     modal.close();
     await wait(()=>!q('#account-org-dialog [type=submit]').disabled,'cancel discard');
     assert(editor.isConnected && editor.value==='unsaved edit','lost '+kind+' edit');
     const account=await (await fetch('/auth/me')).json();
     assert(account.org_id===before && account.org_menu.memberships.length===win().currentAccount.org_menu.memberships.length,'cancel changed organization');
   };
   const builder=f.contentDocument.createElement('textarea');
   builder.dataset.automationYamlBuilder='';
   builder.hasUnsavedAutomationChanges=()=>true;
   await checkCancel(builder,'automation');
   builder.remove();
   const permissions=f.contentDocument.createElement('textarea');
   permissions.dataset.permissions='';
   permissions.confirmLeave=()=>win().openVibelyConfirm('Discard unsaved permission changes?');
   await checkCancel(permissions,'permission');
   action();assert(modal.open,'missing retry prompt');modal.close('confirm');
 };
 editName('Team Two');await checkDiscard(()=>input.form.requestSubmit());
 await ready('Team Two');await wait(()=>win().openVibelyTaskTabs,'empty tabs');open();assert(q('#sidebar-org-badge').textContent==='TT','badge');
 const menuOrder=()=>Array.from(q('#account-org-list').children,row=>row.dataset.name).join('|');
 assert(menuOrder()==='My Organization|Team Two','new organization should stay in alphabetical order');
 assert(q('[aria-current=true] .account-menu-role')?.textContent==='owner','owner');
 assert(!q('#account-org-search').hidden && q('[data-org-id=default] .account-menu-role').textContent==='member','membership');
 assert(!q('#project-selector').innerText.includes('First workspace project')&&!JSON.stringify(win().openVibelyTaskTabs?.snapshot()).includes(project),'stale workspace');
 const invalid=await fetch('/organization/switch',{method:'POST',body:new URLSearchParams({org_id:'missing'})});assert(invalid.status===403,'invalid switch');
 await checkDiscard(()=>q('[data-org-id=default]').click());await ready('My Organization');
 assert(menuOrder()==='My Organization|Team Two' && q('#account-org-list [aria-current=true]').dataset.orgId==='default','switch should change the highlight and keep organization order');
 assert(q('#project-selector').value===project,'saved project');
 await wait(()=>win().openVibelyTaskTabs?.snapshot().tabs.some(t=>t.id==='another'),'saved tabs');
 const taskID='`+task.ID+`';
 const taskTab=()=>q('[data-close-workspace-task="'+taskID+'"]')?.parentElement.querySelector('[data-workspace-tab]');
 assert(taskTab(),'missing saved task tab');
 q('[data-close-workspace-task="'+taskID+'"]').click();
 await wait(()=>!taskTab()&&!Object.keys(localStorage).some(k=>k.endsWith('outbox.workspace_tabs')),'close saved task tab');
 // With storage unavailable, a switch must wait for the latest layout to reach the server.
 const source=win(), originalFetch=source.fetch.bind(source);
 const setItem=source.Storage.prototype.setItem;
 source.Storage.prototype.setItem=function(k,v){if(k.endsWith('outbox.workspace_tabs'))throw Error('quota');return setItem.call(this,k,v)};
 source.fetch=async (url,opts)=>{
   if(url==='/ui/preferences')await new Promise(resolve=>setTimeout(resolve,250));
   return originalFetch(url,opts);
 };
 source.openVibelySaveProjectPreferences({project_id:project});
 const menu=q('template[data-tab-task="'+taskID+'"]').parentElement;
 source.openVibelyTaskTabs.prepareTaskMenu(menu);
 menu.__runTaskTabAction('open');
 assert(taskTab()?.getAttribute('aria-selected')==='true','open new task tab');
 open();q('#account-org-list button:not([aria-current=true])').click();await ready('Team Two');
 open();q('[data-org-id=default]').click();await ready('My Organization');
 await wait(()=>taskTab()?.getAttribute('aria-selected')==='true','return to selected task');
 const fallback={version:1,selected:'gone',tabs:[{id:'gone',kind:'project',project_id:'removed'},{id:'keep',kind:'task',tasks:[{task_id:'`+task.ID+`',project_id:project}]}]};
 win().openVibelySaveProjectPreferences({workspace_tabs:fallback});
 await wait(()=>!Object.keys(localStorage).some(k=>k.endsWith('.project-preference-outbox.workspace_tabs')),'fallback setup');
 open();q('#account-org-list button:not([aria-current=true])').click();await ready('Team Two');
 open();q('[data-org-id=default]').click();await ready('My Organization');
 await wait(()=>win().openVibelyTaskTabs,'fallback tabs');
 const checkFallback=tabs=>assert(tabs.some(t=>t.id==='keep') && tabs.some(t=>t.project_id===project) && !tabs.some(t=>t.id==='gone'),'fallback layout '+JSON.stringify(tabs));
 checkFallback(win().openVibelyTaskTabs.snapshot().tabs);
 checkFallback(await reloadSaved());
 const saved=win().openVibelyTaskTabs.snapshot();
 saved.tabs.push({id:'revoked',kind:'task',tasks:[{task_id:'old',project_id:'removed',title:'Revoked task'}]});
 win().openVibelySaveProjectPreferences({workspace_tabs:saved});
 await wait(()=>!Object.keys(localStorage).some(k=>k.endsWith('.project-preference-outbox.workspace_tabs')),'invite setup');
 open();q('#account-org-list button:not([aria-current=true])').click();await ready('Team Two');
 f.src='/invite?token=`+invite+`';await wait(()=>q('#org-join-submit'),'invite');assert(q('h3').textContent.includes('My Organization'),'destination');q('#org-join-submit').click();
 await ready('My Organization');assert(win().currentAccount.role==='member' && win().currentAccount.org_menu.memberships.length===2,'rejoin changed role');
 await wait(()=>win().openVibelyTaskTabs,'invitation tabs');
 assert(win().location.pathname==='/organization' && !new URL(win().location.href).searchParams.has('resume'),'invitation landing page '+win().location.href);
 const checkInvite=tabs=>{checkFallback(tabs);assert(!tabs.some(t=>t.id==='revoked'),'revoked tab after invitation')};
 checkInvite(win().openVibelyTaskTabs.snapshot().tabs);
 checkInvite(await reloadSaved());
 const picker=()=>q('#org-picker');
 const chooseOther=()=>{
   const field=picker();
   field.value=Array.from(field.options).find(o=>!o.selected).value;
   field.dispatchEvent(new (win().Event)('change',{bubbles:true}));
 };
 assert(!picker().hidden && picker().options.length===2 && picker().value==='default','member picker');
 const identity=q('#org-members [data-user="`+user.UserID+`"] .org-identity');
 assert(identity.textContent.includes('Bob Jones') && identity.textContent.includes('bob') && identity.querySelector('.account-avatar').textContent==='BJ','member identity');
 // Reject the layout on both switch paths. A later retry must save it before leaving.
 const page=win(), fetchPage=page.fetch.bind(page), layout=page.openVibelyTaskTabs.snapshot();
 let attempts=0,blocked=0,switches=0;
 const toast=page.showToast;
 page.showToast=(message,...args)=>{
   if(message.includes('Could not save your open tabs'))blocked++;
   toast?.(message,...args);
 };
 page.fetch=(url,opts)=>{
   if(url==='/organization/switch')switches++;
   if(url==='/ui/preferences' && opts?.body){
     const body=JSON.parse(opts.body);
     if(body.workspace_tabs && ++attempts<=2){
       body.workspace_tabs.selected='missing-tab';
       return fetchPage(url,{...opts,body:JSON.stringify(body)});
     }
   }
   return fetchPage(url,opts);
 };
 page.openVibelySaveProjectPreferences({workspace_tabs:layout});
 open();q('#account-org-list button:not([aria-current=true])').click();
 await wait(()=>blocked===1,'rail switch after rejected save');
 chooseOther();await wait(()=>blocked===2 && !picker().disabled,'settings switch after rejected save');
 assert(!switches && attempts===2 && picker().value==='default','switch after rejected layout');
 checkInvite(page.openVibelyTaskTabs.snapshot().tabs);
 chooseOther();await ready('Team Two');
 assert(attempts===3 && switches===1,'retry before switching');
 assert(win().location.pathname==='/organization' && picker().value===win().currentAccount.org_id && q('#sidebar-org-badge').textContent==='TT','settings destination');
 const orgName=q('#org-name');orgName.value='Edited';orgName.dispatchEvent(new (win().Event)('input',{bubbles:true}));
 chooseOther();const prompt=q('#app_confirm_modal');assert(prompt.open,'discard organization edits');prompt.close();
 await wait(()=>!picker().disabled,'cancel switch');
 assert(orgName.value==='Edited' && picker().value===win().currentAccount.org_id,'lost draft');
 chooseOther();assert(prompt.open,'second discard prompt');prompt.close('confirm');await ready('My Organization');
 assert(win().location.pathname==='/organization' && picker().value==='default','return to settings');
 checkInvite(win().openVibelyTaskTabs.snapshot().tabs);
 // Two independent documents sharing a login. One has a draft while the
 // other changes the default organization, including a live reconnect.
 const firstURL=win().location.href;
 assert(new URL(firstURL).searchParams.get('ov_org')==='default','first URL');
 chooseOther();await ready('Team Two');
 const otherOrg=win().currentAccount.org_id;
 const draft=q('#org-name');draft.value='Keep this draft';draft.dispatchEvent(new (win().Event)('input',{bubbles:true}));
 const other=document.createElement('iframe');other.src=firstURL;document.body.append(other);
 const second=()=>other.contentWindow;
 await wait(()=>second().currentAccount?.org_id==='default','open first link in another tab');
 const secondPicker=()=>other.contentDocument.getElementById('org-picker');
 const switchSecond=async id=>{
    const select=secondPicker();select.value=id;select.dispatchEvent(new (second().Event)('change',{bubbles:true}));
    await wait(()=>second().currentAccount?.org_id===id,'switch second '+id);
 };
 await switchSecond(otherOrg);await switchSecond('default');
 await win().refreshAccount();
 assert(win().currentAccount.org_id===otherOrg && picker().value===otherOrg && draft.isConnected && draft.value==='Keep this draft','another tab replaced settings');
 assert((await (await fetch('/auth/me')).json()).org_id==='default','new visit default');
 assert((await (await win().fetch('/auth/me',{referrerPolicy:'no-referrer'})).json()).org_id===otherOrg,'fetch lost scope');
 win().history.pushState({},'','/organization?project_id=default');
 assert(new URL(win().location.href).searchParams.get('ov_org')===otherOrg,'history lost scope');
 const previous=f.contentDocument;win().location.reload();
 await wait(()=>f.contentDocument!==previous && win().currentAccount?.org_id===otherOrg,'reload pinned workspace');
 assert(picker().value===otherOrg && secondPicker().value==='default','picker mismatch');
 const kept=q('#org-name');kept.value='Still editing';kept.dispatchEvent(new (win().Event)('input',{bubbles:true}));
 assert((await fetch('/fixture/remove',{method:'POST'})).status===303,'owner removal');
 await wait(()=>second().currentAccount?.org_id===otherOrg && second().location.pathname.startsWith('/tasks'),'removed tab recovery');
 assert(new URL(second().location.href).searchParams.get('ov_org')===otherOrg,'fallback URL');
 assert(kept.isConnected && kept.value==='Still editing' && win().currentAccount.org_id===otherOrg,'removal replaced unrelated draft');
 await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e)+' '+e.stack})}
 })()</script>`)
	}))
}

func TestOrganizationSwitchPreservesScopedLiveView(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	token, err := tc.handler.organizationSvc.NewSession(t.Context(), models.BootstrapUserID, time.Hour)
	require.NoError(t, err)
	cookie := &http.Cookie{Name: auth.DefaultCookieName, Value: token}
	server := httptest.NewServer(e)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dial := func(org, scope string) *websocket.Conn {
		conn, _, err := websocket.Dial(ctx, strings.Replace(server.URL, "http", "ws", 1)+"/events/ws"+scope, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {server.URL}, "Cookie": {cookie.String()}}})
		require.NoError(t, err)
		var frame struct {
			Event string            `json:"event"`
			Data  map[string]string `json:"data"`
		}
		require.NoError(t, wsjson.Read(ctx, conn, &frame))
		require.Equal(t, "ready", frame.Event)
		require.Equal(t, org, frame.Data["org_id"])
		return conn
	}
	pinned := dial(models.DefaultOrgID, "?ov_org=default")
	defer pinned.CloseNow()
	first := dial(models.DefaultOrgID, "")
	defer first.CloseNow()
	result := orgRequest(e, "POST", "/organization/create", url.Values{"name": {"Second"}}, cookie)
	require.Equal(t, 200, result.Code)
	var created map[string]string
	require.NoError(t, json.Unmarshal(result.Body.Bytes(), &created))
	_, _, err = first.Read(ctx)
	require.Error(t, err)
	require.NoError(t, ctx.Err())
	second := dial(created["org_id"], "")
	defer second.CloseNow()
	// A live tab and a reconnect keep their own membership after the default changes.
	reconnect := dial(models.DefaultOrgID, "?ov_org=default")
	reconnect.CloseNow()
	go func() {
		for {
			if _, _, err := pinned.Read(ctx); err != nil {
				return
			}
		}
	}()
	require.NoError(t, pinned.Ping(ctx))
	require.Equal(t, 200, orgRequest(e, "POST", "/organization/switch?ov_org=default", url.Values{"org_id": {"default"}}, cookie).Code)
	require.NoError(t, pinned.Ping(ctx))
}
