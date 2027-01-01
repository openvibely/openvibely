package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_ProjectTabsAndBrowserScope(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, desktop := range []bool{true, false} {
		t.Run(fmt.Sprintf("desktop=%v", desktop), func(t *testing.T) {
			var mu sync.Mutex
			selected := "p00"
			locations := "{}"
			var projectOpenGate <-chan struct{}
			pins := []string{}
			projects := []models.Project{}
			for i := 0; i < 24; i++ {
				id := fmt.Sprintf("p%02d", i)
				projects = append(projects, models.Project{ID: id, Name: "Project " + id})
				pins = append(pins, id)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/wails/runtime.js" {
					w.Header().Set("Content-Type", "text/javascript")
					_, _ = w.Write([]byte(`export const Window = {};`))
					return
				}
				if strings.HasPrefix(r.URL.Path, "/projects/") && strings.HasSuffix(r.URL.Path, "/edit") {
					w.Header().Set("Content-Type", "text/html")
					fmt.Fprintf(w, `<div id="settings-project">%s</div>`, r.URL.Path)
					return
				}
				if r.URL.Path == "/projects/new" {
					w.Header().Set("Content-Type", "text/html")
					fmt.Fprint(w, `<div id="create-project-fixture">Create New Project</div>`)
					return
				}
				if r.URL.Path == "/ui/preferences" {
					var req struct {
						Locations map[string]string `json:"project_locations"`
						ProjectID string            `json:"project_id"`
						Pins      *[]string         `json:"pinned_project_ids"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						http.Error(w, err.Error(), 400)
						return
					}
					mu.Lock()
					if req.Locations != nil {
						data, _ := json.Marshal(req.Locations)
						locations = string(data)
					}
					if req.ProjectID != "" {
						selected = req.ProjectID
					}
					if req.Pins != nil {
						pins = append([]string{}, (*req.Pins)...)
					}
					mu.Unlock()
					w.WriteHeader(204)
					return
				}
				if r.URL.Path != "/tasks" && r.URL.Path != "/chat" && r.URL.Path != "/schedule" {
					w.WriteHeader(204)
					return
				}
				mu.Lock()
				id := r.URL.Query().Get("project_id")
				if id == "" {
					id = selected
				}
				saved := append([]string{}, pins...)
				savedLocations := locations
				gate := projectOpenGate
				mu.Unlock()
				if gate != nil && id == "p02" && r.Header.Get("HX-Request") == "true" {
					select {
					case <-gate:
					case <-r.Context().Done():
						return
					}
				}
				w.Header().Set("Content-Type", "text/html")
				if r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-History-Restore-Request") != "true" {
					fmt.Fprintf(w, `<div id="fixture-project">%s</div><a id="filtered-page" href="/tasks?project_id=%s&amp;view=board#keep" hx-get="/tasks?project_id=%s&amp;view=board" hx-push-url="/tasks?project_id=%s&amp;view=board#keep" hx-target="#main-content">Filtered tasks</a>`, id, id, id, id)
					return
				}
				ctx := layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), desktop), layout.UIPreferences{PinnedProjectIDs: saved, ProjectLocations: savedLocations})
				var buf bytes.Buffer
				if err := layout.Base("Tasks", projects, id).Render(ctx, &buf); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				_, _ = w.Write(buf.Bytes())
			}))
			defer server.Close()
			checkActiveTabClose := func(browser *composerFocusCDP) {
				// A reopened project is appended at the end and must close on one click.
				browser.click(`[data-project-tab="p02"]`)
				browser.waitFor("appended tab active", `String(location.search === '?project_id=p02' && !window.openVibelyProtectedProjectID)`, "true")
				// Confirmation is asynchronous, just like the app's unsaved-changes prompt.
				browser.evaluate(`(function(){window.savedTabConfirm=window.openVibelyConfirm;window.openVibelyConfirm=()=>Promise.resolve(false);var dialog=document.createElement('dialog');dialog.id='tab-close-confirm-fixture';document.body.append(dialog);dialog.show();return 'ready';})()`)
				browser.click(`[data-close-project="p02"]`)
				browser.waitFor("cancelled close keeps active tab", `String(document.getElementById('project-selector').value === 'p02' && !document.querySelector('[data-close-project="p02"]').disabled && document.getElementById('tab-close-confirm-fixture').open)`, "true")
				browser.evaluate(`window.openVibelyConfirm=()=>Promise.resolve(true); 'ready'`)
				browser.click(`[data-close-project="p02"]`)
				browser.waitFor("appended active tab closes on first click", `String(!document.querySelector('[data-project-tab="p02"]'))`, "true")
				browser.waitFor("closing last tab selects previous tab", `document.getElementById('project-selector').value`, "p23")
				browser.evaluate(`(function(){window.openVibelyConfirm=window.savedTabConfirm;document.getElementById('tab-close-confirm-fixture').remove();document.getElementById('project-selector-search').value='';document.getElementById('project-selector-search').dispatchEvent(new Event('input',{bubbles:true}));return 'ready';})()`)
				browser.click("#project-selector-trigger")
				browser.click(`[data-project-selector-option][data-project-id="p02"]`)
				browser.waitFor("reopen appended project", `String(location.search === '?project_id=p02' && !window.openVibelyProtectedProjectID)`, "true")

				// Exercise the reported flow with the real selector and no open dialog
				// or confirmation mock: add an existing project, then close it once.
				browser.waitFor("new project is the active last tab with no dialog", `String(Array.from(document.querySelectorAll('#desktop-project-tabs [data-project-tab]')).at(-1).dataset.projectTab === 'p02' && !!document.querySelector('[data-project-tab="p02"][aria-selected="true"]') && !document.querySelector('dialog[open]'))`, "true")
				browser.click(`[data-close-project="p02"]`)
				browser.waitFor("single click removes newly opened active project", `String(!document.querySelector('[data-project-tab="p02"]') && document.getElementById('project-selector').value === 'p23' && new URLSearchParams(location.search).get('project_id') === 'p23')`, "true")
				browser.evaluateAwait(`new Promise(resolve => { function check() { fetch('/tasks').then(r=>r.text()).then(html=> { if (!html.includes('data-project-tab="p02"')) resolve('saved'); else setTimeout(check,20); }); } check(); })`)
				browser.click("#project-selector-trigger")
				browser.click(`[data-project-selector-option][data-project-id="p02"]`)
				browser.waitFor("restore project for restart coverage", `String(location.search === '?project_id=p02' && !window.openVibelyProtectedProjectID)`, "true")

				// Also close immediately while the newly opened project's response
				// is still pending, rather than waiting for its content to load.
				browser.click(`[data-close-project="p02"]`)
				browser.waitFor("prepare immediate close", `String(!document.querySelector('[data-project-tab="p02"]') && !window.openVibelyProtectedProjectID)`, "true")
				gate := make(chan struct{})
				defer close(gate)
				mu.Lock()
				projectOpenGate = gate
				mu.Unlock()
				browser.click("#project-selector-trigger")
				browser.click(`[data-project-selector-option][data-project-id="p02"]`)
				browser.waitFor("new active tab is still loading", `String(!!document.querySelector('[data-project-tab="p02"][aria-selected="true"]') && window.openVibelyProtectedProjectID === 'p23' && !document.querySelector('dialog[open]'))`, "true")
				browser.click(`[data-close-project="p02"]`)
				browser.waitFor("single click closes loading tab and restores previous project", `String(!document.querySelector('[data-project-tab="p02"]') && document.getElementById('project-selector').value === 'p23' && !window.openVibelyProtectedProjectID)`, "true")
				mu.Lock()
				projectOpenGate = nil
				mu.Unlock()
				browser.click("#project-selector-trigger")
				browser.click(`[data-project-selector-option][data-project-id="p02"]`)
				browser.waitFor("restore project after immediate close", `String(location.search === '?project_id=p02' && !window.openVibelyProtectedProjectID)`, "true")
			}
			runComposerFocusCDP(t, chrome, server.URL+"/tasks?view=board#keep", "project-tabs", func(browser *composerFocusCDP) {
				browser.waitFor("initial scope", `new URL(location.href).searchParams.get('project_id') || ''`, "p00")
				browser.waitFor("new task link initially scoped", `document.getElementById("task-list-new").getAttribute("href")`, "/tasks/new?project_id=p00")
				// Tab setup moves the selector on DOMContentLoaded, which would demote an already-open modal menu.
				browser.waitFor("page initialized", `String(document.readyState === 'complete' && typeof window.openVibelyProjectTabsSync === 'function')`, "true")
				if got := browser.evaluate(`String(location.hash === '#keep' && new URL(location.href).searchParams.get('view') === 'board')`); got != "true" {
					t.Fatal("initial URL lost route state", got)
				}
				if got := browser.evaluate(`String(document.querySelector('.drawer-content').getBoundingClientRect().bottom <= innerHeight + 1)`); got != "true" {
					t.Fatal("shared page shell extends below viewport", got)
				}
				browser.evaluate(`window.applyOpenVibelyTheme('openvibely-dark', false); 'ready'`)
				browser.evaluate(`window.originalDividerTabStyle=document.documentElement.getAttribute('data-tab-style'); 'ready'`)
				for _, style := range []string{"detached", "attached"} {
					browser.evaluate(`document.documentElement.setAttribute('data-tab-style','` + style + `'); 'ready'`)
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 20, "y": 200}, nil)
					browser.evaluate(`window.testLabel=document.querySelector('[data-project-tab="p01"] > span');testLabel.textContent='Long project name '.repeat(5);'ready'`)
					browser.waitFor(style+" long title fades near the divider", `String(getComputedStyle(testLabel).maskImage.includes('18px') && testLabel.closest('.desktop-project-tab').getBoundingClientRect().right-testLabel.getBoundingClientRect().right===8)`, "true")
					// The second tab can end exactly at the scrollport edge, clipping its divider.
					browser.evaluate(`testLabel.parentElement.scrollIntoView({inline:"center",block:"nearest",behavior:"instant"});'ready'`)
					browser.evaluate(`window.labelLeft=testLabel.getBoundingClientRect().left;testLabel.parentElement.focus();'ready'`)
					const clearsClose = `String(testLabel.getBoundingClientRect().left===labelLeft && testLabel.parentElement.nextElementSibling.getBoundingClientRect().left-testLabel.getBoundingClientRect().right===2)`
					browser.waitFor(style+" focused title clears close", clearsClose, "true")
					browser.evaluate(`testLabel.parentElement.blur();'ready'`)
					var divider struct{ X, Y, Gap float64 }
					if err := json.Unmarshal([]byte(browser.evaluate(`JSON.stringify((function(){var tab=document.querySelector('[data-project-tab="p01"]').parentElement,r=tab.getBoundingClientRect(),next=tab.nextElementSibling.getBoundingClientRect();return {X:r.right,Y:r.top+r.height/2,Gap:next.left-r.right};})())`)), &divider); err != nil {
						t.Fatal(err)
					}
					wantGap := float64(4)
					if style == "detached" {
						wantGap = 5
					}
					if divider.Gap != wantGap {
						t.Fatalf("%s tab spacing changed: got %v, want %v", style, divider.Gap, wantGap)
					}
					for offset := float64(0); offset < divider.Gap; offset++ {
						browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": divider.X + offset, "y": divider.Y}, nil)
						browser.waitFor(style+" divider highlights its tab", `String((function(){var tab=document.querySelector('[data-project-tab="p01"]');return tab.parentElement.matches(':hover') && getComputedStyle(tab).backgroundColor !== 'rgba(0, 0, 0, 0)' && getComputedStyle(tab.parentElement,'::after').opacity === '0';})())`, "true")
					}
					browser.waitFor(style+" hovered title clears close", clearsClose, "true")
					browser.evaluate(`testLabel.textContent='Project p01'`)
					browser.waitFor(style+" short title has no fade", `getComputedStyle(testLabel).maskImage`, "none")
					// Cross both rounded tab edges as well as the gap, in both directions.
					// Do not wait for opacity to settle: a visible divider at any point is a flash.
					for _, dy := range []float64{-10, 0, 10} {
						for _, direction := range []float64{1, -1} {
							for step := float64(0); step <= divider.Gap+16; step++ {
								x := divider.X - 8 + step
								if direction < 0 {
									x = divider.X + divider.Gap + 8 - step
								}
								browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": divider.Y + dy}, nil)
								if got := browser.evaluate(`getComputedStyle(document.querySelector('[data-project-tab="p01"]').parentElement,'::after').opacity`); got != "0" {
									t.Fatalf("%s divider flashed crossing edge: x=%v y=%v direction=%v opacity=%s", style, x, divider.Y+dy, direction, got)
								}
							}
						}
					}
					if style == "attached" {
						browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": divider.X + 1, "y": divider.Y}, nil)
						browser.waitFor("attached hover uses its own superellipse dimensions", `String((function(){var tab=document.querySelector('[data-project-tab="p01"]'),s=getComputedStyle(tab),points=s.clipPath.match(/[-\d.]+px [-\d.]+px/g);if(!points)return false;var xy=points.map(p=>p.split(' ').map(parseFloat));return s.borderRadius==='0px' && tab.offsetWidth===236 && tab.offsetHeight===32 && Math.max(...xy.map(p=>p[0]))===236 && Math.max(...xy.map(p=>p[1]))===32 && xy.some(p=>Math.abs(p[0]-233.45)<0.02 && Math.abs(p[1]-2.55)<0.02);})())`, "true")
					}
					browser.waitFor(style+" highlight height and vertical alignment", `String((function(){var tab=document.querySelector('[data-project-tab="p01"]'),r=tab.getBoundingClientRect(),close=tab.parentElement.querySelector('[data-close-project]').getBoundingClientRect();return r.height===32 && Math.abs((r.top+r.bottom-close.top-close.bottom)/2)<0.1;})())`, "true")
					if got := browser.evaluate(`String(document.querySelector('[data-project-tab="p01"]').parentElement.getBoundingClientRect().width)`); got != "240" {
						t.Fatal("tab width must stay unchanged", got)
					}
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": divider.X + 1, "y": divider.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": divider.X + 1, "y": divider.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
					browser.waitFor("divider activates tab", `document.querySelector('[data-project-tab][aria-selected="true"]').dataset.projectTab`, "p01")
					browser.waitFor("divider navigation", `new URLSearchParams(location.search).get('project_id')`, "p01")
					browser.click(`[data-project-tab="p00"]`)
					browser.waitFor("restore project after divider check", `new URLSearchParams(location.search).get('project_id')`, "p00")
				}
				browser.evaluate(`if(window.originalDividerTabStyle===null)document.documentElement.removeAttribute('data-tab-style');else document.documentElement.setAttribute('data-tab-style',window.originalDividerTabStyle);delete window.originalDividerTabStyle; 'restored'`)
				browser.click("#project-selector-trigger")
				browser.waitFor("menu ready for hover", `String(document.getElementById('project-selector-dialog').open)`, "true")
				// Compare rendered sRGB pixels, since equivalent CSS colors can serialize
				// as either oklch() or color(srgb ...) depending on their source.
				browser.evaluate(`window.menuColor = function(selector) { const ctx = document.createElement('canvas').getContext('2d'); ctx.fillStyle = getComputedStyle(document.querySelector(selector)).backgroundColor; ctx.fillRect(0, 0, 1, 1); return Array.from(ctx.getImageData(0, 0, 1, 1).data).join(','); }; 'ready'`)
				// The current project has a distinct selection color. Compare hover
				// against an unselected option, not whichever row opens active.
				activeColor := browser.evaluate(`(function(){const row=document.querySelector('[data-project-selector-option][aria-selected="false"]');row.setAttribute('data-selector-active','');const color=window.menuColor('[data-project-selector-option][aria-selected="false"]');row.removeAttribute('data-selector-active');return color;})()`)
				for _, selector := range []string{"#new-project-btn", "[data-project-selector-option][aria-selected=\"false\"]", "#new-project-btn"} {
					var hoverPoint struct{ X, Y float64 }
					if err := json.Unmarshal([]byte(browser.evaluate(`JSON.stringify((function(){var r=document.querySelector('`+selector+`').getBoundingClientRect();return {X:r.x+r.width/2,Y:r.y+r.height/2};})())`)), &hoverPoint); err != nil {
						t.Fatal(err)
					}
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": hoverPoint.X, "y": hoverPoint.Y}, nil)
					browser.waitFor("one menu highlight", `String(document.querySelectorAll('#project-selector-dialog [data-selector-active]').length===1 && document.querySelector('`+selector+`').hasAttribute('data-selector-active'))`, "true")
					browser.waitFor("standard menu highlight color", `window.menuColor('`+selector+`')`, activeColor)
				}

				browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape"}, nil)
				browser.waitFor("hover test menu closed", `String(document.getElementById('project-selector-dialog').open)`, "false")
				if !desktop {
					browser.waitFor("web selector", `String(!!document.querySelector('#desktop-project-titlebar #project-selector') && !document.querySelector('[data-window-action]'))`, "true")
					browser.waitFor("web plus idle background", `getComputedStyle(document.getElementById('project-selector-trigger')).backgroundColor`, "rgba(0, 0, 0, 0)")
					browser.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": true}, nil)
					browser.waitFor("mobile keeps sidebar selector", `String(!!document.querySelector('#sidebar #project-selector') && getComputedStyle(document.getElementById('desktop-project-titlebar')).display === 'none')`, "true")
					browser.call("Emulation.clearDeviceMetricsOverride", map[string]any{}, nil)
					browser.waitFor("wide selector restored", `String(!!document.querySelector('#desktop-project-titlebar #project-selector'))`, "true")
					// A second actual browser tab opens a different explicit project. Its
					// selection preference cannot alter this tab's canonical URL on reload.
					targetID := browser.openTab(server.URL + "/tasks?project_id=p01")
					mu.Lock()
					selected = "p01"
					mu.Unlock()
					browser.reload()
					browser.waitFor("independent web tab", `document.readyState === 'complete' ? document.getElementById('project-selector').value : ''`, "p00")
					browser.call("Target.closeTarget", map[string]any{"targetId": targetID}, nil)
					// Reveal the inactive close control through a real pointer hover.
					browser.evaluateAwait(`(function(){document.querySelector('[data-close-project="p02"]').scrollIntoView({block:"center",inline:"center"});return new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve("ready"))));})()`)
					var closePoint struct{ X, Y float64 }
					if err := json.Unmarshal([]byte(browser.evaluate(`JSON.stringify((function(){var r=document.querySelector('[data-close-project="p02"]').getBoundingClientRect();return {X:r.x+r.width/2,Y:r.y+r.height/2};})())`)), &closePoint); err != nil {
						t.Fatal(err)
					}
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": closePoint.X, "y": closePoint.Y}, nil)
					browser.waitFor("inactive close revealed on hover", `getComputedStyle(document.querySelector('[data-close-project="p02"]')).opacity`, "1")
					// Give the shared close scenarios the same appended active tab
					// as the desktop flow, using the real project picker.
					browser.click(`[data-close-project="p02"]`)
					browser.waitFor("remove web project before reopening", `String(!document.querySelector('[data-project-tab="p02"]'))`, "true")
					browser.click("#project-selector-trigger")
					browser.click(`[data-project-selector-option][data-project-id="p02"]`)
					browser.waitFor("web project appended and loaded", `String(location.search === '?project_id=p02' && !window.openVibelyProtectedProjectID)`, "true")
					checkActiveTabClose(browser)
					return
				}
				browser.waitFor("tabs controller", `String(typeof window.openVibelyProjectTabsSync === 'function')`, "true")
				if got := browser.evaluate(`String(document.querySelectorAll('#new-project-btn').length === 1 && document.querySelector('#desktop-project-tabs + [data-project-selector]') && document.getElementById('project-selector-trigger').querySelector('svg[aria-hidden="true"]') !== null && document.getElementById('project-selector-dialog').contains(document.getElementById('new-project-btn')) && !document.getElementById('project-pin-toggle'))`); got != "true" {
					t.Fatal("create must follow the last tab with no standalone pin control", got)
				}
				browser.waitFor("first overflowing tab keeps plus in place", `(() => {
                    const strip = document.getElementById('desktop-project-tabs');
                    const plus = document.getElementById('project-selector-trigger');
                    const tabs = [...strip.children];
                    const initial = strip.scrollLeft;
                    const x = plus.getBoundingClientRect().left;
                    strip.scrollLeft = 0;
                    const edge = strip.getBoundingClientRect().right;
                    const overflow = tabs.filter(tab => tab.getBoundingClientRect().right > edge + 0.5);
                    overflow.forEach(tab => tab.style.display = 'none');
                    const before = plus.getBoundingClientRect().left;
                    overflow.forEach(tab => tab.style.removeProperty('display'));
                    strip.scrollLeft = initial;
                    return String(overflow.length > 0 && before === x);
                })()`, "true")
				browser.waitFor("plus stays clickable while tabs scroll", `(() => {
                    const strip = document.getElementById('desktop-project-tabs');
                    const plus = document.getElementById('project-selector-trigger');
                    const initial = strip.scrollLeft;
                    const x = plus.getBoundingClientRect().left;
                    const visible = () => {
                        const r = plus.getBoundingClientRect();
                        return r.left === x && plus.contains(document.elementFromPoint(r.left+r.width/2, r.top+r.height/2));
                    };
                    strip.scrollLeft = 0;
                    const start = visible();
                    strip.scrollLeft = strip.scrollWidth;
                    const end = strip.scrollLeft > 0 && visible();
                    strip.scrollLeft = initial;
                    return String(start && end);
                })()`, "true")
				// Simulate WebView startup assigning focus before any keyboard input.
				if got := browser.evaluate(`(function(){var tab=document.querySelector('[data-project-tab]');tab.focus();return getComputedStyle(tab).outlineStyle;})()`); got != "none" {
					t.Fatal("startup tab focus must not show a selection-like outline", got)
				}
				browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowRight", "code": "ArrowRight"}, nil)
				browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "ArrowRight", "code": "ArrowRight"}, nil)
				if got := browser.evaluate(`getComputedStyle(document.activeElement).outlineStyle`); got != "none" {
					t.Fatal("keyboard tab navigation must not show a selection-like focus outline", got)
				}
				if got := browser.evaluate(`(function(){var reference=document.createElement('span');reference.style.outline='1px solid oklch(var(--bc) / .5)';document.body.append(reference);var neutral=getComputedStyle(reference).outlineColor;reference.remove();var controls=Array.from(document.querySelectorAll('#desktop-project-titlebar button:not([data-project-tab]):not(#project-selector-trigger)')).filter(e=>e.getClientRects().length&&!e.disabled);return String(controls.length>0&&controls.every(e=>{e.focus({preventScroll:true});var s=getComputedStyle(e);return e.matches(':focus-visible')&&s.outlineWidth==='1px'&&s.outlineColor===neutral}));})()`); got != "true" {
					t.Fatal("title-bar controls must have thin neutral keyboard focus", got)
				}
				// Selection happens on release; pressing must preserve the destination.
				for _, id := range []string{"p01", "p00"} {
					var point struct{ X, Y float64 }
					if err := json.Unmarshal([]byte(browser.evaluate(`JSON.stringify((function(){var r=document.querySelector('[data-project-tab="`+id+`"] ').getBoundingClientRect();return {X:r.x+80,Y:r.y+15};})())`)), &point); err != nil {
						t.Fatal(err)
					}
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": point.X, "y": point.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
					if got := browser.evaluate(`document.querySelector('[data-project-tab][aria-selected="true"]').dataset.projectTab`); got == id {
						t.Fatal("press activated inactive project before release")
					}
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": point.X, "y": point.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
					browser.waitFor("project navigation after press", `new URLSearchParams(location.search).get('project_id')`, id)
				}
				// Global shortcuts activate neighboring tabs and wrap in displayed order.
				// Focus synthetic composers without scrolling the body past the title bar.
				for _, modifiers := range []int{12, 10} { // Meta+Shift and Control+Shift.
					for _, key := range []string{"ArrowLeft", "ArrowRight", "ArrowRight", "ArrowLeft"} {
						want := browser.evaluate(`(function(){var tabs=Array.from(document.querySelectorAll('[data-project-tab]'));var i=tabs.findIndex(t=>t.getAttribute('aria-selected')==='true');return tabs[(i+(` + fmt.Sprintf("%q", key) + `==='ArrowRight'?1:-1)+tabs.length)%tabs.length].dataset.projectTab;})()`)
						composerID := "message-input"
						if key == "ArrowLeft" {
							composerID = "task-message-input"
						}
						browser.evaluate(`(function(){var input=document.createElement('textarea');input.id=` + fmt.Sprintf("%q", composerID) + `;input.dataset.shortcutFixture='true';document.body.appendChild(input);input.focus({preventScroll:true});return 'focused';})()`)
						browser.evaluate(`var crumb=document.createElement('div');crumb.setAttribute('data-breadcrumb-selector','');crumb.setAttribute('data-searchable-selector-kind','` + map[bool]string{true: "Task", false: "Automation"}[key == "ArrowLeft"] + `');crumb.textContent='Visible breadcrumb';document.body.appendChild(crumb);'ready'`)
						browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": key, "code": key, "modifiers": modifiers}, nil)
						browser.evaluate(`crumb.remove();'removed'`)
						browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "code": key}, nil)
						browser.waitFor("shortcut project navigation", `new URLSearchParams(location.search).get('project_id')`, want)
						browser.evaluate(`document.querySelectorAll('[data-shortcut-fixture]').forEach(el=>el.remove()); "removed"`)
					}
					if got := browser.evaluate(`(function(){var input=document.createElement('textarea');document.body.appendChild(input);input.focus({preventScroll:true});var event=new KeyboardEvent('keydown',{key:'ArrowLeft',metaKey:` + fmt.Sprint(modifiers == 12) + `,ctrlKey:` + fmt.Sprint(modifiers == 10) + `,shiftKey:true,bubbles:true,cancelable:true});input.dispatchEvent(event);input.remove();return String(event.defaultPrevented);})()`); got != "false" {
						t.Fatal("project shortcut intercepted text selection", got)
					}
				}
				// Hovering the next tab hides separators, not the selected tab's curved foot.
				var hoverPoint struct{ X, Y float64 }
				if err := json.Unmarshal([]byte(browser.evaluate(`JSON.stringify((function(){var r=document.querySelector('[data-project-tab="p01"]').getBoundingClientRect();return {X:r.x+80,Y:r.y+15};})())`)), &hoverPoint); err != nil {
					t.Fatal(err)
				}
				browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": hoverPoint.X, "y": hoverPoint.Y}, nil)
				if got := browser.evaluate(`getComputedStyle(document.querySelector('[data-project-tab="p00"]').parentElement,'::after').opacity`); got != "1" {
					t.Fatal("active tab curve disappeared on adjacent hover", got)
				}
				tabHoverColor := browser.evaluate(`getComputedStyle(document.querySelector('[data-project-tab="p01"]')).backgroundColor`)
				if err := json.Unmarshal([]byte(browser.evaluate(`JSON.stringify((function(){var r=document.querySelector('[data-close-project="p01"]').getBoundingClientRect();return {X:r.x+r.width/2,Y:r.y+r.height/2};})())`)), &hoverPoint); err != nil {
					t.Fatal(err)
				}
				browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": hoverPoint.X, "y": hoverPoint.Y}, nil)
				if got := browser.evaluate(`getComputedStyle(document.querySelector('[data-project-tab="p01"]')).backgroundColor`); got != tabHoverColor {
					t.Fatal("inactive tab hover background disappeared over close button", got, tabHoverColor)
				}
				if got := browser.evaluate(`getComputedStyle(document.querySelector('[data-close-project="p01"]')).backgroundColor`); got == "rgba(0, 0, 0, 0)" || got == tabHoverColor {
					t.Fatal("close button needs its own hover highlight", got, browser.evaluate(`JSON.stringify((function(){var b=document.querySelector('[data-close-project="p01"]'),r=b.getBoundingClientRect();return {hover:b.matches(':hover'),disabled:b.disabled,protected:window.openVibelyProtectedProjectID,rect:r.toJSON(),hit:document.elementFromPoint(r.x+r.width/2,r.y+r.height/2)?.outerHTML};})())`))
				}
				// Reorder with real mouse input, in both directions, without navigation.
				if got := browser.evaluate(`getComputedStyle(document.querySelector('[data-project-tab="p02"]').parentElement,'::after').width`); got != "1px" {
					t.Fatal("missing background tab separator", got)
				}
				refreshDuringDrag := false
				var beforeDrop func()
				dragTab := func(id string, delta float64) {
					previousProject := browser.evaluate(`document.getElementById('project-selector').value`)
					browser.waitFor("tab motion settled", `String(document.querySelectorAll('.desktop-project-tab').length > 0 && Array.from(document.querySelectorAll('.desktop-project-tab')).every(t=>t.getAnimations().length===0))`, "true")
					var p struct{ X, Y float64 }
					if err := json.Unmarshal([]byte(browser.evaluate(`JSON.stringify((function(){var r=document.querySelector('[data-project-tab="`+id+`"] ').getBoundingClientRect();return {X:r.x+80,Y:r.y+15};})())`)), &p); err != nil {
						t.Fatal(err)
					}
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": p.X, "y": p.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
					for i := 1; i <= 10; i++ {
						if refreshDuringDrag && (i == 1 || i == 6) {
							// Live transport reconnection refreshes the catalog while
							// the newly selected project's pointer is still held.
							if got := browser.evaluate(`(function(){var tab=document.querySelector('[data-project-tab="` + id + `"]');window.openVibelyProjectTabsRender();return String(tab.isConnected);})()`); got != "true" {
								t.Fatal("catalog refresh detached the pressed tab during drag")
							}
						}
						browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": p.X + delta*float64(i)/10, "y": p.Y, "buttons": 1}, nil)
					}
					if got := browser.evaluate(`String(Math.abs(document.querySelector('[data-project-tab="` + id + `"]').getBoundingClientRect().left + 80 - ` + fmt.Sprint(p.X+delta) + `) < 2)`); got != "true" {
						t.Fatal("dragged tab must follow pointer continuously", got)
					}
					if beforeDrop != nil {
						beforeDrop()
					}
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": p.X + delta, "y": p.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
					if got := browser.evaluate(`document.getElementById('project-selector').value`); got != previousProject && beforeDrop == nil {
						t.Fatalf("reorder switched project: %s -> %s", previousProject, got)
					}
					browser.waitFor("reorder motion settled", `String(Array.from(document.querySelectorAll('.desktop-project-tab')).every(t=>t.getAnimations().length===0))`, "true")
					browser.click(`[data-project-tab="` + id + `"]`)

				}
				browser.evaluate(`String(document.getElementById('desktop-project-tabs').scrollLeft = 0)`)
				dragTab("p00", 130)
				browser.waitFor("drag right", `Array.from(document.querySelectorAll('[data-project-tab]')).filter(t=>t.dataset.projectTab!=='__all_projects__').slice(0,2).map(t=>t.dataset.projectTab).join(',')`, "p01,p00")
				browser.waitFor("drag preserves active project", `document.getElementById('project-selector').value`, "p00")
				browser.waitFor("reordered pins saved", `JSON.parse(document.getElementById('desktop-project-titlebar').dataset.pinnedProjects).filter(id=>id!=='__all_projects__').slice(0,2).join(',')`, "p01,p00")
				for deadline := time.Now().Add(3 * time.Second); ; {
					mu.Lock()
					savedOrder := strings.Join(pins[:2], ",")
					mu.Unlock()
					if savedOrder == "p01,p00" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("dragged order not persisted: %s", savedOrder)
					}
					time.Sleep(10 * time.Millisecond)
				}
				dragTab("p00", -130)
				browser.waitFor("drag left", `Array.from(document.querySelectorAll('[data-project-tab]')).filter(t=>t.dataset.projectTab!=='__all_projects__').slice(0,2).map(t=>t.dataset.projectTab).join(',')`, "p00,p01")
				// Reorder inactive tabs without switching, then explicitly click them
				// (including revisits to cached project pages).
				for i, id := range []string{"p01", "p00", "p01", "p00"} {
					refreshDuringDrag = i > 0
					dragTab(id, -130)
					browser.waitFor("inactive tab dragged left", `document.querySelector('[data-project-tab]').dataset.projectTab`, id)
					browser.waitFor("explicit click after reorder switches project", `new URLSearchParams(location.search).get('project_id')`, id)
				}
				// Catalog membership can change while the tab DOM is deliberately
				// retained. Unavailable and newly available pins must keep their slots.
				originalPins := browser.evaluate(`document.getElementById('desktop-project-titlebar').dataset.pinnedProjects`)
				beforeDrop = func() {
					browser.evaluate(`window.removedTabOption=document.querySelector('#project-selector option[value="p00"]');window.removedTabOption.remove();window.openVibelyProjectTabsRender(); 'removed'`)
				}
				dragTab("p01", -130)
				browser.waitFor("unavailable pin and all other pins retained", `document.getElementById('desktop-project-titlebar').dataset.pinnedProjects`, originalPins)
				browser.waitFor("unavailable tab hidden after release", `String(!document.querySelector('[data-project-tab="p00"]'))`, "true")
				browser.waitFor("catalog removal navigation complete", `new URLSearchParams(location.search).get('project_id')`, "p01")
				beforeDrop = func() {
					browser.evaluate(`document.getElementById('project-selector').append(window.removedTabOption);window.openVibelyProjectTabsRender(); 'restored'`)
				}
				dragTab("p02", -130)
				var expectedPins []string
				if err := json.Unmarshal([]byte(originalPins), &expectedPins); err != nil {
					t.Fatal(err)
				}
				expectedPins[1], expectedPins[2] = expectedPins[2], expectedPins[1]
				expectedJSON, _ := json.Marshal(expectedPins)
				browser.waitFor("newly available pin retained with reordered neighbors", `document.getElementById('desktop-project-titlebar').dataset.pinnedProjects`, string(expectedJSON))
				browser.waitFor("catalog and tab order reconciled", `JSON.stringify(Array.from(document.querySelectorAll('[data-project-tab]')).map(tab=>tab.dataset.projectTab))`, string(expectedJSON))
				browser.waitFor("catalog restoration navigation complete", `new URLSearchParams(location.search).get('project_id')`, "p02")
				beforeDrop = nil
				dragTab("p01", -130)
				browser.waitFor("original pin order restored", `document.getElementById('desktop-project-titlebar').dataset.pinnedProjects`, originalPins)
				browser.waitFor("restored pin navigation settled", `String(new URLSearchParams(location.search).get('project_id') === 'p01' && !window.openVibelyProtectedProjectID)`, "true")
				// Drag the last tab into the + section without releasing the mouse.
				browser.evaluate(`document.getElementById('desktop-project-tabs').scrollLeft = 100000; 'ready'`)
				var wall struct{ X, Y float64 }
				if err := json.Unmarshal([]byte(browser.evaluate(`JSON.stringify((function(){var r=document.querySelector('[data-project-tab="p23"]').getBoundingClientRect();return {X:r.x+80,Y:r.y+15};})())`)), &wall); err != nil {
					t.Fatal(err)
				}
				browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": wall.X, "y": wall.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
				browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 1200, "y": wall.Y, "buttons": 1}, nil)
				if got := browser.evaluate(`String(Math.abs(new DOMMatrix(getComputedStyle(document.querySelector('[data-project-tab="p23"]').parentElement).transform).m41) < 0.5)`); got != "true" {
					t.Fatal("last tab must stop at its resting position", got)
				}
				browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": 1200, "y": wall.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
				// Reordering p23 leaves the current project selected.
				browser.waitFor("wall drag navigation settled", `String(new URLSearchParams(location.search).get('project_id') === 'p01' && !window.openVibelyProtectedProjectID)`, "true")
				browser.evaluate(`document.querySelector('[data-project-tab="p00"]').scrollIntoView({block:'nearest',inline:'start'}); 'ready'`)
				browser.waitFor("wall drag settled", `String(Array.from(document.querySelectorAll(".desktop-project-tab")).every(t=>t.getAnimations().length===0))`, "true")
				browser.click(`[data-project-tab="p00"]`)
				// Finishing this navigation saves history, which closes open menus such as the context menu below.
				browser.waitFor("wall drag project navigation", `new URLSearchParams(location.search).get('project_id')`, "p00")
				var point struct{ X, Y float64 }
				if err := json.Unmarshal([]byte(browser.evaluate(`JSON.stringify((function(){var r=document.querySelector('[data-project-tab="p00"]').getBoundingClientRect();return {X:r.x+40,Y:r.y+15};})())`)), &point); err != nil {
					t.Fatal(err)
				}
				browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": point.X, "y": point.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
				browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 0, "y": point.Y, "buttons": 1}, nil)
				if got := browser.evaluate(`String(Math.abs(new DOMMatrix(getComputedStyle(document.querySelector('[data-project-tab="p00"]').parentElement).transform).m41) < 0.5)`); got != "true" {
					t.Fatal("first tab must stop at its resting position", got)
				}
				browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": 0, "y": point.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
				browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": point.X, "y": point.Y, "button": "right", "buttons": 2, "clickCount": 1}, nil)
				browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": point.X, "y": point.Y, "button": "right", "buttons": 0, "clickCount": 1}, nil)
				browser.waitFor("native context menu", `String(document.getElementById('project-tab-menu').matches(':popover-open'))+':'+String(!document.getElementById('project-tab-pin-action'))`, "true:true")
				browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape"}, nil)
				browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape"}, nil)
				browser.waitFor("dismiss context menu", `String(document.getElementById('project-tab-menu').matches(':popover-open'))`, "false")
				if got := browser.evaluate(`String(!document.getElementById('project-settings-btn') && getComputedStyle(document.querySelector('[data-project-tab="p00"]').parentElement,'::before').backgroundImage.includes('radial-gradient'))`); got != "true" {
					t.Fatal("desktop gear removed and active curved joins required", got)
				}
				browser.evaluate(`(function(){document.querySelector('[data-project-tab="p01"]').focus();return 'focused';})()`)
				browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "F10", "code": "F10", "modifiers": 8}, nil)
				browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "F10", "code": "F10", "modifiers": 8}, nil)
				browser.click("#project-tab-settings-action")
				browser.waitFor("settings belong to clicked inactive tab", `document.getElementById('settings-project')?.textContent || ''`, "/projects/p01/edit")
				browser.waitFor("settings do not switch projects", `document.getElementById('project-selector').value`, "p00")

				if got := browser.evaluate(`(function(){var bar=document.getElementById('desktop-project-titlebar').getBoundingClientRect(),tab=document.querySelector('.desktop-project-tab').getBoundingClientRect();return String(tab.width>=240 && tab.top-bar.top>=5);})()`); got != "true" {
					t.Fatal("wide inset tabs must fit the titlebar", got)
				}
				if runtime.GOOS == "darwin" {
					// AppKit draws macOS controls above the webview; HTML replicas
					// would duplicate them. Their behavior is tested natively.
					if got := browser.evaluate(`String(document.querySelector('#desktop-project-titlebar .desktop-window-controls, #desktop-project-titlebar [data-window-action]') === null)`); got != "true" {
						t.Fatal("macOS titlebar must not duplicate native window controls in HTML", got)
					}
				} else {
					if got := browser.evaluate(`(function(){var bar=document.getElementById('desktop-project-titlebar').getBoundingClientRect(),controls=document.querySelector('.desktop-window-controls');return String(!!controls && controls.querySelectorAll('button').length===3 && Array.from(controls.querySelectorAll('button')).every(function(button){var r=button.getBoundingClientRect();return Math.abs((r.top+r.bottom-bar.top-bar.bottom)/2)<1 && getComputedStyle(button).getPropertyValue('--wails-draggable').trim()==='no-drag';}));})()`); got != "true" {
						t.Fatal("HTML window controls must be vertically centered and non-draggable", got)
					}
				}

				if got := browser.evaluate(`String(document.getElementById('desktop-project-tabs').scrollWidth > document.getElementById('desktop-project-tabs').clientWidth && document.documentElement.scrollWidth <= innerWidth)`); got != "true" {
					t.Fatal("tabs must overflow within their own scrollport", got, browser.evaluate(`JSON.stringify([document.getElementById("desktop-project-tabs").scrollWidth,document.getElementById("desktop-project-tabs").clientWidth,document.documentElement.scrollWidth,innerWidth])`))
				}
				if got := browser.evaluate(`JSON.stringify([getComputedStyle(document.querySelector('.desktop-titlebar-space')).getPropertyValue('--wails-draggable').trim(),getComputedStyle(document.querySelector('[data-project-tab]')).getPropertyValue('--wails-draggable').trim(),getComputedStyle(document.getElementById('project-selector-trigger')).getPropertyValue('--wails-draggable').trim()])`); got != `["drag","no-drag","no-drag"]` {
					t.Fatal("drag regions", got)
				}
				if got := browser.evaluate(`(function(){var active=document.querySelector('[data-project-tab="p00"]'),inactive=document.querySelector('[data-project-tab="p01"]');return String(getComputedStyle(active.parentElement).backgroundColor===getComputedStyle(document.getElementById('main-content')).backgroundColor && getComputedStyle(active.parentElement).backgroundColor!==getComputedStyle(inactive.parentElement).backgroundColor && getComputedStyle(active).backgroundColor==='rgba(0, 0, 0, 0)' && active.getBoundingClientRect().width===active.parentElement.getBoundingClientRect().width);})()`); got != "true" {
					t.Fatal("active background must cover the whole tab, not only the label", got)
				}
				if got := browser.evaluate(`(function(){var plus=document.getElementById('project-selector-trigger').getBoundingClientRect(),close=document.querySelector('[data-close-project]').getBoundingClientRect();return String(Math.abs((plus.top+plus.bottom-close.top-close.bottom)/2)<0.5);})()`); got != "true" {
					t.Fatal("plus button must align vertically with tab close buttons", got)
				}

				if got := browser.evaluate(`(function(){var button=document.getElementById('project-selector-trigger'),icon=button.querySelector('svg');if(!icon)return 'missing icon';var a=button.getBoundingClientRect(),b=icon.getBoundingClientRect();return String(Math.abs(a.left+a.right-b.left-b.right)<1 && Math.abs(a.top+a.bottom-b.top-b.bottom)<1);})()`); got != "true" {
					t.Fatal("plus icon must be centered inside its hover circle", got)
				}

				if got := browser.evaluate(`(function(){var tab=document.querySelector('[data-project-tab]'),nav=document.querySelector('[data-nav-base="/tasks"]'),a=getComputedStyle(tab),b=getComputedStyle(nav),plus=document.getElementById('project-selector-trigger'),icon=plus.querySelector('svg'),container=plus.closest('[data-project-selector]');return String(a.fontFamily===b.fontFamily && a.fontSize==='13px' && a.lineHeight===b.lineHeight && icon.getBoundingClientRect().width===12 && Math.abs(icon.getBoundingClientRect().left-container.getBoundingClientRect().left-16)<0.5);})()`); got != "true" {
					t.Fatal("tabs must use 13px labels with the sidebar font and line height, and a compact inset plus icon", got)
				}

				if got := browser.evaluate(`(function(){return String(Array.from(document.querySelectorAll('.desktop-project-tab')).filter(function(tab){return !tab.querySelector('[aria-selected="true"]') && tab.querySelector('[data-close-project]');}).every(function(tab){var separator=getComputedStyle(tab,'::after'),rect=tab.getBoundingClientRect(),close=tab.querySelector('[data-close-project]').getBoundingClientRect();return Math.abs(rect.top+parseFloat(separator.top)-(close.top+close.bottom)/2)<0.5;}));})()`); got != "true" {
					t.Fatal("inactive separators must share the close buttons' vertical center", got)
				}

				// A fullscreen-sized content viewport must retain the same visible bar.				// Native macOS fullscreen transitions require separate Wails verification.
				browser.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1920, "height": 1080, "deviceScaleFactor": 1, "mobile": false}, nil)
				if got := browser.evaluate(`(function(){var tab=document.querySelector('.desktop-project-tab').getBoundingClientRect();return String(tab.top>=5 && tab.bottom<=46);})()`); got != "true" {
					t.Fatal("fullscreen-sized viewport lost window controls or tabs", got)
				}
				browser.call("Emulation.clearDeviceMetricsOverride", map[string]any{}, nil)
				browser.click(`[data-nav-base="/schedule"]`)
				browser.waitFor("project A schedule", `location.pathname`, "/schedule")
				browser.click(`[data-project-tab="p01"]`)
				browser.waitFor("new project starts independently", `location.pathname+location.search`, "/chat?project_id=p01")
				if got := browser.evaluate(`(function(){var tab=document.querySelector('.desktop-project-tab'),left=getComputedStyle(tab,'::before');return String(left.content==='none' || (left.backgroundImage==='none' && left.backgroundColor==='rgba(0, 0, 0, 0)' && parseFloat(left.borderLeftWidth)===0));})()`); got != "true" {
					t.Fatal("first inactive tab must not have a leading separator", got)
				}
				browser.click(`[data-nav-base="/tasks"]`)
				browser.waitFor("project B tasks", `location.pathname`, "/tasks")
				browser.click(`[data-project-tab="p00"]`)
				browser.waitFor("project A remembers schedule", `location.pathname+location.search`, "/schedule?project_id=p00")
				browser.click(`[data-project-tab="p01"]`)
				browser.waitFor("project B remembers tasks", `location.pathname+location.search`, "/tasks?project_id=p01")
				browser.click("#filtered-page")
				browser.waitFor("project B filters", `location.search+location.hash`, "?project_id=p01&view=board#keep")
				browser.waitFor("filtered page shell ready", `String(document.readyState === 'complete' && !!document.querySelector('[data-project-tab="p00"]'))`, "true")
				browser.click(`[data-project-tab="p00"]`)
				browser.waitFor("project A unaffected by B filters", `location.pathname+location.search`, "/schedule?project_id=p00")
				browser.evaluate(`String(window.beforeProjectTabsReload = true)`)
				browser.reload()
				browser.waitFor("navigation session reload", `String(!window.beforeProjectTabsReload && typeof window.openVibelyProjectTabsSync === 'function')`, "true")
				browser.click(`[data-project-tab="p01"]`)
				browser.waitFor("project B route survives reload", `location.pathname+location.search+location.hash`, "/tasks?project_id=p01&view=board#keep")
				browser.click(`[data-nav-base="/schedule"]`)
				browser.waitFor("leave filtered tasks", `location.pathname`, "/schedule")
				browser.click(`[data-nav-base="/tasks"]`)
				browser.waitFor("return to unfiltered tasks", `location.pathname+location.search`, "/tasks?project_id=p01")
				browser.click(`[data-project-tab="p01"]`)
				browser.waitFor("shared navigation", `location.search`, "?project_id=p01")
				browser.waitFor("active tab", `document.querySelector('[data-project-tab="p01"]').getAttribute('aria-selected')`, "true")
				browser.waitFor("loaded project", `document.getElementById('fixture-project')?.textContent || ''`, "p01")
				browser.waitFor("new task link follows project switch", `JSON.stringify([document.getElementById("task-list-new").getAttribute("href"),document.getElementById("task-list-new").getAttribute("hx-get")])`, `["/tasks/new?project_id=p01","/tasks/new?project_id=p01"]`)
				browser.click(`[data-project-tab="p01"]`)
				key := func(key, code string) {
					params := map[string]any{"type": "keyDown", "key": key, "code": code}
					if key == "Enter" {
						params["text"] = "\r"
						params["unmodifiedText"] = "\r"
						params["windowsVirtualKeyCode"] = 13
					}
					browser.call("Input.dispatchKeyEvent", params, nil)
					browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "code": code}, nil)
				}
				key("ArrowRight", "ArrowRight")
				browser.waitFor("keyboard roving focus", `document.activeElement.dataset.projectTab || ''`, "p02")
				if got := browser.evaluate(`String(document.activeElement.matches(':focus-visible'))`); got != "true" {
					t.Fatal("keyboard focus not visible")
				}
				key("Enter", "Enter")
				browser.waitFor("keyboard switch", `location.search`, "?project_id=p02")
				browser.evaluate(`window.closedTabShapeReleased=false;window.closedTabShape=document.querySelector('[data-project-tab="p02"]').closest('.desktop-project-tab');window.originalResizeUnobserve=ResizeObserver.prototype.unobserve;ResizeObserver.prototype.unobserve=function(el){if(el===window.closedTabShape)window.closedTabShapeReleased=true;return window.originalResizeUnobserve.call(this,el)};'ready'`)
				browser.click(`[data-close-project="p02"]`)
				browser.waitFor("closing active tab chooses neighbor", `location.search`, "?project_id=p03")
				browser.waitFor("closed tab", `String(!document.querySelector('[data-project-tab="p02"]'))`, "true")
				browser.waitFor("closed tab released by corner observer", `String(window.closedTabShapeReleased && !window.closedTabShape.isConnected)`, "true")
				browser.evaluate(`ResizeObserver.prototype.unobserve=window.originalResizeUnobserve;delete window.originalResizeUnobserve;delete window.closedTabShape;'restored'`)
				key("Home", "Home")
				browser.click("#project-selector-trigger")
				browser.waitFor("full selector", `String(document.getElementById('project-selector-dialog').open)`, "true")

				if got := browser.evaluate(`String(Math.abs(document.getElementById('new-project-btn').getBoundingClientRect().height - document.querySelector('[data-project-selector-option]').getBoundingClientRect().height) < 1 && getComputedStyle(document.getElementById('new-project-btn').parentElement).borderBottomWidth === '1px' && Math.abs(document.getElementById('new-project-btn').parentElement.getBoundingClientRect().width - document.querySelector('#project-selector-dialog [data-searchable-selector-panel]').getBoundingClientRect().width) < 1)`); got != "true" {
					t.Fatal("create row must match option height and have a separator", got)
				}
				var plusPoint struct{ X, Y float64 }
				if err := json.Unmarshal([]byte(browser.evaluate(`JSON.stringify((function(){var r=document.getElementById('project-selector-trigger').getBoundingClientRect();return {X:r.x+r.width/2,Y:r.y+r.height/2};})())`)), &plusPoint); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 4; i++ {
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": plusPoint.X, "y": plusPoint.Y}, nil)
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": plusPoint.X, "y": plusPoint.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
					browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": plusPoint.X, "y": plusPoint.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
					if got := browser.evaluate(`String(getComputedStyle(document.getElementById('project-selector-trigger')).backgroundColor !== 'rgba(0, 0, 0, 0)')`); got != "true" {
						t.Fatal("plus highlight flashes off when toggling menu")
					}
				}
				browser.click("#project-selector-search")
				if got := browser.evaluate(`String(getComputedStyle(document.getElementById('project-selector-trigger')).backgroundColor !== 'rgba(0, 0, 0, 0)')`); got != "true" {
					t.Fatal("plus must stay highlighted while its menu is open and pointer leaves")
				}
				browser.typeText("Project p02")
				browser.click(`[data-project-selector-option][data-project-id="p02"]`)
				browser.waitFor("selector reopens a closed project tab", `String(location.search === '?project_id=p02' && !!document.querySelector('[data-project-tab="p02"][aria-selected="true"]'))`, "true")
				browser.waitFor("opened tab automatically saved", `String(JSON.parse(document.getElementById('desktop-project-titlebar').dataset.pinnedProjects).includes('p02'))`, "true")
				browser.evaluateAwait(`new Promise(resolve => { function check() { fetch('/tasks').then(r=>r.text()).then(html=> { if (html.includes('data-project-tab="p02"')) resolve('saved'); else setTimeout(check,20); }); } check(); })`)
				// History restoration updates both tab selection and sidebar URLs.
				browser.navigateHistory(-1)
				browser.waitFor("history project", `document.getElementById('project-selector').value`, "p03")
				browser.waitFor("history sidebar scope", `String(Array.from(document.querySelectorAll('[data-nav-base]')).every(a=>a.getAttribute('href').includes('project_id=p03')))`, "true")
				browser.click("#project-selector-trigger")
				browser.waitFor("add menu opens", `String(document.getElementById('project-selector-dialog').open)`, "true")
				browser.click("#project-selector-search")
				browser.typeText("no matching project")
				browser.click("#new-project-btn")
				browser.waitFor("create action loads existing project form route", `String(!!document.querySelector('#new-project-container #create-project-fixture') && !document.getElementById('project-selector-dialog').open)`, "true")

				checkActiveTabClose(browser)

			})
			if desktop {
				mu.Lock()
				expected := strings.Join(pins, ",")
				selected = "p00"
				mu.Unlock()
				// A new browser process/profile has no prior sessionStorage or DOM.
				runComposerFocusCDP(t, chrome, server.URL+"/chat", "project-tabs-restart", func(browser *composerFocusCDP) {
					browser.waitFor("active page restored after fresh startup", `location.pathname + location.search`, "/schedule?project_id=p00")
					browser.waitFor("opened tabs restored in saved order after restart", `Array.from(document.querySelectorAll('[data-project-tab]')).map(tab=>tab.dataset.projectTab).join(',')`, expected)
					browser.evaluate(`(function(){document.querySelector('[data-project-tab="p02"]').click();return 'selected';})()`)
					browser.waitFor("select tab to keep", `document.getElementById('project-selector').value`, "p02")
					browser.waitFor("selected tab navigation", `location.search`, "?project_id=p02")
					browser.evaluate(`(function(){var ids=Array.from(document.querySelectorAll('[data-close-project]')).map(button=>button.dataset.closeProject).filter(id=>id!=='p02');ids.forEach(id=>document.querySelector('[data-close-project="'+id+'"]').click());return 'closed';})()`)
					browser.waitFor("last tab cannot close", `String(document.querySelectorAll('[data-project-tab]').length === 1 && document.querySelector('[data-close-project]').disabled)`, "true")
					browser.waitFor("last tab does not overflow", `(function(){var list=document.getElementById('desktop-project-tabs');return String(list.scrollWidth===list.clientWidth && list.scrollHeight===list.clientHeight);})()`, "true")
					browser.waitFor("plus follows the only tab", `(() => {
                        const gap = document.getElementById('project-selector-trigger').getBoundingClientRect().left - document.querySelector('.desktop-project-tab').getBoundingClientRect().right;
                        return String(gap >= 0 && gap < 16);
                    })()`, "true")
					browser.waitFor("tab strip suppresses native scrollbar chrome", `(function(){var style=getComputedStyle(document.getElementById('desktop-project-tabs'));return style.overflowY+':'+style.scrollbarWidth;})()`, "hidden:none")
					browser.evaluate(`(function(){document.querySelector('[data-close-project]').click(); document.querySelector('[data-project-tab]').dispatchEvent(new KeyboardEvent('keydown', {key: 'Delete', bubbles: true}));return 'attempted';})()`)
					browser.waitFor("last tab survives click and Delete", `String(document.querySelectorAll('[data-project-tab]').length === 1)`, "true")
				})
			}
			mu.Lock()
			final := strings.Join(pins, ",")
			mu.Unlock()
			if desktop && !strings.Contains(final, "p02") {
				t.Fatal("opened tab not persisted", final)
			}
		})
	}
}

func TestBrowserFunctional_AllProjectsTabCanCloseAndReopen(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, desktop := range []bool{false, true} {
		t.Run(fmt.Sprint(desktop), func(t *testing.T) {
			var mu sync.Mutex
			var pins []string
			selected := "a"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/wails/runtime.js" {
					w.Header().Set("Content-Type", "text/javascript")
					fmt.Fprint(w, "export const Window = {};")
					return
				}
				if r.URL.Path == "/ui/preferences" {
					var req struct {
						Pins      *[]string `json:"pinned_project_ids"`
						ProjectID string    `json:"project_id"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						http.Error(w, err.Error(), 400)
						return
					}
					mu.Lock()
					if req.Pins != nil {
						pins = append([]string{}, (*req.Pins)...)
					}
					if req.ProjectID != "" {
						selected = req.ProjectID
					}
					mu.Unlock()
					w.WriteHeader(204)
					return
				}
				if r.URL.Path != "/tasks" && r.URL.Path != "/chat" {
					w.WriteHeader(204)
					return
				}
				mu.Lock()
				id := r.URL.Query().Get("project_id")
				if id == "" {
					id = selected
				}
				var saved []string
				if pins != nil {
					saved = append([]string{}, pins...)
				}
				mu.Unlock()
				w.Header().Set("Content-Type", "text/html")
				if r.Header.Get("HX-Request") == "true" {
					fmt.Fprintf(w, `<div id="loaded-project">%s</div>`, id)
					return
				}
				ctx := layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), desktop), layout.UIPreferences{PinnedProjectIDs: saved})
				if err := layout.Base("Tasks", []models.Project{{ID: "a", Name: "Alpha"}}, id).Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id=a", "all-projects-pin", func(b *composerFocusCDP) {
				b.waitFor("default tabs", `Array.from(document.querySelectorAll('[data-project-tab]')).map(t=>t.dataset.projectTab).join(',')`, "__all_projects__,a")
				// Inactive tabs reveal their close button only on hover or focus.
				var closePoint struct{ X, Y float64 }
				if err := json.Unmarshal([]byte(b.evaluate(`JSON.stringify((function(){var r=document.querySelector('[data-close-project="__all_projects__"]').getBoundingClientRect();return {X:r.x+r.width/2,Y:r.y+r.height/2};})())`)), &closePoint); err != nil {
					t.Fatal(err)
				}
				b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": closePoint.X, "y": closePoint.Y}, nil)
				b.waitFor("inactive All Projects close revealed", `getComputedStyle(document.querySelector('[data-close-project="__all_projects__"]')).opacity`, "1")
				b.click(`[data-close-project="__all_projects__"]`)
				b.waitFor("closed", `String(!document.querySelector('[data-project-tab="__all_projects__"]'))`, "true")
				waitSaved := func(want string) {
					for deadline := time.Now().Add(3 * time.Second); ; {
						mu.Lock()
						got := strings.Join(pins, ",")
						mu.Unlock()
						if got == want {
							return
						}
						if time.Now().After(deadline) {
							t.Fatalf("pins=%s want %s", got, want)
						}
						time.Sleep(10 * time.Millisecond)
					}
				}
				waitSaved("a")
				b.reload()
				b.waitFor("stays closed after reload", `String(typeof window.openVibelyProjectTabsSync==='function' && document.querySelectorAll('[data-project-tab]').length===1 && !document.querySelector('[data-project-tab="__all_projects__"]'))`, "true")
				b.click("#project-selector-trigger")
				b.click(`[data-project-selector-option][data-project-id="__all_projects__"]`)
				b.waitFor("reopened from plus", `String(!!document.querySelector('[data-project-tab="__all_projects__"][aria-selected="true"]') && location.search.includes('__all_projects__'))`, "true")
				waitSaved("a,__all_projects__")
				b.click(`[data-close-project="__all_projects__"]`)
				b.waitFor("active close returns to neighbor", `String(!document.querySelector('[data-project-tab="__all_projects__"]') && document.getElementById('project-selector').value==='a' && location.search==='?project_id=a')`, "true")
				waitSaved("a")
			})
		})
	}
}

