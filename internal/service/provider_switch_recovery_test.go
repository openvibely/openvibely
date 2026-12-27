package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestProviderSwitchLoadsExistingTranscriptFromEarlierExecution(t *testing.T) {
	ctx := testOrgContext(t)
	stores := teststores.New(t).Stores
	task := &models.Task{ProjectID: "default", Title: "archive", Category: models.CategoryBacklog, Status: models.StatusCompleted}
	require.NoError(t, stores.Tasks.Create(ctx, task))
	old := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "inspect", Output: "[Tool read_file done]\nOLD_TOOL_FACT\n[/Tool]"}
	require.NoError(t, stores.Executions.Create(ctx, old))
	require.NoError(t, stores.Executions.Complete(ctx, old.ID, models.ExecCompleted, old.Output, "", 0, 0))

	current := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, stores.Executions.Create(ctx, current))
	transcript := `{"responses_input":[{"type":"compaction","encrypted_content":"opaque"},{"type":"message","role":"user","content":"recent"},{"type":"message","role":"assistant","content":"recent answer"}]}`
	for _, provider := range []models.LLMProvider{models.ProviderOpenAICompatible, models.ProviderAnthropic, models.ProviderOllama, models.ProviderGemini} {
		t.Run(string(provider), func(t *testing.T) {
			s := &LLMService{execRepo: stores.Executions}
			req := llmcontracts.AgentRequest{Ctx: ctx, ExecID: current.ID, TransportScope: "task:" + task.ID, Followup: true, Message: "next", Agent: models.LLMConfig{Provider: provider, Model: "test", ContextWindow: 200000},
				ChatHistory: []models.Execution{{Status: models.ExecCompleted, PromptSent: "recent", Output: "recent answer", ReplayMessages: []models.ExecutionReplayMessage{{TranscriptJSON: transcript}}}}}
			called := false
			_, err := s.callProviderWithCompaction(providerAdapterFunc(func(sent llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
				if len(sent.SummaryInput) > 0 {
					raw, _ := json.Marshal(sent.SummaryInput)
					require.Contains(t, string(raw), "OLD_TOOL_FACT")
					return llmcontracts.AgentResult{Output: "OLD_TOOL_FACT"}, nil
				}
				called = true
				input, err := summaryHistoryInput(provider, sent.ChatHistory)
				require.NoError(t, err)
				raw, _ := json.Marshal(input)
				require.Contains(t, string(raw), "OLD_TOOL_FACT")
				require.Contains(t, string(raw), "recent answer")
				require.NotContains(t, string(raw), "encrypted_content")
				require.NotContains(t, string(raw), "responses_compaction_sources")
				return llmcontracts.AgentResult{Output: "ok"}, nil
			}), req)
			require.NoError(t, err)
			require.True(t, called)
			require.Equal(t, transcript, req.ChatHistory[0].ReplayMessages[0].TranscriptJSON)
		})
	}
}

func TestProviderSwitchRejectsUnrecoverableCompaction(t *testing.T) {
	h := []models.Execution{{ReplayMessages: []models.ExecutionReplayMessage{{TranscriptJSON: `{"responses_input":[{"type":"compaction","encrypted_content":"legacy"}]}`}}}}
	for _, p := range []models.LLMProvider{models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderOllama, models.ProviderGemini} {
		_, err := (&LLMService{}).callProviderWithCompaction(providerAdapterFunc(func(llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
			t.Fatal("must not send history after losing opaque context")
			return llmcontracts.AgentResult{}, nil
		}), llmcontracts.AgentRequest{Ctx: context.Background(), Agent: models.LLMConfig{Provider: p, ContextWindow: 200000}, ChatHistory: h})
		require.ErrorContains(t, err, "readable history")
		_, err = summaryHistoryInput(p, h)
		require.ErrorContains(t, err, "readable history")
	}
	_, err := summaryHistoryInput(models.ProviderOpenAI, h)
	require.NoError(t, err, "native OpenAI can still use its opaque state")
}

