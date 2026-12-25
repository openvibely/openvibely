package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	anthropicclient "github.com/openvibely/openvibely/pkg/anthropic_client"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
	"github.com/stretchr/testify/require"
)

// No provider adapter is mocked: failures enter through HTTP responses and
// traverse serialization, parsing, conversation recovery and service fallback.
// Native success and terminal OpenAI in-turn failures are covered by the
// connected lifecycle tests. Successful summary cases also reload their saved
// checkpoint through a fresh service and send a second follow-up.
func TestCompactionServerSummaryMatrix(t *testing.T) {
	t.Run("http_error", func(t *testing.T) { runCompactionServerSummaryMatrix(t, false) })
	t.Run("litellm_sse_error", func(t *testing.T) { runCompactionServerSummaryMatrix(t, true) })
}

// Each image case submits one user attachment. Read it from the provider's wire format.
func compactionUserImage(body map[string]any) (string, []byte, error) {
	if contents, ok := body["contents"].([]any); ok {
		for _, item := range contents {
			message, _ := item.(map[string]any)
			if message["role"] != "user" {
				continue
			}
			parts, _ := message["parts"].([]any)
			for _, part := range parts {
				block, _ := part.(map[string]any)
				inline, _ := block["inlineData"].(map[string]any)
				media, _ := inline["mimeType"].(string)
				data, _ := inline["data"].(string)
				if !strings.HasPrefix(media, "image/") {
					continue
				}
				decoded, err := base64.StdEncoding.DecodeString(data)
				if err != nil || len(decoded) == 0 || http.DetectContentType(decoded) != media {
					return "", nil, fmt.Errorf("invalid Gemini image")
				}
				return media, decoded, nil
			}
		}
	}
	messages, ok := body["messages"].([]any)
	if !ok {
		messages, _ = body["input"].([]any)
	}
	for _, item := range messages {
		message, _ := item.(map[string]any)
		if message["role"] != "user" {
			continue
		}
		content, _ := message["content"].([]any)
		for _, part := range content {
			block, _ := part.(map[string]any)
			var media, data string
			switch block["type"] {
			case "image":
				source, _ := block["source"].(map[string]any)
				media, _ = source["media_type"].(string)
				data, _ = source["data"].(string)
			case "input_image", "image_url":
				url, ok := block["image_url"].(string)
				if !ok {
					ref, _ := block["image_url"].(map[string]any)
					url, _ = ref["url"].(string)
				}
				media, data, _ = strings.Cut(strings.TrimPrefix(url, "data:"), ";base64,")
			default:
				continue
			}
			decoded, err := base64.StdEncoding.DecodeString(data)
			if err != nil || len(decoded) == 0 || http.DetectContentType(decoded) != media || !strings.HasPrefix(media, "image/") {
				return "", nil, fmt.Errorf("invalid embedded user image (%q)", media)
			}
			return media, decoded, nil
		}
	}
	return "", nil, fmt.Errorf("missing user image block")
}

