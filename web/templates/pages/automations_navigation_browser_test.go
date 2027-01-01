package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestAutomationPortfolioUsesSearchableSingleColumnCards(t *testing.T) {
	cards := []models.AutomationCard{
		{
			Automation: models.Automation{
				ID:             "automation-native",
				Name:           "Native Delivery",
				Description:    "Deliver approved suggestions",
				LifecycleState: models.AutomationActive,
				HealthState:    models.AutomationHealthHealthy,
			},
			Version: models.AutomationVersion{Version: 3, AdapterKey: "native_sdlc"},
		},
		{
			Automation: models.Automation{
				ID:             "automation-paused",
				Name:           "Paused Delivery",
				LifecycleState: models.AutomationPaused,
				HealthState:    models.AutomationHealthHealthy,
			},
			Version: models.AutomationVersion{Version: 1, AdapterKey: "custom"},
		},
	}

	var out bytes.Buffer
	if err := AutomationsContent(cards, "project-search").Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation portfolio: %v", err)
	}
	body := out.String()

	for _, want := range []string{
		`id="automations-container"`,
		`data-search-container`,
		`data-card-search="automations"`,
		`placeholder="Search automations..."`,
		`data-search-no-results`,
		`class="grid grid-cols-1 gap-4`,
		`class="card bg-base-100 shadow-sm border border-base-300 cursor-pointer hover:border-primary/40 hover:shadow-md transition-all w-full min-w-0 max-w-full focus:outline-none focus-visible:ring-1 focus-visible:ring-base-content/50 focus-visible:ring-inset"`,
		`role="link" tabindex="0" aria-label="Open Automation Native Delivery"`,
		`role="link" tabindex="0" aria-label="Open Automation Paused Delivery"`,
		`data-automation-url="/automations/automation-native?project_id=project-search"`,
		`data-automation-url="/automations/automation-paused?project_id=project-search"`,
		`onkeydown="if (event.target !== this || event.repeat || (event.key !== 'Enter' && event.key !== ' ')) return; event.preventDefault(); window.openVibelyNavigate(this.dataset.automationUrl)"`,
		`class="card-body relative"`,
		`class="absolute top-4 right-4"`,
		`data-automation-card-action`,
		`onclick="event.stopPropagation()"`,
		`class="dropdown dropdown-end"`,
		`onclick="handleDropdownToggle(event)"`,
		`data-automation-card-edit="automation-native"`,
		`data-automation-edit-url="/automations/automation-native/builder?project_id=project-search"`,
		`type="button" class="w-full" data-automation-card-edit="automation-native"`,
		`onclick="event.stopPropagation(); openAutomationCardEdit(this)"`,
		`data-automation-card-delete="automation-native"`,
		`class="text-error"`,
		`id="delete-automation-card-modal"`,
		`id="delete-automation-card-name"`,
		`id="delete-automation-card-form"`,
		`data-automation-delete-url="/automations/automation-native/delete?project_id=project-search"`,
		`data-automation-card-pause="automation-native"`,
		`hx-post="/automations/automation-native/pause?project_id=project-search"`,
		`data-automation-lifecycle-form="pause-automation-card-form-automation-native"`,
		`id="pause-automation-card-form-automation-native" class="hidden" method="post" action="/automations/automation-native/pause?project_id=project-search"`,
		`data-automation-card-resume="automation-paused"`,
		`hx-post="/automations/automation-paused/resume?project_id=project-search"`,
		`data-automation-lifecycle-form="resume-automation-card-form-automation-paused"`,
		`id="resume-automation-card-form-automation-paused" class="hidden" method="post" action="/automations/automation-paused/resume?project_id=project-search"`,
		`class="pr-12 min-w-0 max-w-full"`,
		`class="font-bold"`,
		`class="text-sm opacity-60 mt-1 line-clamp-2"`,
		`data-search-card`,
		`data-search-text="Native Delivery Deliver approved suggestions native_sdlc active healthy"`,
		`onclick="event.stopPropagation(); openAutomationCardDelete(this)"`,
		`onsubmit="event.preventDefault(); event.stopImmediatePropagation(); window.openVibelySubmitNavigate(this); return false;"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected compact searchable Automation portfolio to contain %q", want)
		}
	}
	for _, forbidden := range []string{
		"md:grid-cols-2",
		"xl:grid-cols-3",
		`class="truncate text-lg font-semibold"`,
		`class="card-body min-w-0 p-5"`,
		`data-automation-card-edit="automation-native" type="submit"`,
		`data-automation-card-edit="automation-native">Edit</button></form>`,
		"Published autonomous processes explicitly created or registered for this project.",
		"Operational work summary",
		"Last activity",
		"Next activity",
		"linked resources",
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("expected compact Automation cards to omit %q", forbidden)
		}
	}

	var filtered bytes.Buffer
	filteredState := CardListState{ProjectID: "project-search", Search: "Paused Delivery"}
	if err := AutomationsContentPageWithState(cards[1:], "project-search", true, filteredState).Render(context.Background(), &filtered); err != nil {
		t.Fatalf("render filtered paginated Automation portfolio: %v", err)
	}
	filteredBody := filtered.String()
	for _, want := range []string{
		`data-card-pagination-has-more="true"`,
		`data-card-search-initial="Paused Delivery"`,
		`data-automation-url="/automations/automation-paused?project_id=project-search"`,
		`role="link" tabindex="0" aria-label="Open Automation Paused Delivery"`,
		`focus:outline-none focus-visible:ring-1 focus-visible:ring-base-content/50 focus-visible:ring-inset`,
	} {
		if !strings.Contains(filteredBody, want) {
			t.Errorf("expected filtered paginated Automation portfolio to contain %q", want)
		}
	}
}

func TestBrowserFunctional_CatalogCardsSuppressPointerFocusFlashButKeepKeyboardFocusVisible(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projectID := "project-catalog-focus"
	automations := []models.AutomationCard{{
		Automation: models.Automation{
			ID:             "automation-focus-card",
			Name:           "Focus Automation",
			LifecycleState: models.AutomationActive,
			HealthState:    models.AutomationHealthHealthy,
		},
		Version: models.AutomationVersion{Version: 1, AdapterKey: "custom"},
	}}
	skills := []SkillCard{{
		Handle:      "focus_skill",
		Name:        "Focus Skill",
		Scope:       "project",
		Source:      "project",
		Enabled:     true,
		Description: "Mouse-down focus should stay visually quiet.",
	}}

	var base bytes.Buffer
	if err := layout.Base("Catalog focus", nil, projectID).Render(context.Background(), &base); err != nil {
		t.Fatalf("render catalog focus base: %v", err)
	}
	var automationFragment bytes.Buffer
	if err := AutomationsContentPage(automations, projectID, false).Render(context.Background(), &automationFragment); err != nil {
		t.Fatalf("render Automation focus fragment: %v", err)
	}
	var skillsFragment bytes.Buffer
	if err := SkillsContentForProjectPage(skills, true, projectID, false).Render(context.Background(), &skillsFragment); err != nil {
		t.Fatalf("render Skills focus fragment: %v", err)
	}
	page := strings.Replace(base.String(), "</body>", automationFragment.String()+skillsFragment.String()+"</body>", 1)
	for _, external := range []string{
		static.URL("app.css"),
		static.URL("app-utilities.css"),
		static.URL("vendor/htmx.min.js"),
		static.URL("vendor/idiomorph-ext.min.js"),
		static.URL("vendor/marked.min.js"),
		static.URL("vendor/highlight.min.js"),
		"wails://wails/runtime.js",
	} {
		replacement := "/empty.js"
		if strings.HasSuffix(external, ".css") {
			replacement = "/empty.css"
		}
		page = strings.ReplaceAll(page, external, replacement)
	}
	page = strings.Replace(page, "</head>", `<style>
		.card { display: block; width: 460px; min-height: 96px; margin: 24px; border: 1px solid rgb(61, 66, 77); border-radius: 12px; background: white; }
		.card-body { padding: 16px; }
		.hidden { display: none !important; }
		.focus\:outline-none:focus { outline: 2px solid transparent; outline-offset: 2px; }
		.focus-visible\:ring-1:focus-visible { --tw-ring-shadow: 0 0 0 1px var(--tw-ring-color) inset; box-shadow: var(--tw-ring-offset-shadow, 0 0 #0000), var(--tw-ring-shadow, 0 0 #0000), var(--tw-shadow, 0 0 #0000); }
		.focus-visible\:ring-base-content\/50:focus-visible { --tw-ring-color: rgb(160 160 160 / .5); }
		.dropdown-content { display: none; }
	</style></head>`, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/empty.css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = w.Write([]byte(""))
		case "/empty.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write([]byte(""))
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(page))
		}
	}))
	defer server.Close()

	runComposerFocusCDP(t, chrome, server.URL, "catalog-card-focus-flash", func(browser *composerFocusCDP) {
		browser.waitFor("catalog focus cards", `(function() {
			return document.readyState === 'complete' && document.querySelector('[data-automation-url]') && document.querySelector('[data-skill-handle="focus_skill"]') ? 'ready' : 'waiting';
		})()`, "ready")

		mousePress := func(selector string) string {
			coords := browser.evaluate(fmt.Sprintf(`(function(){
				var el = document.querySelector(%q);
				if (!el) return 'missing';
				el.scrollIntoView({block:'center',inline:'center'});
				var r = el.getBoundingClientRect();
				return JSON.stringify({x:r.left+r.width/2,y:r.top+r.height/2});
			})()`, selector))
			if coords == "missing" {
				t.Fatalf("mouse-down target %s missing", selector)
			}
			var point struct{ X, Y float64 }
			if err := json.Unmarshal([]byte(coords), &point); err != nil {
				t.Fatalf("decode mouse-down coordinates for %s: %v", selector, err)
			}
			browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point.X, "y": point.Y}, nil)
			// Hover has its own border color. Isolate the change caused by mouse-down.
			beforeBorder := browser.evaluate(fmt.Sprintf(`getComputedStyle(document.querySelector(%q)).borderTopColor`, selector))
			browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": point.X, "y": point.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
			return beforeBorder
		}
		mouseRelease := func(selector string) {
			coords := browser.evaluate(fmt.Sprintf(`(function(){var r=document.querySelector(%q).getBoundingClientRect();return JSON.stringify({x:r.left+r.width/2,y:r.top+r.height/2});})()`, selector))
			var point struct{ X, Y float64 }
			if err := json.Unmarshal([]byte(coords), &point); err != nil {
				t.Fatalf("decode mouse-release coordinates for %s: %v", selector, err)
			}
			browser.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": point.X, "y": point.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
		}
		visualState := func(selector string) string {
			return browser.evaluate(fmt.Sprintf(`(function(){
				var el = document.querySelector(%q);
				var cs = getComputedStyle(el);
				return [document.activeElement === el, el.matches(':focus-visible'), cs.outlineStyle, cs.outlineWidth, cs.boxShadow, cs.borderTopColor].join('|');
			})()`, selector))
		}

		for _, selector := range []string{`[data-automation-url]`, `[data-skill-handle="focus_skill"]`} {
			beforeBorder := mousePress(selector)
			got := visualState(selector)
			parts := strings.Split(got, "|")
			if len(parts) != 6 {
				t.Fatalf("unexpected visual state for %s: %q", selector, got)
			}
			if parts[2] != "none" {
				t.Fatalf("mouse-down on %s painted a focus outline: %q", selector, got)
			}
			if parts[4] != "none" {
				t.Fatalf("mouse-down on %s painted a focus ring/shadow: %q", selector, got)
			}
			if parts[5] != beforeBorder {
				t.Fatalf("mouse-down on %s changed border color: got %s, want %s (state %q)", selector, parts[5], beforeBorder, got)
			}
			mouseRelease(selector)
			// Card activation may open the skill editor; dismiss it before the next gesture.
			browser.evaluate(`document.querySelectorAll("dialog[open]").forEach(dialog => dialog.close()); "closed"`)
		}

		browser.click(`input[data-card-search="automations"]`)
		for i := 0; i < 40; i++ {
			browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Tab", "code": "Tab"}, nil)
			browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Tab", "code": "Tab"}, nil)
			if got := browser.evaluate(`document.activeElement && document.activeElement.matches('[data-automation-url]') ? 'true' : 'false'`); got == "true" {
				break
			}
			if i == 39 {
				t.Fatalf("native Tab traversal did not reach Automation card; active element was %s", browser.evaluate(`document.activeElement && document.activeElement.outerHTML || ''`))
			}
		}
		keyboardState := visualState(`[data-automation-url]`)
		parts := strings.Split(keyboardState, "|")
		if len(parts) != 6 || parts[1] != "true" || parts[4] == "none" {
			t.Fatalf("keyboard focus did not keep visible Automation focus ring: %q", keyboardState)
		}
	})
}

func TestBrowserFunctional_AutomationPortfolioCardsSupportKeyboardNavigationAcrossSearchAndPagination(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projectID := "project-automation-browser"
	cards := []models.AutomationCard{
		{
			Automation: models.Automation{
				ID:             "automation-active-browser",
				Name:           "Active Delivery",
				LifecycleState: models.AutomationActive,
				HealthState:    models.AutomationHealthHealthy,
			},
			Version: models.AutomationVersion{Version: 1, AdapterKey: "custom"},
		},
		{
			Automation: models.Automation{
				ID:             "automation-paused-browser",
				Name:           "Paused Delivery",
				LifecycleState: models.AutomationPaused,
				HealthState:    models.AutomationHealthHealthy,
			},
			Version: models.AutomationVersion{Version: 2, AdapterKey: "native_sdlc"},
		},
	}
	paginatedCard := models.AutomationCard{
		Automation: models.Automation{
			ID:             "automation-paginated-browser",
			Name:           "Paginated Delivery",
			LifecycleState: models.AutomationActive,
			HealthState:    models.AutomationHealthHealthy,
		},
		Version: models.AutomationVersion{Version: 3, AdapterKey: "custom"},
	}

	renderFragment := func(fragmentCards []models.AutomationCard, hasMore bool) string {
		var out bytes.Buffer
		if err := AutomationsContentPage(fragmentCards, projectID, hasMore).Render(context.Background(), &out); err != nil {
			t.Fatalf("render Automation browser fragment: %v", err)
		}
		return out.String()
	}
	var base bytes.Buffer
	if err := layout.Base("Automation browser", nil, projectID).Render(context.Background(), &base); err != nil {
		t.Fatalf("render Automation browser base: %v", err)
	}
	initialPage := strings.Replace(base.String(), "</body>", renderFragment(cards, true)+"</body>", 1)
	for _, external := range []string{
		static.URL("app.css"),
		static.URL("app-utilities.css"),
		static.URL("vendor/htmx.min.js"),
		static.URL("vendor/idiomorph-ext.min.js"),
		static.URL("vendor/marked.min.js"),
		static.URL("vendor/highlight.min.js"),
		"wails://wails/runtime.js",
	} {
		replacement := "/empty.js"
		if strings.HasSuffix(external, ".css") {
			replacement = "/empty.css"
		}
		initialPage = strings.ReplaceAll(initialPage, external, replacement)
	}
	initialPage = strings.Replace(initialPage, "</head>", `<style>
.hidden { display: none !important; }
.dropdown:not(.dropdown-open) > .dropdown-content { display: none; }
[data-card-select-id] { position: relative; display: block; width: 720px; min-height: 120px; margin: 16px; }
[data-card-select-id] > .card-body { position: relative; min-height: 88px; padding: 16px; }
[data-card-select-id] [data-automation-card-action] { position: absolute; top: 16px; right: 16px; z-index: 20; }
[data-card-select-id] [data-automation-card-action] .dropdown { position: relative; }
[data-card-select-id] [data-automation-card-action] [data-menu-dropdown] > button { position: relative; display: flex; width: 32px; height: 32px; align-items: center; justify-content: center; }
[data-card-select-id] [data-automation-card-action] [data-menu-dropdown] > button svg { width: 16px; height: 16px; }
[data-card-select-id] [data-automation-card-action] .dropdown-content { position: absolute; top: 100%; right: 0; z-index: 100; display: block; min-width: 192px; margin: 0; padding: 8px; visibility: hidden; pointer-events: none; }
[data-card-select-id] [data-automation-card-action] .dropdown.dropdown-open > .dropdown-content { visibility: visible; pointer-events: auto; }
[data-card-select-id] [data-automation-card-action] .dropdown-content li { display: block; }
[data-card-select-id] [data-automation-card-action] .dropdown-content button { display: block; width: 100%; min-height: 32px; }
</style></head>`, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/empty.css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = w.Write([]byte(""))
		case "/empty.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write([]byte(""))
		case "/automations":
			query := r.URL.Query()
			search := strings.TrimSpace(query.Get("search"))
			if search != "" {
				w.Header().Set("X-OpenVibely-Card-Page-Has-More", "false")
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(renderFragment([]models.AutomationCard{cards[1]}, false)))
				return
			}
			if query.Get("page") == "1" {
				w.Header().Set("X-OpenVibely-Card-Page-Has-More", "false")
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(renderFragment([]models.AutomationCard{paginatedCard}, false)))
				return
			}
			if query.Get("card_page") == "1" {
				w.Header().Set("X-OpenVibely-Card-Page-Has-More", "true")
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(renderFragment(cards, true)))
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(initialPage))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	targetURL := server.URL + "/automations?project_id=" + projectID
	runComposerFocusCDP(t, chrome, targetURL, "automation-portfolio-keyboard", func(browser *composerFocusCDP) {
		press := func(key, code, text string) {
			params := map[string]any{"type": "keyDown", "key": key, "code": code}
			if text != "" {
				params["text"] = text
				params["unmodifiedText"] = text
			}
			browser.call("Input.dispatchKeyEvent", params, nil)
			browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "code": code}, nil)
		}
		pressRepeated := func(key, code, text string) {
			params := map[string]any{"type": "keyDown", "key": key, "code": code, "autoRepeat": true}
			if text != "" {
				params["text"] = text
				params["unmodifiedText"] = text
			}
			for i := 0; i < 3; i++ {
				browser.call("Input.dispatchKeyEvent", params, nil)
			}
			browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "code": code}, nil)
		}
		cardSelector := func(id string) string {
			return fmt.Sprintf(`[data-card-select-id=%q]`, id)
		}
		cardURL := func(id string) string {
			selector := cardSelector(id)
			return browser.evaluate(fmt.Sprintf(`document.querySelector(%q).dataset.automationUrl`, selector))
		}
		navigationCount := func(url string) string {
			return browser.evaluate(fmt.Sprintf(`String(window.__automationNavigations.filter(function(value) { return value === %q; }).length)`, url))
		}
		closeDialogs := func() {
			browser.evaluate(`document.querySelectorAll('dialog[open]').forEach(function(dialog) { dialog.close(); }); document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true})); 'closed'`)
		}
		waitForNativeActionTarget := func(selector string) {
			browser.waitFor("native action target "+selector, fmt.Sprintf(`(function() {
					var el = document.querySelector(%q);
					if (!el) return 'missing';
					// elementFromPoint returns null off-viewport; an opened menu can extend below the fold.
					el.scrollIntoView({block: 'nearest', inline: 'nearest'});
					var rect = el.getBoundingClientRect();
					var hit = document.elementFromPoint(rect.left + rect.width / 2, rect.top + rect.height / 2);
					if (rect.width > 0 && rect.height > 0 && hit && (hit === el || el.contains(hit))) return 'ready';
					var describe = function(node) { return node ? node.tagName.toLowerCase() + (node.id ? '#' + node.id : '') + (typeof node.className === 'string' && node.className ? '.' + node.className.trim().split(/\s+/).slice(0, 4).join('.') : '') : 'none'; };
					return 'waiting: rect=' + Math.round(rect.left) + ',' + Math.round(rect.top) + ' ' + Math.round(rect.width) + 'x' + Math.round(rect.height) + ' viewport=' + innerWidth + 'x' + innerHeight + ' hit=' + describe(hit) + ' visibility=' + getComputedStyle(el).visibility + ' focus=' + describe(document.activeElement);
				})()`, selector), "ready")
		}
		assertCard := func(id, name string) {
			selector := cardSelector(id)
			wantURL := "/automations/" + id + "?project_id=" + projectID
			want := "link|0|Open Automation " + name + "|true|true|" + wantURL
			got := browser.evaluate(fmt.Sprintf(`(function() {
				var card = document.querySelector(%q);
				if (!card) return 'missing';
				return [card.getAttribute('role'), card.getAttribute('tabindex'), card.getAttribute('aria-label'), card.classList.contains('focus-visible:ring-1'), card.classList.contains('focus-visible:ring-base-content/50'), card.dataset.automationUrl].join('|');
			})()`, selector))
			if got != want {
				t.Fatalf("card %s accessibility state = %q, want %q", id, got, want)
			}
		}
		tabToCard := func(id string) {
			browser.click(`input[data-card-search]`)
			for i := 0; i < 40; i++ {
				// Escape releases an explicitly opened menu before continuing traversal.
				if browser.evaluate(`String(!!document.activeElement.closest('.dropdown'))`) == "true" {
					press("Escape", "Escape", "")
				}
				press("Tab", "Tab", "")
				got := browser.evaluate(`(function() {
					var active = document.activeElement;
					return active && active.getAttribute('data-card-select-id') || '';
				})()`)
				if got == id {
					return
				}
			}
			t.Fatalf("native Tab traversal did not reach card %s; active element was %s", id, browser.evaluate(`document.activeElement && document.activeElement.outerHTML || ''`))
		}
		exerciseActionIsolation := func(id string, actionSelectors []string) {
			parentURL := cardURL(id)
			moreSelector := cardSelector(id) + ` [data-automation-card-action] [data-menu-dropdown] > button`
			// Exercise the card's own interactive-descendant guard instead of
			// relying only on the action wrapper's propagation handler.
			browser.evaluate(fmt.Sprintf(`document.querySelector(%q).removeAttribute('onclick'); 'ready'`, cardSelector(id)+` [data-automation-card-action]`))
			browser.click(`input[data-card-search]`)
			for _, actionSelector := range actionSelectors {
				before := navigationCount(parentURL)
				browser.click(moreSelector)
				waitForNativeActionTarget(actionSelector)
				browser.click(actionSelector)
				if got := navigationCount(parentURL); got != before {
					t.Fatalf("nested mouse action %s navigated parent card %s: count %s, want %s", actionSelector, id, got, before)
				}
				closeDialogs()
			}
			for _, actionSelector := range actionSelectors {
				before := navigationCount(parentURL)
				browser.click(moreSelector)
				waitForNativeActionTarget(actionSelector)
				for i := 0; i < 20; i++ {
					press("Tab", "Tab", "")
					if got := browser.evaluate(fmt.Sprintf(`document.activeElement && document.activeElement.matches(%q) ? 'true' : 'false'`, actionSelector)); got == "true" {
						break
					}
					if i == 19 {
						t.Fatalf("native Tab traversal did not reach nested action %s in card %s", actionSelector, id)
					}
				}
				press("Enter", "Enter", "")
				if got := navigationCount(parentURL); got != before {
					t.Fatalf("nested native keyboard action %s navigated parent card %s: count %s, want %s", actionSelector, id, got, before)
				}
				closeDialogs()
			}
		}

		browser.waitFor("Automation portfolio", `(function() {
			var root = document.getElementById('automations-container');
			if (root && !root._openVibelyCardPaginationState && typeof window.refreshCardPagination === 'function') window.refreshCardPagination(root);
			return document.readyState === 'complete' && root && root._openVibelyCardPaginationState && document.querySelector('[data-card-select-id="automation-active-browser"]') && document.querySelector('[data-card-select-id="automation-paused-browser"]') ? 'ready' : 'waiting';
		})()`, "ready")
		browser.evaluate(`window.htmx = {ajax: function() { return Promise.resolve(); }, process: function() {}}; window.__automationNavigations = []; window.openVibelyNavigate = function(url) { window.__automationNavigations.push(url); return Promise.resolve(); }; 'ready'`)
		assertCard("automation-active-browser", "Active Delivery")
		assertCard("automation-paused-browser", "Paused Delivery")

		activeURL := cardURL("automation-active-browser")
		browser.click(cardSelector("automation-active-browser") + " .card-body")
		browser.waitFor("native mouse card navigation", `window.__automationNavigations[window.__automationNavigations.length - 1] || ''`, activeURL)
		tabToCard("automation-active-browser")
		beforeRepeat := navigationCount(activeURL)
		pressRepeated("Enter", "Enter", "")
		if got := navigationCount(activeURL); got != beforeRepeat {
			t.Fatalf("repeated Enter navigated active card: count %s, want %s", got, beforeRepeat)
		}
		press("Enter", "Enter", "")
		browser.waitFor("native Enter card navigation", `window.__automationNavigations[window.__automationNavigations.length - 1] || ''`, activeURL)

		pausedURL := cardURL("automation-paused-browser")
		tabToCard("automation-paused-browser")
		beforeRepeat = navigationCount(pausedURL)
		pressRepeated(" ", "Space", " ")
		if got := navigationCount(pausedURL); got != beforeRepeat {
			t.Fatalf("repeated Space navigated paused card: count %s, want %s", got, beforeRepeat)
		}
		press(" ", "Space", " ")
		browser.waitFor("native Space card navigation", `window.__automationNavigations[window.__automationNavigations.length - 1] || ''`, pausedURL)

		exerciseActionIsolation("automation-active-browser", []string{
			fmt.Sprintf(`[data-automation-card-edit=%q]`, "automation-active-browser"),
			fmt.Sprintf(`[data-automation-card-duplicate=%q]`, "automation-active-browser"),
			fmt.Sprintf(`[data-automation-card-run-now=%q]`, "automation-active-browser"),
			fmt.Sprintf(`[data-automation-card-pause=%q]`, "automation-active-browser"),
			fmt.Sprintf(`[data-automation-card-delete=%q]`, "automation-active-browser"),
		})
		exerciseActionIsolation("automation-paused-browser", []string{
			fmt.Sprintf(`[data-automation-card-edit=%q]`, "automation-paused-browser"),
			fmt.Sprintf(`[data-automation-card-duplicate=%q]`, "automation-paused-browser"),
			fmt.Sprintf(`[data-automation-card-resume=%q]`, "automation-paused-browser"),
			fmt.Sprintf(`[data-automation-card-delete=%q]`, "automation-paused-browser"),
		})

		browser.waitFor("Automation pagination trigger", `(function() {
			var root = document.getElementById('automations-container');
			var state = root && root._openVibelyCardPaginationState;
			if (document.querySelector('[data-card-select-id="automation-paginated-browser"]')) return 'ready';
			if (root && typeof window.refreshCardPagination === 'function' && (!state || !state.scrollTarget || !state.sentinel || typeof state.scrollHandler !== 'function')) {
				window.refreshCardPagination(root);
				state = root._openVibelyCardPaginationState;
			}
			return state && state.scrollTarget && state.sentinel && typeof state.scrollHandler === 'function' ? 'ready' : 'waiting';
		})()`, "ready")
		if got := browser.evaluate(`(function() {
			if (document.querySelector('[data-card-select-id="automation-paginated-browser"]')) return 'loaded';
			var state = document.getElementById('automations-container')._openVibelyCardPaginationState;
			var target = state.scrollTarget;
			state.sentinel.scrollIntoView({block: 'end'});
			if (target === window) window.scrollTo(0, document.documentElement.scrollHeight);
			else target.scrollTop = target.scrollHeight;
			target.dispatchEvent(new Event('scroll', {bubbles: true}));
			state.scrollHandler();
			return 'scrolled';
		})()`); got != "scrolled" && got != "loaded" {
			t.Fatalf("trigger Automation card pagination: %s", got)
		}
		browser.waitFor("paginated Automation card", `document.querySelector('[data-card-select-id="automation-paginated-browser"]') ? 'true' : 'false'`, "true")
		assertCard("automation-paginated-browser", "Paginated Delivery")
		tabToCard("automation-paginated-browser")
		press("Enter", "Enter", "")
		browser.waitFor("native Enter paginated card navigation", `window.__automationNavigations[window.__automationNavigations.length - 1] || ''`, cardURL("automation-paginated-browser"))

		browser.click(`input[data-card-search]`)
		browser.typeText("Paused Delivery")
		browser.waitFor("filtered Automation card", `(function() {
			var root = document.getElementById('automations-container');
			var visibleCards = Array.from(root.querySelectorAll('[data-automation-url]')).filter(function(card) { return window.getComputedStyle(card).display !== 'none' && card.getClientRects().length > 0; });
			return visibleCards.length + ':' + (visibleCards[0] && visibleCards[0].getAttribute('data-card-select-id') || '');
		})()`, "1:automation-paused-browser")
		// Typing filters instantly, then a debounced server search replaces the card grid.
		// Wait for it, or it can land mid-interaction and destroy an open card menu.
		browser.waitFor("server search for filtered Automations", `(function() {
			var root = document.getElementById('automations-container');
			var state = root && root._openVibelyCardPaginationState;
			return state && state.search === 'Paused Delivery' && !state.loading && state.nextPage >= 1 ? 'settled' : 'waiting';
		})()`, "settled")
		assertCard("automation-paused-browser", "Paused Delivery")
		tabToCard("automation-paused-browser")
		press("Enter", "Enter", "")
		browser.waitFor("native Enter filtered card navigation", `window.__automationNavigations[window.__automationNavigations.length - 1] || ''`, pausedURL)
		exerciseActionIsolation("automation-paused-browser", []string{
			fmt.Sprintf(`[data-automation-card-edit=%q]`, "automation-paused-browser"),
			fmt.Sprintf(`[data-automation-card-duplicate=%q]`, "automation-paused-browser"),
			fmt.Sprintf(`[data-automation-card-resume=%q]`, "automation-paused-browser"),
			fmt.Sprintf(`[data-automation-card-delete=%q]`, "automation-paused-browser"),
		})
	})
}

func TestAutomationLiveLinksOnlyTaskBackedNodesAndOmitsAuxiliarySurfaces(t *testing.T) {
	graph := models.AutomationLiveGraph{
		Automation: models.Automation{ID: "automation-live", Name: "Live only", LifecycleState: models.AutomationActive},
		Version:    models.AutomationVersion{ID: "saved-snapshot"},
		Nodes: []models.AutomationLiveNode{
			{AutomationNode: models.AutomationNode{ID: "schedule-node", NodeKey: "schedule", Name: "Daily review", NodeType: models.AutomationNodeTrigger}, DisplayState: "idle"},
			{AutomationNode: models.AutomationNode{ID: "task-node", NodeKey: "task", Name: "Follow up", NodeType: models.AutomationNodeAgentTask}, DisplayState: "running"},
			{AutomationNode: models.AutomationNode{ID: "action-node", NodeKey: "notify", Name: "Notify", NodeType: models.AutomationNodeAction}, DisplayState: "idle"},
			{AutomationNode: models.AutomationNode{ID: "unbound-task-node", NodeKey: "unbound", Name: "Unbound task", NodeType: models.AutomationNodeAgentTask}, DisplayState: "idle"},
		},
		Resources: []models.AutomationResourceSummary{
			{NodeID: "schedule-node", ResourceType: "schedule", ResourceID: "schedule-row"},
			{NodeID: "schedule-node", ResourceType: "task", ResourceID: "scheduled-task"},
			{NodeID: "task-node", ResourceType: "task", ResourceID: "follow-up-task"},
		},
		RecentCutoff: time.Unix(1, 0),
	}

	var out bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live", true).Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation Live: %v", err)
	}
	body := out.String()

	for _, want := range []string{
		`data-automation-live-node="schedule-node"`,
		`data-automation-live-node="task-node"`,
		`data-automation-live-node="action-node"`,
		`data-automation-live-node="unbound-task-node"`,
		`href="/tasks/scheduled-task?project_id=project-live&amp;from=automation&amp;automation_id=automation-live&amp;automation_name=Live+only"`,
		`href="/tasks/follow-up-task?project_id=project-live&amp;from=automation&amp;automation_id=automation-live&amp;automation_name=Live+only"`,
		`data-refresh-url="/automations/automation-live?project_id=project-live"`,
		`window.openVibelyAutomationLiveRefresh = function(method, url)`,
		`X-OpenVibely-Automation-Live-Generation`,
		`htmx:beforeSwap`,
		`data-breadcrumb-selector`,
		`Switch Automation`,
		`/breadcrumb-selectors/automations?project_id=project-live&amp;current_id=automation-live&amp;view=live`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected simplified Automation Live to contain %q", want)
		}
	}
	if got := strings.Count(body, `data-automation-node-task>`); got != 2 {
		t.Errorf("expected exactly two task-backed node links, got %d", got)
	}
	for _, forbidden := range []string{
		`id="automation-node-resources"`,
		`Node resources`,
		`/nodes/`,
		`data-automation-view="history"`,
		`aria-label="Automation views"`,
		`xl:grid-cols-[minmax(0,1fr)_22rem]`,
		`hx-trigger="every 20s`,
		`htmx.trigger(root, 'automation-visible')`,
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("expected simplified Automation Live to omit %q", forbidden)
		}
	}
}