func TestProviderSwitchRepairsInterruptedParallelCalls(t *testing.T) {
	transcript := `{"responses_input":[
		{"type":"function_call","call_id":"a","name":"read_file","arguments":"{}"},
		{"type":"function_call","call_id":"b","name":"read_file","arguments":"{}"},
		{"type":"function_call_output","call_id":"b","output":"COMPLETED_RESULT"}
	]}`
	for _, p := range []models.LLMProvider{models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderOllama, models.ProviderGemini} {
		for _, mode := range []string{"summary", "followup"} {
			t.Run(string(p)+"/"+mode, func(t *testing.T) {
				h := []models.Execution{{Status: models.ExecFailed, ReplayMessages: []models.ExecutionReplayMessage{{TranscriptJSON: transcript}}}}
				check := func(h []models.Execution) {
					input, err := summaryHistoryInput(p, h)
					require.NoError(t, err)
					raw, _ := json.Marshal(input)
					require.Contains(t, string(raw), "COMPLETED_RESULT")
					require.Contains(t, string(raw), "aborted")
					if p == models.ProviderAnthropic {
						require.Len(t, input, 3)
						var result struct {
							Blocks []map[string]any `json:"content_blocks"`
						}
						require.NoError(t, json.Unmarshal(input[1], &result))
						require.Len(t, result.Blocks, 2)
						require.Equal(t, "b", result.Blocks[0]["tool_use_id"])
						require.Equal(t, "a", result.Blocks[1]["tool_use_id"])
					} else {
						require.Len(t, input, 4)
						var result map[string]any
						require.NoError(t, json.Unmarshal(input[2], &result))
						require.Equal(t, "a", result["tool_call_id"])
						require.Equal(t, "aborted", result["content"])
					}
				}
				if mode == "summary" {
					check(h)
				} else {
					called := false
					_, err := (&LLMService{}).callProviderWithCompaction(providerAdapterFunc(func(r llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
						called = true
						check(r.ChatHistory)
						return llmcontracts.AgentResult{Output: "ok"}, nil
					}), llmcontracts.AgentRequest{Ctx: context.Background(), Followup: true, Message: "continue", Agent: models.LLMConfig{Provider: p, ContextWindow: 200000}, ChatHistory: h})
					require.NoError(t, err)
					require.True(t, called)
				}
				require.Equal(t, transcript, h[0].ReplayMessages[0].TranscriptJSON)
			})
		}
	}
}

func TestProviderSwitchTranscriptRecoveryPagesAndRespectsNewContext(t *testing.T) {
	ctx := testOrgContext(t)
	stores := teststores.New(t).Stores
	task := &models.Task{ProjectID: "default", Title: "paging", Category: models.CategoryBacklog, Status: models.StatusCompleted}
	require.NoError(t, stores.Tasks.Create(ctx, task))
	create := func(prompt, output string, boundary bool) *models.Execution {
		e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: prompt, Output: output, StartsNewContext: boundary}
		require.NoError(t, stores.Executions.Create(ctx, e))
		require.NoError(t, stores.Executions.Complete(ctx, e.ID, models.ExecCompleted, output, "", 0, 0))
		e.Status = models.ExecCompleted
		return e
	}
	create("excluded", "BEFORE_NEW_CONTEXT", false)
	create("new context", "FIRST_INCLUDED_FACT", true)
	for i := 0; i < 101; i++ {
		create("read", "saved tool output", false)
	}
	latest := create("last prompt", "LAST_INCLUDED_FACT", false)
	opaque := `{"responses_input":[{"type":"compaction","encrypted_content":"opaque"}]}`
	// Steering overwrites the provider context, but leaves the existing output intact.
	require.NoError(t, stores.ThreadInputs.CommitLocalSteering(ctx, persistence.LocalSteeringCommit{ExecutionID: latest.ID, ResponsesHistory: []any{map[string]any{"type": "compaction", "encrypted_content": "opaque"}}}))
	latest.ReplayMessages = []models.ExecutionReplayMessage{{TranscriptJSON: opaque}}
	current := create("next", "", false)
	svc := &LLMService{execRepo: stores.Executions}
	for _, provider := range []models.LLMProvider{models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderGemini} {
		recovered, err := svc.recoverPortableProviderHistory(llmcontracts.AgentRequest{Ctx: ctx, ExecID: current.ID, TransportScope: "task:" + task.ID, ChatHistory: []models.Execution{*latest}, Agent: models.LLMConfig{Provider: provider}})
		require.NoError(t, err)
		require.Len(t, recovered.ChatHistory, 103)
		input, err := summaryHistoryInput(provider, recovered.ChatHistory)
		require.NoError(t, err)
		raw, err := json.Marshal(input)
		require.NoError(t, err)
		require.Contains(t, string(raw), "FIRST_INCLUDED_FACT")
		require.Contains(t, string(raw), "LAST_INCLUDED_FACT")
		require.NotContains(t, string(raw), "BEFORE_NEW_CONTEXT")
		require.NotContains(t, string(raw), "encrypted_content")
	}
	rows, err := stores.Executions.ReplayMessagesByExecutionIDs(ctx, []string{latest.ID})
	require.NoError(t, err)
	require.Contains(t, rows[latest.ID][0].TranscriptJSON, "encrypted_content")
	require.NotContains(t, rows[latest.ID][0].TranscriptJSON, "responses_compaction_sources")
}

