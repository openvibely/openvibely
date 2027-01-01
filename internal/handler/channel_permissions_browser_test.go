package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

// Use the real preview/save handlers and a verified sender on each installation.
func runChannelPermissionsBrowser(t *testing.T, checks string) channel.Snapshot {
	t.Helper()
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("requires Chrome")
	}
	h, e, _, env := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Studio")
	actor := models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(context.Background(), actor)
	db := env.ChannelConnections
	router := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.ConfigureConnections(db, nil, db.Authorize)
	h.SetChannelMessageRouter(router)
	for i := 0; i < 24; i++ {
		id := fmt.Sprintf("account%02d", i)
		require.NoError(t, db.Save(ctx, channel.Connection{ID: id, DisplayName: id, Provider: "discord", Scope: "app", Account: id, CredentialRef: "ref", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}, 0))
		require.NoError(t, db.Assign(ctx, p.ID, id, true, false, 0))
		o, err := db.Resolve(ctx, p.ID, "discord", id)
		require.NoError(t, err)
		require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: "100", RunAs: actor.UserID}, false))
		if i != 4 {
			require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: "300", RunAs: actor.UserID}, false))
		}
	}
	// A revoked binding must not prevent edits to other entries in the same list.
	origin, err := db.Resolve(ctx, p.ID, "discord", "account04")
	require.NoError(t, err)
	for _, id := range []string{"200", "300", "400"} {
		require.NoError(t, db.RecordMember(ctx, origin, "inbound.sender", channel.Member{ID: id, RunAs: actor.UserID}, false))
	}
	seed, err := db.Permissions(ctx, p.ID, []channel.Changes{{Provider: "discord"}}, false)
	require.NoError(t, err)
	_, err = db.Permissions(ctx, p.ID, []channel.Changes{{Provider: "discord", Version: seed[0].Version, Edits: []channel.Edit{{
		IDs: []string{"account04"}, Field: "inbound.sender", Op: "add", Members: []channel.Member{{ID: "200"}, {ID: "300"}},
	}}}}, true)
	require.NoError(t, err)
	require.NoError(t, db.RecordMember(ctx, origin, "inbound.sender", channel.Member{ID: "300", RunAs: actor.UserID}, true))
	// Reverify an existing sender under a different application user.
	now := time.Now().Unix()
	require.NoError(t, env.Organizations.CreateInvitation(ctx, actor.UserID, "invite", "invite-token", "admin", now+600))
	_, err = env.Organizations.AcceptInvitation(ctx, "invite-token", now, models.Account{UserID: "sarah", Username: "sarah", PasswordHash: "fixture"}, "", "")
	require.NoError(t, err)
	require.NoError(t, db.RecordMember(ctx, origin, "inbound.sender", channel.Member{ID: "200", RunAs: actor.UserID}, true))
	require.NoError(t, db.RecordMember(ctx, origin, "inbound.sender", channel.Member{ID: "200", RunAs: "sarah"}, false))
	checkPermissionsBrowser(t, chrome, e, actor, p.ID, permissionBrowserStart+checks)
	snapshots, err := db.Permissions(ctx, p.ID, []channel.Changes{{Provider: "discord"}}, false)
	require.NoError(t, err)
	require.Len(t, snapshots[0].Accounts, 24)
	return snapshots[0]
}

