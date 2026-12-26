package service

import (
	"context"
	"encoding/json"
	"testing"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func checkpointProjectContext(t *testing.T, env *teststores.Env, id string) context.Context {
	t.Helper()
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.NoError(t, env.Fixtures.SeedProjects(ctx, []models.Project{{ID: id, Name: id}}))
	return ctx
}

// Portable checkpoint history must survive selecting a different saved model,
// including a different configuration for the same provider. Native state is
// deliberately absent: this test does not authorize replaying opaque state to
// an incompatible provider.
func TestPortableCheckpointAcrossSavedModelSelections(t *testing.T) {
	providers := []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderGemini}
	for _, strategy := range []string{"local_summary", "provider_recovery"} {
		for _, from := range providers {
			// Recovery checkpoints are created after leaving OpenAI, on the destination provider.
			if strategy == "provider_recovery" && from == models.ProviderOpenAI {
				continue
			}
			destinations := append([]models.LLMProvider{from}, providers...)
			for index, to := range destinations {
				name := string(from) + "_to_" + string(to)
				if index == 0 {
					name += "_same_config"
				} else {
					name += "_different_config"
				}
				t.Run(strategy+"/"+name, func(t *testing.T) {
					ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
					stores := teststores.New(t).Stores
					modelName := func(p models.LLMProvider) string {
						switch p {
						case models.ProviderOpenAI:
							return "gpt-5.3-codex"
						case models.ProviderGemini:
							return "gemini-3.8-flash"
						case models.ProviderAnthropic:
							return "claude-opus-5-5"
						default:
							return "test"
						}
					}
					sourceModel := models.LLMConfig{Name: "Source model", Provider: from, Model: modelName(from), ContextWindow: 200000}
					require.NoError(t, stores.LLMConfigs.Create(ctx, &sourceModel))
					require.NotEmpty(t, sourceModel.ID)
					targetModel := sourceModel
					if index != 0 {
						targetModel = models.LLMConfig{Name: "Destination model", Provider: to, Model: modelName(to), ContextWindow: 200000}
						require.NoError(t, stores.LLMConfigs.Create(ctx, &targetModel))
						require.NotEmpty(t, targetModel.ID)
						require.NotEqual(t, sourceModel.ID, targetModel.ID)
					}
					task := &models.Task{ProjectID: "default", Title: "checkpoint switch", Category: models.CategoryBacklog, Status: models.StatusCompleted}
					require.NoError(t, stores.Tasks.Create(ctx, task))
					old := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "SUPERSEDED_REQUEST"}
					require.NoError(t, stores.Executions.Create(ctx, old))
					require.NoError(t, stores.Executions.Complete(ctx, old.ID, models.ExecCompleted, "SUPERSEDED_ANSWER", "", 0, 0))
					old.Status, old.Output = models.ExecCompleted, "SUPERSEDED_ANSWER"
					current := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "NEW_FOLLOWUP"}
					require.NoError(t, stores.Executions.Create(ctx, current))
					req := llmcontracts.AgentRequest{Ctx: ctx, ExecID: current.ID, Followup: true, Operation: llmcontracts.OperationStreaming, TransportScope: "task:" + task.ID, Agent: sourceModel, ChatHistory: []models.Execution{*old}, Message: "NEW_FOLLOWUP"}
					svc := &LLMService{execRepo: stores.Executions}
					compacted := req
					compacted.ChatHistory = buildCompactedReplacementHistory(nil, "PORTABLE_SUMMARY")
					svc.persistCompactionCheckpoint(req, compacted, "PORTABLE_SUMMARY", strategy)
					checkpoint, err := stores.Executions.GetChatCompactionCheckpoint(ctx, "task", task.ID)
					require.NoError(t, err)
					require.NotNil(t, checkpoint)
					require.Equal(t, sourceModel.ID, checkpoint.ModelConfigID)
					require.Empty(t, checkpoint.ProviderStateJSON)
					req.Agent = targetModel
					// A fresh service forces checkpoint restoration from SQLite.
					svc = &LLMService{execRepo: stores.Executions}
					calls := 0
					_, err = svc.callProviderWithCompaction(providerAdapterFunc(func(actual llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
						calls++
						require.Empty(t, actual.SummaryInput, "a small portable checkpoint needs no new summary")
						input, e := summaryHistoryInput(to, actual.ChatHistory)
						require.NoError(t, e)
						raw, e := json.Marshal(input)
						require.NoError(t, e)
						require.Contains(t, string(raw), "PORTABLE_SUMMARY", "saved summary must reach the selected provider")
						require.NotContains(t, string(raw), "SUPERSEDED_ANSWER", "checkpoint must replace covered history")
						require.Equal(t, "NEW_FOLLOWUP", actual.Message)
						return llmcontracts.AgentResult{Output: "done"}, nil
					}), req)
					require.NoError(t, err)
					require.Equal(t, 1, calls)
				})
			}
		}
	}
}