func TestAutomationLiveHeaderUsesStandardSpacingAndDescriptionStyle(t *testing.T) {
	graph := models.AutomationLiveGraph{
		Automation: models.Automation{
			ID:          "automation-live-header",
			Name:        "Header spacing",
			Description: "A standard Automation description.",
		},
	}

	var out bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live-header", true).Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation Live header: %v", err)
	}
	body := out.String()
	headerMarker := strings.Index(body, `data-automation-live-header`)
	cardStart := strings.Index(body, `data-automation-readonly-canvas`)
	if headerMarker < 0 || cardStart <= headerMarker {
		t.Fatal("expected one Live header block immediately before the Automation card")
	}
	headerStart := strings.LastIndex(body[:headerMarker], `<div`)
	if headerStart < 0 {
		t.Fatal("expected Live header opening element")
	}
	header := body[headerStart:cardStart]
	for _, want := range []string{
		`class="mb-6 flex flex-wrap items-start justify-between gap-3"`,
		`data-automation-live-header-actions`,
		`data-automation-live-menu`,
	} {
		if !strings.Contains(header, want) {
			t.Errorf("expected standard Live header to contain %q", want)
		}
	}
	for _, forbidden := range []string{`>A standard Automation description.</p>`, `class="mb-5 min-w-0"`, `text-base-content/65`} {
		if strings.Contains(header, forbidden) {
			t.Errorf("expected standard Live header to omit legacy styling %q", forbidden)
		}
	}

	graph.Automation.Description = ""
	out.Reset()
	if err := AutomationLiveContent(graph, "project-live-header", true).Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation Live without description: %v", err)
	}
	emptyHeaderEnd := strings.Index(out.String(), `data-automation-readonly-canvas`)
	if emptyHeaderEnd < 0 {
		t.Fatal("expected Automation card after empty-description header")
	}
	if strings.Contains(out.String(), `>A standard Automation description.</p>`) {
		t.Error("empty Automation description must not render a description line")
	}
}

