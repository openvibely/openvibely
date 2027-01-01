package pages

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_DesktopSidebarAtNarrowWidths(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, desktop := range []bool{true, false} {
		t.Run(fmt.Sprint(desktop), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/wails/runtime.js" {
					w.Header().Set("Content-Type", "text/javascript")
					fmt.Fprint(w, `export const Window = {};`)
					return
				}
				if r.URL.Path != "/" {
					w.WriteHeader(204)
					return
				}
				w.Header().Set("Content-Type", "text/html")
				if err := layout.Base("Models", nil, "default").Render(layout.WithDesktopMode(context.Background(), desktop), w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL, "narrow-sidebar", func(b *composerFocusCDP) {
				// The sidebar can render before the scripts that initialize toast helpers.
				b.waitFor("sidebar and toast helpers ready", `String(document.readyState === 'complete' && !!document.getElementById('sidebar') && typeof window.showToast === 'function' && typeof window.syncToastContainerHost === 'function')`, "true")
				// The initial /api/system/update response clears the indicator on 204.
				b.waitFor("initial update check handled", `String(window.openVibelyCanManageUpdates === false)`, "true")
				b.evaluate(`window.railUpdate = {current_version:'1', distribution:'binary', staged:true, state:'available', release:{metadata:{version:'2'}, apply_supported:true}}; openVibelyHandleSystemUpdateSnapshot(railUpdate); 'ok'`)
				b.waitFor("update accessible label", `document.getElementById('alerts-nav-link').getAttribute('aria-label')`, "Alerts · Update available")
				b.evaluate(`document.querySelector('[data-system-update-dismiss]').click(); 'ok'`)
				b.waitFor("dismissal preserves indicator", `document.getElementById('alerts-nav-link').getAttribute('data-system-update-available')`, "true")
				b.evaluate(`document.dispatchEvent(new Event('openvibely:shell-frame-change')); 'ok'`)
				b.waitFor("rail tooltip preserves update state", `document.getElementById('alerts-nav-link').getAttribute('data-tip')`, "Alerts · Update available")
				b.waitFor("rail update dot visible", `String(document.querySelector('.sidebar-update-dot').getBoundingClientRect().width)`, "7")
				b.evaluate(`openVibelyHandleSystemUpdateSnapshot({...railUpdate, state:'waiting_for_idle'}); 'ok'`)
				b.waitFor("accepted update clears indicator", `document.getElementById('alerts-nav-link').getAttribute('data-system-update-available')`, "false")
				b.waitFor("accepted update restores tooltip", `document.getElementById('alerts-nav-link').getAttribute('data-tip')`, "Alerts")
				b.evaluate(`openVibelyHandleSystemUpdateSnapshot({...railUpdate, state:'failed'}); 'ok'`)
				b.waitFor("retry restores indicator", `document.getElementById('alerts-nav-link').getAttribute('data-system-update-available')`, "true")
				b.evaluate(`openVibelyHandleSystemUpdateSnapshot(null); 'ok'`)
				b.evaluate(`showToast('Title bar overlap regression', 'completed', '', {sticky:true}); 'ok'`)
				titlebarHeight := 47
				if desktop {
					titlebarHeight = 48
				}
				for _, width := range []int{800, 500, 1200} {
					b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 800, "deviceScaleFactor": 1, "mobile": false}, nil)
					wantMobile := !desktop && width < 1024
					gap := 16
					if width <= 640 {
						gap = 8
					}
					toastTop := gap
					if !wantMobile {
						toastTop += titlebarHeight
					}
					for _, modal := range []bool{false, true} {
						if modal {
							b.evaluate(`var toastDialog=document.createElement('dialog'); toastDialog.className='modal'; document.body.appendChild(toastDialog); toastDialog.showModal(); syncToastContainerHost(); 'ok'`)
						}
						b.waitFor("toast below visible title bar", `String(Math.round(document.querySelector('.toast-notification').getBoundingClientRect().top))`, fmt.Sprint(toastTop))
						if modal {
							b.evaluate(`toastDialog.close(); syncToastContainerHost(); toastDialog.remove(); 'ok'`)
						}
					}
					b.waitFor("mobile navbar visibility", `String(getComputedStyle(document.querySelector('.drawer-content > .navbar')).display !== 'none')`, fmt.Sprint(wantMobile))
					b.waitFor("sidebar visibility", `String(document.getElementById('sidebar').getBoundingClientRect().right > 0)`, fmt.Sprint(!wantMobile))
					b.waitFor("accessible label follows layout", `String(document.getElementById('alerts-nav-link').hasAttribute('aria-label'))`, fmt.Sprint(!wantMobile))
					b.evaluate(`openVibelyHandleSystemUpdateSnapshot(railUpdate); 'ok'`)
					b.waitFor("update snapshot respects layout", `String(document.getElementById('alerts-nav-link').getAttribute('aria-label'))`, map[bool]string{true: "null", false: "Alerts · Update available"}[wantMobile])
					if !wantMobile {
						b.waitFor("New frame uses the expected title bar height and 52px rail", `JSON.stringify([Math.round(document.getElementById('desktop-project-titlebar').getBoundingClientRect().height), Math.round(document.getElementById('sidebar').getBoundingClientRect().width), Math.round(document.querySelector('.drawer-content').getBoundingClientRect().left)])`, fmt.Sprintf(`[%d,52,52]`, titlebarHeight))
					}
					if !wantMobile {
						b.waitFor("expanded New task follows Search", `(() => {
							const search = document.getElementById('task-list-search-toggle').getBoundingClientRect();
							const add = document.getElementById('task-list-new').getBoundingClientRect();
							return String(search.width > 0 && add.width > 0 && add.left >= search.right && add.left - search.right <= 4);
						})()`, "true")
						b.evaluate(`document.getElementById('task-list-toggle').click(); 'ok'`)
						b.waitFor("task list collapsed", `String(document.documentElement.classList.contains('task-list-collapsed') && !document.getElementById('task-list-panel').getClientRects().length)`, "true")
						b.waitFor("collapsed New task is clickable beside the toggle", `(() => {
							const link = document.getElementById('task-list-new');
							const {x, y, width, height} = link.getBoundingClientRect();
							return String(!document.getElementById('task-list-search-toggle').getClientRects().length &&
								x >= document.getElementById('task-list-toggle').getBoundingClientRect().right &&
								link.contains(document.elementFromPoint(x + width/2, y + height/2)));
						})()`, "true")
						if desktop {
							b.waitFor("linux native controls geometry across left insets", `(()=>{const root=document.documentElement,bar=document.getElementById('desktop-project-titlebar'),header=document.getElementById('task-list-header'),prevPlatform=bar.dataset.platform;bar.dataset.platform='linux';root.setAttribute('data-native-linux-controls','');const out=[0,48,110].map(inset=>{root.style.setProperty('--native-controls-left',inset+'px');return [Math.round(header.getBoundingClientRect().left),Math.round(parseFloat(getComputedStyle(bar).paddingLeft))];});root.removeAttribute('data-native-linux-controls');root.style.removeProperty('--native-controls-left');bar.dataset.platform=prevPlatform;return JSON.stringify(out);})()`, `[[10,88],[56,132],[118,194]]`)
						}
						b.evaluate(`document.getElementById('task-list-toggle').click(); 'ok'`)
						b.waitFor("task list restored", `String(!document.documentElement.classList.contains('task-list-collapsed') && !!document.getElementById('task-list-panel').getClientRects().length)`, "true")
					}
				}
			})
		})
	}
}

