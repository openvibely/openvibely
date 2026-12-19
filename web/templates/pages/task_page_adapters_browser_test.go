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
)

func TestBrowserFunctional_TaskPageAdapterIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var rendered bytes.Buffer
	task := &models.Task{ID: "fixture", ProjectID: "project", Title: "Fixture", Status: models.StatusCompleted, Category: models.CategoryCompleted}
	if err := TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "details", nil).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	html := rendered.String()
	marker := strings.Index(html, "var taskPageRoot = document.currentScript")
	if marker < 0 {
		t.Fatal("missing task page adapter")
	}
	start := strings.LastIndex(html[:marker], "(function() {")
	end := strings.Index(html[marker:], "function copyToClipboard") + marker
	runtime := html[start:end]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><body><script>window.actions=[];window.htmx={process(button){const owner=button.closest('#task-detail-content').dataset;actions.push({url:button.getAttribute('hx-post'),task:owner.taskId,project:owner.projectId});}};</script>`)
		for _, id := range []string{"left", "right"} {
			fmt.Fprintf(w, `<section id="task-detail-content" data-task-id="%s" data-project-id="owner-%s"><div id="task-detail-actions"><button disabled data-run-url="/tasks/%s/run"></button></div><div id="tab-changes" class="hidden"></div><script>%s</script></section>`, id, id, id, runtime)
		}
		fmt.Fprint(w, `<script>window.left=document.querySelector('[data-task-id=left]');window.right=document.querySelector('[data-task-id=right]');window.updates=[];[left,right].forEach(root=>{root._taskPageAdapter.updateDiff=()=>updates.push(root.dataset.taskId);root._taskPageAdapter.startFileChanges(root.dataset.taskId);});</script></body>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-page-adapter-isolation", func(b *composerFocusCDP) {
		b.waitFor("two page adapters", `String(window._taskDetailFileChangesHandlers?.size===2 && !!window.right?._taskPageAdapter)`, "true")
		b.evaluate(`window.dispatchEvent(new CustomEvent('sse-file-change-event',{detail:{task_id:'right',type:'diff_snapshot'}}));window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{task_id:'right',type:'task_status_changed',status:'completed'}}));'right events'`)
		b.waitFor("right event refreshes only right task", `String(updates.join(',')==='right' && actions.length===1 && actions[0].task==='right' && actions[0].url==='/tasks/right/run' && !right.querySelector('button').disabled && left.querySelector('button').disabled && actions[0].project==='owner-right')`, "true")
		b.evaluate(`document.body.dispatchEvent(new CustomEvent('htmx:beforeCleanupElement',{detail:{elt:left}}));left.remove();window.dispatchEvent(new CustomEvent('sse-file-change-event',{detail:{task_id:'left',type:'diff_snapshot'}}));window.dispatchEvent(new CustomEvent('sse-file-change-event',{detail:{task_id:'right',type:'diff_snapshot'}}));'close left'`)
		b.waitFor("cleanup leaves other adapter active", `String(_taskDetailFileChangesHandlers.size===1 && updates.join(',')==='right,right')`, "true")
		b.evaluate(`document.body.dispatchEvent(new CustomEvent('htmx:beforeCleanupElement',{detail:{elt:right}}));right.remove();'close right'`)
		b.waitFor("all handlers released", `String(_taskDetailFileChangesHandlers.size===0)`, "true")
	})
}
