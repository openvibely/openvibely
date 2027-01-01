package pages

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
)

func TestBrowserFunctional_NewTaskEmptyCatalog(t *testing.T) {
	runPage := isolatedFixturePages(t, chatNavigationChromePath(t), "empty-catalog")
	var initialPages fixtureMarkup
	for _, tc := range []struct {
		name                                      string
		all, concrete, multiple, local, soleLocal bool
		status                                    int
		missingPicker, initiallyEmpty             bool
	}{
		{name: "All Projects empty", all: true},
		{name: "project tab empty"},
		{name: "project tab sole Local returns", local: true, soleLocal: true},
		{name: "All Projects sole Local returns", all: true, local: true, soleLocal: true},
		{name: "concrete project reconnect", concrete: true, missingPicker: true},
		{name: "project tab multiple remotes", multiple: true},
		{name: "project tab Local and remote", multiple: true, local: true},
		{name: "All Projects multiple remotes", all: true, multiple: true},
		{name: "All Projects Local and remote", all: true, multiple: true, local: true},
		{name: "project removed", status: 404},
		{name: "server waiting page", missingPicker: true},
		{name: "temporary server error", status: 503},
		{name: "initially empty All Projects", all: true, initiallyEmpty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var unavailable atomic.Bool
			var restored atomic.Bool
			unavailable.Store(tc.initiallyEmpty)
			projects := []models.Project{{ID: remoteid.ID("0123456789abcdef", "one"), Name: "Only project"}}
			workspace := models.Project{ID: "__repo_1234567890abcdef", Name: "Project"}
			if tc.concrete {
				workspace = projects[0]
			}
			if tc.all {
				workspace = models.AllProjectsOption()
			}
			server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path != "/tasks/new" {
					w.WriteHeader(204)
					return
				}
				if r.URL.Query().Get("agent_options") != "" {
					fmt.Fprint(w, "[]")
					return
				}
				if r.URL.Query().Get("model_options") != "" {
					fmt.Fprint(w, `<li data-value="auto">Auto</li><li data-value="default">Default</li>`)
					return
				}
				choices := projects
				if restored.Load() && tc.soleLocal {
					choices = []models.Project{{ID: "local-project", Name: "Only project"}}
				}
				if restored.Load() && tc.multiple {
					extra := models.Project{ID: remoteid.ID("fedcba9876543210", "two"), Name: "Second copy"}
					if tc.local {
						extra.ID = "local-project"
					}
					choices = append(append([]models.Project{}, projects...), extra)
				}
				if unavailable.Load() {
					if tc.status != 0 {
						w.WriteHeader(tc.status)
						return
					}
					if tc.missingPicker {
						fmt.Fprint(w, "<div>Waiting for server</div>")
						return
					}
					choices = nil
				}
				ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), choices), restored.Load() && tc.local)
				if r.Header.Get("HX-Request") != "true" {
					initialPages.serve(t, w, fmt.Sprintf("%s/local=%t/choices=%v", workspace.ID, restored.Load() && tc.local, choices), ctx, NewTask(choices, &workspace, nil, nil))
					return
				}
				if err := NewTaskContent(&workspace, nil, nil, choices...).Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runPage(t, server.URL+"/tasks/new?project_id="+workspace.ID, func(b *composerFocusCDP) {
				b.waitFor("ready", `document.readyState`, "complete")
				b.waitFor("initial catalog", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
				if !tc.initiallyEmpty {
					if tc.all {
						b.click("#task-thread-form-project-select")
						b.click(`[data-composer-destination-picker] button[data-value="r-0123456789abcdef-one"]`)
					}
					b.waitFor("selected", `document.getElementById('new-task-project').value`, projects[0].ID)
				}
				b.evaluate(`document.getElementById('task-message-input').value='Keep my draft';window.auditSends=0;document.getElementById('task-thread-form').addEventListener('htmx:beforeRequest',function(e){if(e.detail.elt===this){e.preventDefault();window.auditSends++}});'ready'`)
				unavailable.Store(true)
				b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'refresh'`)
				b.waitFor("catalog done", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
				if tc.status != 503 {
					b.waitFor("destination cleared", `document.getElementById('new-task-project').value`, "")
					b.waitFor("stale choices removed", `String(document.querySelectorAll('#task-thread-form-project-select + ul li').length)`, "0")
				} else {
					b.waitFor("temporary failure retains choice", `document.getElementById('new-task-project').value`, projects[0].ID)
				}
				b.waitFor("send blocked", `String(document.querySelector('#task-thread-form [type="submit"]').disabled)`, "true")
				b.evaluate(`document.getElementById('task-thread-form').requestSubmit();'attempted'`)
				b.waitFor("no submission", `String(window.auditSends)`, "0")
				b.waitFor("text preserved", `document.getElementById('task-message-input').value`, "Keep my draft")
				restored.Store(true)
				unavailable.Store(false)
				b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'restored'`)
				b.waitFor("catalog restored", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")

				returningID := projects[0].ID
				if tc.soleLocal {
					returningID = "local-project"
				}
				count := "1"
				if tc.multiple {
					count = "2"
				}
				b.waitFor("project available", `String(document.querySelectorAll('#task-thread-form-project-select + ul li').length)`, count)
				if tc.all {
					wantServer := "0123456789abcdef"
					if tc.soleLocal {
						wantServer = "local"
					}
					if tc.multiple {
						wantServer = ""
					}
					b.waitFor("reconnect server default", `document.querySelector('[data-composer-server]').dataset.currentValue`, wantServer)
					b.waitFor("All Projects leaves project unselected", `document.getElementById('new-task-project').value`, "")
					if tc.multiple {
						b.click("[data-composer-server]")
						b.click(`[data-composer-destination-picker] button[data-value="0123456789abcdef"]`)
						b.click("#task-thread-form-project-select")
					} else {
						b.click("#task-thread-form-project-select")
					}
					b.click(fmt.Sprintf(`[data-composer-destination-picker] button[data-value="%s"]`, returningID))
				} else if tc.multiple {
					b.waitFor("multiple copies require choice", `document.getElementById('new-task-project').value`, "")
					b.waitFor("server picker visible", `String(document.querySelector('#task-thread-form-project-select').getClientRects().length>0)`, "true")
					b.click("#task-thread-form-project-select")
					b.click(fmt.Sprintf(`[data-composer-destination-picker] button[data-value="%s"]`, returningID))
				} else {
					b.waitFor("sole project copy selected", `document.getElementById('new-task-project').value`, returningID)
				}

				b.waitFor("ready to send", `String(document.querySelector('#task-thread-form [type="submit"]').disabled)`, "false")
				b.waitFor("recovery did not submit", `String(window.auditSends)`, "0")
				b.evaluate(`document.getElementById('task-thread-form').requestSubmit();'send'`)
				b.waitFor("explicit send succeeds", `String(window.auditSends)`, "1")
			})
		})
	}
}