func TestBrowserFunctional_SidebarHighlightFollowsNavigationBeforeSettle(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/tasks" && r.URL.Path != "/automations" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if r.Header.Get("HX-Request") == "true" {
			fmt.Fprintf(w, `<div id="navigation-result">%s</div>`, r.URL.Path)
			return
		}
		if err := layout.Base("Tasks", nil, "default").Render(context.Background(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks", "sidebar-highlight", func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1200, "height": 800, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("initial selection", `String(document.querySelector('#sidebar [aria-current="page"]')?.dataset.navBase)`, "/tasks")
		// Stretch settling so an afterSettle-only update cannot pass accidentally.
		b.evaluate(`htmx.config.defaultSettleDelay = 1000;
		window.railSamples = [];
		document.body.addEventListener('htmx:afterSwap', function(event) {
			if (event.detail.target.id !== 'main-content') return;
			var links = Array.from(document.querySelectorAll('#sidebar [data-nav-base]'));
			var selected = links.filter(link => link.getAttribute('aria-current') === 'page');
			var current = selected[0];
			railSamples.push(JSON.stringify({
				path: location.pathname,
				selected: selected.map(link => link.dataset.navBase),
				visible: !!current && getComputedStyle(current).backgroundColor !== 'rgba(0, 0, 0, 0)',
				instant: links.every(link => getComputedStyle(link).transitionDuration === '0s')
			}));
		}); 'ok'`)
		for i, path := range []string{"/automations", "/tasks"} {
			b.evaluate(fmt.Sprintf(`window.railTarget = document.querySelector('#sidebar [data-nav-base=%q]'); 'ok'`, path))
			b.waitFor("inactive rail icon", `getComputedStyle(railTarget).opacity`, "0.75")
			b.evaluate(`window.railColor = getComputedStyle(railTarget.querySelector('svg')).color; 'ok'`)
			raw := b.evaluate(`(()=>{const r=railTarget.getBoundingClientRect();return JSON.stringify({x:r.x+r.width/2,y:r.y+r.height/2});})()`)
			var point struct {
				X float64 `json:"x"`
				Y float64 `json:"y"`
			}
			if err := json.Unmarshal([]byte(raw), &point); err != nil {
				t.Fatal(err)
			}
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point.X, "y": point.Y}, nil)
			b.waitFor("hover brightens the rail icon without changing its color", `String(getComputedStyle(railTarget).opacity === '1' && getComputedStyle(railTarget.querySelector('svg')).color === railColor)`, "true")
			b.evaluate(`window.railHover = getComputedStyle(railTarget).backgroundColor; 'ok'`)
			b.waitFor("hover visible and distinct from selection", `String(railHover !== 'rgba(0, 0, 0, 0)' && railHover !== getComputedStyle(document.querySelector('#sidebar [aria-current="page"]')).backgroundColor)`, "true")
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": point.X, "y": point.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
			b.waitFor("mouse-down preserves hover background", `String(document.activeElement === railTarget && railTarget.matches(':active') && getComputedStyle(railTarget).backgroundColor === railHover)`, "true")
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": point.X, "y": point.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
			want := fmt.Sprintf(`{"path":%q,"selected":[%q],"visible":true,"instant":true}`, path, path)
			b.waitFor("correct highlight immediately after swap", fmt.Sprintf(`String(railSamples[%d])`, i), want)
			b.waitFor("navigation settled", `String(!document.querySelector('#main-content.htmx-settling'))`, "true")
		}
		b.evaluate(`history.back(); 'ok'`)
		b.waitFor("back restores selection", `String(document.querySelector('#sidebar [aria-current="page"]')?.dataset.navBase)`, "/automations")
	})
}

