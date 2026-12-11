package components

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
)

func TestBrowserFunctional_ComposerCreatesMissingProjectOnSend(t *testing.T) {
	chrome := testChromePath(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ui/project-catalog" {
			fmt.Fprint(w, `<select data-project-catalog-servers><option value="0123456789abcdef">Cloud</option></select>`)
			return
		}
		choices := []models.Project{{ID: "local", Name: "Local"}}
		scope := "local"
		var content bytes.Buffer
		err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/send", TargetID: "messages", ProjectServerOnly: true, DestinationScope: scope, ProjectSetupID: "local", ProjectInputID: "destination", ProjectChoices: choices}).Render(context.Background(), &content)
		if err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path == "/tasks/new" {
			fmt.Fprint(w, content.String())
			return
		}
		fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><script>window.showToast=(message)=>window.lastToast=message;</script><input id="destination" value="local"><div id="messages"></div>`+content.String())
		fmt.Fprintf(w, `<script>
setTimeout(async()=>{try{
 const wait=async(fn)=>{for(let i=0;i<150;i++){if(fn())return;await new Promise(r=>setTimeout(r,20));}throw Error('timeout: '+window.lastToast)};
 const form=document.getElementById('task-thread-form'),input=document.getElementById('destination'),picker=document.getElementById('task-thread-form-project-select'),message=document.getElementById('message');
 await wait(()=>picker.parentElement.querySelector('[data-needs-project]'));
 if(document.querySelector('[data-copy-open], [data-copy-submit], [data-move-submit]'))throw Error('extra UI present');
 picker.dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'r-0123456789abcdef-__all_projects__'}}));
 message.value='Run this in the cloud';
 form.addEventListener('submit',event=>{
  event.preventDefault();event.stopImmediatePropagation();
  try{
   if(input.value!==%q)throw Error('Send lost destination');
   if(message.value!=='Run this in the cloud')throw Error('draft lost');
   document.body.dataset.testResult='pass';
  }catch(error){document.body.dataset.testResult='fail';document.body.dataset.testError=error.stack}
 },true);
 form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
}catch(error){document.body.dataset.testResult='fail';document.body.dataset.testError=error.stack}},200);
</script>`, remoteid.ID("0123456789abcdef", "__all_projects__"))
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL, "create project through existing picker", 1200, 900, 10*time.Second)
}
