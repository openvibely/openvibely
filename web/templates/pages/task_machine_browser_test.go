package pages

import (
	"fmt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/layout"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBrowserFunctional_TaskMachineTooltips(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><html><body><style>svg{width:14px;height:14px}.task-list-row{display:flex;gap:8px}</style>`)
		ctx := layout.WithTaskMachines(r.Context(), map[string]layout.TaskMachine{"0123456789abcdef": {Name: "oldmac", Kind: "laptop"}})
		_ = layout.TaskListPanelContent("__repo_group", []layout.TaskListGroup{{Label: "Active", Tasks: []models.Task{{ID: "a", ProjectID: "local", Title: "Local"}, {ID: "b", ProjectID: remoteid.ID("0123456789abcdef", "p"), Title: "Remote"}}}}).Render(ctx, w)
		_ = templateui.Tooltips().Render(ctx, w)
		fmt.Fprint(w, `</body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "machine-tooltip", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(!!window.openVibelyTooltip)`, "true")
		if got := b.evaluate(`String(document.querySelector('[data-task-list-row="a"] .task-machine-badge')===null)`); got != "true" {
			t.Fatal("local tasks should not have a machine badge")
		}
		b.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown',{key:'Tab',bubbles:true}));document.querySelector('[aria-label="oldmac"]').focus({preventScroll:true});document.querySelector('[aria-label="oldmac"]').dispatchEvent(new FocusEvent('focusin',{bubbles:true}));'focus'`)
		b.waitFor("remote focus tooltip", `String(!document.getElementById('ov-shared-tooltip').hidden&&document.getElementById('ov-shared-tooltip').textContent==='oldmac')`, "true")
		b.evaluate(`document.querySelector('[aria-label="oldmac"]').blur();window.openVibelyTooltip.close();document.querySelector('[aria-label="oldmac"]').dispatchEvent(new PointerEvent('pointerover',{bubbles:true}));'hover'`)
		b.waitFor("remote hover tooltip", `String(!document.getElementById('ov-shared-tooltip').hidden&&document.getElementById('ov-shared-tooltip').textContent==='oldmac')`, "true")
		b.waitFor("no local machine badge", `String(document.querySelector('[aria-label="Local"]') === null)`, "true")
	})
}

func TestBrowserFunctional_TaskArchiveDuplicateServers(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><html><body>`)
		machines := map[string]layout.TaskMachine{
			"1111111111111111": {Name: "Mac Mini", Host: "192.168.1.10"},
			"2222222222222222": {Name: "Mac Mini", Host: "192.168.1.20"},
		}
		ctx := layout.WithTaskMachines(r.Context(), machines)
		now := time.Now()
		var tasks []models.Task
		for id := range machines {
			project := remoteid.ID(id, "project")
			tasks = append(tasks, models.Task{ID: remoteid.ID(id, "archive"), ProjectID: project, ArchivedAt: &now}, models.Task{ID: remoteid.ID(id, "trash"), ProjectID: project, TrashedAt: &now})
		}
		_ = templateui.MenuStyles().Render(ctx, w)
		_ = TaskArchiveContent(&models.Project{ID: models.AllProjectsID}, tasks, false, nil).Render(ctx, w)
		fmt.Fprint(w, `</body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "archive-duplicate-servers", func(b *composerFocusCDP) {
		b.waitFor("filters ready", `String(!!document.querySelector('[data-task-archive]')?.archiveControls)`, "true")
		got := b.evaluate(`(() => {
			const q = selector => document.querySelector(selector), shell = q('[data-archive-shell]');
			for (const view of ['archive','trash']) {
				shell.showArchive(new URL('/tasks/archive?project_id='+shell.dataset.archiveShell+'&view='+view,location.href));
				const field = q('#archive-server');
				if (Array.from(field.options,o=>o.text).join('|') !== 'All servers|Mac Mini (192.168.1.10)|Mac Mini (192.168.1.20)') return view+' labels';
				field.value = '2222222222222222';
				field.dispatchEvent(new Event('change',{bubbles:true}));
				q('[data-check=all]').click();
				const selected = Array.from(document.querySelectorAll('tbody input:checked'), x=>x.closest('tr').dataset.id);
				if (selected.join() !== 'r-2222222222222222-'+view) return view+' selected '+selected.join();
			}
			q('[data-act=purge]').click();
			return q('dialog[open] h3').textContent;
		})()`)
		if got != "Delete 1 task forever?" {
			t.Fatal(got)
		}
	})
}