func TestBrowserFunctional_CustomPageOverflowSelection(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	entries := make([]PluginNavEntry, 8)
	for i := range entries {
		entries[i] = PluginNavEntry{InstanceID: fmt.Sprintf("page-%d", i), Title: fmt.Sprintf("Page %d", i), ProjectID: "default"}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/plugin-pages/nav" {
			if err := PluginNav(entries, false).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path == "/tasks" || r.URL.Path == "/p/page-7" {
			if r.Header.Get("HX-Request") == "true" {
				fmt.Fprintf(w, `<div id="navigation-result">%s</div>`, r.URL.Path)
			} else if err := layout.Base("Tasks", nil, "default").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks", "overflow-selection", func(b *composerFocusCDP) {
		resize := func(height int) {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1200, "height": height, "deviceScaleFactor": 1, "mobile": false}, nil)
		}
		resize(500)
		b.waitFor("page in overflow", `String(document.querySelector('[data-plugin-nav-entry="page-7"]')?.hidden)`, "true")
		b.waitFor("overflow button ready", `String(!!document.querySelector('[data-plugin-nav-overflow]:not([hidden]) button'))`, "true")
		b.waitFor("overflow icons match rail sizing", `String([document.querySelector('#rail-more'), document.querySelector('[data-plugin-nav-overflow] button')].every(button => { const rect=button.getBoundingClientRect(), svg=button.querySelector('svg'); return rect.width===36&&rect.height===36&&svg.getBoundingClientRect().width===20&&[...svg.querySelectorAll('circle')].every(dot=>dot.getAttribute('r')==='1.6'); }))`, "true")
		b.click(`[data-plugin-nav-overflow] button`)
		b.clickMenuBackdrop(`#rail-more`)
		b.waitFor("click off dismisses only custom pages", `String(document.querySelector('#plugin-pages-overflow-menu').hidden && document.querySelector('#rail-overflow').hidden)`, "true")
		b.click(`[data-plugin-nav-overflow] button`)
		b.click(`#plugin-pages-overflow-menu [data-sidebar-path="/p/page-7"]`)
		b.waitFor("overflow page opened", `location.pathname`, "/p/page-7")
		b.waitFor("overflow button selected", `String(document.querySelector('[data-plugin-nav-overflow] button').hasAttribute('data-active-page'))`, "true")
		b.evaluate(`document.activeElement.blur(); 'ok'`)
		b.waitFor("persistent button background", `String(getComputedStyle(document.querySelector('[data-plugin-nav-overflow] button')).backgroundColor !== 'rgba(0, 0, 0, 0)')`, "true")
		b.click(`[data-plugin-nav-overflow] button`)
		b.waitFor("selected menu entry", `String(document.querySelector('#plugin-pages-overflow-menu [data-sidebar-path="/p/page-7"]').getAttribute('aria-current') === 'page')`, "true")
		b.evaluate(`document.querySelector('#plugin-pages-overflow-menu a').focus(); 'ok'`)
		b.waitFor("selection visible without focus", `String(getComputedStyle(document.querySelector('#plugin-pages-overflow-menu [aria-current="page"]')).backgroundColor !== 'rgba(0, 0, 0, 0)')`, "true")
		b.clickMenuBackdrop(`[data-plugin-nav-overflow] button`)
		resize(1800)
		b.waitFor("page returns to rail", `String(document.querySelector('[data-plugin-nav-entry="page-7"]').hidden)`, "false")
		b.waitFor("overflow highlight cleared when page fits", `String(document.querySelector('[data-plugin-nav-overflow] button').hasAttribute('data-active-page'))`, "false")
		resize(500)
		b.waitFor("overflow selection restored after resize", `String(document.querySelector('[data-plugin-nav-overflow] button').hasAttribute('data-active-page'))`, "true")
		b.click(`#sidebar [data-nav-base="/tasks"]`)
		b.waitFor("leaving page clears overflow selection", `String(location.pathname === '/tasks' && !document.querySelector('[data-plugin-nav-overflow] button').hasAttribute('data-active-page'))`, "true")
		b.evaluate(`history.back(); 'ok'`)
		b.waitFor("history restores overflow selection", `String(location.pathname === '/p/page-7' && document.querySelector('[data-plugin-nav-overflow] button').hasAttribute('data-active-page'))`, "true")
	})
}

