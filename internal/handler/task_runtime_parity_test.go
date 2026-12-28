package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/openvibely/openvibely/internal/service"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/chatcontrol"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

// Exercise the production initial-run builder, including its application handler
// provider, through a real provider request. Compare against the follow-up policy.
func TestInitialTaskRuntimeMatchesFollowupPolicy(t *testing.T) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	h, _, configs := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	project := createProject(t, h, "Runtime parity")
	foreignProject := createProject(t, h, "Foreign runtime")
	foreign := createTask(t, h, foreignProject.ID, "Foreign", func(task *models.Task) { task.Category = models.CategoryBacklog })
	recipient := createTask(t, h, project.ID, "Recipient", func(task *models.Task) { task.Status = models.StatusRunning })
	var names []string
	var results []string
	var mu sync.Mutex
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var request struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		if calls == 1 {
			for _, tool := range request.Tools {
				names = append(names, tool.Function.Name)
			}
			var tools []map[string]any
			for i, call := range []struct{ name, args string }{
				{"list_capabilities", `{}`},
				{"view_task_thread", `{"task_id":"current"}`},
				{"view_swarm", `{"task_id":"current"}`},
				{"send_to_task", fmt.Sprintf(`{"task_id":%q,"message":"must not send"}`, foreign.ID)},
				{"send_to_task", fmt.Sprintf(`{"task_id":%q,"message":"queued from initial task"}`, recipient.ID)},
			} {
				tools = append(tools, map[string]any{"index": i, "id": fmt.Sprintf("call_%d", i), "type": "function", "function": map[string]any{"name": call.name, "arguments": call.args}})
			}
			payload, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": tools}, "finish_reason": "tool_calls"}}})
			require.NoError(t, err)
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
			return
		}
		for _, message := range request.Messages {
			if message.Role == "tool" {
				results = append(results, message.Content)
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	agent := createAgent(t, configs, func(config *models.LLMConfig) {
		config.Provider = models.ProviderOpenAICompatible
		config.Model = "fixture/model"
		config.AuthMethod = models.AuthMethodAPIKey
		config.APIKey = "test-key"
		config.BaseURL = server.URL + "/v1/"
		config.PresetSlug = "vllm"
		config.Transport = "chat_completions"
	})
	task := createTask(t, h, project.ID, "Initial runtime", func(task *models.Task) {
		task.Category = models.CategoryBacklog
		task.AgentID = &agent.ID
		task.SwarmRole = models.SwarmRoleParent
		task.SwarmStatus = "planning"
	})
	// Match the normal initial-run lifecycle without submitting to the worker.
	// Runtime tool lookups recover executions whose owning task is inactive.
	require.NoError(t, h.taskRepo.UpdateCategory(ctx, task.ID, models.CategoryActive))
	task.Category = models.CategoryActive
	_, err := h.llmSvc.ExecuteTaskWithAgent(ctx, *task, *agent)
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 2, calls)
	for _, name := range names {
		if chatcontrol.Get(name) != nil {
			require.True(t, chatcontrol.TaskToolNames("")[name], name)
		}
	}
	for name := range taskThreadAllowedRuntimeToolNames(nil) {
		require.Contains(t, names, name)
	}
	require.Len(t, results, 5)
	require.Contains(t, results[4], `"ok":true`)
	for name := range chatcontrol.TaskToolNames("") {
		require.Contains(t, results[0], name)
	}
	require.Contains(t, results[1], task.Title)
	require.Contains(t, results[2], task.ID)
	require.NotContains(t, results[3], `"ok":true`)
	for _, name := range []string{"create_swarm_task", "merge_task", "mark_task_goal_achieved", "report_task_goal_blocked", "request_user_input"} {
		require.NotContains(t, names, name)
		require.NotContains(t, results[0], name)
	}
	inputs, err := h.threadInputRepo.ListPendingForTask(ctx, foreign.ID)
	require.NoError(t, err)
	require.Empty(t, inputs)
	inputs, err = h.threadInputRepo.ListPendingForTask(ctx, recipient.ID)
	require.NoError(t, err)
	require.Len(t, inputs, 1)
	require.Equal(t, "queued from initial task", inputs[0].Content)
}

