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

func TestBrowserFunctional_TaskServerSwitchKeepsDraftAndRetries(t *testing.T) {
	for _, lostSendResponse := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost_send_response=%t", lostSendResponse), func(t *testing.T) {
			chrome := testChromePath(t)
			var content bytes.Buffer
			if err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/send", TargetID: "messages", TaskID: "source", ProjectID: "local-project", AllowTaskServerMove: true}).Render(context.Background(), &content); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><script>
const lostSendResponse=`+fmt.Sprint(lostSendResponse)+`;
let attempts=0,sends=0,preparing=false;
window.fetch=async(url,options)=>{
 if(url==='/tasks/remote-target/thread'){
  sends++;if(options.method!=='POST'||options.body.get('message')!=='Keep this follow-up')throw Error('wrong follow-up');
  if(options.body.has('agent_id')||options.body.has('attachment_session_id'))throw Error('source configuration leaked');
  if(lostSendResponse)throw Error('Response lost');
  return {ok:true};
 }
 if(url!='/tasks/source/move')throw Error('wrong endpoint');
 if(options?.method==='POST'){
  if(JSON.parse(options.body).server_id!=='cloud')throw Error('wrong destination');
  attempts++;preparing=true;
  if(attempts===1)return {ok:false,json:async()=>({message:'Connection lost. Retry.'})};
  return {ok:true,json:async()=>({task_id:'remote-target'})};
 }
 return {ok:true,json:async()=>({servers:[{id:'cloud',name:'Cloud'}],move:preparing?{state:'preparing',destination:'cloud'}:null})};
};
window.openVibelyNavigate=url=>{try{
 if(url!='/tasks/remote-target?tab=chat')throw Error('wrong navigation');
 if(window._taskThreadDrafts['task-thread-draft-remote-target']!==(lostSendResponse?'Keep this follow-up':''))throw Error('wrong draft after send');
 if(sends!==1)throw Error('follow-up was not sent exactly once');
 if(attempts!==2)throw Error('retry missing');
 document.body.dataset.testResult='pass';
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}};
</script><div id="messages"></div>`+content.String()+`<script>
setTimeout(async()=>{try{
 const wait=async(predicate)=>{for(let i=0;i<100;i++){if(predicate())return;await new Promise(r=>setTimeout(r,20));}throw Error('timeout')};
 const root=document.querySelector('[data-task-server-switch]');await wait(()=>root.dataset.loaded==='true');
 if(document.querySelector('[data-move-open], [data-move-server]'))throw Error('separate transfer control still exists');
 if(document.querySelectorAll('[data-composer-server]').length!==1)throw Error('duplicate server picker');
 const localSubmit=new Event('submit',{bubbles:true,cancelable:true});document.querySelector('form').dispatchEvent(localSubmit);
 if(localSubmit.defaultPrevented)throw Error('ordinary local follow-up intercepted');
 document.querySelector('textarea').value='Keep this follow-up';
 const button=document.querySelector('[data-composer-server]');
 if(button.querySelector('.chat-custom-select-label').textContent!==(root.dataset.currentServerName||'Local'))throw Error('current server label missing');
 button.click();await wait(()=>document.querySelector('#task-thread-form-destination-picker button[data-value="local"]'));
 document.querySelector('#task-thread-form-destination-picker button[data-value="local"]').click();
 if(attempts!==0||root.querySelector('dialog').open)throw Error('selecting current server started a move');
 button.click();await wait(()=>document.querySelector('#task-thread-form-destination-picker button[data-value="cloud"]'));
 document.querySelector('#task-thread-form-destination-picker button[data-value="cloud"]').click();
 if(attempts!==0||sends!==0||root.querySelector('dialog').open)throw Error('selection started a move');
 if(button.querySelector('.chat-custom-select-label').textContent!=='Cloud')throw Error('selected destination not shown');
 const submit=()=>document.querySelector('form').dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
 if(submit())throw Error('source submission not intercepted');
 if(submit()||attempts!==1)throw Error('duplicate submission started another move');
 await wait(()=>root.querySelector('[data-move-status]').textContent.includes('Connection lost'));
 if(button.querySelector('.chat-custom-select-label').textContent!=='Cloud')throw Error('failed transfer lost selected destination');
 if(document.querySelector('textarea').value!=='Keep this follow-up'||sends!==0)throw Error('failed move lost or sent draft');
 if(!document.querySelector('textarea').readOnly)throw Error('source not frozen');

 root.querySelector('[data-move-submit]').click();
 if(lostSendResponse){
  await wait(()=>root.querySelector('[data-move-submit]').textContent==='Open task');
  const event=new Event('submit',{bubbles:true,cancelable:true});document.querySelector('form').dispatchEvent(event);
  if(!event.defaultPrevented||sends!==1)throw Error('uncertain follow-up resent');
  root.querySelector('[data-move-submit]').click();
 }
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}},100);
</script>`)
			}))
			defer server.Close()
			runHeadlessChromeCDPFixture(t, chrome, server.URL, "move existing task", 1200, 900, 10*time.Second)

		})
	}
}
