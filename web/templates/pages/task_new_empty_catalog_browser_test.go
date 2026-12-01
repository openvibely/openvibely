package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
)

func TestBrowserFunctional_NewTaskEmptyCatalog(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, tc := range []struct {
		name                          string
		all                           bool
		status                        int
		missingPicker, initiallyEmpty bool
	}{
		{name: "All Projects empty", all: true},
		{name: "project tab empty"},
		{name: "project removed", status: 404},
		{name: "server waiting page", missingPicker: true},
		{name: "temporary server error", status: 503},
		{name: "initially empty All Projects", all: true, initiallyEmpty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var unavailable atomic.Bool
			unavailable.Store(tc.initiallyEmpty)
			projects := []models.Project{{ID: remoteid.ID("0123456789abcdef", "one"), Name: "Only project"}}
			workspace := models.Project{ID: "__repo_1234567890abcdef", Name: "Project"}
			if tc.all {
				workspace = models.AllProjectsOption()
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					fmt.Fprint(w, `<li data-value="default">Default</li>`)
					return
				}
				choices := projects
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
				ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), choices), false)
				if err := NewTask(choices, &workspace, nil, nil).Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+workspace.ID, "empty-catalog", func(b *composerFocusCDP) {
				b.waitFor("ready", `document.readyState`, "complete")
				b.waitFor("initial catalog", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
				if !tc.initiallyEmpty {
					if tc.all {
						b.click("#task-thread-form-project-select")
						b.click(`#chat-custom-select-panel li[data-value="r-0123456789abcdef-one"]`)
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
				unavailable.Store(false)
				b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'restored'`)
				b.waitFor("catalog restored", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
				b.waitFor("project available", `String(document.querySelectorAll('#task-thread-form-project-select + ul li').length)`, "1")
				if tc.status != 503 {
					b.click("#task-thread-form-project-select")
					b.click(`#chat-custom-select-panel li[data-value="r-0123456789abcdef-one"]`)
				}
				b.waitFor("ready to send", `String(document.querySelector('#task-thread-form [type="submit"]').disabled)`, "false")
				b.waitFor("recovery did not submit", `String(window.auditSends)`, "0")
				b.evaluate(`document.getElementById('task-thread-form').requestSubmit();'send'`)
				b.waitFor("explicit send succeeds", `String(window.auditSends)`, "1")
			})
		})
	}
}
