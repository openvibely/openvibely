package agentlibrary

import (
	"reflect"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestDeclarationMCPServers(t *testing.T) {
	cases := []struct {
		name  string
		input []string
		want  []models.MCPServerConfig
	}{
		{name: "nil"},
		{name: "empty", input: []string{}},
		{name: "all blank", input: []string{"", "  ", "\t\n"}, want: []models.MCPServerConfig{}},
		{name: "trim filter preserve order and duplicates", input: []string{" docs ", "", "  ", "search", "docs"}, want: []models.MCPServerConfig{{Name: "docs"}, {Name: "search"}, {Name: "docs"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, convert := range []struct {
				name string
				run  func([]string) []models.MCPServerConfig
			}{
				{name: "shared helper", run: MCPServersFromDeclarationNames},
				{name: "import mapper", run: func(names []string) []models.MCPServerConfig {
					return agentFromDeclaration(&SkillDeclaration{MCPServers: names}, nil).MCPServers
				}},
			} {
				t.Run(convert.name, func(t *testing.T) {
					if got := convert.run(tc.input); !reflect.DeepEqual(got, tc.want) {
						t.Fatalf("MCP servers = %#v, want %#v", got, tc.want)
					}
				})
			}
		})
	}
}