func TestBrowserFunctional_CombinedTabMenuOpensEachCopysSettings(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	const tab, remote = "__repo_0123456789abcdef", "r-0123456789abcdef-p"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if strings.HasSuffix(r.URL.Path, "/edit") {
			fmt.Fprintf(w, `<div id="settings-project">%s</div>`, r.URL.Path)
			return
		}
		if r.URL.Path != "/tasks" {
			w.WriteHeader(204)
			return
		}
		if r.Header.Get("HX-Request") == "true" {
			fmt.Fprint(w, `<div></div>`)
			return
		}
		ctx := layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), true), layout.UIPreferences{PinnedProjectIDs: []string{"b", tab}})
		ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{{ID: tab, Name: "Foo", Members: []layout.SharedMember{{ID: "a", Name: "Foo", Machine: "Local"}, {ID: remote, Name: "Foo", Machine: "Pi"}}}})
		if err := layout.Base("Tasks", []models.Project{{ID: "a", Name: "Foo"}, {ID: "b", Name: "Bar"}}, "b").Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id=b", "combined-tab-menu", func(b *composerFocusCDP) {
		b.waitFor("combined tab", `String(typeof window.openVibelyProjectTabsSync==='function' && !!document.querySelector('[data-project-tab="`+tab+`"]'))`, "true")
		openMenu := func(id string) {
			b.evaluate(`(function(){var t=document.querySelector('[data-project-tab="` + id + `"]'),r=t.getBoundingClientRect();t.dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,clientX:r.x+10,clientY:r.y+10}));return 'ok';})()`)
		}
		visibleItems := `document.getElementById('project-tab-menu').matches(':popover-open') && Array.from(document.querySelectorAll('#project-tab-menu [role=menuitem]:not([hidden])')).map(i=>i.textContent).join('|')`
		openMenu(tab)
		b.waitFor("one item per copy", visibleItems, "Settings · Local|Settings · Pi")
		b.click(`[data-project-settings-copy="` + remote + `"]`)
		b.waitFor("Pi copy settings", `document.getElementById('settings-project')?.textContent || ''`, "/projects/"+remote+"/edit")
		openMenu("b")
		b.waitFor("normal tab keeps single item", visibleItems, "Project Settings")
	})
}

