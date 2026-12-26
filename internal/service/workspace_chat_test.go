package service

import (
	"context"
	"testing"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceChatCompactionIsPersonal(t *testing.T) {
	s := &LLMService{}
	for _, transport := range []string{"", "chat:project:" + models.AllProjectsID} {
		var previous string
		for _, user := range []string{"alice", "bob"} {
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: user})
			req := llmcontracts.AgentRequest{Ctx: ctx, ProjectID: models.AllProjectsID, Operation: llmcontracts.OperationStreaming, TransportScope: transport}
			scope, ok := s.compactionScopeForRequest(req)
			require.True(t, ok)
			require.Equal(t, "chat_project", scope.Type)
			require.Equal(t, models.AllProjectsID+":user:"+user, scope.ID)
			require.NotEqual(t, previous, scope.ID)
			previous = scope.ID
			req.TransportScope = "chat:project:" + scope.ID
			again, ok := s.compactionScopeForRequest(req)
			require.True(t, ok)
			require.Equal(t, scope, again)
		}
	}
}

// Provider switches use a personal checkpoint key but still query the physical
// workspace project, with the caller's principal retained for row filtering.
type workspaceHistoryStore struct {
	persistence.ExecutionStore
	project string
	user    string
	org     string
}

func (s *workspaceHistoryStore) ListChatHistoryBefore(ctx context.Context, project, before string, limit int) ([]models.Execution, error) {
	s.project = project
	p, _ := models.PrincipalFromContext(ctx)
	s.user = p.UserID
	s.org = p.OrgID
	return []models.Execution{{ID: "readable", Status: models.ExecCompleted, PromptSent: "Own question", Output: "Own answer"}}, nil
}

func TestWorkspaceChatProviderRecoveryRetainsUser(t *testing.T) {
	store := &workspaceHistoryStore{}
	svc := &LLMService{execRepo: store}
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: "alice", OrgID: "beta"})
	_, err := svc.recoverPortableProviderHistory(llmcontracts.AgentRequest{
		Ctx: ctx, ProjectID: models.AllProjectsID,
		TransportScope: "chat:project:" + models.WorkspaceChatScope(ctx, models.AllProjectsID),
		Agent:          models.LLMConfig{Provider: models.ProviderAnthropic},
		ChatHistory:    []models.Execution{{ID: "previous", ReplayMessages: []models.ExecutionReplayMessage{{TranscriptJSON: `{"responses_input":[{"type":"compaction","encrypted_content":"opaque"}]}`}}}},
	})
	require.NoError(t, err)
	require.Equal(t, models.AllProjectsID, store.project)
	require.Equal(t, "alice", store.user)
	require.Equal(t, "beta", store.org)
}

func TestWorkspaceChatCompactionPerOrganization(t *testing.T) {
	env := teststores.New(t)
	require.NoError(t, env.Fixtures.SeedOrganizationOwner(t.Context(), "beta", models.BootstrapUserID))
	repo := env.Stores.Executions
	svc := NewLLMService(nil, repo, nil, nil, nil, nil)
	agent := models.LLMConfig{ID: "astra-model", Provider: models.ProviderOpenAI, Model: "gpt-6-astra"}
	cases := []struct{ org, key, state string }{
		{models.DefaultOrgID, models.AllProjectsID + ":user:" + models.BootstrapUserID, `{"version":1,"model":"gpt-6-astra","request_effort":"medium"}`},
		{"beta", models.AllProjectsID + ":org:beta:user:" + models.BootstrapUserID, `{"version":1,"model":"gpt-6-astra","request_effort":"high"}`},
	}
	for _, tc := range cases {
		ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: tc.org})
		req := llmcontracts.AgentRequest{Ctx: ctx, ProjectID: models.AllProjectsID, Operation: llmcontracts.OperationStreaming, Agent: agent}
		scope, ok := svc.compactionScopeForRequest(req)
		require.True(t, ok)
		require.Equal(t, tc.key, scope.ID)
		require.Equal(t, "project", models.WorkspaceChatScope(ctx, "project"))
		require.NoError(t, repo.UpsertChatCompactionCheckpoint(ctx, models.ChatCompactionCheckpoint{
			ScopeType: scope.Type, ScopeID: scope.ID, ModelConfigID: agent.ID,
			CompatibilityKey: providerCompatibilityKey(agent), SourceExecutionID: "source",
			Summary: tc.org, Strategy: "local_summary",
		}))
		req.TransportScope = "chat:project:" + scope.ID
		svc.persistProviderSessionState(req, tc.state)
	}
	for _, tc := range cases {
		ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: tc.org})
		checkpoint, err := repo.GetChatCompactionCheckpoint(ctx, "chat_project", tc.key)
		require.NoError(t, err)
		require.NotNil(t, checkpoint)
		require.Equal(t, tc.org, checkpoint.Summary)
		require.Equal(t, tc.state, checkpoint.ProviderSessionStateJSON)
	}
}