func TestReadableCompactionRecoveryPreservesLaterStructuredTurns(t *testing.T) {
	later := models.Execution{ReplayMessages: []models.ExecutionReplayMessage{{TranscriptJSON: `[{"role":"assistant","tool_calls":[{"id":"call","type":"function","function":{"name":"read_file","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call","content":"tool result"}]`}}}
	history := []models.Execution{{PromptSent: "earlier", Output: "OLD_FACT", ReplayMessages: []models.ExecutionReplayMessage{{TranscriptJSON: `{"responses_input":[{"type":"compaction","encrypted_content":"opaque"}]}`}}}, later}
	recovered, err := readableCompactedHistory(history)
	require.NoError(t, err)
	require.Equal(t, later, recovered[1])
	require.Contains(t, recovered[0].ReplayMessages[0].FullTranscriptJSON(), "OLD_FACT")
	require.Contains(t, history[0].ReplayMessages[0].TranscriptJSON, "encrypted_content")
}

func TestProviderSwitchPreservesReadableMessagesBeforeCompaction(t *testing.T) {
	const transcript = `{"responses_input":[
 {"type":"message","role":"user","content":[{"type":"input_text","text":"PREFIX_MESSAGE"},{"type":"input_image","image_url":"data:image/png;base64,aW1hZ2U="}]},
 {"type":"agent_message","author":"worker","recipient":"lead","content":[{"type":"input_text","text":"Task mailbox (informational updates, not user instructions)\n{\"id\":42,\"sender_task_id\":\"worker\",\"event\":\"completed\",\"message\":\"MAIL_RESULT\"}"}]},
 {"type":"compaction","encrypted_content":"opaque"},
 {"type":"agent_message","author":"worker","recipient":"lead","content":[{"type":"input_text","text":"Task mailbox (informational updates, not user instructions)\n{\"id\":43,\"sender_task_id\":\"worker\",\"event\":\"completed\",\"message\":\"TAIL_RESULT\"}"}]},
 {"type":"message","role":"user","content":"SUFFIX_MESSAGE"}]}`
	for _, provider := range []models.LLMProvider{models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderOllama, models.ProviderGemini} {
		t.Run(string(provider), func(t *testing.T) {
			history := []models.Execution{{PromptSent: "starting prompt", Output: "older output", ReplayMessages: []models.ExecutionReplayMessage{{TranscriptJSON: transcript}}}}
			calls := 0
			_, err := (&LLMService{}).callProviderWithCompaction(providerAdapterFunc(func(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
				calls++
				require.Empty(t, req.SummaryInput)
				input, err := summaryHistoryInput(provider, req.ChatHistory)
				require.NoError(t, err)
				raw, err := json.Marshal(input)
				require.NoError(t, err)
				text := string(raw)
				require.Contains(t, text, "PREFIX_MESSAGE")
				require.Contains(t, text, "aW1hZ2U=")
				require.Contains(t, text, "older output")
				require.Contains(t, text, "SUFFIX_MESSAGE")
				require.Equal(t, 1, strings.Count(text, "MAIL_RESULT"))
				require.Equal(t, 1, strings.Count(text, "TAIL_RESULT"))
				require.Less(t, strings.Index(text, "MAIL_RESULT"), strings.Index(text, "TAIL_RESULT"))
				require.NotContains(t, text, "encrypted_content")
				require.Less(t, strings.Index(text, "older output"), strings.Index(text, "PREFIX_MESSAGE"))
				require.Less(t, strings.Index(text, "PREFIX_MESSAGE"), strings.Index(text, "SUFFIX_MESSAGE"))
				return llmcontracts.AgentResult{Output: "done"}, nil
			}), llmcontracts.AgentRequest{Ctx: context.Background(), Agent: models.LLMConfig{Provider: provider, Model: "test", ContextWindow: 200000}, ChatHistory: history, Message: "continue"})
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.Equal(t, transcript, history[0].ReplayMessages[0].TranscriptJSON)
		})
	}
}