func TestBrowserFunctional_ServerSettingsRegroup(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projects := []models.Project{{ID: "local-one", Name: "OpenVibely"}}
	group := layout.SharedProject{ID: "__repo_1234567890abcdef", Name: "OpenVibely", Members: []layout.SharedMember{{ID: "local-one", Name: "OpenVibely", Machine: "Local"}, {ID: "r-1234567890abcdef-remote-one", Name: "OpenVibely", Machine: "Remote"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/wails/runtime.js" {
			w.Header().Set("Content-Type", "text/javascript")
			fmt.Fprint(w, `export const Window={};`)
			return
		}
		if r.URL.Path == "/ui/preferences" {
			w.WriteHeader(204)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		ctx := layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), true), layout.UIPreferences{PinnedProjectIDs: []string{"local-one"}})
		if r.URL.Path == "/ui/project-catalog" {
			ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{group})
			_ = layout.ProjectCatalog(projects, "local-one").Render(ctx, w)
			return
		}
		if r.URL.Path != "/servers" {
			w.WriteHeader(204)
			return
		}
		_ = Servers(projects, "local-one", ServersPageData{DesktopMode: true}).Render(ctx, w)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/servers?project_id=local-one", "audit-settings-regroup", func(b *composerFocusCDP) {
		b.waitFor("tabs ready", `String(!!window.openVibelyProjectTabsRender)`, "true")
		b.evaluate(`openServerModal();document.getElementById('server_password').value='keep me';window.dispatchEvent(new Event('openvibely-servers-changed')); 'sent'`)
		b.waitFor("catalog loaded", `String(!!window.openVibelySharedProjects['__repo_1234567890abcdef'])`, "true")
		b.waitFor("plugin sidebar grouped", `document.getElementById('plugin-pages-nav').dataset.pluginProject`, group.ID)
		b.waitFor("settings sidebar grouped", `String(document.getElementById('project-selector').value==='__repo_1234567890abcdef' && document.getElementById('task-list-groups').getAttribute('hx-get')==='/tasks/sidebar?project_id=__repo_1234567890abcdef' && location.pathname==='/servers')`, "true")
		b.waitFor("modal and return scope preserved", `String(document.getElementById('server_modal').open && document.getElementById('server_password').value==='keep me' && Array.from(document.querySelectorAll('[data-settings-back]')).every(x=>x.getAttribute('href')==='/tasks?project_id=__repo_1234567890abcdef'))`, "true")
		t.Log("state:", b.evaluate(`JSON.stringify({tabs:Array.from(document.querySelectorAll('[data-project-tab]')).map(x=>x.dataset.projectTab),selection:document.getElementById('project-selector').value,list:document.getElementById('task-list-groups').getAttribute('hx-get'),url:location.pathname+location.search})`))
	})
}