func TestBrowserFunctional_TaskSelectionFollowsDisplayedThread(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/tasks/previous" {
			w.WriteHeader(204)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if err := layout.Base("Tasks", nil, "default").Render(context.Background(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/previous", "task-selection", func(b *composerFocusCDP) {
		b.waitFor("shell ready", `String(document.readyState === 'complete' && !!document.getElementById('task-list-groups'))`, "true")
		b.evaluate(`document.getElementById('task-list-groups').innerHTML = '<a data-task-list-row="previous" aria-current="page">Previous</a><a data-task-list-row="next">Next</a>'; window.openVibelyDisplayedURL = () => location.origin + '/tasks/next'; document.body.dispatchEvent(new CustomEvent('htmx:afterSwap', {bubbles:true, detail:{target:document.getElementById('main-content')}})); 'ok'`)
		b.waitFor("cached content selects next task before history commits", `String(location.pathname === '/tasks/previous' && document.querySelector('[data-task-list-row="next"]').getAttribute('aria-current') === 'page' && !document.querySelector('[data-task-list-row="previous"]').hasAttribute('aria-current'))`, "true")
		b.evaluate(`window.openVibelyDisplayedURL = () => location.href; document.body.dispatchEvent(new CustomEvent('htmx:historyRestore', {bubbles:true})); 'ok'`)
		b.waitFor("history restores previous selection", `String(document.querySelector('[data-task-list-row="previous"]').getAttribute('aria-current') === 'page' && !document.querySelector('[data-task-list-row="next"]').hasAttribute('aria-current'))`, "true")
	})
}

