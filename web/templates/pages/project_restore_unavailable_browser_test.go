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

func TestBrowserFunctional_AllProjectsRestoresUnavailableItem(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, mode := range []string{"sleeping", "removed", "missing", "failed"} {
		t.Run(mode, func(t *testing.T) {
			var reconnects atomic.Int32
			var restores atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/wails/runtime.js" {
					w.Header().Set("Content-Type", "application/javascript")
					fmt.Fprint(w, "export const Window = {};")
					return
				}
				if r.URL.Path == "/servers" {
					reconnects.Add(1)
					w.WriteHeader(204)
					return
				}
				if r.URL.Path == "/tasks/r-1234567890abcdef-task" {
					restores.Add(1)
					switch mode {
					case "sleeping":
						if err := layout.ServerWaitingContent("oldmac").Render(r.Context(), w); err != nil {
							t.Error(err)
						}
					case "removed":
						w.Header().Set("HX-Redirect", "/servers?reconnect=1234567890abcdef")
						w.WriteHeader(http.StatusUnauthorized)
					case "missing":
						w.WriteHeader(http.StatusNotFound)
					case "failed":
						w.WriteHeader(http.StatusServiceUnavailable)
					}
					return
				}
				if r.URL.Path != "/tasks" {
					w.WriteHeader(204)
					return
				}
				if r.Header.Get("HX-Request") == "true" {
					fmt.Fprintf(w, `<div id="restored-workspace">%s</div>`, r.URL.Query().Get("project_id"))
					return
				}
				ctx := layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), true), layout.UIPreferences{
					PinnedProjectIDs: []string{"local", models.AllProjectsID},
					ProjectLocations: `{"__all_projects__":"/tasks/r-1234567890abcdef-task?project_id=__all_projects__"}`,
				})
				if err := layout.Base("Local", []models.Project{{ID: "local", Name: "Local"}}, "local").Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id=local", "restore-"+mode, func(b *composerFocusCDP) {
				b.waitFor("tabs ready", `String(typeof window.openVibelyProjectTabsSync === 'function')`, "true")
				b.evaluate(`var s=document.getElementById('project-selector');s.value='__all_projects__';s.dispatchEvent(new Event('change',{bubbles:true}));'selected'`)
				b.waitFor("All projects list loaded", `document.getElementById('restored-workspace')?.textContent || ''`, models.AllProjectsID)
				b.waitFor("list URL", `location.pathname+location.search`, "/tasks?project_id=__all_projects__")
				b.waitFor("All projects selected", `document.getElementById('project-selector').value`, models.AllProjectsID)
				b.waitFor("no waiting page", `String(!document.querySelector('[data-server-waiting]'))`, "true")
				if restores.Load() != 1 {
					t.Errorf("saved item requests = %d, want 1", restores.Load())
				}
				if reconnects.Load() != 0 {
					t.Errorf("unexpected reconnect redirects: %d", reconnects.Load())
				}
				if mode == "sleeping" {
					b.evaluate(`window.openVibelyNavigate('/tasks/r-1234567890abcdef-task?project_id=__all_projects__');'opened'`)
					b.waitFor("explicit item still shows waiting page", `String(!!document.querySelector('[data-server-waiting]'))`, "true")
				}
			})
		})
	}
}
