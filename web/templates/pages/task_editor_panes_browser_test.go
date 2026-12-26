package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_TaskEditorPaneIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><body><script src="/static/task-mentions.js"></script><script>window.saves=[];window.fetch=(url,options)=>new Promise((resolve,reject)=>{saves.push({url,options,resolve,reject});options.signal?.addEventListener('abort',()=>reject(new DOMException('Aborted','AbortError')));});</script>`)
		ctx := components.WithTaskPane(r.Context())
		for _, id := range []string{"left", "right"} {
			task := &models.Task{ID: id, ProjectID: "project-" + id, Prompt: "prompt-" + id}
			fmt.Fprintf(w, `<section id="%s" data-task-workspace-root data-task-pane data-task-id="%s" data-project-id="project-%s">`, id, id, id)
			if err := TaskDetailMetrics(task, models.TaskExecutionMetrics{}, nil, "").Render(ctx, w); err != nil {
				t.Error(err)
			}
			if err := TaskAutoMergePanel(task).Render(ctx, w); err != nil {
				t.Error(err)
			}
			if err := TaskDetailEditors(task, nil, nil).Render(ctx, w); err != nil {
				t.Error(err)
			}
			task.Prompt = "accepted-" + id
			fmt.Fprintf(w, `<template id="reply-%s">`, id)
			if err := TaskPromptPanel(task).Render(ctx, w); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `</template></section>`)
		}
		fmt.Fprint(w, `</body>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-editor-pane-isolation", func(b *composerFocusCDP) {
		b.waitFor("both editors belong to their roots", `String(!!document.getElementById('left')?._taskDetailEditors && !!document.getElementById('right')?._taskDetailEditors)`, "true")
		b.waitFor("unique editor IDs", `String((()=>{const ids=Array.from(document.querySelectorAll('section [id]'),el=>el.id);return ids.length===new Set(ids).size})())`, "true")
		b.evaluate(`window.toasts=[];window.showToast=(message,type)=>toasts.push([message,type]);
            for(const error of ['','Remote PR branch changed.','Remote PR branch changed.']) {
                document.getElementById('left').dispatchEvent(new CustomEvent('task-inspector-changed',{detail:{git_auto_error:error}}));
            } 'updated'`)
		b.waitFor("one error toast without sidebar controls", `String(toasts.length===1 && toasts[0][0]==='Remote PR branch changed.' && toasts[0][1]==='error' && !document.querySelector('[data-git-error],[data-retry-pr]'))`, "true")
		b.evaluate(`window.left=document.getElementById('left');window.right=document.getElementById('right');left.querySelector('[data-detail-editor]').click();left.querySelector('dialog ov-editor').value='left revised';left.querySelector('dialog form').dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));left.querySelector('dialog').close();right.querySelector('[data-detail-editor]').click();right.querySelector('dialog ov-editor').value='right revised';right.querySelector('dialog form').dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));'saving'`)
		b.waitFor("each editor saves using its owning task and project", `String(saves.length===2 && saves[0].url==='/tasks/left/details/property?project_id=project-left' && saves[1].url==='/tasks/right/details/property?project_id=project-right' && saves[0].options.body.get('value')==='left revised' && saves[1].options.body.get('value')==='right revised' && saves.every(save=>save.options.headers['X-Task-Pane']==='1'))`, "true")
		b.evaluate(`left.dispatchEvent(new CustomEvent('htmx:beforeCleanupElement',{bubbles:true,detail:{elt:left}}));left.remove();'closed'`)
		b.waitFor("closing left aborts only its save", `String(saves[0].options.signal.aborted && !saves[1].options.signal.aborted && !left._taskDetailEditors)`, "true")
		b.evaluate(`saves[1].resolve({ok:true,text:async()=>document.getElementById('reply-right').innerHTML});'accepted'`)
		b.waitFor("right editor accepts its response after neighbor closes", `String(right.querySelector('[data-workspace-role=task-prompt-panel] [data-detail-editor]').dataset.value==='accepted-right' && !right.querySelector('dialog').open && !right.querySelector('[data-editor-error]').textContent)`, "true")
		b.evaluate(`right.querySelector('[data-detail-property="git_auto_action"]').click();right.querySelector('[data-options="git_auto_action"] [data-value="merge"]').click();'saving auto-merge'`)
		b.waitFor("auto-merge save keeps the right pane context", `String(saves.length===3 && saves[2].url===saves[1].url && saves[2].options.body.get('field')==='git_auto_action' && saves[2].options.headers['X-Task-Pane']==='1')`, "true")
		b.evaluate(`window.pick=(field,value)=>{
   right.querySelector('[data-detail-property="'+field+'"]').click();
   right.querySelector('[data-options="'+field+'"] [data-value="'+value+'"]').click();
  };
  pick('priority','1');pick('priority','4');pick('git_auto_action','create_pr');
  window.priorityAtEndOfTurn=new Promise(resolve=>setTimeout(resolve,0)).then(()=>saves[3]?.options.body.get('value') || 'none');'changed'`)
		if got := b.evaluateAwait(`window.priorityAtEndOfTurn`); got != "4" {
			t.Fatalf("priority after same-turn edits = %q, want 4", got)
		}
		b.waitFor("another dropdown saves while Git is pending", `String(saves.length===4 && saves[3].options.body.get('field')==='priority' && saves[3].options.body.get('value')==='4')`, "true")
		b.evaluate(`saves[2].resolve(new Response(null,{status:200})); 'released'`)
		b.waitFor("newer selection saves after the older one", `saves[4]?.options.body.get('value') || ''`, "create_pr")
		b.waitFor("late response preserves newer selection", `right.querySelector('[data-detail-property="git_auto_action"]').dataset.value`, "create_pr")
		b.evaluate(`right.dispatchEvent(new CustomEvent('task-inspector-changed',{detail:{priority:2,git_auto_action:'merge'}}));'remote'`)
		b.waitFor("unrelated event preserves pending priority", `right.querySelector('[data-detail-property="priority"]').dataset.value`, "4")
		b.evaluate(`saves[3].reject(new Error('offline'));saves[4].resolve(new Response(null,{status:200}));'settled'`)
		b.waitFor("connection loss restores latest server value", `right.querySelector('[data-detail-property="priority"]').dataset.value`, "2")
		b.evaluate(`pick('priority','3');right.dispatchEvent(new CustomEvent('htmx:beforeCleanupElement',{detail:{elt:right}}));right.remove();'closed'`)
		b.waitFor("save survives closing its task before dispatch", `String(saves.length===6 && saves[5].url===saves[1].url && saves[5].options.body.get('value')==='3')`, "true")
		b.evaluate(`saves[5].resolve(new Response(null,{status:200}));'done'`)

	})
}
