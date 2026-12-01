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
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_NewTaskAllProjectsDestinations(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projects := []models.Project{{ID: "local", Name: "openvibely"}, {ID: remoteid.ID("0123456789abcdef", "one"), Name: "openvibely"}, {ID: remoteid.ID("fedcba9876543210", "two"), Name: "openvibely"}, {ID: "other", Name: "Other project"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/tasks/new" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Query().Get("agent_options") != "" {
			fmt.Fprint(w, `[]`)
			return
		}
		if r.URL.Query().Get("model_options") != "" {
			return
		}
		ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), projects), true)
		ctx = templateui.WithServerDisplay(ctx, func(id string) templateui.ServerDisplay {
			if id == "0123456789abcdef" {
				return templateui.ServerDisplay{Name: "Server one"}
			}
			return templateui.ServerDisplay{Name: "Server two"}
		})
		ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{{ID: "__repo_test", Name: "openvibely", Members: []layout.SharedMember{{ID: projects[0].ID}, {ID: projects[1].ID}, {ID: projects[2].ID}}}})
		project := models.AllProjectsOption()
		if err := NewTask(projects, &project, nil, nil).Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+models.AllProjectsID, "all-project-destinations", func(b *composerFocusCDP) {
		b.waitFor("ready", `document.readyState`, "complete")
		b.click("[data-composer-project-group]")
		b.waitFor("one entry per project", `String(document.querySelectorAll('#chat-custom-select-panel li[data-value]').length)`, "2")
		b.click(`#chat-custom-select-panel li[data-value="__repo_test"]`)
		b.waitFor("destination picker visible", `String(document.querySelector('#task-thread-form-project-select')?.getBoundingClientRect().width > 0)`, "true")
		b.waitFor("local and both servers available", `String(document.querySelectorAll('#chat-custom-select-panel li[data-value]').length)`, "3")
		b.waitFor("distinct server labels", `Array.from(document.querySelectorAll('#chat-custom-select-panel li[data-value]')).map(el=>el.textContent.trim()).join('|')`, "Local|Server one|Server two")
		b.click(`#chat-custom-select-panel li[data-value="local"]`)
		b.waitFor("selected local label", `document.querySelector('#task-thread-form-project-select .chat-custom-select-label').textContent.trim()`, "Local")
		b.click("#task-thread-form-project-select")
		b.click(`#chat-custom-select-panel li[data-value="r-0123456789abcdef-one"]`)
		b.waitFor("selected remote label", `document.querySelector('#task-thread-form-project-select .chat-custom-select-label').textContent.trim()`, "Server one")
		b.waitFor("remote destination input", `document.getElementById('new-task-project').value`, projects[1].ID)
		b.waitFor("project label stays unchanged", `document.querySelector('[data-composer-project-group] .chat-custom-select-label').textContent.trim()`, "openvibely")
		b.click("[data-composer-project-group]")
		b.click(`#chat-custom-select-panel li[data-value="other"]`)
		b.waitFor("old server cleared", `document.getElementById('new-task-project').value`, "")
		b.waitFor("servers restricted to selected project", `Array.from(document.querySelectorAll('#chat-custom-select-panel li[data-value]')).map(el=>el.dataset.value).join('|')`, "other")
		b.click(`#chat-custom-select-panel li[data-value="other"]`)
		b.waitFor("new destination chosen", `document.getElementById('new-task-project').value`, "other")
	})
}
