package components

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
)

func TestBrowserFunctional_TaskServerSwitchSingleSend(t *testing.T) {
	for _, scenario := range []struct{ accepted, mini bool }{{false, false}, {true, false}, {true, true}, {false, true}} {
		accepted, mini := scenario.accepted, scenario.mini
		t.Run(fmt.Sprintf("accepted=%t/mini=%t", accepted, mini), func(t *testing.T) {
			chrome := testChromePath(t)
			var content bytes.Buffer
			saved := "auto"
			if mini {
				saved = "default"
				if !accepted {
					saved = "old"
				}
			}
			ctx := WithTaskSelection(context.Background(), TaskModelPreference{AgentID: saved})
			if mini {
				ctx = WithTaskServerPreference(ctx, "bbbbbbbbbbbbbbbb", "Cloud")
			}
			if err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/send", TargetID: "messages", TaskID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ProjectID: "local-project", DefaultAgentID: "old", AllowTaskServerMove: true, ShowModelSelector: true, RememberTaskModel: true}).Render(ctx, &content); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/task-checklist.js" {
					http.ServeFile(w, r, "../../assets/task-checklist.js")
					return
				}
				fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><script src="/task-checklist.js"></script><script>
sessionStorage.clear();let calls=[];
window.openVibelyWorkspacePrefix=JSON.stringify(['bob','studio'])+':';
window.watchTaskCatalog=async({server})=>server==='local'
 ? {user:'',server,selected:'auto',options:'{}',html:'<li data-value="auto">Auto</li><li data-value="default">Default</li>'}
 : ({user:'',server,selected:'auto',
 options:JSON.stringify({'r-bbbbbbbbbbbbbbbb-model:gpt-6.2-sol':{reasoning_effort:'high',service_tier:'priority'}}),
 html:'<li data-value="auto">Auto</li><li data-value="default" data-picker-effective-id="r-bbbbbbbbbbbbbbbb-model">Default</li>'+
 '<li data-value="other" data-picker-provider="openai">Other</li><li data-value="r-bbbbbbbbbbbbbbbb-model" data-picker-provider="openai" data-picker-model="gpt-6.2-sol" data-picker-efforts="medium,high" data-picker-fast="true">Cloud model</li>'});
window.fetch=async(url,options)=>{
 calls.push(url);
 if(options?.method==='POST')throw Error('composer must not make setup/move/send requests');
 if(url==='/ui/project-catalog')return {ok:true,text:async()=>'<select data-project-catalog-servers><option value="bbbbbbbbbbbbbbbb">Cloud</option></select>'};
 if(url.startsWith('/ui/model-favorites'))return new Response('{}');
 if(url.startsWith('/conversation/model-settings'))return new Response(JSON.stringify({agent_id:'default',reasoning_effort:'',service_tier:''}));
 throw Error('unexpected endpoint '+url);
};
</script><div id="messages" style="height:100px;overflow:auto"><div style="height:2000px">Existing conversation</div></div>`+content.String())
				fmt.Fprintf(w, `<script>
setTimeout(async()=>{try{
 const wait=async(fn)=>{for(let i=0;i<150;i++){if(fn())return;await new Promise(r=>setTimeout(r,20));}throw Error('timeout')};
 const root=document.querySelector('[data-task-server-switch]'),form=root.closest('form'),input=form.querySelector('ov-editor'),button=form.querySelector('[data-composer-server]');
 await wait(()=>root.dataset.loaded==='true');await document.querySelector('.chat-model-select')._ovModelState.ready;
 if(document.querySelector('dialog, [data-copy-open], [data-move-open]'))throw Error('extra controls');
 input.value='Keep my prompt';input.dispatchEvent(new Event('input',{bubbles:true}));
 const picker=form.querySelector('.chat-model-select');
 const switchTo=async value=>{
  button.dispatchEvent(new CustomEvent('chat-select-change',{detail:{value}}));
  await wait(()=>form.dataset.destinationModelsPending==='false');
  return new FormData(form);
 };
 const restored = !!root.dataset.preferredServer;
 if(restored)await wait(()=>form.dataset.destinationModelsPending==='false');
 const watch=window.watchTaskCatalog;
 if(!restored){
  window.watchTaskCatalog=async()=>{throw Error('catalog unavailable')};
  button.dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'bbbbbbbbbbbbbbbb'}}));
  await wait(()=>picker.textContent.trim()==='Retry loading models');
  if(picker.disabled||picker.title!=='Could not load models'||form.dataset.destinationModelsPending!=='true')throw Error('missing retry or Send not blocked');
  window.watchTaskCatalog=watch;
  picker.click();
  await wait(()=>form.dataset.destinationModelsPending==='false');
 }
 const remote=new FormData(form);
 if(remote.get('agent_id')!=='r-bbbbbbbbbbbbbbbb-model'||picker.innerText.trim()!=='Cloud model')throw Error('destination model '+remote.get('agent_id')+' label '+picker.innerText);
 if(remote.get('reasoning_effort')!=='high'||remote.get('service_tier')!=='priority')throw Error('missing destination settings');
 if(restored){
  root._applyServers({servers:[]});
  window.watchTaskCatalog=async()=>{throw Error('Local lookup failed')};
  button.dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'local'}}));
  await wait(()=>picker.textContent.trim()==='Retry loading models');
  if(!button.parentElement.hidden||!form._composerSendBlocked())throw Error('Local-only retry exposed server picker or allowed Send');
  // The project changed defaults while Cloud was selected. The first Local
  // snapshot arrives while the picker is disabled and has no cached Local list.
  window.watchTaskCatalog=async request=>{
   const snapshot=await watch(request);
   snapshot.html='<li data-value="auto">Auto</li><li data-value="default" data-project-default="new" data-picker-effective-id="new">Default</li>'+
    '<li data-value="old" data-picker-provider="openai">Old model</li><li data-value="new" data-picker-model="gpt-6.2-sol" data-picker-efforts="medium,high" data-picker-fast="true" data-picker-provider="openai">New model</li>';
   if(request.task)snapshot.inherited={agent_id:'new',reasoning_effort:'high',service_tier:'priority'};
   document.dispatchEvent(new CustomEvent('openvibely:task-catalog',{detail:snapshot}));
   return snapshot;
  };
  picker.click();
  await wait(()=>!form._composerSendBlocked());
  if(picker.disabled||!button.parentElement.hidden)throw Error('Local retry failed');
  root._applyServers({servers:[{id:'bbbbbbbbbbbbbbbb',name:'Cloud'}]});
 }else await switchTo('local');
 const local=new FormData(form);
 if(picker.dataset.savedAgent==='default'){
  if(local.get('agent_id')!=='new'||picker.innerText.trim()!=='New model'||local.get('reasoning_effort')!=='high'||local.get('service_tier')!=='priority')throw Error('stale Local default: '+picker.innerText+' '+local.get('agent_id'));
  // Another pane can cache the new global default, but only this task's
  // fresh snapshot supplies its controls. A manual edit takes precedence.
  const cloud='bbbbbbbbbbbbbbbb';
  const cached={user:'',server:'local',selected:'auto',options:'{}',html:'<li data-value="default" data-picker-effective-id="latest">Default</li>'+
   '<li data-value="latest" data-picker-global="true" data-picker-model="gpt-6.2-sol" data-picker-efforts="medium,high" data-picker-fast="true" data-picker-provider="openai">Latest</li>'};
  const push=detail=>document.dispatchEvent(new CustomEvent('openvibely:task-catalog',{detail}));
  // The project now inherits the global default, initially still New model.
  push({...cached,html:cached.html.replaceAll('latest','new'),inherited:{agent_id:'new',reasoning_effort:'high',service_tier:'priority'}});
  // A failed refresh must preserve the same model's overrides, but must
  // never send those overrides for a newly cached default.
  for(const same of [true,false]){
   window.watchTaskCatalog=watch;
   await switchTo(cloud);
   if(!same)push({...cached,pane:document.createElement('section')});
   window.watchTaskCatalog=async()=>{throw Error('refresh unavailable')};
   await switchTo('local');
   await wait(()=>picker._ovRefreshModels);
   const payload=form._captureChatSubmission();
   if(form._composerSendBlocked()||payload.modelID!==(same?'new':'latest')||payload.reasoningEffort!==(same?'high':'')||payload.serviceTier!==(same?'priority':''))throw Error('wrong cached Send settings: '+payload.modelID+' '+payload.reasoningEffort+' '+payload.serviceTier);
  }
  for(const edit of [false,true]){
   window.watchTaskCatalog=watch;
   await switchTo(cloud);
   push({...cached,pane:document.createElement('section')});
   let release;
   window.watchTaskCatalog=()=>new Promise(resolve=>{
    release=()=>{
     const snapshot={...cached,inherited:{agent_id:'latest',reasoning_effort:'medium',service_tier:'default'}};
     push(snapshot);
     resolve(snapshot);
    };
   });
   const immediate=await switchTo('local');
   if(immediate.get('agent_id')!=='latest'||!release)throw Error('cached global default missing');
   if(edit){
    picker.click();
    document.querySelector('.ov-mp-fast-toggle').click();
    window.ovModelPicker.close();
   }
   release();
   const result=new FormData(form);
   if(result.get('reasoning_effort')!=='medium'||result.get('service_tier')!==(edit?'priority':'default'))throw Error('wrong cached controls: '+result.get('reasoning_effort')+' '+result.get('service_tier'));
  }
 }else if(local.get('agent_id')!==(restored?'old':'auto')||local.get('reasoning_effort')||local.get('service_tier'))throw Error('original task settings lost');
 let rejectRefresh, retries=0;
 window.watchTaskCatalog=()=>new Promise((_,reject)=>rejectRefresh=reject);
 button.dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'bbbbbbbbbbbbbbbb'}}));
 await wait(()=>rejectRefresh&&form.dataset.destinationModelsPending==='false');
 if(picker.disabled||picker.hasAttribute('data-picker-skeleton')||picker.innerText.trim()!=='Cloud model')throw Error('cached selection not ready during refresh');
 rejectRefresh(Error('refresh failed'));
 await new Promise(resolve=>setTimeout(resolve,20));
 if(picker.disabled||picker.innerText.trim()!=='Cloud model'||form.dataset.destinationModelsPending!=='false')throw Error('refresh discarded cached models');
 window.watchTaskCatalog=(...args)=>{retries++;return watch(...args)};
 picker.click();
 await wait(()=>retries===1&&picker.getAttribute('aria-expanded')==='true');
 // A late destination default should replace a cached default, but never a manual choice.
 const original=await watch({server:'bbbbbbbbbbbbbbbb'});
 const updated={...original,html:original.html.replace('data-picker-effective-id="r-bbbbbbbbbbbbbbbb-model"','data-picker-effective-id="other"')};
 const publish=detail=>document.dispatchEvent(new CustomEvent('openvibely:task-catalog',{detail}));
 if(restored)document.querySelector('#conversation-model-picker [data-model="r-bbbbbbbbbbbbbbbb-model"]').click();
 publish(updated);
 const expected=restored?'r-bbbbbbbbbbbbbbbb-model':'other';
 if(new FormData(form).get('agent_id')!==expected||picker.innerText.trim()!==(restored?'Cloud model':'Other'))throw Error('wrong destination after default change: '+picker.innerText);
 if(!restored&&(form.elements.service_tier.value||form.elements.reasoning_effort.value))throw Error('old model controls carried forward');
 publish(original);
 window.ovModelPicker.close();window.watchTaskCatalog=watch;
 const data=new FormData(form);
 if(data.get('agent_id')!==remote.get('agent_id')||data.get('reasoning_effort')!=='high'||data.get('service_tier')!=='priority')throw Error('destination settings lost on return');
 if(calls.some(url=>url.startsWith('/conversation/model-settings')))throw Error('unexpected settings lookup');
 if(data.get('server_id')!=='bbbbbbbbbbbbbbbb'||data.get('message')!=='Keep my prompt')throw Error('Send is missing selected server or prompt');
 const sourceKey=form.dataset.attachmentStateKey;
 window._chatPendingAttachmentStates[sourceKey]={sessionID:'source',projectID:'local-project',attachments:[{filename:'notes.txt',session_id:'source'}]};
 window.restoreChatPendingAttachmentState(form);
 const list={revision:1,mutation:'initial',items:[{id:'login',title:'Login',content:'Fix login',note:'Mobile',file_group:'files',attachments:['login.png']}]};
 window.ovTaskChecklist.receive(root.dataset.taskId,list);
 const source=form.previousElementSibling;
 source.querySelector('.ov-list-toggle').click();
 let progress;window.showToast=(message,type)=>{if(type==='info')progress=message};
 const prefix=window.openVibelyWorkspacePrefix;
 const recoveryKey=prefix+'ov.task-handoff.'+root.dataset.taskId;
 function failPopup(){
  const xhr={status:503,getResponseHeader:()=>null};
  const message='> Quoted context\n> Other quote\n\nExplain';
  const triggeringEvent={_chatSubmissionPayload:{mini:'popup',message}};
  const detail={elt:form,xhr,requestConfig:{triggeringEvent}};
  input.value=message;
  form.dispatchEvent(new CustomEvent('htmx:beforeRequest',{bubbles:true,detail}));
  input.value='Keep my prompt';
  form.dispatchEvent(new CustomEvent('htmx:afterRequest',{bubbles:true,detail}));
 }
 failPopup();
 if(sessionStorage.getItem(recoveryKey)!==null)throw Error('popup created main recovery draft');
 const failed={status:503,getResponseHeader:()=>null};
 const before=new CustomEvent('htmx:beforeRequest',{bubbles:true,cancelable:true,detail:{elt:form,xhr:failed}});form.dispatchEvent(before);
 if(before.defaultPrevented)throw Error('normal Send intercepted');
 form.dispatchEvent(new CustomEvent('htmx:afterRequest',{bubbles:true,detail:{elt:form,successful:false,xhr:failed}}));
 if(input.value!=='Keep my prompt'||new FormData(form).get('attachment_session_id')!=='source')throw Error('failed Send lost draft');
 failPopup();
 const saved=JSON.parse(sessionStorage.getItem(recoveryKey));if(saved.destination!=='bbbbbbbbbbbbbbbb'||saved.message!=='Keep my prompt')throw Error('retry state not saved');
 const mini=%t,accepted=%t;
 if(progress!=='Moving task to Cloud…')throw Error('unexpected move notice '+progress);
 const payload=mini?{mini:'popup',unsentDraft:window.saveChatPendingAttachmentState(form)}:{};
 if(!source.store.selected)throw Error('failed move cleared checklist selection');
 const target='r-bbbbbbbbbbbbbbbb-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa';
 if(mini)payload.moveQuote={task:root.dataset.taskId,text:'Other quote',attachments:[]};
 payload.message=input.value;payload.parameters={};
 window.ovTaskChecklist.capture(form,payload);
 window.ovTaskChecklist.started(payload);
 const messages=document.getElementById('messages');messages.scrollTop=200;
 let navigations=0;
 window.openVibelyNavigate=url=>{
  if(++navigations>1)return Promise.resolve();
  if(url!='/tasks/r-bbbbbbbbbbbbbbbb-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa?tab=chat')throw Error('wrong destination URL');
  if(!messages.textContent.includes('Existing conversation'))throw Error('conversation cleared before navigation');
  if(window._taskThreadDrafts['task-thread-draft-r-bbbbbbbbbbbbbbbb-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa']!==(accepted&&!mini?'':'Keep my prompt'))throw Error('wrong destination draft');
  if(sessionStorage.getItem(prefix+'openvibely-task-thread-draft-r-bbbbbbbbbbbbbbbb-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa')!==(accepted&&!mini?null:'Keep my prompt'))throw Error('wrong stored destination draft');
  const draft=window._chatPendingAttachmentStates['openvibely-task-thread-attachments-r-bbbbbbbbbbbbbbbb-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'];
  const expectedSession=mini?'unsent-session':'new-session';
  if(mini && (window._chatPendingAttachmentStates[sourceKey]||sessionStorage.getItem(prefix+sourceKey)))throw Error('stale source draft');
  if(accepted&&!mini ? !!draft : draft?.sessionID!==expectedSession||draft.attachments[0].session_id!==expectedSession||draft.attachments[0].filename!=='notes.txt'||draft.projectID!=='new-project')throw Error('wrong destination attachment session');
  window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{task_moved:true,task_id:'r-bbbbbbbbbbbbbbbb-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'}}));
  document.body.dispatchEvent(new CustomEvent('htmx:afterRequest',{detail:{xhr:{getResponseHeader:key=>key==='X-Task-Location'?url:null}}}));
  messages.scrollTop=0;document.body.dispatchEvent(new CustomEvent('htmx:afterSwap'));
  if(messages.scrollTop!==200)throw Error('scroll lost');
  return Promise.resolve();
 };
 form.dispatchEvent(new CustomEvent('htmx:afterRequest',{bubbles:true,detail:{elt:form,successful:true,xhr:{_chatSubmittedPayload:payload,status:200,responseText:'',getResponseHeader:key=>key==='X-Task-Handoff-URL'?'/tasks/r-bbbbbbbbbbbbbbbb-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa?tab=chat':key==='X-Task-Handoff-Accepted'?String(accepted):key==='X-Task-Handoff-Draft-Session'&&mini?'unsent-session':key==='X-Task-Handoff-Session'?'new-session':key==='X-Task-Handoff-Project'?'new-project':null}}}));
 if(navigations!==1)throw Error('duplicate navigation');
 if(sessionStorage.getItem(recoveryKey))throw Error('handoff recovery not cleared');
 const targetKey='openvibely-task-thread-attachments-'+target;
 if(sessionStorage.getItem(targetKey)||sessionStorage.getItem('ov.task-handoff.'+root.dataset.taskId))throw Error('unscoped handoff');
 if(mini||!accepted){
  delete window._chatPendingAttachmentStates[targetKey];
  form.dataset.attachmentStateKey=targetKey;
  if(!window.restoreChatPendingAttachmentState(form)||new FormData(form).get('attachment_session_id')!==(mini?'unsent-session':'new-session'))throw Error('attachment not restored from storage');
  form.dataset.attachmentStateKey=sourceKey;
 }
 const dest=document.createElement('ov-task-checklist');dest.dataset.task=target;
 form.before(dest);
 const recover=!mini&&!accepted;
 if(dest.attachmentPending!==recover)throw Error('wrong waiting state for checklist recovery');
 window.ovTaskChecklist.receive(target,list);
 const retry={message:'Keep my prompt',parameters:{}};
 window.ovTaskChecklist.capture(form,retry);
 if(dest.attachmentPending||!!retry.checklist!==recover)throw Error('wrong destination checklist selection');
 if(recover && (retry.parameters.checklist_group!=='files'||retry.message!=='> Quoted context\n> Fix login\n> Mobile\n\nKeep my prompt'))throw Error('lost checklist context on retry');
 dest.remove();source.remove();
 const returned=document.createElement('ov-task-checklist');returned.dataset.task=root.dataset.taskId;
 form.before(returned);window.ovTaskChecklist.receive(root.dataset.taskId,list);
 const next={message:'Unrelated',parameters:{}};
 window.ovTaskChecklist.capture(form,next);
 if(returned.store.selected||next.checklist||next.parameters.checklist_group||next.message!=='Unrelated')throw Error('return to source resurrected selection');
 document.body.dataset.testResult='pass';
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}},100);
</script>`, mini, accepted)
			}))
			defer server.Close()
			runHeadlessChromeCDPFixture(t, chrome, server.URL, "single Send handoff", 1200, 900, 10*time.Second)
		})
	}
}

func TestBrowserFunctional_TaskServerPickerAfterCreation(t *testing.T) {
	chrome := testChromePath(t)
	var content bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/send", TargetID: "messages", TaskID: "created", ProjectID: "local-project", AllowTaskServerMove: true, ShowModelSelector: true}).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	var remote bytes.Buffer
	ctx := templateui.WithServerDisplay(context.Background(), func(string) templateui.ServerDisplay { return templateui.ServerDisplay{Name: "Cloud"} })
	if err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/send", TargetID: "messages", TaskID: "remote", ProjectID: "r-0123456789abcdef-project", AllowTaskServerMove: true, ShowModelSelector: true}).Render(ctx, &remote); err != nil {
		t.Fatal(err)
	}
	var unnamed bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", TaskID: "unnamed", ProjectID: "r-0123456789abcdef-project", AllowTaskServerMove: true, ShowModelSelector: true}).Render(context.Background(), &unnamed); err != nil {
		t.Fatal(err)
	}
	var initial bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/create", TargetID: "main-content", DiscardDraftOnLeave: true}).Render(context.Background(), &initial); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/unnamed" {
			fmt.Fprint(w, `<div id="task-thread-view">`+unnamed.String()+`</div>`)
			return
		}
		if r.URL.Path == "/remote" {
			fmt.Fprint(w, `<div id="task-thread-view">`+remote.String()+`</div>`)
			return
		}
		if r.URL.Path == "/create" || r.URL.Path == "/poll" {
			if r.URL.Path == "/create" {
				w.Header().Set("HX-Retarget", "#main-content")
				w.Header().Set("HX-Reswap", "innerHTML")
			}
			fmt.Fprint(w, `<div id="task-thread-view">`+content.String()+`</div>`)
			return
		}
		fmt.Fprintf(w, `<!doctype html><body data-test-result="pending" hx-ext="morph"><script src="/static/vendor/htmx.min.js"></script><script src="%s"></script><script>
