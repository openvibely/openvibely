package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_TaskTranscriptRuntimeIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><body>`)
		if err := components.ChatAutoScrollScript().Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		if err := components.ThreadControllerScript().Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		if err := components.TaskThreadDraftScript().Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		for _, id := range []string{"left", "right"} {
			fmt.Fprintf(w, `<section id="task-detail-content" data-pane="%s"><div id="task-thread-view" data-task-id="%s" data-task-active="false"><div id="task-thread-messages" data-scroll-intent-scope="%s" style="height:100px;overflow:auto"><div style="height:1000px">Messages</div></div><div id="task-thread-runtime-%s">`, id, id, id, id)
			if err := components.TaskThreadTranscriptScript().Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `</div></div></section>`)
		}
		fmt.Fprint(w, `</body>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-transcript-runtime-isolation", func(b *composerFocusCDP) {
		b.waitFor("both transcript runtimes initialize", `String(!!document.getElementById('task-thread-runtime-left')?._transcript?.tracker && !!document.getElementById('task-thread-runtime-right')?._transcript?.tracker)`, "true")
		b.evaluate(`window.lr=document.getElementById('task-thread-runtime-left');window.rr=document.getElementById('task-thread-runtime-right');window.ls=lr._transcript;window.rs=rr._transcript;window.lt=ls.tracker;window.rt=rs.tracker;'ready'`)
		b.waitFor("trackers have separate owners", `String(lt!==rt && lt.element.closest('[data-pane]').dataset.pane==='left' && rt.element.closest('[data-pane]').dataset.pane==='right')`, "true")
		// Initial scroll restoration can still pin either tracker until it saves its first snapshot.
		b.waitFor("both transcripts restored", `String(['left','right'].every(id => !!window._taskThreadScrollStates?.['task-thread-scroll-' + id]))`, "true")
		b.evaluate(`lt.userScrolledUp=true;rt.userScrolledUp=true;document.body.dispatchEvent(new CustomEvent('htmx:beforeSwap',{detail:{target:lr.closest('#task-thread-view'),shouldSwap:false}}));'failed-swap'`)
		b.waitFor("rejected swap retains both runtimes", `String(lr._transcript===ls && rr._transcript===rs && ls.tracker===lt && rs.tracker===rt)`, "true")
		b.evaluate(`const view=rr.closest('#task-thread-view');const replacement=view.cloneNode(true);document.body.dispatchEvent(new CustomEvent('htmx:beforeSwap',{detail:{target:view,shouldSwap:true}}));replacement.querySelector('#task-thread-runtime-right').replaceWith(rr);view.replaceWith(replacement);document.body.dispatchEvent(new CustomEvent('htmx:afterSwap',{detail:{target:replacement}}));window.rt=rs.tracker;'preserved'`)
		b.waitFor("poll preserves runtime under new view", `String(rr._transcript===rs && rs.tracker.element===rr.closest('#task-thread-view').querySelector('#task-thread-messages') && rs.tracker!==lt)`, "true")
		b.evaluate(`lr.dispatchEvent(new CustomEvent('htmx:beforeCleanupElement',{bubbles:true,detail:{elt:lr}}));lr.closest('[data-pane]').remove();'closed'`)
		b.waitFor("cleanup only disposes left", `String(!lr._transcript && rr._transcript===rs && rs.tracker===rt && rt.element.isConnected)`, "true")
		b.evaluate(`window.old=rt.element;window.fresh=old.cloneNode(true);document.body.dispatchEvent(new CustomEvent('htmx:beforeSwap',{detail:{target:old,shouldSwap:true}}));old.replaceWith(fresh);document.body.dispatchEvent(new CustomEvent('htmx:afterSwap',{detail:{target:fresh}}));'polled'`)
		b.waitFor("remaining runtime handles transcript replacement", `String(rs.tracker.element===fresh && rs.tracker.userScrolledUp)`, "true")
	})
}