func TestTaskFollowupAppliesSharedAuditorPolicy(t *testing.T) {
	h, _, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	project := createProject(t, h, "Auditor policy")
	task := createTask(t, h, project.ID, "Auditor", func(task *models.Task) {
		task.Category = models.CategoryBacklog
		task.CreatedVia = "automation:loop:auditor"
	})
	defs := filterTaskThreadRuntimeToolDefs(chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, true), nil, false)
	rt := h.buildStreamingResponseActionRuntime(ctx, streamingResponseParams{ProjectID: project.ID, TaskID: task.ID, IsTaskFollowup: true}, nil, defs, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
	capabilities, handled, isErr, err := rt.Executor(ctx, "list_capabilities", json.RawMessage(`{}`))
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, isErr)
	for name := range chatcontrol.TaskToolNames("") {
		if chatcontrol.TaskToolNames(task.CreatedVia)[name] {
			continue
		}
		require.False(t, rt.HasDefinition(name), name)
		require.NotContains(t, capabilities, "- "+name+" ")
		_, handled, _, _ := rt.Executor(ctx, name, json.RawMessage(`{}`))
		require.False(t, handled, name)
	}
}

func TestTaskFollowupCombinedRuntimeCannotRestoreAuditorTools(t *testing.T) {
	h, _, _ := setupTestHandler(t)
	project := createProject(t, h, "Combined auditor policy")
	task := createTask(t, h, project.ID, "Auditor", func(task *models.Task) {
		task.Category = models.CategoryBacklog
		task.CreatedVia = "automation:loop:auditor"
	})
	for _, source := range []string{"channel", "context"} {
		t.Run(source, func(t *testing.T) {
			ctx := targetOwnerContext(t)
			calls := []string{}
			injected := &llmcontracts.RuntimeTools{
				Definitions: chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceX, true),
				Executor: func(_ context.Context, name string, _ json.RawMessage) (string, bool, bool, error) {
					calls = append(calls, name)
					return "injected", true, false, nil
				},
			}
			params := streamingResponseParams{ProjectID: project.ID, TaskID: task.ID, IsTaskFollowup: true}
			if source == "channel" {
				params.RuntimeTools = injected
			} else {
				ctx = llmcontracts.WithRuntimeTools(ctx, injected)
			}
			defs := filterTaskThreadRuntimeToolDefs(chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceX, true), nil, false)
			rt := h.buildStreamingResponseActionRuntime(ctx, params, nil, defs, models.ChatModeOrchestrate, chatcontrol.SurfaceX)
			capabilities, handled, isErr, err := rt.Executor(ctx, "list_capabilities", json.RawMessage(`{}`))
			require.NoError(t, err)
			require.True(t, handled)
			require.False(t, isErr)
			require.Contains(t, capabilities, "list_tasks")
			for name := range chatcontrol.TaskToolNames("") {
				if chatcontrol.TaskToolNames(task.CreatedVia)[name] {
					continue
				}
				require.False(t, rt.HasDefinition(name), name)
				require.NotContains(t, capabilities, "- "+name+" ")
				_, handled, _, _ := rt.Executor(ctx, name, json.RawMessage(`{}`))
				require.False(t, handled, name)
			}
			require.Empty(t, calls)
			out, handled, isErr, err := rt.Executor(ctx, "list_tasks", json.RawMessage(`{}`))
			require.NoError(t, err)
			require.True(t, handled)
			require.False(t, isErr)
			require.Equal(t, "injected", out)
		})
	}
}

