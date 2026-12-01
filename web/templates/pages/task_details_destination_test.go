package pages

import (
	"bytes"
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

func TestTaskDetailsDestinationRows(t *testing.T) {
	for _, tc := range []struct {
		name, scope, owner, server string
		configured, project        bool
	}{
		{name: "local project without servers", scope: "project", owner: "project"},
		{name: "shared project without servers", scope: "__repo_group", owner: "project"},
		{name: "all projects without servers", scope: models.AllProjectsID, owner: "project", project: true},
		{name: "local project with servers", scope: "project", owner: "project", configured: true, server: "Local"},
		{name: "shared project with servers", scope: "__repo_group", owner: remoteid.ID("0123456789abcdef", "project"), configured: true, server: "Tower"},
		{name: "all projects local", scope: models.AllProjectsID, owner: "project", configured: true, project: true, server: "Local"},
		{name: "all projects remote", scope: models.AllProjectsID, owner: remoteid.ID("0123456789abcdef", "project"), configured: true, project: true, server: "Tower"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := layout.WithWorkspaceProject(context.Background(), tc.scope)
			ctx = templateui.WithProjectNames(ctx, []models.Project{{ID: tc.owner, Name: "Example"}})
			machines := map[string]layout.TaskMachine{}
			if tc.configured {
				machines["0123456789abcdef"] = layout.TaskMachine{Name: "Tower", Kind: "server"}
			}
			// Intentionally omit WithRemoteServers: polling fragments use the machine loader.
			ctx = layout.WithTaskMachines(ctx, machines)
			var out bytes.Buffer
			require.NoError(t, TaskDetailMetrics(&models.Task{ID: "task", ProjectID: tc.owner}, models.TaskExecutionMetrics{}, nil, "").Render(ctx, &out))
			html := out.String()
			if tc.project {
				require.Contains(t, html, `data-task-project`)
				require.Contains(t, html, `<span>Example</span>`)
			} else {
				require.NotContains(t, html, `data-task-project`)
			}
			if tc.server != "" {
				require.Contains(t, html, `data-task-server`)
				require.Contains(t, html, `<span>`+tc.server+`</span>`)
			} else {
				require.NotContains(t, html, `data-task-server`)
			}
		})
	}
}
