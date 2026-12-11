package components

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBrowserFunctional_TaskServerSwitchSingleSend(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprint(accepted), func(t *testing.T) {
			chrome := testChromePath(t)
			var content bytes.Buffer
			if err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/send", TargetID: "messages", TaskID: "source", ProjectID: "local-project", AllowTaskServerMove: true, ShowModelSelector: true}).Render(context.Background(), &content); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><script>
sessionStorage.clear();let calls=[];
window.fetch=async(url,options)=>{
 calls.push(url);
 if(options?.method==='POST')throw Error('composer must not make setup/move/send requests');
 if(url==='/ui/project-catalog')return {ok:true,text:async()=>'<select data-project-catalog-servers><option value="cloud">Cloud</option></select>'};
 if(url.startsWith('/ui/model-favorites'))return new Response('{}');
 if(url.startsWith('/conversation/model-settings'))return new Response(JSON.stringify({agent_id:'default',reasoning_effort:'',service_tier:''}));
 if(url.startsWith('/conversation/model-options?'))return new Response('<li data-value="default">Auto</li><li data-value="cloud-model">Cloud model</li>');
 throw Error('unexpected endpoint '+url);
};
</script><div id="messages" style="height:100px;overflow:auto"><div style="height:2000px">Existing conversation</div></div>`+content.String())
				fmt.Fprintf(w, `<script>
setTimeout(async()=>{try{
 const wait=async(fn)=>{for(let i=0;i<150;i++){if(fn())return;await new Promise(r=>setTimeout(r,20));}throw Error('timeout')};
 const root=document.querySelector('[data-task-server-switch]'),form=root.closest('form'),input=form.querySelector('textarea'),button=form.querySelector('[data-composer-server]');
 await wait(()=>root.dataset.loaded==='true');await document.querySelector('.chat-model-select')._ovModelState.ready;
 if(document.querySelector('dialog, [data-copy-open], [data-move-open]'))throw Error('extra controls');
 input.value='Keep my prompt';input.dispatchEvent(new Event('input',{bubbles:true}));
 button.dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'cloud'}}));
 await wait(()=>form.dataset.destinationModelsPending==='false');
 const data=new FormData(form);if(data.get('server_id')!=='cloud'||data.get('message')!=='Keep my prompt')throw Error('Send is missing selected server or prompt');
 const before=new CustomEvent('htmx:beforeRequest',{bubbles:true,cancelable:true,detail:{elt:form,xhr:{}}});form.dispatchEvent(before);
 if(before.defaultPrevented)throw Error('normal Send intercepted');
 form.dispatchEvent(new CustomEvent('htmx:afterRequest',{bubbles:true,detail:{elt:form,successful:false,xhr:{status:503,getResponseHeader:()=>null}}}));
 if(input.value!=='Keep my prompt')throw Error('failed Send lost draft');
 const saved=JSON.parse(sessionStorage.getItem('ov.task-handoff.source'));if(saved.destination!=='cloud'||saved.message!=='Keep my prompt')throw Error('retry state not saved');
 const messages=document.getElementById('messages');messages.scrollTop=200;
 window.openVibelyNavigate=url=>{
  if(url!='/tasks/r-cloud-source?tab=chat')throw Error('wrong destination URL');
  if(!messages.textContent.includes('Existing conversation'))throw Error('conversation cleared before navigation');
  if(window._taskThreadDrafts['task-thread-draft-r-cloud-source']!==(%t?'':'Keep my prompt'))throw Error('wrong destination draft');
  messages.scrollTop=0;document.body.dispatchEvent(new CustomEvent('htmx:afterSwap'));
  if(messages.scrollTop!==200)throw Error('scroll lost');
  document.body.dataset.testResult='pass';return Promise.resolve();
 };
 form.dispatchEvent(new CustomEvent('htmx:afterRequest',{bubbles:true,detail:{elt:form,successful:true,xhr:{status:200,responseText:'',getResponseHeader:key=>key==='X-Task-Handoff-URL'?'/tasks/r-cloud-source?tab=chat':key==='X-Task-Handoff-Accepted'?%q:null}}}));
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}},100);
</script>`, accepted, fmt.Sprint(accepted))
			}))
			defer server.Close()
			runHeadlessChromeCDPFixture(t, chrome, server.URL, "single Send handoff", 1200, 900, 10*time.Second)
		})
	}
}