func TestBrowserFunctional_GitHubPermissionSenderBrowser(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("requires Chrome")
	}
	var calls, bobID atomic.Int32
	bobID.Store(456)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/users/alice":
			fmt.Fprint(w, `{"login":"Alice","id":123}`)
		case "/users/bob":
			fmt.Fprintf(w, `{"login":"bob","id":%d}`, bobID.Load())
		default:
			http.NotFound(w, req)
		}
	}))
	defer api.Close()
	h, e, _, env := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Review")
	actor := models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(t.Context(), actor)
	db := env.ChannelConnections
	router := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.ConfigureConnections(db, nil, db.Authorize)
	router.SetProjectAuthorization(service.NewProjectAccessService(env.ProjectAccess), true)
	gh := service.NewGitHubService(env.Settings, "", "", "", "")
	gh.SetChannelMessageRouter(router)
	router.OpenNative(nil, gh, "")
	h.SetChannelMessageRouter(router)
	c := channel.Connection{ID: "review", Provider: "github", OwnerKind: "user", OwnerID: actor.UserID, Scope: "github.com", Account: "pat:review", DisplayName: "Review", Enabled: true, Config: fmt.Sprintf(`{"API":%q,"Named":1}`, api.URL)}
	require.NoError(t, db.(*sqlite.ChannelStore).SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: c, Secret: "synthetic"}))
	require.NoError(t, db.Assign(ctx, p.ID, c.ID, true, true, 0))
	checkPermissionsBrowser(t, chrome, e, actor, p.ID, permissionBrowserCommon+`
 const add=async name=>{
   q('.cp-popup input').value=name;click('Add');
   await wait(()=>q('[aria-label="Remove @'+name+'"]') || q('.cp-popup [role=alert]'));
   assert(!q('.cp-popup [role=alert]'),q('.cp-popup').textContent);
   click('Done');await wait(()=>!root.inert);
 };
 click('Defaults');q('.cp-field').click();await add('alice');
 q('.cp-field').click();await add('bob');
 click('Save changes');await wait(()=>q('[data-save]').hidden);
 `)
	require.EqualValues(t, 2, calls.Load(), "one lookup per Add, none on Done or Save")
	rows, err := db.Permissions(ctx, p.ID, []channel.Changes{{Provider: "github"}}, false)
	require.NoError(t, err)
	require.ElementsMatch(t, []channel.Member{{ID: "@alice", GitHubID: 123, GitHubScope: c.Scope}, {ID: "@bob", GitHubID: 456, GitHubScope: c.Scope}}, rows[0].Defaults["inbound.sender"].Members)

	bobID.Store(789) // The login now belongs to a different GitHub account.
	h.SetOrganizationService(service.NewOrganizationService(env.Organizations, "secret"))
	router.SetProjectAuthorization(service.NewProjectAccessService(env.ProjectAccess), false)
	router.OpenNative(nil, gh, "")
	checkPermissionsBrowser(t, chrome, e, actor, p.ID, permissionBrowserCommon+`
 const save=async()=>{await wait(()=>!q('[data-save]').hidden);click('Save changes');await wait(()=>q('[data-save]').hidden)};
 click('Defaults');q('.cp-field').click();pick('Run as for @alice','local-owner');click('Access list');await save();
 const recheck=async name=>{
   q('.cp-field').click();const remove='[aria-label="Remove @'+name+'"]';q(remove).click();
   q('.cp-popup input').value=name;click('Add');await wait(()=>q(remove));
 };
 click('Accounts');await recheck('alice');
 assert(q('[aria-label="Run as for @alice"]').value==='local-owner','refresh lost Run as');
 click('Done');await wait(()=>!root.inert);
 assert(q('[data-save]').hidden,'unchanged refresh staged an account override');
 await recheck('bob');click('Done');await wait(()=>!root.inert);
 assert(q('.cp-field').getAttribute('aria-description').includes('List overridden'),'new GitHub ID should override Defaults');
 click('Cancel');click('Defaults');q('.cp-field').click();q('[aria-label="Remove @bob"]').click();click('Done');await save();
 click('Accounts');q('.cp-field').click();assert(!q('[aria-label="Remove @bob"]'),'account stopped inheriting Defaults');
 pick('Run as for @alice','');click('Done');await wait(()=>!root.inert);
 assert(q('.cp-field').getAttribute('aria-description').includes('List overridden'),'changed Run as should override Defaults');
 `)
	require.EqualValues(t, 4, calls.Load(), "one lookup per explicit refresh")
	rows, err = db.Permissions(ctx, p.ID, []channel.Changes{{Provider: "github"}}, false)
	require.NoError(t, err)
	senders := rows[0].Accounts[0].Values["inbound.sender"]
	require.True(t, senders.InheritsList)
	require.Equal(t, []channel.Member{{ID: "@alice", GitHubID: 123, GitHubScope: c.Scope, RunAs: actor.UserID}}, senders.Members)
}

