package service

import (
	"reflect"
	"testing"

	"github.com/openvibely/openvibely/internal/agentlibrary"
	"github.com/openvibely/openvibely/internal/models"
)

func TestSystemAgentFromDeclarationMCPServers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input []string
		want  []models.MCPServerConfig
	}{
		{name: "nil", want: []models.MCPServerConfig{}},
		{name: "empty", input: []string{}, want: []models.MCPServerConfig{}},
		{name: "all blank", input: []string{"", "  ", "\t\n"}, want: []models.MCPServerConfig{}},
		{name: "trim filter preserve order and duplicates", input: []string{" docs ", "", "  ", "search", "docs"}, want: []models.MCPServerConfig{{Name: "docs"}, {Name: "search"}, {Name: "docs"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := systemAgentFromDeclaration(&agentlibrary.SkillDeclaration{MCPServers: tc.input}, systemAgentDeclarationSpec{})
			if !reflect.DeepEqual(agent.MCPServers, tc.want) {
				t.Fatalf("MCP servers = %#v, want %#v", agent.MCPServers, tc.want)
			}
		})
	}
}
