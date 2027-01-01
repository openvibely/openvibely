package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmopenai_compatible "github.com/openvibely/openvibely/internal/llm/openai_compatible"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

func TestRequestUserInputToolWebOnlyRegistryAndHandler(t *testing.T) {
	webDefs := chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, false)
	require.Contains(t, handlerToolDefNames(webDefs), "request_user_input")
	for _, def := range webDefs {
		if def.Name != "request_user_input" {
			continue
		}
		require.Equal(t, string(chatcontrol.AccessWrite), string(def.Access))
		require.JSONEq(t, `{"type":"object","required":["questions"],"additionalProperties":false,"properties":{"questions":{"type":"array","description":"Ask 1 to 3 questions. Put the recommended/default answer first for each question. Do not add a generic per-question move-forward option unless it is a real answer to that specific question; the Chat UI provides a separate Recommended and move forward shortcut for submitting all first-option recommendations. These choices are not answers until the user explicitly selects them.","minItems":1,"maxItems":3,"items":{"type":"object","required":["id","question"],"additionalProperties":false,"properties":{"kind":{"type":"string","enum":["projects"],"description":"Use projects for project scope: the server supplies All projects / Specific projects and a searchable multi-select catalog. Options are ignored for this kind. The user must explicitly choose scope; the recommended shortcut cannot choose projects."},"id":{"type":"string","description":"Stable question id used in the answer result."},"question":{"type":"string","description":"Plain-text question to show to the user."},"options":{"type":"array","description":"Clickable choices. The first option must be the recommended/default answer. Do not treat any option as selected until the user clicks it or explicitly chooses the global Recommended and move forward shortcut.","minItems":2,"maxItems":3,"items":{"type":"object","required":["label","description"],"additionalProperties":false,"properties":{"label":{"type":"string","description":"Clickable option label returned exactly when selected."},"description":{"type":"string","description":"Short plain-text explanation shown under the label."}}}}}}}}}`, string(def.ParameterSchema()))
		description := strings.ToLower(def.Description)
		require.Contains(t, description, "recommended/default")
		require.Contains(t, description, "recommended and move forward shortcut")
		require.Contains(t, description, "do not add a generic per-question move-forward")
		require.Contains(t, description, "model/agent")
		require.Contains(t, description, "persistent goal")
		require.Contains(t, description, "each task-creation question must put")
		require.Contains(t, description, "do not assume, preselect, or answer")
		require.Contains(t, description, "explicitly select each answer")
	}

	for _, surface := range []chatcontrol.Surface{chatcontrol.SurfaceAPI, chatcontrol.SurfaceSlack, chatcontrol.SurfaceTelegram, chatcontrol.SurfaceEmail, chatcontrol.SurfaceDiscord, chatcontrol.SurfaceX} {
		require.NotContains(t, handlerToolDefNames(chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, surface, false)), "request_user_input", "surface %s", surface)
	}
	require.NotContains(t, handlerToolDefNames(chatcontrol.ToolDefsForContext(models.ChatModePlan, chatcontrol.SurfaceWeb, false)), "request_user_input")

	tc := NewStoreTestContext(t)
	require.NoError(t, chatcontrol.ValidateHandlerCoverage(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, false, tc.handler.chatActionHandlers(streamingResponseParams{}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)))
}

func createInputRequestTestExecution(t *testing.T, h *Handler, projectID string) *models.Execution {
	t.Helper()
	agent := createAgent(t, h.llmConfigRepo)
	task := createTask(t, h, projectID, "Interactive chat", func(task *models.Task) { task.Category = models.CategoryChat })
	return createExec(t, h, task.ID, agent.ID, func(execution *models.Execution) { execution.Status = models.ExecRunning })
}