func TestBrowserFunctional_EmailPermissionSenderBrowser(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("requires Chrome")
	}
	h, e, _, env := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Mailbox")
	actor := models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(context.Background(), actor)
	db := env.ChannelConnections
	router := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.ConfigureConnections(db, nil, db.Authorize)
	router.SetProjectAuthorization(service.NewProjectAccessService(env.ProjectAccess), true)
	router.OpenNative(nil, nil, "")
	h.SetChannelMessageRouter(router)
	require.NoError(t, db.Save(ctx, channel.Connection{ID: "mail", DisplayName: "Mailbox", Provider: "email", Scope: "imap.example.org", Account: "team@example.org", CredentialRef: "channel_mailboxes", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}, 0))
	require.NoError(t, db.Assign(ctx, p.ID, "mail", true, false, 0))
	checkPermissionsBrowser(t, chrome, e, actor, p.ID, permissionBrowserCommon+`
 q('.cp-field').click();q('.cp-popup input').value='  New@Example.org ';click('Add');
 assert(q('[aria-label="Remove new@example.org"]'),'normalized address');
 assert(!q('.cp-popup output'),'unexpected identity lookup');click('Done');
 await wait(()=>!q('[data-save]').hidden);click('Save changes');await wait(()=>q('[data-save]').hidden);
 `)
	rows, err := db.Permissions(ctx, p.ID, []channel.Changes{{Provider: "email"}}, false)
	require.NoError(t, err)
	v := rows[0].Accounts[0].Values["inbound.sender"]
	require.Equal(t, "off", v.Mode)
	require.True(t, v.InheritsMode)
	require.False(t, v.InheritsList)
	require.Equal(t, []channel.Member{{ID: "new@example.org"}}, v.Members)
	h.SetOrganizationService(service.NewOrganizationService(env.Organizations, "secret"))
	router.SetProjectAuthorization(service.NewProjectAccessService(env.ProjectAccess), false)
	router.OpenNative(nil, nil, "")
	checkPermissionsBrowser(t, chrome, e, actor, p.ID, permissionBrowserCommon+`
 q('.cp-field').click();pick('Run as for new@example.org','local-owner');click('Access list');
 await wait(()=>!q('[data-save]').hidden);click('Save changes');await wait(()=>q('[data-save]').hidden);
 q('.cp-field').click();pick('Run as for Allow all','local-owner');click('Allow all');
 await wait(()=>!q('[data-save]').hidden);click('Save changes');await wait(()=>q('[data-save]').hidden);
 `)
	rows, err = db.Permissions(ctx, p.ID, []channel.Changes{{Provider: "email"}}, false)
	require.NoError(t, err)
	v = rows[0].Accounts[0].Values["inbound.sender"]
	require.Equal(t, models.BootstrapUserID, v.RunAs)
	require.Equal(t, []channel.Member{{ID: "new@example.org", RunAs: models.BootstrapUserID}}, v.Members)
}

func checkPermissionsBrowser(t *testing.T, chrome string, e http.Handler, actor models.Principal, project, checks string) {
	t.Helper()
	checkChannelEditorBrowser(t, chrome, e, actor, project, "/channels/permissions", checks)
}
func checkChannelEditorBrowser(t *testing.T, chrome string, e http.Handler, actor models.Principal, project, route, checks string) {
	t.Helper()
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/tasks" && r.URL.Query().Get("resume") == "organization" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<div id="browser-result"></div><script>if(sessionStorage.leave==='confirmed') document.querySelector('#browser-result').dataset.status='pass'</script>`)
			return
		}
		if r.URL.Path == "/api/tasks/git-targets" {
			e.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), actor)))
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/channels/endpoints") && r.URL.Path != route && r.URL.Path != "/channels/permissions" && r.URL.Path != "/channels/access" && r.URL.Path != "/channels/x/accounts" {
			http.NotFound(w, r)
			return
		}
		r = r.WithContext(models.WithPrincipal(r.Context(), actor))
		if strings.HasPrefix(r.URL.Path, "/channels/endpoints") || r.Method == "POST" || r.URL.Path == "/channels/access" || r.URL.Query().Has("provider") {
			e.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, r)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(strings.Replace(rec.Body.String(), "</body>", checks+permissionBrowserEnd+"</body>", 1)))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, chrome, "--headless=new", "--no-sandbox", "--disable-background-networking", "--disable-extensions", "--no-first-run", "--window-size=1280,900", "--virtual-time-budget=12000", "--dump-dom", server.URL+route+"?project_id="+project)
	out, err := runHandlerBrowserProcess(t, cmd)
	requireCardPaginationBrowserProcess(t, ctx, out, err)
	if !strings.Contains(string(out), cardPaginationBrowserPassMarker) {
		_, msg, _ := strings.Cut(string(out), `id="browser-result"`)
		t.Fatalf("permissions browser failed %.450s", msg)
	}

}

func TestBrowserFunctional_ChannelPermissionsBrowser(t *testing.T) {
	snapshot := runChannelPermissionsBrowser(t, permissionBrowserChecks)
	for _, a := range snapshot.Accounts {
		v := a.Values["inbound.sender"]
		require.Equal(t, a.ID != "account04", v.InheritsMode)
		require.False(t, v.InheritsList)
		mode := "off"
		want := []channel.Member{{ID: "100", RunAs: models.BootstrapUserID}}
		if a.ID == "account04" {
			mode = "list"
			want = append(want, channel.Member{ID: "300", RunAs: models.BootstrapUserID}, channel.Member{ID: "400", RunAs: models.BootstrapUserID})
		}
		require.Equal(t, mode, v.Mode)
		require.ElementsMatch(t, want, v.Members)
	}
}