window.watchTaskCatalog=async({server})=>({user:'',server,options:'{}',selected:'default',html:'<li data-value="auto">Auto</li><li data-value="default">Default</li>'});
window.fetch=async(url)=>{
 if(url==='/ui/project-catalog')return new Promise(resolve=>window.finishCatalog=options=>{
  delete window.finishCatalog;
  resolve(new Response('<select data-project-catalog-servers>'+options+'</select>'));
 });
 if(url.startsWith('/ui/model-favorites'))return new Response('{}');
 if(url.startsWith('/conversation/model-settings'))return new Response(JSON.stringify({agent_id:'default',reasoning_effort:'',service_tier:''}));
 return new Response('');
};
</script><main id="main-content">%s</main><div id="messages"></div><script>
setTimeout(async()=>{try{
 const wait=async(fn)=>{for(let i=0;i<100;i++){if(fn())return;await new Promise(r=>setTimeout(r,20));}throw Error('timeout '+fn)};
 document.getElementById('message').value='Start task';
 document.getElementById('task-thread-form').requestSubmit();
 const cloud='<option value="cloud">Cloud</option>';
 const checkPending=async(name,visible)=>{
  await wait(()=>window.finishCatalog);
  const picker=document.querySelector('[data-composer-server]');
  if(!picker.disabled||picker.querySelector('.chat-custom-select-label').textContent!==name || !!picker.getClientRects().length!==visible)throw Error('wrong pending server: '+picker.outerHTML);
 };
 await checkPending('Local',false);
 finishCatalog(cloud);
 await wait(()=>document.querySelector('[data-task-server-switch]')?.dataset.loaded==='true');
 const button=document.querySelector('[data-composer-server]');
 if(button.disabled||button.querySelector('.chat-custom-select-label').textContent!=='Local')throw Error('incorrect local label: '+button.textContent);
 if(!button.parentElement.querySelector('[data-value="cloud"]'))throw Error('missing remote');
 await htmx.ajax('GET','/poll',{target:'#task-thread-view',swap:'morph:outerHTML'});
 await new Promise(r=>setTimeout(r,100));
 if(button.querySelector('.chat-custom-select-label').textContent!=='Local')throw Error('poll reset label: '+button.textContent);
 if(!button.parentElement.querySelector('[data-value="cloud"]'))throw Error('poll lost remote');
 button.dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'cloud'}}));
 await wait(()=>document.getElementById('task-thread-form').dataset.destinationModelsPending==='false');
 await htmx.ajax('GET','/poll',{target:'#task-thread-view',swap:'morph:outerHTML'});
 await new Promise(r=>setTimeout(r,100));
 const form=document.getElementById('task-thread-form');
 if(form.querySelector('[data-composer-server]')!==button)throw Error('poll replaced picker');
 if(button.querySelector('.chat-custom-select-label').textContent!=='Cloud')throw Error('poll lost selected destination');
 if(new FormData(form).get('server_id')!=='cloud')throw Error('poll reset submitted server');
 button.dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'local'}}));
 if(new FormData(form).get('server_id')!=='local')throw Error('picker stopped handling selection');
 await htmx.ajax('GET','/create',{target:'#main-content',swap:'innerHTML'});
 await checkPending('Local',true);
 finishCatalog(cloud);
 await wait(()=>document.querySelector('[data-task-server-switch]')?.dataset.loaded==='true');
 const reopened=document.getElementById('task-thread-form');
 if(reopened===form)throw Error('navigation did not replace form');
 reopened.querySelector('[data-composer-server]').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'cloud'}}));
 if(new FormData(reopened).get('server_id')!=='cloud')throw Error('navigation retained stale picker handlers');
 await htmx.ajax('GET','/remote',{target:'#main-content',swap:'innerHTML'});
 await checkPending('Cloud',true);
 if(document.querySelector('[data-composer-server][data-picker-skeleton]'))throw Error('known remote shimmered');
 const remote=document.querySelector('[data-composer-server]');
 remote.dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'local'}}));
 finishCatalog('');
 await wait(()=>document.querySelector('[data-task-server-switch]')?.dataset.loaded==='true');
 if(remote.querySelector('.chat-custom-select-label').textContent!=='Local'||new FormData(remote.form).get('server_id')!=='local')throw Error('refresh reset destination');
 await htmx.ajax('GET','/create',{target:'#main-content',swap:'innerHTML'});
 await checkPending('Local',false);
 finishCatalog('');
 await wait(()=>document.querySelector('[data-task-server-switch]')?.dataset.loaded==='true');
 if(document.querySelector('[data-composer-server]').getClientRects().length)throw Error('single server visible');
 await htmx.ajax('GET','/unnamed',{target:'#main-content',swap:'innerHTML'});
 await checkPending('',true);
 document.body.style.setProperty('--bc','85%% 0 0');
 const unknown=document.querySelector('[data-composer-server]'),icon=unknown.querySelector('svg'),label=unknown.querySelector('.chat-custom-select-label');
 if(unknown.getAttribute('aria-busy')!=='true'||!getComputedStyle(unknown,'::after').backgroundImage.includes('gradient')||getComputedStyle(icon).visibility!=='hidden')throw Error('missing server shimmer: '+getComputedStyle(unknown,'::after').backgroundImage+' '+getComputedStyle(icon).visibility+' '+unknown.outerHTML);
 const height=unknown.offsetHeight;
 finishCatalog('<option value="0123456789abcdef">Cloud</option>');
 await wait(()=>!unknown.disabled);
 if(label.textContent!=='Cloud'||unknown.hasAttribute('aria-busy')||getComputedStyle(icon).visibility!=='visible'||height!==unknown.offsetHeight)throw Error('server label did not settle');
 document.body.dataset.testResult='pass';
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}},100);
</script>`, static.URL("vendor/idiomorph-ext.min.js"), initial.String())
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL, "picker after creation", 1200, 900, 10*time.Second)
}

func TestBrowserFunctional_TaskServerMoveOtherWindow(t *testing.T) {
	for _, mode := range []string{"event", "poll", "source-retired"} {
		t.Run(mode, func(t *testing.T) {
			chrome := testChromePath(t)
			const id = "494a8c18085c05111292205cc86e1aa1"
			const oldID = "r-713d761760b93621-" + id
			var content bytes.Buffer
			if err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/send", TargetID: "messages", TaskID: oldID, ProjectID: "r-713d761760b93621-project", AllowTaskServerMove: true}).Render(context.Background(), &content); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/task-checklist.js" {
					http.ServeFile(w, r, "../../assets/task-checklist.js")
					return
				}
				fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><script src="/task-checklist.js"></script><script>window.openVibelyWorkspacePrefix=JSON.stringify(['bob','studio'])+':';window.fetch=async()=>new Response('<select data-project-catalog-servers></select>');</script><div id="messages"></div>`+content.String())
				fmt.Fprintf(w, `<script>
(async()=>{try{
 const root=document.querySelector('[data-task-server-switch]'),input=root.closest('form').querySelector('ov-editor');
 input.value='unsent draft';let navigations=0;
 const clipboard=new DataTransfer();clipboard.setData('text/plain','x'.repeat(6000));
 input.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:clipboard}));
 delete window._ovPasteDrafts[root.closest('form').dataset.attachmentStateKey+'-pasted-text'];
 const pasteKey='openvibely-task-thread-attachments-'+root.dataset.taskId.replace(/^r-[a-f0-9]{16}-/,'')+'-pasted-text';
 window.openVibelyNavigate=url=>{
  if(url!='/tasks/%s?tab=chat')throw Error('wrong destination');
  if(window._taskThreadDrafts['task-thread-draft-%s']!=='unsent draft')throw Error('lost draft');
  const pastes=window._ovPasteDrafts[pasteKey];
  if(pastes?.length!==1||pastes[0].text!=='x'.repeat(6000))throw Error('lost pasted text');
  if(sessionStorage.getItem(pasteKey)||JSON.parse(sessionStorage.getItem(window.openVibelyWorkspacePrefix+pasteKey))[0].text!==pastes[0].text)throw Error('pasted text not persisted');
  navigations++;return Promise.resolve();
 };
 const mode=%q;
 const recovered=()=>document.body.dispatchEvent(new CustomEvent('htmx:afterRequest',{detail:{xhr:{getResponseHeader:key=>key==='X-Task-Location'?'/tasks/'+root.dataset.taskId.replace(/^r-[a-f0-9]{16}-/,'')+'?tab=chat':null}}}));
 window.htmx={ajax:(method,url,options)=>{
  if(method!=='GET'||url!='/tasks/'+root.dataset.taskId+'/detail-status'||options.swap!=='none')throw Error('unexpected recovery request');
  recovered();return Promise.resolve();
 }};
 const emit=()=>{
  if(mode==='source-retired'){window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{task_moved:true,task_id:root.dataset.taskId}}));return;}
  if(mode==='event')window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{task_moved:true,task_id:'%s'}}));
  else document.body.dispatchEvent(new CustomEvent('htmx:afterRequest',{detail:{xhr:{getResponseHeader:key=>key==='X-Task-Location'?'/tasks/%s?tab=chat':null}}}));
 };
 window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{task_moved:true,task_id:'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'}}));
 if(navigations)throw Error('unrelated task navigated');
 root._handoffInFlight=true;emit();if(navigations)throw Error('interrupted sending window');
 root._handoffInFlight=false;
 const retained=document.createElement('div');
 retained.id='settings-retained-workspace';retained.hidden=true;
 const composer=root.closest('form');composer.before(retained);retained.append(composer);
 emit();if(navigations||root._followingMove)throw Error('hidden task displaced Settings');
 retained.replaceWith(composer);
 const navigate=window.openVibelyNavigate,warnings=[];
 window.showToast=message=>warnings.push(message);
 window.openVibelyNavigate=()=>Promise.reject(new DOMException('superseded','AbortError'));
 emit();await Promise.resolve();
 if(warnings.length)throw Error('cancelled navigation warned');
 window.openVibelyNavigate=()=>Promise.reject(new Error('offline'));
 emit();await Promise.resolve();
 if(warnings.length!==1)throw Error('missing navigation failure warning');
 window.openVibelyNavigate=navigate;
 let pending=null;
 window.openVibelyNavigationSelectionURL=()=>pending;
 const settle=async()=>{
  pending=null;document.dispatchEvent(new Event('openvibely-navigation-selection'));
  await new Promise(resolve=>setTimeout(resolve,10));
 };
 // Reverse the order: the automatic move starts first, then a newer page aborts it.
 let generation=0;
 window.openVibelyNavigationGeneration=()=>generation;
 for(const leave of [true,false]){
  let abort;
  window.openVibelyNavigate=()=>new Promise((_,reject)=>{abort=reject;});
  emit();
  if(!abort)throw Error('previous move left composer locked');
  pending='/tasks/newer';generation++;
  abort(new DOMException('superseded','AbortError'));
  await Promise.resolve();
  window.openVibelyNavigate=navigate;
  if(root._followingMove)throw Error('aborted move left sparkle locked');
  const settled=settle();
  if(leave)composer.remove();
  await settled;
  if(navigations!==(leave?0:1))throw Error('wrong move count after interruption: '+navigations);
  if(leave)document.body.append(composer);
 }
 if(root._followingMove||warnings.length!==1)throw Error('move recovery left lock or warning');
 navigations=0;pending='/tasks/another';
 const list=document.querySelector('ov-task-checklist');
 window.ovTaskChecklist.receive(root.dataset.taskId,{revision:1,mutation:'initial',items:[{id:'login',title:'Login',content:'Fix login',file_group:'files',attachments:['login.png']}]});
 list.querySelector('.ov-list-toggle').click();
 if(!list.store.selected)throw Error('missing initial selection');
 // History can change just before the outgoing composer is removed.
 emit();const swapped=settle();composer.remove();await swapped;
 if(navigations)throw Error('move displaced a successful navigation');
 document.body.append(composer);
 const next={message:'Unrelated',parameters:{}};
 window.ovTaskChecklist.capture(composer,next);
 if(list.store.selected||next.checklist||next.parameters.checklist_group||next.message!=='Unrelated')throw Error('navigation retained a retired selection');
 pending='/tasks/another';emit();emit();
 if(navigations)throw Error('move interrupted pending navigation');
 pending='/tasks/newer';document.dispatchEvent(new Event('openvibely-navigation-selection'));
 if(navigations)throw Error('move interrupted newer navigation');
 await settle();
 if(navigations!==1)throw Error('expected one navigation, got '+navigations);
 document.body.dataset.testResult='pass';
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack;}})();
</script>`, id, id, mode, id, id)
			}))
			defer server.Close()
			runHeadlessChromeCDPFixture(t, chrome, server.URL, "other window move", 1200, 900, 10*time.Second)
		})
	}
}