func TestRequestUserInputToolPublishesSSEAndReturnsAnswer(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Interactive answers").Build()
	execution := createInputRequestTestExecution(t, tc.handler, project.ID)
	cb := events.NewChatBroadcaster()
	tc.handler.SetChatBroadcaster(cb)
	sub, err := cb.SubscribeProject(project.ID)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(targetOwnerContext(t))
	defer cancel()
	resultCh := make(chan struct {
		out string
		err error
	}, 1)
	input := json.RawMessage(`{"questions":[{"id":"create","question":"Should I create a task for this?","options":[{"label":"Create task","description":"Create the task now."},{"label":"Not now","description":"Do not create a task."}]}]}`)
	go func() {
		out, err := tc.handler.executeRequestUserInputTool(ctx, streamingResponseParams{ProjectID: project.ID, ExecID: execution.ID, Surface: chatcontrol.SurfaceWeb}, input)
		resultCh <- struct {
			out string
			err error
		}{out: out, err: err}
	}()

	var evt events.ChatEvent
	select {
	case evt = <-sub:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for input request event")
	}
	require.Equal(t, events.ChatUserInputRequested, evt.Type)
	require.Equal(t, project.ID, evt.ProjectID)
	require.Equal(t, execution.ID, evt.ExecID)
	require.NotNil(t, evt.InputRequest)
	require.Len(t, evt.InputRequest.Questions, 1)
	require.Equal(t, "Should I create a task for this?", evt.InputRequest.Questions[0].Question)
	require.Equal(t, "Create task", evt.InputRequest.Questions[0].Options[0].Label)

	postInputRequestJSON(t, tc, "/chat/input-requests/"+evt.InputRequest.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"create","label":"Create task"}]}`, http.StatusOK)

	select {
	case result := <-resultCh:
		require.NoError(t, result.err)
		require.JSONEq(t, `{"ok":true,"request_id":"`+evt.InputRequest.ID+`","answers":[{"question_id":"create","label":"Create task"}]}`, result.out)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for tool result")
	}
}

func TestRequestUserInputRuntimeRejectsTaskThreadFollowupEvenWhenProviderCallsHiddenTool(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Thread boundary").Build()
	cb := events.NewChatBroadcaster()
	tc.handler.SetChatBroadcaster(cb)
	sub, err := cb.SubscribeProject(project.ID)
	require.NoError(t, err)
	defer cb.Unsubscribe(sub)

	defs := chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, true)
	rt := &llmcontracts.RuntimeTools{Definitions: defs, Executor: tc.handler.chatActionExecutor(streamingResponseParams{ProjectID: project.ID, ExecID: "exec-thread", ChatMode: models.ChatModeOrchestrate, Surface: chatcontrol.SurfaceWeb, IsTaskFollowup: true}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)}
	out, handled, isError, err := rt.Executor(context.Background(), "request_user_input", json.RawMessage(`{"questions":[{"id":"create","question":"Create it?","options":[{"label":"Yes","description":"Create it"},{"label":"No","description":"Do not create it"}]}]}`))
	require.Error(t, err)
	require.Empty(t, out)
	require.True(t, handled)
	require.True(t, isError)
	require.Contains(t, err.Error(), "not task thread follow-ups")
	require.Empty(t, tc.handler.chatInputRequests.requests)
	select {
	case evt := <-sub:
		require.NotEqual(t, events.ChatUserInputRequested, evt.Type)
	default:
	}
}

func TestRequestUserInputAnswerResumesProviderToolLoopAndAllowsAffirmativeCreateTask(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	project := createProject(t, h, "Interactive continuation")
	execution := createInputRequestTestExecution(t, h, project.ID)
	cb := events.NewChatBroadcaster()
	h.SetChatBroadcaster(cb)
	sub, err := cb.SubscribeProject(project.ID)
	require.NoError(t, err)
	defer cb.Unsubscribe(sub)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/chat/completions", r.URL.Path)
		attempt := requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch attempt {
		case 1:
			_, _ = w.Write([]byte(
				"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_input\",\"type\":\"function\",\"function\":{\"name\":\"request_user_input\",\"arguments\":\"{\\\"questions\\\":[{\\\"id\\\":\\\"create\\\",\\\"question\\\":\\\"Should I create a task for this?\\\",\\\"options\\\":[{\\\"label\\\":\\\"Create task\\\",\\\"description\\\":\\\"Create the task now.\\\"},{\\\"label\\\":\\\"Not now\\\",\\\"description\\\":\\\"Do not create a task.\\\"}]}]}\"}}]}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
		case 2:
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			messages := body["messages"].([]any)
			last := messages[len(messages)-1].(map[string]any)
			require.Equal(t, "tool", last["role"])
			require.Contains(t, last["content"], "Create task")
			_, _ = w.Write([]byte(
				"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_create\",\"type\":\"function\",\"function\":{\"name\":\"create_task\",\"arguments\":\"{\\\"title\\\":\\\"Approved follow-up task\\\",\\\"prompt\\\":\\\"Do the approved work\\\",\\\"category\\\":\\\"backlog\\\",\\\"priority\\\":2}\"}}]}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
		default:
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			messages := body["messages"].([]any)
			last := messages[len(messages)-1].(map[string]any)
			require.Equal(t, "tool", last["role"])
			require.Contains(t, last["content"], "Approved follow-up task")
			_, _ = w.Write([]byte(
				"data: {\"choices\":[{\"delta\":{\"content\":\"Created after affirmative answer.\"}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
		}
	}))
	defer srv.Close()

	agent := models.LLMConfig{
		Name: "Compatible input loop", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
		Model: "provider/model", APIKey: "sk-test", BaseURL: srv.URL + "/v1/", PresetSlug: "vllm", Transport: "chat_completions",
		CustomAuthConfigJSON: `{"enabled":true}`,
	}

	answerDone := make(chan struct{}, 1)
	go func() {
		defer func() { answerDone <- struct{}{} }()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case evt := <-sub:
				if evt.Type != events.ChatUserInputRequested || evt.InputRequest == nil {
					continue
				}
				postInputRequestJSONToEcho(t, e, "/chat/input-requests/"+evt.InputRequest.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"create","label":"Create task"}]}`, http.StatusOK)
				return
			case <-deadline:
				return
			}
		}
	}()

	defs := chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, true)
	rt := &llmcontracts.RuntimeTools{Definitions: defs, Executor: h.chatActionExecutor(streamingResponseParams{ProjectID: project.ID, ExecID: execution.ID, Agent: agent, ChatMode: models.ChatModeOrchestrate, Surface: chatcontrol.SurfaceWeb}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)}
	adapter := llmopenai_compatible.New(nil, nil)
	result, err := adapter.Call(llmcontracts.WithRuntimeTools(ctx, rt), llmcontracts.AgentRequest{Operation: llmcontracts.OperationStreaming, Message: "Maybe create a task", Agent: agent, ExecID: execution.ID, ProjectID: project.ID, ChatMode: models.ChatModeOrchestrate}, "")
	require.NoError(t, err)
	require.Contains(t, result.Output, "Created after affirmative answer.")
	require.Equal(t, int32(3), requests.Load())
	select {
	case <-answerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("answer goroutine did not observe input request")
	}
	tasks, err := h.taskRepo.ListByProject(ctx, project.ID, string(models.CategoryBacklog))
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, "Approved follow-up task", tasks[0].Title)
}