func TestBrowserFunctional_SettingsRegroupReloadsRetainedLists(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, page := range []string{"analytics", "automations"} {
		t.Run(page, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/ui/preferences" {
					w.WriteHeader(204)
					return
				}
				if r.URL.Path == "/servers" {
					fmt.Fprint(w, `<div id="servers-container">Servers</div>`)
					return
				}
				if r.URL.Path != "/"+page {
					w.WriteHeader(204)
					return
				}
				if r.Header.Get("HX-Request") == "true" {
					fmt.Fprintf(w, `<div id="loaded-scope">%s</div>`, r.URL.Query().Get("project_id"))
					return
				}
				_ = layout.Base("Workspace", []models.Project{{ID: "local", Name: "Local"}}, "local").Render(r.Context(), w)
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/"+page+"?project_id=local", "retained-"+page, func(b *composerFocusCDP) {
				b.waitFor("navigation ready", `String(!!window.workspaceNavigation)`, "true")
				b.evaluate(`document.getElementById('main-content').innerHTML='<div id="old-list">Local</div>';htmx.ajax('GET','/servers?project_id=local',{target:'#main-content',swap:'innerHTML'});'opening'`)
				b.waitFor("retained", `String(!!document.querySelector('#settings-retained-workspace #old-list')&&!!document.getElementById('servers-container'))`, "true")
				b.evaluate(`window.dispatchEvent(new CustomEvent('openvibely-workspace-scope-changed',{detail:{projectID:'__repo_group'}}));'changed'`)
				b.waitFor("settings remains", `String(!!document.getElementById('servers-container')&&!document.getElementById('loaded-scope'))`, "true")
				b.evaluate(`window.workspaceNavigation.back();'back'`)
				b.waitFor("group loaded", `document.getElementById('loaded-scope')?.textContent||''`, "__repo_group")
				b.waitFor("old page removed", `String(!document.getElementById('old-list')&&!document.getElementById('settings-retained-workspace')&&location.search==='?project_id=__repo_group')`, "true")
			})
		})
	}
}

