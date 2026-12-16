package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/components"
)

// Exercise the real lifecycle runtime twice without unrelated task/composer
// scripts. This intentionally does not stand in for full split-page coverage.
func TestBrowserFunctional_TaskLifecyclePaneIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var rendered bytes.Buffer
	task := &models.Task{ID: "fixture", ProjectID: "project", Title: "Fixture", Status: models.StatusCompleted, Category: models.CategoryCompleted}
	if err := TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "lifecycle", nil).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	html := rendered.String()
	marker := strings.Index(html, "var pageSize = 20;")
	if marker < 0 {
		t.Fatal("missing lifecycle runtime")
	}
	start := strings.LastIndex(html[:marker], "<script>")
	end := marker + strings.Index(html[marker:], "</script>") + len("</script>")
	runtime := html[start:end]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><body><script>
  window.requests=[];window.deferResponses=false;
  window.fetch=function(url, options){
   return new Promise((resolve,reject)=>{
    const request={url,signal:options.signal,finish:()=>resolve({ok:true,json:()=>Promise.resolve({items:[],has_more:false})})};
    requests.push(request);
    options.signal.addEventListener('abort',()=>reject(new DOMException('Aborted','AbortError')));
    if(!deferResponses)request.finish();
   });
  };
  </script><main>`)
		if err := components.TaskPaneDOMScript().Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		for _, id := range []string{"left", "right"} {
			fmt.Fprintf(w, `<section id="task-detail-content" data-pane="%s"><div id="task-details-panel"><button data-tab="lifecycle" class="tab-active">Lifecycle</button><div id="tab-lifecycle"><div id="lifecycle-activity-scroll" data-lifecycle-scrollport><div id="lifecycle-activity-list" data-task-id="%s" data-project-id="project-%s"></div></div></div></div>%s</section>`, id, id, id, runtime)
		}
		fmt.Fprint(w, `</main></body>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-lifecycle-pane-isolation", func(b *composerFocusCDP) {
		b.waitFor("two initialized inspectors", `String(window._taskLifecycleActivityHandlers?.size===2 && window._taskLifecycleActivityStates?.['project-left:left']?.initialized && window._taskLifecycleActivityStates?.['project-right:right']?.initialized)`, "true")
		b.waitFor("authoritative owner on each request", `String(requests.length===2 && requests[0].url.includes('/left/') && requests[0].url.includes('project_id=project-left') && requests[1].url.includes('/right/') && requests[1].url.includes('project_id=project-right'))`, "true")
		b.evaluate(`document.querySelector('[data-pane=right] [data-tab=lifecycle]').click();'clicked'`)
		b.waitFor("only clicked inspector refreshes", `String(requests.length===3 && requests[2].url.includes('/right/'))`, "true")
		b.evaluate(`deferResponses=true;refreshLifecycleActivity('left','project-left');refreshLifecycleActivity('right','project-right');'pending'`)
		b.waitFor("both requests pending", `String(requests.length===5)`, "true")
		b.evaluate(`const left=document.querySelector('[data-pane=left]');document.body.dispatchEvent(new CustomEvent('htmx:beforeCleanupElement',{detail:{elt:left}}));left.remove();'closed'`)
		b.waitFor("only removed pane aborts", `String(requests[3].signal.aborted && !requests[4].signal.aborted && window._taskLifecycleActivityHandlers.size===1)`, "true")
		b.evaluate(`requests[4].finish();'finished'`)
		b.waitFor("surviving request accepted", `String(!window._taskLifecycleActivityStates['project-right:right'].refreshLoading)`, "true")
		b.evaluate(`deferResponses=false;window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_status_changed',task_id:'right',project_id:'project-right'}}));'live'`)
		b.waitFor("remaining pane still handles live refresh", `String(requests.length===6 && requests[5].url.includes('/right/'))`, "true")
		b.evaluate(`const right=document.querySelector('[data-pane=right]');document.body.dispatchEvent(new CustomEvent('htmx:beforeSwap',{detail:{target:right,shouldSwap:false}}));'rejected'`)
		b.waitFor("cancelled swap retains handlers", `String(window._taskLifecycleActivityHandlers.size===1)`, "true")
	})
}