func TestChatInputRequestAnswerRejectsInvalidCrossProjectAndDuplicate(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Owner").Build()
	other := tc.CreateProject().WithName("Other").Build()
	task := createTask(t, tc.handler, project.ID, "Questions")
	run := createExec(t, tc.handler, task.ID, createAgent(t, tc.llmConfigRepo).ID)
	pending, err := tc.handler.chatInputRequests.create(project.ID, run.ID, []chatInputRequestQuestion{{ID: "create", Question: "Create it?", Options: []chatInputRequestOption{{Label: "Yes", Description: "Create it"}, {Label: "No", Description: "Skip it"}}}})
	require.NoError(t, err)
	require.NoError(t, tc.handler.persistChatInputRequest(targetOwnerContext(t), pending))

	postInputRequestJSON(t, tc, "/chat/input-requests/"+pending.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"create","label":"Maybe"}]}`, http.StatusBadRequest)
	postInputRequestJSON(t, tc, "/chat/input-requests/"+pending.ID+"/answer", `{"project_id":"`+other.ID+`","answers":[{"question_id":"create","label":"Yes"}]}`, http.StatusForbidden)
	postInputRequestJSON(t, tc, "/chat/input-requests/"+pending.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"create","label":"Yes"}]}`, http.StatusOK)
	postInputRequestJSON(t, tc, "/chat/input-requests/"+pending.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"create","label":"No"}]}`, http.StatusConflict)

	custom, err := tc.handler.chatInputRequests.create(project.ID, run.ID, []chatInputRequestQuestion{{ID: "fallback", Question: "Which fallback?", Options: []chatInputRequestOption{{Label: "Provider-aware", Description: "Use provider fallback"}, {Label: "Shared", Description: "Use shared fallback"}}}})
	require.NoError(t, err)
	require.NoError(t, tc.handler.persistChatInputRequest(targetOwnerContext(t), custom))
	postInputRequestJSON(t, tc, "/chat/input-requests/"+custom.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"fallback","label":"Shared","custom_answer":"A custom fallback"}]}`, http.StatusBadRequest)
	postInputRequestJSON(t, tc, "/chat/input-requests/"+custom.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"fallback","custom_answer":"Use the deployment-configured fallback"}]}`, http.StatusOK)
	requests := tc.handler.chatInputRequests.listProject(project.ID)
	var customAnswer string
	for _, request := range requests {
		if request.ID == custom.ID && len(request.Answers) == 1 {
			customAnswer = request.Answers[0].Label
		}
	}
	require.Equal(t, "Use the deployment-configured fallback", customAnswer)
}

func TestChatInputRequestsRendersPendingAndOmitsCompletedRequests(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Input request state").Build()
	task := createTask(t, tc.handler, project.ID, "Questions")
	run := createExec(t, tc.handler, task.ID, createAgent(t, tc.llmConfigRepo).ID)
	pending, err := tc.handler.chatInputRequests.create(project.ID, run.ID, []chatInputRequestQuestion{{
		ID: "create", Question: "Create it?", Options: []chatInputRequestOption{{Label: "Yes", Description: "Create it"}, {Label: "No", Description: "Skip it"}},
	}})
	require.NoError(t, err)
	require.NoError(t, tc.handler.persistChatInputRequest(targetOwnerContext(t), pending))

	rec := tc.HTTP().Get("/chat/input-requests?project_id=" + project.ID).Execute()
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `data-chat-input-request-id=`)
	require.Contains(t, rec.Body.String(), pending.ID)

	postInputRequestJSON(t, tc, "/chat/input-requests/"+pending.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"create","label":"Yes"}]}`, http.StatusOK)
	rec = tc.HTTP().Get("/chat/input-requests?project_id=" + project.ID).Execute()
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), pending.ID)
}

