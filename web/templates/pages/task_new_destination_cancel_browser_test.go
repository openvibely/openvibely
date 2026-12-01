package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_NewTaskDestinationSendCancellation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, scenario := range []string{"server escape", "server outside click", "project escape", "server choice cancels send"} {
		t.Run(scenario, func(t *testing.T) {
			projects := []models.Project{{ID: remoteid.ID("0123456789abcdef", "one"), Name: "One"}, {ID: remoteid.ID("fedcba9876543210", "two"), Name: "Two"}}
			agents := []models.LLMConfig{{ID: "model", Name: "Model", Model: "test", Provider: models.ProviderTest}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path != "/tasks/new" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.URL.Query().Get("agent_options") == "1" {
					fmt.Fprint(w, `[]`)
					return
				}
				if r.URL.Query().Get("model_options") == "1" {
					if err := components.ComposerModelOptions(agents, "").Render(r.Context(), w); err != nil {
						t.Error(err)
					}
					return
				}
				ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), projects), false)
				all := models.AllProjectsOption()
				if err := NewTask(projects, &all, agents, nil).Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+models.AllProjectsID, "destination-cancel", func(b *composerFocusCDP) {
				b.waitFor("ready", `String(document.readyState==='complete' && document.getElementById('task-thread-form').dataset.destinationCatalogPending==='false')`, "true")
				b.evaluate(`window.testSends=0;document.getElementById('task-thread-form').addEventListener('htmx:beforeRequest',event=>{if(event.detail.elt.id==='task-thread-form'){event.preventDefault();window.testSends++;}});document.getElementById('task-message-input').value='Keep this draft';document.getElementById('task-thread-form').requestSubmit();'submitted'`)
				b.waitFor("server picker open", `document.querySelector('[data-composer-server]').getAttribute('aria-expanded')`, "true")
				escape := func() {
					b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
					b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
				}
				if scenario == "server escape" || scenario == "server outside click" {
					if scenario == "server escape" {
						escape()
					} else {
						b.clickMenuBackdrop("#task-message-input")
					}
					b.waitFor("server picker dismissed", `document.querySelector('[data-composer-server]').getAttribute('aria-expanded')`, "false")
					b.click("[data-composer-server]")
				}
				b.click(`[data-composer-destination-picker] button[data-value="0123456789abcdef"]`)
				b.waitFor("server choice leaves menus closed", `String(!document.querySelector('[data-composer-destination-picker] [popover]').matches(':popover-open'))`, "true")
				b.click("#task-thread-form-project-select")
				b.waitFor("project picker open", `document.getElementById('task-thread-form-project-select').getAttribute('aria-expanded')`, "true")
				if scenario == "project escape" {
					escape()
					b.waitFor("project picker dismissed", `document.getElementById('task-thread-form-project-select').getAttribute('aria-expanded')`, "false")
					b.click("#task-thread-form-project-select")
				}
				b.click(`[data-composer-destination-picker] button[data-value="r-0123456789abcdef-one"]`)
				b.waitFor("models ready", `document.getElementById('task-thread-form').dataset.destinationModelsPending`, "false")
				b.waitFor("draft retained", `document.getElementById('task-message-input').value`, "Keep this draft")
				if got := b.evaluate(`String(window.testSends)`); got != "0" {
					t.Fatalf("server selection retained pending Send: %s requests", got)
				}
				b.evaluate(`document.getElementById('task-thread-form').requestSubmit();'submitted'`)
				b.waitFor("fresh send works", `String(window.testSends)`, "1")
			})
		})
	}
}
