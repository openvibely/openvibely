package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_TaskPaneHTMXIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmx, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/htmx.js" {
			w.Header().Set("Content-Type", "text/javascript")
			w.Write(htmx)
			return
		}
		ctx := components.WithTaskPane(r.Context())
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method == "POST" {
			id := strings.Split(r.URL.Path, "/")[2]
			if r.Header.Get("X-Task-Pane") != "1" {
				http.Error(w, "missing pane context", 400)
				return
			}
			r.ParseForm()
			components.TaskThreadQueuedFollowupResponse(r.FormValue("message"), nil, "project-"+id).Render(ctx, w)
			components.ChatComposerActionButtonOOB(components.TaskPaneDOMID(ctx, id, "task-thread-form-primary-action"), "/tasks/"+id+"/cancel", true, "turn-"+id).Render(ctx, w)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/thread") {
			id := strings.Split(r.URL.Path, "/")[2]
			// Match the real handler: pane identity is enabled only by the request.
			if r.Header.Get("X-Task-Pane") != "1" || r.URL.Query().Get("task_pane") != "1" {
				http.Error(w, "reconnect lost pane identity", 400)
				return
			}
			task := &models.Task{ID: id, ProjectID: "project-" + id, Status: models.StatusCompleted, Category: models.CategoryCompleted}
			executions := []models.Execution{{ID: "refreshed-" + id, TaskID: id, Status: models.ExecCompleted, PromptSent: "reconnected " + id, Output: "updated " + id}}
			components.TaskThreadView(task, executions, nil, nil, nil, nil, false, 30).Render(ctx, w)
			return
		}
		if r.URL.Path != "/" {
			w.WriteHeader(204)
			return
		}
		fmt.Fprint(w, `<!doctype html><html><head><script src="/htmx.js"></script><script src="/static/vendor/idiomorph-ext.min.js"></script></head><body hx-ext="morph"><main style="display:flex">`)
		for _, id := range []string{"left", "right"} {
			fmt.Fprintf(w, `<section data-pane="%s" style="width:50%%;height:600px;display:flex">`, id)
			task := &models.Task{ID: id, ProjectID: "project-" + id, Status: models.StatusQueued, Category: models.CategoryActive}
			if err := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30).Render(ctx, w); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `</section>`)
		}
		fmt.Fprint(w, `</main></body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-pane-htmx-isolation", func(b *composerFocusCDP) {
		b.waitFor("both real task panes mounted", `String(document.querySelectorAll('[data-task-thread-view] form').length===2 && !!document.getElementById('task-thread-runtime-right')?._transcript?.tracker)`, "true")
		b.evaluate(`window.reconnectDone=false;Promise.all(['left','right'].map(id=>window.reconcileTaskThreadState(id))).then(()=>window.reconnectDone=true);'reconnecting'`)
		b.waitFor("both queued panes reconcile over real HTMX", `String(window.reconnectDone && document.querySelector('[data-pane=left]').textContent.includes('updated left') && document.querySelector('[data-pane=right]').textContent.includes('updated right'))`, "true")
		b.waitFor("both refreshed tasks are complete", `String(document.querySelectorAll('[data-task-thread-view][data-task-status=completed]').length)`, "2")
		b.evaluate(`window.sentThreads=[];
document.addEventListener('htmx:beforeSend',event=>{
 const el=event.detail.elt;
 if(el.matches('[data-task-thread-view]')) sentThreads.push(el.dataset.taskId);
});
'listen'`)
		b.waitFor("no automatic thread polling", `String(!document.querySelector('[data-task-thread-view][hx-trigger*="every"]'))`, "true")
		b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'recover'`)
		b.waitFor("completed panes each refresh once on reconnect", `JSON.stringify(sentThreads.slice().sort())`, `["left","right"]`)
		b.waitFor("reconnect retains namespaced views and no legacy composer", `String(document.querySelectorAll('[data-task-thread-view][data-thread-id-suffix]').length===2 && !document.getElementById('task-thread-view') && !document.getElementById('task-message-input'))`, "true")
		b.evaluate(`window.left=document.querySelector('[data-pane=left]');window.right=document.querySelector('[data-pane=right]');window.lf=left.querySelector('form');window.rf=right.querySelector('form');window.lt=left.querySelector('ov-editor[name=message]');window.rt=right.querySelector('ov-editor[name=message]');lt.value='left draft';lt.dispatchEvent(new Event('input',{bubbles:true}));rt.value='right message';rt.dispatchEvent(new Event('input',{bubbles:true}));htmx.ajax('POST',rf.getAttribute('hx-post'),{source:rf,target:rf.getAttribute('hx-target'),swap:'beforeend',values:{message:rt.value}});'sent'`)
		b.waitFor("right response appended only to right transcript", `String(right.querySelector('[data-chat-transcript]').textContent.includes('right message') && !left.querySelector('[data-chat-transcript]').textContent.includes('right message'))`, "true")
		b.waitFor("right OOB action preserves left composer", `String(right.querySelector('[id$="-primary-action"]').dataset.activeTurnId==='turn-right' && !left.querySelector('[id$="-primary-action"]').dataset.activeTurnId && lt.value==='left draft')`, "true")
		b.evaluate(`rt.value='new right draft';rt.dispatchEvent(new Event('input',{bubbles:true}));htmx.ajax('POST',lf.getAttribute('hx-post'),{source:lf,target:lf.getAttribute('hx-target'),swap:'beforeend',values:{message:'left message'}});'left sent'`)
		b.waitFor("left response preserves right draft and action", `String(left.querySelector('[data-chat-transcript]').textContent.includes('left message') && !right.querySelector('[data-chat-transcript]').textContent.includes('left message') && rt.value==='new right draft' && right.querySelector('[id$="-primary-action"]').dataset.activeTurnId==='turn-right' && left.querySelector('[id$="-primary-action"]').dataset.activeTurnId==='turn-left')`, "true")
		b.waitFor("unique IDs across mounted conversations", `String((()=>{const ids=Array.from(document.querySelectorAll('main [id]'),el=>el.id);return new Set(ids).size===ids.length})())`, "true")
	})
}
