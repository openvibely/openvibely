package openai_compatible

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
	"github.com/stretchr/testify/require"
)

func TestManagedReasoningDetailsPersistBeforeToolAndRestore(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	env := teststores.New(t)
	execRepo := env.Stores.Executions
	task := &models.Task{ProjectID: "default", Title: "Managed reasoning replay", Category: models.CategoryChat, Status: models.StatusPending, Prompt: "read file"}
	require.NoError(t, env.Stores.Tasks.Create(ctx, task))
	agent, err := env.Stores.LLMConfigs.GetDefault(ctx)
	require.NoError(t, err)
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "read file"}
	require.NoError(t, execRepo.Create(ctx, execution))
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "true")
	t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://hosted.example")
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "workspace-test")
	cfg := models.LLMConfig{Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey, PresetSlug: "openvibely", BaseURL: "https://hosted.example/inference/v1", Model: "managed-model", Transport: "chat_completions"}
	adapter := New(execRepo, nil)
	client, finalize, err := adapter.client(ctx, cfg)
	require.NoError(t, err)
	details := `[{"type":"reasoning.text","index":0,"text":"Read file","signature":"signed-state","future":{"keep":true}},{"type":"reasoning.encrypted","index":1,"data":"opaque-state"}]`
	requests := 0
	client.SetHTTPClient(&http.Client{Transport: guestTestTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		require.Equal(t, "/inference/v1/chat/completions", r.URL.Path)
		require.Equal(t, "Bearer workspace-test", r.Header.Get("Authorization"))
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		if requests == 1 {
			body = "data: {\"choices\":[{\"delta\":{\"reasoning_details\":" + details + ",\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"inspect\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"
		} else {
			var request struct {
				Messages []struct {
					Role    string
					Details json.RawMessage `json:"reasoning_details"`
				}
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			found := false
			for _, m := range request.Messages {
				if len(m.Details) > 0 {
					require.JSONEq(t, details, string(m.Details))
					found = true
				}
			}
			require.True(t, found, "managed tool continuation lost reasoning")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	assertStored := func() {
		replay, err := execRepo.ReplayMessagesByExecutionIDs(ctx, []string{execution.ID})
		require.NoError(t, err)
		found := false
		for _, turn := range replay[execution.ID] {
			messages, err := openaiclient.DecodeCompletionsHistory(turn)
			require.NoError(t, err)
			for _, m := range messages {
				if len(m.ReasoningDetails) > 0 {
					raw, err := json.Marshal(m.ReasoningDetails)
					require.NoError(t, err)
					require.JSONEq(t, details, string(raw))
					found = true
				}
			}
		}
		require.True(t, found, "durable checkpoint lost reasoning")
	}
	_, err = client.SendCompletions(ctx, "read file", &openaiclient.CompletionsOptions{
		Model: cfg.Model, ManagedInference: true, SkipDefaultTools: true, FinalizeRequest: finalize,
		OnReplayChanged: adapter.replayChangesSaver(ctx, execution.ID),
		ExtraTools:      []openaiclient.ToolDefinition{{Name: "inspect", Type: "function", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ToolExecutor: func(context.Context, string, json.RawMessage) (string, bool, error) {
			assertStored()
			return "file contents", false, nil
		},
	})
	require.NoError(t, err)
	require.Equal(t, 2, requests)
	require.NoError(t, adapter.persistReasoningContent(ctx, execution.ID, cfg, client, nil))
	assertStored()
	require.NoError(t, execRepo.Complete(ctx, execution.ID, models.ExecCompleted, "done", "", 0, 0))
	history, err := execRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	replay, err := execRepo.ReplayMessagesByExecutionIDs(ctx, []string{execution.ID})
	require.NoError(t, err)
	history[0].ReplayMessages = replay[execution.ID]
	restored, err := New(execRepo, nil).prepareClientHistory(ctx, cfg, history)
	require.NoError(t, err)
	found := false
	for _, turn := range restored {
		for _, m := range turn.DecodedMessages() {
			if len(m.ReasoningDetails) > 0 {
				raw, err := json.Marshal(m.ReasoningDetails)
				require.NoError(t, err)
				require.JSONEq(t, details, string(raw))
				found = true
			}
		}
	}
	require.True(t, found, "adapter dropped reasoning on restore")
}
