package handler

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
)

// Replaces the retired individual-model editor/browser contracts with the
// provider account form: authentication and endpoint controls are provider owned.
func TestProvidersBrowserAccountForm(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	var page bytes.Buffer
	require.NoError(t, pages.ProvidersContent([]models.ProviderConnection{
		{ID: "personal", ConfigID: "a", Name: "Personal", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth},
		{ID: "work", ConfigID: "b", Name: "Work", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey},
		{ID: "legacy", ConfigID: "c", Name: "Existing hosted account", Provider: models.ProviderOpenAICompatible, PresetSlug: "openrouter", AuthMethod: models.AuthMethodAPIKey},
		{ID: "local-vllm", ConfigID: "d", Name: "vLLM", Provider: models.ProviderOpenAICompatible, PresetSlug: "vllm", AuthMethod: models.AuthMethodAPIKey},
		{ID: "local-ollama", ConfigID: "e", Name: "Ollama", Provider: models.ProviderOllama, AuthMethod: models.AuthMethodAPIKey},
	}).Render(t.Context(), &page))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><html><body>`+page.String()+`<div id="result"></div><script>
(async()=>{try {
const assert=(ok,msg)=>{if(!ok)throw Error(msg)},form=document.querySelector('#provider-connect form');
assert(document.querySelectorAll('#providers-container .card').length===5,'one card per connection');
assert(document.body.textContent.includes('Existing hosted account'),'legacy account retained');
assert(![...form.elements.provider.options].some(o=>o.value==='openrouter'),'hosted preset offered');
assert(!form.elements.model,'manual model entry returned');
for(const p of ['openai','anthropic','gemini']){
 form.elements.provider.value=p;window.ovProviderForm(form);
 form.elements.auth_method.value='api_key';window.ovProviderForm(form);
 assert(!form.querySelector('[data-provider-key]').classList.contains('hidden'),'API key hidden');
 form.elements.auth_method.value='oauth';window.ovProviderForm(form);
 assert(form.querySelector('[data-provider-key]').classList.contains('hidden'),'key required for OAuth');
}
for(const p of ['ollama','lmstudio','vllm','sglang','litellm','local']){
 form.elements.provider.value=p;window.ovProviderForm(form);
 assert(!form.querySelector('[data-provider-endpoint]').classList.contains('hidden'),'local endpoint hidden');
}
document.querySelector('[aria-label="Add provider"]').click();
assert(document.getElementById('provider-connect').open,'dialog did not open');
assert(form.elements.provider.options[0].value==='openvibely','OpenVibely must be first');
const trigger=form.querySelector('[data-provider-trigger]');trigger.click();
const popup=document.getElementById('provider-kind-dialog');assert(popup.open,'standard selector did not open');
const search=popup.querySelector('[data-searchable-selector-search]');search.value='LiteLLM';search.dispatchEvent(new Event('input',{bubbles:true}));
const visible=[...popup.querySelectorAll('[data-searchable-selector-option]')].filter(b=>!b.hidden);
assert(visible.length===1&&visible[0].dataset.searchableSelectorId==='litellm','search did not filter');
visible[0].click();assert(!popup.open&&form.elements.provider.value==='litellm','selection not saved');
assert(form.elements.auth_method.value==='api_key','proxy authentication');
trigger.click();window.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
assert(!popup.open&&document.getElementById('provider-connect').open,'Escape should close picker only');
assert(!document.querySelector('#providers-container details'),'accordion remains');
const addDialog=document.getElementById('provider-connect');addDialog.close();addDialog.dispatchEvent(new Event('close'));
window.ovProviderEdit('personal');
assert(document.getElementById('provider-edit-personal').open,'card edit dialog');
document.getElementById('provider-edit-personal').close();
addDialog.showModal();
form.elements.provider.value='anthropic';form.elements.auth_method.value='oauth';window.ovProviderForm(form);
let saved=0,cancelled=0,failSave=true,refreshes=0;
window.open=()=>({location:{},close(){}});
window.htmx={ajax:async()=>{refreshes++}};
const main=document.createElement('div');main.id='main-content';document.body.append(main);
window.fetch=async(path,options={})=>{
 if(path==='/models/oauth/setup'&&options.method==='POST'){
  assert(options.body.get('anthropic_auth_type')==='oauth','legacy auth selector missing');
  return {ok:true,json:async()=>({session_id:'temporary',connection_id:'account',authorization_url:'https://example.test/auth'})};
 }
 if(path==='/models/oauth/setup/status')return {ok:true,json:async()=>({connected:true})};
 if(path==='/models/oauth/setup'&&options.method==='DELETE'){cancelled++;return {ok:true};}
 if(path==='/providers'){assert(options.redirect==='manual','save must not follow page redirect');saved++;return {ok:!failSave,json:async()=>({saved:!failSave,message:'Save failed'})};}
 throw Error('unexpected request '+path);
};
const save=form.querySelector('[data-provider-save]');
assert(save.disabled,'OAuth save enabled before connection');
await window.ovProviderConnect(form);
assert(!save.disabled&&saved===0,'connection must not save provider');
assert(form.querySelector('[data-provider-status]').textContent==='Connected. Save to apply.','connected state');
const authenticatedFetch=window.fetch;
for (const denied of [{ok:false,status:401},{ok:false,type:'opaqueredirect'}]) {
 window.fetch=async()=>denied;
 await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
 assert(!form._providerSaved&&form.elements.oauth_setup_session.value==='temporary','expired session marked saved or discarded OAuth setup');
 assert(!save.disabled&&form.querySelector('[data-provider-error]').textContent.includes('Sign in again'),'expired session missing actionable error');
}
window.fetch=authenticatedFetch;
const immediateFetch=window.fetch;let finishSave;
window.fetch=(path,options)=>path==='/providers'?new Promise(resolve=>{
 assert(options.body.get('name')===form.elements.name.value,'disabled controls omitted save fields');
 finishSave=resolve;
}):immediateFetch(path,options);
const saving=window.ovProviderSave({preventDefault(){},target:form,submitter:save});
assert(addDialog.open&&save.disabled&&save.textContent==='Saving…','save did not lock modal');
assert([...addDialog.querySelectorAll('button,input,select,textarea')].every(el=>el.disabled),'modal controls remain enabled');
const escape=new Event('cancel',{cancelable:true});addDialog.dispatchEvent(escape);
assert(escape.defaultPrevented,'Escape can close saving modal');
addDialog.querySelector('.ov-modal-close').click();
addDialog.querySelector('.modal-backdrop button').click();
assert(addDialog.open,'close or backdrop dismissed saving modal');
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
finishSave({ok:false,json:async()=>({message:'Save failed'})});await saving;
assert(!save.disabled&&save.textContent==='Save'&&!form.elements.name.disabled,'failure did not unlock modal');
assert(form.querySelector('[data-provider-error]').textContent==='Save failed','missing save error');
window.fetch=immediateFetch;
assert(addDialog.open&&form.elements.oauth_setup_session.value==='temporary','failed save lost session');
failSave=false;
window.htmx.ajax=async()=>{throw Error('page refresh failed')};
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
assert(addDialog.open&&save.textContent==='Refresh page'&&!save.disabled,'missing refresh-only retry');
assert(form.elements.name.disabled&&form.querySelector('[data-provider-error]').textContent.includes('Account saved'),'saved form incorrectly editable or reported unsaved');
const savesBeforeRetry=saved;
assert(!form.elements.oauth_setup_session.value,'successful save retained consumed OAuth session');
window.htmx.ajax=async()=>{refreshes++};
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
assert(!addDialog.open&&refreshes===1,'save did not close and refresh');
assert(saved===savesBeforeRetry,'refresh retry submitted account again');
addDialog.dispatchEvent(new Event('close'));
form.elements.provider.value='anthropic';form.elements.auth_method.value='oauth';window.ovProviderForm(form);addDialog.showModal();await window.ovProviderConnect(form);
addDialog.close();addDialog.dispatchEvent(new Event('close'));
assert(cancelled>0&&!form.elements.oauth_setup_session.value,'close did not cancel temporary session');
const normalFetch=window.fetch;let resolveSetup;
window.fetch=(path,options)=>path==='/models/oauth/setup'&&options?.method==='POST'?new Promise(resolve=>{resolveSetup=resolve}):normalFetch(path,options);
form.elements.provider.value='anthropic';form.elements.auth_method.value='oauth';window.ovProviderForm(form);addDialog.showModal();const connecting=window.ovProviderConnect(form);
addDialog.close();addDialog.dispatchEvent(new Event('close'));
const beforeCancel=cancelled;
resolveSetup({ok:true,json:async()=>({session_id:'late-session',authorization_url:'https://example.test/auth'})});
await connecting;
assert(cancelled>beforeCancel&&!form.elements.oauth_setup_session.value&&save.disabled,'late connection survived cancellation');
form.elements.provider.value='openai';form.elements.auth_method.value='api_key';window.ovProviderForm(form);
let keySaves=0;
window.fetch=async()=>{keySaves++;return {ok:true,json:async()=>({saved:true})}};
window.htmx.ajax=async()=>{throw Error('offline')};
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
assert(keySaves===1&&save.textContent==='Refresh page','API key refresh failure created duplicate connection');
window.htmx.ajax=async()=>{refreshes++};
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
assert(keySaves===1&&!addDialog.open,'API key retry did not only refresh');
// The editor stages every section and sends one request, never per-field saves.
const settings={auth_method:'api_key',name:'Work',api_key:'fixture-saved-key',base_url:'http://localhost:8000/v1',models:[
 {id:'work-one',label:'one',is_default:true,supports_temperature:true,efforts:['low','high'],supports_fast:false,temperature:0.5,context_window:0,default_max_tokens:0,effective:{context_window:32000,default_max_tokens:4096,compaction_threshold:28000,max_workers:25,worker_timeout:1800,reasoning_effort:'high',service_tier:'default'},defaults:{reasoning_effort:'high',service_tier:'default'},compaction_threshold:0,reasoning_effort:'',service_tier:'',auto_start_tasks:false,max_workers:0,worker_timeout:0},
 {id:'work-two',label:'two',is_default:false,supports_temperature:false,supports_output_limit:true,efforts:[],supports_fast:false,temperature:0,context_window:16000,default_max_tokens:2048,compaction_threshold:0,reasoning_effort:'',service_tier:'',auto_start_tasks:false,max_workers:0,worker_timeout:0}
]};
let editWrites=0,editedBody;
window.fetch=async(path,options={})=>{
 assert(path==='/providers/work/settings','editor used unexpected endpoint '+path);
 if(options.method==='POST'){editWrites++;editedBody=options.body;return {ok:true,json:async()=>({saved:true})};}
 return {ok:true,json:async()=>structuredClone(settings)};
};
await window.ovProviderEdit('work');
const editor=document.querySelector('#provider-edit-work [data-provider-edit]');
assert(editor.querySelectorAll('button[type="submit"]').length===1,'multiple save actions');
const authMenu=editor.elements.auth_method.closest('[data-searchable-selector]');
authMenu.querySelector('[data-searchable-selector-trigger]').click();
assert(authMenu.querySelector('dialog').open,'auth menu is not shared popup');
authMenu.querySelector('[data-searchable-selector-id="oauth"]').click();
assert(editor.elements.auth_method.value==='oauth'&&!editor.querySelector('[data-provider-oauth]').classList.contains('hidden'),'OAuth switching failed');
assert(editor.querySelector('[data-provider-save]').disabled,'new OAuth selection saved without connecting');
authMenu.querySelector('[data-searchable-selector-trigger]').click();
authMenu.querySelector('[data-searchable-selector-id="api_key"]').click();
assert(!editor.querySelector('[data-provider-key]').classList.contains('hidden')&&!editor.querySelector('[data-provider-save]').disabled,'API key switching failed');

assert(editor.elements.api_key.type==='password'&&editor.elements.api_key.value==='fixture-saved-key','saved key unavailable');
editor.querySelector('.password-toggle-btn').click();assert(editor.elements.api_key.type==='text','reveal control failed');
assert(editor.querySelector('[data-model-output-limit]').hidden&&editor.querySelector('[data-setting="default_max_tokens"]').disabled,'unsupported output setting is editable');
assert(editor.querySelector('[data-setting="context_window"]').value==='32000','effective context not displayed');
assert(editor.querySelector('[data-setting="worker_timeout"]').value==='1800','effective timeout not displayed');
const modelMenu=editor.querySelector('[data-provider-model]').closest('[data-searchable-selector]');
modelMenu.querySelector('[data-searchable-selector-trigger]').click();
assert(modelMenu.querySelector('dialog').open,'model picker is not standard popup');
const modelSearch=modelMenu.querySelector('[data-searchable-selector-search]');modelSearch.value='two';modelSearch.dispatchEvent(new Event('input',{bubbles:true}));
assert([...modelMenu.querySelectorAll('[data-searchable-selector-option]')].filter(x=>!x.hidden).length===1,'model search failed');
modelMenu.querySelector('dialog').close();
const effortMenu=editor.querySelector('[data-setting="reasoning_effort"]').closest('[data-searchable-selector]');
assert(effortMenu.querySelector('[data-searchable-selector-id="high"] .ov-badge-default'),'actual effort default lacks badge');
assert(![...effortMenu.querySelectorAll('[data-searchable-selector-option]')].some(x=>x.dataset.searchableSelectorName==='Default'),'ambiguous Default option');
editor.elements.name.value='Renamed';
const tabs=editor.querySelectorAll('[role="tab"]');tabs[1].click();
editor.querySelector('[data-setting="context_window"]').value='64000';
const models=editor.querySelector('[data-provider-model]');models.value='work-two';window.ovProviderSelectModel(editor);
assert(editor.querySelector('[data-model-temperature]').hidden,'unsupported temperature shown');
assert(!editor.querySelector('[data-model-output-limit]').hidden&&!editor.querySelector('[data-setting="default_max_tokens"]').disabled,'supported output control hidden');
models.value='work-one';window.ovProviderSelectModel(editor);
assert(editor.querySelector('[data-setting="context_window"]').value==='64000','switching models lost draft');
assert(editWrites===0,'editing wrote before Save');
editor.closest('dialog').close();editor.closest('dialog').dispatchEvent(new Event('close'));
await window.ovProviderEdit('work');
assert(editor.elements.name.value==='Work'&&editor.querySelector('[data-setting="context_window"]').value==='32000','Cancel retained edits');
editor.elements.name.value='Renamed';tabs[1].click();editor.querySelector('[data-setting="context_window"]').value='64000';
const saveFetch=window.fetch, oldToast=window.showToast;
let limitToast;
window.showToast=(message,type)=>{limitToast={message,type}};
const limitMessage='Max workers cannot exceed the global worker limit of 2.';
window.fetch=async()=>({ok:false,status:400,json:async()=>({code:'model_worker_limit',message:limitMessage})});
const workers=editor.querySelector('[data-setting="max_workers"]');
workers.value='10';
await window.ovProviderSave({preventDefault(){},target:editor,submitter:editor.querySelector('[data-provider-save]')});
assert(limitToast?.message===limitMessage&&limitToast.type==='error','missing worker limit toast');
assert(editor.closest('dialog').open&&workers.value==='10'&&!workers.disabled,'invalid save lost the editable draft');
window.fetch=saveFetch;window.showToast=oldToast;
workers.value='2';
await window.ovProviderSave({preventDefault(){},target:editor,submitter:editor.querySelector('[data-provider-save]')});
assert(editWrites===1&&editedBody.get('name')==='Renamed','single save missing name');
assert(editedBody.get('api_key_changed')==='false','untouched key overwritten');
const edits=JSON.parse(editedBody.get('model_settings'));
assert(edits[0].default_max_tokens===0&&edits[0].worker_timeout===0,'displaying effective defaults created overrides');
assert(edits.length===1&&edits[0].id==='work-one'&&edits[0].context_window===64000,'wrong model override');
assert(editor.elements.api_key.required,'hosted API key requirement removed');
// Native form submission must permit editing unauthenticated local servers.
for (const id of ['local-vllm','local-ollama']) {
 let saves=0,body;
 window.fetch=async(path,options={})=>{
  assert(path==='/providers/'+id+'/settings','wrong local connection');
  if(options.method==='POST'){saves++;body=options.body;return {ok:true,json:async()=>({saved:true})};}
  return {ok:true,json:async()=>({auth_method:'api_key',name:id,api_key:'',base_url:'http://localhost:8000/v1',models:[]})};
 };
 await window.ovProviderEdit(id);
 const localEditor=document.querySelector('#provider-edit-'+id+' [data-provider-edit]');
 localEditor.elements.name.value='Renamed local';
 assert(!localEditor.elements.api_key.required&&localEditor.checkValidity(),'empty local key blocks editing');
 localEditor.requestSubmit(localEditor.querySelector('[data-provider-save]'));
 for(let i=0;i<10;i++) await Promise.resolve();
 assert(saves===1&&body.get('name')==='Renamed local'&&body.get('api_key')==='','local rename did not save without a key');
}
window.fetch=async()=>({ok:true,json:async()=>({...structuredClone(settings),auth_method:'oauth',connected:true,account_label:'alex@example.com'})});
await window.ovProviderEdit('work');
assert(editor.querySelector('[data-provider-account]').textContent==='alex@example.com','saved account identity missing');
assert(!editor.querySelector('[data-provider-connected]').classList.contains('hidden'),'connected badge missing');
assert(editor.querySelector('[data-provider-status]').textContent==='','redundant Connected status');
assert(editor.querySelector('[data-provider-connect]').textContent==='Reconnect','reconnect action missing');
window.fetch=async()=>({ok:false,json:async()=>({message:'Reconnect failed'})});
await window.ovProviderConnect(editor);
assert(editor.querySelector('[data-provider-account]').textContent==='alex@example.com','failed reconnect erased saved identity');
assert(!editor.querySelector('[data-provider-connected]').classList.contains('hidden'),'failed reconnect hid connected badge');
assert(editor.querySelector('[data-provider-status]').textContent==='Reconnect failed','reconnect error missing');
assert(!editor.querySelector('[data-provider-save]').disabled,'failed reconnect blocked saved connection');
// A failed first sign-in must not claim that an account is connected.
editor._existingConnection=false;editor._connected=false;
await window.ovProviderConnect(editor);
assert(editor.querySelector('[data-provider-connected]').classList.contains('hidden'),'failed first sign-in shows connected badge');
assert(editor.querySelector('[data-provider-account]').textContent==='No account connected','failed first sign-in shows saved identity');
document.getElementById('result').textContent='provider-form-pass';
}catch(e){document.getElementById('result').textContent='FAIL: '+e.stack;}})();
</script></body></html>`)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	// Pipe capture intermittently truncated Chrome's DOM dump at 128 KiB.
	// Write directly to a file so the complete result is retained.
	output, err := os.CreateTemp(t.TempDir(), "provider-dom-*.html")
	require.NoError(t, err)
	defer output.Close()
	cmd := exec.CommandContext(ctx, chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--dump-dom", "--virtual-time-budget=5000", "--user-data-dir="+t.TempDir(), srv.URL)
	cmd.Stdout, cmd.Stderr = output, output
	err = cmd.Run()
	out, readErr := os.ReadFile(output.Name())
	require.NoError(t, readErr)
	// Chrome on macOS can exit nonzero during teardown after dumping a
	// successful DOM; assert the executed fixture result, as other browser tests do.
	if strings.Contains(string(out), `<div id="result">provider-form-pass</div>`) {
		return
	}
	require.NoError(t, err, string(out))
	t.Fatalf("provider form assertions did not pass: %s", out)
}