func runCompactionServerSummaryMatrix(t *testing.T, streamError bool) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderGemini} {
		if streamError && provider != models.ProviderOpenAICompatible {
			continue
		}
		for _, phase := range []string{"preturn", "inturn", "steering", "preturn_native_failure", "inturn_native_failure", "steering_native_failure"} {
			if strings.Contains(phase, "native") && (provider == models.ProviderOpenAICompatible || provider == models.ProviderGemini || (provider == models.ProviderOpenAI && !strings.HasPrefix(phase, "preturn"))) {
				continue
			}
			for _, media := range []string{"text", "image", "tool_image"} {
				for _, outcome := range []string{"success", "summary_overflow_once", "summary_overflow_exhausted", "authentication", "empty_summary", "continuation_overflow", "continuation_partial_failure", "transient_once", "transient_exhausted"} {
					// Retry exhaustion is independent of native fallback; exercise it in both summary entry points.
					if outcome == "transient_exhausted" && strings.Contains(phase, "native") {
						continue
					}
					t.Run(string(provider)+"/"+phase+"/"+media+"/"+outcome, func(t *testing.T) {
						stores := teststores.New(t).Stores
						task := &models.Task{ProjectID: "default", Title: "compaction fixture", Category: models.CategoryBacklog, Status: models.StatusCompleted}
						require.NoError(t, stores.Tasks.Create(context.Background(), task))
						exec := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "CURRENT_REQUEST_739"}

						dir := t.TempDir()
						file := filepath.Join(dir, "evidence.txt")
						require.NoError(t, os.WriteFile(file, []byte("TOOL_EVIDENCE_739"), 0600))
						var attachment models.Attachment
						if media != "text" {
							attachment = connectedImageAttachment(t, dir)
						}
						// A new preturn attachment is sent after summarization. Images
						// already consumed by an in-turn/native attempt are summarized.
						retainsAttachment := media == "image" && (phase == "preturn" || (phase == "preturn_native_failure" && provider == models.ProviderOpenAI))
						warmup := media == "tool_image" && strings.HasPrefix(phase, "preturn")
						warmupCalls := 0
						if media == "tool_image" {
							file = attachment.FilePath
						}
						var mu sync.Mutex
						var sentImage []byte
						var sentMedia string
						checkSavedImage := func(stage string, body map[string]any) {
							t.Helper()
							mediaType, data, err := compactionUserImage(body)
							if err != nil {
								t.Errorf("%s: %v", stage, err)
							} else if mediaType != sentMedia || !bytes.Equal(data, sentImage) {
								t.Errorf("%s changed the attached image", stage)
							}
						}
						var events []string
						summaries, generations, lastSummarySize := 0, 0, 0
						restarted := false
						restartCalls := 0
						handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							raw, err := io.ReadAll(r.Body)
							if err != nil {
								t.Error(err)
								http.Error(w, "read", 500)
								return
							}
							var body map[string]any
							if err = json.Unmarshal(raw, &body); err != nil {
								t.Error(err)
								http.Error(w, "json", 400)
								return
							}
							mu.Lock()
							defer mu.Unlock()
							if len(events) > 30 {
								t.Error("unbounded requests")
								http.Error(w, "stop", 401)
								return
							}
							text := string(raw)
							if warmup {
								warmupCalls++
								if warmupCalls == 1 {
									compactionServerToolReply(w, provider, file, "view_image")
								} else {
									if !strings.Contains(text, "image/png") {
										t.Error("warmup lost tool image")
									}
									compactionServerReply(w, provider, "OLDER_ANSWER", "")
								}
								return
							}
							if restarted {
								if !strings.Contains(text, "OLDER_STEER_739") {
									t.Error("reload lost retained steering omitted by summary")
								}
								if outcome == "continuation_partial_failure" && !strings.Contains(text, "POST_SUMMARY_PARTIAL") {
									t.Error("reload lost post-compaction partial answer")
								}
								restartCalls++
								if strings.Contains(text, "PRE_SUMMARY_ASSISTANT_TEXT") {
									t.Error("reload restored assistant text already covered by summary")
								}
								if strings.Contains(text, "PRECOMPACTION_UI_OUTPUT") {
									t.Error("reload used original execution output instead of empty continuation")
								}
								if strings.Contains(text, "read739") {
									t.Error("reload restored a tool exchange already covered by summary")
								}
								if strings.Contains(text, "OLDER_ANSWER") {
									t.Error("reload brought back history already covered by summary")
								}
								if outcome != "continuation_overflow" && outcome != "continuation_partial_failure" && !strings.Contains(text, "FINAL_739") {
									t.Error("reload lost the post-compaction answer")
								}
								if retainsAttachment {
									checkSavedImage("reload", body)
								}
								if !strings.Contains(text, "RECOVERED_739") || !strings.Contains(text, "NEXT_FOLLOWUP_739") {
									t.Error("restart lost saved summary or new prompt")
								}
								if strings.Contains(text, localContextCompactionInstruction) {
									t.Error("restart unexpectedly recompacted")
								}
								compactionServerReply(w, provider, "RESTART_FINAL_739", "")
								return
							}
							if strings.Contains(text, localContextCompactionInstruction) || strings.Contains(text, "CONTEXT CHECKPOINT COMPACTION") {
								events = append(events, "summary")
								summaries++
								if summaries == 1 && !strings.Contains(text, "OLDER_STEER_739") {
									t.Error("summary input lost older steering")
								}
								if summaries == 1 && (strings.HasPrefix(phase, "inturn") || strings.HasPrefix(phase, "steering")) && !strings.Contains(text, "PRE_SUMMARY_ASSISTANT_TEXT") {
									t.Error("summary missing pre-compaction assistant text")
								}
								key := "messages"
								if provider == models.ProviderOpenAI {
									key = "input"
								} else if provider == models.ProviderGemini {
									key = "contents"
								}
								items, _ := body[key].([]any)
								if summaries == 1 && strings.HasPrefix(phase, "steering") && !strings.Contains(text, "STEER_SUMMARY_739") {
									t.Error("summary lost steering")
								}
								if summaries == 1 && media == "image" && (strings.HasPrefix(phase, "inturn") || strings.HasPrefix(phase, "steering")) {
									checkSavedImage("summary", body)
								}
								if summaries == 1 && media == "tool_image" && !strings.Contains(text, "image/png") {
									t.Error("summary lost tool image")
								}
								if summaries == 1 && (strings.HasPrefix(phase, "inturn") || strings.HasPrefix(phase, "steering")) && media != "tool_image" {
									if !strings.Contains(text, "TOOL_EVIDENCE_739") {
										t.Error("summary lost completed tool result")
									}
								}
								summarySize := len(items)
								if provider == models.ProviderGemini {
									summarySize = 0
									for _, item := range items {
										row, _ := item.(map[string]any)
										parts, _ := row["parts"].([]any)
										summarySize += len(parts)
									}
								}
								if summaries > 1 && strings.HasPrefix(outcome, "summary_overflow") && summarySize >= lastSummarySize {
									t.Error("summary retry did not shrink")
								}
								lastSummarySize = summarySize
								if outcome == "summary_overflow_exhausted" || outcome == "summary_overflow_once" && summaries == 1 {
									compactionMatrixError(w, streamError, 400, "context_length_exceeded", "context length exceeded")
									return
								}
								if outcome == "authentication" {
									compactionMatrixError(w, streamError, 401, "authentication_error", "invalid API key")
									return
								}
								if outcome == "transient_exhausted" || outcome == "transient_once" && summaries == 1 {
									compactionMatrixError(w, streamError, 503, "server_error", "temporarily unavailable")
									return
								}
								answer := "RECOVERED_739: TOOL_EVIDENCE_739 already read"
								if strings.Contains(text, "STEER_SUMMARY_739") {
									answer += " STEER_SUMMARY_739"
								}
								if outcome == "empty_summary" {
									answer = ""
								}
								compactionServerReply(w, provider, answer, "")
								return
							}
							if phase == "preturn_native_failure" && summaries == 0 {
								events = append(events, "native_failure")
								compactionMatrixError(w, streamError, 400, "invalid_request_error", "context management failed")
								return
							}
							generations++
							if media == "image" && ((generations == 1 && summaries == 0) || retainsAttachment) {
								mediaType, data, err := compactionUserImage(body)
								if err != nil {
									t.Errorf("generation: %v", err)
								} else if sentImage == nil {
									sentMedia, sentImage = mediaType, data
								}
							}
							if (strings.HasPrefix(phase, "inturn") || strings.HasPrefix(phase, "steering")) && generations == 1 {
								events = append(events, "tool_call")
								tool := "read_file"
								if media == "tool_image" {
									tool = "view_image"
								}
								compactionServerToolReply(w, provider, file, tool, "PRE_SUMMARY_ASSISTANT_TEXT")
								return
							}
							if (strings.HasPrefix(phase, "inturn") || strings.HasPrefix(phase, "steering")) && generations == 2 {
								events = append(events, "tool_result_overflow")
								evidence := "TOOL_EVIDENCE_739"
								if media == "tool_image" {
									evidence = "image/png"
								}
								if !strings.Contains(text, evidence) {
									t.Error("tool did not execute before overflow")
								}
								if strings.HasSuffix(phase, "native_failure") {
									compactionMatrixError(w, streamError, 400, "invalid_request_error", "context management failed")
								} else {
									compactionMatrixError(w, streamError, 400, "context_length_exceeded", "context length exceeded")
								}
								return
							}
							events = append(events, "continuation")
							if !strings.Contains(text, "OLDER_STEER_739") {
								t.Error("continuation lost retained steering omitted by summary")
							}
							if strings.HasPrefix(phase, "steering") && !strings.Contains(text, "STEER_SUMMARY_739") {
								t.Error("continuation lost steering")
							}
							if !strings.Contains(text, "RECOVERED_739") {
								t.Error("continuation missing summary")
							}
							if strings.Count(text, "CURRENT_REQUEST_739") != 1 {
								t.Errorf("prompt missing or duplicated: count=%d", strings.Count(text, "CURRENT_REQUEST_739"))
							}
							if outcome == "continuation_partial_failure" {
								compactionServerPartialFailure(w, provider)
								return
							}
							if outcome == "continuation_overflow" {
								compactionMatrixError(w, streamError, 400, "context_length_exceeded", "context length exceeded")
								return
							}
							compactionServerReply(w, provider, "FINAL_739", "")
						})
						server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							if r.Header.Get("Upgrade") != "websocket" {
								handler.ServeHTTP(w, r)
								return
							}
							conn, err := websocket.Accept(w, r, nil)
							if err != nil {
								t.Error(err)
								return
							}
							defer conn.CloseNow()
							conn.SetReadLimit(16 << 20)
							for {
								_, data, err := conn.Read(r.Context())
								if err != nil {
									return
								}
								request := r.Clone(r.Context())
								request.Body = io.NopCloser(strings.NewReader(string(data)))
								rec := httptest.NewRecorder()
								handler.ServeHTTP(rec, request)
								if rec.Code >= 400 {
									var failure map[string]any
									_ = json.Unmarshal(rec.Body.Bytes(), &failure)
									failure["type"] = "error"
									failure["status"] = rec.Code
									encoded, _ := json.Marshal(failure)
									if conn.Write(r.Context(), websocket.MessageText, encoded) != nil {
										return
									}
									continue
								}
								for _, line := range strings.Split(rec.Body.String(), "\n") {
									if strings.HasPrefix(line, "data: ") {
										if conn.Write(r.Context(), websocket.MessageText, []byte(strings.TrimPrefix(line, "data: "))) != nil {
											return
										}
									}
								}
							}
						}))
						defer server.Close()
						oldAI, oldAnth := openaiclient.OpenAIAPIBaseURL, anthropicclient.AnthropicAPIHost
						openaiclient.OpenAIAPIBaseURL, anthropicclient.AnthropicAPIHost = server.URL+"/v1/", server.URL
						defer func() { openaiclient.OpenAIAPIBaseURL, anthropicclient.AnthropicAPIHost = oldAI, oldAnth }()
						model := "test"
						if provider == models.ProviderOpenAI {
							model = "gpt-5.3-codex"
						}
						if provider == models.ProviderAnthropic {
							model = "claude-opus-5-5"
						}
						if provider == models.ProviderGemini {
							model = "gemini-3.8-flash"
						}
						ctx, cancel := context.WithTimeout(persistence.WithMaintenanceOrg(compactionTestContext(), models.DefaultOrgID), 2*time.Minute)
						defer cancel()
						req := llmcontracts.AgentRequest{ProjectID: "default", ExecID: exec.ID, Ctx: ctx, Operation: llmcontracts.OperationStreaming, Followup: true, Message: "CURRENT_REQUEST_739", WorkDir: dir, DisableNativeCompaction: true, ChatHistory: []models.Execution{{PromptSent: "OLDER_REQUEST", Output: "OLDER_ANSWER", Status: models.ExecCompleted}}, Agent: models.LLMConfig{ID: "saved-model-" + string(provider), Provider: provider, Model: model, AuthMethod: models.AuthMethodAPIKey, APIKey: "test", BaseURL: server.URL + "/v1", PresetSlug: "vllm", ContextWindow: 200000, MaxTokens: 1000, DisableNativeCompaction: true}}
						if strings.Contains(phase, "native") {
							req.DisableNativeCompaction = false
							req.Agent.DisableNativeCompaction = false
						}
						if phase == "preturn_native_failure" {
							req.ForceNativeCompaction = true
							req.Agent.ForceNativeCompaction = true
						}
						if phase == "preturn" {
							req.ContextTokenEstimate = 190000
						}
						// Use real saved configuration IDs and persisted execution history.
						req.Agent.ID = ""
						req.Agent.Name = "fixture model"
						require.NoError(t, stores.LLMConfigs.Create(ctx, &req.Agent))
						oldExecution := models.Execution{TaskID: task.ID, AgentConfigID: req.Agent.ID, Status: models.ExecCompleted, PromptSent: "OLDER_REQUEST", Output: "OLDER_ANSWER"}
						require.NoError(t, stores.Executions.Create(ctx, &oldExecution))
						require.NoError(t, stores.Executions.Complete(ctx, oldExecution.ID, models.ExecCompleted, oldExecution.Output, "", 0, 0))
						require.NoError(t, stores.Executions.Create(ctx, exec))
						req.ExecID = exec.ID
						req.ChatHistory = []models.Execution{oldExecution}
						svc := NewLLMService(nil, stores.Executions, nil, nil, nil, stores.Attachments)
						configureGeminiCompactionServer(svc, server.URL)
						if warmup {
							seed := req
							seed.ExecID = oldExecution.ID
							seed.Message = oldExecution.PromptSent
							seed.ChatHistory = nil
							seed.ContextTokenEstimate = 0
							seed.DisableNativeCompaction = true
							seed.ForceNativeCompaction = false
							seed.Agent.DisableNativeCompaction = true
							seed.Agent.ForceNativeCompaction = false
							_, seedErr := svc.callProviderWithCompaction(svc.providerAdapters[provider], seed)
							require.NoError(t, seedErr)
							require.Equal(t, 2, warmupCalls)
							warmup = false
							replay, replayErr := stores.Executions.ReplayMessagesByExecutionIDs(ctx, []string{oldExecution.ID})
							require.NoError(t, replayErr)
							oldExecution.ReplayMessages = replay[oldExecution.ID]
							req.ChatHistory = []models.Execution{oldExecution}
						}

						// The summary deliberately omits this saved steering message.
						// Hydrate it from the database, as a real later turn does.
						replayRaw := ""
						if len(oldExecution.ReplayMessages) > 0 {
							replayRaw = oldExecution.ReplayMessages[len(oldExecution.ReplayMessages)-1].TranscriptJSON
						}
						replayRaw = compactionMatrixSavedSteering(t, provider, replayRaw)
						require.NoError(t, stores.Executions.ReplaceReasoningReplay(ctx, oldExecution.ID, "", []models.ExecutionReplayMessage{{TranscriptJSON: replayRaw}}))
						oldExecution.ReplayMessages = nil
						req.ChatHistory = []models.Execution{oldExecution}
						if media == "image" {
							req.Attachments = []models.Attachment{attachment}
						}
						claimed := false
						if strings.HasPrefix(phase, "steering") {
							req.Ctx = llmcontracts.WithSteeringCallback(req.Ctx, func(context.Context) (string, error) {
								if claimed {
									return "", nil
								}
								claimed = true
								return "STEER_SUMMARY_739", nil
							})
						}
						result, err := svc.callProviderWithCompaction(svc.providerAdapters[provider], req)
						expected := []string{}
						if phase == "preturn_native_failure" {
							expected = append(expected, "native_failure")
						}
						if strings.HasPrefix(phase, "inturn") || strings.HasPrefix(phase, "steering") {
							expected = append(expected, "tool_call", "tool_result_overflow")
						}
						for i := 0; i < summaries; i++ {
							expected = append(expected, "summary")
						}
						success := outcome == "success" || outcome == "summary_overflow_once" || outcome == "transient_once"
						if success || outcome == "continuation_overflow" || outcome == "continuation_partial_failure" {
							expected = append(expected, "continuation")
							if outcome == "continuation_partial_failure" {
								// The transport may retry an interrupted stream; each attempt emits text.
								require.LessOrEqual(t, len(events)-len(expected)+1, 7)
								for i := len(expected); i < len(events); i++ {
									expected = append(expected, "continuation")
								}
							}
						}
						require.Equal(t, expected, events)
						if success {
							require.NoError(t, err)
							require.Contains(t, result.Output, "FINAL_739")
						} else {
							require.Error(t, err)
						}
						require.NoError(t, ctx.Err(), "test must finish through application handling, not deadline")
						switch outcome {
						case "summary_overflow_once", "transient_once":
							require.Equal(t, 2, summaries)
						case "transient_exhausted":
							require.Equal(t, 7, summaries, "initial request plus six client retries; no service retry")
						case "summary_overflow_exhausted":
							require.Greater(t, summaries, 1)
						default:
							require.Equal(t, 1, summaries)
						}
						if success || outcome == "continuation_overflow" || outcome == "continuation_partial_failure" {
							status := models.ExecCompleted
							savedOutput := result.Output
							if !success {
								status = models.ExecFailed
								if provider == models.ProviderOpenAICompatible && !strings.HasPrefix(phase, "preturn") && outcome != "continuation_partial_failure" {
									savedOutput = "PRECOMPACTION_UI_OUTPUT"
								}
							}
							require.NoError(t, stores.Executions.Complete(ctx, exec.ID, status, savedOutput, "", 0, 0))
							beforeReload, readErr := stores.Executions.GetByID(ctx, exec.ID)
							require.NoError(t, readErr)
							if outcome == "continuation_partial_failure" {
								require.Contains(t, beforeReload.Output, "POST_SUMMARY_PARTIAL")
							}
							if !strings.HasPrefix(phase, "preturn") && savedOutput != "PRECOMPACTION_UI_OUTPUT" {
								require.Contains(t, beforeReload.Output, "PRE_SUMMARY_ASSISTANT_TEXT")
							}
							checkpoint, checkpointErr := stores.Executions.GetChatCompactionCheckpoint(ctx, "task", task.ID)
							require.NoError(t, checkpointErr)
							require.NotNil(t, checkpoint)
							if !strings.HasPrefix(phase, "preturn") {
								require.Equal(t, exec.ID, checkpoint.SourceExecutionID, "in-turn summary must cover the active execution")
								require.Equal(t, "local_summary_inflight", checkpoint.Strategy)
							}
							history, historyErr := stores.Executions.ListByTaskChronological(ctx, task.ID)
							require.NoError(t, historyErr)
							next := models.Execution{TaskID: task.ID, AgentConfigID: req.Agent.ID, Status: models.ExecRunning, PromptSent: "NEXT_FOLLOWUP_739"}
							require.NoError(t, stores.Executions.Create(ctx, &next))
							mu.Lock()
							restarted = true
							mu.Unlock()
							req.ExecID = next.ID
							req.Message = next.PromptSent
							req.ChatHistory = history
							req.ContextTokenEstimate = 0
							req.Attachments = nil
							req.ForceNativeCompaction = false
							req.Agent.ForceNativeCompaction = false
							fresh := NewLLMService(nil, stores.Executions, nil, nil, nil, nil)
							configureGeminiCompactionServer(fresh, server.URL)
							nextResult, nextErr := fresh.callProviderWithCompaction(fresh.providerAdapters[provider], req)
							require.NoError(t, nextErr)
							require.Contains(t, nextResult.Output, "RESTART_FINAL_739")
							require.Equal(t, 1, restartCalls)
							afterReload, readErr := stores.Executions.GetByID(ctx, exec.ID)
							require.NoError(t, readErr)
							require.Equal(t, beforeReload.Output, afterReload.Output, "restoration must not change saved UI output")
							if savedOutput == "PRECOMPACTION_UI_OUTPUT" {
								saved, readErr := stores.Executions.GetByID(ctx, exec.ID)
								require.NoError(t, readErr)
								require.Equal(t, savedOutput, saved.Output, "UI output must remain saved")
							}
						} else {
							saved, readErr := stores.Executions.GetByID(ctx, oldExecution.ID)
							require.NoError(t, readErr)
							require.Equal(t, "OLDER_ANSWER", saved.Output, "failure must preserve original history")
						}
					})
				}
			}
		}
	}
}