func TestBrowserFunctional_ChatStartupRegroup(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projects := []models.Project{{ID: "local-one", Name: "OpenVibely"}}
	group := layout.SharedProject{ID: "__repo_1234567890abcdef", Name: "OpenVibely", Members: []layout.SharedMember{{ID: "local-one", Name: "OpenVibely", Machine: "Local"}, {ID: "r-1234567890abcdef-remote-one", Name: "OpenVibely", Machine: "Remote"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/wails/runtime.js" {
			w.Header().Set("Content-Type", "text/javascript")
			fmt.Fprint(w, `export const Window={};`)
			return
		}
		if r.URL.Path == "/ui/preferences" {
			w.WriteHeader(204)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		ctx := layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), true), layout.UIPreferences{PinnedProjectIDs: []string{"local-one"}})
		if r.URL.Path == "/ui/project-catalog" {
			ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{group})
			_ = layout.ProjectCatalog(projects, "local-one").Render(ctx, w)
			return
		}
		if r.URL.Path != "/chat" {
			w.WriteHeader(204)
			return
		}
		_ = layout.Base("Chat", projects, "local-one").Render(ctx, w)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id=local-one", "audit-settings-regroup", func(b *composerFocusCDP) {
		b.waitFor("tabs ready", `String(!!window.openVibelyProjectTabsRender)`, "true")
		b.evaluate(`document.body.insertAdjacentHTML('beforeend','<dialog id=server_modal><input id=server_password></dialog>');document.getElementById('server_modal').showModal();document.getElementById('server_password').value='keep me';window.dispatchEvent(new Event('openvibely-servers-changed')); 'sent'`)
		b.waitFor("catalog loaded", `String(!!window.openVibelySharedProjects['__repo_1234567890abcdef'])`, "true")
		b.waitFor("settings sidebar grouped", `String(document.getElementById('project-selector').value==='__repo_1234567890abcdef' && document.getElementById('task-list-groups').getAttribute('hx-get')==='/tasks/sidebar?project_id=__repo_1234567890abcdef' && location.pathname==='/chat')`, "true")
		b.waitFor("modal and return scope preserved", `String(document.getElementById('server_modal').open && document.getElementById('server_password').value==='keep me' && location.search==='?project_id=local-one')`, "true")
		t.Log("state:", b.evaluate(`JSON.stringify({tabs:Array.from(document.querySelectorAll('[data-project-tab]')).map(x=>x.dataset.projectTab),selection:document.getElementById('project-selector').value,list:document.getElementById('task-list-groups').getAttribute('hx-get'),url:location.pathname+location.search})`))
	})
}

