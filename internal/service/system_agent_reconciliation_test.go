package service

import (
	"reflect"
	"testing"

	"github.com/openvibely/openvibely/internal/agentlibrary"
	"github.com/openvibely/openvibely/internal/builtinskills"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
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

func TestSystemAgentMaintenancePreservesNamesakesAndCurrentIDs(t *testing.T) {
	env := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	namesake := &models.Agent{Name: "System: Memory Consolidator", Key: "personal", CreatedBy: models.AgentCreatedByUser}
	require.NoError(t, env.Agents.Create(ctx, namesake))
	curator := NewMemoryService(nil, nil, env.Agents, nil, nil, nil)
	library := NewAgentLibraryMaintenanceService(nil, nil, env.Agents)
	root := t.TempDir()
	require.NoError(t, builtinskills.SyncTo(root))
	library.SetAgentsRootPath(root)
	ids := map[string]string{}
	for range 2 {
		require.NoError(t, curator.EnsureGlobalAgents(ctx))
		require.NoError(t, library.EnsureGlobalAgents(ctx))
		for _, kind := range []string{models.AgentSystemKindMemoryCurator, models.AgentSystemKindSkillCurator, models.AgentSystemKindGoal} {
			agent, err := env.Agents.GetBySystemKind(ctx, kind)
			require.NoError(t, err)
			require.NotNil(t, agent)
			require.Equal(t, models.AgentStatusProtected, agent.GeneratedStatus)
			if previous, ok := ids[kind]; ok {
				require.Equal(t, previous, agent.ID)
			}
			ids[kind] = agent.ID
		}
	}
	got, err := env.Agents.GetByID(ctx, namesake.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Empty(t, got.SystemKind)
}