// Exercise the same recovery assertions with LiteLLM errors inside HTTP 200
// streams. Native providers continue using their original HTTP fixtures.
func compactionMatrixError(w http.ResponseWriter, streamError bool, status int, kind, message string) {
	if !streamError {
		compactionServerError(w, status, kind, message)
		return
	}
	exception := "BadRequestError"
	switch status {
	case 401:
		exception = "AuthenticationError"
	case 503:
		exception = "ServiceUnavailableError"
	}
	if kind == "context_length_exceeded" {
		exception = "ContextWindowExceededError"
	}
	w.Header().Set("Content-Type", "text/event-stream")
	frame, _ := json.Marshal(map[string]any{"error": map[string]any{"message": "litellm." + exception + ": " + message, "type": "invalid_request_error", "code": fmt.Sprint(status)}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
}

func compactionServerError(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": kind, "code": kind, "message": message}})
}

func compactionServerReply(w http.ResponseWriter, provider models.LLMProvider, text, file string) {
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(v any) { b, _ := json.Marshal(v); fmt.Fprintf(w, "data: %s\n\n", b) }
	args, _ := json.Marshal(map[string]string{"file_path": file})
	switch provider {
	case models.ProviderOpenAI:
		var items []any
		if file != "" && text != "" {
			emit(map[string]any{"type": "response.output_text.delta", "delta": text})
			prefix := map[string]any{"type": "message", "id": "before739", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text}}}
			items = append(items, prefix)
			emit(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": prefix})
		}
		var item map[string]any
		if file != "" {
			item = map[string]any{"type": "function_call", "id": "fc_read", "call_id": "read739", "name": "read_file", "arguments": string(args)}
		} else {
			item = map[string]any{"type": "message", "id": "msg739", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text}}}
		}
		emit(map[string]any{"type": "response.output_item.done", "output_index": len(items), "item": item})
		items = append(items, item)
		emit(map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp739", "status": "completed", "output": items, "usage": map[string]int{"input_tokens": 20, "output_tokens": 5}}})
	case models.ProviderGemini:
		parts := []any{}
		if text != "" {
			parts = append(parts, map[string]any{"text": text})
		}
		if file != "" {
			parts = append(parts, map[string]any{"functionCall": map[string]any{"id": "read739", "name": "read_file", "args": json.RawMessage(args)}})
		}
		emit(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": parts}, "finishReason": "STOP"}}, "usageMetadata": map[string]int{"promptTokenCount": 20, "candidatesTokenCount": 5, "totalTokenCount": 25}})
	case models.ProviderAnthropic:
		index := 0
		emit(map[string]any{"type": "message_start", "message": map[string]any{"id": "msg739", "usage": map[string]int{"input_tokens": 20}}})
		if file != "" && text != "" {
			emit(map[string]any{"type": "content_block_start", "index": index, "content_block": map[string]any{"type": "text", "text": ""}})
			emit(map[string]any{"type": "content_block_delta", "index": index, "delta": map[string]any{"type": "text_delta", "text": text}})
			emit(map[string]any{"type": "content_block_stop", "index": index})
			index++
		}
		block := map[string]any{"type": "text", "text": ""}
		delta := map[string]any{"type": "text_delta", "text": text}
		stop := "end_turn"
		if file != "" {
			block = map[string]any{"type": "tool_use", "id": "read739", "name": "read_file", "input": map[string]any{}}
			delta = map[string]any{"type": "input_json_delta", "partial_json": string(args)}
			stop = "tool_use"
		}
		emit(map[string]any{"type": "content_block_start", "index": index, "content_block": block})
		emit(map[string]any{"type": "content_block_delta", "index": index, "delta": delta})
		emit(map[string]any{"type": "content_block_stop", "index": index})
		emit(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 5}})
		emit(map[string]any{"type": "message_stop"})
	default:
		delta := map[string]any{"content": text}
		stop := "stop"
		if file != "" {
			delta = map[string]any{"content": text, "tool_calls": []any{map[string]any{"index": 0, "id": "read739", "type": "function", "function": map[string]any{"name": "read_file", "arguments": string(args)}}}}
			stop = "tool_calls"
		}
		emit(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": stop}}})
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
}

func compactionServerToolReply(w http.ResponseWriter, provider models.LLMProvider, file, tool string, text ...string) {
	rec := httptest.NewRecorder()
	prefix := ""
	if len(text) > 0 {
		prefix = text[0]
	}
	compactionServerReply(rec, provider, prefix, file)
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, strings.ReplaceAll(rec.Body.String(), `"name":"read_file"`, `"name":"`+tool+`"`))
}