func TestBrowserFunctional_ListScopeRefreshAfterDialog(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, page := range []string{"automations", "analytics"} {
		t.Run(page, func(t *testing.T) {
			projects := []models.Project{{ID: "local", Name: "Local"}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path != "/"+page {
					w.WriteHeader(204)
					return
				}
				if r.Header.Get("HX-Request") == "true" {
					if page == "automations" {
						_ = AutomationsContent(nil, r.URL.Query().Get("project_id")).Render(r.Context(), w)
					} else {
						fmt.Fprintf(w, `<div id="refreshed-scope">%s</div>`, r.URL.Query().Get("project_id"))
					}
					return
				}
				if page == "automations" {
					_ = AutomationsPage(projects, "local", nil, false).Render(r.Context(), w)
				} else {
					_ = Analytics(projects, &projects[0]).Render(r.Context(), w)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/"+page+"?project_id=local", "scope-dialog-"+page, func(b *composerFocusCDP) {
				if page == "automations" {
					b.waitFor("ready", `String(!!window.openAutomationNewModal)`, "true")
					b.evaluate(`document.getElementById('automation-template-modal').showModal();'open'`)
				} else {
					b.waitFor("preview ready", `String(!!document.querySelector('dialog[data-analytics-preview]'))`, "true")
					b.evaluate(`document.querySelector('dialog[data-analytics-preview]').showModal();'open'`)
				}
				b.evaluate(`window.dispatchEvent(new CustomEvent('openvibely-workspace-scope-changed',{detail:{projectID:'__repo_group'}}));'changed'`)
				b.waitFor("dialog preserved", `String(!!document.querySelector('dialog[open]')&&!document.getElementById('refreshed-scope'))`, "true")
				b.evaluate(`document.querySelector('dialog[open]').close();document.activeElement.blur();'closed'`)
				if page == "automations" {
					b.waitFor("creation scope updated despite identical empty cards", `document.querySelector('#automation-custom-form [name="project_id"]').value`, "__repo_group")
					b.waitFor("form action updated", `String(document.getElementById('automation-custom-form').getAttribute('hx-post').includes('project_id=__repo_group'))`, "true")
				} else {
					b.waitFor("combined data fetched", `document.getElementById('refreshed-scope')?.textContent||''`, "__repo_group")
				}
			})
		})
	}
}