func TestAutomationBuilderEditHeaderUsesYAMLAuthoring(t *testing.T) {
	candidate := models.AutomationDraftCandidate{
		SchemaVersion: 1, Name: "Edit YAML", Description: "A YAML-authored Automation description.",
		AutomationType: "custom", AdapterKey: "custom",
	}
	page := models.AutomationBuilderPage{AutomationID: "automation-edit-yaml", Source: "edit", Result: models.AutomationDraftResult{Candidate: candidate}, YAML: "schema_version: 1\nname: Edit YAML\n"}

	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-edit-yaml").Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation Edit YAML: %v", err)
	}
	body := out.String()
	for _, want := range []string{`data-automation-yaml-builder`, `data-automation-builder-cancel`, `data-automation-builder-save`,
		`data-automation-view-graph`, `data-automation-view-yaml`,
		`data-automation-yaml-editor`, `name="automation_yaml"`, `schema_version: 1`,
		`style="caret-color: oklch(var(--bc));"`, `data-automation-yaml-key`, `data-automation-yaml-value`, `data-automation-yaml-scalar`, `data-automation-yaml-comment`,
		`data-automation-yaml-editor-shell`, `data-automation-yaml-line-numbers`, `data-automation-yaml-diagnostic`,
		`data-automation-graph-panel`, `data-automation-details-panel`, `data-automation-details-form`, `data-automation-node-details`, `data-automation-edge-details`,
		`min-h-[20rem] flex-1 flex-col overflow-hidden rounded-box border border-base-300 bg-base-100 px-0 py-4 font-mono text-sm leading-6`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected synchronized Automation Edit view to contain %q", want)
		}
	}
	for _, forbidden := range []string{`data-automation-yaml-preview`, "Automation YAML", "YAML controls node and connection configuration"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("interactive graph must omit obsolete YAML authoring chrome %q", forbidden)
		}
	}
	if !strings.Contains(body, `name="candidate_json"`) {
		t.Error("Details view must preserve the prior card-form candidate submission")
	}
	if strings.Contains(body, `data-automation-details-save`) || strings.Contains(body, `>Save changes</button>`) {
		t.Error("Details view must not render a duplicate bottom save button")
	}
	if !strings.Contains(body, `>A YAML-authored Automation description.</p>`) {
		t.Error("Edit header must retain its description")
	}
}

func TestAutomationViewSwitcherMarkupAndStateHelperAreShared(t *testing.T) {
	sourceBytes, err := os.ReadFile("automations.templ")
	if err != nil {
		t.Fatalf("read automations.templ: %v", err)
	}
	source := string(sourceBytes)
	for _, forbidden := range []string{"templ automationCanvasViewSwitcher", "templ automationBuilderViewSwitcher", "data-automation-view-details"} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("Automation view switcher markup must not be duplicated through %s", forbidden)
		}
	}
	for _, want := range []string{
		"templ automationViewMenuItems()",
		`@automationViewMenuItems()`,
		"templ automationViewStateScript()",
		"window.setAutomationCanvasView",
		"return true;",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected shared Automation view switching source to contain %q", want)
		}
	}
	for _, marker := range []string{
		`data-automation-view-graph>Graph</button>`,
		`data-automation-view-yaml>YAML</button>`,
	} {
		if got := strings.Count(source, marker); got != 1 {
			t.Errorf("expected shared switcher marker %q to appear once in source, got %d", marker, got)
		}
	}
	for _, update := range []string{`style.display`, `setAttribute('aria-pressed'`} {
		if got := strings.Count(source, update); got != 2 {
			t.Errorf("expected two shared view-state %q updates in the helper only, got %d", update, got)
		}
	}
}

func TestAutomationBuilderGraphAndYAMLViewsAreNonDivergent(t *testing.T) {
	candidate := models.AutomationDraftCandidate{
		SchemaVersion: 1, Name: "YAML graph", AutomationType: "custom", AdapterKey: "custom",
		Nodes: []models.AutomationDraftNode{{Key: "review", Name: "Review", Type: models.AutomationNodeAgentTask, Role: "task", Position: &models.AutomationDraftPoint{}}},
	}
	page := models.AutomationBuilderPage{AutomationID: "automation-yaml-graph", Source: "edit", Result: models.AutomationDraftResult{Candidate: candidate}, YAML: "schema_version: 1\nname: YAML graph\nnodes: []\n"}

	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-yaml-graph").Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation YAML graph: %v", err)
	}
	body := out.String()
	markupOnly := regexp.MustCompile(`(?s)<script>.*?</script>`).ReplaceAllString(body, "")
	graph := strings.Index(markupOnly, `data-automation-graph-panel`)
	yaml := strings.Index(markupOnly, `data-automation-yaml-panel`)
	editor := strings.Index(markupOnly, `data-automation-yaml-editor`)
	if graph < 0 || yaml < 0 || editor < 0 || !(yaml < graph) {
		t.Fatalf("expected YAML editor and read-only graph panels, got yaml=%d graph=%d editor=%d", yaml, graph, editor)
	}
	if !strings.Contains(body, `data-node-key="review"`) {
		t.Error("graph view must render the same candidate represented by the YAML editor")
	}
	for _, want := range []string{`data-automation-add-node-open`, `data-automation-node-tool`, `data-automation-draft-canvas`, `visualCandidateYAML`, `data-automation-yaml-submission`, `data-automation-details-panel`, `data-automation-details-form`} {
		if !strings.Contains(body, want) {
			t.Errorf("synchronized authoring surface must contain %q", want)
		}
	}
	for _, want := range []string{`graphButton && graphButton.addEventListener`, `yamlButton && yamlButton.addEventListener`, `setAutomationCanvasView(viewRoot, view`, `if (view === 'yaml') validateYAMLNow()`, `form.requestSubmit()`, `automationYAMLValue() !== visualCandidateYAML()`, `input.value = submittedYAML`} {
		if !strings.Contains(body, want) {
			t.Errorf("Graph/YAML/Details synchronization must contain %q", want)
		}
	}

	page.AutomationID = ""
	page.Source = "blank"
	out.Reset()
	if err := AutomationBuilderContent(page, "project-yaml-graph").Render(context.Background(), &out); err != nil {
		t.Fatalf("render blank YAML builder: %v", err)
	}
	if strings.Contains(out.String(), `data-delete-automation-open`) {
		t.Error("unsaved YAML builder must not expose Delete")
	}
}

func TestAutomationLiveYAMLPanelMatchesEditorButIsReadOnly(t *testing.T) {
	graph := models.AutomationLiveGraph{
		Automation: models.Automation{ID: "automation-live-yaml", Name: "Live YAML", LifecycleState: models.AutomationActive},
		Version:    models.AutomationVersion{ID: "saved-snapshot"},
		YAML:       "schema_version: 1\nname: Live YAML\nnodes: []\n",
	}

	var out bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live-yaml", true).Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation Live YAML: %v", err)
	}
	body := out.String()

	for _, want := range []string{
		`data-automation-yaml-panel`,
		`data-automation-yaml-editor-shell`,
		`data-automation-yaml-gutter`,
		`data-automation-yaml-line-numbers`,
		`data-automation-yaml-editor-viewport`,
		`data-automation-yaml-highlight`,
		`data-automation-yaml-editor`,
		`data-automation-yaml-readonly`,
		`data-automation-copy-yaml`,
		`data-automation-copy-yaml-label`,
		`data-automation-copy-yaml-status`,
		`Copy YAML`,
		`aria-label="Copy saved Automation YAML"`,
		`data-automation-yaml-key`,
		`data-automation-yaml-value`,
		`data-automation-yaml-scalar`,
		`data-automation-yaml-comment`,
		`readonly`,
		`tabindex="-1"`,
		`cursor-default`,
		`wrap="off"`,
		`whitespace-pre`,
		`schema_version: 1`,
		`aria-label="Automation definition (read-only).`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("Preview YAML panel must reuse the editable editor's structure and contain %q", want)
		}
	}

	copyButtonMarkup := regexp.MustCompile(`<button[^>]*data-automation-copy-yaml[^>]*>`).FindString(body)
	if copyButtonMarkup == "" {
		t.Fatal("Live YAML panel must render a Copy YAML button")
	}
	for _, want := range []string{`type="button"`, `aria-label="Copy saved Automation YAML"`} {
		if !strings.Contains(copyButtonMarkup, want) {
			t.Errorf("Copy YAML control must contain %q, got %s", want, copyButtonMarkup)
		}
	}
	for _, forbidden := range []string{`hx-`, `form=`, `href=`, `type="submit"`} {
		if strings.Contains(copyButtonMarkup, forbidden) {
			t.Errorf("Copy YAML control must be non-mutating, but button markup contains %q: %s", forbidden, copyButtonMarkup)
		}
	}

	// Strip <script> contents before checking for forbidden markup: the page
	// includes a shared YAML rendering script (used by both the editable
	// builder and this read-only panel) whose JS source text legitimately
	// contains strings like "data-automation-yaml-fold-summary" as string
	// literals for the builder's fold feature. Those are not DOM elements
	// rendered on this read-only page, so they must not fail this check.
	markupOnly := regexp.MustCompile(`(?s)<script>.*?</script>`).ReplaceAllString(body, "")
	for _, forbidden := range []string{
		`name="automation_yaml"`,
		`data-automation-yaml-parse-url`,
		`data-automation-yaml-fold`,
	} {
		if strings.Contains(markupOnly, forbidden) {
			t.Errorf("Preview YAML panel must not be a submittable/editable/foldable surface, but found %q", forbidden)
		}
	}
	// The YAML panel's class list includes Tailwind's "flex" utility (display: flex),
	// which has equal specificity to the browser's default `[hidden] { display: none }`
	// UA rule. Without an explicit inline `display: none` fallback matching the `hidden`
	// attribute, a later-loaded `.flex` utility rule can win the cascade and force the
	// panel to always render regardless of which view is selected.
	if !strings.Contains(body, `data-automation-yaml-panel hidden style="display: none"`) {
		t.Error("Preview YAML panel must pair the hidden attribute with an inline display:none fallback so a flex utility class cannot override it")
	}
}

