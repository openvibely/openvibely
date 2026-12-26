package pages

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_AgentSearchReplacesQuery(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	agents := []models.Agent{{ID: "a", Name: "Backend"}, {ID: "b", Name: "Frontend"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/agents" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Query().Get("card_page") == "1" {
			w.Header().Set("X-OpenVibely-Card-Page-Has-More", "false")
			items := agents
			switch r.URL.Query().Get("search") {
			case "Backend":
				items = agents[:1]
			case "Frontend":
				items = agents[1:]
			case "É":
				items = nil
			}
			_ = AgentsContentPage(items, nil, false).Render(r.Context(), w)
			return
		}
		_ = AgentsPage(nil, "default", agents, nil, false).Render(r.Context(), w)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/agents", "agent-replace-query", func(b *composerFocusCDP) {
		b.waitFor("directory ready", `String(document.readyState==="complete" && !!document.querySelector('[data-search-card][data-agent-id="b"]')?.offsetHeight)`, "true")
		b.evaluate(`window.queryAgent = value => {
			const input = document.querySelector('[data-card-search]');
			input.value=value;
			input.dispatchEvent(new Event('input',{bubbles:true}));
		};
		window.firstAgent=document.querySelector('[data-search-card][data-agent-id="a"]');
		queryAgent('Backend'); 'searched'`)
		b.waitFor("first search refreshed", `String(!firstAgent.isConnected && location.search.includes('search=Backend'))`, "true")
		if got := b.evaluate(`(() => {
			const other = document.querySelector('[data-search-card][data-agent-id="b"]');
			if (!other || other.offsetHeight) return 'missing or exposed unrelated card';
			queryAgent('Frontend');
			return other.offsetHeight && !document.querySelector('[data-search-card][data-agent-id="a"]').offsetHeight ? 'switched' : 'still waiting';
		})()`); got != "switched" {
			t.Fatal(got)
		}
		b.evaluate(`queryAgent('É');'searched'`)
		b.waitFor("non-ASCII server response replaces local cards", `String(!document.querySelector('[data-search-card]'))`, "true")
	})
}
