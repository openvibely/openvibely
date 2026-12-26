package pages

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_AutomationSearchClearsQuery(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	automations := []models.AutomationCard{
		{Automation: models.Automation{ID: "a", ProjectID: "default", Name: "Build"}},
		{Automation: models.Automation{ID: "b", ProjectID: "default", Name: "Review"}},
	}
	var grew atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/automations" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Query().Get("card_page") == "1" {
			w.Header().Set("X-OpenVibely-Card-Page-Has-More", "false")
			items := automations
			switch r.URL.Query().Get("search") {
			case "Build":
				items = automations[:1]
			case "Deploy":
				items = []models.AutomationCard{{Automation: models.Automation{ID: "c", ProjectID: "default", Name: "Deploy"}}}
			case "":
				if grew.Load() {
					w.Header().Set("X-OpenVibely-Card-Page-Has-More", "true")
					_ = AutomationsContentPage(items, "default", true).Render(r.Context(), w)
					return
				}
			case "É":
				items = nil
			}
			_ = AutomationsContentPage(items, "default", false).Render(r.Context(), w)
			return
		}
		_ = AutomationsPage(nil, "default", automations, false).Render(r.Context(), w)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/automations", "automation-clear-query", func(b *composerFocusCDP) {
		b.waitFor("directory ready", `String(document.readyState==="complete" && !!document.querySelector('[data-search-card][data-card-select-id="b"]')?.offsetHeight)`, "true")
		b.evaluate(`window.queryAutomation = value => {
			const input = document.querySelector('[data-card-search]');
			input.value=value;
			input.dispatchEvent(new Event('input',{bubbles:true}));
		};
		window.firstAutomation=document.querySelector('[data-search-card][data-card-select-id="a"]');
		queryAutomation('Build'); 'searched'`)
		b.waitFor("first search refreshed", `String(!firstAutomation.isConnected && location.search.includes('search=Build'))`, "true")
		if got := b.evaluate(`(() => {
			const other = document.querySelector('[data-search-card][data-card-select-id="b"]');
			if (!other || other.offsetHeight) return 'missing or exposed unrelated card';
			queryAutomation('');
			return other.offsetHeight && document.querySelector('[data-search-card][data-card-select-id="a"]').offsetHeight ? 'restored' : 'still waiting';
		})()`); got != "restored" {
			t.Fatal(got)
		}
		b.evaluate(`queryAutomation('É');'searched'`)
		b.waitFor("non-ASCII server response replaces local cards", `String(!document.querySelector('[data-search-card]'))`, "true")
		// The next refresh is no longer complete. Only the filtered request
		// can find the new automation beyond the first page.
		grew.Store(true)
		b.evaluate(`queryAutomation('Deploy');'searched'`)
		b.waitFor("server search finds a later page after growth", `String(!!document.querySelector('[data-search-card][data-card-select-id="c"]')?.offsetHeight)`, "true")
	})
}