const permissionBrowserCommon = `<script>
(async()=>{
 const result=document.createElement('div');result.id='browser-result';document.body.append(result);
 const root=document.querySelector('[data-permissions]'),q=s=>root.querySelector(s);
 const click=name=>Array.from(root.querySelectorAll('button')).find(b=>b.textContent===name).click();
 const pick=(label,value)=>{const s=q('[aria-label="'+label+'"]');s.value=value;s.dispatchEvent(new Event('change'));};
 const wait=async predicate=>{for(let i=0;i<180;i++){if(predicate())return;await new Promise(r=>setTimeout(r,40));}throw Error('Timed out '+predicate+' '+q('[role=alert]').textContent);};
 const assert=(ok,msg)=>{if(!ok)throw Error(msg);};
 try{
  await wait(()=>q('.cp-field'));click('Inbound');
`
const permissionBrowserStart = permissionBrowserCommon + `
  const sourceFilter=(expected,next)=>{
    q('[data-filters]').click();
    assert(q('[aria-label="Setting source"]').value===expected,'expected source '+expected);
    if(next)pick('Setting source',next);else q('.cp-popup').hidePopover();
  };
  sourceFilter('All','List overridden');
  assert(q('[data-count]').textContent==='1 of 24','list filter missed account override');
`

const permissionBrowserChecks = `
  click('Outbound');sourceFilter('List overridden','Mode overridden');
  click('Actions');sourceFilter('All');
  click('Inbound');sourceFilter('Mode overridden','All');
  click('Outbound');sourceFilter('All');click('Inbound');
  const sender=i=>root.querySelectorAll('.cp-fields')[i].querySelectorAll('button')[1];
  const checkBinding=async()=>{
    await wait(()=>q('.cp-popup output[aria-label="Run as for 100"]')?.value==='local-owner');
    assert(!q('.cp-popup select'),'unverified Run as choices');
  };
  const edit=async(i,mode)=>{
    sender(i).click();
    if(!mode){q('.cp-popup input').value='100';click('Add');await checkBinding();}
    click(mode||'Done');await wait(()=>!root.inert);
  };
  sender(0).click();q('.cp-popup input').value='999';click('Add');
  await wait(()=>q('.cp-popup output.text-error')?.value.includes('unverified'));
  assert(q('[data-save]').hidden,'lookup changed draft');q('.cp-popup').hidePopover();
  click('Defaults');await edit(0,'Access list');click('Accounts');
  await edit(1,'Access list');await edit(2);await edit(3,'Access list');await edit(3);
  for(let i=0;i<4;i++){
    const spans=sender(i).querySelectorAll('span');
    assert(spans.length===2,'missing count');
    assert(spans[0].classList.contains('cp-custom')===!!(i&1),'mode inheritance');
    assert(spans[1].classList.contains('cp-custom')===!!(i&2),'list inheritance');
  }
  await edit(3,'Allow all');await edit(3,'Reset list to default (0)');
  assert(sender(3).getAttribute('aria-description').includes('Mode overridden, Default list'),'list reset');
  await edit(3,'Use defaults');assert(!sender(3).querySelector('.cp-custom'),'both reset');click('Cancel');
  const top=()=>q('.cp-check').getBoundingClientRect().top,initial=top();q('.cp-check').click();
  assert(initial===top(),'selection shift');assert(q('[data-bulk]').textContent.includes('24 selected'),'pagination');
  pick('Permission','inbound.sender');pick('Operation','add');click('Edit list');
  q('.cp-popup input').value='999';click('Add');click('Done');
  await wait(()=>q('.cp-popup [role=alert]')?.textContent.includes('unverified'));
  assert(q('.cp-popup [aria-label="Remove 999"]'),'lost rejected entry');
  assert(q('[aria-label=Operation]').value==='add'&&q('[data-bulk]').textContent.includes('24 selected'),'lost bulk selection');
  q('.cp-popup').hidePopover();click('Edit list');
  assert(q('.cp-popup strong').textContent.startsWith('Add'),'lost operation on retry');
  const input=q('.cp-popup input');input.value='100';input.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter'}));
  await checkBinding();
  input.value='10';input.dispatchEvent(new Event('input'));click('Done');
  await wait(()=>!q('[data-save]').hidden);assert(q('[role=status]').textContent.includes('24 accounts'),'count');
  assert(q('[aria-label=Operation]').value==='','operation did not reset after success');
  let question=''; window.openVibelyConfirm=async text=>{question=text;return false;};
  pick('Operation','replace');click('Edit list');
  q('.cp-popup input').value='100';click('Add');await checkBinding();
  q('.cp-popup input').value='300';click('Add');
  await wait(()=>q('.cp-popup output.text-error')?.value.includes('unverified'));
  q('.cp-popup [aria-label="Remove 300"]').click();
  click('Done');await wait(()=>question.includes('24 accounts'));
  q('.cp-popup').hidePopover();click('Clear');
  assert(initial===top(),'clear shift');click('Next');q('.cp-fields').querySelectorAll('button')[1].click();
  await checkBinding();q('.cp-popup').hidePopover();
  click('Defaults');assert(!q('.cp-check'),'defaults selection');click('Accounts');click('Save changes');await wait(()=>q('[data-save]').hidden);
  sender(4).click();
  assert(q('.cp-popup output[aria-label="Run as for 300"]').value==='Unverified','revoked sender shown as verified');
  const runAs200=()=>q('.cp-popup output[aria-label="Run as for 200"]').value;
  assert(runAs200()==='Unverified','stale sender shown as verified');
  q('[aria-label="Remove 200"]').click();q('.cp-popup input').value='200';click('Add');
  await wait(()=>runAs200()==='sarah');click('Done');await wait(()=>!q('[data-save]').hidden);
  click('Save changes');await wait(()=>q('[data-save]').hidden);
  const [saved]=await (await fetch(location.href+'&provider=discord')).json();
  const members=saved.accounts.find(a=>a.id==='account04').values['inbound.sender'].members;
  assert(members.find(m=>m.id==='200').run_as==='sarah','reassigned sender was not saved');
  sender(4).click();assert(runAs200()==='sarah','verified sender lost Run as');
  const filter=q('.cp-popup input'),otherHidden=()=>q('.cp-popup [aria-label="Remove 100"]').parentElement.hidden;
  const heading=()=>q('.cp-popup strong').textContent;
  filter.value='20';filter.dispatchEvent(new Event('input'));
  assert(heading()==='Access list (3)','filter changed total');
  q('.cp-popup [aria-label="Remove 200"]').click();
  assert(heading()==='Access list (2)','stale count after filtered removal');
  assert(filter.value==='20'&&otherHidden(),'removal lost the list filter');
  filter.value='';filter.dispatchEvent(new Event('input'));assert(!otherHidden(),'clearing filter did not restore entries');
  q('.cp-popup input').value='400';click('Add');
  assert(heading()==='Access list (3)','stale count after addition');
  filter.value='999';click('Add');click('Access list');
  await wait(()=>!root.inert);
  assert(q('.cp-popup:popover-open [role=alert]')?.textContent.includes('unverified') && q('[data-save]').hidden,'invalid list staged mode');
  assert(q('[aria-label="Remove 400"]')&&!q('[aria-label="Remove 200"]'),'failed mode change lost pending edits');
  q('[aria-label="Remove 999"]').click();click('Access list');
  await wait(()=>!q('[data-save]').hidden);click('Save changes');await wait(()=>q('[data-save]').hidden);
  click('Actions');q('.cp-field').click();click('Allow');await wait(()=>!q('[data-save]').hidden);
  const [p]=await (await fetch(location.href+'&provider=discord')).json();
  const res=await fetch(location.href,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({changes:[{provider:'discord',version:p.version,edits:[{ids:['account01'],field:'actions.send',op:'mode',mode:'allow'}]}]})});
  assert(res.ok,'concurrent update');click('Save changes');await wait(()=>q('[role=alert]').textContent.includes('changed'));assert(!q('[data-save]').hidden,'lost draft');click('Cancel');
`

