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

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
)

func TestBrowserFunctional_ComposerSelectsNewRemoteProject(t *testing.T) {
	chrome := testChromePath(t)
	remote := remoteid.ID("0123456789abcdef", "cloud-project")
	var cloned atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cloned" {
			cloned.Store(true)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		choices := []models.Project{{ID: "local", Name: "Local"}}
		scope := "local"
		if cloned.Load() {
			scope = "shared-test"
			choices = append(choices, models.Project{ID: remote, Name: "Cloud"})
			if r.URL.Path == "/tasks/new" && r.URL.Query().Get("project_id") != scope {
				http.Error(w, "Wrong workspace", http.StatusBadRequest)
				return
			}
		}
		var content bytes.Buffer
		err := ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "message", PostEndpoint: "/send", TargetID: "messages", ProjectServerOnly: true, DestinationScope: scope, ProjectInputID: "destination", ProjectChoices: choices}).Render(context.Background(), &content)
		if err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path == "/tasks/new" {
			fmt.Fprint(w, content.String())
			return
		}
		fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><input id="destination" value="local"><div id="messages"></div>`+content.String())
		fmt.Fprintf(w, `<script>
setTimeout(async()=>{try{
 const input=document.getElementById('destination'),form=document.getElementById('task-thread-form'),message=document.getElementById('message');
 message.value='Keep this draft';
 await fetch('/cloned',{method:'POST'});
 input.addEventListener('change',()=>{try{
  if(input.value!==%q)return;
  if(message.value!=='Keep this draft')throw Error('draft lost');
  document.body.dataset.testResult='pass';
 }catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}});
 form.dispatchEvent(new CustomEvent('remote-project-added',{detail:{projectID:%q,workspaceID:'shared-test'}}));
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}},250);
</script>`, remote, remote)
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL, "select cloned project", 1200, 900, 10*time.Second)
}
