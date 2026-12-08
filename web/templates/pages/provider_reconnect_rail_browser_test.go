package pages

import (
	"bytes"
	"encoding/json"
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
			json.NewEncoder(w).Encode(map[string]any{"session_id": "setup", "connection_id": "oauth-account", "authorization_url": "https://example.test/sign-in", "opened": r.FormValue("provider_connection_id") == "gemini"})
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
				if r.URL.Path == "/providers/"+p.ID+"/settings" {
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
		b.evaluate(`window.modelUpdates=0;document.addEventListener('openvibely:provider-models-updated',()=>window.modelUpdates++);window.beforePage=document.getElementById('main-content');window.beforeURL=location.href;window.draft=document.querySelector('#chat-form textarea');window.draft.value='Keep this draft';window.openCount=0;window.open=()=>{window.openCount++;return {opener:null,location:{href:''},close(){}}};'setup'`)
		for _, p := range providers {
			if p.ID == "gemini" {
				b.evaluate(`document.documentElement.dataset.openvibelyRuntime='desktop';window.opensBefore=window.openCount;'desktop'`)
			} else {
				b.evaluate(`document.documentElement.removeAttribute('data-openvibely-runtime');'browser'`)
			}
			b.evaluate(`document.querySelector('[data-key="` + p.ID + `"]').click();document.querySelector('#rail-account-popup [data-action="reconnect"]').click();'reconnect'`)
			b.waitFor("inline editor "+p.ID, `String(!!document.querySelector('#provider-edit-`+p.ID+`[open]') && document.querySelector('#provider-edit-`+p.ID+` [data-provider-status]')?.textContent==='Connected. Save to apply.')`, "true")
			b.waitFor("page preserved during sign in "+p.ID, `String(document.getElementById('main-content')===window.beforePage && location.href===window.beforeURL && window.draft.isConnected && window.draft.value==='Keep this draft')`, "true")
			if p.ID == "openai" {
				b.evaluate(`document.getElementById('provider-edit-openai').close();'cancel'`)
				b.waitFor("cancel removes mounted editor", `String(!document.querySelector('[data-provider-modal-host]'))`, "true")
				b.waitFor("cancel does not refresh models", `String(window.modelUpdates)`, "0")
				b.evaluate(`document.querySelector('[data-key="openai"]').click();document.querySelector('#rail-account-popup [data-action="reconnect"]').click();'reopen'`)
				b.waitFor("reopened editor connected", `String(document.querySelector('#provider-edit-openai [data-provider-status]')?.textContent==='Connected. Save to apply.')`, "true")
			}
			if p.ID == "gemini" {
				b.waitFor("desktop uses server browser opener", `String(window.openCount===window.opensBefore)`, "true")
			}
			b.click(`#provider-edit-` + p.ID + ` [data-provider-save]`)
			if p.ID == "openai" {
				b.waitFor("save failure displayed", `document.querySelector('#provider-edit-openai [data-provider-error]').textContent`, "Temporary save failure")
				b.waitFor("failed save does not refresh models", `String(window.modelUpdates)`, "0")
				b.click(`#provider-edit-openai [data-provider-save]`)
			}
			b.waitFor("new provider models available "+p.ID, `String(!!document.querySelector('#chat-form li[data-value="new-`+p.ID+`"]'))`, "true")
			b.waitFor("selection preserved "+p.ID, `document.querySelector('#chat-form .chat-model-select').dataset.currentValue`, "base")
			b.waitFor("save closes editor "+p.ID, `String(!document.querySelector('[data-provider-modal-host]') && document.querySelector('[data-key="`+p.ID+`"]').dataset.needsReauth==='false')`, "true")
			b.waitFor("page preserved after save "+p.ID, `String(document.getElementById('main-content')===window.beforePage && location.href===window.beforeURL && window.draft.isConnected && window.draft.value==='Keep this draft')`, "true")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(saved) != 4 {
			t.Errorf("saved %d providers, want 4", len(saved))
		}
		if cancelled == 0 {
			t.Error("closing editor did not cancel staged sign-in")
		}
	})
}

func TestBrowserFunctional_RailReconnectRefreshesProviderCards(t *testing.T) {
	for _, outcome := range []string{"success", "network-failure", "navigation", "menu-refresh", "menu-reconnect", "menu-signout"} {
		t.Run(outcome, func(t *testing.T) { testRailReconnectProviderCards(t, outcome) })
	}
}

func testRailReconnectProviderCards(t *testing.T, outcome string) {
	chrome := chatNavigationChromePath(t)
	var mu sync.Mutex
	saved := false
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
			}
			if r.Header.Get("HX-Request") == "true" {
				if r.URL.Query().Get("project_id") != "project" {
					t.Error("card refresh lost project scope")
				}
				if err := ProvidersContent([]models.ProviderConnection{p}).Render(r.Context(), w); err != nil {
					t.Error(err)
				}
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
			json.NewEncoder(w).Encode(map[string]any{"session_id": "setup", "connection_id": "account", "authorization_url": "https://example.test/sign-in"})
		case "/models/oauth/setup/status":
			json.NewEncoder(w).Encode(map[string]any{"connected": true})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/providers?project_id=project", "rail-provider-cards", func(b *composerFocusCDP) {
		b.waitFor("account ready", `String(!!document.querySelector('.rail-account'))`, "true")
		b.waitFor("old error visible", `String(document.querySelector('[data-provider-card="openai"]').textContent.includes('Sign-in expired'))`, "true")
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
			b.waitFor("page preserved", `String(location.href===window.beforeURL && document.getElementById('main-content')===window.beforeMain)`, "true")
			b.waitFor("no editor opened", `String(!window.editorOpened && !document.querySelector('.provider-settings-modal[open]'))`, "true")
			return
		}

		b.evaluate(`window.beforeURL=location.href;window.beforeMain=document.getElementById('main-content');window.open=()=>({opener:null,location:{href:''},close(){}});document.querySelector('[data-key="openai"]').click();document.querySelector('#rail-account-popup [data-action="reconnect"]').click();'reconnect'`)
		b.waitFor("connected", `document.querySelector('#provider-edit-openai [data-provider-status]').textContent`, "Connected. Save to apply.")
		b.evaluate(`window.originalAjax=window.htmx.ajax;window.htmx.ajax=(...args)=>new Promise((resolve,reject)=>{window.finishCardRefresh=()=>resolve(window.originalAjax(...args));window.failCardRefresh=reject});window.unhandledRefreshError=false;window.addEventListener('unhandledrejection',()=>window.unhandledRefreshError=true);'hold card refresh'`)
		b.click(`#provider-edit-openai [data-provider-save]`)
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
