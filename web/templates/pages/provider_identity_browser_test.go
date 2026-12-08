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
				json.NewEncoder(w).Encode(map[string]any{"accounts": []any{map[string]string{"key": "ov", "provider": "openvibely", "provider_connection_id": "ov", "identity_provider_connection_id": "ov"}, map[string]string{"key": "work", "provider": "openvibely", "provider_connection_id": "work", "identity_provider_connection_id": "work"}}})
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
	})
}
