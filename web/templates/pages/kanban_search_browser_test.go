package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_KanbanHeaderSearch(t *testing.T) {
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) { testKanbanHeaderSearch(t, width) })
	}
}

func testKanbanHeaderSearch(t *testing.T, width int) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "search-project", Name: "Search"}
	tasks := []models.Task{
		{ID: "alpha", Title: "Alpha login fix", Prompt: "repair oauth", ProjectID: project.ID, Category: models.CategoryBacklog, Status: models.StatusPending},
		{ID: "beta", Title: "Beta docs", Prompt: "write guide", ProjectID: project.ID, Category: models.CategoryBacklog, Status: models.StatusPending},
		{ID: "gamma", Title: "Gamma", Prompt: "OAuth refresh", ProjectID: project.ID, Category: models.CategoryCompleted, Status: models.StatusCompleted},
		{ID: "delta", Title: "Delta", ProjectID: project.ID, Category: models.CategoryActive, Status: models.StatusRunning},
		{ID: "epsilon", Title: "Epsilon", ProjectID: project.ID, Category: models.CategoryActive, Status: models.StatusQueued},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		var out bytes.Buffer
		switch r.URL.Path {
		case "/tasks":
			_ = Tasks([]models.Project{project}, &project, tasks, nil, nil, "created_desc", "completed_desc").Render(context.Background(), &out)
		case "/other":
			out.WriteString(`<!doctype html><html><body><main id="main-content" hx-history-elt><h2>Other</h2></main></body></html>`)
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, out.String())
	}))
	defer server.Close()

	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id="+project.ID, fmt.Sprintf("kanban-search-%d", width), func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 900, "deviceScaleFactor": 1, "mobile": width < 640}, nil)
		b.waitFor("search ready", `document.readyState === 'complete' && window.kanbanRefresh && document.querySelector('[data-kanban-search]') ? 'ready' : 'waiting'`, "ready")
		check := func(label, expression string) {
			t.Helper()
			if got := b.evaluate(`String(` + expression + `)`); got != "true" {
				t.Fatalf("%s: %s evaluated to %s", label, expression, got)
			}
		}
		const (
			search = `document.querySelector('[data-kanban-search]')`
			input  = `document.querySelector('[data-kanban-search-input]')`
			toggle = `document.querySelector('[data-kanban-search-toggle]')`
		)
		visible := `Array.from(document.querySelectorAll('#kanban-board .card[data-task-id]')).filter(c => !c.hidden).map(c => c.dataset.taskId).sort().join(',')`
		count := func(col string) string {
			return `document.querySelector('[data-kanban-category="` + col + `"] [data-kanban-count]').textContent.trim()`
		}
		noResults := func(col string) string {
			return `!document.querySelector('[data-kanban-category="` + col + `"] [data-kanban-no-results]').hidden`
		}
		width := func(expr string) string { return expr + `.getBoundingClientRect().width` }
		queued := `getComputedStyle(document.querySelector('.kanban-queue')).display !== 'none'`

		check("Archive sits between search and Add Task", `!!document.querySelector('[data-kanban-search] + [aria-label="Archive"] + [aria-label="Add Task"]')`)
		check("collapsed by default", search+`.dataset.open === 'false' && `+width(search)+` <= 33`)
		check("Active count has refresh hook", count("active")+` === '2'`)
		addTask := `document.querySelector('[aria-label="Add Task"]')`
		b.evaluate(`(window.__iconColor = getComputedStyle(` + toggle + `).color, 'ok')`)
		b.click(`[data-kanban-search-toggle]`)
		check("click opens and focuses input", search+`.dataset.open === 'true' && document.activeElement === `+input)
		check("clear button hidden while empty", `document.querySelector('[data-kanban-search-clear]').getClientRects().length === 0`)
		b.waitFor("open animation", `String(`+width(search)+` > 100)`, "true")
		check("open box stays inside header", search+`.getBoundingClientRect().left >= document.querySelector('[data-page-header] h2').getBoundingClientRect().right`)
		b.waitFor("open animation settles", `String(`+search+`.getAnimations().length === 0)`, "true")

		if b.evaluate(`String(window.innerWidth < 640)`) == "true" {
			check("phone input uses 16px text so iOS does not zoom", `getComputedStyle(`+input+`).fontSize === '16px'`)
		}
		check("Add Task stays on screen", addTask+`.getBoundingClientRect().right <= window.innerWidth`)

		// Check the input handler in one browser task, without a timing threshold.
		check("small boards filter immediately after composition", `(() => {
			const field = `+input+`;
			field.value = 'login';
			field.dispatchEvent(new InputEvent('input', {bubbles:true, isComposing:true}));
			if (`+visible+` !== 'alpha,beta,delta,epsilon,gamma') return false;
			window.kanbanSelection.add('alpha');
			field.dispatchEvent(new InputEvent('input', {bubbles:true}));
			return `+visible+` === 'alpha' && window.kanbanSelection.size === 0;
		})()`)
		b.click(`[data-kanban-search-clear]`)
		b.typeText("oauth")
		b.waitFor("title and prompt filter", visible, "alpha,gamma")
		check("status announces matches", `document.querySelector('[data-kanban-search-status]').textContent === '2 tasks match'`)
		check("backlog count", count("backlog")+` === '1'`)
		check("Active count follows search", count("active")+` === '0'`)
		check("empty Queued section hidden", `!(`+queued+`)`)
		check("Active shows no results", noResults("active"))
		check("Active drop hint hidden while no results", `document.querySelector('[data-kanban-category="active"] [data-kanban-drop-hint]') === null || document.querySelector('[data-kanban-category="active"] [data-kanban-drop-hint]').hidden`)
		check("Backlog has matches", `!(`+noResults("backlog")+`)`)

		b.click(`[data-page-header] h2`)
		check("click elsewhere keeps box open with text", search+`.dataset.open === 'true' && `+input+`.value === 'oauth' && `+visible+` === 'alpha,gamma'`)
		check("icon keeps its colour while a search is applied", `getComputedStyle(`+toggle+`).color === window.__iconColor`)
		b.click(`[data-kanban-search-toggle]`)
		check("icon click keeps box open with text and focuses input", search+`.dataset.open === 'true' && `+toggle+`.getAttribute('aria-expanded') === 'true' && document.activeElement === `+input)
		// iOS Safari keeps focus on the input when blank space is tapped; simulate a press that does not move focus.
		b.evaluate(`(document.querySelector('[data-page-header] h2').dispatchEvent(new PointerEvent('pointerdown', {bubbles:true})), 'ok')`)
		check("outside press keeps box open with text", search+`.dataset.open === 'true'`)

		clearBtn := `document.querySelector('[data-kanban-search-clear]')`
		check("clear button visible with text", clearBtn+`.getClientRects().length > 0`)
		check("clear button inside open box", clearBtn+`.getBoundingClientRect().right <= `+search+`.getBoundingClientRect().right`)
		b.evaluate(`(window.kanbanSelection.add('alpha'), window.kanbanRefresh(), 'ok')`)
		b.click(`[data-kanban-search-clear]`)
		check("clear button empties search and refilters at once", input+`.value === '' && `+visible+` === 'alpha,beta,delta,epsilon,gamma'`)
		check("clear button keeps selection", `window.kanbanSelection.has('alpha')`)
		b.evaluate(`(window.kanbanClearSelection(), window.kanbanRefresh(), 'ok')`)
		check("clear button keeps box open and focuses input", search+`.dataset.open === 'true' && document.activeElement === `+input)
		check("clear button hidden when empty", clearBtn+`.getClientRects().length === 0`)
		b.click(`[data-page-header] h2`)
		check("real click elsewhere collapses empty box", search+`.dataset.open === 'false'`)
		b.waitFor("close animation", `String(`+width(search)+` <= 33)`, "true")
		b.click(`[data-kanban-search-toggle]`)
		check("reopens", search+`.dataset.open === 'true' && document.activeElement === `+input)
		b.click(`[data-kanban-search-toggle]`)
		check("icon click collapses empty box", search+`.dataset.open === 'false' && `+toggle+`.getAttribute('aria-expanded') === 'false' && document.activeElement === `+toggle)
		b.waitFor("icon collapse animation", `String(`+width(search)+` <= 33)`, "true")
		b.click(`[data-kanban-search-toggle]`)
		b.evaluate(`(document.querySelector('[data-page-header] h2').dispatchEvent(new PointerEvent('pointerdown', {bubbles:true})), 'ok')`)
		check("outside press collapses empty box without focus change", search+`.dataset.open === 'false' && document.activeElement !== `+input)

		b.click(`[data-kanban-search-toggle]`)
		b.typeText("oauth")
		b.waitFor("re-filter", visible, "alpha,gamma")
		check("no-results sits inside In Progress", `!!document.querySelector('[data-drop-type="status"][data-status="running"] > [data-kanban-no-results]')`)
		check("native clear button hidden", `Array.from(document.styleSheets).some(sheet => { try { return Array.from(sheet.cssRules).some(rule => (rule.selectorText || '').includes('kanban-search-input::-webkit-search-cancel-button')); } catch (_) { return false; } })`)

		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		check("Escape clears and collapses", search+`.dataset.open === 'false' && `+input+`.value === '' && `+visible+` === 'alpha,beta,delta,epsilon,gamma'`)
		check("Escape returns focus to icon", `document.activeElement === `+toggle)
		check("counts restored", count("active")+` === '2' && `+count("backlog")+` === '2'`)
		check("Queued restored", queued)
		check("no-results hidden", `!(`+noResults("active")+`)`)
		check("status cleared", `document.querySelector('[data-kanban-search-status]').textContent === ''`)

		// Exercise a real pointer: a synthetic click cannot catch hover overriding selection.
		b.click(`[data-kanban-menu-key="column-backlog"] > button`)
		b.waitFor("column menu positioned", `String(!document.querySelector('[data-kanban-menu-positioning]'))`, "true")
		b.click(`[data-kanban-menu-key="column-backlog"] > ul > li.group > button`)
		b.click(`[data-menu-submenu-portaled] > li > button:has([data-filter-count="tag"])`)
		const tagPanel = `[data-menu-submenu-portaled][data-filter-panel="tag"]`
		b.click(tagPanel + ` [data-value="bug"]`)
		b.click(tagPanel + ` [data-value="feature"]`)
		check("hover preserves the selected tag color", `(() => {
			const panel = document.querySelector('`+tagPanel+`');
			const [bug, feature] = panel.querySelectorAll('[aria-pressed="true"]');
			return feature.matches(':hover') && getComputedStyle(bug).backgroundColor !== 'rgba(0, 0, 0, 0)' &&
				getComputedStyle(bug).backgroundColor === getComputedStyle(feature).backgroundColor;
		})()`)
		b.evaluate(`(window.closeKanbanMenu(null, false), document.querySelector('[data-kanban-category="backlog"] [data-kanban-clear]').click(), 'ok')`)

		b.evaluate(`(document.querySelector('[data-kanban-filter="priority"][data-value="1"][data-column="backlog"]').click(), 'ok')`)
		check("filter-only hides every backlog card", count("backlog")+` === '0'`)
		check("filter-only shows no results", noResults("backlog"))
		b.evaluate(`(document.querySelector('[data-kanban-category="backlog"] [data-kanban-clear]').click(), 'ok')`)
		check("clearing filters hides no results", `!(`+noResults("backlog")+`) && `+count("backlog")+` === '2'`)

		b.click(`[data-kanban-search-toggle]`)
		b.typeText("epsilon")
		b.waitFor("queued-only match", visible, "epsilon")
		check("Queued shown for its match", queued)
		check("In Progress explains its empty area", noResults("active"))
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		check("Escape clears queued-only search", `!(`+noResults("active")+`)`)

		b.click(`[data-kanban-search-toggle]`)
		b.typeText("zzz")
		b.waitFor("debounced no results", `String(`+noResults("backlog")+` && `+noResults("completed")+` && `+noResults("active")+`)`, "true")
		check("status announces no results", `document.querySelector('[data-kanban-search-status]').textContent === 'No matching tasks'`)

		b.evaluate(`(function(){var a=document.createElement('a');a.id='nav-other';a.textContent='Other';a.setAttribute('hx-get','/other');a.setAttribute('hx-target','#main-content');a.setAttribute('hx-select','#main-content');a.setAttribute('hx-swap','outerHTML');a.setAttribute('hx-push-url','true');document.querySelector('[data-page-header]').appendChild(a);htmx.process(a);a.click();return 'ok';})()`)
		b.waitFor("navigated away", `location.pathname`, "/other")
		b.evaluate(`(history.back(), 'ok')`)
		b.waitFor("restored from history", `String(!!document.querySelector('#kanban-board'))`, "true")
		b.waitFor("history restore resyncs filter", visible, "alpha,beta,delta,epsilon,gamma")
		check("restored search is collapsed and inactive", search+`.dataset.open === 'false' && `+input+`.value === ''`)
		check("restored no-results hidden", `!(`+noResults("backlog")+`)`)

		b.evaluate(`(document.getElementById('task-delta').remove(), window.kanbanRefresh(), 'ok')`)
		b.click(`[data-kanban-search-toggle]`)
		b.typeText("beta")
		b.waitFor("nothing running, queued hidden", visible, "beta")
		check("In Progress shows no results when nothing is running", noResults("active"))
		check("In Progress drop hint hidden", `Array.from(document.querySelectorAll('[data-kanban-category="active"] [data-kanban-drop-hint]')).every(h => h.hidden)`)
	})
}

