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
		b.click("[data-composer-server]")
		b.waitFor("one entry per server", `Array.from(document.querySelectorAll('#chat-custom-select-panel li[data-value]')).map(el=>el.textContent.trim()).join('|')`, "Local|Server one|Server two")
		b.click(`#chat-custom-select-panel li[data-value="local"]`)
		b.waitFor("local projects only", `Array.from(document.querySelectorAll('#chat-custom-select-panel li[data-value]')).map(el=>el.dataset.value).join('|')`, "local|other")
		b.click(`#chat-custom-select-panel li[data-value="other"]`)
		b.waitFor("local destination", `document.getElementById('new-task-project').value`, "other")
		b.click("[data-composer-server]")
		b.click(`#chat-custom-select-panel li[data-value="0123456789abcdef"]`)
		b.waitFor("old project cleared", `document.getElementById('new-task-project').value`, "")
		b.waitFor("remote projects only", `Array.from(document.querySelectorAll('#chat-custom-select-panel li[data-value]')).map(el=>el.dataset.value).join('|')`, projects[1].ID)
		b.click(`#chat-custom-select-panel li[data-value="r-0123456789abcdef-one"]`)
		b.waitFor("remote destination", `document.getElementById('new-task-project').value`, projects[1].ID)
		b.waitFor("server label", `document.querySelector('[data-composer-server] .chat-custom-select-label').textContent.trim()`, "Server one")
		b.waitFor("project label", `document.querySelector('#task-thread-form-project-select .chat-custom-select-label').textContent.trim()`, "openvibely")
		b.waitFor("server comes first", `String(!!(document.querySelector('[data-composer-server]').compareDocumentPosition(document.querySelector('#task-thread-form-project-select')) & Node.DOCUMENT_POSITION_FOLLOWING))`, "true")
	})
}

func TestBrowserFunctional_AllProjectsDefaultServer(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, tc := range []struct {
		name    string
		local   bool
		remotes int
		want    string
	}{
		{"local enabled", true, 2, "local"},
		{"one remote with several projects", false, 1, "0123456789abcdef"},
		{"multiple remotes", false, 2, ""},
		{"no destinations", false, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projects := []models.Project{{ID: "local-project", Name: "Local project"}}
			if tc.remotes > 0 {
				projects = append(projects, models.Project{ID: remoteid.ID("0123456789abcdef", "one"), Name: "One"}, models.Project{ID: remoteid.ID("0123456789abcdef", "two"), Name: "Two"})
			}
			if tc.remotes > 1 {
				projects = append(projects, models.Project{ID: remoteid.ID("fedcba9876543210", "three"), Name: "Three"})
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path != "/tasks/new" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), projects), tc.local)
				all := models.AllProjectsOption()
				if err := NewTask(projects, &all, nil, nil).Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+models.AllProjectsID, "default-server", func(b *composerFocusCDP) {
				b.waitFor("ready", `document.readyState`, "complete")
				b.waitFor("default server", `document.querySelector('[data-composer-server]').dataset.currentValue || ''`, tc.want)
				b.waitFor("project requires selection", `document.getElementById('new-task-project').value`, "")
			})
		})
	}
}