const permissionBrowserEnd = `
  result.dataset.status='pass';
 }catch(e){result.textContent=String(e.stack);}
})();</script>`

func TestBrowserFunctional_ChannelPermissionsBrowserOrganizationChanged(t *testing.T) {
	for _, both := range []bool{false, true} {
		t.Run(fmt.Sprintf("automation=%t", both), func(t *testing.T) {
			runChannelPermissionsBrowser(t, fmt.Sprintf(`
  const both = %t;
  if (both) {
   const builder=document.createElement('div');
   builder.hidden=true;
   builder.dataset.automationYamlBuilder='';
   builder.hasUnsavedAutomationChanges=()=>true;
   builder.automationDraftForCopy=()=>({yaml:'name: draft',edits:'name: renamed'});
   document.body.append(builder);
  }
  sourceFilter('List overridden','All');
  click('Actions');q('.cp-field').click();click('Allow');await wait(()=>!q('[data-save]').hidden);
  const originalFetch = window.fetch;
  window.fetch = (url, opts) => url === '/auth/me'
    ? Promise.resolve(Response.json({authenticated:true, username:'owner', org_id:'other'}))
    : originalFetch(url,opts);
  await window.refreshAccount();
  const warning=document.getElementById('workspace-draft-dialog');
  assert(warning.matches(':modal'),'workspace is still interactive');
  const visible=Array.from(warning.querySelectorAll('textarea')).filter(field=>field.getClientRects().length);
  assert(visible.length===(both?3:1) && visible.every(field=>field.readOnly),'missing draft fields');
  if (both) assert(visible[0].value==='name: draft' && visible[1].value==='name: renamed','missing automation edits');
  const copy=visible.at(-1);
  assert(copy.readOnly && copy.value.includes('Discord') && copy.value.includes('account00') && copy.value.includes('Allow'),'missing changes '+copy.value);
  assert(!warning.dispatchEvent(new Event('cancel',{cancelable:true})),'dismissed into old workspace');
  await window.refreshAccount();
  assert(warning.open && !q('[data-save]').hidden,'lost draft on repeated notification');
  window.addEventListener('beforeunload',event=>{sessionStorage.leave=event.defaultPrevented?'blocked':'confirmed'});
  warning.querySelector('button').click();
  return;
 `, both))
		})
	}
}

