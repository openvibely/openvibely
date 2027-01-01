package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_TaskThreadPaneEventIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	base, err := os.ReadFile("../layout/base.templ")
	if err != nil {
		t.Fatal(err)
	}
	const start = "window.appendPendingThreadInputEditButton = function"
	_, script, found := strings.Cut(string(base), start)
	helpers, _, endFound := strings.Cut(script, "window.editPendingThreadInput =")
	if !found || !endFound || !strings.Contains(helpers, "window.setPendingInputPreview =") {
		t.Fatal("missing pending input helpers in base template")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><body><script>`, start, helpers, `</script><main>`)
		for _, id := range []string{"left", "right"} {
			fmt.Fprintf(w, `<section id="task-detail-content" data-pane="%s"><div id="task-thread-view" data-task-id="%s" data-thread-api-base="/tasks/%s/thread" data-thread-project-id="project-%s"><div id="task-thread-messages"></div><form id="task-thread-form"><div><textarea id="task-message-input"></textarea></div></form><div id="task-thread-runtime-%s">`, id, id, id, id, id)
			if err := components.TaskThreadLiveEventsScript(id).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `</div></div></section>`)
		}
		fmt.Fprint(w, `</main></body>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-pane-event-isolation", func(b *composerFocusCDP) {
		b.waitFor("both runtimes subscribe", `String(!!window._taskThreadLiveHandlers?.left && !!window._taskThreadLiveHandlers?.right)`, "true")
		b.evaluate(`window.queueInPane=(task,id)=>window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_thread_input_queued',task_id:task,pending_input_id:id,own_pending_input:task==='left',message:task+' message'}}));queueInPane('left','l1');queueInPane('right','r1');'queued'`)
		b.waitFor("messages routed by pane", `String(document.querySelector('[data-pane=left] [data-thread-input-id=l1]') && document.querySelector('[data-pane=right] [data-thread-input-id=r1]') && !document.querySelector('[data-pane=left] [data-thread-input-id=r1]'))`, "true")
		b.waitFor("each pane shows only its own preview", `JSON.stringify(Array.from(document.querySelectorAll('[data-pending-input-content]'), el => [el.closest('[data-pane]').dataset.pane, el.textContent]))`, `[["left","left message"],["right","right message"]]`)
		b.waitFor("only the author can edit live queued inputs", `JSON.stringify(Array.from(document.querySelectorAll('[aria-label="Edit message"]'), el => el.closest('[data-pane]').dataset.pane))`, `["left"]`)
		b.evaluate(`for(const [task,id] of [['left','l1'],['right','r1']])window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_thread_input_steered',task_id:task,pending_input_id:id,own_pending_input:task==='left',message:task+' message'}}));'converted'`)
		b.waitFor("conversion preserves the live edit button for the author only", `JSON.stringify(Array.from(document.querySelectorAll('[data-input-mode="steering"]'), el => !!el.querySelector('[aria-label="Edit message"]')))`, `[true,false]`)
		b.waitFor("request uses right task project", `taskThreadURL('right','/pending-inputs')`, "/tasks/right/thread/pending-inputs?project_id=project-right")
		b.evaluate(`window.completionErrors=[];window.addEventListener('error',e=>completionErrors.push(e.message));window.revisionChecks=[];window.syncTaskThreadTranscriptRevision=(exec,source)=>revisionChecks.push({exec,pane:source.closest('[data-pane]').dataset.pane});window.completePane=task=>window.dispatchEvent(new CustomEvent('sse-chat-live-event',{detail:{type:'chat_response_done',task_id:task,exec_id:'exec-'+task,status:'completed'}}));completePane('right');'completed right'`)
		b.waitFor("right completion syncs only its transcript", `JSON.stringify(revisionChecks)`, `[{"exec":"exec-right","pane":"right"}]`)
		b.evaluate(`completePane('left');'completed left'`)
		b.waitFor("left completion syncs its transcript independently", `JSON.stringify(revisionChecks)`, `[{"exec":"exec-right","pane":"right"},{"exec":"exec-left","pane":"left"}]`)
		b.waitFor("completion raises no browser errors", `JSON.stringify(completionErrors)`, `[]`)
		b.evaluate(`document.body.dispatchEvent(new CustomEvent('htmx:beforeSwap',{detail:{shouldSwap:true,target:document.querySelector('[data-pane=left]')}}));'left-replaced'`)
		b.waitFor("left cleanup keeps right subscription", `String(!window._taskThreadLiveHandlers.left && !!window._taskThreadLiveHandlers.right)`, "true")
		b.evaluate(`queueInPane('right','r2');'queued'`)
		b.waitFor("right continues receiving events", `String(!!document.querySelector('[data-pane=right] [data-thread-input-id=r2]'))`, "true")
		b.evaluate(`(() => {const old=document.querySelector('[data-pane=right] #task-thread-view');const fresh=old.cloneNode(true);const runtime=old.querySelector('#task-thread-runtime-right');document.body.dispatchEvent(new CustomEvent('htmx:beforeSwap',{detail:{shouldSwap:true,target:old}}));fresh.querySelector('#task-thread-runtime-right').replaceWith(runtime);old.replaceWith(fresh);queueInPane('right','r3');return 'poll';})()`)
		b.waitFor("preserved runtime follows polled view", `String(!!document.querySelector('[data-pane=right] [data-thread-input-id=r3]'))`, "true")
		b.evaluate(`const runtime=document.querySelector('#task-thread-runtime-right');runtime.dispatchEvent(new CustomEvent('htmx:beforeCleanupElement',{bubbles:true,detail:{elt:runtime}}));runtime.remove();'closed'`)
		b.waitFor("closing releases right subscriptions", `String(!window._taskThreadLiveHandlers.right && !window._taskThreadReconnectHandlers.right && !window._taskThreadQueuedSteerRequestHandlers.right)`, "true")
	})
}