// TestAutomationLiveYAMLViewSwitcherActuallyTogglesVisibility exercises the Live/Preview
// page's Graph/Details/YAML switcher in a real browser using a CSS fixture that defines
// `.flex { display: flex }`, matching production Tailwind output. This guards against a
// regression where the YAML panel's `flex` utility class visually wins the CSS cascade
// over the `hidden` attribute, leaving the YAML panel always visible (shrinking the graph
// and details panels) regardless of which switcher button is selected.
func TestBrowserFunctional_AutomationLiveYAMLViewSwitcherActuallyTogglesVisibility(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	graph := models.AutomationLiveGraph{
		Automation: models.Automation{ID: "automation-live-switch", Name: "Live Switch", LifecycleState: models.AutomationActive},
		Version:    models.AutomationVersion{ID: "saved-snapshot"},
		Nodes: []models.AutomationLiveNode{{
			AutomationNode: models.AutomationNode{ID: "node-switch", NodeKey: "first", Name: "First", NodeType: models.AutomationNodeAgentTask, Role: "task"},
		}},
		YAML: "schema_version: 1\nname: Live Switch\nnodes:\n  - key: \"first\"\n    name: First\n",
	}
	var out bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live-switch", true).Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation Live view-switcher fixture: %v", err)
	}
	var fresh bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live-switch", true).Render(context.Background(), &fresh); err != nil {
		t.Fatalf("render Automation Live view-switcher refresh fixture: %v", err)
	}

	runner := `<script>
window.addEventListener('DOMContentLoaded', function() {
  function fail(message) { throw new Error(message); }
  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method: 'POST'}); }
  function isVisible(element) {
    return !element.hidden && window.getComputedStyle(element).display !== 'none' && element.getClientRects().length > 0;
  }
  (async function() {
    var copiedTexts = [];
    var toastEvents = [];
    var htmxCalls = 0;
    if (window.htmx) {
      window.htmx.ajax = function() { htmxCalls++; return Promise.resolve(); };
    }
    window.showToast = function(message, status) { toastEvents.push({message: message, status: status}); };
    Object.defineProperty(navigator, 'clipboard', {configurable: true, value: {writeText: function(text) { copiedTexts.push(text); return Promise.resolve(); }}});
    await new Promise(function(resolve) { window.setTimeout(resolve, 200); });
    var graphPanel = document.querySelector('[data-automation-graph-panel]');
    var detailsPanel = document.querySelector('#automation-node-panel');
    var yamlPanel = document.querySelector('[data-automation-yaml-panel]');
    var yamlButton = document.querySelector('[data-automation-view-yaml]');
    var detailsButton = document.querySelector('[data-node-key]');
    var graphButton = document.querySelector('[data-automation-view-graph]');
    if (!graphPanel || !detailsPanel || !yamlPanel || !yamlButton || !detailsButton || !graphButton) fail('missing Live view switcher elements');
    function expectActive(view, label) {
      [[graphButton, 'graph'], [yamlButton, 'yaml']].forEach(function(pair) {
        var selected = pair[1] === view;
        if (!pair[0].classList.contains('ov-menu-choice')) fail(label + ' missing shared choice style');
        if (pair[0].getAttribute('aria-pressed') !== String(selected)) fail(label + ' aria-pressed mismatch for ' + pair[1]);
      });
    }
    if (!isVisible(graphPanel) || isVisible(detailsPanel) || isVisible(yamlPanel)) fail('initial Live view must show only the graph panel');
    expectActive('graph', 'initial Live view');
    yamlButton.click();
    expectActive('yaml', 'selected Live YAML view');
    if (isVisible(graphPanel) || isVisible(detailsPanel) || !isVisible(yamlPanel)) fail('selecting YAML must hide the graph and details panels and show only the YAML panel');
    var yamlTextarea = yamlPanel.querySelector('[data-automation-yaml-editor]');
    if (!yamlTextarea || !yamlTextarea.value.includes('schema_version: 1')) fail('YAML panel did not render the saved automation YAML when selected');
    if (!yamlTextarea.hasAttribute('readonly')) fail('Live/Preview YAML panel textarea must be read-only');
    var copyButton = yamlPanel.querySelector('[data-automation-copy-yaml]');
    if (!copyButton) fail('Live YAML panel must expose a Copy YAML control');
    if (copyButton.type !== 'button') fail('Copy YAML control must be a non-submit button');
    if (copyButton.hasAttribute('hx-post') || copyButton.hasAttribute('hx-get') || copyButton.hasAttribute('form')) fail('Copy YAML control must not submit, navigate, or invoke HTMX');
    copyButton.focus();
    if (document.activeElement !== copyButton) fail('Copy YAML control must be keyboard reachable');
    copyButton.click();
    await new Promise(function(resolve) { window.setTimeout(resolve, 0); });
    if (copiedTexts.length !== 1 || copiedTexts[0] !== yamlTextarea.value) fail('Copy YAML must copy the exact read-only textarea value');
    if (!copyButton.textContent.includes('Copied')) fail('Copy YAML success feedback was not rendered');
    if (!toastEvents.some(function(event) { return event.message === 'YAML copied to clipboard' && event.status === 'completed'; })) fail('Copy YAML success toast was not shown');
    if (htmxCalls !== 0) fail('Copy YAML must not trigger HTMX requests');
    navigator.clipboard.writeText = function() { return Promise.reject(new Error('denied')); };
    var originalExecCommand = document.execCommand;
    var fallbackAttempts = 0;
    document.execCommand = function(command) { if (command === 'copy') fallbackAttempts++; return false; };
    copyButton.click();
    await new Promise(function(resolve) { window.setTimeout(resolve, 0); });
    document.execCommand = originalExecCommand;
    if (!fallbackAttempts) fail('Copy YAML failure path must attempt the clipboard fallback');
    if (!copyButton.textContent.includes('Copy failed')) fail('Copy YAML failure feedback was not rendered');
    if (!toastEvents.some(function(event) { return event.message === 'Failed to copy YAML' && event.status === 'failed'; })) fail('Copy YAML failure toast was not shown');
    if (htmxCalls !== 0) fail('Copy YAML failure must not trigger HTMX requests');
    var lineNumberEls = yamlPanel.querySelectorAll('[data-automation-yaml-line-number]');
    var expectedLineCount = yamlTextarea.value.split('\n').length;
    if (lineNumberEls.length !== expectedLineCount) fail('Live/Preview YAML panel must render one line-number element per source line, got ' + lineNumberEls.length + ' expected ' + expectedLineCount);
    var lineNumbersEl = yamlPanel.querySelector('[data-automation-yaml-line-numbers]');
    var firstNumberTop = lineNumberEls[0] && lineNumberEls[0].getBoundingClientRect().top;
    var lastNumberTop = lineNumberEls[lineNumberEls.length - 1] && lineNumberEls[lineNumberEls.length - 1].getBoundingClientRect().top;
    if (lineNumbersEl && lineNumberEls.length > 1 && lastNumberTop <= firstNumberTop) fail('Live/Preview YAML line numbers must stack vertically, not collapse onto one row');
    var yamlHighlight = yamlPanel.querySelector('[data-automation-yaml-highlight]');
    if (!yamlHighlight || !yamlHighlight.querySelector('[data-automation-yaml-key]')) fail('Live/Preview YAML panel did not syntax-highlight the read-only YAML');
    var indentedLine = yamlHighlight.querySelector('[data-automation-yaml-highlight-line][data-yaml-indent="4"]');
    if (!indentedLine) fail('Live/Preview YAML panel did not render an indented line for the nested "name: First" source line');
    if (window.getComputedStyle(indentedLine).paddingLeft === '0px') fail('Live/Preview YAML panel must reuse the editable editor hanging-indent rendering, but nested lines have no left padding');
    if (!indentedLine.textContent.includes('First')) fail('Live/Preview YAML indented line did not render its text content');
    graphButton.click();
    detailsButton.dispatchEvent(new KeyboardEvent('keydown', {key:'Enter', bubbles:true}));
    expectActive('graph', 'Live node details');
    if (!isVisible(graphPanel) || !isVisible(detailsPanel) || isVisible(yamlPanel)) fail('node details must keep graph visible');
    if (detailsPanel.querySelector('input, textarea, select')) fail('preview node fields must be read-only');
    document.querySelector('#automation-details-opener').click();
    graphButton.click();
    expectActive('graph', 'selected Live Graph view');
    if (!isVisible(graphPanel) || isVisible(detailsPanel) || isVisible(yamlPanel)) fail('selecting Graph must hide the details and YAML panels and show only the graph panel');
    yamlButton.click();
    expectActive('yaml', 're-selected Live YAML view');
    if (isVisible(graphPanel) || isVisible(detailsPanel) || !isVisible(yamlPanel)) fail('re-selecting YAML must show only the YAML panel');
    var freshContainer = document.getElementById('automation-live-fresh-markup').content;
    var liveRoot = document.getElementById('automation-live');
    var replacement = freshContainer.querySelector('#automation-live');
    liveRoot.replaceWith(replacement);
    Array.from(freshContainer.querySelectorAll('script')).forEach(function(script) {
      var clone = document.createElement('script');
      clone.textContent = script.textContent;
      document.body.appendChild(clone);
      clone.remove();
    });
    await new Promise(function(resolve) { window.setTimeout(resolve, 200); });
    graphPanel = document.querySelector('[data-automation-graph-panel]');
    detailsPanel = document.querySelector('#automation-node-panel');
    yamlPanel = document.querySelector('[data-automation-yaml-panel]');
    if (isVisible(graphPanel) || isVisible(detailsPanel) || !isVisible(yamlPanel)) fail('a background htmx refresh swap must not reset the selected YAML view back to Graph');
    if (!yamlPanel.querySelector('[data-automation-copy-yaml]')) fail('a background refresh must preserve the scoped Copy YAML control in the selected YAML view');
    report('pass', '');
  })().catch(function(error) { report('fail', String(error && error.stack || error)); });
});
</script>`

	browserResult := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>:root{--bc:20%% 0.02 260}body{margin:0;padding:20px}*{box-sizing:border-box}.flex{display:flex}.flex-col{flex-direction:column}.flex-1{flex:1 1 0%%}.whitespace-nowrap{white-space:nowrap}.whitespace-pre{white-space:pre}.block{display:block}.min-h-6{min-height:24px}svg[data-automation-canvas]{display:block;width:100%%;height:600px}</style></head><body><script>window.htmx = {ajax: function() { return Promise.resolve(); }};</script>%s%s<template id="automation-live-fresh-markup">%s</template></body></html>`, out.String(), runner, fresh.String())
		case "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stderrPath := filepath.Join(t.TempDir(), "automation-live-view-switcher.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-software-rasterizer",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--no-first-run",
		"--no-default-browser-check",
		"--window-size=1200,700",

		server.URL,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	defer stopBrowserProcess(cmd)

	select {
	case outcome := <-browserResult:
		if outcome != "pass:" {
			stderr, _ := os.ReadFile(stderrPath)
			t.Fatalf("Automation Live view-switcher regression failed: %s\n%s", outcome, strings.TrimSpace(string(stderr)))
		}
	case <-time.After(20 * time.Second):
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("timed out waiting for Automation Live view-switcher regression\n%s", strings.TrimSpace(string(stderr)))
	}
}

func TestAutomationLiveActionsUsePrimaryButtonsAndBreadcrumbKebab(t *testing.T) {
	graph := models.AutomationLiveGraph{
		Automation: models.Automation{
			ID:             "automation-live-actions",
			Name:           "Card actions",
			LifecycleState: models.AutomationActive,
			HealthState:    models.AutomationHealthHealthy,
		},
		Nodes: []models.AutomationLiveNode{{
			AutomationNode: models.AutomationNode{ID: "node-live-actions", NodeKey: "review", Name: "Review", NodeType: models.AutomationNodeAgentTask, Role: "task", ConfigJSON: `{"prompt":"Review the queue.","priority":2}`},
		}},
	}

	var out bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live-actions", true).Render(context.Background(), &out); err != nil {
		t.Fatalf("render active Automation Live: %v", err)
	}
	body := out.String()
	cardStart := strings.Index(body, `data-automation-readonly-canvas`)
	viewportStart := strings.Index(body, `role="region" aria-label="Live automation graph"`)
	if cardStart < 0 || viewportStart < 0 || viewportStart <= cardStart {
		t.Fatal("expected Live Automation graph card before its viewport")
	}
	cardHeader := body[cardStart:viewportStart]
	breadcrumbHeader := body[:cardStart]
	for _, want := range []string{
		`data-automation-view-graph`,
		`data-automation-view-yaml`,
	} {
		if !strings.Contains(breadcrumbHeader, want) {
			t.Errorf("expected Live Automation menu actions to contain %q", want)
		}
	}
	for _, want := range []string{`data-automation-live-details-panel`, `data-automation-live-node-details`, `data-automation-live-edge-details`, `data-automation-live-node-detail="review"`, `>Prompt</dt>`, `>Review the queue.</dd>`, `window.createAutomationNodePanel(liveRoot`} {
		if !strings.Contains(body, want) {
			t.Errorf("expected Live Automation Details view to contain %q", want)
		}
	}
	panelBody := body[viewportStart:]
	detailsPanel := strings.Index(panelBody, `data-automation-live-details-panel`)
	yamlPanel := strings.Index(panelBody, `data-automation-yaml-panel hidden style="display: none"`)
	if detailsPanel < 0 || yamlPanel < 0 || detailsPanel >= yamlPanel {
		t.Error("expected Live Automation panels in Graph, Details, YAML order")
	}
	for _, forbidden := range []string{`data-automation-live-badges`, `data-automation-live-health`, `data-automation-live-status`, `Node states`, `A node’s border and label show the highest-priority work state currently present.`,
		`data-automation-live-legend-row`, `aria-label="Graph status legend"`, `Failed`, `Waiting human`, `Recently Completed`,
	} {
		if strings.Contains(cardHeader, forbidden) {
			t.Errorf("Live Automation canvas must not retain %q", forbidden)
		}
	}
	for _, want := range []string{
		`data-automation-live-header-actions`,
		`data-automation-live-menu`,
		`class="dropdown dropdown-end shrink-0"`,
		`aria-label="More actions for Card actions"`,
		`data-automation-live-pause`,
		`data-automation-live-delete`,
	} {
		if !strings.Contains(breadcrumbHeader, want) {
			t.Errorf("expected Live Automation breadcrumb header to contain %q", want)
		}
	}
	footerStart := strings.Index(body, `<footer class="automation-canvas-footer"`)
	if footerStart < 0 {
		t.Fatal("missing action footer")
	}
	footer := body[footerStart : footerStart+strings.Index(body[footerStart:], `</footer>`)]
	for _, action := range []string{`data-automation-live-edit`, `data-automation-live-run-now="automation-live-actions"`} {
		if !strings.Contains(footer, action) || strings.Contains(cardHeader, action) || strings.Contains(breadcrumbHeader, action) {
			t.Errorf("action %q must be in footer only", action)
		}
	}

	menuStart := strings.Index(breadcrumbHeader, `class="dropdown dropdown-end shrink-0"`)
	menuEndOffset := strings.Index(breadcrumbHeader[menuStart:], `</ul>`)
	if menuStart < 0 || menuEndOffset < 0 {
		t.Fatal("expected Live Automation breadcrumb kebab menu")
	}
	menu := breadcrumbHeader[menuStart : menuStart+menuEndOffset]
	for _, want := range []string{`data-automation-view-graph`, `data-automation-view-yaml`, `ov-menu-choice`, `aria-pressed="true"`, `aria-pressed="false"`} {
		if !strings.Contains(menu, want) {
			t.Errorf("expected view choices and selection state in kebab menu: %s", want)
		}
	}
	if strings.Contains(cardHeader, `data-automation-view-graph`) || strings.Contains(cardHeader, `data-automation-view-yaml`) {
		t.Error("view choices must appear only in the kebab menu")
	}
	for _, want := range []string{"Disable", "Delete"} {
		if !strings.Contains(menu, ">"+want+"</button>") {
			t.Errorf("expected Live Automation kebab to contain %q", want)
		}
	}
	for _, forbidden := range []string{`data-automation-live-menu-edit`, `data-automation-live-menu-run-now`, `>Edit</button>`, `>Run</button>`} {
		if strings.Contains(menu, forbidden) {
			t.Errorf("Live Automation kebab must not retain %q", forbidden)
		}
	}
	if got := strings.Count(body, `data-automation-live-header-actions`); got != 1 {
		t.Errorf("expected one Live Automation breadcrumb action group, got %d", got)
	}
}

func TestAutomationLiveRunNowIsActiveOnly(t *testing.T) {
	graph := models.AutomationLiveGraph{
		Automation: models.Automation{ID: "automation-live-run", Name: "Run controls", LifecycleState: models.AutomationActive},
	}

	var active bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live-run", true).Render(context.Background(), &active); err != nil {
		t.Fatalf("render active Automation Live: %v", err)
	}
	activeBody := active.String()
	for _, want := range []string{
		`action="/automations/automation-live-run/run-now?project_id=project-live-run"`,
		`data-automation-live-run-now="automation-live-run"`,
		`>Run</button>`,
	} {
		if !strings.Contains(activeBody, want) {
			t.Errorf("expected active Automation Live actions to contain %q", want)
		}
	}

	graph.Automation.LifecycleState = models.AutomationPaused
	var paused bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live-run", true).Render(context.Background(), &paused); err != nil {
		t.Fatalf("render paused Automation Live: %v", err)
	}
	pausedBody := paused.String()
	if strings.Contains(pausedBody, `/run-now`) || strings.Contains(pausedBody, `>Run</button>`) {
		t.Error("paused Automation Live must not offer Run")
	}
	for _, want := range []string{`data-automation-live-header-actions`, `data-automation-live-resume`, `>Enable</button>`} {
		if !strings.Contains(pausedBody, want) {
			t.Errorf("expected paused Automation Live kebab to contain %q", want)
		}
	}
}

func TestAutomationLiveControlsUseFooter(t *testing.T) {
	graph := models.AutomationLiveGraph{
		Automation: models.Automation{ID: "automation-live-controls", Name: "Viewport controls", LifecycleState: models.AutomationActive},
	}

	var out bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live-controls", true).Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation Live: %v", err)
	}
	body := out.String()
	viewportStart := strings.Index(body, `role="region" aria-label="Live automation graph"`)
	if viewportStart < 0 {
		t.Fatal("expected Live graph viewport")
	}
	viewportEnd := strings.Index(body[viewportStart:], `</svg></div>`)
	if viewportEnd < 0 {
		t.Fatal("expected Live graph viewport end")
	}
	footerStart := strings.Index(body, `<footer class="automation-canvas-footer"`)
	if footerStart < viewportStart+viewportEnd {
		t.Fatal("expected footer after graph viewport")
	}
	footer := body[footerStart : footerStart+strings.Index(body[footerStart:], `</footer>`)]
	for _, want := range []string{`data-automation-live-viewport-controls`, `data-automation-zoom-out`, `data-automation-zoom-in`, `data-automation-fit`} {
		if !strings.Contains(footer, want) {
			t.Errorf("footer missing %q", want)
		}
		if strings.Count(body, " "+want) != 1 {
			t.Errorf("expected one %q", want)
		}
	}

}

func TestAutomationLiveMatchesEditVisualScale(t *testing.T) {
	nodes := []models.AutomationLiveNode{
		{AutomationNode: models.AutomationNode{ID: "first", Name: "First", PositionX: 120, PositionY: -40}},
		{AutomationNode: models.AutomationNode{ID: "second", Name: "Second", PositionX: 520, PositionY: 160}},
	}
	graph := models.AutomationLiveGraph{
		Automation: models.Automation{ID: "automation-live-scale", Name: "Visual scale", LifecycleState: models.AutomationActive},
		Nodes:      nodes,
		Edges: []models.AutomationLiveEdge{{AutomationEdge: models.AutomationEdge{
			SourceNodeID: "first", TargetNodeID: "second",
		}}},
	}

	var out bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live-scale", true).Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation Live: %v", err)
	}
	body := out.String()
	for _, want := range []string{
		`transform="translate(120 -40)"`,
		`x1="290" y1="12" x2="520" y2="212"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected Live graph to match Edit coordinate scale with %q", want)
		}
	}
	for _, scaled := range []string{`translate(150 -46)`, `x1="320"`, `x2="650"`} {
		if strings.Contains(body, scaled) {
			t.Errorf("Live graph must not shrink nodes through legacy expanded coordinates %q", scaled)
		}
	}
}

func TestAutomationEditKeepsEditableBreadcrumbWithSelectorCaretAfterName(t *testing.T) {
	candidate := models.AutomationDraftCandidate{SchemaVersion: 1, Name: "Saved Automation", AutomationType: "custom", AdapterKey: "custom"}
	page := models.AutomationBuilderPage{AutomationID: "automation-saved", Source: "blank", Result: models.AutomationDraftResult{Candidate: candidate}}
	if got := automationBuilderPageTitle(page); got != candidate.Name {
		t.Fatalf("saved Automation builder title = %q, want %q", got, candidate.Name)
	}
	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-saved").Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	body := out.String()
	for _, want := range []string{
		`data-automation-editable-breadcrumb`,
		`data-automation-name`,
		`data-breadcrumb-selector-caret-only`,
		`aria-label="Switch Automation"`,
		`/breadcrumb-selectors/automations?project_id=project-saved&amp;current_id=automation-saved&amp;view=edit`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("saved Automation edit is missing %q", want)
		}
	}
	if got := len(regexp.MustCompile(`<input[^>]+data-automation-name`).FindAllString(body, -1)); got != 1 {
		t.Errorf("saved Automation edit rendered %d name inputs, want 1", got)
	}
	originalNameInput := `<input class="ov-breadcrumb-name input input-bordered ml-1 h-8 min-w-0 flex-1 px-[3px] py-0 text-xl font-bold leading-none sm:max-w-xl sm:text-2xl" form="automation-design-form" name="automation_name" value="Saved Automation" maxlength="200" required data-automation-name aria-label="Automation name">`
	if !strings.Contains(body, originalNameInput) {
		t.Errorf("saved Automation edit name input must retain its exact pre-selector position and sizing classes")
	}
	directInputThenSelector := regexp.MustCompile(`(?s)data-automation-editable-breadcrumb[^>]*>.*?<span[^>]*>/</span>\s*<input[^>]+data-automation-name[^>]*>\s*<div class="min-w-0 shrink-0 w-0 overflow-visible" data-breadcrumb-selector`)
	if !directInputThenSelector.MatchString(body) {
		t.Errorf("name input must remain a direct breadcrumb flex child and the following caret must consume no layout width")
	}
	breadcrumbStart := strings.Index(body, `data-automation-editable-breadcrumb`)
	namePosition := strings.Index(body[breadcrumbStart:], `data-automation-name`)
	selectorPosition := strings.Index(body[breadcrumbStart:], `data-breadcrumb-selector`)
	if breadcrumbStart < 0 || namePosition < 0 || selectorPosition < 0 || namePosition >= selectorPosition {
		t.Errorf("selector caret must follow the editable name input in the breadcrumb")
	}
	for _, forbidden := range []string{`>Automation name</span>`, `>Edit</h2>`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("saved Automation edit must preserve its prior header without %q", forbidden)
		}
	}
}

func TestAutomationBlankBuilderUsesEditableBreadcrumbAndFullHeightEditor(t *testing.T) {
	candidate := models.AutomationDraftCandidate{SchemaVersion: 1, Name: "Blank Automation", AutomationType: "custom", AdapterKey: "custom"}
	page := models.AutomationBuilderPage{Source: "blank", Result: models.AutomationDraftResult{Candidate: candidate}, YAML: "schema_version: 1\nname: Blank Automation\n"}
	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-blank-editor").Render(context.Background(), &out); err != nil {
		t.Fatalf("render blank Automation builder: %v", err)
	}
	body := out.String()
	for _, want := range []string{
		`data-automation-builder-header`,
		`data-automation-editable-breadcrumb`,
		`data-automation-name`,
		`data-automation-builder-save`,
		`class="min-w-0 min-h-0 mb-0 flex flex-1 min-h-[20rem] flex-col"`,
		`class="automation-canvas-shell relative w-full overflow-hidden flex-1 min-h-[20rem]"`,
		`data-automation-connect-status`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("blank builder must use the saved-editor layout with %q", want)
		}
	}
	for _, forbidden := range []string{
		`data-automation-builder-name`,
		`<h3 class="font-semibold">Canvas</h3>`,
		`Drag nodes to arrange them and empty space to pan.`,
		`Connect steps:`,
		`data-automation-builder-card-actions`,
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("blank builder must not retain blank-only canvas chrome %q", forbidden)
		}
	}
}

func TestAutomationCanvasIncludesDetailsConfigurationView(t *testing.T) {
	page := models.AutomationBuilderPage{AutomationID: "automation-copy", Result: models.AutomationDraftResult{Candidate: models.AutomationDraftCandidate{SchemaVersion: 1, Name: "Typography", AutomationType: "custom", AdapterKey: "custom"}}, YAML: "schema_version: 1\nname: Typography\n"}
	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-yaml-copy").Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation YAML builder: %v", err)
	}
	body := out.String()
	for _, want := range []string{"data-automation-connect-status", "data-automation-details-panel", "data-automation-details-form", "data-automation-node-details", "data-automation-edge-details"} {
		if !strings.Contains(body, want) {
			t.Errorf("interactive authoring page must render %q", want)
		}
	}
	for _, forbidden := range []string{"Automation YAML", "YAML controls node and connection configuration", `data-automation-yaml-preview`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("interactive authoring page must omit obsolete YAML chrome %q", forbidden)
		}
	}
}

func TestAutomationLiveSmallGraphViewBoxMatchesEdit(t *testing.T) {
	for name, liveNodes := range map[string][]models.AutomationLiveNode{
		"one node": {
			{AutomationNode: models.AutomationNode{PositionX: 0, PositionY: 0}},
		},
		"small graph": {
			{AutomationNode: models.AutomationNode{PositionX: 0, PositionY: 0}},
			{AutomationNode: models.AutomationNode{PositionX: 260, PositionY: 0}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			draftNodes := make([]models.AutomationDraftNode, 0, len(liveNodes))
			for _, node := range liveNodes {
				draftNodes = append(draftNodes, models.AutomationDraftNode{Position: &models.AutomationDraftPoint{X: node.PositionX, Y: node.PositionY}})
			}
			liveViewBox := automationLiveGraphViewBox(liveNodes)
			editViewBox := automationDraftGraphViewBox(draftNodes)
			if liveViewBox != editViewBox {
				t.Fatalf("Live and Edit must use identical graph bounds for visual-scale parity: Live=%s Edit=%s", liveViewBox, editViewBox)
			}
		})
	}
}

