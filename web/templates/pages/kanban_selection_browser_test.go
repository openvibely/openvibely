package pages

import (
	"net/http"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserComponent_KanbanSelectedCardsUseThemeTextBorder(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	tasks := []models.Task{}
	for i, title := range []string{"One", "Two", "Three", "Four"} {
		tasks = append(tasks, models.Task{ID: "t" + string(rune('a'+i)), Title: title, Prompt: "Description text here", Status: models.StatusCompleted, Category: models.CategoryBacklog})
	}
	content := templ.Join(fragmentThemeController(t), fragmentLayoutScript(t, "window.kanbanSelection = selectedTasks", ""),
		templ.Raw(`<style>*,*::before{transition:none!important}</style><div id="kanban-selection-fixture" style="width:520px;height:700px;padding:20px" class="bg-base-100"><div id="kanban-board">`),
		components.KanbanColumn(tasks, "p1", models.CategoryBacklog, "", "", nil, nil), templ.Raw(`</div></div>`))
	server := fragmentFixture(t, content, http.NotFoundHandler(), "kanban.js")
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL, "kanban-selection", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(!!(window.openVibelyThemes && window.kanbanToggleCard && document.querySelector('#kanban-selection-fixture .card')))`, "true")
		for _, theme := range []string{"openvibely-light", "github-light", "openvibely-dark"} {
			b.evaluate(`window.openVibelyThemes.apply('` + theme + `'); 'ok'`)
			b.waitFor("applied "+theme, `document.documentElement.getAttribute('data-color-theme')`, theme)
			b.evaluate(`if (window.kanbanClearSelection) window.kanbanClearSelection(); var ins=document.querySelectorAll('#kanban-selection-fixture [data-kanban-checkbox] input'); [0,1,2].forEach(function(i){ ins[i].checked=true; window.kanbanToggleCard(ins[i]); }); 'ok'`)
			b.waitFor(theme+" selected controls replace delete", `(()=>{const cards=[...document.querySelectorAll('.task-selected')];return String(cards.length===3 && cards.every(c=>c.querySelector('[data-kanban-checkbox] input').checkVisibility() && !c.querySelector('[aria-label="Delete task"]').checkVisibility() && parseFloat(getComputedStyle(c).borderTopWidth)>0))})()`, "true")
			b.waitFor(theme+" unselected card shows delete instead of checkbox", `(function(){var un=document.querySelector('#kanban-selection-fixture [data-task-id="td"].card'); var box=un.querySelector('[data-kanban-checkbox]'), x=un.querySelector('[aria-label="Delete task"]'); return getComputedStyle(box).display==='none' && getComputedStyle(x).display!=='none' ? 'ok' : JSON.stringify([getComputedStyle(box).display, getComputedStyle(x).display]);})()`, "ok")
			b.waitFor(theme+" unselected card keeps normal border", `(function(){var sel=document.querySelector('#kanban-selection-fixture .task-selected'), un=document.querySelector('#kanban-selection-fixture [data-task-id="td"].card'); return un && !un.classList.contains('task-selected') && getComputedStyle(un).borderTopColor !== getComputedStyle(sel).borderTopColor ? 'ok' : 'same';})()`, "ok")
		}
	})
}
