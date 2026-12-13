package pages

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_ProviderIdentityBadges(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var mu sync.Mutex
	identity := ""
	failed := false
	stableKey := "account-a"
	savedIdentity := ""
	providers := []models.ProviderConnection{
		{ID: "ov", Name: "OV", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth},
		{ID: "work", Name: "Work", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth, AccountIdentity: "work@example.com"},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/providers":
			mu.Lock()
			defer mu.Unlock()
			providers[0].AccountIdentity = savedIdentity
			w.Header().Set("Content-Type", "text/html")
			if r.Header.Get("HX-Request") == "true" {
				ProvidersContent(providers).Render(r.Context(), w)
			} else {
				ProvidersPage(nil, "", providers).Render(r.Context(), w)
			}
		case "/api/analytics/usage":
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("projection") == "accounts" {
				json.NewEncoder(w).Encode(map[string]any{"accounts": []any{map[string]string{"key": "ov", "stable_key": stableKey, "account_identity": savedIdentity, "provider": "openvibely", "provider_connection_id": "ov", "identity_provider_connection_id": "ov"}, map[string]string{"key": "work", "provider": "openvibely", "provider_connection_id": "work", "identity_provider_connection_id": "work"}}})
			} else {
				if failed {
					w.WriteHeader(503)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"snapshots": map[string]any{"ov": map[string]any{"account_limits": []any{map[string]any{"account_identity": identity}}}}})
			}
		default:
			w.WriteHeader(204)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/providers", "provider-identities", func(b *composerFocusCDP) {
		b.waitFor("inventory", `String(window.openVibelyAccountRail?.accounts.length===2 && !window.openVibelyAccountRail.loading)`, "true")
		b.evaluate(`window.originalCard=document.querySelector('[data-provider-card="ov"]');window.callback=document.createElement('input');window.callback.value='unfinished callback';window.originalCard.append(window.callback);window.callback.focus();'ready'`)
		refresh := func() { b.evaluate(`document.body.dispatchEvent(new CustomEvent('accountUsageChanged'));'refresh'`) }
		badge := `String(document.querySelector('[data-provider-card="ov"] [data-provider-account-identity]')?.textContent || "")`
		mu.Lock()
		identity = "personal@example.com"
		mu.Unlock()
		refresh()
		b.waitFor("late usage identity", badge, "personal@example.com")
		b.waitFor("same provider remains separate", `document.querySelector('[data-provider-card="work"] [data-provider-account-identity]').textContent`, "work@example.com")
		b.waitFor("callback untouched", `String(document.activeElement===window.callback && window.callback.value==='unfinished callback' && window.originalCard.isConnected)`, "true")
		mu.Lock()
		failed = true
		mu.Unlock()
		refresh()
		b.waitFor("failure loaded", `String(!window.openVibelyAccountRail.loading && !!window.openVibelyAccountRail.accounts[0].error)`, "true")
		b.waitFor("identity retained", badge, "personal@example.com")
		mu.Lock()
		failed = false
		identity = "changed@example.com"
		mu.Unlock()
		refresh()
		b.waitFor("replacement identity", badge, "changed@example.com")
		b.evaluate(`htmx.ajax('GET','/providers',{target:'#providers-container',select:'#providers-container',swap:'outerHTML'});'replace'`)
		b.waitFor("replacement cards", `String(!window.originalCard.isConnected)`, "true")
		b.waitFor("cached identity restored", badge, "changed@example.com")
		mu.Lock()
		stableKey = "account-b"
		savedIdentity = "bob@example.com"
		failed = true
		mu.Unlock()
		refresh()
		b.waitFor("new account fallback", badge, "bob@example.com")
		b.waitFor("new account fetch failed", `String(!window.openVibelyAccountRail.loading && !!window.openVibelyAccountRail.accounts[0].error)`, "true")
		b.evaluate(`window.previousCards=document.getElementById('providers-container');htmx.ajax('GET','/providers',{target:'#providers-container',select:'#providers-container',swap:'outerHTML'});'replace'`)
		b.waitFor("new cards", `String(!window.previousCards.isConnected)`, "true")
		b.waitFor("saved identity not overwritten", badge, "bob@example.com")
		// Two people can share an organization/account key.
		mu.Lock()
		savedIdentity = "teammate@example.com"
		mu.Unlock()
		refresh()
		b.waitFor("same organization different person", badge, "teammate@example.com")
		mu.Lock()
		stableKey = "account-c"
		savedIdentity = ""
		mu.Unlock()
		refresh()
		b.waitFor("unknown replacement hides old badge", badge, "")
		mu.Lock()
		failed = false
		identity = "carol@example.com"
		mu.Unlock()
		refresh()
		b.waitFor("replacement usage identity", badge, "carol@example.com")
	})
}
