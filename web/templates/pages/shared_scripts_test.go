package pages

import (
	"strings"
	"testing"

	"github.com/a-h/templ"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestSharedScriptsOncePerResponse(t *testing.T) {
	// Each standalone navigation response needs its own controllers, even
	// when the same controls appeared in the preceding page.
	for _, ids := range [][]string{{"first", "second"}, {"fragment"}} {
		ctx := templ.InitializeContext(t.Context())
		var html strings.Builder
		for _, id := range ids {
			controls := templ.Join(
				templateui.SearchableSelector(templateui.SearchableSelectorConfig{ID: id}),
				components.TaskPaneDOMScript(),
				components.InspectorPicker(id+"-picker"),
				ComputerErrorReporter(),
				layout.FullscreenViewer(templ.Attributes{"id": id + "-viewer"}),
			)
			if err := controls.Render(ctx, &html); err != nil {
				t.Fatal(err)
			}
		}
		for _, marker := range []string{
			"window.openVibelySearchableSelectorController =",
			"window.taskPaneElement =",
			"window.createInspectorPicker =",
			"window.computerErrorToast=",
			"window.openVibelyBindFullscreenViewers =",
		} {
			if got := strings.Count(html.String(), marker); got != 1 {
				t.Errorf("%v: expected one %q definition, got %d", ids, marker, got)
			}
		}
		if got := strings.Count(html.String(), "window.openVibelyBindFullscreenViewers();"); got != len(ids) {
			t.Errorf("%v: got %d viewer bindings", ids, got)
		}
	}
}
