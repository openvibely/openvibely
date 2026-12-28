package components

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_ModelRefreshLoadsEffectivePreferences(t *testing.T) {
	chrome := testChromePath(t)
	for _, scope := range []string{"chat-provider-update", "task-provider-update", "chat", "task", "page-side-chat", "chat-fallback", "task-fallback", "chat-pending-fallback", "task-pending-fallback", "chat-late-pending-fallback", "task-late-pending-fallback"} {
		t.Run(scope, func(t *testing.T) {
			agents := []models.LLMConfig{
				{ID: "a", Name: "Personal", ProviderConnectionID: "personal", ProviderConnectionName: "Personal", DiscoveryVisible: true, Provider: models.ProviderOpenAI, Model: "gpt-6.1-sol", ReasoningEffort: "medium"},
				{ID: "b", Name: "Work", ProviderConnectionID: "work", ProviderConnectionName: "Work", DiscoveryVisible: true, Provider: models.ProviderOpenAI, Model: "gpt-6.1-sol", ReasoningEffort: "medium"},
			}
			config := ChatInputFormConfig{FormID: "refresh-form", InputID: "message-input", TargetID: "messages", PostEndpoint: "/send", ProjectID: "project", Agents: agents, DefaultAgentID: "a", SelectedAgentID: "a", ShowModelSelector: true}
			if strings.HasPrefix(scope, "task") {
				config.TaskID = "task"
			}
			var content bytes.Buffer
			ctx := context.Background()
			component := ChatInputForm(config)
			if scope == "page-side-chat" {
				ctx = WithThreadSurface(ctx, ThreadSurface{BaseURL: "/pages/example/chat", ProjectID: "project"})
				component = PageSideChat(PageChatView{ChatTask: &models.Task{ID: "page-chat", ProjectID: "project", AgentID: &agents[0].ID}, Agents: agents})
			}
			if err := component.Render(ctx, &content); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/catalog/expired" {
					http.Redirect(w, r, "/login", http.StatusFound)
					return
				}
				if r.URL.Path == "/login" || r.URL.Path == "/catalog/invalid" {
					fmt.Fprint(w, `<html><body><form action="/login">Sign in</form></body></html>`)
					return
				}
				if strings.HasPrefix(r.URL.Path, "/catalog/") {
					configs, defaultID := agents, strings.TrimPrefix(r.URL.Path, "/catalog/")
					if defaultID == "removed" {
						configs, defaultID = agents[1:], "b"
					}
					if err := ComposerModelOptions(configs, defaultID).Render(r.Context(), w); err != nil {
						t.Error(err)
					}
					return
				}
				fmt.Fprint(w, `<!doctype html><html><body data-test-result="pending"><script>
localStorage.clear();window.htmx={process(){}};
window.WebSocket=class {constructor(){window.testSocket=this;} frame(event,data){this.onmessage({data:JSON.stringify({event,data})});}};
</script><script src="/static/retry.js"></script><script src="/static/live-transport.js"></script><script>
let catalogRequests=0;
const originalFetch=window.fetch.bind(window);
let catalogDefault='a',catalogGate=null,failCatalog=false,gate=null,failNext=false,reads=0,writes=0;
const saved={a:{reasoning_effort:'high',service_tier:'default'},b:{reasoning_effort:'low',service_tier:'priority'}};
window.fetch=async(url,opts)=>{
 const path=new URL(url,location.href);
 if(path.pathname==='/ui/model-favorites')return new Response('{}');
 if(path.pathname==='/conversation/model-options'){
  catalogRequests++;
  const snapshot=catalogDefault;
  if(catalogGate)await catalogGate;
  if(failCatalog)return new Response('unavailable',{status:503,headers:failCatalog==='temporary'?{}:{'Retry-After':'121'}});
  return originalFetch('/catalog/'+snapshot,opts);
 }
 if(path.pathname==='/conversation/model-settings'){
  if(opts?.method==='POST'){writes++;return new Response(null,{status:204});}
  reads++;
  const selected=path.searchParams.get('agent_id')||'a';
  const effective=selected==='default'?(catalogDefault==='removed'?'b':catalogDefault):selected;
  const data={agent_id:selected,...saved[effective]};
  if(failNext){failNext=false;return new Response('unavailable',{status:503,headers:{'Retry-After':'121'}});}
  if(gate)await gate;
  return new Response(JSON.stringify(data));
 }
 throw Error('Unexpected request '+url);
};
</script>`+content.String()+`<div id="messages"></div><script>
(async()=>{try{
 const assert=(v,m)=>{if(!v)throw Error(m)},wait=()=>new Promise(r=>setTimeout(r,20));
 const until=async(test,label)=>{for(let i=0;i<150;i++){if(test())return;await wait();}throw Error('Timed out: '+label);};
 const form=document.querySelector('form.chat-input-container'),picker=form.querySelector('.chat-model-select'),message=form.querySelector('[name=message]');
 const effort=form.querySelector('[name=reasoning_effort]'),tier=form.querySelector('[name=service_tier]');
 const select=async(value)=>{window._setChatCustomSelectValue(picker,value);picker.dispatchEvent(new CustomEvent('chat-select-change',{detail:{value},bubbles:true}));await picker._ovModelState.ready;};
 const refresh=()=>document.dispatchEvent(new CustomEvent(`+fmt.Sprintf("%q", modelRefreshEvent(scope))+`));
 await picker._ovModelState.ready;
 // Settings can return before an earlier catalog request delivers its answer.
 await select('a');
 if (`+fmt.Sprint(scope == "chat-provider-update" || scope == "task-provider-update")+`) {
  await until(()=>window.testSocket?.onmessage,'live socket');
  testSocket.frame('ready',{});
  const initialRequests=catalogRequests;
  message.value='Unsaved draft';
  window.ovModelPicker.open(picker);
  const panel=document.getElementById('conversation-model-picker'),search=panel.querySelector('input');
  search.value='Work';search.dispatchEvent(new Event('input'));
  const send=form.querySelector('[id$="-primary-action"] button[type="submit"]');
  const disabled=send.disabled,priorWrites=writes;
  let unblock;catalogGate=new Promise(resolve=>unblock=resolve);
  catalogDefault='b';
  assert(catalogRequests===initialRequests,'picker open fetched the catalog');
  testSocket.frame('provider_models_updated','one');
  testSocket.frame('provider_models_updated','two');
  await until(()=>catalogRequests>initialRequests,'catalog request');
  assert(!picker.disabled&&!panel.hidden&&send.disabled===disabled,'background fetch interrupted composer');
  catalogGate=null;unblock();
  await until(()=>picker.parentElement.querySelector('li[data-value="default"]').dataset.pickerEffectiveId==='b','silent catalog update');
  assert(!panel.hidden&&search.value==='Work','lost open picker or search');
  assert(message.value==='Unsaved draft'&&picker.dataset.currentValue==='a'&&effort.value==='high'&&writes===priorWrites,'changed draft or saved preferences');
  const disconnected=testSocket;disconnected.onclose();
  await until(()=>testSocket!==disconnected,'reconnected socket');
  testSocket.frame('ready',{provider_catalog_revision:'two'});
  await new Promise(resolve=>setTimeout(resolve,180));
  assert(catalogRequests===initialRequests+1,'duplicate catalog refresh');
  const reconnect=testSocket;reconnect.onclose();
  await until(()=>testSocket!==reconnect,'second reconnect');
  catalogDefault='a';
  testSocket.frame('ready',{provider_catalog_revision:'three'});
  await until(()=>picker.parentElement.querySelector('li[data-value="default"]').dataset.pickerEffectiveId==='a','missed catalog change');
  const effective=()=>picker.parentElement.querySelector('li[data-value="default"]').dataset.pickerEffectiveId;
  // Reconnect with the same revision while the previous request is still pending.
  const beforeReplay=catalogRequests;
  catalogGate=new Promise(resolve=>unblock=resolve);
  testSocket.frame('provider_models_updated','in-flight');
  await until(()=>catalogRequests===beforeReplay+1,'pending catalog request');
  const oldSignal=picker._ovCatalogController.signal;
  catalogGate=null;catalogDefault='b';
  const interrupted=testSocket;interrupted.onclose();
  await until(()=>testSocket!==interrupted,'reconnect during refresh');
  testSocket.frame('ready',{provider_catalog_revision:'in-flight'});
  await until(()=>oldSignal.aborted&&effective()==='b','replace pending request on same revision');
  unblock();
  await new Promise(resolve=>setTimeout(resolve,100));
  assert(catalogRequests===beforeReplay+2&&effective()==='b','stale request displaced replacement');
  catalogDefault='a';
  // Stall one catalog request even after abort, as a desktop bridge can do.
  const http=window.openVibelyHTTP, normalFetch=window.fetch;
  let stalledSignal,expireStall;
  window.openVibelyHTTP=(url,opts)=>{
   // Capture only the first attempt's deadline. A short timeout on the whole
   // operation also aborts healthy recovery requests when Chrome is under load.
   const schedule=window.setTimeout;
   window.setTimeout=(callback,delay,...args)=>{expireStall=()=>callback(...args);return 0;};
   try{return http(url,opts);}finally{window.setTimeout=schedule;}
  };
  window.fetch=(url,opts)=>{
   if(!stalledSignal&&String(url).startsWith('/conversation/model-options')){
    stalledSignal=opts.signal;
    return new Promise(()=>{});
   }
   return normalFetch(url,opts);
  };
  testSocket.frame('provider_models_updated','stall');
  await until(()=>stalledSignal&&expireStall,'start stalled request');
  window.openVibelyHTTP=http;expireStall();
  assert(stalledSignal.aborted,'cancel stalled request');
  await until(()=>picker._ovCatalogUpdate.applied,'recover stalled request');
  window.openVibelyHTTP=http;window.fetch=normalFetch;
  const beforeFailure=catalogRequests;
  failCatalog='temporary';catalogDefault='b';
  testSocket.frame('provider_models_updated','four');
  await until(()=>catalogRequests===beforeFailure+1,'first failed refresh');
  assert(effective()==='a'&&!picker.disabled&&!panel.hidden&&send.disabled===disabled,'failure disrupted cached models');
  failCatalog=false;
  await until(()=>effective()==='b','automatic retry');
  assert(catalogRequests===beforeFailure+2,'expected one retry');
  const beforeOutage=catalogRequests;
  failCatalog=true;catalogDefault='a';
  testSocket.frame('provider_models_updated','five');
  await until(()=>picker._ovCatalogUpdate.revision==='five'&&!picker._ovCatalogUpdate.running,'server requested a wait beyond deadline');
  assert(catalogRequests===beforeOutage+1&&effective()==='b','ignored Retry-After during outage');
  failCatalog=false;
  const offline=testSocket;offline.onclose();
  await until(()=>testSocket!==offline,'outage reconnect');
  testSocket.frame('ready',{provider_catalog_revision:'five'});
  await until(()=>effective()==='a','recover same revision on reconnect');
  assert(catalogRequests===beforeOutage+2,'duplicate reconnect request');
  picker.disabled=true;catalogDefault='b';
  testSocket.frame('provider_models_updated','six');
  await new Promise(resolve=>setTimeout(resolve,180));
  assert(catalogRequests===beforeOutage+2,'fetched while disabled');
  picker.disabled=false;
  await until(()=>effective()==='b','queued refresh after enable');
  assert(message.value==='Unsaved draft'&&search.value==='Work'&&effort.value==='high'&&writes===priorWrites,'retry changed draft or preferences');
  const cached=picker.parentElement.querySelector('.chat-custom-select-options');
  for(const invalid of ['expired','invalid']){
   const cachedHTML=cached.innerHTML;
   const beforeInvalid=catalogRequests;
   catalogDefault=invalid;
   testSocket.frame('provider_models_updated',invalid);
   await until(()=>catalogRequests===beforeInvalid+1,'request for '+invalid);
   await new Promise(resolve=>setTimeout(resolve,150));
   assert(cached.innerHTML===cachedHTML&&!picker._ovCatalogUpdate.applied,'accepted login HTML for '+invalid);
   assert(!picker.disabled&&!panel.hidden&&send.disabled===disabled&&picker.dataset.currentValue==='a','invalid response disrupted composer');
   catalogDefault='a';
   await until(()=>picker._ovCatalogUpdate.applied,'valid catalog after '+invalid);
   assert(effective()==='a'&&message.value==='Unsaved draft'&&effort.value==='high','recovery lost draft or selection');
  }
  window.ovModelPicker.close(false);
 }
 let releaseFirst;catalogGate=new Promise(resolve=>releaseFirst=resolve);refresh();
 const first=picker._ovModelState.catalogReady;
 catalogGate=null;catalogDefault='removed';refresh();
 const latest=picker._ovModelState.catalogReady;
 assert(first!==latest,'Settings reused the previous request');
 await latest;releaseFirst();await first;
 const submitButton=form.querySelector('[id$="-primary-action"] button[type="submit"]');
 assert(submitButton.disabled,'removed model enabled Send');
 assert(!picker.parentElement.querySelector('li[data-value="a"]'),'older response restored a removed model');
 assert(picker.dataset.currentValue==='a','missing model was silently replaced');
 await select('b');
 assert(!submitButton.disabled,'choosing an available model did not unlock Send');
 if(`+fmt.Sprint(scope == "page-side-chat")+`){document.body.dataset.testResult='pass';return;}
 catalogDefault='a';refresh();await picker._ovModelState.catalogReady;
 await select('default');writes=0;
 message.value='Keep this draft';
 const before=reads;refresh();
 await until(()=>!picker._ovModelsStale,'unchanged catalog');
 assert(reads===before,'unchanged effective model should preserve loaded preferences');
 assert(effort.value==='high'&&tier.value==='default','unchanged preferences preserved');

 // Change Default in Settings, then hold the new model's saved preferences.
 const captureWhileLoading=`+fmt.Sprint(strings.Contains(scope, "pending"))+`;
 const fallbackAfterLoad=`+fmt.Sprint(strings.Contains(scope, "late"))+`;
 let fallbackPayload;
 if(`+fmt.Sprint(strings.HasSuffix(scope, "-fallback"))+`){
  fallbackPayload=form._captureChatSubmission(null,'normal');
  fallbackPayload.fallbackFromSteer=true;
  fallbackPayload.message='Original steering message';
  fallbackPayload.attachmentSessionID='original-attachments';
 }
 let releaseCatalog;catalogGate=new Promise(resolve=>releaseCatalog=resolve);
 let release;gate=new Promise(resolve=>release=resolve);catalogDefault='b';refresh();
 const sent=[];
 assert(picker.disabled,'picker must be disabled while catalog loads');
 assert(form.querySelector('[id$="-primary-action"] button[type="submit"]').disabled,'Send must be disabled while catalog loads');
 assert(picker.querySelector('.chat-custom-select-label').textContent===(form.dataset.conversationTaskId?'Default':''),'loading label');
 assert(picker.hasAttribute('data-picker-skeleton')===!form.dataset.conversationTaskId,'unknown model shimmer');
 window.ovModelPicker.open(picker);
 assert(document.getElementById('conversation-model-picker').hidden,'disabled picker cannot reopen');
 form.addEventListener('submit',event=>{event.preventDefault();sent.push(Object.fromEntries(new FormData(form)));});
 if(!captureWhileLoading){
  if(fallbackPayload)form._chatNextSubmissionPayload=fallbackPayload;
  form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
 }
 await wait();assert(sent.length===0,'Send waits while catalog response is pending');
 assert(message.value==='Keep this draft','waiting for catalog preserves draft');
 catalogGate=null;releaseCatalog();
 await until(()=>reads>before,'new effective model preferences requested');
 assert(picker._ovModelState.loading,'new preferences marked loading');
 if(captureWhileLoading){
  fallbackPayload=form._captureChatSubmission(null,'normal');
  fallbackPayload.fallbackFromSteer=true;
  fallbackPayload.message='Original steering message';
  fallbackPayload.attachmentSessionID='original-attachments';
  if(!fallbackAfterLoad){
   form._chatNextSubmissionPayload=fallbackPayload;
   form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
  }
 }

 assert(picker.dataset.currentValue==='default'&&message.value==='Keep this draft','selection and draft preserved');
 await wait();assert(sent.length===0,'Send continues waiting for refreshed preferences');
 gate=null;release();await picker._ovModelState.ready;
 if(fallbackAfterLoad){
  await picker._ovModelState.catalogReady;
  form._chatNextSubmissionPayload=fallbackPayload;
  form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
 }

 await until(()=>sent.length===1,'waiting Send resumes');
 assert(sent[0].agent_id==='default'&&sent[0].reasoning_effort==='low'&&sent[0].service_tier==='priority','Send uses saved effort and speed for the new effective model');
 assert(effort.value==='low'&&tier.value==='priority','composer shows new saved preferences');
 if(fallbackPayload)assert(sent[0].message==='Original steering message'&&sent[0].attachment_session_id==='original-attachments','fallback preserves its message and attachments');
 assert(message.value==='Keep this draft'&&writes===0,'refresh preserves draft without overwriting saved preferences');

 // A failed catalog request blocks the waiting send and can be retried.
 failCatalog=true;catalogGate=new Promise(resolve=>releaseCatalog=resolve);refresh();
 form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
 catalogGate=null;releaseCatalog();
 await until(()=>!picker._ovModelState.catalogLoading,'catalog failure and picker retry');
 await wait();assert(sent.length===1&&submitButton.disabled,'catalog failure cannot send stale overrides');
 failCatalog=false;
 window.ovModelPicker.close(false);window.ovModelPicker.open(picker);
 await picker._ovModelState.catalogReady;
 assert(!picker._ovModelState.catalogError&&!picker._ovModelsStale,'catalog retry succeeds');
 assert(message.value==='Keep this draft','catalog failure preserves draft');
 assert(!picker.disabled,'picker re-enabled after failed lookup');

 // A failed reload must block sends, and reopening must retry the same selection.
 catalogDefault='a';failNext=true;refresh();
 await until(()=>!!picker._ovModelState.error,'failed preference load');
 form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
 await until(()=>!picker._ovModelState.loading,'retry completes');
 await wait();assert(sent.length===1,'failed preference load does not send with empty overrides');
 window.ovModelPicker.close(false);window.ovModelPicker.open(picker);
 await picker._ovModelState.ready;
 assert(effort.value==='high'&&tier.value==='default','reopening restores saved preferences');
 assert(picker.dataset.currentValue==='default'&&message.value==='Keep this draft'&&writes===0,'retry does not change the selection or persist defaults');

 // A later explicit choice wins over an older refresh response.
 let releaseOld;gate=new Promise(resolve=>releaseOld=resolve);catalogDefault='b';
 const previousReads=reads;refresh();
 await until(()=>reads>previousReads,'delayed refresh');
 const oldLoad=picker._ovModelState.ready;gate=null;
 await select('a');releaseOld();await oldLoad;
 assert(picker.dataset.currentValue==='a'&&effort.value==='high'&&tier.value==='default','stale refresh cannot overwrite a newer selection');

 // A missing selection must retain its exact account and cached options.
 writes=0;catalogDefault='removed';refresh();
 await picker._ovModelState.catalogReady;
 assert(picker.dataset.currentValue==='a'&&effort.value==='high'&&tier.value==='default','missing model must not switch to Default');
 assert(!picker.disabled&&message.value==='Keep this draft'&&writes===0,'failed refresh restores usable cached selection');
 await select('default');
 // A choice made while the catalog is pending must not change an older send.
 await picker._ovModelState.catalogReady;
 catalogGate=new Promise(resolve=>releaseCatalog=resolve);refresh();
 form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
 await select('b');message.value='Newer draft';
 catalogGate=null;releaseCatalog();await picker._ovModelState.catalogReady;
 await wait();assert(sent.length===1,'changed selection cancels the old waiting send');
 assert(message.value==='Newer draft','cancelled send preserves newer draft');
 form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
 await until(()=>sent.length===2,'explicit retry sends');
 assert(sent[1].agent_id==='b'&&sent[1].reasoning_effort==='low'&&sent[1].service_tier==='priority','retry sends current model preferences');
 // A fallback can arrive after the catalog and its preference load finish.
 await select('default');
 const delayedFallback=form._captureChatSubmission(null,'normal');
 delayedFallback.fallbackFromSteer=true;
 delayedFallback.message='Delayed steering message';
 delayedFallback.attachmentSessionID='delayed-attachments';
 catalogDefault='a';refresh();await picker._ovModelState.catalogReady;
 const sendFallback=()=>{
  form._chatNextSubmissionPayload={...delayedFallback};
  form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
 };
 failNext=true;sendFallback();
 await wait();await wait();
 assert(sent.length===2,'failed fallback preference load blocks Send');
 assert(message.value==='Newer draft','failed fallback keeps newer draft');
 sendFallback();await until(()=>sent.length===3,'delayed fallback sends');
 assert(sent[2].agent_id==='default'&&sent[2].reasoning_effort==='high'&&sent[2].service_tier==='default','completed refresh also replaces stale fallback preferences');
 assert(sent[2].message==='Delayed steering message'&&sent[2].attachment_session_id==='delayed-attachments','delayed fallback preserves original content');
 assert(message.value==='Newer draft','fallback preserves newer draft');

 // With the same effective model, preserve loaded overrides during a catalog request.
 catalogGate=new Promise(resolve=>releaseCatalog=resolve);refresh();
 const unchangedFallback=form._captureChatSubmission(null,'normal');
 unchangedFallback.fallbackFromSteer=true;
 unchangedFallback.reasoningEffort='low';unchangedFallback.serviceTier='priority';
 const beforeUnchanged=reads;
 form._chatNextSubmissionPayload=unchangedFallback;
 form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
 await wait();assert(sent.length===3,'unchanged fallback waits for catalog');
 catalogGate=null;releaseCatalog();
 await until(()=>sent.length===4,'unchanged fallback sends');
 assert(reads===beforeUnchanged&&sent[3].reasoning_effort==='low'&&sent[3].service_tier==='priority','unchanged model retains its captured preferences');
 // An obsolete catalog request releases Send without touching the new destination.
 const sendButton=form.querySelector('[id$="-primary-action"] button[type="submit"]');
 for(const stillLoading of [false,true]){
  form.dataset.modelProject='original';picker.disabled=false;sendButton.disabled=false;
  catalogGate=new Promise(resolve=>releaseCatalog=resolve);refresh();
  const oldCatalog=picker._ovModelState.catalogReady;
  form.dataset.modelProject='new-destination';
  window.ovModelPicker.destinationLoading(picker);
  window._setChatCustomSelectValue(picker,'b');
  picker.disabled=stillLoading;
  form.dataset.destinationModelsPending=String(stillLoading);
  // A completed destination load still sees the old catalog's lock.
  sendButton.disabled=true;
  const newOptions=picker.parentElement.querySelector('.chat-custom-select-options').innerHTML;
  catalogGate=null;releaseCatalog();await oldCatalog;
  assert(sendButton.disabled===stillLoading,'obsolete refresh must reconcile current Send state');
  assert(picker.disabled===stillLoading&&picker.dataset.currentValue==='b','obsolete refresh changed current picker');
  assert(picker.parentElement.querySelector('.chat-custom-select-options').innerHTML===newOptions,'obsolete refresh replaced destination catalog');
  form.dataset.destinationModelsPending='false';
 }
 document.body.dataset.testResult='pass';
}catch(error){document.body.dataset.testResult='fail';document.body.dataset.testError=error.stack;}})();
</script></body></html>`)
			}))
			defer server.Close()
			runHeadlessChromeCDPFixture(t, chrome, server.URL, "refreshed model preferences", 1000, 800, 20*time.Second)
		})
	}
}

