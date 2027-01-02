package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/pkg/channelcontext"
	"github.com/stretchr/testify/require"
)

func TestChannelContextSummaryReplacement(t *testing.T) {
	initial := channelcontext.With(t.Context(), `{"origin":"email","execution_source":"email","automatic_reply":true}`)
	manual := channelcontext.With(t.Context(), `{"origin":"email","execution_source":"web","automatic_reply":false}`)
	for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderOllama, models.ProviderGemini} {
		t.Run(string(provider), func(t *testing.T) {
			history := []models.Execution{
				{PromptSent: channelcontext.Text(initial), Status: models.ExecCompleted, ContextKind: "application"},
				{PromptSent: "review privately", Output: "done", Status: models.ExecCompleted},
			}
			req := llmcontracts.AgentRequest{Ctx: manual, Agent: models.LLMConfig{Provider: provider, ContextWindow: 200000}, DisableTools: true, WorkDir: t.TempDir(), ChatHistory: buildCompactedReplacementHistory(history, "summary")}
			before := calculateRequestBudget(req)
			plain := req
			plain.Ctx = t.Context()
			require.Equal(t, estimatedUTF8Tokens(channelcontext.Text(manual)), before.FixedTokens-calculateRequestBudget(plain).FixedTokens)
			req.ChatHistory = restoreCompactedApplicationContext(req, req.ChatHistory, history)
			after := calculateRequestBudget(req)
			require.InDelta(t, 0, after.TotalInputTokens()-before.TotalInputTokens(), 100)
			require.GreaterOrEqual(t, before.FixedTokens-after.FixedTokens, estimatedUTF8Tokens(channelcontext.Text(manual)))
			require.True(t, llmprompt.IsApplicationContext(channelcontext.Text(manual)))
			require.Equal(t, req.ChatHistory, restoreCompactedApplicationContext(req, req.ChatHistory))
			input, err := summaryHistoryInput(provider, req.ChatHistory)
			require.NoError(t, err)
			var count int
			for _, raw := range input {
				var msg struct{ Role, Content string }
				if json.Unmarshal(raw, &msg) == nil && strings.HasPrefix(msg.Content, channelcontext.Marker) {
					require.Equal(t, "user", msg.Role)
					require.Equal(t, channelcontext.Text(manual), msg.Content)
					count++
				}
			}
			require.Equal(t, 1, count)
			require.Equal(t, "review privately", req.ChatHistory[len(req.ChatHistory)-2].PromptSent)
		})
	}
}

func TestChannelContextExecutionSnapshot(t *testing.T) {
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	env := teststores.New(t)
	db := env.ChannelConnections
	manager := channel.NewManager(1, db)
	defer manager.Shutdown(ctx)
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(db, manager, db.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	c := channel.Connection{ID: "internal-key", Provider: "email", Account: "bot@example.invalid", Scope: "imap.example.invalid", DisplayName: "Support", OwnerKind: "organization", OwnerID: models.DefaultOrgID, CredentialRef: "channel_mailboxes", Enabled: true}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, "default", c.ID, true, true, 0))
	o, err := db.Resolve(ctx, "default", c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal, o.Sender, o.Conversation, o.Parent = models.BootstrapUserID, "alice@example.invalid", "alice@example.invalid", "<message@example.invalid>"
	o.EmailVerified, o.EmailSubject, o.TargetKind = true, "Deployment failure", "email"
	agent := models.LLMConfig{Name: "Fixture", Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodAPIKey, APIKey: "fixture", Model: "claude-sonnet-4-5-20250929", MaxTokens: 4096}
	require.NoError(t, env.LLMConfigs.Create(ctx, &agent))
	svc := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, nil, nil, env.Attachments)
	svc.SetChannelMessageRouter(r)
	var snapshots []string
	svc.providerAdapters = map[models.LLMProvider]ProviderAdapter{models.ProviderAnthropic: providerAdapterFunc(func(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
		require.NotContains(t, req.Message, channelcontext.Marker)
		snapshots = append(snapshots, channelcontext.Text(req.Ctx))
		return llmcontracts.AgentResult{Output: "done"}, nil
	})}
	for _, title := range []string{"Channel deployment", "Ordinary deployment"} {
		hasOrigin := title == "Channel deployment"
		task := models.Task{ProjectID: "default", Title: title, Prompt: "Review logs", Category: models.CategoryBacklog, Status: models.StatusPending}
		require.NoError(t, env.Tasks.CreateWithGoalAndCallback(ctx, &task, nil, func(tx persistence.Tx) error {
			if hasOrigin {
				return db.Remember(ctx, tx, "task", task.ID, o)
			}
			return nil
		}))
		_, err := svc.ExecuteTaskWithAgent(ctx, task, agent)
		require.NoError(t, err)
	}
	require.Len(t, snapshots, 2)
	require.Contains(t, snapshots[0], `"execution_source":"email"`)
	require.Contains(t, snapshots[0], `"sender":"alice@example.invalid"`)
	require.Contains(t, snapshots[0], `"connection":"Support"`)
	// There is no saved email session to thread an explicit reply.
	require.Contains(t, snapshots[0], `"original_conversation_available":false`)
	require.NotContains(t, snapshots[0], c.ID)
	require.NotContains(t, snapshots[0], o.Parent)
	require.Empty(t, snapshots[1])
}
