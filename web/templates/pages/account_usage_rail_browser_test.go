package pages

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/themes"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_AccountUsageRail(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var mu sync.Mutex
	var requests []string
	var failed, denied, renamed, needsReauth, noData bool
	var failedProjection string
	stamp := "2026-11-16T10:00:00Z"
	initialLoading := true
	resetGate := make(chan struct{})
	var releaseReset sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/analytics/usage":
			mu.Lock()
			fail, deny := failed, denied
			projectionFailure := failedProjection
			personalKey := "personal"
			if renamed {
				personalKey = "personal-renamed"
			}
			mu.Unlock()
			if projectionFailure != "" && r.URL.Query().Get("projection") == projectionFailure {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if deny {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if fail && r.URL.Query().Get("projection") != "accounts" && r.URL.Query().Get("projection") != "snapshots" {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if r.URL.Query().Get("projection") == "accounts" {
				json.NewEncoder(w).Encode(map[string]any{"accounts": []map[string]string{{"key": "anthropic", "provider": "anthropic", "identity": "Work"}, {"key": "work", "provider": "openai", "identity": "Work"}, {"key": personalKey, "stable_key": "personal-stable", "provider": "openai", "identity": "Personal"}}})
				return
			}
			if r.URL.Query().Get("projection") == "snapshots" {
				mu.Lock()
				loading := initialLoading
				reauth, empty, updatedAt := needsReauth, noData, stamp
				mu.Unlock()
				snapshots := map[string]any{}
				for _, key := range []string{"personal", "work", "anthropic"} {
					limits := []map[string]any{{"limit_key": "seven_day", "label": "Weekly limit", "window_minutes": 10080, "used_percent": 85}}
					if key != "personal" {
						limits = append(limits, map[string]any{"limit_key": "five_hour", "label": "5-hour limit", "window_minutes": 300, "used_percent": 0})
					}
					snapshot := map[string]any{"needs_reauth": reauth, "updated_at": updatedAt, "refreshing": loading, "resets": map[string]any{"available_count": 1, "credits": []map[string]any{{"id": "grant", "title": "Provider grant", "status": "available", "usable": true}}}}
					if !loading && !empty {
						snapshot["account_limits"] = []map[string]any{{"limits": limits, "updated_at": "2026-11-16T10:00:00Z"}}
					}
					if fail {
						snapshot["error"] = "Usage unavailable"
						// A malformed provider grant list must not break the remaining popup.
						snapshot["resets"] = map[string]any{"credits": map[string]any{}}
					}
					if key == "personal" {
						snapshots[personalKey] = snapshot
					} else {
						snapshots[key] = snapshot
					}
				}
				json.NewEncoder(w).Encode(map[string]any{"snapshots": snapshots})
				return
			}
			key := r.URL.Query().Get("account_key")
			limits := []map[string]any{{"limit_key": "seven_day", "label": "Weekly limit", "window_minutes": 10080, "used_percent": 85}}
			if key != "personal" {
				limits = append(limits, map[string]any{"limit_key": "five_hour", "label": "5-hour limit", "window_minutes": 300, "used_percent": 0})
			}
			json.NewEncoder(w).Encode(map[string]any{"account_limits": []map[string]any{{"provider": "openai", "limits": limits, "updated_at": "2026-11-16T10:00:00Z"}}})
		case "/api/analytics/usage/resets":
			json.NewEncoder(w).Encode(map[string]any{"available_count": 1, "credits": []map[string]any{{"id": "grant", "title": "Provider grant", "status": "available", "remaining_uses": 1, "usable": true, "clears": []string{"seven_day"}}}})
		case "/api/analytics/usage/resets/consume":
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			requests = append(requests, body["idempotency_key"])
			count := len(requests)
			mu.Unlock()
			if count == 1 {
				<-resetGate
				json.NewEncoder(w).Encode(map[string]any{"outcome": "in_progress", "retry_same_request": true})
			} else {
				json.NewEncoder(w).Encode(map[string]any{"outcome": "reset", "retry_same_request": false})
			}
		case "/":
			w.Header().Set("Content-Type", "text/html")
			var rendered bytes.Buffer
			if err := Chat([]models.Project{{ID: "project", Name: "Project"}}, "project", nil, nil, nil, nil, nil, false, false, 50).Render(r.Context(), &rendered); err != nil {
				t.Error(err)
			}
			w.Write([]byte(strings.Replace(rendered.String(), "  // Independent of project navigation;", "  window.openVibelyLive.accountUsage = handlers => { window.testUsageHandlers = handlers; return {close(){}} };\n  // Independent of project navigation;", 1)))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	defer releaseReset.Do(func() { close(resetGate) })
	runComposerFocusCDP(t, chrome, server.URL, "account-rail", func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 1000, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("initial inventory fetched", `String(window.openVibelyAccountRail?.accounts.length===3&&!openVibelyAccountRail.loading)`, "true")
		b.waitFor("no meters before first result", `String(document.querySelectorAll('.rail-account').length)`, "0")
		mu.Lock()
		initialLoading = false
		mu.Unlock()
		b.evaluate(`window.testUsageHandlers.listeners.account_usage_updated(); 'usage available'`)
		b.waitFor("meters appear when delayed usage arrives", `String(document.querySelectorAll('#rail-accounts .rail-account').length)`, "3")

		// Finish the initial load before waiting for the reload's load event.
		b.waitFor("initial document loaded", "document.readyState", "complete")

		// Start a fresh document with the same missing API as the macOS 12 webview.
		b.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `Object.defineProperty(AbortSignal, "timeout", { value: undefined, configurable: true })`}, nil)
		b.reload()
		b.waitFor("OpenAI meter on startup without AbortSignal.timeout", `String(typeof AbortSignal.timeout==='undefined' && !!document.querySelector('#rail-accounts .rail-account[data-key="personal"] svg'))`, "true")
		b.evaluate(`openVibelyDisplay.set('meters','logos'); 'ring style'`)
		b.waitFor("standard footer spacing", `String(Math.round(document.querySelector('#sidebar-user-menu-trigger').getBoundingClientRect().top-document.querySelector('.rail-account:last-child').getBoundingClientRect().bottom))`, "2")
		b.click(`[data-key="personal"]`)
		b.waitFor("provider reset", `String(document.querySelector('#rail-account-popup button[data-action="reset-grant"]')!==null)`, "true")
		b.waitFor("meter popup receives pointer input", `(()=>{const panel=document.getElementById('rail-account-popup'), refresh=panel.querySelector('[data-action="refresh"]'), r=refresh.getBoundingClientRect();return String(panel.parentElement===document.body && refresh.contains(document.elementFromPoint(r.left+r.width/2,r.top+r.height/2)))})()`, "true")
		b.waitFor("click leaves popup controls unfocused", `String(!document.getElementById('rail-account-popup').contains(document.activeElement))`, "true")
		b.waitFor("weekly-only popup", `String(document.getElementById('rail-account-popup').querySelectorAll('[role="meter"]').length)`, "1")
		// HTTP LAN origins do not expose randomUUID, but getRandomValues remains available.
		b.evaluate(`Object.defineProperty(crypto, 'randomUUID', {value: undefined, configurable: true}); 'HTTP crypto capabilities'`)
		b.evaluate(`document.querySelector('[data-action="reset-grant"]').click(); 'reset'`)
		b.waitFor("reset in flight", `String(openVibelyAccountRail.busy)`, "true")
		b.clickMenuBackdrop(`[data-key="work"]`)
		b.evaluate(`document.querySelector('[data-key="work"]').click(); 'open another account'`)
		b.waitFor("click opens another account", `String(openVibelyAccountRail.selected==='work'&&document.getElementById('rail-account-popup').matches(':popover-open'))`, "true")
		b.waitFor("other account disabled during reset", `String(document.querySelector('[data-action="refresh"]').disabled)`, "true")
		releaseReset.Do(func() { close(resetGate) })
		b.waitFor("other account enabled after reset", `String(!openVibelyAccountRail.busy&&!document.querySelector('[data-action="refresh"]').disabled&&!document.querySelector('[data-action="reset-grant"]').disabled)`, "true")
		mu.Lock()
		renamed = true
		mu.Unlock()
		b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageUpdated')); 'model changed'`)
		b.waitFor("renamed account", `String(!!document.querySelector('[data-key="personal-renamed"]'))`, "true")
		b.waitFor("one shared attempts map", `String(openVibelyAccountRail.attempts===window.openVibelyResetAttempts)`, "true")
		b.clickMenuBackdrop(`[data-key="personal-renamed"]`)
		b.evaluate(`document.querySelector('[data-key="personal-renamed"]').click(); 'return to reset account'`)
		b.waitFor("retry retained", `String(openVibelyAccountRail.attempts.size===1)`, "true")
		b.waitFor("reset enabled", `String(!document.querySelector('[data-action="reset-grant"]').disabled)`, "true")
		b.evaluate(`document.querySelector('[data-action="reset-grant"]').click(); 'retry'`)
		b.waitFor("reset success", `String(document.getElementById('rail-account-popup').textContent.includes('Usage reset.'))`, "true")
		mu.Lock()
		if len(requests) != 2 || requests[0] == "" || requests[0] != requests[1] {
			t.Errorf("retry did not preserve idempotency key: %v", requests)
		}
		mu.Unlock()
		b.waitFor("definite result clears attempt", `String(window.openVibelyResetAttempts.size)`, "0")
		mu.Lock()
		renamed = false
		mu.Unlock()
		b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageUpdated'));'restore fixture'`)
		b.waitFor("restored inventory", `String(!!document.querySelector('[data-key="personal"]'))`, "true")
		b.evaluate(`document.querySelector('[data-key="personal"]').click();'reopen'`)

		b.evaluate(`window.usageNotifications=0;document.body.addEventListener('accountUsageUpdated',()=>window.usageNotifications++);window.testUsageHandlers.listeners.account_usage_updated();'global notification'`)
		b.waitFor("global usage notification", `String(window.usageNotifications)`, "1")

		// Even failure before the request is sent must release the busy state.
		b.waitFor("successful reset finished", `String(!openVibelyAccountRail.busy)`, "true")
		b.evaluate(`window.savedGetRandomValues=crypto.getRandomValues; crypto.getRandomValues=()=>{throw new Error('random source unavailable')}; document.querySelector('[data-action="reset-grant"]').click(); 'generation failure'`)
		b.waitFor("generation failure releases controls", `String(!openVibelyAccountRail.busy&&!document.querySelector('[data-action="reset-grant"]').disabled&&!document.querySelector('[data-action="refresh"]').disabled)`, "true")
		b.evaluate(`crypto.getRandomValues=window.savedGetRandomValues; delete window.savedGetRandomValues; 'restored'`)
		mu.Lock()
		if len(requests) != 2 {
			t.Errorf("generation failure unexpectedly sent a reset request: %v", requests)
		}
		mu.Unlock()
		b.clickMenuBackdrop(`#rail-more`)
		b.waitFor("click off dismisses only the meter popup", `String(document.getElementById('rail-account-popup').hidden && document.getElementById('rail-overflow').hidden)`, "true")
		b.click(`#rail-more`)
		b.waitFor("pointer opening leaves menu items unfocused", `String(!document.getElementById('rail-overflow').contains(document.activeElement))`, "true")
		b.waitFor("overflow link receives pointer input", `(()=>{const panel=document.getElementById('rail-overflow'), link=panel.querySelector('a'), r=link.getBoundingClientRect();return String(panel.parentNode===document.body && link.contains(document.elementFromPoint(r.left+r.width/2,r.top+r.height/2)))})()`, "true")
		b.waitFor("overflow destinations", `[...document.querySelectorAll('#rail-overflow .sidebar-text')].map(n=>n.textContent.trim()).join(',')`, "Analytics,Reflection,Pulse,Archive & Trash")
		b.evaluate(`history.pushState(null, '', '/analytics'); syncSidebarActiveNavigation(); 'selected Analytics'`)
		b.waitFor("current overflow destination is highlighted", `(()=>{
			const current = document.querySelector('#rail-overflow [data-nav-base="/analytics"][aria-current="page"]');
			const other = document.querySelector('#rail-overflow [data-nav-base="/history"]');
			return String(!!current && getComputedStyle(current).backgroundColor !== getComputedStyle(other).backgroundColor);
		})()`, "true")
		b.waitFor("exclusive popup", `String(!document.getElementById('rail-account-popup').matches(':popover-open'))`, "true")
		b.clickMenuBackdrop(`[data-key="personal"]`)
		b.waitFor("outside dismiss", `String(document.getElementById('rail-overflow').hidden && document.getElementById('rail-account-popup').hidden)`, "true")
		b.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true})); document.querySelector('[data-key="personal"]').dispatchEvent(new PointerEvent('pointerover',{bubbles:true,pointerType:'mouse'})); 'hover'`)
		b.waitFor("hover does not open popup", `String(!document.getElementById('rail-account-popup').matches(':popover-open'))`, "true")
		b.evaluate(`document.querySelector('[data-key="personal"]').focus(); 'ready'`)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": " ", "code": "Space", "windowsVirtualKeyCode": 32}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": " ", "code": "Space", "windowsVirtualKeyCode": 32}, nil)
		b.waitFor("keyboard opening focuses Refresh", `String(document.activeElement.dataset.action==='refresh')`, "true")
		b.waitFor("keyboard opens popup", `String(document.getElementById('rail-account-popup').matches(':popover-open'))`, "true")
		b.evaluate(`document.getElementById('rail-account-popup').dispatchEvent(new PointerEvent('pointerleave')); 'leave'`)
		b.waitFor("click popup stays open", `String(document.getElementById('rail-account-popup').matches(':popover-open'))`, "true")
		b.evaluate(`document.querySelector('[data-key="personal"]').click(); 'toggle'`)
		b.waitFor("second click closes popup", `String(!document.getElementById('rail-account-popup').matches(':popover-open'))`, "true")
		// Provider failure marks usage stale without replacing the provider identity.
		b.evaluate(`window.meterLogos = new Map([...document.querySelectorAll('.rail-account')].map(b=>[b.dataset.key,b.querySelector('svg g').innerHTML])); 'logos recorded'`)
		mu.Lock()
		failed = true
		mu.Unlock()
		b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageChanged')); 'failed refresh'`)
		b.waitFor("failed meters", `String([...document.querySelectorAll('.rail-account')].every(b=>b.getAttribute('aria-label').includes('stale')&&b.querySelector('svg g').innerHTML===window.meterLogos.get(b.dataset.key)))`, "true")
		b.evaluate(`document.querySelector('[data-key="personal"]').click(); 'error popup'`)
		b.waitFor("failure retains marked stale bars", `String(document.getElementById('rail-account-popup').querySelectorAll('[role="meter"]').length)`, "1")
		b.waitFor("malformed grants retain refresh control", `String(document.querySelector('#rail-account-popup [data-action="refresh"]')!==null)`, "true")
		b.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true})); 'escape'`)
		b.waitFor("Escape restores account focus", `String(document.activeElement.dataset.key==='personal'&&!document.getElementById('rail-account-popup').matches(':popover-open'))`, "true")

		// Reconnect is an overlay shared by every meter style. It must preserve
		// logo geometry and never present cached usage as current.
		mu.Lock()
		failed = false
		mu.Unlock()
		for _, style := range []string{"logos", "circle-dots", "circle-dots-number", "fill", "bars"} {
			b.evaluate(`openVibelyDisplay.set('meters','` + style + `'); document.body.dispatchEvent(new CustomEvent('accountUsageUpdated')); 'style'`)
			b.waitFor("healthy meter "+style, `String(!openVibelyAccountRail.loading && document.querySelector('[data-key="personal"]').dataset.needsReauth==='false')`, "true")
			b.evaluate(`window.beforeReconnectTransform=document.querySelector('[data-key="personal"] svg g').getAttribute('transform'); 'saved geometry'`)
			mu.Lock()
			needsReauth = true
			mu.Unlock()
			b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageUpdated')); 'revoked'`)
			b.waitFor("reauth data arrived", `String(document.querySelector('[data-key="personal"]').dataset.needsReauth)`, "true")
			b.waitFor("reconnect logo only "+style, `(()=>{const b=document.querySelector('[data-key="personal"]'),s=b.querySelector('svg');return String(b.dataset.needsReauth==='true' && s.children.length===1 && s.firstChild.tagName==='g' && s.firstChild.getAttribute('transform')===window.beforeReconnectTransform && getComputedStyle(b.querySelector('.rail-account-reauth-dot')).width==='7px' && b.getAttribute('aria-label').includes('Reconnect required'))})()`, "true")
			b.evaluate(`document.querySelector('[data-key="personal"]').click(); 'reconnect popup'`)
			b.waitFor("keyboard reconnect action "+style, `String(document.activeElement.dataset.action==='reconnect')`, "true")
			b.waitFor("reconnect details "+style, `String(document.querySelector('#rail-account-popup a[href="/providers?project_id=project"]')!==null && document.querySelectorAll('#rail-account-popup [role="meter"]').length===0 && document.querySelector('#rail-account-popup').textContent.includes('Sign in again to continue.') && !document.querySelector('#rail-account-popup .rail-usage-limit, #rail-account-popup .rail-usage-footer, #rail-account-popup [data-action=refresh]'))`, "true")
			b.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true})); 'close'`)
			mu.Lock()
			needsReauth = false
			failed = true
			mu.Unlock()
			b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageUpdated')); 'reconnected but usage failed'`)
			b.waitFor("no premature usage graphics "+style, `String(!openVibelyAccountRail.loading && document.querySelector('[data-key="personal"]').dataset.needsReauth==='false' && document.querySelector('[data-key="personal"] svg').children.length===1)`, "true")
			b.evaluate(`document.querySelector('[data-key="personal"]').click(); 'failed update popup'`)
			b.waitFor("failed recovery offers retry "+style, `String(document.querySelector('#rail-account-popup [data-action="retry"]')!==null && !document.querySelector('#rail-account-popup .rail-usage-limit'))`, "true")
			mu.Lock()
			failed = false
			mu.Unlock()
			b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageUpdated')); 'waiting on fresh result'`)
			b.waitFor("compact loading state "+style, `String(document.querySelector('#rail-account-popup [role="status"]')?.textContent==='Updating usage…' && !!document.querySelector('#rail-account-popup .loading-spinner') && !document.querySelector('#rail-account-popup .rail-usage-limit, #rail-account-popup .rail-usage-footer, #rail-account-popup [data-action="reconnect"]'))`, "true")
			for _, projection := range []string{"accounts", "snapshots"} {
				mu.Lock()
				initialLoading = true
				mu.Unlock()
				b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageUpdated')); 'usage refresh in progress'`)
				b.waitFor("refreshing snapshot "+style+projection, `String(!openVibelyAccountRail.loading && openVibelyAccountRail.accounts.every(a=>a.refreshing))`, "true")
				mu.Lock()
				failedProjection = projection
				mu.Unlock()
				b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageUpdated')); 'network failure'`)
				b.waitFor("network failure exposes retry "+style+projection, `String(!openVibelyAccountRail.loading && !!document.querySelector('#rail-account-popup [data-action="retry"]') && !document.querySelector('#rail-account-popup .loading-spinner') && !!document.querySelector('[data-key="personal"]') && !document.querySelector('#rail-account-popup .rail-usage-limit'))`, "true")
				mu.Lock()
				failedProjection = ""
				initialLoading = false
				stamp = time.Now().UTC().Format(time.RFC3339Nano)
				mu.Unlock()
				b.evaluate(`document.querySelector('#rail-account-popup [data-action="retry"]').click(); 'retry usage'`)
				b.waitFor("retry restores usage "+style+projection, `String(!!document.querySelector('#rail-account-popup [role="meter"]') && !document.querySelector('#rail-account-popup .loading-spinner'))`, "true")
				b.waitFor("recovery focuses refresh instead of reset "+style+projection, `String(!!document.querySelector('#rail-account-popup [data-action="reset-grant"]') && document.activeElement.dataset.action==='refresh')`, "true")
				// Restore recovery state for the next failure scenario.
				mu.Lock()
				needsReauth = true
				mu.Unlock()
				b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageUpdated')); 'reauth again'`)
				b.waitFor("reconnect restored "+style+projection, `String(!openVibelyAccountRail.loading && !!document.querySelector('#rail-account-popup [data-action="reconnect"]'))`, "true")
				mu.Lock()
				needsReauth = false
				mu.Unlock()
			}
			b.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true})); 'close loading'`)
			mu.Lock()
			stamp = time.Now().UTC().Format(time.RFC3339Nano)
			mu.Unlock()
			b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageUpdated')); 'fresh result'`)
			b.waitFor("fresh usage restores graphics "+style, `String(!openVibelyAccountRail.loading && document.querySelector('[data-key="personal"] svg').children.length>1)`, "true")
			b.waitFor("fresh result does not reopen popup "+style, `String(document.getElementById('rail-account-popup').hidden)`, "true")
			b.evaluate(`document.querySelector('[data-key="personal"]').click(); 'fresh popup'`)
			b.waitFor("fresh usage restored in popup "+style, `String(!!document.querySelector('#rail-account-popup [role="meter"]') && !document.querySelector('#rail-account-popup .loading-spinner'))`, "true")
			b.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true})); 'close fresh popup'`)
		}
		mu.Lock()
		needsReauth = true
		noData = true
		mu.Unlock()
		b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageUpdated')); 'no cached usage'`)
		b.waitFor("reconnect visible without cached data", `String(document.querySelectorAll('#rail-accounts [data-needs-reauth="true"]').length===3 && openVibelyAccountRail.accounts.every(a=>a.data===null))`, "true")
		// The same compact state must hide cached balances and limits for every
		// provider, while preserving the account-specific reconnect destination.
		for _, provider := range []string{"openai", "anthropic", "gemini", "openvibely"} {
			b.evaluate(`(()=>{const a=openVibelyAccountRail.accounts.find(a=>a.key==='personal');a.provider='` + provider + `';a.provider_connection_id='connection';a.data={plan_type:'Test plan',limits:[{label:'Cached limit',used_percent:100}],managed_credit:{included_micro_usd:123,purchased_micro_usd:456}};document.querySelector('[data-key="personal"]').click();return 'open'})()`)
			b.waitFor("compact reconnect for "+provider, `String(document.querySelector('#rail-account-popup [data-action="reconnect"]').textContent==='Reconnect' && document.querySelector('#rail-account-popup [data-action="reconnect"]').getAttribute('href')==='/providers?project_id=project&guest_sign_in=connection' && !document.querySelector('#rail-account-popup .rail-usage-limit, #rail-account-popup .rail-usage-footer') && !document.querySelector('#rail-account-popup').textContent.includes('credit'))`, "true")
			b.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true})); 'close provider'`)
		}
		mu.Lock()
		denied = true
		mu.Unlock()
		b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageChanged')); 'denied refresh'`)
		b.waitFor("permissions hide accounts", `String(document.querySelectorAll('.rail-account').length)`, "0")

	})
}

