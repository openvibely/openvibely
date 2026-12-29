package pages

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestBrowserFunctional_ChannelConfigDismissal(t *testing.T) {
	view := defaultChannelsSettingsView("project-1")
	view.XAuthorizedUsers = []models.XAuthorizedUser{{ProjectID: "project-1", ID: "saved-author", XUserID: "77"}}
	var buf bytes.Buffer
	if err := SettingsContent(view).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	content := buf.String()
	fixture := `<main id="reconnect-result"></main>` + content + `<script>
 (async function() {
 const field = id => document.getElementById(id);
 const assert = (ok, message) => { if (!ok) throw Error(message); };
 const wait = () => new Promise(resolve => setTimeout(resolve, 50));
 const dialogs = ['channel_modal', 'github_config_modal', 'slack_config_modal', 'discord_config_modal'];
 const otherDialogs = ['webhook_modal', 'outbound_targets_modal'];
 const allDialogs = dialogs.concat(otherDialogs);
 const request = (path, successful, source, trigger) => {
   const detail = {successful, xhr: {getResponseHeader: () => trigger || ''}};
   if (source === 'requestConfig') detail.requestConfig = {path};
   else if (source === 'pathInfo') detail.pathInfo = {requestPath: path};
   else detail.path = path;
   document.body.dispatchEvent(new CustomEvent('htmx:afterRequest', {detail}));
 };
 const openAll = () => allDialogs.forEach(id => { if (!field(id).open) field(id).show(); });
 const assertOnlyClosed = id => allDialogs.forEach(other => assert(field(other).open === (other !== id), 'Wrong dialog state: ' + other + ' after ' + id));
 try {
   const x = field('x_config_modal'), form = x.querySelector('[data-x-form]').elements;
   const connect = x.querySelector('[form="x-consent"]');
   assert(!x.querySelector('[data-op="set_app_cap"]'), 'Duplicate limit save');
   const account = {Connection:{ID:'one', Revision:3, Scope:'app', DisplayName:'company'}, Options:{}, Assignment:{Default:false, Revision:2}, Cap:100, Estimate:1, AppRevision:"original", AppCap:1000, Problem:'disconnected'};
   const originalFetch = window.fetch;
   window.fetch = async () => Response.json([account]);
   x.openAccount();await wait();
   form.account.value = 'one';form.account.dispatchEvent(new Event('change'));
   assert(form.AppCap.value === '1000' && form.AppCap.readOnly, 'Disconnected shared limit must be read-only');
   x.close();await wait();
   account.Problem = '';
   const checkActions = disabled => {
     for (const action of ['test','verify'])
       assert(x.querySelector('[data-op="'+action+'"]').matches(':disabled') === disabled, action+' must follow saved Enabled state');
   };
   account.Connection.Enabled = false;
   x.openAccount('one','connected');await wait();
   assert(x.querySelector('[data-x-message]').textContent==='Saved @company · Disabled', 'Save misreported disabled account');
   checkActions(true);
   form.Enabled.click();checkActions(true);
   x.close();await wait();
   account.Connection.Enabled = true;
   x.openAccount('one','connected');await wait();
   checkActions(false);
   form.Enabled.click();checkActions(false);form.Enabled.click();
   assert(!form.AppCap.readOnly && connect.textContent==='Reconnect X', 'Reconnect did not restore shared limit editing');
   const requests=[];
   window.fetch = async (url, options) => {
     const body=JSON.parse(options.body);requests.push({url,body});
     if(body.Operation==='set_app_cap')return Response.json({AppCap:body.AppCap, AppRevision:'updated'});
     return Response.json({message:'Simulated cancellation'},{status:403});
   };
   const change=(input,value)=>{input.value=value;input.dispatchEvent(new Event('input',{bubbles:true}));};
   const confirm=window.openVibelyConfirm;
   window.openVibelyConfirm=async()=>false;
   change(form.AppCap,'1500');assert(connect.textContent==='Save','Missing global Save');
   connect.click();await wait();assert(!requests.length,'Canceled change saved');
   window.openVibelyConfirm=async()=>true;
   connect.click();await wait();
   assert(x.open && requests.length===1 && requests[0].body.Operation==='set_app_cap' && requests[0].body.AppCap===1500,'Limit-only save started OAuth or closed modal');
   change(form.Cap,'200');connect.click();await wait();
   assert(requests[1].url.includes('oauth/start') && !requests[1].body.AppRevision,'Account-only save changed shared limit');
   change(form.AppCap,'2000');connect.click();await wait();
   assert(requests.length===3 && requests[2].url.includes('oauth/start') && requests[2].body.AppRevision==='updated' && requests[2].body.AppCap===2000 && requests[2].body.Cap===200,'Combined save failed');
   assert(form.AppCap.value==='2000' && form.Cap.value==='200','Failed request erased draft');
   assert(!x.querySelector('[data-op="toggle"],[data-op="default"],[data-op="assign"]'), 'Immediate controls remain');
   form.destination.add(new Option('Other project','other'));
   window.fetch = async (url, options) => {
     if (!options?.body) return Response.json([account]);
     const body=JSON.parse(options.body);
     if(body.Operation==='assignment')return Response.json({Active:false,Revision:4});
     requests.push({url,body});
     return Response.json({message:'Simulated stale save'},{status:409});
   };
   const selectOther=async()=>{form.destination.value='other';form.destination.dispatchEvent(new Event('change'));await wait();};
   const author=x.querySelector('[data-x-authors] form'), row=id=>x.querySelector('[data-x-user-id="'+id+'"]');
   const addAuthor=()=>{author.elements.x_user_id.value='88';author.requestSubmit();};
   form.Enabled.click();form.Default.click();await selectOther();form.Assigned.click();
   row('77').querySelector('button').click();addAuthor();
   assert(row('88')&&!row('77')&&!author.hasAttribute('hx-post'),'Author edits did not stage');
   assert(requests.length===3 && form.Cap.value==='200' && form.AppCap.value==='2000','Editing controls discarded the draft');
   x.querySelector('.modal-action button[type="button"]').click();await wait();
   x.openAccount('one','connected');await wait();await selectOther();
   assert(requests.length===3 && form.Enabled.checked && !form.Default.checked && !form.Assigned.checked && form.Cap.value==='100','Cancel persisted edits');
   assert(!row('88')&&row('77'),'Cancel retained author edits');
   addAuthor();row('88').querySelector('button').click();
   assert(connect.textContent==='Reconnect X','Removed draft still dirty');
   addAuthor();row('77').querySelector('button').click();
   window.openVibelyConfirm=async()=>false;
   connect.click();await wait();assert(requests.length===3&&row('88'),'Canceled author removal changed draft');
   window.openVibelyConfirm=async()=>true;
   connect.click();await wait();
   const authorsOnly=requests.pop().body;
   assert(authorsOnly.Operation==='save_settings'&&authorsOnly.Settings.AddAuthors[0].XUserID==='88'&&authorsOnly.Settings.RemoveAuthors[0]==='saved-author','Author edits required OAuth or lost row identity');
   form.Enabled.click();form.Default.click();form.Assigned.click();
   assert(connect.textContent==='Save','Management edits require Save');
   connect.click();await wait();
   const local=requests[3].body;
   assert(local.Operation==='save_settings' && local.Settings.Enabled===false && local.Settings.Assignments.length===2,'Expected one management save without OAuth');
   assert(local.Settings.Assignments[0].Default && local.Settings.Assignments[1].Revision===4 && local.Settings.Assignments[1].Active,'Dropped assignment edits');
   change(form.Cap,'250');connect.click();await wait();
   assert(requests[4].url.includes('oauth/start') && requests[4].body.Cap===250 && JSON.stringify(requests[4].body.Settings)===JSON.stringify(local.Settings),'OAuth lost management edits');
   x.close();await wait();
   const edits=[];
   window.fetch = async (url, options) => {
     if (!options?.body) return Response.json([account], {headers:{'X-OV-X-Callback':'http://localhost:'+location.port+'/channels/x/oauth/callback'}});
     const body=JSON.parse(options.body);edits.push(body);
     if(body.Operation==='set_app_cap')return Response.json({AppCap:body.AppCap, AppRevision:'changed'});
     return Response.json({message:'Simulated stale save'},{status:409});
   };
   x.openAccount('one','connected');await wait();
   const setupError=x.querySelector('[data-x-setup-error]');
   assert(connect.disabled && !setupError.hidden,'Wrong origin allowed reconnect');
   change(form.AppCap,'2500');connect.click();await wait();
   assert(edits[0]?.Operation==='set_app_cap' && edits[0].AppCap===2500,'Origin mismatch blocked shared limit save');
   assert(connect.disabled && !setupError.hidden,'Reconnect enabled after shared limit save');
   form.Enabled.click();
   assert(!connect.disabled && setupError.hidden,'Origin mismatch blocked management edits');
   change(form.Cap,'250');connect.click();await wait();
   assert(connect.disabled && !setupError.hidden && edits.length===1,'Mixed changes bypassed OAuth origin check');
   change(form.Cap,String(account.Cap));connect.click();await wait();
   assert(edits[1]?.Operation==='save_settings' && !edits[1].Settings.Enabled,'Reverting OAuth edit did not restore management save');
   window.openVibelyConfirm=confirm;
   x.close();await wait();
   window.fetch = async (_, options) => {
     if (!options?.body) return Response.json([], {headers:{'X-OV-X-Callback':location.origin+'/channels/x/oauth/callback'}});
     const body = JSON.parse(options.body);
     assert(body.Operation === 'lookup_app', 'Unexpected app operation');
     return Response.json({AppCap:body.Client === 'shared' ? 5000 : 0});
   };
   x.openAccount();await wait();
   const callback = x.querySelector('[data-x-callback]');
   assert(!callback.hidden && callback.querySelector('input').value === location.origin+'/channels/x/oauth/callback', 'Registration URL missing');
   const enterClient = async client => {
     form.Client.value = client;form.Client.dispatchEvent(new Event('input'));
     assert(connect.disabled, 'Can submit before app lookup');
     for(let i=0;i<30 && connect.disabled;i++) await wait();
     assert(!connect.disabled, 'App lookup failed');
   };
   await enterClient('shared');
   assert(form.AppCap.value === '5000' && form.AppCap.readOnly && x.querySelector('[data-x-secrets]').hidden, 'Missing cross-project app settings');
   await enterClient('new');
   assert(!form.AppCap.value && !form.AppCap.readOnly && !x.querySelector('[data-x-secrets]').hidden, 'New app fields unavailable');
   x.close();await wait();
   window.fetch = async () => Response.json([], {headers:{'X-OV-X-Setup-Error':'Restore x-grant.key'}});
   x.openAccount();await wait();
   assert(!x.querySelector('[data-x-fields]').hidden && !form.Client.matches(':disabled') && connect.disabled,'Invalid key hid form or enabled OAuth');
   assert(x.querySelector('[data-x-setup-error]').textContent==='Restore x-grant.key' && callback.hidden, 'Setup error missing or stale URL');
   x.close();await wait();
   window.fetch = originalFetch;
   const prompt = () => field('delete_channel_confirm_modal').querySelector('p').textContent.trim();
   openDeleteChannelConfirm('@company', '/channels/x/remove?project_id=project-1&selection=account', 'POST');
   assert(prompt() === 'Are you sure you want to disconnect @company from all assigned projects? This action cannot be undone.', prompt());
   closeDeleteChannelConfirm();
   openDeleteChannelConfirm('Slack', '/channels/slack/remove', 'POST');
   assert(prompt() === 'Are you sure you want to delete Slack? This action cannot be undone.', prompt());
   closeDeleteChannelConfirm();
   // Use each rendered form's actual endpoint to catch route/form drift.
   for (const id of dialogs) {
     const modal = field(id);
     const path = modal.querySelector('form[hx-post]').getAttribute('hx-post');
     for (const source of ['requestConfig', 'pathInfo', 'path']) {
       openAll();
       field('discord_bot_token').value = 'unsaved-token';
       request(path + '?project_id=project-1', false, source);
       allDialogs.forEach(other => assert(field(other).open, 'Failed save closed ' + other));
       assert(field('discord_bot_token').value === 'unsaved-token', 'Failure reset Discord draft');
       request(path + '?project_id=project-1', true, source);
       assertOnlyClosed(id);
       await wait();
       if (id === 'discord_config_modal') assert(field('discord_bot_token').value === field('discord_bot_token').defaultValue, 'Successful save did not reset Discord');
     }
     for (const button of modal.querySelectorAll('button')) {
       if (!button.matches('.ov-modal-close') && !['Cancel', 'close'].includes(button.textContent.trim())) continue;
       openAll();
       field('discord_bot_token').value = 'unsaved-token';
       button.click();
       assertOnlyClosed(id);
       await wait();
       if (id === 'discord_config_modal') assert(field('discord_bot_token').value === field('discord_bot_token').defaultValue, 'Dismissal did not reset Discord');
     }
   }
   openAll();
   for (const path of ['/channels/telegram/test', '/channels/github/configure/extra', '/channels/slack/test', '/channels/discord/test']) {
     request(path, true);
     allDialogs.forEach(id => assert(field(id).open, 'Unrelated request closed ' + id));
   }
   request('/channels/webhooks/endpoint-1', false);
   allDialogs.forEach(id => assert(field(id).open, 'Failed webhook save closed ' + id));
   request('/channels/webhooks/endpoint-1', true);
   assertOnlyClosed('webhook_modal');
   openAll();
   request('/channels/send-message-explicit-targets', false, 'path', 'outbound-targets-card-refresh');
   request('/channels/send-message-explicit-targets', true);
   allDialogs.forEach(id => assert(field(id).open, 'Outbound save without successful refresh closed ' + id));
   request('/channels/send-message-explicit-targets', true, 'path', 'outbound-targets-card-refresh');
   assertOnlyClosed('outbound_targets_modal');
   field('reconnect-result').setAttribute('data-test-result', 'pass');
 } catch (error) {
   field('reconnect-result').setAttribute('data-test-result', 'fail');
   field('reconnect-result').setAttribute('data-test-error', String(error.stack));
 }
 })();
 </script>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><html><body>" + fixture + "</body></html>"))
	}))
	defer server.Close()
	runComposerFocusCDP(t, chatNavigationChromePath(t), server.URL, "channel-config-dismissal", func(b *composerFocusCDP) {
		b.waitFor("channel dialog dismissal", `(function(){var result=document.getElementById('reconnect-result');return result && (result.getAttribute('data-test-error') || result.getAttribute('data-test-result')) || 'pending';})()`, "pass")
	})
}

func TestBrowserFunctional_XDesktopOAuth(t *testing.T) {
	var buf bytes.Buffer
	if err := SettingsContent(defaultChannelsSettingsView("project-1")).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	fixture := `<!doctype html><html data-openvibely-native-window="true"><body><script>
 const account={Connection:{ID:'one',Revision:1,Enabled:true,Scope:'app',DisplayName:'company'},AssignmentSetRevision:'current',Options:{},Assignment:{Default:false},Cap:100,Estimate:1,AppCap:500};
 window.fetch=async (url,options)=>{
   if (!options?.body) return Response.json([account],{headers:{'X-OV-X-Callback':'http://127.0.0.1:9111/channels/x/oauth/callback'}});
   const body=JSON.parse(options.body);
   if(url==='/channels/x/oauth/desktop?project_id=project-1' && body.Connection==='one') return Response.json({state:'desktop-flow'});
   if(url==='/channels/x/oauth/status?project_id=project-1' && body.State==='desktop-flow') return Response.json({status:'connected',id:'one'});
   throw Error('Unexpected request '+url);
 };
 </script>` + buf.String() + `<script>
 const modal=document.getElementById('x_config_modal');
 if(location.pathname!=='/channels'){
  modal.openAccount('one','connected');
  setTimeout(()=>modal.querySelector('[form="x-consent"]').click(),100);
 }
 </script></body></html>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fixture))
	}))
	defer server.Close()
	runComposerFocusCDP(t, chatNavigationChromePath(t), server.URL, "x-desktop-oauth", func(b *composerFocusCDP) {
		b.waitFor("desktop account refresh", `location.pathname==='/channels' && location.search==='?project_id=project-1' && document.querySelector('#x_config_modal[open] [data-x-message]')?.textContent || 'pending'`, "Connected @company")
		b.evaluate(`modal.openAccount('` + XAccountSelection("one", 1, "old") + `'); 'opened'`)
		b.waitFor("stale X card", `modal.querySelector('[data-x-message]').textContent`, "X configuration changed. Refresh Channels.")
		b.evaluate(`modal.openAccount('` + XAccountSelection("one", 1, "current") + `'); 'opened'`)
		b.waitFor("current X card", `modal.querySelector('[data-x-message]').textContent`, "@company")
	})
}