func TestBrowserFunctional_TaskMoveOldLinkNavigation(t *testing.T) {
	for _, page := range []string{"board", "other-task"} {
		t.Run(page, func(t *testing.T) {
			chrome := testChromePath(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/static/vendor/htmx.min.js":
					static.ServeAsset(w, r)
				case "/tasks/old":
					w.Header().Set("HX-Reswap", "none")
					w.Header().Set("HX-Location", `{"path":"/tasks/current?tab=chat","target":"#main-content","swap":"innerHTML"}`)
				case "/tasks/current":
					fmt.Fprint(w, `<div id="current-task">Current conversation</div>`)
				default:
					fmt.Fprintf(w, `<!doctype html><body data-test-result="pending"><script src="/static/vendor/htmx.min.js"></script><main id="main-content"><div>%s</div><a id="old-link" href="/tasks/old" hx-get="/tasks/old" hx-target="#main-content" hx-push-url="true">Open task</a></main><script>
window.addEventListener('load',async()=>{try{
 document.getElementById('old-link').click();
 for(let i=0;i<150;i++){
  if(document.getElementById('current-task')&&location.pathname==='/tasks/current'){document.body.dataset.testResult='pass';return;}
  await new Promise(r=>setTimeout(r,20));
 }
 throw Error('old task link did not open current location');
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack;}});
</script>`, page)
				}
			}))
			defer server.Close()
			runHeadlessChromeCDPFixture(t, chrome, server.URL, "old task link", 1200, 900, 10*time.Second)
		})
	}
}

