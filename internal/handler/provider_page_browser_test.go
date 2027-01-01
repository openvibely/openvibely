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
func TestBrowserFunctional_ProvidersBrowserAccountForm(t *testing.T) {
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
const search=popup.querySelector('[data-searchable-selector-search]');
search.value='nonexistent provider';search.dispatchEvent(new Event('input',{bubbles:true}));
assert(popup.querySelector('[data-searchable-selector-no-match]')?.checkVisibility(),'missing empty result after provider list rebuild');
const enter=new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true});
search.dispatchEvent(enter);
assert(enter.defaultPrevented && popup.open && document.activeElement===search,'empty provider search must consume Enter and retain focus');
search.value='LiteLLM';search.dispatchEvent(new Event('input',{bubbles:true}));
assert(!popup.querySelector('[data-searchable-selector-no-match]').checkVisibility(),'empty message remained after match');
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
let saved=0,cancelled=0,failSave=true,refreshes=0,previews=0;
window.open=()=>({location:{},close(){}});
window.htmx={ajax:async()=>{refreshes++}};
const main=document.createElement('div');main.id='main-content';document.body.append(main);
window.fetch=async(path,options={})=>{
 if(path==='/models/oauth/setup'&&options.method==='POST'){
  assert(options.body.get('anthropic_auth_type')==='oauth','legacy auth selector missing');
  return {ok:true,json:async()=>({session_id:'temporary',connection_id:'account',authorization_url:'https://example.test/auth'})};
 }
 if(path==='/models/oauth/setup/status')return {ok:true,json:async()=>({connected:true})};
 if(path==='/models/oauth/setup/models'){
  assert(options.headers['X-Model-OAuth-Setup']==='temporary','missing setup session');
  if(++previews===1)return {ok:false,json:async()=>({message:'Discovery failed'})};
  return {ok:true,json:async()=>({models:[{id:'new-model',label:'New model',supports_temperature:true,defaults:{max_workers:4},effective:{context_window:128000,max_workers:4}},{id:'other-model',label:'Other model'}]})};
 }
 if(path==='/models/oauth/setup'&&options.method==='DELETE'){cancelled++;return {ok:true};}
 if(path==='/providers'){assert(options.redirect==='manual','save must not follow page redirect');saved++;return {ok:!failSave,json:async()=>({saved:!failSave,message:'Save failed'})};}
 throw Error('unexpected request '+path);
};
const save=form.querySelector('[data-provider-save]');
assert(save.disabled,'OAuth save enabled before connection');
await window.ovProviderConnect(form);
assert(!save.disabled&&saved===0,'connection must not save provider');
assert(form.querySelector('[data-provider-status]').textContent==='Connected. Save to apply.','connected state');
const createTabs=form.querySelectorAll('[role="tab"]'),previewFields=form.querySelector('[data-preview-fields]');
const settle=async()=>{for(let i=0;i<12;i++)await Promise.resolve()};
createTabs[1].click();await settle();
assert(form.querySelector('[data-preview-status]').textContent==='Discovery failed'&&!save.disabled,'failed discovery blocked save');
form.querySelector('[data-preview-retry]').click();await settle();
assert(addDialog.open&&!previewFields.hidden&&!previewFields.disabled&&saved===0,'preview must be available before saving');
const previewPicker=form.querySelector('[data-provider-model]');
assert(previewPicker.options.length===2,'missing provider models');
const previewMenu=previewPicker.closest('[data-searchable-selector]');
previewMenu.querySelector('[data-searchable-selector-trigger]').click();
assert(previewMenu.querySelector('dialog').open,'preview picker cannot open');
previewMenu.querySelector('[data-searchable-selector-id="new-model"]').click();
const context=form.querySelector('[data-setting="context_window"]');
assert(context.value==='128000','missing discovered context');
const enterNumber=(field,value)=>{field.value=value;field.dispatchEvent(new Event('input',{bubbles:true}))};
const previewWorkers=form.querySelector('[data-setting="max_workers"]');
const previewError=form.querySelector('[data-provider-error]');
const unlimited=field=>getComputedStyle(field.nextElementSibling).display!=='none'&&field.nextElementSibling.textContent==='∞';
assert(unlimited(previewWorkers)&&!context.hasAttribute('data-unlimited'),'incorrect unlimited marker');
const previewTimeout=form.querySelector('[data-setting="worker_timeout"]');
enterNumber(previewTimeout,'9223372037');
assert(save.disabled&&previewPicker.disabled&&previewError.textContent.includes('9223372036'),'overflowing timeout accepted during setup');
enterNumber(previewTimeout,'9223372036');
assert(!save.disabled&&!previewPicker.disabled&&!previewError.textContent,'maximum timeout rejected during setup');
enterNumber(previewTimeout,'');
enterNumber(context,'1.5');
assert(save.disabled&&previewError.textContent.includes('Context window'),'fractional token count must immediately block Save');
previewMenu.querySelector('[data-searchable-selector-trigger]').click();
assert(!previewMenu.querySelector('dialog').open,'invalid draft allowed opening the picker');
previewPicker.value='other-model';previewPicker.dispatchEvent(new Event('change',{bubbles:true}));
assert(previewPicker.value==='new-model'&&context.value==='1.5','invalid edit survived a switch to another model');
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
assert(saved===0,'invalid preview submitted');
enterNumber(context,'1e20');
assert(save.disabled&&previewPicker.disabled&&previewError.textContent.includes('Context window')&&previewError.textContent.includes(String(Number.MAX_SAFE_INTEGER)),'oversized context was not flagged');
previewPicker.value='other-model';previewPicker.dispatchEvent(new Event('change',{bubbles:true}));
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
assert(previewPicker.value==='new-model'&&saved===0,'oversized context allowed switching or saving');
enterNumber(context,String(Number.MAX_SAFE_INTEGER));
assert(!save.disabled&&!previewPicker.disabled&&!previewError.textContent,'maximum safe integer rejected');
enterNumber(context,'64000');
enterNumber(form.querySelector('[data-setting="temperature"]'),'0.375');
assert(!save.disabled&&!previewPicker.disabled,'decimal temperature blocked the preview');
enterNumber(previewWorkers,'5');
assert(save.disabled&&previewError.textContent.includes('global worker limit of 4'),'missing global limit feedback');
enterNumber(previewWorkers,'0');
assert(unlimited(previewWorkers)&&!save.disabled&&!previewPicker.disabled&&!previewError.textContent,'zero must restore unlimited workers');
form.querySelector('[data-model-default]').click();
createTabs[0].click();createTabs[1].click();await settle();
assert(previews===2&&context.value==='64000','tab change lost preview edits or refetched');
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
 const draft=JSON.parse(options.body.get('model_settings'));
 assert(draft[0].temperature===0.375,'preview temperature changed on save');
 assert(draft.length===1&&draft[0].id==='new-model'&&draft[0].context_window===64000&&!draft[0].max_workers&&options.body.get('default_id')==='new-model','missing preview edits');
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
failSave=true;
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
assert(previewError.textContent==='Save failed','expected OAuth save error before closing');
failSave=false;
addDialog.close();addDialog.dispatchEvent(new Event('close'));
document.querySelector('[aria-label="Add provider"]').click();
assert(addDialog.open&&!previewError.textContent,'previous save error survived reopening Add provider');
addDialog.close();addDialog.dispatchEvent(new Event('close'));
assert(cancelled>0&&!form.elements.oauth_setup_session.value,'close did not cancel temporary session');
assert(previewFields.hidden&&!new FormData(form).has('model_settings')&&!form.elements.default_id.value,'draft survived close');
form.elements.provider.value='openai';window.ovProviderForm(form);addDialog.showModal();await window.ovProviderConnect(form);
const originalFetch=window.fetch;let finishPreview;
window.fetch=(path,options)=>path==='/models/oauth/setup/models'?new Promise(resolve=>{finishPreview=resolve}):originalFetch(path,options);
createTabs[1].click();createTabs[0].click();form.elements.provider.value='anthropic';window.ovProviderForm(form);
finishPreview({ok:true,json:async()=>({models:[{id:'stale',label:'Stale'}]})});await settle();
assert(previewFields.hidden&&!previewPicker.options.length&&save.disabled,'late discovery survived provider change');
addDialog.close();addDialog.dispatchEvent(new Event('close'));window.fetch=originalFetch;
const normalFetch=window.fetch;let resolveSetup;
window.fetch=(path,options)=>path==='/models/oauth/setup'&&options?.method==='POST'?new Promise(resolve=>{resolveSetup=resolve}):normalFetch(path,options);
form.elements.provider.value='anthropic';form.elements.auth_method.value='oauth';window.ovProviderForm(form);addDialog.showModal();const connecting=window.ovProviderConnect(form);
addDialog.close();addDialog.dispatchEvent(new Event('close'));
const beforeCancel=cancelled;
resolveSetup({ok:true,json:async()=>({session_id:'late-session',authorization_url:'https://example.test/auth'})});
await connecting;
assert(cancelled>beforeCancel&&!form.elements.oauth_setup_session.value&&save.disabled,'late connection survived cancellation');
form.elements.provider.value='openai';form.elements.auth_method.value='api_key';window.ovProviderForm(form);
addDialog.showModal();form.elements.name.value='Team';
let keySaves=0,keyPreviews=0,keyBody,finishKeyPreview;
const released=[];
window.fetch=async(path,options)=>{
 if(path==='/providers/preview'&&options.method==='DELETE'){released.push(options.headers['X-Provider-Preview']);return {ok:true}}
 if(path==='/providers/preview'){
  keyPreviews++;
  assert(options.method==='POST'&&options.body.get('provider')==='openai'&&options.body.get('auth_method')==='api_key','invalid key preview request');
  const key=options.body.get('api_key');
  if(key==='old')return new Promise(resolve=>{finishKeyPreview=resolve});
  if(key==='bad')return {ok:false,json:async()=>({message:'Check your API key'})};
  return {ok:true,json:async()=>({preview_id:'preview-'+key,models:[{id:'model-'+key,label:'Model '+key}]})};
 }
 assert(path==='/providers','unexpected request '+path);
 keySaves++;keyBody=options.body;return {ok:true,json:async()=>({saved:true})};
};
function expectMissingField(field,message) {
 const dialogForm=field.form,previousToast=window.showToast,toasts=[];
 window.showToast=(text,type)=>toasts.push({text,type});
 dialogForm.querySelector('[data-provider-save]').click();
 window.showToast=previousToast;
 assert(dialogForm.querySelector('[role="tab"]').getAttribute('aria-selected')==='true'&&document.activeElement===field,'Save did not reveal and focus '+field.name);
 assert(toasts.length===1&&toasts[0].type==='error'&&toasts[0].text===message,'expected one toast for '+field.name);
}
const changeKey=value=>{createTabs[0].click();form.elements.api_key.value=value;form.elements.api_key.dispatchEvent(new Event('input',{bubbles:true}))};
createTabs[1].click();await settle();
assert(!keyPreviews&&form.querySelector('[data-preview-status]').textContent.includes('API key'),'empty key should prompt without discovery');
expectMissingField(form.elements.api_key,'API key is required.');
changeKey('bad');createTabs[1].click();await settle();
assert(!form.querySelector('[data-preview-retry]').hidden&&previewFields.hidden&&!save.disabled,'missing retry for rejected key');
changeKey('old');createTabs[1].click();changeKey('first');createTabs[1].click();await settle();
finishKeyPreview({ok:true,json:async()=>({preview_id:'stale',models:[{id:'stale',label:'Stale'}]})});await settle();
assert(previewPicker.value==='model-first'&&!previewFields.hidden&&!keySaves,'late response replaced current key models');
assert(released.join(',')==='stale','late preview was not released');
context.value='32000';form.querySelector('[data-model-default]').click();
const keyFetch=window.fetch;
window.fetch=async(path,options)=>path==='/providers'?{ok:false,json:async()=>({message:'Save failed for first key'})}:keyFetch(path,options);
form.requestSubmit(save);await settle();
window.fetch=keyFetch;
assert(previewError.textContent==='Save failed for first key','missing API key save error');
assert(released.length===1&&form._previewID==='preview-first','failed Save discarded preview');
changeKey('second');
assert(released.join(',')==='stale,preview-first','key change did not release the previous preview');
assert(!previewError.textContent,'previous save error survived changing API key');
assert(previewFields.hidden&&!form.elements.default_id.value&&!previewPicker.options.length&&keyPreviews===3,'changing key retained draft or discovered while typing');
createTabs[1].click();await settle();
assert(previewPicker.value==='model-second'&&context.value!=='32000','new key retained previous settings');
context.value='64000';form.querySelector('[data-model-default]').click();
createTabs[0].click();createTabs[1].click();await settle();
assert(keyPreviews===4&&!keySaves&&context.value==='64000','switching tabs lost API key edits');
const saveKeyFetch=window.fetch;
for(const code of ['preview_expired','preview_model_unavailable']) {
 createTabs[0].click();
 let rejected;
 window.fetch=async(path,options)=>{rejected=options.body;return {ok:false,json:async()=>({code,message:'Review your models.'})}};
 form.requestSubmit(save);await settle();
 assert(rejected.get('preview_id')==='preview-second'&&rejected.get('default_id')==='model-second'&&JSON.parse(rejected.get('model_settings'))[0].context_window===64000,'Save dropped the draft after a preview error');
 assert(addDialog.open&&!previewFields.disabled&&!previewFields.closest('section').hidden&&context.value==='64000'&&form.querySelector('[data-model-default]').checked,'preview error cleared model choices');
 const reload=form.querySelector('[data-preview-retry]');
 assert(!reload.hidden&&reload.textContent.includes('Discard'),'missing explicit discard action');
}
window.fetch=saveKeyFetch;
form.querySelector('[data-preview-retry]').click();await settle();
assert(released.join(',')==='stale,preview-first,preview-second','discard did not release the previous preview');
assert(keyPreviews===5&&context.value!=='64000'&&!form.elements.default_id.value&&!previewFields.disabled,'explicit discard failed to reload models');
context.value='64000';form.querySelector('[data-model-default]').click();
window.htmx.ajax=async()=>{throw Error('offline')};
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
assert(keySaves===1&&save.textContent==='Refresh page','API key refresh failure created duplicate connection');
assert(keyBody.get('api_key')==='second'&&keyBody.get('preview_id')==='preview-second'&&keyBody.get('default_id')==='model-second'&&JSON.parse(keyBody.get('model_settings'))[0].context_window===64000,'key preview settings missing at save');
window.htmx.ajax=async()=>{refreshes++};
await window.ovProviderSave({preventDefault(){},target:form,submitter:save});
assert(keySaves===1&&!addDialog.open,'API key retry did not only refresh');
addDialog.dispatchEvent(new Event('close'));
assert(released.length===3,'successful Save already consumed the preview');
let localPreviews=0;
window.fetch=async(path,options)=>{
 if(options.method==='DELETE')return keyFetch(path,options);
 return {ok:true,json:async()=>({preview_id:'local-'+(++localPreviews),models:[{id:'sample',label:'Sample'}]})};
};
form.elements.provider.value='local';window.ovProviderForm(form);addDialog.showModal();
createTabs[1].click();await settle();createTabs[0].click();
form.elements.base_url.value='http://localhost:9000/v1';form.elements.base_url.dispatchEvent(new Event('input',{bubbles:true}));
assert(released.at(-1)==='local-1','endpoint change did not release preview');
createTabs[1].click();await settle();createTabs[0].click();
form.elements.provider.value='ollama';window.ovProviderForm(form);
assert(released.at(-1)==='local-2','provider change did not release preview');
createTabs[1].click();await settle();
form.querySelector('.provider-footer button[type="button"]').click();addDialog.dispatchEvent(new Event('close'));
assert(released.slice(3).join(',')==='local-1,local-2,local-3','Cancel should release only the active preview');
// Hosted OpenVibely discovers models without asking for a key or starting OAuth.
const providerRoot=form.closest('[data-provider-settings-root]');
providerRoot.dataset.hosted='true';window.ovProviderForm(form);addDialog.showModal();
let workspacePreviews=0,workspaceSave;
window.fetch=async(path,options)=>{
 if(path==='/providers/preview'){
  workspacePreviews++;
  assert(options.method==='POST'&&options.body.get('provider')==='openvibely','wrong workspace preview');
  assert(!options.body.has('api_key')&&!options.body.has('base_url'),'workspace preview sent browser credentials or endpoint');
  return {ok:true,json:async()=>({preview_id:'workspace-preview',models:[{id:'workspace-model',label:'Workspace model'}]})};
 }
 assert(path==='/providers','unexpected workspace request '+path);
 workspaceSave=options.body;return {ok:true,json:async()=>({saved:true})};
};
assert(form.querySelector('[data-provider-key]').classList.contains('hidden')&&form.querySelector('[data-provider-oauth]').classList.contains('hidden')&&!save.disabled,'workspace requires credentials');
createTabs[1].click();await settle();
assert(!workspaceSave&&!previewFields.hidden&&previewPicker.value==='workspace-model','workspace models unavailable before Save');
enterNumber(previewWorkers,'1e20');
assert(save.disabled&&previewPicker.disabled&&previewError.textContent.includes('Max workers')&&!previewError.textContent.includes('global'),'oversized worker limit without a global ceiling');
enterNumber(previewWorkers,'');
context.value='64000';form.querySelector('[data-model-default]').click();
createTabs[0].click();createTabs[1].click();await settle();
form.requestSubmit(save);await settle();
assert(!addDialog.open&&workspacePreviews===1&&workspaceSave.get('preview_id')==='workspace-preview','workspace preview missing at Save');
assert(workspaceSave.get('default_id')==='workspace-model'&&JSON.parse(workspaceSave.get('model_settings'))[0].context_window===64000,'workspace edits lost');
providerRoot.dataset.hosted='false';addDialog.dispatchEvent(new Event('close'));
assert(save.disabled&&!form.querySelector('[data-provider-oauth]').classList.contains('hidden'),'non-hosted OpenVibely lost OAuth');
// The editor stages every section and sends one request, never per-field saves.
const settings={auth_method:'api_key',name:'Work',api_key:'fixture-saved-key',base_url:'http://localhost:8000/v1',models:[
 {id:'work-one',label:'one',is_default:true,supports_temperature:true,efforts:['low','high'],supports_fast:false,temperature:0.35,context_window:0,default_max_tokens:0,effective:{context_window:32000,default_max_tokens:4096,compaction_threshold:28000,max_workers:25,worker_timeout:1800,reasoning_effort:'high',service_tier:'default'},defaults:{max_workers:25,reasoning_effort:'high',service_tier:'default'},compaction_threshold:0,reasoning_effort:'',service_tier:'',auto_start_tasks:false,max_workers:0,worker_timeout:0},
 {id:'work-two',label:'two',is_default:false,supports_temperature:false,supports_output_limit:true,efforts:[],supports_fast:false,temperature:0,context_window:16000,default_max_tokens:2048,compaction_threshold:0,reasoning_effort:'',service_tier:'',auto_start_tasks:false,max_workers:30,defaults:{max_workers:25},worker_timeout:0}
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
const editSave=editor.querySelector('[data-provider-save]'),editError=editor.querySelector('[data-provider-error]');
const editWorkers=editor.querySelector('[data-setting="max_workers"]'),temperature=editor.querySelector('[data-setting="temperature"]');
assert(temperature.value==='0.35'&&!editSave.disabled&&!editError.textContent,'saved decimal temperature blocked editing');
assert(unlimited(editWorkers)&&editWorkers.value==='', 'global capacity shown as an explicit model limit');
const timeout=editor.querySelector('[data-setting="worker_timeout"]');
enterNumber(timeout,'9223372037');
assert(editSave.disabled&&modelMenu.querySelector('[data-searchable-selector-trigger]').disabled&&editError.textContent.includes('Worker timeout'),'unsafe timeout allowed in editor');
enterNumber(timeout,'1800');
assert(!editSave.disabled&&!editError.textContent,'corrected timeout still blocked Save');
enterNumber(editWorkers,'-5');
assert(editSave.disabled&&editError.textContent.includes('Max workers')&&!unlimited(editWorkers),'negative worker count accepted');
enterNumber(temperature,'-0.01');enterNumber(editWorkers,'3');
assert(editSave.disabled&&editError.textContent.includes('temperature')&&!unlimited(editWorkers),'negative temperature not checked after correcting workers');
enterNumber(temperature,'2.1');
assert(editSave.disabled&&modelMenu.querySelector('[data-searchable-selector-trigger]').disabled,'out-of-range temperature accepted');
editor.elements.auth_method.value='oauth';window.ovProviderEditAuth(editor);
enterNumber(temperature,'0');
assert(!modelMenu.querySelector('[data-searchable-selector-trigger]').disabled&&editSave.disabled,'correcting a number bypassed OAuth');
editor.elements.auth_method.value='api_key';window.ovProviderEditAuth(editor);
assert(!editSave.disabled&&!editError.textContent&&!temperature.hasAttribute('data-unlimited'),'zero temperature should be valid');
editor.querySelector('[data-setting="context_window"]').value='64000';
const models=editor.querySelector('[data-provider-model]');models.value='work-two';window.ovProviderSelectModel(editor);
assert(editor.querySelector('[data-model-temperature]').hidden,'unsupported temperature shown');
assert(editWorkers.value==='30'&&!editSave.disabled&&!models.disabled,'lower global limit blocked an unchanged model');
const outputLimit=editor.querySelector('[data-setting="default_max_tokens"]');
enterNumber(outputLimit,'4096');
assert(editSave.disabled&&editError.textContent.includes('global worker limit of 25'),'edited model skipped the global cap');
enterNumber(outputLimit,'2048');
assert(!editSave.disabled&&!models.disabled,'undoing edits did not restore the saved model');
assert(!editor.querySelector('[data-model-output-limit]').hidden&&!editor.querySelector('[data-setting="default_max_tokens"]').disabled,'supported output control hidden');
models.value='work-one';window.ovProviderSelectModel(editor);
assert(editor.querySelector('[data-setting="context_window"]').value==='64000'&&editWorkers.value==='3','switching models lost draft');
enterNumber(editWorkers,'');
models.value='work-two';window.ovProviderSelectModel(editor);models.value='work-one';window.ovProviderSelectModel(editor);
assert(unlimited(editWorkers)&&!editSave.disabled,'cleared worker limit did not stay unlimited');
models.value='work-two';window.ovProviderSelectModel(editor);
const editDefault=editor.querySelector('[data-model-default]');
editDefault.click();
assert(editor.elements.default_id.value==='work-two'&&editWrites===0,'default change was not staged');
editor.querySelector('.provider-footer button[type="button"]').click();
await window.ovProviderEdit('work');
assert(editor.elements.name.value==='Work'&&editor.querySelector('[data-setting="context_window"]').value==='32000','Cancel retained edits');
assert(editDefault.checked&&editDefault.disabled,'Cancel did not restore the saved default');
editor.elements.name.value='Rename only';
await window.ovProviderSave({preventDefault(){},target:editor,submitter:editSave});
assert(editWrites===1&&editedBody.get('name')==='Rename only'&&!editedBody.get('default_id')&&editedBody.get('model_settings')==='[]','rename submitted canceled model edits');
await window.ovProviderEdit('work');tabs[1].click();
models.value='work-two';window.ovProviderSelectModel(editor);
assert(models.value==='work-two','saved decimal temperature blocked switching models');
editDefault.click();
assert(editor.elements.default_id.value==='work-two'&&!editDefault.disabled,'new default should be reversible');
models.value='work-one';window.ovProviderSelectModel(editor);
assert(temperature.value==='0.35','switching models changed the saved temperature');
assert(!editDefault.checked&&!editDefault.disabled,'browsing the saved model reverted the pending default');
editDefault.click();editDefault.click();
assert(editDefault.checked&&editDefault.disabled&&!editor.elements.default_id.value,'restored default could be unchecked');
assert(modelMenu.querySelector('[data-searchable-selector-id="work-one"] .ov-badge-default')&&modelMenu.querySelectorAll('.ov-badge-default').length===1,'picker disagrees with restored default');
tabs[0].click();
const saveFetch=window.fetch, oldToast=window.showToast;
editor.elements.name.value='';editor.elements.api_key.value='';tabs[1].click();
editor.querySelector('[data-setting="context_window"]').value='64000';
expectMissingField(editor.elements.name,'Provider name is required.');
editor.elements.name.value='Renamed';tabs[1].click();
expectMissingField(editor.elements.api_key,'API key is required.');
assert(editWrites===1,'missing connection fields submitted changes');
editor.elements.api_key.value=settings.api_key;tabs[1].click();
assert(editor.querySelector('[data-setting="context_window"]').value==='64000','missing connection fields discarded model edits');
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
assert(editWrites===2&&editedBody.get('name')==='Renamed','single save missing name');
assert(!editedBody.get('default_id'),'restoring the saved default submitted an unnecessary default change');
assert(editedBody.get('api_key_changed')==='false','untouched key overwritten');
const edits=JSON.parse(editedBody.get('model_settings'));
assert(edits[0].temperature===0.35,'unrelated edits changed the saved temperature');
assert(edits[0].default_max_tokens===0&&edits[0].worker_timeout===0,'displaying effective defaults created overrides');
assert(edits.length===1&&edits[0].id==='work-one'&&edits[0].context_window===64000,'wrong model override');
assert(editor.elements.api_key.required,'hosted API key requirement removed');
// Returning to a model must show inherited values without saving them as overrides.
editor.closest('dialog').dispatchEvent(new Event('close'));
const overrides={context_window:64000,default_max_tokens:2048,compaction_threshold:50000,worker_timeout:600};
const inherited={context_window:128000,default_max_tokens:8192,compaction_threshold:115200,worker_timeout:1800};
const first=settings.models[0];
const fieldFor=key=>editor.querySelector('[data-setting="'+key+'"]');
const switchBack=()=>{models.value='work-two';window.ovProviderSelectModel(editor);models.value='work-one';window.ovProviderSelectModel(editor)};
Object.assign(first.defaults,inherited);
first.context_window=64000;
Object.assign(first.effective,{context_window:64000,compaction_threshold:57600});
await window.ovProviderEdit('work');tabs[1].click();
assert(fieldFor('compaction_threshold').value==='57600','inherited threshold ignored the saved window');
enterNumber(fieldFor('context_window'),'');switchBack();
assert(fieldFor('compaction_threshold').value==='115200','automatic threshold retained the cleared window');
editor.closest('dialog').close();editor.closest('dialog').dispatchEvent(new Event('close'));
Object.assign(first,overrides,{supports_output_limit:true});
Object.assign(first.effective,overrides);
await window.ovProviderEdit('work');tabs[1].click();
for(const [key,value] of Object.entries(overrides))assert(fieldFor(key).valueAsNumber===value,'missing saved override for '+key);
enterNumber(fieldFor('compaction_threshold'),'');switchBack();
assert(!fieldFor('compaction_threshold').value&&fieldFor('compaction_threshold').placeholder==='Automatic','custom window showed the full-window threshold');
for(const key of ['context_window','default_max_tokens','worker_timeout'])enterNumber(fieldFor(key),'');
switchBack();
for(const [key,value] of Object.entries(inherited))assert(fieldFor(key).valueAsNumber===value,'stale value after clearing '+key);
await window.ovProviderSave({preventDefault(){},target:editor,submitter:editSave});
const cleared=JSON.parse(editedBody.get('model_settings'));
assert(editWrites===3&&cleared.length===1&&cleared[0].id==='work-one','clearing overrides changed another model');
for(const key of Object.keys(inherited))assert(cleared[0][key]===0,'default saved as an explicit override for '+key);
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
 const endpoint=localEditor.elements.base_url,previousURL=endpoint.value;
 endpoint.value='';localEditor.querySelectorAll('[role="tab"]')[1].click();
 expectMissingField(endpoint,'Server URL is required.');
 endpoint.value=previousURL;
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
