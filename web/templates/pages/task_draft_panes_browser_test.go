package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_TaskDraftPaneIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><body><main>`)
		for _, id := range []string{"left", "right"} {
			fmt.Fprintf(w, `<section id="task-thread-view" data-task-id="%s"><textarea id="task-message-input"></textarea></section>`, id)
		}
		if err := components.TaskThreadDraftScript().Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `<script>_restoreTaskThreadDraftToTextarea();window.edit=(id,value)=>{const input=document.querySelector('[data-task-id='+id+'] textarea');input.value=value;input.dispatchEvent(new Event('input',{bubbles:true}));};</script></main></body>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-draft-pane-isolation", func(b *composerFocusCDP) {
		b.waitFor("draft runtime", `String(typeof window.edit==='function')`, "true")
		b.evaluate(`edit('left','left draft');edit('right','right draft');'typed'`)
		b.waitFor("independent drafts", `String(_taskThreadDrafts['task-thread-draft-left']==='left draft' && _taskThreadDrafts['task-thread-draft-right']==='right draft')`, "true")
		b.evaluate(`window.oldRight=document.querySelector('[data-task-id=right]');const fresh=oldRight.cloneNode(true);oldRight.replaceWith(fresh);_restoreTaskThreadDraftToTextarea();'remounted'`)
		b.waitFor("right restored without modifying left", `String(document.querySelector('[data-task-id=left] textarea').value==='left draft' && document.querySelector('[data-task-id=right] textarea').value==='right draft')`, "true")
		b.evaluate(`const accepted=oldRight.querySelector('textarea');accepted.value='';accepted.dispatchEvent(new Event('input',{bubbles:true}));'accepted'`)
		b.waitFor("detached acceptance clears only its mounted copy", `String(document.querySelector('[data-task-id=right] textarea').value==='' && document.querySelector('[data-task-id=left] textarea').value==='left draft')`, "true")
		b.evaluate(`edit('right','submitted');window.older=document.querySelector('[data-task-id=right]');older.replaceWith(older.cloneNode(true));_restoreTaskThreadDraftToTextarea();edit('right','new edits');const stale=older.querySelector('textarea');stale.value='';stale.dispatchEvent(new Event('input'));'late acceptance'`)
		b.waitFor("new edits survive late acceptance", `String(document.querySelector('[data-task-id=right] textarea').value==='new edits' && _taskThreadDrafts['task-thread-draft-right']==='new edits')`, "true")
	})
}