// Exercise the responsive header separately from history restoration.
func TestBrowserComponent_KanbanHeaderLayout(t *testing.T) {
	project := models.Project{ID: "layout", Name: "Header"}
	tasks := []models.Task{{ID: "example", Title: "Example", ProjectID: project.ID, Category: models.CategoryBacklog, Status: models.StatusPending}}
	server := kanbanBoardFragment(t, &project, tasks)
	defer server.Close()
	runFragmentCDP(t, chatNavigationChromePath(t), server.URL, "board-header", func(b *composerFocusCDP) {
		// Otherwise mobile emulation uses the default 980px layout viewport.
		b.evaluate(`const viewport=document.createElement('meta');viewport.name='viewport';viewport.content='width=device-width';document.head.append(viewport);'ready'`)
		for _, viewport := range []int{1280, 390} {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": viewport, "height": 900, "deviceScaleFactor": 1, "mobile": viewport < 640}, nil)
			check := func(label, expression string) {
				t.Helper()
				if got := b.evaluate(`String(` + expression + `)`); got != "true" {
					t.Fatalf("%s: %s evaluated to %s", label, expression, got)
				}
			}
			const (
				search = `document.querySelector('[data-kanban-search]')`
				toggle = `document.querySelector('[data-kanban-search-toggle]')`
			)

			addTask := `document.querySelector('[aria-label="Add Task"]')`
			width := func(expr string) string { return expr + `.getBoundingClientRect().width` }
			check("collapsed header stays 48px tall", `document.querySelector('[data-page-header]').getBoundingClientRect().height === 48`)
			park := func() {
				var px, py int
				if _, err := fmt.Sscan(b.evaluate(`(() => { for (let y = innerHeight - 5; y > 0; y -= 20) for (let x = 5; x < innerWidth; x += 20) { const el = document.elementFromPoint(x, y); if (el && !el.closest('button, a, input, [data-kanban-search], .sidebar-toggle-btn')) return x + ' ' + y } return '' })()`), &px, &py); err != nil {
					t.Fatalf("no empty spot to park the pointer: %v", err)
				}
				b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": px, "y": py}, nil)
			}
			park()
			b.waitFor("buttons at rest", `getComputedStyle(`+toggle+`).backgroundColor === "rgba(0, 0, 0, 0)" && getComputedStyle(`+addTask+`).backgroundColor === "rgba(0, 0, 0, 0)" ? 'rest' : 'hover'`, "rest")
			for _, btn := range []string{toggle, addTask} {
				check("action button uses resting icon opacity", `(() => { const s = getComputedStyle(`+btn+`), r = `+btn+`.getBoundingClientRect(); return `+btn+`.classList.contains('sidebar-toggle-btn') && r.width === 32 && r.height === 32 && s.borderTopLeftRadius === '8px' && s.opacity === "0.75" && s.transitionDuration === "0s" && `+btn+`.querySelector('svg').getBoundingClientRect().width === 20 })()`)
			}
			for _, sel := range []string{`[data-kanban-search-toggle]`, `[aria-label="Add Task"]`} {
				b.evaluate(`(window.__r = document.querySelector('` + sel + `').getBoundingClientRect(), "ok")`)
				var x, y int
				fmt.Sscan(b.evaluate(`String(Math.round(window.__r.left + 16))`), &x)
				fmt.Sscan(b.evaluate(`String(Math.round(window.__r.top + 16))`), &y)
				b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y}, nil)
				b.waitFor("hover shows grey", `(() => { const s = getComputedStyle(document.querySelector('`+sel+`')); return s.opacity === '1' && s.backgroundColor !== 'rgba(0, 0, 0, 0)' ? 'hover' : 'rest' })()`, "hover")
				park()
			}
			check("hover styles only on mouse devices", `(() => { const hovers = []; for (const sh of document.styleSheets) { let rules; try { rules = sh.cssRules } catch (e) { continue } const walk = (rs, media) => { for (const r of rs) { if (r.cssRules && r.media) walk(r.cssRules, r.media.mediaText); else if (r.selectorText && /(sidebar-toggle-btn|kanban-search-clear):hover/.test(r.selectorText) && !/opened|data-open/.test(r.selectorText)) hovers.push(media) } }; walk(rules, "") } return hovers.length >= 2 && hovers.every(m => m.includes("hover: hover")) })()`)
			check("collapsed box has rounded corners", `getComputedStyle(`+search+`).borderTopLeftRadius === '8px'`)
			archive := search + `.nextElementSibling`
			check("Archive and Add Task 2px apart", `Math.round(`+addTask+`.getBoundingClientRect().left - `+archive+`.getBoundingClientRect().right) === 2`)
			check("search and Archive 2px apart", `Math.round(`+archive+`.getBoundingClientRect().left - `+search+`.getBoundingClientRect().right) === 2`)

			b.click(`[data-kanban-search-toggle]`)
			b.waitFor("search opened", `String(`+width(search)+`>100 && `+search+`.getAnimations().length===0)`, "true")
			check("expanded search uses card corners", `getComputedStyle(`+search+`).borderTopLeftRadius === getComputedStyle(document.querySelector("#kanban-board .card")).borderTopLeftRadius`)
			check("expanded search fits 48px header", `(() => { const h = document.querySelector('[data-page-header]').getBoundingClientRect(), r = `+search+`.getBoundingClientRect(); return h.height === 48 && r.height === 38 && r.top - h.top === 5 && h.bottom - r.bottom === 5 })()`)
			if viewport < 640 {
				check("phone box fills free header space", `document.querySelector('[data-page-header] h2').getBoundingClientRect().right + 12 + 1 >= `+search+`.getBoundingClientRect().left`)
			} else {
				check("desktop box is 16rem", width(search)+` === 256`)
			}
			b.click(`[data-kanban-search-toggle]`)
			b.waitFor("search collapsed", `String(`+width(search)+`<=33 && `+search+`.getAnimations().length===0)`, "true")
		}
	})
}