func TestChatInputRequestRecoveredAfterRestartRendersAndUnblocksChat(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, tc.llmConfigRepo)
	project := tc.CreateProject().WithName("Recovered input request").Build()
	task := createTask(t, tc.handler, project.ID, "Recovered chat task", func(task *models.Task) {
		task.Category = models.CategoryChat
		task.Status = models.StatusRunning
		selected := agent.ID
		task.AgentID = &selected
	})
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "ask me"}
	require.NoError(t, tc.execRepo.Create(ctx, exec))
	questions := []chatInputRequestQuestion{{
		ID: "model", Question: "Which model?", Options: []chatInputRequestOption{{Label: "Default", Description: "Use default"}, {Label: "Specialized", Description: "Use specialized"}},
	}}
	questionsJSON, err := json.Marshal(questions)
	require.NoError(t, err)
	reqID := persistence.NewID()
	repo := tc.stores.ChatInputRequests
	require.NoError(t, repo.Create(ctx, persistence.ChatInputRequestRecord{ID: reqID, ProjectID: project.ID, ExecutionID: exec.ID, QuestionsJSON: string(questionsJSON), ExpiresAt: time.Now().Add(time.Hour)}))
	tc.handler.chatInputRequests = newChatInputRequestBroker()

	rec := tc.HTTP().Get("/chat/input-requests?project_id=" + project.ID).Execute()
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), reqID)
	require.Contains(t, rec.Body.String(), "Which model?")
	require.Contains(t, rec.Body.String(), `data-chat-input-request-id=`)

	postInputRequestJSON(t, tc, "/chat/input-requests/"+reqID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"model","label":"Default"}]}`, http.StatusOK)
	stored, err := repo.Get(ctx, reqID)
	require.NoError(t, err)
	require.Equal(t, persistence.ChatInputRequestResolved, stored.Status)
	completedExec, err := tc.execRepo.GetByID(ctx, exec.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecFailed, completedExec.Status)
	require.Contains(t, completedExec.ErrorMessage, "app restarted")
	active, err := tc.execRepo.FindLatestActiveChatExecution(ctx, project.ID)
	require.NoError(t, err)
	require.Nil(t, active)
}

func TestChatInputRequestProjectPreflightPreservesBlankAndUnknownResponses(t *testing.T) {
	tc := NewStoreTestContext(t)

	answer := postInputRequestJSON(t, tc, "/chat/input-requests/missing-request/answer", `{"project_id":"missing-project","answers":[]}`, http.StatusForbidden)
	require.Contains(t, answer.Body.String(), "project not found")

	missing := tc.HTTP().Get("/chat/input-requests?project_id=missing-project").Execute()
	require.Equal(t, http.StatusForbidden, missing.Code)
	require.Contains(t, missing.Body.String(), "project not found")

	omitted := tc.HTTP().Get("/chat/input-requests").Execute()
	require.Equal(t, http.StatusBadRequest, omitted.Code)
	require.Contains(t, omitted.Body.String(), "project_id is required")

	blank := tc.HTTP().Get("/chat/input-requests?project_id=%20%20").Execute()
	require.Equal(t, http.StatusBadRequest, blank.Code)
	require.Contains(t, blank.Body.String(), "project_id is required")
}

func TestRequestUserInputCancellationAndTimeout(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Cancelled").Build()
	execution := createInputRequestTestExecution(t, tc.handler, project.ID)
	cb := events.NewChatBroadcaster()
	tc.handler.SetChatBroadcaster(cb)
	sub, err := cb.SubscribeProject(project.ID)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(targetOwnerContext(t))
	resultCh := make(chan error, 1)
	go func() {
		_, err := tc.handler.executeRequestUserInputTool(ctx, streamingResponseParams{ProjectID: project.ID, ExecID: execution.ID, Surface: chatcontrol.SurfaceWeb}, json.RawMessage(`{"questions":[{"id":"q","question":"Continue?","options":[{"label":"Yes","description":"Continue"},{"label":"No","description":"Stop"}]}]}`))
		resultCh <- err
	}()
	select {
	case <-sub:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for input request event")
	}
	cancel()
	select {
	case err := <-resultCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("tool did not return after cancellation")
	}

	broker := newChatInputRequestBroker()
	broker.now = func() time.Time { return time.Unix(100, 0) }
	pending, err := broker.create(project.ID, "exec-timeout", []chatInputRequestQuestion{{ID: "q", Question: "Continue?", Options: []chatInputRequestOption{{Label: "Yes", Description: "Continue"}, {Label: "No", Description: "Stop"}}}})
	require.NoError(t, err)
	broker.mu.Lock()
	pending.ExpiresAt = broker.now().Add(-time.Second)
	broker.mu.Unlock()
	_, err = broker.wait(context.Background(), pending.ID)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestChatPageRendersInputRequestClientControls(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Render").Build()
	body := tc.HTTP().Get("/chat?project_id=" + project.ID).Execute().Body.String()
	require.Contains(t, body, "chat_user_input_requested")
	require.Contains(t, body, "renderChatInputRequest")
	require.Contains(t, body, "/chat/input-requests?project_id=")
	require.Contains(t, body, "/static/chat-input-requests.js")
	require.NotContains(t, body, "document.createElement('section')")
}

func TestChatPageServerRendersPendingInputRequestCard(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Server card").Build()
	execution := createInputRequestTestExecution(t, tc.handler, project.ID)
	pending, err := tc.handler.chatInputRequests.create(project.ID, execution.ID, []chatInputRequestQuestion{{
		ID:       "create",
		Question: "<img src=x onerror=alert(1)> Create?",
		Options:  []chatInputRequestOption{{Label: "Yes", Description: "Create <b>now</b>"}, {Label: "No", Description: "Skip"}},
	}})
	require.NoError(t, err)
	require.NoError(t, tc.handler.persistChatInputRequest(targetOwnerContext(t), pending))

	for _, htmx := range []bool{false, true} {
		client := tc.HTTP()
		if htmx {
			client = tc.HTMX()
		}
		body := client.Get("/chat?project_id=" + project.ID).Execute().Body.String()
		require.Contains(t, body, `id="chat-input-request-`+pending.ID+`"`)
		require.Contains(t, body, `data-chat-input-exec-id="`+execution.ID+`"`)
		require.Contains(t, body, `data-option-label="Yes"`)
		require.Contains(t, body, "Recommended")
		require.Contains(t, body, "&lt;img src=x onerror=alert(1)&gt; Create?")
		require.NotContains(t, body, "<img src=x onerror")
		require.NotContains(t, body, "<b>now</b>")
	}

	fragment := tc.HTTP().Get("/chat/input-requests?project_id=" + project.ID).Execute().Body.String()
	require.Contains(t, fragment, `data-chat-input-request-id="`+pending.ID+`"`)

	postInputRequestJSON(t, tc, "/chat/input-requests/"+pending.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"create","label":"Yes"}]}`, http.StatusOK)
	body := tc.HTTP().Get("/chat?project_id=" + project.ID).Execute().Body.String()
	require.NotContains(t, body, `id="chat-input-request-`+pending.ID+`"`)
}