func TestBrowserFunctional_TaskMoveRedirectPreservesPasteDraft(t *testing.T) {
	for _, mode := range []string{"redirect", "event"} {
		t.Run(mode, func(t *testing.T) {
			chrome := testChromePath(t)
			const id = "494a8c18085c05111292205cc86e1aa1"
			const oldID = "r-713d761760b93621-" + id
			var source, destination bytes.Buffer
			for taskID, buffer := range map[string]*bytes.Buffer{oldID: &source, id: &destination} {
				if err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/send", TargetID: "messages", TaskID: taskID, ProjectID: "project", AllowTaskServerMove: true}).Render(context.Background(), buffer); err != nil {
					t.Fatal(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/task-checklist.js" {
					http.ServeFile(w, r, "../../assets/task-checklist.js")
					return
				}
				if static.ServeAsset(w, r) {
					return
				}
				switch r.URL.Path {
				case "/tasks/" + oldID:
					w.Header().Set("HX-Location", `{"path":"/tasks/`+id+`?tab=chat","target":"#main-content","swap":"innerHTML"}`)
					w.Header().Set("HX-Reswap", "none")
				case "/tasks/" + id:
					fmt.Fprint(w, destination.String())
				case "/send":
					t.Error("recovery submitted a message")
				default:
					fmt.Fprintf(w, `<!doctype html><body data-test-result="pending"><script src="/static/vendor/htmx.min.js"></script><script src="/task-checklist.js"></script><script>window.fetch=async()=>new Response('<select data-project-catalog-servers></select>');</script><div id="messages"></div><main id="main-content">%s<a id="old-link" href="/tasks/%s" hx-get="/tasks/%s" hx-target="#main-content">Open task</a></main><script>
window.addEventListener('load',async()=>{try{
 const source=document.querySelector('ov-task-checklist');
 const list={revision:1,mutation:'initial',items:[{id:'login',title:'Login',content:'Fix login',file_group:'files',attachments:['login.png']}]};
 window.ovTaskChecklist.receive(source.dataset.task,list);
 source.querySelector('.ov-list-toggle').click();
 if(!source.store.selected)throw Error('missing initial selection');
 const input=document.getElementById('message');input.value='typed draft';
 const clipboard=new DataTransfer();clipboard.setData('text/plain','long log '.repeat(700));
 input.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:clipboard}));
 const destinationID='%s';
 let editedWhileLoading=false;
 document.body.addEventListener('htmx:beforeSend',event=>{
  if(!event.detail.requestConfig.path.startsWith('/tasks/'+destinationID))return;
  input.value='typed draft plus edits during loading';input.dispatchEvent(new Event('input',{bubbles:true}));
  const extra=new DataTransfer();extra.setData('text/plain','second log '.repeat(700));
  input.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:extra}));
  editedWhileLoading=true;
 });
 window.openVibelyNavigate=url=>htmx.ajax('GET',url,{target:'#main-content',swap:'innerHTML'});
 if(%q==='event')window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{task_moved:true,task_id:destinationID}}));
 else document.getElementById('old-link').click();
 for(let i=0;i<150;i++){
  const root=document.querySelector('[data-task-server-switch]');
  if(root?.dataset.taskId==='%s'){
   if(!editedWhileLoading||window._taskThreadDrafts['task-thread-draft-%s']!=='typed draft plus edits during loading')throw Error('latest typed draft not copied');
   if(root.closest('form').querySelector('ov-editor').value!=='typed draft plus edits during loading')throw Error('latest typed draft not visible');
   const cards=root.closest('form').querySelector('[data-pasted-text-cards]');
   if(cards.hidden||cards.children.length!==2)throw Error('latest pasted cards not restored in destination composer');
   const pastes=window._ovPasteDrafts['openvibely-task-thread-attachments-%s-pasted-text'];
   if(pastes?.[0]?.text!=='long log '.repeat(700)||pastes?.[1]?.text!=='second log '.repeat(700))throw Error('pasted text changed');
   const returned=document.createElement('ov-task-checklist');returned.dataset.task=source.dataset.task;
   const form=root.closest('form');form.before(returned);window.ovTaskChecklist.receive(returned.dataset.task,list);
   const next={message:'Unrelated',parameters:{}};
   window.ovTaskChecklist.capture(form,next);
   if(returned.store.selected||next.checklist||next.parameters.checklist_group||next.message!=='Unrelated')throw Error('external move resurrected selection');
   document.body.dataset.testResult='pass';return;
  }
  await new Promise(r=>setTimeout(r,20));
 }
 throw Error('redirect did not finish');
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack;}});
</script>`, source.String(), oldID, oldID, id, mode, id, id, id)
				}
			}))
			defer server.Close()
			runHeadlessChromeCDPFixture(t, chrome, server.URL, "move redirect draft", 1200, 900, 10*time.Second)

		})
	}
}