// Deliver answer text, then fail before a completed assistant message exists.
func compactionServerPartialFailure(w http.ResponseWriter, provider models.LLMProvider) {
	w.Header().Set("Content-Type", "text/event-stream")
	var events []any
	switch provider {
	case models.ProviderOpenAI:
		events = []any{map[string]any{"type": "response.output_text.delta", "delta": "POST_SUMMARY_PARTIAL"}, map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "code": "invalid_request_error", "message": "nonretryable failure"}}}
	case models.ProviderGemini:
		events = []any{map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "POST_SUMMARY_PARTIAL"}}}}}}}
	case models.ProviderAnthropic:
		events = []any{
			map[string]any{"type": "message_start", "message": map[string]any{"id": "partial"}},
			map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}},
			map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "POST_SUMMARY_PARTIAL"}},
			map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "message": "nonretryable failure"}},
		}
	default:
		// EOF without a finish_reason/[DONE] models a dropped connection.
		events = []any{map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "POST_SUMMARY_PARTIAL"}}}}}
	}
	for _, event := range events {
		raw, _ := json.Marshal(event)
		fmt.Fprintf(w, "data: %s\n\n", raw)
	}
}

func compactionMatrixSavedSteering(t *testing.T, provider models.LLMProvider, raw string) string {
	t.Helper()
	var envelope map[string]any
	var messages []any
	key := ""
	if provider == models.ProviderOpenAI {
		key = "responses_input"
	} else if provider == models.ProviderAnthropic {
		key = "messages"
	} else if provider == models.ProviderGemini {
		key = "contents"
	}
	if raw != "" {
		if key != "" {
			require.NoError(t, json.Unmarshal([]byte(raw), &envelope))
			messages, _ = envelope[key].([]any)
		} else {
			require.NoError(t, json.Unmarshal([]byte(raw), &messages))
		}
	}
	if len(messages) == 0 {
		messages = []any{map[string]any{"role": "user", "content": "OLDER_REQUEST"}, map[string]any{"role": "assistant", "content": "OLDER_ANSWER"}}
	}
	if provider == models.ProviderGemini && raw == "" {
		messages = []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "OLDER_REQUEST"}}}, map[string]any{"role": "model", "parts": []any{map[string]any{"text": "OLDER_ANSWER"}}}}
	}
	steer := map[string]any{"role": "user", "content": "OLDER_STEER_739"}
	if provider == models.ProviderAnthropic {
		delete(steer, "content")
		steer["content_blocks"] = []any{map[string]any{"type": "text", "text": "OLDER_STEER_739"}}
	}
	if provider == models.ProviderGemini {
		delete(steer, "content")
		steer["parts"] = []any{map[string]any{"text": "OLDER_STEER_739"}}
	}
	messages = append(messages, steer)
	var value any = messages
	if key != "" {
		if envelope == nil {
			envelope = map[string]any{}
		}
		envelope[key] = messages
		value = envelope
	}
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return string(encoded)
}