func TestBrowserFunctional_AnalyticsScopePreservesInflightPreview(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/release" {
			once.Do(func() { close(release) })
			return
		}
		if r.URL.Path != "/analytics" {
			w.WriteHeader(204)
			return
		}
		if r.Header.Get("HX-Request") == "true" {
			<-release
			fmt.Fprint(w, `<div id="audit-new-scope">shared</div>`)
			return
		}
		p := models.Project{ID: "local", Name: "Local"}
		_ = Analytics([]models.Project{p}, &p).Render(r.Context(), w)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/analytics?project_id=local", "audit-inflight", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(!!document.querySelector('dialog[data-analytics-preview]'))`, "true")
		b.evaluate(`document.body.addEventListener('htmx:beforeRequest',()=>{window.auditSent=true});window.dispatchEvent(new CustomEvent('openvibely-workspace-scope-changed',{detail:{projectID:'__repo_group'}}));'sent'`)
		b.waitFor("request underway", `String(!!window.auditSent)`, "true")
		b.evaluate(`document.querySelector('dialog[data-analytics-preview]').showModal();'open'`)
		b.waitFor("preview open", `String(!!document.querySelector('dialog[open]'))`, "true")
		b.evaluate(`document.body.addEventListener('htmx:afterRequest',()=>{window.auditResponseFinished=true});fetch('/release');'released'`)
		b.waitFor("response finished", `String(!!window.auditResponseFinished)`, "true")
		b.waitFor("preview preserved", `String(!!document.querySelector('dialog[open]')&&!document.getElementById('audit-new-scope'))`, "true")
		b.evaluate(`document.querySelector('dialog[open]').close();'closed'`)
		b.waitFor("new content", `String(!!document.getElementById('audit-new-scope'))`, "true")
		b.waitFor("preview destroyed", `String(!document.querySelector('dialog[open]'))`, "true")
	})
}

