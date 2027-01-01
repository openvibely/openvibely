package pages

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_KanbanEmptyBoard(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "first", Name: "First"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/tasks" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := Tasks([]models.Project{project}, &project, nil, nil, nil, "", "").Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id=first", "kanban-empty", func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("board ready", `document.readyState === 'complete' && document.querySelector('[data-kanban-empty]') ? 'ready':'waiting'`, "ready")
		b.evaluate(`window.openVibelyThemes.apply('openvibely-dark'); 'ok'`)
		const state = `Array.from(document.querySelectorAll('[data-tasks-view] [aria-label="Add Task"], [data-kanban-empty] a, [data-kanban-drop-hint]')).filter(el=>el.getClientRects().length).map(el=>el.ariaLabel || el.closest('[data-kanban-drop-hint]')?.parentElement.dataset.category || el.textContent).join(',')`
		b.waitFor("single action", state, "New task")
		b.waitFor("focusable project link", `(() => {const a=document.querySelector('[data-kanban-empty] a'); a.focus(); return document.activeElement===a && a.tabIndex===0 ? a.getAttribute('href') : 'unfocused'})()`, "/tasks/new?project_id=first")
		b.evaluate(`document.querySelector('.category-drop-zone[data-category="backlog"]').append(document.querySelector('#live-task-card').content.cloneNode(true)); 'ok'`)
		b.waitFor("populated", state, "Add Task,active,completed")
		b.evaluate(`document.querySelector('.category-drop-zone[data-category="completed"]').append(document.querySelector('#kanban-board .card[data-task-id]')); 'ok'`)
		b.waitFor("last card moved", state, "Add Task,backlog,active")
		b.evaluate(`document.querySelector('#kanban-board .card[data-task-id]').remove(); 'ok'`)
		b.waitFor("last card removed", state, "New task")
	})
}