func TestBrowserFunctional_ChannelPermissionsBrowserFilteredBulk(t *testing.T) {
	snapshot := runChannelPermissionsBrowser(t, `
  q('.cp-check').click();pick('Operation','reset_list');await wait(()=>!root.inert);
  assert(q('[data-count]').textContent==='0 of 24','expected no matches');
  assert(q('[data-bulk]').hidden&&!q('[aria-label=Setting]')&&!q('[data-normal]').hidden,'stale bulk controls');
  assert(!q('[data-save]').hidden,'reset lost when selection cleared');
  click('Save changes');await wait(()=>q('[data-save]').hidden);
  const [saved]=await (await fetch(location.href+'&provider=discord')).json();
  const value=saved.accounts.find(a=>a.id==='account04').values['inbound.sender'];
  assert(value.mode==='off'&&value.inherits_list,'reset changed mode or was not saved');

  // Give every account a sender override and account00 a second matching field.
  sourceFilter('List overridden','All');q('.cp-check').click();
  pick('Permission','inbound.sender');pick('Setting','list');await wait(()=>!root.inert);
  click('Clear');q('.cp-field').click();click('Access list');await wait(()=>!root.inert);
  sourceFilter('All','Mode overridden');q('.cp-check').click();pick('Permission','inbound.sender');
  const resetSender=async id=>{
    q('[data-field-id*="'+id+'"][data-field-id*="inbound.sender"]').click();
    assert(!q('.cp-popup').textContent.includes('eligible'),'bulk count in individual dropdown');
    click('Use defaults');
    await wait(()=>!root.inert);
  };
  await resetSender('account00'); // Still matches on the other field only.
  await resetSender('account01'); // No matching fields remain.
  assert(q('[data-count]').textContent==='23 of 24','filtered account count');
  const bulk=q('[data-bulk]').textContent;
  assert(bulk.includes('23 selected')&&bulk.includes('22 eligible'),'stale eligible fields');
  click('Next');
  assert(root.querySelectorAll('.cp-check:checked').length===4,'lost selection on page two');
  pick('Setting','all');await wait(()=>!root.inert);
  click('Save changes');await wait(()=>q('[data-save]').hidden);
`)
	for _, a := range snapshot.Accounts {
		want := "all"
		if a.ID == "account00" || a.ID == "account01" {
			want = "off"
		}
		require.Equal(t, want, a.Values["inbound.sender"].Mode, a.ID)
	}
}