func TestBrowserFunctional_AllProjectsPluginNavServerChanges(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projects := []models.Project{{ID: "local", Name: "Local"}}
	const remoteID = "r-1234567890abcdef-one"
	var connected atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		ctx := r.Context()
		w.Header().Set("Content-Type", "text/html")
		if connected.Load() {
			ctx = layout.WithRemoteServers(ctx, []layout.RemoteServer{{ID: "1234567890abcdef", Name: "Remote", Projects: []layout.RemoteProject{{ID: remoteID, Name: "One"}}}})
		}
		switch r.URL.Path {
		case "/tasks":
			_ = layout.Base("Tasks", projects, r.URL.Query().Get("project_id")).Render(ctx, w)
		case "/ui/project-catalog":
			_ = layout.ProjectCatalog(projects, r.URL.Query().Get("current")).Render(ctx, w)
		case "/plugin-pages/nav":
			scope := r.URL.Query().Get("project_id")
			if scope != "local" && scope != remoteID && scope != models.AllProjectsID {
				t.Errorf("unexpected sidebar scope: %s", r.URL)
			}
			if scope != remoteID {
				fmt.Fprint(w, `<li id="local-page">Local</li>`)
			}
			if scope != "local" && connected.Load() {
				fmt.Fprint(w, `<li id="remote-page">Remote</li>`)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id="+models.AllProjectsID, "plugin-server-changes", func(b *composerFocusCDP) {
		b.waitFor("local pages loaded", `document.getElementById('plugin-pages-nav')?.textContent.trim() || ''`, "Local")
		b.evaluate(`document.getElementById('main-content').innerHTML='<input id="draft" value="keep me">'; 'ready'`)
		for _, online := range []bool{true, false} {
			connected.Store(online)
			b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed')); 'sent'`)
			want := "Local"
			if online {
				want += "Remote"
			}
			b.waitFor("sidebar reflects connected servers", `document.getElementById('plugin-pages-nav')?.textContent.trim() || ''`, want)
			b.waitFor("workspace preserved", `String(location.search==='?project_id=__all_projects__' && document.getElementById('draft')?.value==='keep me')`, "true")
		}
	})

	connected.Store(true)
	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id=local", "plugin-local-unchanged", func(b *composerFocusCDP) {
		b.waitFor("initial sidebar", `document.getElementById('plugin-pages-nav')?.textContent.trim() || ''`, "Local")
		b.evaluate(`window.catalogUpdates=0;window.navRequests=0;window.addEventListener('openvibely-project-catalog-updated',()=>window.catalogUpdates++);document.getElementById('plugin-pages-nav').addEventListener('htmx:beforeRequest',()=>window.navRequests++);'ready'`)
		for i, event := range []string{"live-transport-connected", "openvibely-servers-changed"} {
			connected.Store(i == 0)
			b.evaluate(`window.dispatchEvent(new Event('` + event + `'));'sent'`)
			b.waitFor("catalog refreshed", `String(window.catalogUpdates)`, fmt.Sprint(i+1))
		}
		if got := b.evaluate(`String(window.navRequests)`); got != "0" {
			t.Errorf("unchanged local sidebar made %s extra requests", got)
		}
	})
	connected.Store(true)
	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id="+remoteID, "plugin-remote-changes", func(b *composerFocusCDP) {
		b.waitFor("remote sidebar", `document.getElementById('plugin-pages-nav')?.textContent.trim() || ''`, "Remote")
		connected.Store(false)
		b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed'));'sent'`)
		b.waitFor("offline sidebar cleared", `String(document.getElementById('plugin-pages-nav')?.childElementCount)`, "0")
	})
}
