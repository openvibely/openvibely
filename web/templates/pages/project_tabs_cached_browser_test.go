package pages

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_ProjectTabsDragCachedPages(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, page := range []string{"task", "chat"} {
		for _, desktop := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/desktop=%v", page, desktop), func(t *testing.T) {
				route := func(id string) string {
					if page == "chat" {
						return "/chat?project_id=" + id
					}
					return "/tasks/thread-" + id + "?project_id=" + id
				}
				projects := []models.Project{{ID: "a", Name: "Alpha"}, {ID: "b", Name: "Beta"}}
				var mu sync.Mutex
				var gate <-chan struct{}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if static.ServeAsset(w, r) {
						return
					}
					if r.URL.Path == "/wails/runtime.js" {
						w.Header().Set("Content-Type", "text/javascript")
						fmt.Fprint(w, "export const Window = {};")
						return
					}
					if r.URL.Path != "/chat" && !strings.HasPrefix(r.URL.Path, "/tasks/thread-") {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					id := r.URL.Query().Get("project_id")
					content := templ.Raw(`<div id="task-thread-view" data-task-id="thread-` + id + `" data-project-id="` + id + `">Thread ` + id + `</div>`)
					if page == "chat" {
						content = templ.Raw(`<div id="chat-page-root" data-project-id="` + id + `">Chat ` + id + `</div>`)
					}
					if r.Header.Get("HX-Request") == "true" {
						mu.Lock()
						wait := gate
						mu.Unlock()
						if wait != nil {
							select {
							case <-wait:
							case <-r.Context().Done():
								return
							}
						}
						if err := content.Render(r.Context(), w); err != nil {
							t.Error(err)
						}
						return
					}
					ctx := layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), desktop), layout.UIPreferences{PinnedProjectIDs: []string{"a", "b"}})
					if err := layout.Base("Project tabs", projects, id).Render(templ.WithChildren(ctx, content), w); err != nil {
						t.Error(err)
					}
				}))
				defer server.Close()
				runComposerFocusCDP(t, chrome, server.URL+route("a"), "cached-project-drag", func(b *composerFocusCDP) {
					b.waitFor("tab controller ready", `String(!!window.openVibelyProjectTabsSync && !!window.showCachedThreadNavigation)`, "true")
					// Populate each project's saved location and the real thread cache.
					for _, id := range []string{"b", "a"} {
						b.evaluate(`window.openVibelyNavigate(` + fmt.Sprintf("%q", route(id)) + `); 'navigate'`)
						b.waitFor("warm project page", `location.pathname+location.search`, route(id))
					}
					b.evaluate(`window.tabPreviewCount=0;document.addEventListener('htmx:afterSwap',e=>{if(e.detail._ovCachedPreview)window.tabPreviewCount++}); 'ready'`)
					for i, id := range []string{"b", "a", "b", "a"} {
						func() {
							release := make(chan struct{})
							defer close(release)
							mu.Lock()
							gate = release
							mu.Unlock()
							var p struct{ X, Y float64 }
							if err := json.Unmarshal([]byte(b.evaluate(`JSON.stringify((()=>{const r=document.querySelector('[data-project-tab="`+id+`"] ').getBoundingClientRect();return {X:r.x+80,Y:r.y+r.height/2}})())`)), &p); err != nil {
								t.Fatal(err)
							}
							b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": p.X, "y": p.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
							if got := b.evaluate(`String(window.tabPreviewCount)`); got != fmt.Sprint(i) {
								t.Fatalf("press navigated before release: %s", got)
							}
							b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": p.X, "y": p.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
							b.waitFor("cached preview mounted before response", `String(window.tabPreviewCount)`, fmt.Sprint(i+1))
							// History still belongs to the outgoing project. The preview must not
							// roll the selector back and make switchProject reject the drag.
							previous := "a"
							if id == "a" {
								previous = "b"
							}
							if got := b.evaluate(`location.pathname+location.search`); got != route(previous) {
								t.Fatalf("response gate did not retain outgoing URL: %s", got)
							}
							if got := b.evaluate(`document.getElementById('project-selector').value`); got != id {
								t.Fatalf("cached preview reverted pressed project: got %s, want %s", got, id)
							}
							b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": p.X, "y": p.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
							for step := 1; step <= 10; step++ {
								b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": p.X - 24.6*float64(step), "y": p.Y, "buttons": 1}, nil)
							}
							b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": p.X - 246, "y": p.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
							b.waitFor("cached inactive tab reordered", `document.querySelector('[data-project-tab]').dataset.projectTab`, id)
							b.waitFor("reordered pins saved", `JSON.parse(document.getElementById('desktop-project-titlebar').dataset.pinnedProjects).join(',')`, id+","+previous)
						}()
						b.waitFor("navigation committed", `location.pathname+location.search`, route(id))
						b.waitFor("tab animation complete", `String([...document.querySelectorAll('.desktop-project-tab')].every(t=>!t.getAnimations().length))`, "true")
					}
				})
			})
		}
	}
}
