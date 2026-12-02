package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_NewTaskLocalCatalogTabMapping(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "local-docs", Name: "openvibely-docs"}
	agents := []models.LLMConfig{{ID: "local-model", Name: "Local model", Provider: models.ProviderTest, Model: "test"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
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
		if r.URL.Query().Get("model_options") != "" {
			if err := components.ComposerModelOptions(agents, "").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), []models.Project{project}), true)
		if err := NewTask([]models.Project{project}, &project, agents, nil).Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+project.ID, "local-catalog", func(b *composerFocusCDP) {
		b.waitFor("ready", `document.readyState`, "complete")
		b.waitFor("initial catalog", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
		b.waitFor("local destination", `document.getElementById('new-task-project').value`, project.ID)
		b.evaluate(`window.openVibelySharedProjects['__repo_1234567890abcdef']=['local-docs'];window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
		b.waitFor("catalog refreshed", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
		b.waitFor("local destination retained after tab mapping", `document.getElementById('new-task-project').value`, project.ID)
		b.waitFor("model picker enabled", `String(document.getElementById('task-thread-form-agent-select').disabled)`, "false")
		b.click("#task-thread-form-agent-select")
		b.typeText("Local model")
		b.waitFor("local model selectable", `String(!!document.querySelector('[data-model="local-model"]'))`, "true")
		b.click(`[data-model="local-model"]`)
		b.waitFor("local model selected", `document.getElementById('task-thread-form-agent-id').value`, "local-model")
	})
}
