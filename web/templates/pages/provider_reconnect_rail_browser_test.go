package pages

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_RailReconnectPreservesPage(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var mu sync.Mutex
	saved := map[string]bool{}
	var cancelled int
	failSave := true
	baseModels := []models.LLMConfig{{ID: "base", Name: "Original model", Provider: models.ProviderOpenAI, Model: "gpt-5.5", DiscoveryVisible: true}}
	providers := []models.ProviderConnection{
		{ID: "openai", Name: "OpenAI", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth},
		{ID: "anthropic", Name: "Anthropic", Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodOAuth},
		{ID: "gemini", Name: "Gemini", Provider: models.ProviderGemini, AuthMethod: models.AuthMethodOAuth},
		{ID: "openvibely", Name: "OpenVibely", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			var page bytes.Buffer
			if err := Chat([]models.Project{{ID: "project", Name: "Project"}}, "project", baseModels, nil, nil, nil, nil, false, false, 50, "base").Render(r.Context(), &page); err != nil {
				t.Error(err)
			}
			w.Write(page.Bytes())
		case "/conversation/model-options":
			w.Header().Set("Content-Type", "text/html")
			mu.Lock()
			available := append([]models.LLMConfig(nil), baseModels...)
			for _, p := range providers {
				if saved[p.ID] {
					available = append(available, models.LLMConfig{ID: "new-" + p.ID, Name: p.Name + " model", Provider: p.Provider, Model: "new-model", DiscoveryVisible: true})
				}
			}
			mu.Unlock()
			if err := components.ComposerModelOptions(available, "base").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		case "/conversation/model-settings":
			json.NewEncoder(w).Encode(map[string]any{"agent_id": "base", "reasoning_effort": "medium", "service_tier": ""})
		case "/api/analytics/usage":
			mu.Lock()
			defer mu.Unlock()
			if r.URL.Query().Get("projection") == "accounts" {
				accounts := []map[string]string{}
				for _, p := range providers {
					accounts = append(accounts, map[string]string{"key": p.ID, "provider": p.ID, "identity": p.Name, "provider_connection_id": p.ID})
				}
				json.NewEncoder(w).Encode(map[string]any{"accounts": accounts})
				return
			}
			snapshots := map[string]any{}
			for _, p := range providers {
				stamp := "2026-12-08T10:00:00Z"
				if saved[p.ID] {
					stamp = "2026-12-08T11:00:00Z"
				}
				snapshots[p.ID] = map[string]any{"needs_reauth": !saved[p.ID], "updated_at": stamp, "account_limits": []any{map[string]any{"limits": []any{map[string]any{"label": "Weekly limit", "used_percent": 20, "window_minutes": 10080}}, "plan_type": "Test plan"}}}
			}
			json.NewEncoder(w).Encode(map[string]any{"snapshots": snapshots})
		case "/models/oauth/setup":
			if r.URL.Query().Get("project_id") != "project" {
				t.Error("OAuth request lost project scope")
			}
			if r.Method == "DELETE" {
				mu.Lock()
				cancelled++
				mu.Unlock()
				json.NewEncoder(w).Encode(map[string]any{})
				return
			}
			r.ParseForm()
			json.NewEncoder(w).Encode(map[string]any{"session_id": "setup", "connection_id": "oauth-account", "authorization_url": "https://example.test/sign-in", "opened": r.FormValue("provider_connection_id") == "gemini", "manual_callback": r.FormValue("provider_connection_id") == "openai"})
		case "/models/oauth/setup/status":
			json.NewEncoder(w).Encode(map[string]any{"connected": true})
		default:
			for _, p := range providers {
				if r.URL.Path == "/providers/"+p.ID+"/reconnect" {
					if r.URL.Query().Get("project_id") != "project" {
						t.Error("modal request lost project scope")
					}
					w.Header().Set("Content-Type", "text/html")
					if err := ProviderReconnectContent(p, "project", p.ID == "gemini").Render(r.Context(), w); err != nil {
						t.Error(err)
					}
					return
				}
				if r.URL.Path == "/providers/"+p.ID+"/oauth" {
					if r.URL.Query().Get("project_id") != "project" {
						t.Error("settings request lost project scope")
					}
					if r.Method == "POST" {
						r.ParseForm()
						if r.FormValue("oauth_setup_session") != "setup" {
							t.Error("save lost staged OAuth session")
						}
						mu.Lock()
						if failSave {
							failSave = false
							mu.Unlock()
							w.WriteHeader(http.StatusServiceUnavailable)
							json.NewEncoder(w).Encode(map[string]any{"error": "Temporary save failure"})
							return
						}
						saved[p.ID] = true
						mu.Unlock()
						json.NewEncoder(w).Encode(map[string]any{"saved": true})
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"name": p.Name, "auth_method": "oauth", "oauth_connection_id": "existing", "connected": false, "models": []any{}})
					return
				}
			}
			if r.URL.Path == "/providers" {
				t.Error("reconnect navigated to Providers")
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "rail-inline-reconnect", func(b *composerFocusCDP) {
		b.waitFor("accounts ready", `String(document.querySelectorAll('.rail-account').length===4)`, "true")
		b.evaluate(`window.modelUpdates=0;document.addEventListener('openvibely:provider-models-updated',()=>window.modelUpdates++);window.beforePage=document.getElementById('main-content');window.beforeURL=location.href;window.draft=document.querySelector('#chat-form ov-editor');window.draft.value='Keep this draft';window.openCount=0;window.open=()=>{window.openCount++;return {opener:null,location:{href:''},close(){}}};'setup'`)
		b.evaluate(`window.realFetch=window.fetch;window.allowConnect=false;window.fetch=(path,options)=>String(path).includes('/models/oauth/setup/status')&&!window.allowConnect?Promise.resolve({ok:true,json:async()=>({connected:false})}):window.realFetch(path,options);window.showToast=(message)=>window.lastError=message;'hold completion'`)
		for _, p := range providers {
			b.evaluate(`window.allowConnect=false;'hold sign-in'`)
			if p.ID == "gemini" {
				b.evaluate(`document.documentElement.dataset.openvibelyRuntime='desktop';window.opensBefore=window.openCount;'desktop'`)
			} else {
				b.evaluate(`document.documentElement.removeAttribute('data-openvibely-runtime');'browser'`)
			}
			b.evaluate(`document.querySelector('[data-key="` + p.ID + `"]').click();document.querySelector('#rail-account-popup [data-action="reconnect"]').click();'reconnect'`)
			if p.ID == "openai" {
				b.waitFor("manual row", `String(!!document.querySelector('#rail-account-popup [data-reconnect-callback]'))`, "true")
				b.evaluate(`document.querySelector('#rail-account-popup input').value='http://localhost/callback?code=keep&state=keep';document.querySelector('[data-key="openai"]').click();document.querySelector('[data-key="openai"]').click();'reopen'`)
				b.waitFor("callback preserved", `document.querySelector('#rail-account-popup input').value`, "http://localhost/callback?code=keep&state=keep")
				b.evaluate(`document.querySelector('#rail-account-popup [aria-label="Cancel sign-in"]').click();'cancel'`)
				b.waitFor("cancel clears session", `String(!window.ovDirectReconnect.get('openai'))`, "true")
				b.waitFor("cancel no model update", `String(window.modelUpdates)`, "0")
				b.evaluate(`window.allowConnect=true;document.querySelector('#rail-account-popup [data-action="reconnect"]').click();'retry'`)
				b.waitFor("save error", `String(window.lastError || "")`, "Temporary save failure")
				b.waitFor("failure clears session", `String(!window.ovDirectReconnect.get('openai'))`, "true")
				b.waitFor("failure no model update", `String(window.modelUpdates)`, "0")
				b.evaluate(`document.querySelector('#rail-account-popup [data-action="reconnect"]').click();'retry save'`)
			}
			if p.ID != "openai" {
				b.waitFor("automatic sign-in closes popover before completion", `String(document.getElementById('rail-account-popup').hidden && !!window.ovDirectReconnect.get('`+p.ID+`'))`, "true")
				b.evaluate(`window.allowConnect=true;'finish browser sign-in'`)
			}
			b.waitFor("new provider models "+p.ID, `String(!!document.querySelector('#chat-form li[data-value="new-`+p.ID+`"]'))`, "true")
			b.waitFor("popover closes on completion", `String(document.getElementById('rail-account-popup').hidden)`, "true")
			b.waitFor("no editor", `String(!document.querySelector('dialog[open]'))`, "true")
			b.waitFor("selection preserved", `document.querySelector('#chat-form .chat-model-select').dataset.currentValue`, "base")
			b.waitFor("page preserved", `String(document.getElementById('main-content')===window.beforePage && location.href===window.beforeURL && window.draft.isConnected && window.draft.value==='Keep this draft')`, "true")
			if p.ID == "gemini" {
				b.waitFor("desktop opener", `String(window.openCount===window.opensBefore)`, "true")
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if len(saved) != 4 {
			t.Errorf("saved %d providers, want 4", len(saved))
		}
		if cancelled == 0 {
			t.Error("cancel did not clean up staged sign-in")
		}
	})
}

func TestBrowserFunctional_RailReconnectRefreshesProviderCards(t *testing.T) {
	var cards fixtureMarkup
	for _, outcome := range []string{"success", "network-failure", "navigation", "menu-refresh", "menu-reconnect", "menu-signout", "manual-rail", "manual-card", "manual-join-cancel", "manual-join-success", "manual-card-refresh", "manual-card-refresh-cancel"} {
		t.Run(outcome, func(t *testing.T) { testRailReconnectProviderCards(t, outcome, &cards) })
	}
}

func testRailReconnectProviderCards(t *testing.T, outcome string, cards *fixtureMarkup) {
	chrome := chatNavigationChromePath(t)
	var mu sync.Mutex
	saved := false
	manual := strings.HasPrefix(outcome, "manual-")
	completed := !manual
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/providers":
			w.Header().Set("Content-Type", "text/html")
			p := models.ProviderConnection{ID: "openai", Name: "OpenAI", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, LastError: "Sign-in expired"}
			if outcome == "menu-signout" {
				p.PresetSlug = "openvibely"
				p.ConfigID = "model"
			}
			if saved {
				p.LastError = ""
				p.CatalogSource = "live"
				p.Name = "Reconnected account"
				p.NeedsReauth = outcome == "menu-signout"
			}
			if r.Header.Get("HX-Request") == "true" {
				if r.URL.Query().Get("project_id") != "project" {
					t.Error("card refresh lost project scope")
				}
				// Card markup varies only with saved state and the sign-out preset.
				cards.serve(t, w, fmt.Sprintf("saved=%t/signout=%t", saved, outcome == "menu-signout"), r.Context(), ProvidersContent([]models.ProviderConnection{p}))
			} else if err := ProvidersPage([]models.Project{{ID: "project", Name: "Project"}}, "project", []models.ProviderConnection{p}).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		case "/api/analytics/usage":
			if r.URL.Query().Get("projection") == "accounts" {
				json.NewEncoder(w).Encode(map[string]any{"accounts": []any{map[string]string{"key": "openai", "provider": "openai", "identity": "OpenAI", "provider_connection_id": "openai"}}})
			} else {
				json.NewEncoder(w).Encode(map[string]any{"snapshots": map[string]any{"openai": map[string]any{"needs_reauth": !saved, "updated_at": "2026-12-08T10:00:00Z", "account_limits": []any{map[string]any{"plan_type": "Test plan"}}}}})
			}
		case "/providers/openai/refresh", "/providers/openai/oauth", "/models/model/oauth/disconnect":
			if r.Method != http.MethodPost || r.Header.Get("Accept") != "application/json" {
				t.Error("card action must use JSON POST")
			}
			if r.URL.Path == "/providers/openai/oauth" {
				r.ParseForm()
				if r.FormValue("oauth_setup_session") != "setup" || r.FormValue("oauth_connection_id") != "account" {
					t.Error("reconnect lost staged account")
				}
			}
			saved = true
			json.NewEncoder(w).Encode(map[string]any{"saved": true})
		case "/providers/openai/settings":
			if r.Method == http.MethodPost {
				saved = true
				json.NewEncoder(w).Encode(map[string]any{"saved": true})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"name": "OpenAI", "auth_method": "oauth", "oauth_connection_id": "existing", "connected": false, "models": []any{}})
		case "/models/oauth/setup":
			json.NewEncoder(w).Encode(map[string]any{"session_id": "setup", "connection_id": "account", "authorization_url": "https://example.test/sign-in", "manual_callback": manual})
		case "/models/oauth/manual-complete":
			var body struct {
				URL string `json:"callback_url"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if !strings.Contains(body.URL, "code=valid") {
				w.WriteHeader(400)
				json.NewEncoder(w).Encode(map[string]string{"error": "Invalid callback URL"})
				return
			}
			completed = true
			json.NewEncoder(w).Encode(map[string]bool{"connected": true})
		case "/models/oauth/setup/status":
			json.NewEncoder(w).Encode(map[string]any{"connected": completed})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/providers?project_id=project", "rail-provider-cards", func(b *composerFocusCDP) {
		b.waitFor("account ready", `String(!!document.querySelector('.rail-account'))`, "true")
		b.waitFor("old error visible", `String(document.querySelector('[data-provider-card="openai"]').textContent.includes('Sign-in expired'))`, "true")
		if manual {
			b.evaluate(`window.beforeURL=location.href;window.open=()=>({opener:null,location:{href:''},closed:false,close(){this.closed=true}});'setup'`)
			if strings.HasPrefix(outcome, "manual-card") {
				b.evaluate(`document.querySelector('[data-provider-card="openai"] button[onclick*="ovProviderReconnect"]').click();'start'`)
			} else {
				b.evaluate(`document.querySelector('[data-key="openai"]').click();document.querySelector('#rail-account-popup [data-action="reconnect"]').click();'start'`)
			}
			b.waitFor("callback row", `String(!!document.querySelector('[data-reconnect-callback]'))`, "true")
			if strings.HasPrefix(outcome, "manual-card-refresh") {
				b.evaluate(`window.pendingCallback=document.querySelector('[data-reconnect-callback]');window.pendingCallback.querySelector('input').value='http://localhost/callback?code=unfinished';window.originalCards=document.getElementById('providers-container');document.querySelector('form[action="/providers/openai/refresh"]').requestSubmit();'refresh cards'`)
				b.waitFor("cards replaced", `String(document.getElementById('providers-container')!==window.originalCards)`, "true")
				b.waitFor("callback restored", `String(document.querySelector('[data-provider-card="openai"] [data-reconnect-callback]')===window.pendingCallback && window.pendingCallback.isConnected && window.pendingCallback.querySelector('input').value==='http://localhost/callback?code=unfinished')`, "true")
				b.waitFor("replacement reconnect busy", `String(document.querySelector('[data-provider-card="openai"] button[onclick*="ovProviderReconnect"]').disabled)`, "true")
				if outcome == "manual-card-refresh-cancel" {
					b.evaluate(`window.pendingCallback.querySelector('[aria-label="Cancel sign-in"]').click();'cancel restored sign-in'`)
					b.waitFor("restored sign-in cancelled", `String(!window.ovDirectReconnect.get('openai') && !document.querySelector('[data-reconnect-callback]') && !document.querySelector('[data-provider-card="openai"] button[onclick*="ovProviderReconnect"]').disabled)`, "true")
					return
				}
				b.evaluate(`window.cardsBeforeSave=document.getElementById('providers-container');'track save refresh'`)
			}
			if outcome == "manual-rail" {
				b.evaluate(`window.callbackInput=document.querySelector('[data-reconnect-callback] input');window.callbackInput.value='http://localhost/callback?code=typing&state=state';window.callbackInput.focus();window.callbackInput.setSelectionRange(7,16);window.callbackBlurred=false;window.callbackInput.addEventListener('blur',()=>window.callbackBlurred=true);document.dispatchEvent(new CustomEvent('openvibely:reconnect-progress'));'redraw while typing'`)
				b.waitFor("callback focus survives redraw", `String(document.activeElement===window.callbackInput && !window.callbackBlurred && window.callbackInput.selectionStart===7 && window.callbackInput.selectionEnd===16 && window.callbackInput.value==='http://localhost/callback?code=typing&state=state')`, "true")
				b.evaluate(`window.usageRequests=0;const originalFetch=window.fetch;window.fetch=(...args)=>{if(String(args[0]).includes('/api/analytics/usage'))window.usageRequests++;return originalFetch(...args)};document.body.dispatchEvent(new CustomEvent('accountUsageUpdated'));'refresh usage'`)
				b.waitFor("usage refreshed", `String(window.usageRequests>=2)`, "true")
				b.waitFor("usage update preserves callback focus", `String(document.activeElement===window.callbackInput && !window.callbackBlurred && window.callbackInput.selectionStart===7 && window.callbackInput.selectionEnd===16)`, "true")
			}
			if strings.HasPrefix(outcome, "manual-join-") {
				b.evaluate(`document.querySelector('[data-key="openai"]').click();window.cardReconnect=document.querySelector('[data-provider-card="openai"] button[onclick*="ovProviderReconnect"]');window.cardReconnect.click();'join existing sign-in'`)
				b.waitFor("joined card disabled", `String(window.cardReconnect.disabled)`, "true")
				if outcome == "manual-join-cancel" {
					b.evaluate(`document.querySelector('[data-reconnect-callback] [aria-label="Cancel sign-in"]').click();'cancel'`)
					b.waitFor("shared attempt cleared", `String(!window.ovDirectReconnect.get('openai'))`, "true")
					b.waitFor("joined card enabled again", `String(!window.cardReconnect.disabled)`, "true")
					b.evaluate(`window.cardReconnect.click();'reconnect again'`)
					b.waitFor("fresh attempt started", `String(!!window.ovDirectReconnect.get('openai')?.row)`, "true")
					b.evaluate(`document.querySelector('[data-reconnect-callback] [aria-label="Cancel sign-in"]').click();'cleanup'`)
					return
				}
			}
			b.evaluate(`window.callbackRow=document.querySelector('[data-reconnect-callback]');window.callbackRow.querySelector('input').value='http://localhost/callback?code=bad';window.callbackRow.requestSubmit();'invalid'`)
			b.waitFor("callback error", `window.callbackRow.querySelector('p').textContent`, "Invalid callback URL")
			b.waitFor("retry enabled", `String(!window.callbackRow.querySelector('[type=submit]').disabled)`, "true")
			b.evaluate(`window.callbackRow.querySelector('input').value='http://localhost/callback?code=valid&state=state';window.callbackRow.requestSubmit();'finish'`)
			if outcome == "manual-join-success" {
				b.waitFor("joined control released after save", `String(!window.cardReconnect.disabled)`, "true")
			}
			b.waitFor("updated card", `document.querySelector('[data-provider-card="openai"]').dataset.providerName`, "Reconnected account")
			if outcome == "manual-card-refresh" {
				b.waitFor("save refreshes replacement cards", `String(document.getElementById('providers-container')!==window.cardsBeforeSave)`, "true")
			}
			b.waitFor("callback removed", `String(!document.querySelector('[data-reconnect-callback]'))`, "true")
			b.waitFor("no navigation or modal", `String(location.href===window.beforeURL && !document.querySelector('dialog[open]'))`, "true")
			if outcome == "manual-rail" {
				b.waitFor("popover closed", `String(document.getElementById('rail-account-popup').hidden)`, "true")
			}
			return
		}
		if strings.HasPrefix(outcome, "menu-") {
			b.evaluate(`window.beforeURL=location.href;window.beforeMain=document.getElementById('main-content');window.open=()=>({opener:null,location:{href:''},close(){}});window.editorOpened=false;document.addEventListener('focusin',()=>{if(document.querySelector('.provider-settings-modal[open]'))window.editorOpened=true});'setup'`)
			if outcome == "menu-reconnect" {
				b.evaluate(`document.querySelector('[data-provider-card="openai"] button[onclick*="ovProviderReconnect"]').click();'reconnect'`)
			} else {
				action := "/providers/openai/refresh"
				if outcome == "menu-signout" {
					action = "/models/model/oauth/disconnect"
				}
				b.evaluate(`document.querySelector('form[action="` + action + `"]').requestSubmit();'action'`)
			}
			b.waitFor("updated card", `document.querySelector('[data-provider-card="openai"]').dataset.providerName`, "Reconnected account")
			if outcome == "menu-signout" {
				b.waitFor("signed-out card", `String(document.querySelector('[data-provider-card="openai"]').textContent.includes('Reconnect required') && !document.querySelector('[data-provider-card="openai"] .badge-success'))`, "true")
				b.waitFor("signout removed reconnect retained", `String(!document.querySelector('form[action="/models/model/oauth/disconnect"]') && !!document.querySelector('[data-provider-card="openai"] button[onclick*="ovProviderReconnect"]'))`, "true")
			}
			b.waitFor("page preserved", `String(location.href===window.beforeURL && document.getElementById('main-content')===window.beforeMain)`, "true")
			b.waitFor("no editor opened", `String(!window.editorOpened && !document.querySelector('.provider-settings-modal[open]'))`, "true")
			return
		}

		b.evaluate(`window.beforeURL=location.href;window.beforeMain=document.getElementById('main-content');window.open=()=>({opener:null,location:{href:''},close(){}});window.originalAjax=window.htmx.ajax;window.htmx.ajax=(...args)=>new Promise((resolve,reject)=>{window.finishCardRefresh=()=>resolve(window.originalAjax(...args));window.failCardRefresh=reject});window.unhandledRefreshError=false;window.addEventListener('unhandledrejection',()=>window.unhandledRefreshError=true);document.querySelector('[data-key="openai"]').click();document.querySelector('#rail-account-popup [data-action="reconnect"]').click();'reconnect'`)
		b.waitFor("refresh started", `typeof window.finishCardRefresh`, "function")
		b.waitFor("modal closes before cards finish", `String(!document.querySelector('dialog[open]'))`, "true")
		if outcome == "network-failure" {
			b.evaluate(`window.failCardRefresh(new Error('Network disconnected'));'fail refresh'`)
			b.waitFor("failed refresh leaves modal closed", `String(!document.querySelector('dialog[open]') && !window.unhandledRefreshError)`, "true")
			b.waitFor("old cards retained", `document.querySelector('[data-provider-card="openai"]').dataset.providerName`, "OpenAI")
			return
		}
		if outcome == "navigation" {
			b.evaluate(`document.getElementById('main-content').innerHTML='<p id="next-page">Another page</p>';window.finishCardRefresh();'navigate'`)
			b.waitFor("late refresh preserves new page", `document.getElementById('main-content').textContent`, "Another page")
			return
		}
		b.evaluate(`window.finishCardRefresh();'finish refresh'`)
		b.waitFor("updated card", `document.querySelector('[data-provider-card="openai"]').dataset.providerName`, "Reconnected account")
		b.waitFor("old error cleared", `String(!document.querySelector('[data-provider-card="openai"]').textContent.includes('Sign-in expired') && document.querySelector('[data-provider-card="openai"]').textContent.includes('Connected'))`, "true")
		b.waitFor("same page", `String(location.href===window.beforeURL && document.getElementById('main-content')===window.beforeMain)`, "true")
		b.waitFor("dialog closed", `String(!document.querySelector('dialog[open]'))`, "true")
	})
}
