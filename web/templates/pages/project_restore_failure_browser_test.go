package pages

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_AllProjectsRestoredTaskFailure(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, status := range []int{404, 500, 502, 503, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var restored, lists atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				switch r.URL.Path {
				case "/wails/runtime.js":
					w.Header().Set("Content-Type", "text/javascript")
					fmt.Fprint(w, "export const Window = {};")
				case "/tasks/remote-task":
					restored.Add(1)
					http.Error(w, "Task unavailable", status)
				case "/tasks":
					if r.Header.Get("HX-Request") == "true" {
						lists.Add(1)
						w.Header().Set("Content-Type", "text/html")
						fmt.Fprint(w, `<div id="loaded-all-projects">Tasks</div>`)
						return
					}
					ctx := layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), true), layout.UIPreferences{
						ProjectLocations: `{"__all_projects__":"/tasks/remote-task?project_id=__all_projects__"}`,
					})
					if err := layout.Base("Tasks", []models.Project{{ID: "a", Name: "Alpha"}}, "a").Render(ctx, w); err != nil {
						t.Error(err)
					}
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id=a", "restore-task-failure", func(b *composerFocusCDP) {
				// Tabs exist in the server markup before DOMContentLoaded installs their handlers.
				b.waitFor("tabs ready", `String(document.getElementById('desktop-project-titlebar')?.dataset.installed === 'true' && !!document.querySelector('[data-project-tab="__all_projects__"]'))`, "true")
				b.evaluate(`window.switchErrors=[];window.showToast=function(message){window.switchErrors.push(message)}; 'ready'`)
				b.click(`[data-project-tab="__all_projects__"]`)
				if status == 403 {
					b.waitFor("permission failure stays on original tab", `String(window.switchErrors.length===1 && document.getElementById('project-selector').value==='a')`, "true")
					if lists.Load() != 0 {
						t.Fatal("permission failure attempted fallback")
					}
				} else {
					b.waitFor("failed remembered task falls back to list", `String(!!document.getElementById('loaded-all-projects') && location.pathname==='/tasks' && location.search==='?project_id=__all_projects__')`, "true")
					if got := b.evaluate(`String(window.switchErrors.length)`); got != "0" {
						t.Fatalf("unexpected switch error: %s", got)
					}
					if lists.Load() != 1 {
						t.Fatalf("list requests=%d", lists.Load())
					}
				}
				if restored.Load() != 1 {
					t.Fatalf("restored task requests=%d", restored.Load())
				}
			})
		})
	}
}