func TestProviderSpecificCheckpointStillRequiresCompatibility(t *testing.T) {
	for _, field := range []string{"provider_state", "session_state"} {
		for _, change := range []string{"none", "config_id", "endpoint", "model", "provider"} {
			t.Run(field+"/"+change, func(t *testing.T) {
				env := teststores.New(t)
				stores := env.Stores
				ctx := checkpointProjectContext(t, env, "compatibility")
				source := models.LLMConfig{ID: "source-model", Provider: models.ProviderOpenAI, Model: "gpt-6-astra", BaseURL: "https://one.example/v1"}
				checkpoint := models.ChatCompactionCheckpoint{ScopeType: "chat_project", ScopeID: "compatibility", ModelConfigID: source.ID, CompatibilityKey: providerCompatibilityKey(source), History: buildCompactedReplacementHistory(nil, "NATIVE_CHECKPOINT_HISTORY")}
				if field == "provider_state" {
					checkpoint.ProviderStateJSON = `[{"type":"compaction","encrypted_content":"opaque"}]`
				} else {
					checkpoint.ProviderSessionStateJSON = `{"version":1,"model":"gpt-6-astra","request_effort":"medium","configured_effort":"high"}`
				}
				require.NoError(t, stores.Executions.UpsertChatCompactionCheckpoint(ctx, checkpoint))
				if field == "session_state" {
					require.NoError(t, stores.Executions.UpsertChatProviderSessionState(ctx, checkpoint))
				}
				target := source
				if change == "config_id" {
					target.ID = "other-model"
				}
				if change == "endpoint" {
					target.BaseURL = "https://two.example/v1"
				}
				if change == "model" {
					target.Model = "gpt-6-sol"
				}
				if change == "provider" {
					target.Provider = models.ProviderAnthropic
				}
				req := llmcontracts.AgentRequest{Ctx: ctx, TransportScope: "chat:project:compatibility", Agent: target, ChatHistory: []models.Execution{{PromptSent: "original"}}}
				svc := &LLMService{execRepo: stores.Executions}
				got := svc.restoreCompactionCheckpoint(req)
				if change != "none" {
					if field == "session_state" {
						require.Equal(t, checkpoint.History[0].PromptSent, got.ChatHistory[0].PromptSent)
					} else {
						require.Equal(t, req.ChatHistory, got.ChatHistory)
					}
					require.Empty(t, got.NativeState().FullTranscriptJSON())
					require.Empty(t, got.ProviderSessionStateJSON)
				} else {
					require.Equal(t, checkpoint.ProviderStateJSON, got.NativeState().FullTranscriptJSON())
					require.Equal(t, checkpoint.ProviderSessionStateJSON, got.ProviderSessionStateJSON)
					require.Equal(t, checkpoint.History[0].PromptSent, got.ChatHistory[0].PromptSent)
				}
				saved, err := stores.Executions.GetChatCompactionCheckpoint(ctx, "chat_project", "compatibility")
				require.NoError(t, err)
				require.Equal(t, checkpoint.ProviderSessionStateJSON, saved.ProviderSessionStateJSON, "restore must not mutate stored settings")

			})
		}
	}
}

