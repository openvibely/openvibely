package pages

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_ThemeNavigationHighlightsMatchTaskList(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projects := []models.Project{{ID: "p1", Name: "Alpha"}, {ID: "p2", Name: "Beta"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ctx := layout.WithUIPreferences(r.Context(), layout.UIPreferences{PinnedProjectIDs: []string{"p1", "p2"}})
		if err := layout.Base("Theme navigation", projects, "p1").Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "theme-navigation", func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("theme runtime", `String(!!window.openVibelyThemes && !!document.querySelector('[data-project-tab="p2"]'))`, "true")
		b.evaluate(`document.getElementById('task-list-groups').innerHTML='<a id="selected-row" class="task-list-row" aria-current="page">Selected task</a><a id="hover-row" class="task-list-row">Other task</a>'; document.querySelector('#sidebar .menu a[data-nav-base]').id='nav-highlight-fixture'; 'ready'`)
		hover := func(selector string) {
			t.Helper()
			var point struct{ X, Y float64 }
			if err := json.Unmarshal([]byte(b.evaluate(fmt.Sprintf(`JSON.stringify((()=>{const r=document.querySelector(%q).getBoundingClientRect();return {X:r.left+r.width/2,Y:r.top+r.height/2}})())`, selector))), &point); err != nil {
				t.Fatal(err)
			}
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point.X, "y": point.Y}, nil)
		}
		// Sampling onto a transparent canvas catches translucent colors that compare
		// equal in CSS but render differently over the tab bar and task-list surfaces.
		assertOpaque := func(selector string) {
			t.Helper()
			b.waitFor(selector+" highlight is opaque", fmt.Sprintf(`(()=>{const c=document.createElement('canvas').getContext('2d');c.fillStyle=getComputedStyle(document.querySelector(%q)).backgroundColor;c.fillRect(0,0,1,1);return String(c.getImageData(0,0,1,1).data[3]);})()`, selector), "255")
		}
		for _, theme := range []string{"openvibely-indigo", "onyx", "openvibely-dark", "openvibely-light", "vscode-dark-modern"} {
			b.evaluate(fmt.Sprintf(`openVibelyThemes.apply(%q); 'applied'`, theme))
			b.waitFor("theme selected", `document.documentElement.dataset.colorTheme`, theme)
			for _, surfaces := range []string{"default", "layered"} {
				for _, tabs := range []string{"detached", "attached"} {
					label := theme + "/" + surfaces + "/" + tabs
					b.evaluate(fmt.Sprintf(`openVibelyDisplay.set('surfaces',%q);openVibelyDisplay.set('tabs',%q);'set'`, surfaces, tabs))
					b.waitFor(label+" active tab matches row", `String(getComputedStyle(document.querySelector('.desktop-project-tab[data-selected="true"]')).backgroundColor===getComputedStyle(document.getElementById('selected-row')).backgroundColor)`, "true")
					assertOpaque("#selected-row")
					hover("#hover-row")
					b.waitFor(label+" row hovered", `String(document.getElementById('hover-row').matches(':hover'))`, "true")
					assertOpaque("#hover-row")
					color := b.evaluate(`getComputedStyle(document.getElementById('hover-row')).backgroundColor`)
					hover(`[data-project-tab="p2"]`)
					b.waitFor(label+" inactive tab hover matches row", `getComputedStyle(document.querySelector('[data-project-tab="p2"]')).backgroundColor`, color)
					hover(`[data-close-project="p2"]`)
					b.waitFor(label+" hover retained over close", `getComputedStyle(document.querySelector('[data-project-tab="p2"]')).backgroundColor`, color)
					b.evaluate(`document.getElementById('nav-highlight-fixture').removeAttribute('aria-current'); 'inactive'`)
					hover("#nav-highlight-fixture")
					b.waitFor(label+" inactive navigation hover matches row", `getComputedStyle(document.getElementById('nav-highlight-fixture')).backgroundColor`, color)
					b.evaluate(`document.getElementById('nav-highlight-fixture').setAttribute('aria-current','page'); 'active'`)
					b.waitFor(label+" active navigation matches row", `String(getComputedStyle(document.getElementById('nav-highlight-fixture')).backgroundColor===getComputedStyle(document.getElementById('selected-row')).backgroundColor)`, "true")
					hover("#selected-row")
					b.waitFor(label+" selection survives hover", `String(getComputedStyle(document.querySelector('.desktop-project-tab[data-selected="true"]')).backgroundColor===getComputedStyle(document.getElementById('selected-row')).backgroundColor)`, "true")
				}
			}
		}
	})
}