func TestBrowserFunctional_TaskServerSwitchUserNavigationWins(t *testing.T) {
	chrome := testChromePath(t)
	const source = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const moved = "r-bbbbbbbbbbbbbbbb-" + source
	const other = "cccccccccccccccccccccccccccccccc"
	var switcher bytes.Buffer
	if err := TaskServerSwitch(source, "local-project").Render(context.Background(), &switcher); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"control", "delayedMove", "delayedSend", "failedSelection", "deniedSelection", "failedSettings"} {
		t.Run(mode, func(t *testing.T) {
			delayedSend := mode == "delayedSend"
			otherPath := "/tasks/" + other
			if mode == "failedSettings" {
				otherPath = "/servers"
			}
			wantRequests := int32(1)
			if delayedSend {
				wantRequests = 0
			}
			var requests atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/static/vendor/htmx.min.js", "/static/thread-navigation.js", "/static/page-navigation.js":
					static.ServeAsset(w, r)
				case "/ui/project-catalog":
					fmt.Fprint(w, `<select data-project-catalog-servers><option value="cloud">Cloud</option></select>`)
				case "/send":
					w.Header().Set("X-Task-Handoff-URL", "/tasks/"+moved+"?tab=chat")
					w.Header().Set("X-Task-Handoff-Accepted", "true")
				case "/tasks/" + moved:
					if requests.Add(1) == 1 && !delayedSend {
						close(started)
						select {
						case <-r.Context().Done():
							return
						case <-time.After(5 * time.Second):
						}
					}
					fmt.Fprint(w, `<div id="moved">Task A</div>`)
				case "/started":
					select {
					case <-started:
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
					}
				case otherPath:
					select {
					case <-release:
					case <-r.Context().Done():
						return
					case <-time.After(5 * time.Second):
					}
					if mode == "deniedSelection" {
						w.Header().Set("HX-Reswap", "none")
						http.Error(w, "denied", http.StatusForbidden)
						return
					}
					if mode == "failedSelection" || mode == "failedSettings" {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					fmt.Fprint(w, `<div id="chosen">Task B</div>`)
				case "/release":
					close(release)
				case "/tasks/" + source:
					fmt.Fprintf(w, `<!doctype html><body data-test-result="pending">
<script src="/static/vendor/htmx.min.js"></script><script src="/static/thread-navigation.js"></script>
<script src="/static/page-navigation.js"></script>
<a id="other" hx-get="%s" hx-target="#main-content" hx-push-url="true">Task B</a>
<main id="main-content"><form hx-post="/send" hx-swap="none">
<textarea name="message">Example</textarea><div><button type="button" data-composer-server><span class="chat-custom-select-label"></span></button><ul class="chat-custom-select-options"></ul></div>%s</form></main>
<script>
window.addEventListener('load',async()=>{try{
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,20))}throw Error('timeout')};
 const root=document.querySelector('[data-task-server-switch]'),warnings=[],aborts=[];
 await wait(()=>root.dataset.loaded==='true');
 document.querySelector('[data-composer-server]').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'cloud'}}));
 document.addEventListener('htmx:sendAbort',e=>aborts.push(e.detail.requestConfig.path));
 const delayedSend=%t;
 const form=root.closest('form');
 let acknowledged=false;
 form.addEventListener('htmx:afterRequest',e=>{acknowledged=e.detail.xhr.getResponseHeader('X-Task-Handoff-Accepted')==='true'});
 form.requestSubmit();
 // Click synchronously to get ahead of the asynchronous Send response.
 if(!delayedSend)await fetch('/started');
 window.showToast=message=>warnings.push(message);
 document.getElementById('other').click();
 if(delayedSend){
  await wait(()=>acknowledged);
  if(sessionStorage.getItem('ov.task-handoff.'+root.dataset.taskId))throw Error('accepted handoff still pending');
 }else{
  await new Promise(resolve=>setTimeout(resolve,0)); // Let the canceled navigation's catch run.
  if(aborts.length!==1||aborts[0]!=='/tasks/%s?tab=chat'||!root.isConnected)throw Error('expected Task A to be canceled while its panel was visible');
 }
 const emit=()=>window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_moved:true,task_id:'%s'}}));
 if(%t)emit();
 await fetch('/release');
 await wait(()=>document.querySelector('#chosen,#moved,[data-page-load-error]'));
 if(%t){
  emit();
  if(root.isConnected||!document.querySelector('[data-page-load-error]')||!!document.querySelector('[data-page-load-error] button')!==%t||location.pathname!==document.getElementById('other').getAttribute('hx-get'))throw Error('failed Task B did not replace the outgoing panel');
 }else if(!document.getElementById('chosen'))throw Error('Task A displaced Task B');
 if(aborts.length!==(delayedSend?0:1))throw Error('unexpected canceled requests: '+aborts.join(', '));
 if(warnings.length)throw Error('false warning: '+warnings.join(', '));
 document.body.dataset.testResult='pass';
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}});
</script>`, otherPath, static.InlineChatScript("task-mentions.js")+switcher.String(), delayedSend, moved, moved, mode != "control", mode == "failedSelection" || mode == "deniedSelection" || mode == "failedSettings", mode == "failedSelection" || mode == "failedSettings")
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			defer func() {
				if n := requests.Load(); n != wantRequests {
					t.Errorf("expected %d requests for moved Task A, got %d", wantRequests, n)
				}
			}()
			runHeadlessChromeCDPFixture(t, chrome, server.URL+"/tasks/"+source, "handoff interrupted by user navigation", 1200, 900, 10*time.Second)
		})
	}
}

