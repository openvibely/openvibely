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
	chrome := testChromePath(t)
	var content bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/send", TargetID: "messages", TaskID: "source", ProjectID: "local-project", AllowTaskServerMove: true}).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><script>
let attempts=0,preparing=false;
window.fetch=async(url,options)=>{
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
 if(window._taskThreadDrafts['task-thread-draft-remote-target']!=='Keep this follow-up')throw Error('draft lost');
 if(attempts!==2)throw Error('retry missing');
 document.body.dataset.testResult='pass';
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}};
</script><div id="messages"></div>`+content.String()+`<script>
setTimeout(async()=>{try{
 const wait=async(predicate)=>{for(let i=0;i<100;i++){if(predicate())return;await new Promise(r=>setTimeout(r,20));}throw Error('timeout')};
 const root=document.querySelector('[data-task-server-switch]');await wait(()=>root.dataset.loaded==='true');
 if(document.querySelector('[data-move-open], [data-move-server]'))throw Error('separate transfer control still exists');
 if(document.querySelectorAll('[data-composer-server]').length!==1)throw Error('duplicate server picker');
 document.querySelector('textarea').value='Keep this follow-up';
 const button=document.querySelector('[data-composer-server]');
 if(button.querySelector('.chat-custom-select-label').textContent!==(root.dataset.currentServerName||'Local'))throw Error('current server label missing');
 button.click();await wait(()=>document.querySelector('#task-thread-form-destination-picker button[data-value="local"]'));
 document.querySelector('#task-thread-form-destination-picker button[data-value="local"]').click();
 if(attempts!==0||root.querySelector('dialog').open)throw Error('selecting current server started a move');
 button.click();await wait(()=>document.querySelector('#task-thread-form-destination-picker button[data-value="cloud"]'));
 document.querySelector('#task-thread-form-destination-picker button[data-value="cloud"]').click();
 await wait(()=>root.querySelector('[data-move-status]').textContent.includes('Connection lost'));
 if(button.querySelector('.chat-custom-select-label').textContent!==(root.dataset.currentServerName||'Local'))throw Error('failed transfer changed server label');
 if(!document.querySelector('textarea').readOnly)throw Error('source not frozen');
 const event=new Event('submit',{bubbles:true,cancelable:true});document.querySelector('form').dispatchEvent(event);if(!event.defaultPrevented)throw Error('source still sends');
 root.querySelector('[data-move-submit]').click();
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}},100);
</script>`)
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL, "move existing task", 1200, 900, 10*time.Second)
}