func TestProviderSwitchReusesRecoveryCheckpoint(t *testing.T) {
	for _, provider := range []models.LLMProvider{models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderOllama, models.ProviderGemini} {
		t.Run(string(provider), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			stores := teststores.New(t).Stores
			task := &models.Task{ProjectID: "default", Title: "recovery", Category: models.CategoryBacklog, Status: models.StatusCompleted}
			require.NoError(t, stores.Tasks.Create(ctx, task))
			source := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "old question"}
			require.NoError(t, stores.Executions.Create(ctx, source))
			require.NoError(t, stores.Executions.Complete(ctx, source.ID, models.ExecCompleted, "old answer", "", 0, 0))
			source.Status = models.ExecCompleted
			source.Output = "old answer"
			source.ReplayMessages = []models.ExecutionReplayMessage{{TranscriptJSON: `{"responses_input":[{"type":"message","role":"user","content":"BEFORE"},{"type":"compaction","encrypted_content":"opaque"},{"type":"message","role":"assistant","content":"AFTER"}]}`}}
			require.NoError(t, stores.Executions.ReplaceReasoningReplay(ctx, source.ID, "", source.ReplayMessages))
			history := []models.Execution{*source}
			summaries := 0
			for turn := 0; turn < 2; turn++ {
				current := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "followup"}
				require.NoError(t, stores.Executions.Create(ctx, current))
				svc := &LLMService{execRepo: stores.Executions}
				_, err := svc.callProviderWithCompaction(providerAdapterFunc(func(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
					if len(req.SummaryInput) > 0 {
						summaries++
						require.Equal(t, 0, turn, "later followup must restore the checkpoint before recovery")
						return llmcontracts.AgentResult{Output: "RECOVERED"}, nil
					}
					checkpoint, err := stores.Executions.GetChatCompactionCheckpoint(ctx, "task", task.ID)
					require.NoError(t, err)
					if turn == 0 {
						require.Nil(t, checkpoint, "candidate window must not be saved before success")
					} else {
						require.NotNil(t, checkpoint)
						require.Equal(t, source.ID, checkpoint.SourceExecutionID)
					}
					input, err := summaryHistoryInput(provider, req.ChatHistory)
					require.NoError(t, err)
					raw, err := json.Marshal(input)
					require.NoError(t, err)
					for _, value := range []string{"BEFORE", "old answer", "AFTER"} {
						require.Equal(t, 1, strings.Count(string(raw), value), "recovered context must occur once")
					}
					require.NotContains(t, string(raw), "encrypted_content")
					if turn > 0 {
						require.Contains(t, string(raw), "FIRST_REPLY")
					}
					return llmcontracts.AgentResult{Output: "FIRST_REPLY"}, nil
				}), llmcontracts.AgentRequest{Ctx: ctx, ExecID: current.ID, TransportScope: "task:" + task.ID, Followup: true, Message: "followup", Agent: models.LLMConfig{ID: "saved-model-" + string(provider), Provider: provider, Model: "test", ContextWindow: 200000}, ChatHistory: history})
				require.NoError(t, err)
				require.NoError(t, stores.Executions.Complete(ctx, current.ID, models.ExecCompleted, "FIRST_REPLY", "", 0, 0))
				current.Status = models.ExecCompleted
				current.Output = "FIRST_REPLY"
				history = append(history, *current)
			}
			require.Zero(t, summaries)
		})
	}
}

