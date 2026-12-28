package chatcontrol

import (
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestProjectSelectionSchemaIsContextual(t *testing.T) {
	for _, surface := range []Surface{SurfaceWeb, SurfaceAPI, SurfaceSlack, SurfaceEmail} {
		defs := ToolDefsForAllProjectsContext(models.ChatModeOrchestrate, surface, true)
		found := false
		for _, def := range defs {
			if def.Name != "list_tasks" {
				continue
			}
			found = true
			if surface == SurfaceWeb || surface == SurfaceAPI {
				require.NotNil(t, def.Schema.Properties["project_id"])
				require.NotContains(t, def.Schema.Required, "project_id")
			} else {
				require.Nil(t, def.Schema.Properties["project_id"])
			}
		}
		require.True(t, found)
	}
	require.Nil(t, Get("list_tasks").Schema.Properties["project_id"], "contextual generation must not mutate the registry")
}

func TestExistingProjectAssertionsHaveContextualDescriptions(t *testing.T) {
	for _, name := range []string{"create_agent", "update_agent", "update_project_settings", "list_automations", "get_automation"} {
		t.Run(name, func(t *testing.T) {
			original := Get(name)
			originalSchema := original.ParameterSchema()
			for _, surface := range []Surface{SurfaceWeb, SurfaceAPI, SurfaceSlack, SurfaceEmail} {
				for _, def := range ToolDefsForAllProjectsContext(models.ChatModeOrchestrate, surface, true) {
					if def.Name != name {
						continue
					}
					if surface == SurfaceWeb || surface == SurfaceAPI {
						require.Equal(t, projectSelectionHelp, def.Schema.Properties["project_id"].Description)
						require.NotSame(t, original.Schema.Properties["project_id"], def.Schema.Properties["project_id"])
						require.NotContains(t, def.Description, "current-project assertions")
						if name == "update_project_settings" {
							require.NotContains(t, def.Description, "project_id/project_name are")
							require.Contains(t, def.Schema.Properties["project_name"].Description, "selected project's name")
						}
					} else {
						require.Equal(t, original.Description, def.Description)
						require.Equal(t, original.Schema, def.Schema)
					}
				}
			}
			require.Equal(t, originalSchema, original.ParameterSchema(), "generating web/API definitions must not mutate shared registry schemas")
		})
	}
}

func TestOrdinarySchemasRetainRegistryFields(t *testing.T) {
	for _, surface := range AllSurfaces {
		for _, def := range ToolDefsForContext(models.ChatModeOrchestrate, surface, true) {
			original := Get(def.Name).Schema
			var omitted string
			switch {
			case def.Name == "create_task" && surface != SurfaceWeb && surface != SurfaceAPI:
				omitted = "server_id"
			case def.Name == "create_project" && surface == SurfaceEmail:
				omitted = "switch_after_create"
			}
			if omitted != "" {
				require.NotContains(t, def.Schema.Properties, omitted)
				require.Contains(t, original.Properties, omitted, "surface filtering must not mutate the registry")
				require.Len(t, def.Schema.Properties, len(original.Properties)-1)
				for key, value := range def.Schema.Properties {
					require.Equal(t, original.Properties[key], value)
				}
				require.Equal(t, original.Required, def.Schema.Required)
			} else {
				require.Equal(t, original, def.Schema)
			}
			require.Equal(t, Get(def.Name).Description, def.Description)
		}
	}
}