func TestDynamicSwarmScopedMessaging(t *testing.T) {
	h, _, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	project := createProject(t, h, "Scoped messaging")
	running := func(task *models.Task) { task.Status = models.StatusRunning; task.Category = models.CategoryActive }
	lead := createTask(t, h, project.ID, "Lead", running)
	other := createTask(t, h, project.ID, "Standalone", running)
	child := func(task *models.Task) {
		running(task)
		task.SwarmStatus = models.DynamicSwarm
		task.SwarmRole = models.SwarmRoleWorker
		task.ParentTaskID = &lead.ID
	}
	sender := createTask(t, h, project.ID, "Sender", child)
	recipient := createTask(t, h, project.ID, "Recipient", child)
	defs := filterTaskThreadRuntimeToolDefs(chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, true), nil, false)
	missing := h.buildStreamingResponseActionRuntime(ctx, streamingResponseParams{ProjectID: project.ID, TaskID: "missing", IsTaskFollowup: true}, nil, defs, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
	require.False(t, missing.HasDefinition("cancel_task"))
	for _, rt := range []*llmcontracts.RuntimeTools{h.llmSvc.TaskActionRuntimeTools(ctx, *sender), h.buildStreamingResponseActionRuntime(ctx, streamingResponseParams{ProjectID: project.ID, TaskID: sender.ID, Task: sender, IsTaskFollowup: true}, nil, defs, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)} {
		require.False(t, rt.HasDefinition("create_task"))
		require.True(t, rt.HasDefinition("send_to_task"))
		send := func(id string) (string, bool, bool, error) {
			return rt.Executor(ctx, "send_to_task", json.RawMessage(fmt.Sprintf(`{"task_id":%q,"message":"update"}`, id)))
		}
		_, _, bad, err := send(other.ID)
		require.Error(t, err)
		require.True(t, bad)
		out, handled, bad, err := send(recipient.ID)
		require.NoError(t, err)
		require.True(t, handled)
		require.False(t, bad, out)
	}
	items, err := h.threadInputRepo.ListPendingForTask(ctx, recipient.ID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Equal(t, "task:"+sender.ID, items[0].OriginAgent)
	h.llmSvc.SetThreadInputRepo(h.threadInputRepo)
	receiver := h.llmSvc.TaskActionRuntimeTools(ctx, *recipient)
	out, _, bad, err := receiver.Executor(ctx, "wait_for_task", json.RawMessage(fmt.Sprintf(`{"task_id":%q,"timeout_ms":10}`, sender.ID)))
	require.NoError(t, err)
	require.False(t, bad)
	require.Contains(t, out, "timeout")
	senderRT := h.llmSvc.TaskActionRuntimeTools(ctx, *sender)
	_, _, _, err = senderRT.Executor(ctx, "send_to_task", json.RawMessage(fmt.Sprintf(`{"task_id":%q,"mode":"message","message":"mailbox only"}`, recipient.ID)))
	require.NoError(t, err)
	out, _, bad, err = receiver.Executor(ctx, "wait_for_task", json.RawMessage(fmt.Sprintf(`{"task_id":%q}`, sender.ID)))
	require.NoError(t, err)
	require.False(t, bad)
	require.Contains(t, out, `"event":"message"`)
	require.NotContains(t, out, "mailbox only")
	delivery, err := h.llmSvc.WithTaskMailbox(ctx, recipient.ID)
	require.NoError(t, err)
	require.Contains(t, llmcontracts.MailboxFromContext(delivery).Initial[0].Text, "mailbox only")
	require.NoError(t, service.AcknowledgeTaskMail(delivery))
	delivery, err = h.llmSvc.WithTaskMailbox(ctx, recipient.ID)
	require.NoError(t, err)
	require.Empty(t, llmcontracts.MailboxFromContext(delivery).Initial)
	items, err = h.threadInputRepo.ListPendingForTask(ctx, recipient.ID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Contains(t, out, sender.ID)
}

// A lead and a worker each keep their own slot during the tool round trip
// through provider, task admission, shared checkout and finalization together.
func TestDynamicSwarmTwoSlotRoundTrip(t *testing.T) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	h, _, configs := setupTestHandler(t)
	ctx, cancel := context.WithTimeout(targetOwnerContext(t), 20*time.Second)
	defer cancel()
	h.worktreeSvc = service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo)
	h.llmSvc.SetWorktreeService(h.worktreeSvc)
	h.llmSvc.SetTaskService(h.taskSvc)
	project := &models.Project{Name: "Two slots", RepoPath: createHandlerTestGitRepo(t)}
	require.NoError(t, h.projectSvc.Create(ctx, project))
	var mu sync.Mutex
	var leadID, workerID string
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		var req struct {
			Messages []struct{ Role, Content string }
			Tools    []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		tool := func(name, args string) {
			payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call_%d", calls), "type": "function", "function": map[string]any{"name": name, "arguments": args}}}}, "finish_reason": "tool_calls"}}})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
		}
		// With two slots the worker request may arrive before the lead asks to wait.
		isWorker := false
		for _, msg := range req.Messages {
			if msg.Role == "user" && strings.Contains(msg.Content, "Independent assignment") {
				isWorker = true
			}
		}
		switch {
		case calls == 1:
			tool("create_task", `{"swarm":true,"title":"Write tests","prompt":"Independent assignment"}`)
			return
		case !isWorker && calls < 4:
			var created struct {
				ID string `json:"task_id"`
			}
			var result string
			for _, msg := range req.Messages {
				if msg.Role == "tool" {
					result = msg.Content
				}
			}
			if json.Unmarshal([]byte(result), &created) != nil || created.ID == "" {
				t.Errorf("spawn failed %s", result)
				break
			}
			workerID = created.ID
			tool("wait_for_task", fmt.Sprintf(`{"task_id":%q,"timeout_ms":10000}`, created.ID))
			return
		case isWorker:
			for _, msg := range req.Messages {
				if strings.Contains(msg.Content, "private background") {
					t.Error("worker inherited lead context")
				}
			}
			for _, tool := range req.Tools {
				if tool.Function.Name == "create_task" {
					t.Error("worker can spawn")
				}
			}
		case calls == 4:
			var status, mail int
			for _, msg := range req.Messages {
				if msg.Role == "tool" && strings.Contains(msg.Content, `"status":"completed"`) {
					status++
				}
				if msg.Role != "tool" && strings.Contains(msg.Content, `"event":"completed"`) {
					if !strings.Contains(msg.Content, `"message":"done"`) {
						t.Error("completion mail omitted the worker's final response")
					}
					mail++
				}
			}
			if status != 1 || mail != 1 {
				t.Errorf("expected one wait status and one mailbox delivery, got %d and %d", status, mail)
			}
			// Mail arrives while the lead is already answering, with no tool call to
			// force another request. It must be read in this same execution.
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"checking"}}]}`+"\n\n")
			w.(http.Flusher).Flush()
			if _, err := service.PostTaskMessage(ctx, h.taskRepo, project.ID, leadID, workerID, "late test report"); err != nil {
				t.Error(err)
			}
		case calls == 5:
			last := req.Messages[len(req.Messages)-1]
			if last.Role != "user" || !strings.Contains(last.Content, "late test report") || !strings.Contains(last.Content, workerID) {
				t.Errorf("missing late worker report: %+v", last)
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	agent := createAgent(t, configs, func(config *models.LLMConfig) {
		config.Provider = models.ProviderOpenAICompatible
		config.Model = "fixture/model"
		config.AuthMethod = models.AuthMethodAPIKey
		config.APIKey = "test-key"
		config.BaseURL = server.URL + "/v1/"
		config.PresetSlug = "vllm"
		config.Transport = "chat_completions"
	})
	h.workerSvc.Start(ctx)
	defer h.workerSvc.Stop()
	h.workerSvc.Resize(2)
	mu.Lock()
	lead := createTask(t, h, project.ID, "Lead", func(task *models.Task) { task.AgentID = &agent.ID; task.Prompt = "Use a worker. private background" })
	leadID = lead.ID
	mu.Unlock()
	require.Eventually(t, func() bool {
		saved, err := h.taskRepo.GetByID(ctx, lead.ID)
		return err == nil && saved != nil && saved.Status == models.StatusCompleted
	}, 16*time.Second, 50*time.Millisecond)
	children, err := h.taskRepo.ListSwarmChildren(ctx, lead.ID)
	require.NoError(t, err)
	require.Len(t, children, 1)
	require.Equal(t, models.StatusCompleted, children[0].Status)
	require.Empty(t, children[0].WorktreePath)
	execution, err := h.execRepo.GetLatestCompletedByTask(ctx, lead.ID)
	require.NoError(t, err)
	require.NotNil(t, execution)
	require.Contains(t, execution.Output, "checkingdone\n\ndone")
	require.NotContains(t, execution.Output, "late test report")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 5, calls)
}