func TestChatPageLoadsWhenInputRequestsFailToLoad(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, tc.llmConfigRepo)
	project := tc.CreateProject().WithName("Broken input request").Build()
	task := createTask(t, tc.handler, project.ID, "Broken input chat", func(task *models.Task) {
		task.Category = models.CategoryChat
	})
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "ask me"}
	require.NoError(t, tc.execRepo.Create(ctx, exec))
	repo := tc.stores.ChatInputRequests
	require.NoError(t, repo.Create(ctx, persistence.ChatInputRequestRecord{
		ID: persistence.NewID(), ProjectID: project.ID, ExecutionID: exec.ID, QuestionsJSON: "{not json", ExpiresAt: time.Now().Add(time.Hour),
	}))
	tc.handler.chatInputRequests = newChatInputRequestBroker()

	rec := tc.HTTP().Get("/chat?project_id=" + project.ID).Execute()
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `id="chat-page-root"`)
	require.NotContains(t, rec.Body.String(), `data-chat-input-exec-id="`+exec.ID+`"`)

	refresh := tc.HTMX().Get("/chat?project_id=" + project.ID).Execute()
	require.Equal(t, http.StatusServiceUnavailable, refresh.Code)
	require.NotContains(t, refresh.Body.String(), `id="chat-page-root"`)

}