func TestSessionSettingsUpdatePreservesPortableCheckpoint(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, switched := range []bool{false, true} {
			name := "readable"
			if native {
				name = "native"
			}
			if switched {
				name += "/switched"
			} else {
				name += "/same"
			}
			t.Run(name, func(t *testing.T) {
				env := teststores.New(t)
				stores := env.Stores
				ctx := checkpointProjectContext(t, env, "session-save")
				source := models.LLMConfig{ID: "previous", Provider: models.ProviderOpenAI, Model: "gpt-6-astra"}
				checkpoint := models.ChatCompactionCheckpoint{ScopeType: "chat_project", ScopeID: "session-save", ModelConfigID: source.ID, CompatibilityKey: providerCompatibilityKey(source), SourceExecutionID: "covered", Strategy: "local_summary", Summary: "KEEP_SUMMARY", History: buildCompactedReplacementHistory(nil, "KEEP_SUMMARY")}
				if native {
					checkpoint.ProviderStateJSON = `[{"type":"compaction","encrypted_content":"opaque"}]`
				}
				require.NoError(t, stores.Executions.UpsertChatCompactionCheckpoint(ctx, checkpoint))
				target := source
				if switched {
					target.ID = "new-config"
					target.Model = "gpt-6-sol"
				}
				svc := &LLMService{execRepo: stores.Executions}
				req := llmcontracts.AgentRequest{Ctx: ctx, TransportScope: "chat:project:session-save", Agent: target, ChatHistory: []models.Execution{{ID: "covered", PromptSent: "old"}, {ID: "newer", PromptSent: "AFTER_SUMMARY"}}}
				settings := `{"version":1,"model":"` + target.Model + `","request_effort":"high","configured_effort":"high"}`
				// This is the same persistence path invoked after a successful model call.
				svc.persistProviderSessionState(req, settings)
				saved, err := stores.Executions.GetChatCompactionCheckpoint(ctx, "chat_project", "session-save")
				require.NoError(t, err)
				require.Equal(t, target.ID, saved.ModelConfigID)
				require.Equal(t, settings, saved.ProviderSessionStateJSON)
				if native && switched {
					require.Empty(t, saved.ProviderStateJSON)
					require.Empty(t, saved.History)
					require.Empty(t, saved.SourceExecutionID)
				} else {
					require.Equal(t, checkpoint.History, saved.History)
					require.Equal(t, checkpoint.SourceExecutionID, saved.SourceExecutionID)
					require.Equal(t, checkpoint.Summary, saved.Summary)
					require.Equal(t, checkpoint.Strategy, saved.Strategy)
					require.Equal(t, checkpoint.ProviderStateJSON, saved.ProviderStateJSON)
					restored := svc.restoreCompactionCheckpoint(req)
					require.Equal(t, settings, restored.ProviderSessionStateJSON)
					var summaries int
					for _, message := range restored.ChatHistory {
						if message.ContextKind == "summary" {
							summaries++
							require.Contains(t, message.PromptSent, "KEEP_SUMMARY")
						}
						require.NotEqual(t, "old", message.PromptSent)
					}
					require.Equal(t, 1, summaries)
					require.Equal(t, "AFTER_SUMMARY", restored.ChatHistory[len(restored.ChatHistory)-1].PromptSent)
				}
			})
		}
	}
}

// Page chat uses orchestration prompts (Followup=false), but its persisted
// conversation task must own session state and summaries, even after restart.
func TestPageConversationCheckpointIsolation(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	stores := teststores.New(t).Stores
	agent := models.LLMConfig{ID: "page-model", Provider: models.ProviderOpenAI, Model: "test"}
	pageA := &models.Task{ProjectID: "default", Title: "Page A conversation", Category: models.CategoryPageChat, Status: models.StatusCompleted}
	pageB := &models.Task{ProjectID: "default", Title: "Page B conversation", Category: models.CategoryPageChat, Status: models.StatusCompleted}
	require.NoError(t, stores.Tasks.Create(ctx, pageA))
	require.NoError(t, stores.Tasks.Create(ctx, pageB))
	svc := &LLMService{execRepo: stores.Executions}
	requests := []llmcontracts.AgentRequest{
		{Ctx: ctx, ProjectID: "default", TransportScope: "task:" + pageA.ID, Agent: agent, Operation: llmcontracts.OperationStreaming},
		{Ctx: ctx, ProjectID: "default", TransportScope: "task:" + pageB.ID, Agent: agent, Operation: llmcontracts.OperationStreaming},
		{Ctx: ctx, ProjectID: "default", TransportScope: "chat:project:default", Agent: agent, Operation: llmcontracts.OperationStreaming},
	}
	for _, req := range requests {
		summary := "summary for " + req.TransportScope
		compacted := req
		compacted.ChatHistory = buildCompactedReplacementHistory(nil, summary)
		require.NoError(t, svc.persistCompactionCheckpoint(req, compacted, summary, "local_summary"))
		svc.persistProviderSessionState(req, `{"session":"`+req.TransportScope+`"}`)
	}
	// A new service instance restores exclusively from persisted checkpoint rows.
	restarted := &LLMService{execRepo: stores.Executions}
	for _, req := range requests {
		restored := restarted.restoreCompactionCheckpoint(req)
		require.Equal(t, `{"session":"`+req.TransportScope+`"}`, restored.ProviderSessionStateJSON)
		var summaries []string
		for _, row := range restored.ChatHistory {
			if row.ContextKind == "summary" {
				summaries = append(summaries, row.PromptSent)
			}
		}
		require.Len(t, summaries, 1)
		require.Contains(t, summaries[0], "summary for "+req.TransportScope)
	}
	fresh := requests[0]
	fresh.TransportScope = "task:new-page"
	restored := restarted.restoreCompactionCheckpoint(fresh)
	require.Empty(t, restored.ProviderSessionStateJSON)
	require.Empty(t, restored.ChatHistory)
}
