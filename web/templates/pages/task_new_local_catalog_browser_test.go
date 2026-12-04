package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_NewTaskLocalCatalogTabMapping(t *testing.T) {
	testNewTaskLocalCatalog(t, false)
}

func TestBrowserFunctional_NewTaskModelsRecoverWithUnchangedDestination(t *testing.T) {
	testNewTaskLocalCatalog(t, true)
}

func testNewTaskLocalCatalog(t *testing.T, initiallyEmpty bool) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "local-docs", Name: "openvibely-docs"}
	agents := []models.LLMConfig{{ID: "local-model", Name: "Local model", Provider: models.ProviderTest, Model: "test"}}
	var sends atomic.Int32
	var catalogReady atomic.Bool
	catalogReady.Store(!initiallyEmpty)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/tasks" && r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if got := r.FormValue("destination_project"); got != project.ID {
				t.Errorf("destination = %q, want %q", got, project.ID)
			}
			if got := r.FormValue("agent_id"); got != "local-model" {
				t.Errorf("model = %q", got)
			}
			if got := r.FormValue("message"); got != "Test local task" {
				t.Errorf("message = %q", got)
			}
			sends.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path != "/tasks/new" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Query().Get("agent_options") != "" {
			fmt.Fprint(w, "[]")
			return
		}
		availableModels := agents
		if !catalogReady.Load() {
			availableModels = nil
		}
		if r.URL.Query().Get("model_options") != "" {
			if err := components.ComposerModelOptions(availableModels, "").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), []models.Project{project}), true)
		ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{{ID: "__repo_1234567890abcdef", Name: project.Name, Members: []layout.SharedMember{{ID: project.ID}}}})
		if err := NewTask([]models.Project{project}, &project, availableModels, nil).Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+project.ID, "local-catalog", func(b *composerFocusCDP) {
		b.waitFor("ready", `document.readyState`, "complete")
		b.waitFor("initial catalog", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
		b.waitFor("local destination", `document.getElementById('new-task-project').value`, project.ID)
		b.waitFor("initial model request finished", `String(document.getElementById('task-thread-form-agent-select').disabled)`, "false")
		if initiallyEmpty {
			b.waitFor("startup models absent", `String(!!document.querySelector('#task-thread-form-agent-select').parentElement.querySelector('li[data-value="local-model"]'))`, "false")
		}
		catalogReady.Store(true)
		b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
		b.waitFor("catalog refreshed", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
		b.waitFor("local destination retained after tab mapping", `document.getElementById('new-task-project').value`, project.ID)
		b.waitFor("model picker enabled", `String(document.getElementById('task-thread-form-agent-select').disabled)`, "false")
		b.click("#task-thread-form-agent-select")
		b.typeText("Local model")
		b.waitFor("local model selectable", `String(!!document.querySelector('[data-model="local-model"]'))`, "true")
		b.click(`[data-model="local-model"]`)
		b.waitFor("local model selected", `document.getElementById('task-thread-form-agent-id').value`, "local-model")
		b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
		b.waitFor("selected catalog refreshed", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
		b.waitFor("selected models refreshed", `document.getElementById('task-thread-form').dataset.destinationModelsPending`, "false")
		b.waitFor("selected model preserved", `document.getElementById('task-thread-form-agent-id').value`, "local-model")
		b.evaluate(`window.ovModelPicker.close(false);document.getElementById('task-message-input').value='Test local task';window.localSendFinished=false;document.getElementById('task-thread-form').addEventListener('htmx:afterRequest',function(e){if(e.detail.elt===this)window.localSendFinished=true});'ready'`)
		b.click(`#task-thread-form button[type="submit"]`)
		b.waitFor("send completes without destination prompt", `String(window.localSendFinished)`, "true")
		b.waitFor("destination menu stays closed", `document.getElementById('task-thread-form-project-select').getAttribute('aria-expanded')`, "false")
		if got := sends.Load(); got != 1 {
			t.Fatalf("submitted %d tasks, want 1", got)
		}
	})
}
