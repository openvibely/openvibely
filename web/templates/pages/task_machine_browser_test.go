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

func TestBrowserFunctional_TaskArchiveRemoteFilters(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><html><meta charset="utf-8"><body>`)
		machines := map[string]layout.TaskMachine{
			"1111111111111111": {Name: "Mac Mini", Host: "192.168.1.10"},
			"2222222222222222": {Name: "Mac Mini", Host: "192.168.1.20"},
		}
		ctx := layout.WithTaskMachines(r.Context(), machines)
		now := time.Now()
		var tasks []models.Task
		for id := range machines {
			project := remoteid.ID(id, "project")
			tasks = append(tasks, models.Task{ID: remoteid.ID(id, "archive"), Title: "Archive example", ProjectID: project, ArchivedAt: &now}, models.Task{ID: remoteid.ID(id, "trash"), Title: "Trash example", ProjectID: project, TrashedAt: &now})
		}
		_ = templateui.MenuStyles().Render(ctx, w)
		_ = TaskArchiveContent(&models.Project{ID: models.AllProjectsID}, tasks, false).Render(ctx, w)
		fmt.Fprint(w, `</body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "archive-duplicate-servers", func(b *composerFocusCDP) {
		b.waitFor("filters ready", `String(!!document.querySelector('[data-task-archive]')?.archiveControls)`, "true")
		if got := b.evaluate(`(() => {
			const q = selector => document.querySelector(selector), shell = q('[data-archive-shell]');
			const switchTo = view => shell.showArchive(new URL('/tasks/archive?project_id='+shell.dataset.archiveShell+'&view='+view,location.href));
			const notify = options => window.dispatchEvent(new CustomEvent('openvibely-project-catalog-updated',{detail:{options}}));
			const names = () => Array.from(q('#archive-project').options,o=>o.text).join('|');
			if (names() !== 'All projects' || q('td[data-col=project]').textContent !== '—') return names() + q('td[data-col=project]').outerHTML;
			const first = new Option('Website','r-1111111111111111-project');
			const second = new Option('Website','r-2222222222222222-project');
			const search = q('[data-kanban-search-input]');
			search.value = 'example';
			search.dispatchEvent(new Event('input'));
			q('[data-filters]').click();
			notify([first]);
			if (search.value !== 'example' || !q('#archive-filters').matches(':popover-open')) return 'search or popup reset';
			switchTo('trash');
			if (names() !== 'All projects|Website') return 'inactive tab';
			const field = q('#archive-project');
			field.value = first.value;
			field.dispatchEvent(new Event('change',{bubbles:true}));
			q('[data-sort=project]').click();
			q('[data-check=all]').click();
			notify([first,second]);
			if (field.value !== first.value || names() !== 'All projects|Website · Mac Mini (192.168.1.10)|Website · Mac Mini (192.168.1.20)') return 'project filter';
			if (q('tbody input:checked')?.closest('tr').dataset.id !== 'r-1111111111111111-trash' || q('[data-act=purge]').disabled) return 'selection';
			if (q('tbody [data-col=project]').textContent !== field.selectedOptions[0].text || document.querySelectorAll('tbody tr:not([hidden])').length !== 1) return 'project scope';
			field.value = '';
			field.dispatchEvent(new Event('change',{bubbles:true}));
			switchTo('archive');
			return names();
		})()`); got != "All projects|Website · Mac Mini (192.168.1.10)|Website · Mac Mini (192.168.1.20)" {
			t.Fatal(got)
		}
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

func TestBrowserFunctional_TaskArchiveDuplicateProjectNames(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><html><meta charset="utf-8"><body>`)
		projects := []models.Project{
			{ID: "a", Name: "Website", RepoPath: "/clients/apple/website"},
			{ID: "b", Name: "Website", RepoPath: `C:\clients\google\website`},
			{ID: "c", Name: "API"},
		}
		ctx := templateui.WithProjectNames(r.Context(), projects)
		now := time.Now()
		var tasks []models.Task
		for _, p := range projects {
			tasks = append(tasks, models.Task{ID: p.ID + "-archive", ProjectID: p.ID, ArchivedAt: &now}, models.Task{ID: p.ID + "-trash", ProjectID: p.ID, TrashedAt: &now})
		}
		_ = templateui.MenuStyles().Render(ctx, w)
		_ = TaskArchiveContent(&models.Project{ID: models.AllProjectsID}, tasks, false).Render(ctx, w)
		fmt.Fprint(w, `</body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "archive-duplicate-projects", func(b *composerFocusCDP) {
		b.waitFor("filters ready", `String(!!document.querySelector('[data-task-archive]')?.archiveControls)`, "true")
		got := b.evaluate(`(() => {
			const q = selector => document.querySelector(selector), shell = q('[data-archive-shell]');
			for (const view of ['archive','trash']) {
				shell.showArchive(new URL('/tasks/archive?project_id='+shell.dataset.archiveShell+'&view='+view,location.href));
				const field = q('#archive-project');
				const labels = Array.from(field.options,o=>o.text).join('|');
				if (labels !== 'All projects|API|Website (apple/website)|Website (google/website)') return labels;
				field.value = 'b';
				field.dispatchEvent(new Event('change',{bubbles:true}));
				q('[data-check=all]').click();
				const selected = Array.from(document.querySelectorAll('tbody input:checked'), x=>x.closest('tr').dataset.id);
				if (selected.join() !== 'b-'+view) return view+' selected '+selected.join();
			}
			q('[data-act=purge]').click();
			return q('dialog[open] h3').textContent;
		})()`)
		if got != "Delete 1 task forever?" {
			t.Fatal(got)
		}
	})
}

func TestBrowserFunctional_TaskArchiveDateRefresh(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().Truncate(time.Second)
		soon := now.Add(-13*24*time.Hour + 30*time.Second)
		due := now.Add(-14*24*time.Hour + 30*time.Second)
		leaving := now.Add(-3*24*time.Hour + 30*time.Second)
		tasks := []models.Task{
			{ID: "leaving", Title: "Gamma", TrashedAt: &leaving},
			{ID: "remaining", Title: "Delta", TrashedAt: &now},
			{ID: "soon", Title: "Alpha", TrashedAt: &soon},
			{ID: "due", Title: "Beta", TrashedAt: &due},
			{ID: "archive", Title: "Archived", ArchivedAt: &now},
		}
		fmt.Fprintf(w, `<!doctype html><html><body><script>
		let clock = %d, tick;
		Date.now = () => clock;
		window.setInterval = (callback,ms) => { if (ms === 60000) tick = callback; return 42; };
		window.clearInterval = id => { if (id === 42) tick = null; };
		</script>`, now.UnixMilli())
		_ = templateui.MenuStyles().Render(r.Context(), w)
		_ = TaskArchiveContent(&models.Project{ID: "p"}, tasks, true).Render(r.Context(), w)
		fmt.Fprint(w, `</body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "archive-date-refresh", func(b *composerFocusCDP) {
		b.waitFor("filters ready", `String(!!document.querySelector('[data-task-archive]')?.archiveControls)`, "true")
		got := b.evaluate(`(() => {
			const q = s => document.querySelector(s), shell = q('[data-archive-shell]');
			const soon = q('[data-id=soon]'), expiry = soon.querySelector('[data-expires]');
			const field = q('#archive-expires');
			const date = q('#archive-date'), trigger = q('[data-id=leaving] [data-more]'), menu = q('#archive-menu');
			date.value = '3';
			date.dispatchEvent(new Event('change',{bubbles:true}));
			trigger.click();
			if (!menu.matches(':popover-open')) return 'menu did not open';
			clock += 60000;
			tick();
			if (!q('[data-id=leaving]').hidden || menu.matches(':popover-open') || trigger.getAttribute('aria-expanded') !== 'false') return 'stale row menu';
			// Oldest first puts the expiring row above the menu's task.
			clock -= 60000;
			tick();
			q('[data-sort=date]').click();
			const remaining = q('[data-id=remaining] [data-more]');
			remaining.click();
			tick();
			if (!menu.matches(':popover-open')) return 'unchanged rows closed menu';
			const top = remaining.getBoundingClientRect().top;
			clock += 60000;
			tick();
			if (remaining.getBoundingClientRect().top >= top) return 'row did not move up';
			if (menu.matches(':popover-open') || remaining.getAttribute('aria-expanded') !== 'false') return 'misaligned row menu';
			remaining.click();
			q('[data-row-action=purge]').click();
			q('[data-confirm-purge]').click();
			if (q('[data-archive-request] input[name=task_id]')?.value !== 'remaining') return 'wrong purge target';

			clock -= 60000;
			date.value = '';
			field.value = '1';
			field.dispatchEvent(new Event('change',{bubbles:true}));
			q('[data-sort=task]').click();
			q('[data-check=all]').click();
			if (!soon.hidden || expiry.textContent !== '2 days') return 'initial deadline';
			clock += 60000;
			tick();
			if (soon.hidden || expiry.textContent !== '1 day' || !expiry.classList.contains('text-error')) return 'last day';
			if (q('[data-id=due] [data-expires]').textContent !== 'Due now') return 'due';
			if (!q('[data-check=due]').checked || q('[data-check=soon]').checked || !q('[data-check=all]').indeterminate) return 'selection changed';
			if (q('tbody tr') !== soon || q('[data-act=purge]').title !== 'Delete 1 selected task forever') return 'sort or bulk target';
			shell.showArchive(new URL('/tasks/archive?project_id=p',location.href));
			clock = new Date(clock-60000).setHours(24,0,0,0);
			tick();
			if (q('td[data-col=date]').textContent !== 'Yesterday') return 'midnight';
			shell.dispatchEvent(new CustomEvent('htmx:beforeCleanupElement',{detail:{elt:shell}}));
			return tick === null ? 'ok' : 'timer left active';
		})()`)
		if got != "ok" {
			t.Fatal(got)
		}
	})
}