func TestBrowserComponent_AccountUsageMeterThemes(t *testing.T) {
	server := displayFixture(t, layout.AccountUsageRail(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/analytics/usage" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("projection") == "accounts" {
			w.Write([]byte(`{"accounts":[{"key":"anthropic","provider":"anthropic","identity":"Work"},{"key":"work","provider":"openai","identity":"Work"},{"key":"personal","provider":"openai","identity":"Personal"}]}`))
			return
		}
		snapshots := map[string]any{}
		for _, key := range []string{"work", "personal", "anthropic"} {
			limits := []map[string]any{{"limit_key": "seven_day", "window_minutes": 10080, "used_percent": 85}}
			if key != "personal" {
				limits = append(limits, map[string]any{"limit_key": "five_hour", "window_minutes": 300, "used_percent": 0})
			}
			snapshots[key] = map[string]any{"account_limits": []map[string]any{{"limits": limits}}}
		}
		json.NewEncoder(w).Encode(map[string]any{"snapshots": snapshots})
	}))
	defer server.Close()
	runFragmentCDP(t, chatNavigationChromePath(t), server.URL, "meter-themes", func(b *composerFocusCDP) {
		b.evaluate(`openVibelyDisplay.set('meters','logos');'rings'`)
		b.waitFor("sorted account rings", `JSON.stringify([...document.querySelectorAll('.rail-account')].map(b=>[b.dataset.key,b.querySelectorAll('circle').length]))`, `[["anthropic",2],["personal",1],["work",2]]`)
		b.waitFor("weekly ring shows 15 percent remaining", `(()=>{const svg=document.querySelector('[data-key="personal"] svg');return String(Math.round(100*svg.querySelector('path[stroke]').getTotalLength()/svg.querySelector('circle').getTotalLength()))})()`, "15")
		// Exercise real theme application and every surface/layout combination. The
		// popup must use the shared menu surface and both ring colors must resolve.
		for _, theme := range themes.Catalog() {
			encoded, _ := json.Marshal(theme.ID)
			b.evaluate(`openVibelyThemes.apply(` + string(encoded) + `); 'theme'`)
			b.waitFor("theme-aware meters "+theme.ID, `(()=>{
    const ring=document.querySelector('.rail-account circle'), popup=document.getElementById('rail-account-popup');
    const probe=document.createElement('div');probe.className='ov-menu';document.body.append(probe);
    for(const surface of ['default','layered'])for(const layout of ['floating','unified']){
     document.documentElement.dataset.surfaceStyle=surface;document.documentElement.dataset.layout=layout;
     if(getComputedStyle(popup).backgroundColor!==getComputedStyle(probe).backgroundColor){probe.remove();return 'surface mismatch'}
     const stroke=getComputedStyle(ring).stroke;
     if(!stroke||stroke==='none'||stroke.includes('NaN')){probe.remove();return 'unresolved stroke'}
     if(getComputedStyle(ring).strokeWidth!=='1.67px'){probe.remove();return 'stroke weight'}
    }
    probe.remove();return 'ok';
   })()`, "ok")
		}
		b.evaluate(`openVibelyDisplay.set('meters','bars');'bars'`)
		for _, theme := range themes.Catalog() {
			b.evaluate(`openVibelyThemes.apply('` + theme.ID + `'); 'theme'`)
			// SVG paint uses separate fill opacity for WebKit compatibility.
			// Composite both properties, as the browser does when drawing the meter.
			b.waitFor("theme remaining allowance prominence: "+theme.ID, `(()=>{
                const light=document.documentElement.dataset.theme==='light';
                const svg=document.querySelector('.rail-account svg');
                const canvas=document.createElement('canvas'),ctx=canvas.getContext('2d',{willReadFrequently:true});
                function brightness(token){
                    const rect=document.createElementNS(svg.namespaceURI,'rect');
                    rect.setAttribute('fill','var('+token+')');
                    svg.append(rect);
                    const style=getComputedStyle(rect),color=style.fill,opacity=Number(style.fillOpacity);
                    rect.remove();
                    ctx.globalAlpha=1;
                    ctx.fillStyle=light?'white':'black';
                    ctx.fillRect(0,0,1,1);
                    ctx.globalAlpha=opacity;
                    ctx.fillStyle=color;
                    ctx.fillRect(0,0,1,1);
                    const p=ctx.getImageData(0,0,1,1).data;
                    return p[0]+p[1]+p[2];
                }
                const left=brightness('--ov-usage-remaining'),used=brightness('--ov-usage-used');
                return String(light?left<used:left>used);
            })()`, "true")
		}
	})
}