func TestAutomationLiveCanvasFillsAvailableHeight(t *testing.T) {
	graph := models.AutomationLiveGraph{
		Automation: models.Automation{ID: "automation-live-height", Name: "Full height", LifecycleState: models.AutomationActive},
	}

	var out bytes.Buffer
	if err := AutomationLiveContent(graph, "project-live-height", true).Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation Live: %v", err)
	}
	body := out.String()

	for _, want := range []string{
		`id="automation-live" class="flex h-full min-w-0 max-w-full flex-col"`,
		`class="min-w-0 min-h-0 flex flex-1 flex-col" data-automation-readonly-canvas`,
		`class="automation-canvas-shell relative min-h-[20rem] w-full flex-1 overflow-hidden"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected Automation Live viewport-filling layout to contain %q", want)
		}
	}
	for _, forbidden := range []string{`max-h-[42rem]`, `flex-none`, `h-[calc(100dvh-26rem)]`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("Automation Live canvas must not retain capped viewport sizing %q", forbidden)
		}
	}
}

func TestAutomationBuilderUsesInteractiveGraphAndYAMLEditor(t *testing.T) {
	candidate := models.AutomationDraftCandidate{SchemaVersion: 1, Name: "Builder YAML", AutomationType: "custom", AdapterKey: "custom"}
	page := models.AutomationBuilderPage{Result: models.AutomationDraftResult{Candidate: candidate}, YAML: "schema_version: 1\nname: Builder YAML\n"}
	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-builder-yaml").Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation YAML builder: %v", err)
	}
	body := out.String()
	for _, want := range []string{`[data-automation-yaml-fold]:focus-visible { outline: 1px solid oklch(var(--bc) / .5);`, `aria-label="Automation graph builder"`, `data-automation-graph-panel`, `data-automation-yaml-panel`, `data-automation-yaml-editor`, `data-automation-zoom-in`, `data-automation-fit`, `data-automation-reset`, `data-automation-node-tool`, `[data-ov-theme-layer="custom"] .automation-graph-node { fill: var(--ov-surface-raised); stroke: var(--ov-automation-node-border); stroke-width: 2.5; }`, `[data-ov-theme-layer="custom"] .automation-graph-edge { stroke: var(--ov-automation-edge); opacity: 1; }`, `[data-ov-theme-layer="custom"] .automation-graph-arrow { fill: var(--ov-automation-edge); opacity: 1; }`, `[data-ov-theme-layer="custom"] .automation-edge-foreground { stroke: var(--ov-automation-edge); opacity: 1; }`, `[data-ov-theme-layer="custom"] .automation-edge-foreground--selected { stroke: var(--ov-focus); opacity: 1; }`, `[data-ov-theme-layer="custom"] [data-automation-yaml-panel] { --ov-yaml-indent-dot: var(--ov-yaml-indent-rail); --ov-yaml-indent-active: var(--ov-focus); }`} {
		if !strings.Contains(body, want) {
			t.Errorf("expected interactive YAML builder to contain %q", want)
		}
	}
}

func TestAutomationYAMLBuilderUsesConsistentLayout(t *testing.T) {
	candidate := models.AutomationDraftCandidate{SchemaVersion: 1, Name: "YAML Automation", AutomationType: "custom", AdapterKey: "custom"}
	for source, id := range map[string]string{"blank": "", "template": "", "edit": "automation-edit"} {
		page := models.AutomationBuilderPage{AutomationID: id, Source: source, Result: models.AutomationDraftResult{Candidate: candidate}, YAML: "schema_version: 1\nname: YAML Automation\n"}
		var out bytes.Buffer
		if err := AutomationBuilderContent(page, "project-yaml-layout").Render(context.Background(), &out); err != nil {
			t.Fatalf("render %s YAML builder: %v", source, err)
		}
		body := out.String()
		for _, want := range []string{`data-automation-yaml-builder`, `data-automation-yaml-form`, `data-automation-yaml-editor`, `data-automation-draft-canvas`, `data-automation-graph-panel`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s synchronized YAML builder missing %q", source, want)
			}
		}
		if !strings.Contains(body, `data-automation-yaml-panel hidden style="display: none" class="card flex min-h-[20rem] flex-1 flex-col overflow-hidden rounded-box border border-base-300 bg-base-100 px-0 py-4 font-mono text-sm leading-6"`) {
			t.Errorf("%s YAML panel must grow to fill the builder card while remaining hidden in Graph mode", source)
		}
		if !strings.Contains(body, `data-automation-yaml-editor-shell`) || !strings.Contains(body, `data-automation-yaml-editor-viewport`) || !strings.Contains(body, `data-automation-yaml-highlight`) || !strings.Contains(body, `data-automation-yaml-fold-controls`) || !strings.Contains(body, `data-automation-yaml-line-numbers`) {
			t.Errorf("%s YAML editor must fill its panel with a highlighted, foldable line-number gutter", source)
		}
		for _, want := range []string{`data-automation-yaml-highlight-line`, `whitespace-pre`, `wrap="off"`, `data-automation-yaml-line-number`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s YAML editor must render source without wrapping, relying on horizontal scroll: missing %q", source, want)
			}
		}
		if !strings.Contains(body, `class="relative min-h-0 min-w-0 flex-1 overflow-hidden" data-automation-yaml-editor-viewport`) || !strings.Contains(body, `class="group relative shrink-0 overflow-hidden border-r border-base-300" style="box-sizing: border-box; width: max-content; min-width: 3.25rem; flex: 0 0 auto;"`) || !strings.Contains(body, `class="m-0 h-full w-full min-w-0 select-none overflow-hidden whitespace-nowrap pb-0 pl-2 pr-2 pt-0 text-left text-xs text-base-content/45" style="box-sizing: border-box; text-align: left !important;"`) || !strings.Contains(body, `data-automation-yaml-fold-controls hidden`) || !strings.Contains(body, `left:calc(' + column + 'ch + 0.65ch)`) {
			t.Errorf("%s YAML gutter must reserve a split-diff-style line-number lane and keep the fold-control lane hidden", source)
		}
		if !strings.Contains(body, `graphButton && graphButton.addEventListener('click', function() { previewYAMLThenSelect('graph'); });`) {
			t.Errorf("%s Graph selector must canonicalize pending YAML before opening node details", source)
		}
		for _, want := range []string{`data-automation-yaml-indent-guides`, `data-automation-yaml-indent-dot`, `data-automation-yaml-indent-rail`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s YAML indentation must use visual-only guides over source spaces: missing %q", source, want)
			}
		}
		if !strings.Contains(body, `width:1px;z-index:20;background-color:`) || !strings.Contains(body, `function yamlRailColor(active)`) || !strings.Contains(body, `var(--ov-yaml-indent-active, var(--ov-focus`) || !strings.Contains(body, `var(--ov-yaml-indent-rail, var(--ov-border-strong`) {
			t.Errorf("%s YAML indentation rails must use a visible continuous theme-colored layer", source)
		}
		if strings.Contains(body, `marker = column % 2 === 0 ? '│' : '·'`) {
			t.Errorf("%s YAML indentation must not substitute guide characters into the source overlay flow", source)
		}
		if strings.Contains(body, `[data-automation-yaml-panel]:focus-within { --ov-yaml-indent-dot: var(--ov-focus); --ov-yaml-indent-rail: var(--ov-focus); }`) {
			t.Errorf("%s YAML focus must not recolor every indentation guide; only the active innermost rail should highlight", source)
		}
	}
}

func TestAutomationBuilderShowsMaintainedVisionSourceNotice(t *testing.T) {
	candidate := models.AutomationDraftCandidate{
		SchemaVersion:  1,
		Name:           "Native SDLC",
		AutomationType: "native_sdlc",
		AdapterKey:     "native_sdlc",
		Nodes:          []models.AutomationDraftNode{{Key: "vision_suggestions", Name: "Vision Suggestions", Type: models.AutomationNodeTrigger, Role: "task", Config: map[string]any{"prompt": "check VISION.md"}}},
	}
	page := models.AutomationBuilderPage{Result: models.AutomationDraftResult{
		Candidate: candidate,
		Warnings:  []string{"Vision Suggestions can run, but no root VISION.md was found; add one or customize the prompt/source before enabling this schedule."},
	}, YAML: "schema_version: 1\nname: Native SDLC\n"}
	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-vision-source").Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation builder: %v", err)
	}
	body := out.String()
	if !strings.Contains(body, `data-automation-vision-source="vision_suggestions"`) {
		t.Fatal("Vision Suggestions node must show a vision-source preflight")
	}
	if !strings.Contains(body, "no root VISION.md was found") {
		t.Fatal("missing VISION.md warning must be visible in the builder")
	}
}

func TestAutomationBuilderSerializesGitHubImplementationCategoryToYAML(t *testing.T) {
	candidate := models.AutomationDraftCandidate{SchemaVersion: 1, Name: "GitHub SDLC", AutomationType: "github_sdlc", AdapterKey: "github_sdlc"}
	page := models.AutomationBuilderPage{Result: models.AutomationDraftResult{Candidate: candidate}, YAML: "schema_version: 1\nname: GitHub SDLC\n"}
	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-github-category").Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation YAML builder: %v", err)
	}
	body := out.String()
	if strings.Contains(body, `name="node_implementation_category"`) {
		t.Error("GitHub implementation category remains runtime-controlled")
	}
	if !strings.Contains(body, `data-automation-yaml-editor`) {
		t.Error("GitHub YAML template must use the canonical YAML editor")
	}
}

func TestAutomationBuilderReadOnlyGraphUsesScheduleWording(t *testing.T) {
	candidate := models.AutomationDraftCandidate{SchemaVersion: 1, Name: "Schedule wording", AutomationType: "custom", AdapterKey: "custom", Nodes: []models.AutomationDraftNode{{Key: "daily", Name: "Daily review", Type: models.AutomationNodeTrigger, Role: "fixed_schedule", Position: &models.AutomationDraftPoint{}}}}
	page := models.AutomationBuilderPage{Result: models.AutomationDraftResult{Candidate: candidate}, YAML: "schema_version: 1\nname: Schedule wording\n"}
	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-schedule-wording").Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation builder: %v", err)
	}
	body := out.String()
	for _, want := range []string{`<span>Schedule</span>`, `data-port-kind=`, `aria-label="Input for`, `aria-label="Output from`} {
		if !strings.Contains(body, want) {
			t.Errorf("interactive graph must render %q", want)
		}
	}
}

func TestAutomationBuilderRendersDeleteControls(t *testing.T) {
	candidate := models.AutomationDraftCandidate{SchemaVersion: 1, Name: "Delete controls", AutomationType: "custom", AdapterKey: "custom", Nodes: []models.AutomationDraftNode{
		{Key: "first", Name: "First", Type: models.AutomationNodeAgentTask, Role: "task", Position: &models.AutomationDraftPoint{}},
		{Key: "second", Name: "Second", Type: models.AutomationNodeOutcome, Role: "completed", Position: &models.AutomationDraftPoint{X: 220}},
	}, Edges: []models.AutomationDraftEdge{{Key: "first_second", From: "first", To: "second", FromPort: "right", ToPort: "left"}}}
	page := models.AutomationBuilderPage{Result: models.AutomationDraftResult{Candidate: candidate}, YAML: "schema_version: 1\nname: No delete controls\n"}
	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-no-delete-controls").Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation builder: %v", err)
	}
	body := out.String()
	for _, want := range []string{`automation-node-delete`, `automation-edge-delete`, `data-delete-node`, `data-delete-edge`} {
		if !strings.Contains(body, want) {
			t.Errorf("interactive builder must render delete control %q", want)
		}
	}
	if strings.Contains(body, `>Delete node<`) || strings.Contains(body, `>Delete connection<`) {
		t.Error("Details view node/edge delete controls must be icon-only trash-can buttons, not text labels")
	}
	if !strings.Contains(body, `name="remove_edge" value="first_second" aria-label="Delete connection First to Second"`) {
		t.Error("Details view is missing an icon-only delete-connection button with an accessible label")
	}
	deleteEdgeButtonStart := strings.Index(body, `name="remove_edge" value="first_second"`)
	if deleteEdgeButtonStart < 0 || !strings.Contains(body[deleteEdgeButtonStart:deleteEdgeButtonStart+400], `<svg`) {
		t.Error("Details view delete-connection button must render a trash-can SVG icon")
	}
}

func TestBrowserFunctional_AutomationBuilderDetailsHeaderSaveSubmitsBreadcrumbNameInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	candidate := models.AutomationDraftCandidate{
		SchemaVersion:  1,
		Name:           "Original Details Name",
		AutomationType: "custom",
		AdapterKey:     "custom",
		Nodes: []models.AutomationDraftNode{{
			Key:      "first",
			Name:     "First",
			Type:     models.AutomationNodeAgentTask,
			Role:     "task",
			Config:   map[string]any{"prompt": "Details prompt", "priority": 2},
			Position: &models.AutomationDraftPoint{X: 0, Y: 0},
		}},
	}
	page := models.AutomationBuilderPage{
		Source: "blank",
		Result: models.AutomationDraftResult{Candidate: candidate},
		YAML:   "schema_version: 1\nname: Original Details Name\nautomation_type: custom\nadapter_key: custom\nnodes:\n  - key: first\n    name: First\n    type: agent_task\n    role: task\n",
	}
	var out bytes.Buffer
	if err := AutomationBuilderContent(page, "project-details-save").Render(context.Background(), &out); err != nil {
		t.Fatalf("render Automation builder Details save fixture: %v", err)
	}

	const editedName = "Edited Details Breadcrumb Name"
	runner := `<script>
window.addEventListener('DOMContentLoaded', function() {
  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method: 'POST'}); }
  function fail(message) { report('fail', message); }
  try {
    var name = document.querySelector('[data-automation-name]');
    var detailsButton = document.querySelector('[data-node-key]');
    var detailsPanel = document.querySelector('[data-automation-details-panel]');
    var save = document.querySelector('[data-automation-builder-save]');
    if (!name || !detailsButton || !detailsPanel || !save) return fail('missing Details header-save fixture elements');
    name.value = '` + editedName + `';
    name.dispatchEvent(new Event('input', {bubbles: true}));
    detailsButton.dispatchEvent(new KeyboardEvent('keydown', {key:'Enter', bubbles:true}));
    if (detailsPanel.hidden || window.getComputedStyle(detailsPanel).display === 'none') return fail('Details panel was not selected before header save');
    function assertSingleHeaderSave(theme) {
      document.documentElement.setAttribute('data-theme', theme);
      var headerSaves = document.querySelectorAll('[data-automation-builder-save]');
      if (headerSaves.length !== 1) return fail(theme + ' theme rendered header save count=' + headerSaves.length);
      if (detailsPanel.querySelector('[data-automation-details-save]')) return fail(theme + ' theme rendered duplicate Details save marker');
      var duplicateText = Array.prototype.filter.call(detailsPanel.querySelectorAll('button'), function(button) {
        return button.textContent.trim().toLowerCase() === 'save changes';
      });
      if (duplicateText.length) return fail(theme + ' theme rendered duplicate Details Save changes button');
    }
    assertSingleHeaderSave('dark');
    assertSingleHeaderSave('light');
    save.click();
  } catch (error) {
    fail(String(error && error.stack || error));
  }
});
</script>`

	browserResult := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>body{margin:0;padding:20px}*{box-sizing:border-box}.flex{display:flex}.flex-col{flex-direction:column}svg[data-automation-canvas]{display:block;width:100%%;height:400px}</style></head><body>%s%s</body></html>`, out.String(), runner)
		case "/automations/builder":
			if r.Method != http.MethodPost {
				http.NotFound(w, r)
				return
			}
			if err := r.ParseForm(); err != nil {
				browserResult <- "fail:" + err.Error()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if got := r.FormValue("automation_yaml"); !strings.Contains(got, editedName) {
				browserResult <- "fail:Details header save submitted automation_name=" + got
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.FormValue("save_changes") != "true" {
				browserResult <- "fail:Details header save did not submit save_changes=true"
				w.WriteHeader(http.StatusNoContent)
				return
			}
			browserResult <- "pass:"
			w.WriteHeader(http.StatusNoContent)
		case "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stderrPath := filepath.Join(t.TempDir(), "automation-details-header-save.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-software-rasterizer",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--no-first-run",
		"--no-default-browser-check",
		"--window-size=1000,700",

		server.URL,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	defer stopBrowserProcess(cmd)

	select {
	case outcome := <-browserResult:
		if outcome != "pass:" {
			stderr, _ := os.ReadFile(stderrPath)
			t.Fatalf("Automation Details header-save regression failed: %s\n%s", outcome, strings.TrimSpace(string(stderr)))
		}
	case <-time.After(20 * time.Second):
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("timed out waiting for Automation Details header-save regression\n%s", strings.TrimSpace(string(stderr)))
	}
}

func TestBrowserFunctional_AutomationGraphAndNavigationInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	candidate := models.AutomationDraftCandidate{
		SchemaVersion:  1,
		Name:           "Browser YAML",
		AutomationType: "custom",
		AdapterKey:     "custom",
		Nodes: []models.AutomationDraftNode{
			{Key: "first", Name: "First", Type: models.AutomationNodeAgentTask, Role: "task", Config: map[string]any{"prompt": "YAML-only configuration"}, Position: &models.AutomationDraftPoint{X: 0, Y: 0}},
			{Key: "second", Name: "Second", Type: models.AutomationNodeAgentTask, Role: "task", Config: map[string]any{}, Position: &models.AutomationDraftPoint{X: 240, Y: 0}},
			{Key: "third", Name: "Third", Type: models.AutomationNodeOutcome, Role: "completed", Config: map[string]any{}, Position: &models.AutomationDraftPoint{X: 480, Y: 0}},
		},
		Edges: []models.AutomationDraftEdge{{Key: "first_second", From: "first", To: "second", FromPort: "right", ToPort: "left"}},
	}
	page := models.AutomationBuilderPage{
		Source: "blank",
		Result: models.AutomationDraftResult{Candidate: candidate},
		YAML: `# preloaded parser failure
schema_version: 1
name: "Browser YAML"
description: ""
automation_type: "custom"
adapter_key: "custom"
nodes:
  - key: "first"
    name: "First"
    type: "agent_task"
    role: "task"
    config:
      prompt: "YAML-only configuration"
    position:
      x: 0
      y: 0
  - key: "second"
    name: "Second"
    type: "agent_task"
    role: "task"
    config: {}
    position:
      x: 240
      y: 0
  - key: "third"
    name: "Third"
    type: "outcome"
    role: "completed"
    config: {}
    position:
      x: 480
      y: 0
edges:
  - key: "first_second"
    from: "first"
    to: "second"
    from_port: "right"
    to_port: "left"
`,
	}
	var builder bytes.Buffer
	if err := AutomationBuilderContent(page, "project-browser").Render(context.Background(), &builder); err != nil {
		t.Fatalf("render browser Automation builder: %v", err)
	}
	detailsPage := page
	detailsPage.SelectedNodeKey = "first"
	var detailsBuilder bytes.Buffer
	if err := AutomationBuilderContent(detailsPage, "project-browser").Render(context.Background(), &detailsBuilder); err != nil {
		t.Fatalf("render browser Details preview builder: %v", err)
	}

	runner := `<script>
window.addEventListener('DOMContentLoaded', function() {
  function fail(message) { throw new Error(message); }
  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method: 'POST'}); }
  function isVisible(element) {
    return !element.hidden && window.getComputedStyle(element).display !== 'none' && element.getClientRects().length > 0;
  }
  function click(selector, label) { var element = document.querySelector(selector); if (!element) fail('missing ' + label); element.click(); }
  function pointEvent(type, target, pointerId) {
    var rect = target.getBoundingClientRect();
    return new PointerEvent(type, {bubbles: true, cancelable: true, button: 0, buttons: type === 'pointerup' ? 0 : 1, pointerId: pointerId, clientX: rect.left + rect.width / 2, clientY: rect.top + rect.height / 2});
  }
  function submittedYAML(editor) {
    var values = Array.from(document.querySelectorAll('[data-automation-yaml-submission]')).map(function(input) { return input.value; });
    if (!values.length || values.some(function(value) { return value !== editor.value; })) fail('canvas mutation did not synchronize the YAML submitted by its forms');
  }
  function contains(editor, text, label) { if (!editor.value.includes(text)) fail(label + ': ' + editor.value); }
  function waitFor(check, label) {
    var started = performance.now();
    return new Promise(function(resolve, reject) {
      (function poll() {
        try { if (check()) return resolve(); } catch (error) { return reject(error); }
        if (performance.now() - started > 4000) return reject(new Error('timed out waiting for ' + label));
        window.setTimeout(poll, 20);
      })();
    });
  }
  function edge(from, to) { return Array.from(document.querySelectorAll('.automation-draft-edge')).find(function(group) { return group.dataset.from === from && group.dataset.to === to; }); }
  function port(node, side) { return document.querySelector('[data-connect-port="' + node + '"][data-port-side="' + side + '"]'); }
  function connect(from, to, pointerId) {
    var source = port(from, 'right'), target = port(to, 'left');
    if (!source || !target) fail('missing ports for ' + from + ' to ' + to);
    source.dispatchEvent(pointEvent('pointerdown', source, pointerId));
    target.dispatchEvent(pointEvent('pointerup', target, pointerId));
  }
  function reconnect(group, endpoint, targetNode, pointerId) {
    var controls = document.querySelector('[data-edge-controls][data-edge-key="' + group.dataset.edgeKey + '"]');
    var handle = controls && controls.querySelector('[data-reconnect-edge][data-edge-endpoint="' + endpoint + '"]');
    var target = port(targetNode, endpoint === 'from' ? 'right' : 'left');
    if (!handle || !target) fail('missing reconnect controls');
    handle.dispatchEvent(pointEvent('pointerdown', handle, pointerId));
    target.dispatchEvent(pointEvent('pointerup', target, pointerId));
  }
  window.addEventListener('error', function(event) { report('fail', String(event.error && event.error.stack || event.message || 'window error')); });
  (async function() {
    var editor = document.querySelector('[data-automation-yaml-editor]');
    var graph = document.querySelector('[data-automation-graph-panel]');
    var yaml = document.querySelector('[data-automation-yaml-panel]');
    var requestedInitialView = document.querySelector('[data-selected-node]');
    if (requestedInitialView && requestedInitialView.dataset.selectedNode === 'first') {
      var returnedDetails = document.querySelector('[data-automation-details-panel]');
      if (!returnedDetails || !isVisible(returnedDetails) || !isVisible(graph) || isVisible(yaml)) fail('YAML preview replacement did not restore the requested Details view');
      await report('pass', '');
      return;
    }
    if (!editor || !graph || !yaml) fail('builder did not render both graph and YAML views');
    if (editor.readOnly) fail('Edit YAML editor is unexpectedly read-only');
    var editGuard = document.querySelector('[data-automation-yaml-builder]');
    if (typeof editGuard.hasUnsavedAutomationChanges !== 'function' || editGuard.hasUnsavedAutomationChanges()) fail('fresh builder must have a clean edit snapshot');
    editGuard.dataset.automationUnsavedChanges = 'true';
    if (!editGuard.hasUnsavedAutomationChanges()) fail('server-rendered preview must remain dirty without further edits');
    editGuard.dataset.automationUnsavedChanges = 'false';
    var guardedName = editGuard.querySelector('[data-automation-name]'), originalGuardedName = guardedName.value;
    guardedName.value += ' changed';
    if (!editGuard.hasUnsavedAutomationChanges()) fail('breadcrumb name edit must protect navigation');
    guardedName.value = originalGuardedName;
    if (editGuard.hasUnsavedAutomationChanges()) fail('reverted name must restore clean state');
    var guardedDetail = editGuard.querySelector('[data-automation-details-form] input[name$="_name"]:not([type="hidden"])'), originalGuardedDetail = guardedDetail.value;
    guardedDetail.value += ' changed';
    if (!editGuard.hasUnsavedAutomationChanges()) fail('details edit must protect navigation');
    if (!editGuard.automationDraftForCopy().edits.includes(guardedDetail.value)) fail('copy must include pending details');
    guardedDetail.value = originalGuardedDetail;
    if (editGuard.hasUnsavedAutomationChanges()) fail('reverted details must restore clean state');
    ['Automation YAML', 'YAML controls node and connection configuration', 'Preview YAML'].forEach(function(legacy) {
      if (yaml.textContent.includes(legacy)) fail('obsolete YAML editor chrome remains: ' + legacy);
    });
    if (document.querySelector('[data-automation-yaml-preview]')) fail('obsolete YAML preview button remains');
    var editableBreadcrumb = document.querySelector('[data-automation-editable-breadcrumb]');
    if (!editableBreadcrumb || !editableBreadcrumb.querySelector('[data-automation-name]')) fail('blank builder must edit its name in the breadcrumb');
    if (document.querySelector('[data-automation-builder-name]')) fail('blank builder must not render a second name editor below the canvas');
    var canvasRoot = document.querySelector('[data-automation-draft-canvas]');
    if (!canvasRoot) fail('missing canvas root');
    if (Array.from(canvasRoot.querySelectorAll('h3')).some(function(element) { return element.textContent.trim() === 'Canvas'; })) fail('blank-only Canvas heading remains');
    ['Drag nodes to arrange them and empty space to pan.', 'Connect steps:'].forEach(function(legacy) {
      if (Array.from(canvasRoot.querySelectorAll('*')).some(function(element) { return element.children.length === 0 && element.textContent.includes(legacy); })) fail('blank-only canvas chrome remains: ' + legacy);
    });
    if (!isVisible(graph) || isVisible(yaml)) fail('initial Graph view must show only the canvas');
    await waitFor(function() {
      var diagnostic = document.querySelector('[data-automation-yaml-diagnostic]');
      return diagnostic && !diagnostic.classList.contains('hidden') && diagnostic.textContent.includes('line 1');
    }, 'initial YAML diagnostic');
    var initialDiagnostic = document.querySelector('[data-automation-yaml-diagnostic]');
    if (!initialDiagnostic || initialDiagnostic.classList.contains('hidden') || !initialDiagnostic.textContent.includes('line 1')) fail('preloaded YAML was not validated during editor initialization');
    var details = document.querySelector('#automation-node-panel');
    var detailsButton = document.querySelector('[data-node-key]');
    var graphButton = document.querySelector('[data-automation-view-graph]');
    var yamlButton = document.querySelector('[data-automation-view-yaml]');
    if (!details || !detailsButton || !graphButton || !yamlButton) fail('Details view switcher or panel is missing');
    function expectBuilderActive(view, label) {
      [[graphButton, 'graph'], [yamlButton, 'yaml']].forEach(function(pair) {
        var selected = pair[1] === view;
        if (!pair[0].classList.contains('ov-menu-choice')) fail(label + ' missing shared choice style');
        if (pair[0].getAttribute('aria-pressed') !== String(selected)) fail(label + ' aria-pressed mismatch for ' + pair[1]);
      });
    }
    expectBuilderActive('graph', 'initial builder Graph view');
    if (!details.querySelector('[data-automation-details-form]')) fail('Details view is missing its form');
    if (!details.querySelector('[data-automation-node-detail]')) fail('Details view is missing node details');
    if (!details.querySelector('[data-automation-edge-detail]')) fail('Details view is missing transition details');
    click('[data-automation-view-yaml]', 'YAML view button');
    expectBuilderActive('yaml', 'selected builder YAML view');
    await waitFor(function() {
      var diagnostic = document.querySelector('[data-automation-yaml-diagnostic]');
      return diagnostic && diagnostic.textContent.includes('line 2');
    }, 'visible-panel YAML diagnostic');
    var diagnostic = document.querySelector('[data-automation-yaml-diagnostic]');
    if (!diagnostic || !diagnostic.textContent.includes('line 2')) fail('preloaded YAML was not validated when the YAML panel became visible');
    editor.value = editor.value.replace('# preloaded parser failure\n', '');
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    await waitFor(function() { return diagnostic.classList.contains('hidden'); }, 'valid YAML diagnostic to clear');
    if (!diagnostic.classList.contains('hidden')) fail('valid YAML did not clear the preloaded diagnostic');
    window.setAutomationCanvasView(canvasRoot, 'graph');
    detailsButton.dispatchEvent(new KeyboardEvent('keydown', {key:'Enter', bubbles:true}));
    expectBuilderActive('graph', 'selected node details');
    if (!isVisible(details) || !isVisible(graph) || isVisible(yaml)) fail('node details must keep graph visible: '+JSON.stringify({details:isVisible(details),graph:isVisible(graph),yaml:isVisible(yaml),node:detailsButton.outerHTML,hidden:details.hidden}));
    if (!details.querySelector('textarea[name="node_first_prompt"]') || !details.querySelector('textarea[name="node_first_goal"]')) fail('Details view omitted prior task configuration controls');
    click('[data-automation-view-yaml]', 'YAML view button after Details');
    expectBuilderActive('yaml', 're-selected builder YAML view');
    if (!isVisible(yaml) || isVisible(graph) || isVisible(details)) fail('YAML switch did not restore the editable YAML view');
	    var gutter = document.querySelector('[data-automation-yaml-gutter]');
	    var editorShell = document.querySelector('[data-automation-yaml-editor-shell]');
	    var lineNumbers = document.querySelector('[data-automation-yaml-line-numbers]');    var highlight = document.querySelector('[data-automation-yaml-highlight]');
    var foldControls = document.querySelector('[data-automation-yaml-fold-controls]');
	    if (!gutter || !editorShell || !lineNumbers || lineNumbers.querySelectorAll('[data-automation-yaml-line-number]').length < 3) fail('YAML editor did not render a line-number gutter');    if (window.getComputedStyle(lineNumbers).whiteSpace !== 'nowrap') fail('YAML gutter line numbers must not wrap into the section-control lane');
    if (editor.getAttribute('wrap') !== 'off') fail('YAML editor must not wrap long YAML values; horizontal scroll is used instead');
    if (window.getComputedStyle(editor).whiteSpace !== 'pre') fail('YAML editor must render source with plain pre formatting (no wrap) to keep caret positioning reliable');
    if (foldControls && window.getComputedStyle(foldControls).display !== 'none') fail('YAML section-fold controls must remain hidden for now');
    if (document.querySelector('[data-automation-yaml-fold]')) fail('YAML editor must not render any section-fold buttons while folding is disabled');
    if (!highlight || !highlight.querySelector('[data-automation-yaml-key]')) fail('YAML editor did not syntax-highlight YAML keys');
    await new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); });
    var indentGuides = highlight.querySelector('[data-automation-yaml-indent-guides]');
    var indentDot = highlight.querySelector('[data-automation-yaml-indent-dot]');
    var indentRails = highlight.querySelectorAll('[data-automation-yaml-indent-rail]');
    if (!indentGuides || !indentDot || !indentRails.length) fail('YAML editor did not render visual-only dot and rail indentation guides');
    if (indentGuides.textContent.includes('│')) fail('YAML indentation rails must not be source-flow characters');
    if (window.getComputedStyle(indentDot).position !== 'absolute' || window.getComputedStyle(indentRails[0]).position !== 'absolute') fail('YAML indentation guides must be positioned over source indentation, not laid out as editable text');
    if (window.getComputedStyle(indentDot).backgroundColor === 'rgba(0, 0, 0, 0)') fail('YAML indentation dots must be non-editable visual overlays');
    var firstDotBounds = indentDot.getBoundingClientRect();
    var firstRailBounds = Array.from(indentRails).sort(function(left, right) { return left.getBoundingClientRect().left - right.getBoundingClientRect().left; })[0].getBoundingClientRect();
	    if (firstDotBounds.left <= firstRailBounds.right) fail('the first indentation dot must render visibly after the first vertical grouping rail');    if (!Array.from(indentRails).some(function(rail) { return rail.getBoundingClientRect().height > 24 && window.getComputedStyle(rail).backgroundColor !== 'rgba(0, 0, 0, 0)'; })) fail('YAML indentation rails must continuously span nested YAML rows with a visible color');
	    var gutterBounds = gutter.getBoundingClientRect(), editorShellBounds = editorShell.getBoundingClientRect(), numberBounds = lineNumbers.getBoundingClientRect();
	    if (Math.abs(gutterBounds.left - editorShellBounds.left) > 1 || Math.abs(numberBounds.width - gutterBounds.width) > 1 || numberBounds.left < gutterBounds.left - 1 || numberBounds.right > gutterBounds.right + 1) fail('YAML line numbers must stay contained in the reserved gutter: shell=' + editorShellBounds.left + ',' + editorShellBounds.right + ' gutter=' + gutterBounds.left + ',' + gutterBounds.right + ' number=' + numberBounds.left + ',' + numberBounds.right);    var firstLineNumber = lineNumbers.querySelector('[data-automation-yaml-line-number]');
    var firstLineNumberRange = document.createRange();
    firstLineNumberRange.selectNodeContents(firstLineNumber);
    var firstLineNumberTextBounds = firstLineNumberRange.getBoundingClientRect();
	    if (Math.abs(firstLineNumberTextBounds.left - (gutterBounds.left + 8)) > 1) fail('YAML line numbers must use the split-diff 8px left inset: text=' + firstLineNumberTextBounds.left + ', gutter=' + gutterBounds.left);    var editorPadding = window.getComputedStyle(editor).paddingLeft, highlightPadding = window.getComputedStyle(highlight).paddingLeft;
    if (editorPadding !== '12px' || highlightPadding !== '12px') fail('YAML source must use the split diff viewer\'s px-3 content inset: editor=' + editorPadding + ', highlight=' + highlightPadding);
    if (highlight.querySelector('[data-automation-yaml-key]').classList.contains('text-warning')) fail('YAML editor keys still use the warning color');
    var originalYAML = editor.value;
    // Check geometry on a fresh edit without depending on timing or machine speed.
    editor.value = 'section:\n' + '  - item\n'.repeat(40) + 'end: true';
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    var sourceRows = highlight.querySelectorAll('[data-automation-yaml-highlight-line]');
    sourceRows[1].style.minHeight = '40px';
    var writes = new MutationObserver(function() {}), interleavedReads = 0;
    writes.observe(lineNumbers, {subtree: true, attributes: true, attributeFilter: ['style']});
    sourceRows.forEach(function(row) {
      var bounds = row.getBoundingClientRect;
      row.getBoundingClientRect = function() {
        if (writes.takeRecords().length) interleavedReads++;
        return bounds.call(row);
      };
    });
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    writes.disconnect();
    if (interleavedReads) fail('YAML geometry reads followed gutter writes ' + interleavedReads + ' times');
    var numberRows = lineNumbers.querySelectorAll('[data-automation-yaml-line-number]');
    if (numberRows.length !== 42 || numberRows[1].offsetHeight !== 40) fail('YAML line numbers did not adapt to changed source heights');
    var rail = highlight.querySelector('[data-automation-yaml-indent-rail]');
    if (!rail || rail.offsetTop !== sourceRows[1].offsetTop || rail.offsetTop + rail.offsetHeight !== sourceRows[41].offsetTop) fail('YAML indentation rail is misaligned');
    editor.value = editor.value.replace('  - item', '  - <em>updated</em>');
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    var edited = highlight.querySelector('[data-automation-yaml-highlight-line][data-yaml-line="2"]');
    if (!edited || edited.textContent !== '- <em>updated</em>' || edited.querySelector('em')) fail('inline YAML edit was not highlighted as literal text');
    if (!sourceRows[2].isConnected || !rail.isConnected || !numberRows[1].isConnected) fail('single-line YAML edit replaced unrelated elements');
    editor.value = editor.value.replace('  - <em>updated</em>', '  # commented out');
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    if (!highlight.querySelector('[data-automation-yaml-comment]') || rail.isConnected) fail('a comment edit must recompute indentation groups');
    editor.value = editor.value.replace('  - item', '    - item');
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    if (!highlight.querySelector('[data-automation-yaml-indent-rail][data-yaml-rail-column="2"]')) fail('indent change did not create its nested rail');
    editor.value = editor.value.replace('section:', 'title: Test').replace('end: true', 'end: false');
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    if (!highlight.textContent.includes('title: Test') || !highlight.textContent.includes('end: false')) fail('multi-line edits must update every changed line');
    editor.value = 'section:\n  message: "' + 'long YAML value '.repeat(40) + '"\nnext: "still visible"\n';
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    await new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); });
    var longSourceLine = highlight.querySelector('[data-automation-yaml-highlight-line][data-yaml-line="2"]');
    var longNumberLine = lineNumbers.querySelector('[data-automation-yaml-line-number][data-yaml-line="2"]');
    if (!longSourceLine || !longNumberLine) fail('unwrapped long YAML source did not retain its own line number');
    if (editor.scrollWidth <= editor.clientWidth) fail('a long YAML value must overflow horizontally instead of wrapping');
    if (window.getComputedStyle(editor).whiteSpace !== 'pre' || window.getComputedStyle(highlight).whiteSpace !== 'pre') fail('the editable textarea and its highlight overlay must both use plain pre formatting so their unwrapped text geometry stays pixel-identical for caret placement');
    if (window.getComputedStyle(editor).paddingLeft !== window.getComputedStyle(highlight).paddingLeft) fail('the editable textarea and its highlight overlay must share identical left padding so native clicks land on the correct character');
    editor.value = originalYAML;
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    editor.focus();
    if (document.activeElement !== editor) fail('YAML editor did not accept keyboard focus');
    var caretColor = window.getComputedStyle(editor).caretColor;
    if (!caretColor || caretColor === 'auto' || caretColor === 'transparent' || caretColor === 'rgba(0, 0, 0, 0)') fail('YAML editor caret is not visible');
    var promptYAML = 'prompt: |\n  Review changes.\n  Run tests.\n  Report failures.';
    var indentedPrompt = 'prompt: |\n    Review changes.\n    Run tests.\n  Report failures.';
    function selectPrompt(start, end, direction) {
      editor.value = promptYAML;
      editor.dispatchEvent(new Event('input', {bubbles: true}));
      editor.setSelectionRange(start, end, direction);
    }
    function checkBlockTab(expected, start, end, direction) {
      if (editor.dispatchEvent(new KeyboardEvent('keydown', {bubbles: true, cancelable: true, key: 'Tab'}))) fail('block Tab did not prevent focus traversal');
      if (editor.value !== expected) fail('block Tab changed YAML unexpectedly: ' + JSON.stringify(editor.value));
      if (document.activeElement !== editor) fail('block Tab lost editor focus');
      if (editor.selectionStart !== start || editor.selectionEnd !== end || editor.selectionDirection !== direction) {
        fail('block Tab lost selection: ' + [editor.selectionStart, editor.selectionEnd, editor.selectionDirection]);
      }
    }
    var firstInstruction = promptYAML.indexOf('  Review');
    var secondEnd = promptYAML.indexOf('\n  Report');
    selectPrompt(firstInstruction, secondEnd, 'forward');
    checkBlockTab(indentedPrompt, firstInstruction + 2, secondEnd + 4, 'forward');
    await waitFor(function() { return diagnostic.textContent === indentedPrompt; }, 'exact indented prompt echoed by YAML validation');
    checkBlockTab('prompt: |\n      Review changes.\n      Run tests.\n  Report failures.', firstInstruction + 4, secondEnd + 8, 'forward');
    var partialStart = promptYAML.indexOf('changes');
    var partialEnd = promptYAML.indexOf('tests');
    selectPrompt(partialStart, partialEnd, 'backward');
    checkBlockTab(indentedPrompt, partialStart + 2, partialEnd + 4, 'backward');
    selectPrompt(firstInstruction, secondEnd + 1, 'forward');
    checkBlockTab(indentedPrompt, firstInstruction + 2, secondEnd + 5, 'forward');
    editor.value = originalYAML;
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    var tabBeforeValue = editor.value;
    var tabCursor = tabBeforeValue.indexOf('name:');
    editor.setSelectionRange(tabCursor, tabCursor);
    editor.dispatchEvent(new KeyboardEvent('keydown', {bubbles: true, cancelable: true, key: 'Tab'}));
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    if (editor.value !== tabBeforeValue.slice(0, tabCursor) + '  ' + tabBeforeValue.slice(tabCursor)) fail('pressing Tab in the YAML editor must insert two spaces, got: ' + JSON.stringify(editor.value.slice(tabCursor, tabCursor + 4)));
    if (editor.selectionStart !== tabCursor + 2 || editor.selectionEnd !== tabCursor + 2) fail('pressing Tab must move the caret past the inserted two spaces');
    if (document.activeElement !== editor) fail('pressing Tab must not move focus away from the YAML editor');
    var shiftTabCursor = tabCursor + 2;
    editor.setSelectionRange(shiftTabCursor, shiftTabCursor);
    editor.dispatchEvent(new KeyboardEvent('keydown', {bubbles: true, cancelable: true, key: 'Tab', shiftKey: true}));
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    if (editor.value !== tabBeforeValue) fail('pressing Shift+Tab must remove the two spaces of indentation that Tab inserted, got: ' + JSON.stringify(editor.value.slice(tabCursor, tabCursor + 4)));
    if (document.activeElement !== editor) fail('pressing Shift+Tab must not move focus away from the YAML editor');
    var lineIndentCursor = editor.value.indexOf('    name: "First"') + 4;
    editor.setSelectionRange(lineIndentCursor, lineIndentCursor);
    editor.dispatchEvent(new KeyboardEvent('keydown', {bubbles: true, cancelable: true, key: 'Tab', shiftKey: true}));
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    if (!editor.value.includes('  name: "First"') || editor.value.includes('    name: "First"')) fail('Shift+Tab must remove one level (two spaces) of indentation from the current line');
    if (editor.selectionStart !== lineIndentCursor - 2) fail('Shift+Tab must move the caret back by the removed indentation width');
    editor.value = tabBeforeValue;
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    editor.setSelectionRange(0, 0);
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    await new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); });
    var nestedRail = Array.from(highlight.querySelectorAll('[data-automation-yaml-indent-rail]')).find(function(rail) { return Number(rail.dataset.yamlRailColumn) === 2 && Number(rail.dataset.yamlRailStart) === 34; });
    if (!nestedRail) fail('expected an indentation rail at column 2 for the edge item fields');
    var railStartLine = Number(nestedRail.dataset.yamlRailStart);
    var railLine = highlight.querySelector('[data-automation-yaml-highlight-line][data-yaml-line="' + railStartLine + '"]');
    if (!railLine) fail('could not locate the highlight line for the active rail regression');
    var railLineText = railLine.querySelector('[data-automation-yaml-key], [data-automation-yaml-value]') || railLine;
    var railLineRect = railLineText.getBoundingClientRect();
    var inactiveColor = window.getComputedStyle(nestedRail).backgroundColor;
    var inactiveWidth = window.getComputedStyle(nestedRail).width;
    var lineOffset = editor.value.split('\n').slice(0, railStartLine - 1).join('\n').length + (railStartLine > 1 ? 1 : 0);
    editor.setSelectionRange(lineOffset, lineOffset);
    editor.dispatchEvent(new MouseEvent('mousedown', {bubbles: true, cancelable: true, clientX: railLineRect.left + 1, clientY: railLineRect.top + 2}));
    await new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); });
    var activeColor = window.getComputedStyle(nestedRail).backgroundColor;
    var activeWidth = window.getComputedStyle(nestedRail).width;
    if (activeColor === inactiveColor) fail('mousedown into a YAML group must highlight its vertical indentation rail on press, not release: inactive=' + inactiveColor + ' active=' + activeColor);
    if (activeColor === 'rgb(0, 0, 0)' || activeColor.indexOf('88, 28, 135') >= 0) fail('active YAML rail must not use the primary purple accent color: ' + activeColor);
    if (activeWidth !== inactiveWidth) fail('active YAML rail must only change color, not width/boldness: inactive=' + inactiveWidth + ' active=' + activeWidth);
    var headerLine = highlight.querySelector('[data-automation-yaml-highlight-line][data-yaml-line="' + (railStartLine - 1) + '"]');
    var headerLineText = headerLine && (headerLine.querySelector('[data-automation-yaml-key], [data-automation-yaml-value]') || headerLine);
    if (!headerLineText) fail('could not locate the group header line for the top-level rail regression');
    var headerLineRect = headerLineText.getBoundingClientRect();
    var headerOffset = editor.value.split('\n').slice(0, railStartLine - 2).join('\n').length + (railStartLine > 2 ? 1 : 0);
    editor.setSelectionRange(headerOffset, headerOffset);
    editor.dispatchEvent(new MouseEvent('mousedown', {bubbles: true, cancelable: true, clientX: headerLineRect.left + 1, clientY: headerLineRect.top + 2}));
    await new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); });
    var headerActiveColor = window.getComputedStyle(nestedRail).backgroundColor;
    if (headerActiveColor === inactiveColor) fail('clicking the top-level field for a group must highlight the associated vertical rail');
    editor.setSelectionRange(lineOffset, lineOffset);
    editor.dispatchEvent(new MouseEvent('mousedown', {bubbles: true, cancelable: true, clientX: railLineRect.left + 1, clientY: railLineRect.top + 2}));
    await new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); });
    var beforeTypingColor = window.getComputedStyle(Array.from(highlight.querySelectorAll('[data-automation-yaml-indent-rail]')).find(function(rail) { return Number(rail.dataset.yamlRailColumn) === 2 && Number(rail.dataset.yamlRailStart) === 34; })).backgroundColor;
    if (beforeTypingColor === inactiveColor) fail('rail must be active before typing regression begins');
    var railLineEndOffset = lineOffset + editor.value.split('\n')[railStartLine - 1].length;
    editor.setRangeText('x', railLineEndOffset, railLineEndOffset, 'end');
    editor.setSelectionRange(railLineEndOffset + 1, railLineEndOffset + 1);
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    await new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); });
    var afterTypingRail = Array.from(highlight.querySelectorAll('[data-automation-yaml-indent-rail]')).find(function(rail) { return Number(rail.dataset.yamlRailColumn) === 2 && Number(rail.dataset.yamlRailStart) === 34; });
    if (!afterTypingRail) fail('rail disappeared after typing a character inside the group');
    var afterTypingColor = window.getComputedStyle(afterTypingRail).backgroundColor;
    if (afterTypingColor === inactiveColor) fail('typing inside a highlighted YAML group must not flash the rail back to its inactive color: got=' + afterTypingColor);
    if (afterTypingColor !== beforeTypingColor) fail('typing inside a highlighted YAML group must keep the rail continuously active without flashing: before=' + beforeTypingColor + ' after=' + afterTypingColor);
    editor.value = tabBeforeValue;
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    editor.setSelectionRange(lineOffset, lineOffset);
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    await new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); });
    nestedRail = Array.from(highlight.querySelectorAll('[data-automation-yaml-indent-rail]')).find(function(rail) { return Number(rail.dataset.yamlRailColumn) === 2 && Number(rail.dataset.yamlRailStart) === 34; });
    if (!nestedRail) fail('expected an indentation rail at column 2 for the edge item fields after restoring typed edit');
    document.documentElement.setAttribute('data-theme', 'dark');
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    var darkActiveColor = window.getComputedStyle(nestedRail).backgroundColor;
    document.documentElement.setAttribute('data-theme', 'light');
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    var lightActiveColor = window.getComputedStyle(nestedRail).backgroundColor;
    if (darkActiveColor === lightActiveColor) fail('theme switch must refresh active YAML rails without editor interaction');
    document.documentElement.style.setProperty('--ov-focus', '#123456');
    document.documentElement.style.setProperty('--ov-yaml-indent-rail', '#654321');
    document.documentElement.setAttribute('data-ov-theme-layer', 'custom');
    document.documentElement.setAttribute('data-color-theme', 'test-custom');
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    if (window.getComputedStyle(nestedRail).backgroundColor !== 'rgb(18, 52, 86)') fail('native-to-custom switch did not refresh active rail');
    var inactiveRail = Array.from(highlight.querySelectorAll('[data-automation-yaml-indent-rail]')).find(function(rail) { return rail !== nestedRail; });
    if (!inactiveRail || window.getComputedStyle(inactiveRail).backgroundColor !== 'rgb(101, 67, 33)') fail('native-to-custom switch did not refresh inactive rails');
    for (var nativeMode of ['light', 'dark']) {
      document.documentElement.setAttribute('data-theme', nativeMode);
      document.documentElement.setAttribute('data-ov-theme-layer', 'native');
      document.documentElement.setAttribute('data-color-theme', 'openvibely-' + nativeMode);
      await new Promise(function(resolve) { requestAnimationFrame(resolve); });
      if (window.getComputedStyle(nestedRail).backgroundColor !== (nativeMode === 'dark' ? darkActiveColor : lightActiveColor)) fail('return to native did not restore active rail');
      if (window.getComputedStyle(inactiveRail).backgroundColor !== inactiveColor) fail('return to native did not restore inactive rail');
    }
    document.documentElement.style.removeProperty('--ov-focus');
    document.documentElement.style.removeProperty('--ov-yaml-indent-rail');
    var outsideCursor = editor.value.indexOf('schema_version');
    editor.setSelectionRange(outsideCursor, outsideCursor);
    editor.dispatchEvent(new KeyboardEvent('keyup', {bubbles: true, key: 'ArrowLeft'}));
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    var restoredColor = window.getComputedStyle(nestedRail).backgroundColor;
    if (restoredColor !== inactiveColor) fail('leaving a YAML group must unhighlight its vertical indentation rail: expected=' + inactiveColor + ' got=' + restoredColor);
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    var yamlNameValueClassBeforeDrag = '';
    function yamlValueClassForLineContaining(text) {
      var line = Array.from(highlight.querySelectorAll('[data-automation-yaml-highlight-line]')).find(function(row) { return row.textContent.indexOf(text) >= 0; });
      if (!line) fail('missing YAML highlight line containing ' + text);
      var spans = Array.from(line.querySelectorAll('span')).filter(function(span) { return !span.hasAttribute('data-automation-yaml-key') && !span.hasAttribute('data-automation-yaml-indent-guides') && !span.hasAttribute('data-automation-yaml-indent-guide') && !span.hasAttribute('data-automation-yaml-indent-dot'); });
      if (!spans.length) fail('missing YAML highlighted value span for line containing ' + text + ': ' + line.innerHTML);
      return spans[spans.length - 1].className;
    }
    click('[data-automation-view-graph]', 'Graph view button');
    expectBuilderActive('graph', 'selected builder Graph view');
    if (!isVisible(graph) || isVisible(yaml)) fail('Graph switch did not restore the canvas');

    click('[data-automation-view-yaml]', 'YAML view button before Add node dialog');
    var yamlCommentMarker = '# manual edit that must survive typing in the Add node dialog';
    var yamlBeforeManualEdit = editor.value;
    editor.value = editor.value + '\n' + yamlCommentMarker + '\n';
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    var yamlBeforeTypingNodeName = editor.value;
    if (yamlBeforeTypingNodeName.indexOf(yamlCommentMarker) < 0) fail('manual YAML edit was not applied before opening the Add node dialog');
    if (!editGuard.hasUnsavedAutomationChanges()) fail('manual YAML edit must protect navigation');
    document.getElementById('automation-node-dialog').showModal();
    var nodeNameInput = document.querySelector('[data-automation-node-dialog] [name="node_name"]');
    nodeNameInput.value = 'Fourth';
    nodeNameInput.dispatchEvent(new Event('input', {bubbles: true}));
    nodeNameInput.dispatchEvent(new Event('change', {bubbles: true}));
    if (editor.value !== yamlBeforeTypingNodeName) fail('typing a name in the Add node dialog must not update or reformat the YAML editor before the dialog is saved: ' + editor.value);
    document.querySelector('[data-automation-node-dialog] [name="node_kind"]').value = 'task';
    document.querySelector('[data-automation-node-dialog] form').dispatchEvent(new Event('submit', {bubbles: true, cancelable: true}));
    var addNodeSubmittedYAML = document.querySelector('[data-automation-node-dialog] [data-automation-yaml-submission]').value;
    if (/[:\-]\s*\{"/.test(addNodeSubmittedYAML) || /[:\-]\s*\[/.test(addNodeSubmittedYAML)) fail('Add node dialog submission serialized nested YAML fields as inline JSON: ' + addNodeSubmittedYAML);
    if (!/config:\n\s+prompt:/.test(addNodeSubmittedYAML)) fail('Add node dialog submission did not render node config as block-style YAML: ' + addNodeSubmittedYAML);
    document.getElementById('automation-node-dialog').close();

    editor.value = editor.value.replace('name: "Browser YAML"', 'name: Browser YAML');
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    await new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); });
    yamlNameValueClassBeforeDrag = yamlValueClassForLineContaining('Browser YAML');
    editor.value = yamlBeforeManualEdit;
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    click('[data-automation-view-graph]', 'Graph view for node drag and connection hover');
    expectBuilderActive('graph', 'Graph view for node drag and connection hover');
    if (!isVisible(graph) || isVisible(yaml)) fail('Graph switch with unchanged YAML must stay on the page instead of submitting a preview');
    await new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); });
    var first = document.querySelector('[data-node-key="first"]');
    if (!first) fail('missing first node');
    var originalTransform = first.getAttribute('transform');
    var yamlHighlightLayer = document.querySelector('[data-automation-yaml-highlight]');
    var highlightRebuildCount = 0;
    var highlightObserver = new MutationObserver(function(mutations) { highlightRebuildCount += mutations.length; });
    highlightObserver.observe(yamlHighlightLayer, {childList: true});
    first.dispatchEvent(pointEvent('pointerdown', first, 1));
    for (var dragStep = 1; dragStep <= 12; dragStep++) {
      var stepMove = pointEvent('pointermove', first, 1);
      Object.defineProperties(stepMove, {clientX: {value: stepMove.clientX - dragStep * 3}, clientY: {value: stepMove.clientY + dragStep * 2}});
      first.dispatchEvent(stepMove);
    }
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    if (highlightRebuildCount > 1) fail('dragging a node must throttle YAML highlight rebuilds to at most one per animation frame to avoid visible color flashing, saw ' + highlightRebuildCount + ' rebuilds for 12 pointermove events');
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    first.dispatchEvent(pointEvent('pointerup', first, 1));
    highlightObserver.disconnect();
    if (first.getAttribute('transform') === originalTransform) fail('dragging a canvas node did not move it');
    var curvedEdges = document.querySelectorAll('[data-edge-foreground]');
    if (!curvedEdges.length) fail('expected connections after node drag');
    curvedEdges.forEach(function(path) {
      var hit = document.querySelector('.automation-draft-edge[data-edge-key="' + path.dataset.edgeKey + '"] [data-edge-hit]');
      if (path.tagName.toLowerCase() !== 'path' || !path.getAttribute('d') || !hit || hit.getAttribute('d') !== path.getAttribute('d')) fail('dragged connection must keep its visible path and click target aligned');
    });
    var hoverPath = document.querySelector('[data-edge-hit]');
    var hoverKey = hoverPath.closest('[data-edge-key]').dataset.edgeKey;
    var hoverControls = document.querySelector('[data-edge-controls][data-edge-key="' + hoverKey + '"]');
    var hoverDelete = hoverControls.querySelector('[data-delete-edge]');
    var centeredDelete = hoverDelete.getAttribute('transform');
    function hoverConnectionAt(fraction, offset) {
      var point = hoverPath.getPointAtLength(hoverPath.getTotalLength() * fraction);
      var screen = new DOMPoint(point.x + offset, point.y).matrixTransform(hoverPath.getScreenCTM());
      hoverPath.dispatchEvent(new PointerEvent('pointermove', {bubbles:true, pointerType:'mouse', clientX:screen.x, clientY:screen.y}));
      return screen;
    }
    var hoverScreen = hoverConnectionAt(.35, 3);
    if (getComputedStyle(hoverDelete).opacity !== '1') fail('near-line hover must reveal connection delete without selection');
    var buttonMatrix = hoverDelete.getScreenCTM();
    var pointerInButton = new DOMPoint(hoverScreen.x, hoverScreen.y).matrixTransform(buttonMatrix.inverse());
    if (Math.hypot(pointerInButton.x, pointerInButton.y) >= 11) fail('revealed delete button must already contain the pointer: ' + JSON.stringify({x:pointerInButton.x,y:pointerInButton.y,transform:hoverDelete.getAttribute('transform')}));
    var centerOnPath = new DOMPoint(0,0).matrixTransform(hoverDelete.transform.baseVal.consolidate().matrix);
    var closestDistance = Infinity;
    for (var sample = 0; sample <= hoverPath.getTotalLength(); sample += .25) {
      var pathPoint = hoverPath.getPointAtLength(sample);
      closestDistance = Math.min(closestDistance, Math.hypot(pathPoint.x-centerOnPath.x, pathPoint.y-centerOnPath.y));
    }
    if (closestDistance > .3) fail('delete button must be centered on the connection curve');
    var alongLength = hoverPath.getTotalLength() * .35 + 4;
    var alongPoint = hoverPath.getPointAtLength(alongLength);
    var alongScreen = new DOMPoint(alongPoint.x, alongPoint.y).matrixTransform(hoverPath.getScreenCTM());
    hoverDelete.dispatchEvent(new PointerEvent('pointermove', {bubbles:true, pointerType:'mouse', clientX:alongScreen.x, clientY:alongScreen.y}));
    var centeredPointer = alongScreen.matrixTransform(hoverDelete.getScreenCTM().inverse());
    if (Math.hypot(centeredPointer.x, centeredPointer.y) > .3) fail('moving along the connection should center the button beneath the cursor even over the button');
    var beforeNormal = hoverDelete.transform.baseVal.consolidate().matrix;
    var tangentBefore = hoverPath.getPointAtLength(alongLength-.1), tangentAfter = hoverPath.getPointAtLength(alongLength+.1);
    var dx = tangentAfter.x-tangentBefore.x, dy = tangentAfter.y-tangentBefore.y, tangentLength = Math.hypot(dx,dy);
    var normalScreen = new DOMPoint(alongPoint.x-dy/tangentLength*3,alongPoint.y+dx/tangentLength*3).matrixTransform(hoverPath.getScreenCTM());
    hoverDelete.dispatchEvent(new PointerEvent('pointermove', {bubbles:true, pointerType:'mouse', clientX:normalScreen.x, clientY:normalScreen.y}));
    var afterNormal = hoverDelete.transform.baseVal.consolidate().matrix;
    if (Math.hypot(afterNormal.e-beforeNormal.e,afterNormal.f-beforeNormal.f) > .3) fail('perpendicular movement should leave button on the line');
    var buttonPosition = hoverDelete.getAttribute('transform');
    hoverDelete.dispatchEvent(new PointerEvent('pointermove', {bubbles:true, pointerType:'mouse', buttons:1, clientX:hoverScreen.x, clientY:hoverScreen.y}));
    if (hoverDelete.getAttribute('transform') !== buttonPosition) fail('pressing delete must not move it before click');
    [0, 1].forEach(function(endpoint) {
      hoverConnectionAt(.35, 0);
      var nearPort = hoverPath.getPointAtLength(endpoint ? hoverPath.getTotalLength()-15 : 15);
      var nearScreen = new DOMPoint(nearPort.x, nearPort.y).matrixTransform(hoverPath.getScreenCTM());
      hoverDelete.dispatchEvent(new PointerEvent('pointermove', {bubbles:true, pointerType:'mouse', clientX:nearScreen.x, clientY:nearScreen.y}));
      if (getComputedStyle(hoverDelete).opacity !== '0') fail('delete must disappear before overlapping a connector');
      var port = hoverPath.getPointAtLength(endpoint ? hoverPath.getTotalLength() : 0);
      var portScreen = new DOMPoint(port.x,port.y).matrixTransform(hoverPath.getScreenCTM());
      var target = document.elementFromPoint(portScreen.x,portScreen.y);
      if (!target || !target.closest('[data-connect-port], [data-reconnect-edge]')) fail('connector must remain the pointer target after approaching along an edge');
    });
    document.querySelector('[data-automation-canvas]').dispatchEvent(new PointerEvent('pointerleave'));
    if (getComputedStyle(hoverDelete).opacity !== '0' || hoverDelete.getAttribute('transform') !== centeredDelete) fail('leaving canvas should hide hover delete and restore keyboard position');
    if (editor.value.includes('position: {"x":0,"y":0}')) fail('node drag did not update YAML position: ' + editor.value);
    contains(editor, 'YAML-only configuration', 'node drag discarded YAML-only configuration');
    var yamlNameValueClassAfterDrag = yamlValueClassForLineContaining('Browser YAML');
    if (yamlNameValueClassAfterDrag !== yamlNameValueClassBeforeDrag) fail('dragging a graph node must not change YAML string value color class: before=' + yamlNameValueClassBeforeDrag + ' after=' + yamlNameValueClassAfterDrag);
    submittedYAML(editor);

    connect('second', 'third', 2);
    if (!editGuard.hasUnsavedAutomationChanges()) fail('graph edit must protect navigation');
    if (!edge('second', 'third')) fail('canvas connect did not render the new edge');
    contains(editor, 'from: "second"\n    to: "third"', 'canvas connect did not update YAML');
    submittedYAML(editor);

    var firstSecond = edge('first', 'second');
    if (!firstSecond) fail('missing original edge for reconnection');
    reconnect(firstSecond, 'to', 'third', 3);
    if (edge('first', 'second') || !edge('first', 'third')) fail('canvas reconnect did not replace the rendered edge');
    contains(editor, 'from: "first"\n    to: "third"', 'canvas reconnect did not update YAML');
    submittedYAML(editor);

    var firstThird = edge('first', 'third');
    var firstThirdControls = firstThird && document.querySelector('[data-edge-controls][data-edge-key="' + firstThird.dataset.edgeKey + '"]');
    var firstThirdDelete = firstThirdControls && firstThirdControls.querySelector('[data-delete-edge]');
    if (!firstThirdDelete) fail('missing delete control for reconnected edge');
    firstThirdDelete.dispatchEvent(new MouseEvent('click', {bubbles: true, cancelable: true, button: 0}));
    if (edge('first', 'third')) fail('canvas delete did not remove the reconnected edge');
    if (editor.value.includes('from: "first"\n    to: "third"')) fail('canvas delete did not remove the edge from YAML');
    submittedYAML(editor);

    click('[data-automation-view-yaml]', 'YAML view button after canvas edits');
    editor.value = 'schema_version: [';
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    await waitFor(function() {
      var diagnostic = document.querySelector('[data-automation-yaml-diagnostic]');
      return diagnostic && !diagnostic.classList.contains('hidden') && diagnostic.textContent.includes('line 1') && document.querySelector('[data-automation-yaml-error-line]');
    }, 'malformed YAML diagnostic');
    var diagnostic = document.querySelector('[data-automation-yaml-diagnostic]');
    var errorLine = document.querySelector('[data-automation-yaml-error-line]');
    if (!diagnostic || diagnostic.classList.contains('hidden') || !diagnostic.textContent.includes('line 1')) fail('malformed YAML did not show an inline line-aware diagnostic');
    if (!errorLine || !errorLine.classList.contains('decoration-wavy')) fail('malformed YAML did not underline the invalid source line');
    var errorDecorationColor = window.getComputedStyle(errorLine).textDecorationColor;
    if (!errorDecorationColor || errorDecorationColor === 'transparent' || errorDecorationColor === 'rgba(0, 0, 0, 0)') fail('malformed YAML error underline is transparent');
    var errorColorReference = document.createElement('span');
    errorColorReference.style.color = 'oklch(var(--er))';
    document.body.appendChild(errorColorReference);
    if (errorDecorationColor !== window.getComputedStyle(errorColorReference).color) fail('malformed YAML error underline does not use the theme error color: ' + errorDecorationColor);
    errorColorReference.remove();
    editor.value = originalYAML + '# open Details after canonical YAML preview\n';
    editor.dispatchEvent(new Event('input', {bubbles: true}));
    graphButton.click();
    return;
  })().catch(function(error) { report('fail', String(error && error.stack || error)); });
});
</script>`

	browserResult := make(chan string, 1)
	var yamlParseRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/", "/automations/builder":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodPost {
				if err := r.ParseForm(); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if r.FormValue("automation_yaml") == "" {
					http.Error(w, "Details preview must request the Details initial view", http.StatusBadRequest)
					return
				}
				_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>:root{--bc:20%% 0.02 260;--er:0.68 0.15 26}body{margin:0;padding:20px}*{box-sizing:border-box}.dropdown:not(.dropdown-open) > .dropdown-content{display:none}.flex{display:flex}.flex-col{flex-direction:column}.p-4{padding:16px}.px-0{padding-left:0;padding-right:0}.py-4{padding-top:16px;padding-bottom:16px}svg[data-automation-canvas]{display:block;width:100%%;height:600px}[data-automation-yaml-gutter]{width:max-content;min-width:72px;position:relative}[data-automation-yaml-fold-controls]{position:absolute;top:0;right:0;bottom:0;width:32px}[data-automation-yaml-fold]{position:absolute;right:4px;width:24px;height:24px}[data-automation-yaml-panel]{height:260px;display:flex;flex-direction:column;overflow:hidden}[data-automation-yaml-editor-shell]{display:flex;flex:1 1 0%%;min-height:0;overflow:hidden}[data-automation-yaml-editor-viewport]{position:relative;min-height:0;flex:1 1 0%%;overflow:hidden}[data-automation-yaml-editor-viewport].overflow-y-auto{overflow-y:auto}[data-automation-yaml-editor-viewport].overflow-x-hidden{overflow-x:hidden}[data-automation-yaml-highlight]{position:absolute;left:0;top:0;box-sizing:border-box;min-height:100%%;margin:0;padding-left:12px;font:16px/24px monospace;white-space:pre;overflow:visible}[data-automation-yaml-editor]{position:absolute;inset:0;box-sizing:border-box;width:100%%;height:100%%;margin:0;padding-left:12px;font:16px/24px monospace;white-space:pre;overflow:auto}[data-automation-yaml-highlight-line],[data-automation-yaml-line-number]{display:block;min-height:24px}.relative{position:relative}.absolute{position:absolute}.left-0{left:0}.right-1{right:4px}.inset-y-0{top:0;bottom:0}.whitespace-nowrap{white-space:nowrap}.text-left{text-align:left}.text-right{text-align:right}.px-2{padding-left:8px;padding-right:8px}.py-0{padding-top:0;padding-bottom:0}.pb-0{padding-bottom:0}.pl-2{padding-left:8px}.pr-0{padding-right:0}.pr-7{padding-right:28px}.pr-9{padding-right:36px}.pt-0{padding-top:0}.p-0{padding:0}.w-full{width:100%%}.h-5{height:20px}.w-5{width:20px}.text-xs{font-size:12px;line-height:16px}.font-mono{font-family:monospace}.border-collapse{border-collapse:collapse}.diff-table td{padding-top:1px;padding-bottom:1px;vertical-align:top;line-height:1.5}.diff-line-num{min-width:40px;user-select:none}[data-automation-yaml-line-numbers]{width:100%%;margin:0;font:12px/24px monospace}</style></head><body><div style="position:absolute;visibility:hidden;left:20px;right:20px"><table class="diff-table w-full text-xs font-mono border-collapse"><colgroup><col style="width:40px"/><col style="width:50%%"/><col style="width:40px"/><col style="width:50%%"/></colgroup><tbody><tr><td class="diff-line-num text-right px-2 py-0" data-split-diff-gutter-reference>1</td><td>source</td><td class="diff-line-num text-right px-2 py-0">1</td><td>source</td></tr></tbody></table></div>%s%s</body></html>`, detailsBuilder.String(), runner)
				return
			}
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>:root{--bc:20%% 0.02 260;--er:0.68 0.15 26}body{margin:0;padding:20px}*{box-sizing:border-box}.dropdown:not(.dropdown-open) > .dropdown-content{display:none}.flex{display:flex}.flex-col{flex-direction:column}.p-4{padding:16px}.px-0{padding-left:0;padding-right:0}.py-4{padding-top:16px;padding-bottom:16px}svg[data-automation-canvas]{display:block;width:100%%;height:600px}[data-automation-yaml-gutter]{width:max-content;min-width:72px;position:relative}[data-automation-yaml-fold-controls]{position:absolute;top:0;right:0;bottom:0;width:32px}[data-automation-yaml-fold]{position:absolute;right:4px;width:24px;height:24px}[data-automation-yaml-panel]{height:260px;display:flex;flex-direction:column;overflow:hidden}[data-automation-yaml-editor-shell]{display:flex;flex:1 1 0%%;min-height:0;overflow:hidden}[data-automation-yaml-editor-viewport]{position:relative;min-height:0;flex:1 1 0%%;overflow:hidden}[data-automation-yaml-editor-viewport].overflow-y-auto{overflow-y:auto}[data-automation-yaml-editor-viewport].overflow-x-hidden{overflow-x:hidden}[data-automation-yaml-highlight]{position:absolute;left:0;top:0;box-sizing:border-box;min-height:100%%;margin:0;padding-left:12px;font:16px/24px monospace;white-space:pre;overflow:visible}[data-automation-yaml-editor]{position:absolute;inset:0;box-sizing:border-box;width:100%%;height:100%%;margin:0;padding-left:12px;font:16px/24px monospace;white-space:pre;overflow:auto}[data-automation-yaml-highlight-line],[data-automation-yaml-line-number]{display:block;min-height:24px}.relative{position:relative}.absolute{position:absolute}.left-0{left:0}.right-1{right:4px}.inset-y-0{top:0;bottom:0}.whitespace-nowrap{white-space:nowrap}.text-left{text-align:left}.text-right{text-align:right}.px-2{padding-left:8px;padding-right:8px}.py-0{padding-top:0;padding-bottom:0}.pb-0{padding-bottom:0}.pl-2{padding-left:8px}.pr-0{padding-right:0}.pr-7{padding-right:28px}.pr-9{padding-right:36px}.pt-0{padding-top:0}.p-0{padding:0}.w-full{width:100%%}.h-5{height:20px}.w-5{width:20px}.text-xs{font-size:12px;line-height:16px}.font-mono{font-family:monospace}.border-collapse{border-collapse:collapse}.diff-table td{padding-top:1px;padding-bottom:1px;vertical-align:top;line-height:1.5}.diff-line-num{min-width:40px;user-select:none}[data-automation-yaml-line-numbers]{width:100%%;margin:0;font:12px/24px monospace}</style></head><body><div style="position:absolute;visibility:hidden;left:20px;right:20px"><table class="diff-table w-full text-xs font-mono border-collapse"><colgroup><col style="width:40px"/><col style="width:50%%"/><col style="width:40px"/><col style="width:50%%"/></colgroup><tbody><tr><td class="diff-line-num text-right px-2 py-0" data-split-diff-gutter-reference>1</td><td>source</td><td class="diff-line-num text-right px-2 py-0">1</td><td>source</td></tr></tbody></table></div>%s%s</body></html>`, builder.String(), runner)
		case "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		case "/automations/yaml/parse":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if source := r.FormValue("automation_yaml"); strings.HasPrefix(source, "prompt: |") {
				_ = json.NewEncoder(w).Encode(map[string]any{"valid": false, "message": source})
				return
			}
			if strings.Contains(r.FormValue("automation_yaml"), "preloaded parser failure") {
				_, _ = w.Write([]byte(fmt.Sprintf(`{"valid":false,"message":"Malformed YAML: yaml: line %d: did not find expected node content"}`, yamlParseRequests.Add(1))))
				return
			}
			if strings.Contains(r.FormValue("automation_yaml"), "[") {
				_, _ = w.Write([]byte(`{"valid":false,"message":"Malformed YAML: yaml: line 1: did not find expected node content"}`))
				return
			}
			_, _ = w.Write([]byte(`{"valid":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stderrPath := filepath.Join(t.TempDir(), "automation-yaml-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-software-rasterizer",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--no-first-run",
		"--no-default-browser-check",
		"--window-size=1200,900",

		server.URL,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	defer stopBrowserProcess(cmd)

	select {
	case outcome := <-browserResult:
		if outcome != "pass:" {
			stderr, _ := os.ReadFile(stderrPath)
			t.Fatalf("Automation YAML browser regression failed: %s\n%s", outcome, strings.TrimSpace(string(stderr)))
		}
	case <-time.After(20 * time.Second):
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("timed out waiting for Automation YAML browser regression\n%s", strings.TrimSpace(string(stderr)))
	}
}