func TestBrowserFunctional_BotInstallationPermissionsBrowser(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("requires Chrome")
	}
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			h, e, _, env := setupTestHandlerWithStores(t)
			p := createProject(t, h, "Studio")
			actor := models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID}
			ctx := models.WithPrincipal(t.Context(), actor)
			db := env.ChannelConnections
			router := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			manager := channel.NewManager(1, db)
			defer manager.Shutdown(ctx)
			router.ConfigureConnections(db, manager, db.Authorize)
			h.SetOrganizationService(service.NewOrganizationService(env.Organizations, "secret"))
			router.SetProjectAuthorization(service.NewProjectAccessService(env.ProjectAccess), false)
			router.OpenNative(nil, nil, "")
			router.OpenBots(nil, nil, nil)
			h.SetChannelMessageRouter(router)
			require.NoError(t, db.Save(ctx, channel.Connection{ID: "bot", DisplayName: "First", Provider: provider, Scope: "app", Account: "44", CredentialRef: "channel_bots", OwnerKind: "organization", OwnerID: actor.OrgID, Enabled: true}, 0))
			require.NoError(t, db.Assign(ctx, p.ID, "bot", true, false, 0))
			id := "100"
			if provider == "slack" {
				id = "U100"
			}
			now := time.Now().Unix()
			require.NoError(t, env.Organizations.CreateInvitation(ctx, actor.UserID, "invite", "invite-token", "admin", now+600))
			_, err := env.Organizations.AcceptInvitation(ctx, "invite-token", now, models.Account{UserID: "sarah", Username: "sarah", PasswordHash: "fixture"}, "", "")
			require.NoError(t, err)
			// Only this identity is known. The fixture has no live credentials.
			policy, err := db.Permissions(ctx, p.ID, []channel.Changes{{Provider: provider}}, false)
			require.NoError(t, err)
			verified := channel.WithVerifiedIdentities(ctx, map[channel.IdentityKey]channel.IdentityProfile{channel.ExternalIdentity(provider, "app", id): {}})
			destination := "inbound.channel"
			if provider == "telegram" {
				destination = "inbound.chat"
			}
			proof := channel.BotProof{Connection: "bot", Revision: policy[0].Accounts[0].Revision, Field: destination, ID: map[string]string{"slack": "C100", "discord": "123", "telegram": "-123"}[provider]}
			verified = channel.WithBotProofs(verified, map[channel.BotProof]bool{proof: true})
			channel.DestinationNames(verified)[proof] = "Engineering"
			_, err = db.Permissions(verified, p.ID, []channel.Changes{{Provider: provider, Version: policy[0].Version, Edits: []channel.Edit{
				{IDs: []string{"bot"}, Field: destination, Op: "replace", Members: []channel.Member{{ID: proof.ID}}},
			}}}, true)
			require.NoError(t, err)
			base := strings.Split(permissionBrowserCommon, "click('Inbound');")[0]
			checkChannelEditorBrowser(t, chrome, e, actor, p.ID, "/channels/routing", base+`
 click('Add rule');click('First');
 const source=q('.cp-popup select'), option=[...source.options].find(o=>o.value==='`+proof.ID+`');
 assert(option?.textContent.includes('Engineering'), 'missing route source name');
 source.value=option.value;source.dispatchEvent(new Event('change'));click('Done');
 assert(root.querySelector('[data-table]').textContent.includes('Engineering'), 'missing rule label');
 assert(JSON.parse(root.permissionDraftForCopy())[0].Routes.some(r=>r.Source===option.value),'route must use provider ID');`)
			checkPermissionsBrowser(t, chrome, e, actor, p.ID, permissionBrowserCommon+`
 const id='`+id+`',openSenders=()=>Array.from(root.querySelectorAll('.cp-field')).find(b=>b.textContent.includes('Senders')).click();
 const add=val=>{q('.cp-popup input').value=val;click('Add');};
 const added=()=>q('[aria-label="Run as for '+id+'"]');
 const openDestination=()=>Array.from(root.querySelectorAll('.cp-field')).find(b=>JSON.parse(b.dataset.fieldId)[2]==='`+destination+`').click();
 // Reset starts a draft even if no destination has been added in this editor.
 const fetchBeforeReset=window.fetch, drafts=[];
 window.fetch=(url,options)=>{
   if(options?.body) drafts.push(JSON.parse(options.body).changes[0].draft);
   return fetchBeforeReset(url,options);
 };
 openDestination();assert(q('.cp-popup').textContent.includes('Engineering'), 'missing destination label');click('Reset list to default (0)');await wait(()=>!q('[data-save]').hidden);
 click('Save changes');await wait(()=>q('[data-save]').hidden);
 assert(drafts.length===2 && drafts[0] && drafts[0]===drafts[1],'reset and Save must share a draft');
 window.fetch=fetchBeforeReset;
 click('Defaults');openDestination();add('invalid');await wait(()=>q('.cp-popup [role=alert]'));
 assert(q('.cp-popup input').value==='invalid' && !q('[aria-label="Remove invalid"]'),'failed destination staged');
 q('.cp-popup').hidePopover();openSenders();add('invalid');await wait(()=>q('.cp-popup [role=alert]'));
 assert(q('.cp-popup input').value==='invalid' && q('[data-save]').hidden,'failed lookup lost the input or staged access');
 add(id);await wait(added);assert(!q('.cp-popup [role=alert]'),'old lookup error');
 pick('Run as for '+id,'local-owner');click('Done');await wait(()=>!q('[data-save]').hidden);click('Cancel');
 openSenders();assert(!added(),'cancel retained the grant');add(id);await wait(added);
 pick('Run as for '+id,'local-owner');click('Done');await wait(()=>!q('[data-save]').hidden);
 click('Save changes');await wait(()=>q('[data-save]').hidden);
 click('Accounts');openSenders();assert(added()?.value==='local-owner','missing inherited sender');
 pick('Run as for '+id,'sarah');assert(added().value==='sarah','missing second user');
 pick('Run as for '+id,'local-owner');click('Done');await wait(()=>!root.inert);
 assert(q('[data-save]').hidden,'reverted Run as staged an account override');
 openSenders();pick('Run as for '+id,'sarah');click('Done');await wait(()=>!q('[data-save]').hidden);click('Cancel');
 click('Defaults');openSenders();q('[aria-label="Remove '+id+'"]').click();click('Done');await wait(()=>!q('[data-save]').hidden);
 click('Save changes');await wait(()=>q('[data-save]').hidden);
 click('Accounts');q('.cp-check').click();pick('Permission','inbound.sender');pick('Operation','add');click('Edit list');
 add(id);await wait(added);pick('Run as for '+id,'local-owner');click('Done');await wait(()=>!q('[data-save]').hidden);click('Cancel');
 openSenders();assert(!added(),'cancel retained bulk access');add(id);await wait(added);
 pick('Run as for '+id,'local-owner');click('Done');await wait(()=>!q('[data-save]').hidden);click('Save changes');await wait(()=>q('[data-save]').hidden);
 openSenders();q('[aria-label="Remove '+id+'"]').click();add(id);
 await wait(()=>q('.cp-popup [role=alert]'));
 assert(added()?.value==='local-owner','failed explicit refresh lost the saved mapping');
 // Simulate a successful live refresh. Done and Save must reuse the known ID.
 const send=window.fetch;
 window.fetch=async (url,options)=>{
   if(options?.body && JSON.parse(options.body).verify_user?.refresh) return new Response('{"verified":true}');
   return send(url,options);
 };
 q('[aria-label="Remove '+id+'"]').click();add(id);await wait(added);
 assert(!q('.cp-popup [role=alert]') && added().value==='local-owner','refresh failed');
 click('Done');await wait(()=>!q('[data-save]').hidden);click('Save changes');await wait(()=>q('[data-save]').hidden);
 `)
			rows, err := db.Permissions(ctx, p.ID, []channel.Changes{{Provider: provider}}, false)
			require.NoError(t, err)
			v := rows[0].Accounts[0].Values["inbound.sender"]
			require.Equal(t, "off", v.Mode)
			require.True(t, v.InheritsMode)
			require.False(t, v.InheritsList)
			require.Equal(t, []channel.Member{{ID: id, RunAs: actor.UserID}}, v.Members)
		})
	}
}

