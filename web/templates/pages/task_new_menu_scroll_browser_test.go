package pages

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/stretchr/testify/require"
)

func TestBrowserComponent_NewTaskProjectMenuScroll(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projects := make([]models.Project, 40)
	for i := range projects {
		projects[i] = models.Project{ID: fmt.Sprintf("project-%02d", i), Name: fmt.Sprintf("Project %02d", i)}
	}
	ctx := templateui.WithProjectNames(t.Context(), projects)
	all := models.AllProjectsOption()
	form := components.ChatInputForm(components.ChatInputFormConfig{
		FormID: "task-thread-form", InputID: "task-message-input", PostEndpoint: newTaskPostURL(ctx, all.ID), TargetID: "main-content", ShowModelSelector: true, SelectedAgentID: "default",
		DestinationScope: all.ID, ProjectSetupID: all.ID, ProjectDestinations: newTaskProjectDestinations(ctx, &all), ProjectChoices: newTaskProjectChoices(ctx, &all), ProjectInputID: "new-task-project",
	})
	var rendered bytes.Buffer
	// The composer binds its destination to the inspector's form-associated input.
	require.NoError(t, templ.Join(templateui.MenuStyles(), NewTaskProjectRow(&all, projects), form).Render(ctx, &rendered))
	page := fragmentDocument(t, templ.Raw(`<main id="main-content" class="h-full flex flex-col justify-end">`+rendered.String()+`</main>`), "panel-scroll.js", "chat-input-requests.js", "model-provider-icons.js")
	server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/tasks/new" || r.URL.Query().Has("model_options") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Query().Has("agent_options") {
			fmt.Fprint(w, "[]")
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if r.Header.Get("HX-Request") == "true" {
			w.Write(rendered.Bytes())
			return
		}
		w.Write(page)
	}))
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/tasks/new?project_id="+models.AllProjectsID, "project-menu-scroll", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(document.readyState==='complete' && document.getElementById('task-thread-form').dataset.destinationCatalogPending==='false')`, "true")
		b.click("#task-thread-form-project-select")
		b.waitFor("overflow", `String(document.querySelector('[data-composer-destination-picker] .ov-menu-scroll').scrollHeight>document.querySelector('[data-composer-destination-picker] .ov-menu-scroll').clientHeight)`, "true")
		var point struct{ X, Y float64 }
		require.NoError(t, json.Unmarshal([]byte(b.evaluate(`(()=>{const r=document.querySelector('[data-composer-destination-picker] .ov-menu-scroll').getBoundingClientRect();return JSON.stringify({X:r.left+r.width/2,Y:r.top+r.height/2})})()`)), &point))
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseWheel", "x": point.X, "y": point.Y, "deltaX": 0, "deltaY": 400}, nil)
		b.waitFor("wheel scroll", `String(document.querySelector('[data-composer-destination-picker] .ov-menu-scroll').scrollTop>0)`, "true")
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseWheel", "x": point.X, "y": point.Y, "deltaX": 0, "deltaY": -10000}, nil)
		b.waitFor("scroll back to top", `String(document.querySelector('[data-composer-destination-picker] .ov-menu-scroll').scrollTop===0)`, "true")
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseWheel", "x": point.X, "y": point.Y, "deltaX": 0, "deltaY": 10000}, nil)
		b.waitFor("last option visible", `(()=>{const p=document.querySelector('[data-composer-destination-picker] .ov-menu-scroll');return String(p.scrollTop+p.clientHeight>=p.scrollHeight-1)})()`, "true")
		b.click(`[data-composer-destination-picker] [data-value="project-39"]`)
		b.waitFor("selected last project", `document.getElementById('new-task-project').value`, "project-39")
		require.Equal(t, "true", b.evaluate(`String(document.querySelector('[data-composer-server] > svg').outerHTML===document.querySelector('#task-thread-form-project-select > svg').outerHTML)`))
	})
}