func handlerToolDefNames(defs []llmcontracts.RuntimeToolDefinition) []string {
	out := make([]string, 0, len(defs))
	for _, def := range defs {
		out = append(out, def.Name)
	}
	return out
}

func postInputRequestJSON(t *testing.T, tc *TestContext, path, body string, wantStatus int) *httptest.ResponseRecorder {
	t.Helper()
	return postInputRequestJSONToEcho(t, tc.echo, path, body, wantStatus)
}

func postInputRequestJSONToEcho(t *testing.T, e *echo.Echo, path, body string, wantStatus int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, wantStatus, rec.Code, rec.Body.String())
	return rec
}

// Fails only the persisted resolution write, leaving reads and creates real.
type failingChatInputResolveStore struct {
	persistence.ChatInputRequestStore
}

func (f failingChatInputResolveStore) Resolve(context.Context, string, string, string) (*persistence.ChatInputRequestRecord, error) {
	return nil, fmt.Errorf("injected resolve failure")
}

func TestChatInputRequestAnswerPersistFailureDoesNotDeliverAndRetryResolves(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Persist retry").Build()
	pending, err := tc.handler.chatInputRequests.create(project.ID, "exec-persist", []chatInputRequestQuestion{{ID: "create", Question: "Create it?", Options: []chatInputRequestOption{{Label: "Yes", Description: "Create it"}, {Label: "No", Description: "Skip it"}}}})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waited := make(chan []chatInputRequestAnswer, 1)
	go func() {
		answers, err := tc.handler.chatInputRequests.wait(ctx, pending.ID)
		if err == nil {
			waited <- answers
		}
	}()

	store := tc.handler.chatInputRequestRepo
	tc.handler.chatInputRequestRepo = failingChatInputResolveStore{store}
	postInputRequestJSON(t, tc, "/chat/input-requests/"+pending.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"create","label":"Yes"}]}`, http.StatusInternalServerError)
	select {
	case answers := <-waited:
		t.Fatalf("persistence failure delivered answer to waiter: %+v", answers)
	case <-time.After(100 * time.Millisecond):
	}

	tc.handler.chatInputRequestRepo = store
	postInputRequestJSON(t, tc, "/chat/input-requests/"+pending.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"create","label":"Yes"}]}`, http.StatusOK)
	select {
	case answers := <-waited:
		require.Len(t, answers, 1)
		require.Equal(t, "Yes", answers[0].Label)
	case <-time.After(2 * time.Second):
		t.Fatal("retry did not deliver the answer to the waiter")
	}
	postInputRequestJSON(t, tc, "/chat/input-requests/"+pending.ID+"/answer", `{"project_id":"`+project.ID+`","answers":[{"question_id":"create","label":"No"}]}`, http.StatusConflict)
}
