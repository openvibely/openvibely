package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_TaskDraftPaneIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><body><script>window.openVibelyWorkspacePrefix=JSON.stringify(location.pathname.slice(1).split('/'))+':';</script>%s<main>`, static.InlineChatScript("task-mentions.js"))
		for _, id := range []string{"left", "right"} {
			fmt.Fprintf(w, `<section id="task-thread-view" data-task-id="%s"><ov-editor id="task-message-input"></ov-editor></section>`, id)
		}
		if err := components.TaskThreadDraftScript().Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `<script>_restoreTaskThreadDraftToEditor();window.edit=(id,value)=>{const input=document.querySelector('[data-task-id='+id+'] ov-editor');input.value=value;input.dispatchEvent(new Event('input',{bubbles:true}));};</script></main></body>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/alice/studio", "task-draft-pane-isolation", func(b *composerFocusCDP) {
		b.waitFor("draft runtime", `String(typeof window.edit==='function')`, "true")
		b.evaluate(`edit('left','left draft');edit('right','right draft');'typed'`)
		b.waitFor("independent drafts", `String(_taskThreadDrafts['task-thread-draft-left']==='left draft' && _taskThreadDrafts['task-thread-draft-right']==='right draft')`, "true")
		b.evaluate(`window.oldRight=document.querySelector('[data-task-id=right]');const fresh=oldRight.cloneNode(true);oldRight.replaceWith(fresh);_restoreTaskThreadDraftToEditor();'remounted'`)
		b.waitFor("right restored without modifying left", `String(document.querySelector('[data-task-id=left] ov-editor').value==='left draft' && document.querySelector('[data-task-id=right] ov-editor').value==='right draft')`, "true")
		b.evaluate(`const accepted=oldRight.querySelector('ov-editor');accepted.value='';accepted.dispatchEvent(new Event('input',{bubbles:true}));'accepted'`)
		b.waitFor("detached acceptance clears only its mounted copy", `String(document.querySelector('[data-task-id=right] ov-editor').value==='' && document.querySelector('[data-task-id=left] ov-editor').value==='left draft')`, "true")
		b.waitFor("accepted draft removed from storage", `String(sessionStorage.getItem(openVibelyWorkspacePrefix+'openvibely-task-thread-draft-right')===null)`, "true")
		b.evaluate(`edit('right','submitted');window.older=document.querySelector('[data-task-id=right]');older.replaceWith(older.cloneNode(true));_restoreTaskThreadDraftToEditor();edit('right','new edits');const stale=older.querySelector('ov-editor');stale.value='';stale.dispatchEvent(new Event('input'));'late acceptance'`)
		b.waitFor("new edits survive late acceptance", `String(document.querySelector('[data-task-id=right] ov-editor').value==='new edits' && _taskThreadDrafts['task-thread-draft-right']==='new edits')`, "true")
		visit := func(path, left, right string) {
			b.call("Page.navigate", map[string]any{"url": server.URL + path}, nil)
			b.waitFor("workspace drafts "+path, `typeof window.edit==='function' && location.pathname===`+fmt.Sprintf("%q", path)+` ? Array.from(document.querySelectorAll('ov-editor'), e=>e.value).join('|') : 'loading'`, left+"|"+right)
		}
		visit("/alice/other", "", "")
		b.evaluate(`edit('left','other draft');'typed'`)
		visit("/bob/studio", "", "")
		visit("/alice/studio", "left draft", "new edits")
		b.evaluate(`edit('left','');'deleted'`)
		visit("/alice/other", "other draft", "")
		visit("/alice/studio", "", "new edits")
	})
}