func TestBrowserFunctional_TaskSelectionDuringNavigation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	next := make(chan struct{}, 4)
	broken := make(chan struct{}, 1)
	slow := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/tasks/sidebar" {
			// Omit row owners so clicks and shortcuts use full-page HTMX navigation instead of task panes.
			var tasks []models.Task
			for _, id := range []string{"previous", "next", "slow", "broken"} {
				tasks = append(tasks, models.Task{ID: id, Title: id, Category: models.CategoryCompleted, Status: models.StatusCompleted})
			}
			if err := layout.TaskListPanelContent(models.AllProjectsID, layout.TaskListGroups(tasks)).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.Header.Get("HX-Request") == "true" && strings.HasPrefix(r.URL.Path, "/tasks/") && r.URL.Path != "/tasks/sidebar" {
			var gate chan struct{}
			switch r.URL.Path {
			case "/tasks/next":
				gate = next
			case "/tasks/broken":
				gate = broken
			case "/tasks/slow":
				gate = slow
			}
			if gate != nil {
				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
			}
			if r.URL.Path == "/tasks/broken" {
				w.WriteHeader(500)
				return
			}
			fmt.Fprintf(w, `<div id="task-thread-view" data-task-id="%s">%s</div>`, strings.TrimPrefix(r.URL.Path, "/tasks/"), r.URL.Path)
			return
		}
		if r.URL.Path != "/tasks/previous" {
			w.WriteHeader(204)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if err := layout.Base("Tasks", nil, "default").Render(context.Background(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/previous?from=tasks&project_id=__all_projects__", "task-selection-loading", func(b *composerFocusCDP) {
		b.waitFor("navigation ready", `String(document.readyState === 'complete' && typeof window.openVibelyNavigate === 'function' && !!document.querySelector('[data-task-list-row="next"]'))`, "true")
		b.evaluate(`document.getElementById('main-content').innerHTML = '<div id="task-thread-view" data-task-id="previous">Previous</div>'; window.selectedTask = () => document.querySelector('[data-task-list-row][aria-current="page"]')?.dataset.taskListRow; 'ok'`)
		b.click(`[data-task-list-row="next"]`)
		b.waitFor("uncached selection precedes response", `String(selectedTask() === 'next' && location.pathname === '/tasks/previous' && document.getElementById('main-content').hasAttribute('data-page-loading'))`, "true")
		next <- struct{}{}
		b.waitFor("next committed", `location.pathname`, "/tasks/next")
		b.waitFor("completed request releases temporary selection", `String(openVibelyNavigationSelectionURL() === null)`, "true")
		b.evaluate(`openVibelyNavigate(document.querySelector('[data-task-list-row="previous"]').href).catch(()=>{}); 'ok'`)
		b.waitFor("previous committed", `location.pathname`, "/tasks/previous")
		b.evaluate(`document.body.dispatchEvent(new KeyboardEvent('keydown', {bubbles:true, cancelable:true, key:'ArrowDown', code:'ArrowDown', shiftKey:true, metaKey:/Mac|iPhone|iPad/.test(navigator.platform), ctrlKey:!/Mac|iPhone|iPad/.test(navigator.platform)})); 'ok'`)
		b.waitFor("cached selection precedes refresh", `String(selectedTask() === 'next' && location.pathname === '/tasks/previous' && document.querySelector('#task-thread-view').dataset.taskId === 'next' && !document.getElementById('main-content').hasAttribute('data-page-loading'))`, "true")
		next <- struct{}{}
		b.waitFor("cached refresh committed", `location.pathname`, "/tasks/next")
		b.click(`[data-task-list-row="broken"]`)
		b.waitFor("failed destination initially selected", `selectedTask()`, "broken")
		broken <- struct{}{}
		b.waitFor("failure keeps destination selected and replaces previous conversation", `String(selectedTask() === 'broken' && location.pathname === '/tasks/broken' && !document.querySelector('#task-thread-view') && !!document.querySelector('#main-content:not([data-page-loading]) [data-page-load-error] button'))`, "true")
		b.waitFor("failed request releases temporary selection", `String(openVibelyNavigationSelectionURL() === null)`, "true")
		b.click(`[data-task-list-row="slow"]`)
		b.waitFor("slow destination selected", `selectedTask()`, "slow")
		b.click(`[data-task-list-row="previous"]`)
		b.waitFor("superseding navigation owns selection", `String(selectedTask() === 'previous' && location.pathname === '/tasks/previous')`, "true")
		b.evaluate(`history.back(); 'ok'`)
		b.waitFor("back restores failed destination and retry control", `String(location.pathname === '/tasks/broken' && selectedTask() === 'broken' && !!document.querySelector('[data-page-load-error] button'))`, "true")
		b.evaluate(`history.forward(); 'ok'`)
		b.waitFor("forward restores selection", `String(location.pathname === '/tasks/previous' && selectedTask() === 'previous')`, "true")
		b.evaluate(`window.nextTaskKey = () => document.body.dispatchEvent(new KeyboardEvent('keydown', {bubbles:true, cancelable:true, key:'ArrowDown', code:'ArrowDown', shiftKey:true, metaKey:/Mac|iPhone|iPad/.test(navigator.platform), ctrlKey:!/Mac|iPhone|iPad/.test(navigator.platform)})); nextTaskKey(); 'ok'`)
		b.waitFor("keyboard next selected while loading", `selectedTask()`, "next")
		b.evaluate(`nextTaskKey(); 'ok'`)
		b.waitFor("second keyboard navigation supersedes pending first", `String(selectedTask() === 'slow' && location.pathname === '/tasks/previous')`, "true")
		slow <- struct{}{}
		b.waitFor("latest keyboard destination commits", `String(selectedTask() === 'slow' && location.pathname === '/tasks/slow')`, "true")

		b.evaluate(`window.navigationToasts=[]; window.showToast=(...args)=>navigationToasts.push(args); nextTaskKey(); 'ok'`)
		b.waitFor("keyboard failure destination selected", `selectedTask()`, "broken")
		broken <- struct{}{}
		b.waitFor("current keyboard failure shows an error", `JSON.stringify(navigationToasts)`, `[["Could not open task","error"]]`)
		b.click(`[data-task-list-row="previous"]`)
		b.waitFor("previous ready for mixed navigation", `String(location.pathname === '/tasks/previous' && openVibelyNavigationSelectionURL() === null)`, "true")
		b.evaluate(`navigationToasts=[]; nextTaskKey(); 'ok'`)
		b.waitFor("keyboard navigation pending before click", `selectedTask()`, "next")
		b.click(`[data-task-list-row="previous"]`)
		b.waitFor("mouse navigation supersedes keyboard", `String(location.pathname === '/tasks/previous' && selectedTask() === 'previous' && openVibelyNavigationSelectionURL() === null)`, "true")
		b.waitFor("superseded keyboard request does not show an error", `JSON.stringify(navigationToasts)`, `[]`)

	})
}