func TestBrowserFunctional_TaskServerSwitchRedirectRetry(t *testing.T) {
	chrome := testChromePath(t)
	const source = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const moved = "r-bbbbbbbbbbbbbbbb-" + source
	const final = "r-cccccccccccccccc-" + source
	var switcher bytes.Buffer
	if err := TaskServerSwitch(source, "local-project").Render(context.Background(), &switcher); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/static/vendor/htmx.min.js", "/static/thread-navigation.js", "/static/page-navigation.js":
			static.ServeAsset(w, r)
		case "/tasks/" + moved:
			w.Header().Set("HX-Reswap", "none")
			w.Header().Set("HX-Location", `{"path":"/tasks/`+final+`?tab=chat","target":"#main-content","swap":"innerHTML"}`)
		case "/tasks/" + final:
			if attempts.Add(1) == 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `<div id="loaded">Final conversation</div>`)
		case "/tasks/" + source:
			fmt.Fprintf(w, `<!doctype html><body data-test-result="pending">
<script src="/static/vendor/htmx.min.js"></script><script src="/static/thread-navigation.js"></script>
<script src="/static/page-navigation.js"></script><main id="main-content">%s</main><script>
window.addEventListener('load',async()=>{try{
 const root=document.querySelector('[data-task-server-switch]'),warnings=[];
 window.showToast=message=>warnings.push(message);
 const emit=()=>window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{task_moved:true,task_id:'%s'}}));
 const wait=async fn=>{for(let i=0;i<150;i++){if(fn())return;await new Promise(r=>setTimeout(r,20))}throw Error('navigation timed out')};
 let failed=false;
 document.addEventListener('htmx:afterRequest',e=>{if(e.detail.xhr.status===503)failed=true});
 emit();await wait(()=>failed);
 if(!root.isConnected||root._followingMove||warnings.length!==1)throw Error('failed redirect must warn once and allow retry');
 emit();await wait(()=>document.getElementById('loaded'));
 if(warnings.length!==1||location.pathname!=='/tasks/%s')throw Error('retry failed to open final task');
 document.body.dataset.testResult='pass';
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}});
</script>`, static.InlineChatScript("task-mentions.js")+switcher.String(), moved, final)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL+"/tasks/"+source, "redirect retry", 1200, 900, 10*time.Second)
	if n := attempts.Load(); n != 2 {
		t.Errorf("expected two final destination attempts, got %d", n)
	}
}