func TestBrowserFunctional_ChannelHealthWarnings(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("requires Chrome")
	}
	h, e, _, env := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Studio")
	actor := models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(t.Context(), actor)
	db := env.ChannelConnections
	m := channel.NewManager(2, nil)
	defer m.Shutdown(ctx)
	m.Register("slack", func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
		if c.ID == "broken" {
			return nil, channel.ErrAuthentication
		}
		return nil, channel.RetryAfter{Delay: time.Minute}
	})
	r := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(db, m, db.Authorize)
	h.SetChannelMessageRouter(r)
	for _, id := range []string{"broken", "limited"} {
		c := channel.Connection{ID: id, Provider: "slack", DisplayName: id, Scope: "app", Account: id, CredentialRef: "ref", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}
		require.NoError(t, db.Save(ctx, c, 0))
		require.NoError(t, db.Assign(ctx, p.ID, id, true, false, 0))
	}
	require.NoError(t, r.ReloadConnections(ctx))
	require.Eventually(t, func() bool {
		return m.Status("broken", 0).State == "authentication_failed" && m.Status("limited", 0).RateLimited
	}, time.Second, time.Millisecond*5)
	base := strings.Split(permissionBrowserCommon, "click('Inbound');")[0] + `
 const check=()=>{
   const row=name=>[...root.querySelectorAll('.cp-row')].find(el=>el.querySelector('strong')?.textContent===name);
   assert(row('broken')?.querySelector('.text-error')?.textContent==='Authentication failed','missing credential warning');
   assert(row('limited')?.querySelector('.text-warning')?.textContent==='Rate limited','missing temporary warning');
   assert(!row('broken').querySelector('.cp-field').disabled && q('[data-save]').hidden,'warning changed editability or draft');
 };check();`
	checkChannelEditorBrowser(t, chrome, e, actor, p.ID+"&view=access", "/channels/permissions", base)
	checkPermissionsBrowser(t, chrome, e, actor, p.ID, base+`click('Inbound');check();click('Outbound');check();`)
	checkChannelEditorBrowser(t, chrome, e, actor, p.ID, "/channels/routing", base)
}