func TestBrowserFunctional_KanbanSearchAfterSettings(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var entryFailures atomic.Int32
	var failures atomic.Int32
	var updated atomic.Bool
	projects := []models.Project{{ID: "first", Name: "First"}, {ID: "second", Name: "Second"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/agents":
			if entryFailures.Load() > 0 {
				entryFailures.Add(-1)
				http.Error(w, "Unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `<div id="agents-container">Agents</div>`)
		case "/tasks":
			project := projects[0]
			if r.URL.Query().Get("project_id") == "second" {
				project = projects[1]
			}
			tasks := []models.Task{
				{ID: "login", Title: "Login page", ProjectID: project.ID, Category: models.CategoryBacklog, Status: models.StatusPending},
				{ID: "docs", Title: "Docs", ProjectID: project.ID, Category: models.CategoryBacklog, Status: models.StatusPending},
			}
			if r.Header.Get("HX-Request") == "true" {
				if failures.Load() > 0 {
					failures.Add(-1)
					http.Error(w, "Unavailable", http.StatusServiceUnavailable)
					return
				}
				if !updated.Load() {
					tasks[0].Title = "Profile page"
					tasks[1].Title = "Login docs"
				}
				_ = TasksContent(&project, tasks, nil, nil, "", "").Render(r.Context(), w)
			} else {
				_ = Tasks(projects, &project, tasks, nil, nil, "", "").Render(r.Context(), w)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id=first", "settings-board-search", func(b *composerFocusCDP) {
		const visible = `Array.from(document.querySelectorAll('#kanban-board .card[data-task-id]')).filter(c=>!c.hidden).map(c=>c.dataset.taskId).sort().join(',')`
		b.waitFor("board ready", `String(document.readyState==='complete' && !!window.kanbanRefresh)`, "true")
		b.evaluate(`document.querySelector('[data-kanban-search-toggle]').click();const input=document.getElementById('kanban-search-input');input.value='login';input.dispatchEvent(new Event('input',{bubbles:true}));'search'`)
		b.waitFor("initial matches", visible, "login")
		openSettings := func() {
			b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings'`)
			b.waitFor("settings ready", `String(!!document.querySelector('#settings-retained-workspace #tasks-page') && !!document.getElementById('agents-container') && !document.querySelector('.htmx-settling'))`, "true")
		}
		openSettings()
		b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
		b.waitFor("fresh board", `String(!document.getElementById('settings-retained-workspace') && !!document.querySelector('#kanban-board [data-task-title="Login docs"]') && !document.querySelector('.htmx-settling'))`, "true")
		b.waitFor("updated matches", visible, "docs")
		b.waitFor("search expanded", `String(document.getElementById('kanban-search-input').value==='login' && document.querySelector('[data-kanban-search-toggle]').getAttribute('aria-expanded')==='true')`, "true")
		openSettings()
		b.evaluate(`history.back();'browser back'`)
		b.waitFor("browser Back restores search", `String(!document.getElementById('settings-retained-workspace') && document.getElementById('kanban-search-input')?.value==='login' && !document.querySelector('.htmx-settling'))`, "true")
		b.waitFor("browser Back applies search", visible, "docs")
		retry := func() {
			b.waitFor("failed board return", `String(!document.querySelector('.htmx-settling') && !!document.querySelector('[data-page-load-error] button:enabled'))`, "true")
			b.evaluate(`window.previousError=document.querySelector('[data-page-load-error]');window.previousError.querySelector('button').click();'retry'`)
			b.waitFor("retry replaced error", `String(!window.previousError.isConnected)`, "true")
		}
		entryFailures.Store(2)
		b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings'`)
		retry()
		retry()
		b.waitFor("Settings after failed entry", `String(!!document.getElementById('agents-container') && !document.querySelector('.htmx-settling'))`, "true")
		updated.Store(true)
		b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
		b.waitFor("fresh board after failed entry", `String(!!document.querySelector('#kanban-board [data-task-title="Login page"]') && !document.querySelector('.htmx-settling'))`, "true")
		if got := b.evaluate(`document.getElementById('kanban-search-input').value`); got != "login" {
			t.Fatalf("search after Settings entry retries = %q, want login", got)
		}
		b.waitFor("search filters refreshed results", visible, "login")
		updated.Store(false)
		openSettings()
		failures.Store(2)
		b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
		// A dropped connection uses a direct error swap without HTMX request metadata.
		b.waitFor("initial board failure", `document.querySelector('[data-page-load-error] span')?.textContent || ''`, "HTTP 503")
		b.call("Network.enable", map[string]any{}, nil)
		b.call("Network.setBlockedURLs", map[string]any{"urls": []string{"*/tasks?project_id=first*"}}, nil)
		retry()
		b.waitFor("connection failure", `document.querySelector('[data-page-load-error] span')?.textContent || ''`, "Connection failed")
		b.call("Network.setBlockedURLs", map[string]any{"urls": []string{}}, nil)
		retry()
		b.waitFor("second board failure", `document.querySelector('[data-page-load-error] span')?.textContent || ''`, "HTTP 503")
		updated.Store(true)
		retry()
		b.waitFor("retried board restores search", `String(document.getElementById('kanban-search-input')?.value==='login' && !document.querySelector('.htmx-settling'))`, "true")
		b.waitFor("retried board applies search to fresh results", visible, "login")
		for _, action := range []string{"Settings Back", "browser Forward"} {
			openSettings()
			failures.Store(1)
			b.click(`#appearance-settings-nav [data-settings-back]`)
			b.waitFor("failed board return before history", `String(!!document.querySelector('[data-page-load-error]') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`history.back();'back to Settings'`)
			b.waitFor("Settings via history", `String(!!document.querySelector('#agents-container') && !document.querySelector('.htmx-settling'))`, "true")
			if action == "browser Forward" {
				b.evaluate(`history.forward();'forward'`)
			} else {
				b.click(`#appearance-settings-nav [data-settings-back]`)
			}
			b.waitFor("board via "+action, `String(!!document.querySelector('#tasks-page') && !document.querySelector('#settings-retained-workspace,.htmx-settling'))`, "true")
			if got := b.evaluate(`document.getElementById('kanban-search-input').value`); got != "login" {
				t.Fatalf("search after failed return and %s = %q, want login", action, got)
			}
			b.waitFor("filtered after "+action, visible, "login")
		}
		openSettings()
		failures.Store(1)
		b.evaluate(`window.dispatchEvent(new CustomEvent('openvibely-workspace-scope-changed',{detail:{projectID:'second'}}));document.querySelector('[data-settings-back]').click();'switch and return'`)
		retry()
		b.waitFor("different project", `String(!document.getElementById('settings-retained-workspace') && document.getElementById('tasks-page')?.dataset.projectId==='second' && !document.querySelector('.htmx-settling'))`, "true")
		b.waitFor("unfiltered board", visible, "docs,login")
		b.waitFor("empty search", `document.getElementById('kanban-search-input').value`, "")
	})
}