func TestBrowserFunctional_TaskServerPickerSplitPanes(t *testing.T) {
	chrome := testChromePath(t)
	forms := map[string]string{}
	for _, id := range []string{"left", "right", "restored"} {
		var content bytes.Buffer
		config := ChatInputFormConfig{
			FormID: "task-thread-form--" + id, InputID: "task-message-input--" + id,
			PostEndpoint: "/send", TargetID: "messages--" + id, TaskID: id,
			ProjectID: "local-project", AllowTaskServerMove: true, ShowModelSelector: true,
		}
		ctx := context.Background()
		if id == "restored" {
			ctx = WithTaskServerPreference(ctx, "cloud", "Cloud")
		}
		if err := ChatInputForm(config).Render(ctx, &content); err != nil {
			t.Fatal(err)
		}
		forms["/"+id] = content.String()
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if form, ok := forms[r.URL.Path]; ok {
			fmt.Fprint(w, form)
			return
		}
		fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><script src="/static/vendor/htmx.min.js"></script>
<script>
document.documentElement.dataset.preferenceUserId='tester';
const saves=[], errors=[];let requests=0, httpCatalogs=0, socket,failSave=false;window.showToast=(message,status)=>{if(status==='failed')errors.push(message)};
window.WebSocket=class {
 static OPEN=1;readyState=1;
 constructor(){socket=this;setTimeout(()=>this.frame('ready',{server_catalog:'1',ui_commands:'1'}),0)}
 send(payload){const cmd=JSON.parse(payload);if(cmd.mode==='server_preference'){
  saves.push(cmd.fields);this.onmessage({data:JSON.stringify({event:'ui_result',id:cmd.id,data:{status:failSave?500:204}})});
 }else if(cmd.mode==='server_preferences'){
  this.onmessage({data:JSON.stringify({event:'ui_result',id:cmd.id,data:{status:200,value:{right:'cloud'}}})});
 }else if(cmd.op==='server_catalog'){requests++;this.id=cmd.id}}
 frame(event,data){this.onmessage({data:JSON.stringify({event,id:this.id,data:{user:'tester',...data}})})}
};
</script><script src="/static/retry.js"></script><script src="/static/live-transport.js"></script>
<div data-remote-server-group></div><section id="left" data-task-pane></section><section id="right" data-task-pane></section><section id="restored" data-task-pane></section><script>
const catalogs=new Map();
window.watchTaskCatalog=async({server},pane)=>{
 catalogs.set(pane,server);
 return {user:'tester',server,options:'{}',selected:'default',html:'<li data-value="auto">Auto</li><li data-value="default">Default</li>'};
};
window.fetch=async url=>{
 if(url==='/ui/project-catalog')httpCatalogs++;
 return new Response('{}');
};
window.addEventListener('load',async()=>{try{
 const wait=async fn=>{for(let i=0;i<100;i++){if(fn())return;await new Promise(r=>setTimeout(r,20))}throw Error('timeout '+fn)};
 const cloud={id:'cloud',name:'Cloud'};
 const push=(...servers)=>socket.frame('server_catalog',{servers});
 const mount=async (id,online=true)=>{
  await htmx.ajax('GET','/'+id,{target:'#'+id,swap:'innerHTML'});
  const form=document.querySelector('#'+id+' form');
  if(id==='left'){
   await wait(()=>socket?.id);
   const btn=form.querySelector('[data-composer-server]');
   window._openChatCustomSelectPanel(btn);
   const panel=document.getElementById(form.id+'-destination-picker');
   if(!btn.disabled||btn.querySelector('.chat-custom-select-label').textContent!=='Local'||form._destinationPicker?.isOpen()||panel.querySelector('.loading-spinner'))throw Error('server menu available before first catalog');
   socket.frame('server_catalog',{error:true});
   btn.click();
   const retry=panel.querySelector('[data-options] button:not([data-value])');
   if(!retry)throw Error('missing retry');
   retry.click();
   if(requests!==2)throw Error('retry did not resubscribe');
   socket.frame('server_catalog',{user:'other',servers:[]});
   if(!btn.disabled||form._destinationPicker.isOpen())throw Error('retry opened without a valid catalog');
   push(cloud);
   btn.click();
   if(!form._destinationPicker.isOpen()||!panel.querySelector('[data-value=cloud]')||panel.querySelector('.loading-spinner'))throw Error('open menu stale');
   const search=panel.querySelector('input');search.value='cloud';search.dispatchEvent(new Event('input'));
   const focusedServer=panel.querySelector('[data-value=cloud]');focusedServer.focus();
   push(cloud,{id:'other',name:'Other'});
   if(!panel.querySelector('[data-value=other]').hidden||search.value!=='cloud')throw Error('search reset');
   if(focusedServer.isConnected||document.activeElement!==panel.querySelector('[data-value=cloud]'))throw Error('server refresh lost keyboard focus');
   search.value='other';search.dispatchEvent(new Event('input'));
   panel.querySelector('[data-value=other]').focus();
   push(cloud);
   if(panel.querySelector('[data-value=other]'))throw Error('offline server still listed');
   if(document.activeElement!==search||search.value!=='other')throw Error('missing server did not return focus to search');
   form._destinationPicker.close();
  }
  if(id==='right'){
   const btn=form.querySelector('[data-composer-server]');
   btn.click();
   if(btn.disabled||!form._destinationPicker?.isOpen()||!document.getElementById(form.id+'-destination-picker').querySelector('[data-value=cloud]'))throw Error('cached servers not ready');
   form._destinationPicker.close();
  }
  await wait(()=>form.querySelector('[data-task-server-switch]').dataset.loaded==='true');
  if(!!form.querySelector('[data-task-server-picker] [data-value="cloud"]')!==online)throw Error('wrong options in '+id);
  return form;
 };
 const choose=async(form,value)=>{
  const pane=form.closest('[data-task-pane]');
  catalogs.delete(pane);
  form.querySelector('[data-composer-server]').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value}}));
  await wait(()=>form.dataset.destinationModelsPending==='false');
  if(catalogs.get(pane)!==value)throw Error('wrong model catalog for '+pane.id);
 };
 const server=form=>new FormData(form).get('server_id');
 const left=await mount('left'),right=await mount('right');
 // Cloud disconnects while the restored task is waiting for its first model list.
 const watch=window.watchTaskCatalog;
 let rejectModels;
 window.watchTaskCatalog=(request,pane)=>pane?.id==='restored'?new Promise((_,reject)=>{rejectModels=reject}):watch(request,pane);
 const interrupted=await mount('restored');
 await wait(()=>rejectModels);
 window.watchTaskCatalog=watch;
 push();
 rejectModels(Error('Server disconnected'));
 const model=interrupted.querySelector('.chat-model-select');
 await wait(()=>model.querySelector('.chat-custom-select-label').textContent==='Server offline');
 push(cloud);
 await wait(()=>interrupted.dataset.destinationModelsPending==='false');
 const sendAttempt=new CustomEvent('htmx:beforeRequest',{cancelable:true,detail:{elt:interrupted,xhr:{}}});
 if(model.disabled||server(interrupted)!=='cloud'||!interrupted.dispatchEvent(sendAttempt))throw Error('destination did not recover after interrupted model load');
 await choose(right,'cloud');
 if(server(left)!=='local'||server(right)!=='cloud')throw Error('right selection leaked');
 right.parentElement.hidden=true;
 await choose(left,'cloud');
 right.parentElement.hidden=false;
 await choose(right,'local');
 if(server(left)!=='cloud'||server(right)!=='local')throw Error('selection lost after showing pane');
 await wait(()=>saves.length>=2);
 if(saves.map(s=>s.task_id[0]+':'+s.destination[0]).join()!=='left:cloud,right:local')throw Error('incorrect preference writes '+JSON.stringify(saves));
 socket.frame('server_preferences_changed',{});
 await wait(()=>server(right)==='cloud'&&right.dataset.destinationModelsPending==='false');
 const restored=await mount('restored');
 await wait(()=>restored.dataset.destinationModelsPending==='false');
 if(server(restored)!=='cloud'||catalogs.get(restored.closest('[data-task-pane]'))!=='cloud'||restored.querySelector('[data-composer-server] .chat-custom-select-label').textContent!=='Cloud'||saves.length!==2)throw Error('incorrect restored destination');
 const replacement=await mount('right');
 await choose(replacement,'cloud');
 if(server(replacement)!=='cloud'||server(left)!=='cloud')throw Error('replacement picker not bound');
 if(requests!==2||httpCatalogs)throw Error('duplicate catalog requests');
 const old=socket;old.onclose({code:1006});
 await wait(()=>socket!==old&&socket.id);
 if(requests!==3)throw Error('reconnect subscriptions');
 push({id:'cloud',name:'Studio'});
 for(const form of [left,replacement]){
  if(server(form)!=='cloud'||form.querySelector('[data-composer-server] .chat-custom-select-label').textContent!=='Studio')throw Error('destination lost on reconnect');
 }
 push();
 const attempt=new CustomEvent('htmx:beforeRequest',{cancelable:true,detail:{elt:left}});
 if(left.dispatchEvent(attempt)||server(left)!=='cloud')throw Error('offline choice was submitted or redirected');
 const button=left.querySelector('[data-composer-server]');
 if(button.parentElement.hidden)throw Error('cannot switch back to Local');
 window._openChatCustomSelectPanel(button);
 const panel=document.getElementById(left.id+'-destination-picker');
 if(panel.querySelector('[data-value=cloud]'))throw Error('disconnected choice in menu');
 panel.querySelector('[data-value=local]').click();
 if(server(left)!=='local'||!button.parentElement.hidden)throw Error('local selection did not hide single server picker');
 push(cloud);
 window._openChatCustomSelectPanel(button);
 push();
 if(left._destinationPicker.isOpen()||!left.querySelector('[data-task-server-picker]').hidden)throw Error('single server still visible');
 const offline=await mount('restored',false);
 if(server(offline)!=='cloud'||offline.querySelector('.chat-model-select .chat-custom-select-label').textContent!=='Server offline'||offline.dispatchEvent(new CustomEvent('htmx:beforeRequest',{cancelable:true,detail:{elt:offline}})))throw Error('offline destination lost on reopen');
 push(cloud);
 await wait(()=>offline.dataset.destinationModelsPending==='false');
 if(server(offline)!=='cloud'||offline.querySelector('.chat-model-select').disabled)throw Error('pending destination did not recover');
 await window.flushTaskServer('left');
 failSave=true;
 await choose(replacement,'local');
 document.dispatchEvent(new CustomEvent('htmx:beforeRequest',{detail:{target:{id:'main-content'}}}));
 await Promise.resolve();await Promise.resolve();
 if(saves.at(-1).task_id[0]!=='right'||saves.at(-1).destination[0]!=='local')throw Error('navigation did not flush server preference');
 await wait(()=>errors.length===1);
 socket.frame('server_preferences_changed',{});
 if(server(replacement)!=='local'||window.pendingTaskServer('right')!=='local')throw Error('failed preference lost');
 failSave=false;
 await choose(replacement,'cloud');
 await window.flushTaskServer('right');
 if(window.pendingTaskServer('right')||saves.at(-1).destination[0]!=='cloud'||errors.length!==1)throw Error('server preference recovery failed');
 // The response still contains Cloud while the user's return to Local is unsaved.
 const send=socket.send.bind(socket);
 let release;
 socket.send=payload=>{
  if(JSON.parse(payload).mode==='server_preference')release=()=>send(payload);
  else send(payload);
 };
 await choose(offline,'local');
 const saving=window.flushTaskServer('restored');
 await wait(()=>release);
 async function checkLocal(){
  const form=await mount('restored');
  const picker=form.querySelector('.chat-model-select');
  if(server(form)!=='local'||picker.disabled||picker.hasAttribute('data-picker-skeleton')||picker.hasAttribute('aria-busy')||form.dataset.destinationModelsPending==='true')throw Error('local model picker stuck after reopening');
 }
 await checkLocal();
 failSave=true;
 release();await saving;
 await wait(()=>errors.length===2);
 await checkLocal();
 document.body.dataset.testResult='pass';
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}});
</script>`)
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL, "split server pickers", 1400, 900, 12*time.Second)
}
