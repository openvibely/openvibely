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
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_NewTaskMissingServerProject(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	const sid = "0123456789abcdef"
	const scope = "__repo_1234567890abcdef"
	local := models.Project{ID: "local", Name: "Project"}
	remote := models.Project{ID: remoteid.ID(sid, "cloud-project"), Name: "Project · Cloud"}
	model := models.LLMConfig{ID: remoteid.ID(sid, "cloud-model"), Name: "Cloud model", Provider: models.ProviderOpenAI, Model: "gpt-5.5"}
	var cloned atomic.Bool
	var sends atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/ui/project-catalog" {
			fmt.Fprint(w, `<select data-project-catalog-servers><option value="0123456789abcdef">Cloud</option></select>`)
			return
		}
		if r.URL.Path == "/projects/"+scope+"/remote-copy" {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				cloned.Store(true)
				fmt.Fprintf(w, `{"project_id":%q,"workspace_id":%q}`, remote.ID, scope)
			} else {
				t.Error("unexpected project server-list request")
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
			return
		}
		if r.URL.Path == "/tasks" && r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if !cloned.Load() {
				t.Error("sent before project existed")
			}
			if got := r.FormValue("destination_project"); got != remote.ID {
				t.Errorf("destination=%q", got)
			}
			if got := r.FormValue("agent_id"); got != model.ID {
				t.Errorf("model=%q", got)
			}
			if got := r.FormValue("message"); got != "Run remotely" {
				t.Errorf("message=%q", got)
			}
			sends.Add(1)
			w.Header().Set("X-Created-Task-ID", "created")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/conversation/model-options" || r.URL.Query().Get("model_options") != "" {
			if err := components.ComposerModelOptions([]models.LLMConfig{model}, "").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Query().Get("agent_options") != "" {
			fmt.Fprint(w, "[]")
			return
		}
		if r.URL.Path != "/tasks/new" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		choices := []models.Project{local}
		members := []layout.SharedMember{{ID: local.ID}}
		if cloned.Load() {
			choices = append(choices, remote)
			members = append(members, layout.SharedMember{ID: remote.ID})
		}
		ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), choices), true)
		ctx = layout.WithWorkspaceProject(ctx, scope)
		ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{{ID: scope, Name: "Project", Members: members}})
		if err := NewTask(choices, &local, nil, nil).Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id=local", "missing-server-project", func(b *composerFocusCDP) {
		b.waitFor("missing destination loaded", `String(!!document.querySelector('[data-needs-project]'))`, "true")
		b.evaluate(`document.getElementById('task-thread-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'r-0123456789abcdef-__all_projects__'}}));'selected'`)
		b.waitFor("remote model enabled", `String(document.getElementById('task-thread-form-agent-select').disabled)`, "false")
		if cloned.Load() {
			t.Fatal("selection cloned the project")
		}
		b.click("#task-thread-form-agent-select")
		b.typeText("Cloud model")
		b.waitFor("remote model choice", `String(!!document.querySelector('[data-model="r-0123456789abcdef-cloud-model"]'))`, "true")
		b.click(`[data-model="r-0123456789abcdef-cloud-model"]`)
		b.evaluate(`document.getElementById('task-message-input').value='Run remotely';document.getElementById('task-message-input').dispatchEvent(new Event('input',{bubbles:true}));document.getElementById('task-thread-form').requestSubmit();'sent'`)
		b.waitFor("setup completed", `document.getElementById('new-task-project').value`, remote.ID)
		b.waitFor("draft submitted", `document.getElementById('task-message-input').value`, "")
	})
	if sends.Load() != 1 {
		t.Fatalf("sends=%d", sends.Load())
	}
}
