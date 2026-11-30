package pages

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestSingleRemoteProjectScopeLabelsRetainServerIcon(t *testing.T) {
	projectID := remoteid.ID("0123456789abcdef", "project-1")
	ctx := layout.WithTaskMachines(context.Background(), map[string]layout.TaskMachine{
		"0123456789abcdef": {Name: "Oldmac", Kind: "server"},
	})
	for _, tc := range []struct {
		name, scope string
		component   templ.Component
	}{
		{"alerts", "Project scoped", AlertsContent([]models.AlertSummary{{ID: "alert-1", Title: "Alert", ProjectID: projectID}}, projectID, 1)},
		{"skills", "Project", SkillsContentForProject([]SkillCard{{ProjectID: projectID, Handle: "skill", Name: "Skill", Scope: "Project", Enabled: true}}, false, projectID)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := tc.component.Render(ctx, &out); err != nil {
				t.Fatal(err)
			}
			html := out.String()
			if !strings.Contains(html, `aria-label="Oldmac"`) || !strings.Contains(html, `data-tip="Oldmac"`) {
				t.Fatal("missing remote server icon wrapper")
			}
			if !strings.Contains(html, `badge badge-outline badge-sm">`+tc.scope+`</span>`) {
				t.Fatal("missing scope label")
			}
			if strings.Contains(html, "data-project-label") {
				t.Fatal("unexpected project-name label in single-project view")
			}
		})
	}
}