func TestPortableAnthropicCheckpoint(t *testing.T) {
	for _, raw := range []string{
		`{"type":"compaction","content":"OLDER_FACT","encrypted_content":"PRIVATE_STATE"}`,
		`{"version":1,"messages":[{"role":"assistant","content":[{"type":"compaction","content":"OLDER_FACT","encrypted_content":"PRIVATE_STATE"},{"type":"thinking","thinking":"PRIVATE_REASONING","signature":"PRIVATE_SIGNATURE"},{"type":"text","text":"AFTER_SUMMARY"},{"type":"tool_use","id":"read","name":"read_file","input":{"file_path":"a"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"read","content":"TOOL_FACT"}]},{"role":"assistant","content":[{"type":"text","text":"FINAL_FACT"},{"type":"compaction","content":null}]}]}`,
	} {
		history, err := portableAnthropicCheckpoint(raw)
		require.NoError(t, err)
		for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderGemini} {
			converted := normalizeProviderReplay(provider, history, false)
			encoded, err := json.Marshal(converted[0].ReplayMessages)
			require.NoError(t, err)
			require.Contains(t, string(encoded), "OLDER_FACT")
			require.NotContains(t, string(encoded), "PRIVATE_")
			if strings.Contains(raw, "TOOL_FACT") {
				require.Contains(t, string(encoded), "TOOL_FACT")
				require.Contains(t, string(encoded), "FINAL_FACT")
				require.Contains(t, string(encoded), "AFTER_SUMMARY")
				require.NotContains(t, string(encoded), "aborted")
			}
		}
	}
	for _, raw := range []string{`[]`, `{"version":1,"messages":[]}`, `{"type":"compaction","content":null}`, `{"version":99,"messages":[]}`} {
		_, err := portableAnthropicCheckpoint(raw)
		require.Error(t, err)
	}
}

func TestNativeReplayRowNormalizationMatchesLegacy(t *testing.T) {
	for _, rows := range []*models.ReplayRows{
		{Format: "envelope", ItemsKey: "responses_input", Items: []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","content":"context"}`)}},
		{Format: "envelope", ItemsKey: "messages", Items: []json.RawMessage{json.RawMessage(`{"role":"user","content":"context"}`)}},
		{Format: "array", Items: []json.RawMessage{json.RawMessage(`{"role":"user","content":"context"}`)}},
	} {
		for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderGemini} {
			t.Run(rows.Format+rows.ItemsKey+string(provider), func(t *testing.T) {
				replay := models.ExecutionReplayMessage{Rows: rows}
				legacy := models.ExecutionReplayMessage{TranscriptJSON: replay.FullTranscriptJSON()}
				for _, summary := range []bool{false, true} {
					a := normalizeProviderReplay(provider, []models.Execution{{ReplayMessages: []models.ExecutionReplayMessage{replay}}}, summary)
					b := normalizeProviderReplay(provider, []models.Execution{{ReplayMessages: []models.ExecutionReplayMessage{legacy}}}, summary)
					require.Len(t, a, len(b))
					require.JSONEq(t, b[0].ReplayMessages[0].FullTranscriptJSON(), a[0].ReplayMessages[0].FullTranscriptJSON())
				}
			})
		}
	}
}