func modelRefreshEvent(scope string) string {
	if strings.Contains(scope, "provider-update") {
		return "openvibely:provider-models-updated"
	}
	return "openvibely:workspace-restored"
}

func TestBrowserFunctional_ModelSettingsRedirects(t *testing.T) {
	chrome := testChromePath(t)
	var content bytes.Buffer
	config := ChatInputFormConfig{FormID: "refresh-form", InputID: "message-input", TargetID: "messages", PostEndpoint: "/send", ProjectID: "project",
		Agents: []models.LLMConfig{{ID: "a", Name: "Personal", Provider: models.ProviderOpenAI, Model: "gpt-6-astra", DiscoveryVisible: true}}, DefaultAgentID: "a", SelectedAgentID: "a", ShowModelSelector: true}
	if err := ChatInputForm(config).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/login?next=test", "/auth/sso/start?next=test", ""} {
		t.Run("redirect"+target, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				switch r.URL.Path {
				case "/":
					fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><iframe src="/composer?task=1"></iframe>`)
				case "/composer":
					fmt.Fprint(w, `<!doctype html><body><script>window.htmx={process(){}};</script>`+content.String()+`<div id="messages"></div><script>
(async()=>{
 const picker=document.querySelector('.chat-model-select');
 await picker._ovModelState.ready;
 try { await window.ovModelPicker.save(picker); }
 catch(e) {
  if(picker._ovModelState.failedSave){
   if(`+fmt.Sprint(target == "")+`)parent.document.body.dataset.testResult='pass';
   return;
  }
 }
 parent.document.body.dataset.testResult='fail';
})();</script>`)
				case "/conversation/model-settings":
					if r.Method != http.MethodPost {
						fmt.Fprint(w, `{"agent_id":"a","reasoning_effort":"high"}`)
						return
					}
					if r.Header.Get("HX-Request") != "true" || r.Header.Get("HX-Current-URL") != "http://"+r.Host+"/composer?task=1" {
						t.Error("missing auth return URL or HX request header")
					}
					if target == "" {
						http.Redirect(w, r, "/login", http.StatusFound)
						return
					}
					w.Header().Set("HX-Redirect", target)
					w.WriteHeader(http.StatusUnauthorized)
				case "/login", "/auth/sso/start":
					if r.URL.RequestURI() != target || r.Header.Get("Sec-Fetch-Mode") != "navigate" {
						t.Error("unexpected login request")
					}
					fmt.Fprint(w, `<script>parent.document.body.dataset.testResult='pass'</script>`)
				case "/ui/model-favorites":
					fmt.Fprint(w, `{}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			runHeadlessChromeCDPFixture(t, chrome, server.URL, "model settings redirects", 1000, 800, 10*time.Second)
		})
	}
}
