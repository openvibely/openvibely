package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
)

func TestBrowserComponent_KanbanScrollbarsClearCards(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "scrollbar-project", Name: "Scrollbar geometry"}
	var tasks []models.Task
	for _, lane := range []struct {
		category models.TaskCategory
		status   models.TaskStatus
	}{
		{models.CategoryBacklog, models.StatusPending},
		{models.CategoryCompleted, models.StatusCompleted},
		{models.CategoryActive, models.StatusRunning},
		{models.CategoryActive, models.StatusPending},
	} {
		for i := 0; i < 12; i++ {
			tasks = append(tasks, models.Task{ID: fmt.Sprintf("%s-%s-%d", lane.category, lane.status, i), ProjectID: project.ID, Title: "Scrollbar clearance", Prompt: "A card filling the available lane width", Category: lane.category, Status: lane.status})
		}
	}
	server := kanbanBoardFragment(t, &project, tasks)
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL, "kanban-scrollbar", func(b *composerFocusCDP) {
		b.waitFor("board ready", `String(document.querySelectorAll('#kanban-board .category-drop-zone').length===4)`, "true")
		for _, width := range []int{1500, 1101, 800, 500} {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
			b.evaluate(`document.documentElement.classList.add('task-list-collapsed'); 'ok'`)
			b.waitFor(fmt.Sprintf("scrollbar clearance at %dpx", width), `(function(){
    var zones=Array.from(document.querySelectorAll('#kanban-board .category-drop-zone'));
    for(var z of zones){
     var card=z.querySelector('[data-task-id]'),column=z.closest('.kanban-column');
     if(!card)return 'missing card';
     var zr=z.getBoundingClientRect(),cr=card.getBoundingClientRect(),outer=column.getBoundingClientRect(),style=getComputedStyle(column);
     var edge=outer.right-parseFloat(style.borderRightWidth);
     if(Math.abs(zr.right-edge)>1)return 'scrollport does not reach column edge';
     if(cr.right>zr.left+z.clientWidth)return 'scrollbar overlaps card';
     const action=card.querySelector('[data-kanban-menu-trigger]');
     if(!action)return 'missing card action';
     action.scrollIntoView({block:'center',inline:'nearest',behavior:'instant'});
     const a=action.getBoundingClientRect();
     if(!action.contains(document.elementFromPoint(a.left+a.width/2,a.top+a.height/2)))return 'card action obstructed';
     if(z.scrollWidth>z.clientWidth+1)return 'horizontal overflow';
     if(z.scrollHeight<=z.clientHeight)return 'fixture must overflow';
     z.scrollTop=80;
     if(z.scrollTop<1)return 'lane cannot scroll';
     z.scrollTop=0;
    }
    return 'ok';
   })()`, "ok")
		}
	})
}

func kanbanBoardFragment(t *testing.T, project *models.Project, tasks []models.Task) *httptest.Server {
	t.Helper()
	return fragmentFixture(t, templ.Join(fragmentLayoutElement(t, "style", ".sidebar-toggle-btn .panel-toggle-fill", ""), fragmentLayoutScript(t, "window.kanbanSelection = selectedTasks", ""), templ.Raw(`<main id="main-content" class="h-full p-6 overflow-y-auto overflow-x-hidden">`), TasksContent(project, tasks, nil, nil, "", ""), templ.Raw(`</main>`)), http.NotFoundHandler(), "kanban.js")
}
