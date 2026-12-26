package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/stretchr/testify/require"
)

func TestConversationEffort_TaskOverrideAndDefault(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, repo, func(a *models.LLMConfig) {
		a.Provider = models.ProviderOpenAI
		a.Model = "gpt-5.5"
		a.ReasoningEffort = "medium"
	})
	project := createProject(t, h, "Effort")
	task := createTask(t, h, project.ID, "Task effort", func(task *models.Task) { task.AgentID = &agent.ID })
	endpoint := "/tasks/" + task.ID + "/thread/model"
	require.Equal(t, http.StatusNoContent, postForm(e, endpoint, url.Values{"agent_id": {agent.ID}, "reasoning_effort": {"high"}}).Code)
	got, _, err := h.resolveTaskThreadExecutionAgent(ctx, task)
	require.NoError(t, err)
	require.Equal(t, "high", got.ReasoningEffort)
	saved, err := repo.GetByID(ctx, agent.ID)
	require.NoError(t, err)
	require.Equal(t, "medium", saved.ReasoningEffort)
	req := httptest.NewRequest(http.MethodGet, endpoint+"?agent_id="+agent.ID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"reasoning_effort":"high"`)
	require.Equal(t, http.StatusBadRequest, postForm(e, endpoint, url.Values{"agent_id": {agent.ID}, "reasoning_effort": {"invalid"}}).Code)
	got, _, err = h.resolveTaskThreadExecutionAgent(ctx, task)
	require.NoError(t, err)
	require.Equal(t, "high", got.ReasoningEffort)
	require.Equal(t, http.StatusNoContent, postForm(e, endpoint, url.Values{"agent_id": {agent.ID}, "reasoning_effort": {""}}).Code)
	got, _, err = h.resolveTaskThreadExecutionAgent(ctx, task)
	require.NoError(t, err)
	require.Equal(t, "medium", got.ReasoningEffort)
}

func TestConversationEffort_ChatAndQueue(t *testing.T) {
	h, e, repo := setupStreamingHandler(t)
	agent := createAgent(t, repo, func(a *models.LLMConfig) {
		a.Provider = models.ProviderOpenAI
		a.Model = "gpt-5.5"
		a.ReasoningEffort = "medium"
	})
	request := httptest.NewRequest(http.MethodPost, "/chat/send", strings.NewReader(url.Values{"reasoning_effort": {"high"}}.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	require.NoError(t, h.applyConversationEffort(e.NewContext(bootstrapRequest(request), httptest.NewRecorder()), "", agent))
	require.Equal(t, "high", agent.ReasoningEffort)
	got, _, err := h.resolveQueuedInputAgent(targetOwnerContext(t), models.ThreadInput{AgentConfigID: agent.ID, ReasoningEffort: "high"})
	require.NoError(t, err)
	require.Equal(t, "high", got.ReasoningEffort)
	saved, err := repo.GetByID(targetOwnerContext(t), agent.ID)
	require.NoError(t, err)
	require.Equal(t, "medium", saved.ReasoningEffort)
}

func TestConversationEffort_ChatSendQueuesSnapshot(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, repo, func(a *models.LLMConfig) {
		a.Provider = models.ProviderOpenAI
		a.Model = "gpt-5.5"
		a.ReasoningEffort = "medium"
	})
	project := createProject(t, h, "Queued effort")
	task := createTask(t, h, project.ID, "Active chat", func(tk *models.Task) {
		tk.Category = models.CategoryChat
		tk.Status = models.StatusRunning
		tk.AgentID = &agent.ID
	})
	createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning; ex.PromptSent = "active" })
	response := htmxPost(e, "/chat/send?project_id="+project.ID, url.Values{"message": {"next"}, "agent_id": {agent.ID}, "reasoning_effort": {"high"}})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	inputs, err := h.threadInputRepo.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, inputs, 1)
	require.Equal(t, "high", inputs[0].ReasoningEffort)
	agent.ReasoningEffort = "low"
	require.NoError(t, repo.Update(ctx, agent))
	got, _, err := h.resolveQueuedInputAgent(ctx, inputs[0])
	require.NoError(t, err)
	require.Equal(t, "high", got.ReasoningEffort)
}

// New Task renders the destination first and loads its model options over the live socket.
func newTaskCatalogHTML(t *testing.T, h *Handler, e *echo.Echo, page, projectID string) string {
	t.Helper()
	require.Contains(t, page, `data-project-id="`+projectID+`"`)
	e.GET("/events/ws", h.LiveWebSocket)
	snapshot := taskCatalogSnapshot(t, e, projectID, "")
	html, ok := snapshot["html"].(string)
	require.True(t, ok, "missing model catalog for %s", projectID)
	return html
}

func taskCatalogSnapshot(t *testing.T, e *echo.Echo, projectID, currentID string) map[string]any {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.ServeHTTP(w, signedIn(r))
	}))
	t.Cleanup(srv.Close)
	client := dialLive(t, srv.URL)
	serverID, _ := remoteid.ServerOf(projectID)
	client.send(t, liveCommand{Op: "task_catalog", ID: "catalog", ServerID: serverID, ProjectID: projectID, CurrentID: currentID})
	snapshot := client.next(t, "catalog", "task_catalog").Data.(map[string]any)
	require.Equal(t, serverID, snapshot["server"])
	return snapshot
}

func TestConversationPicker_RealPagesIncludeProviderAndEffortMetadata(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	agent := createAgent(t, repo, func(a *models.LLMConfig) {
		a.Provider = models.ProviderOpenAI
		a.Model = "gpt-5.5"
		a.ReasoningEffort = "high"
	})
	createAgent(t, repo, func(a *models.LLMConfig) {
		a.Name = "Local Qwen"
		a.Provider = models.ProviderOpenAICompatible
		a.PresetSlug = "vllm"
		a.Model = "qwen"
	})
	project := createProject(t, h, "Picker pages")
	task := createTask(t, h, project.ID, "Picker task", func(tk *models.Task) { tk.AgentID = &agent.ID })
	for _, path := range []string{"/chat?project_id=" + project.ID, "/tasks/" + task.ID + "/thread", "/tasks/new?project_id=" + project.ID} {
		t.Run(path, func(t *testing.T) {
			response := htmxGet(e, path)
			require.Equal(t, http.StatusOK, response.Code)
			options := response.Body.String()
			if strings.HasPrefix(path, "/tasks/new?") {
				options = newTaskCatalogHTML(t, h, e, options, project.ID)
			}
			require.Contains(t, options, `data-picker-provider="OpenAI"`)
			require.Contains(t, options, `data-picker-provider="Local vLLM"`)
			require.Contains(t, options, `data-picker-default="high"`)
			require.Contains(t, options, `data-picker-efforts="low,medium,high,xhigh"`)
		})
	}
	data, err := h.loadTaskDetailContentData(targetOwnerContext(t), task.ID)
	require.NoError(t, err)
	for _, a := range data.agents {
		if a.ID == agent.ID {
			require.Equal(t, models.ProviderOpenAI, a.Provider)
			require.Equal(t, "high", a.ReasoningEffort)
			return
		}
	}
	t.Fatal("selected model missing from task detail data")
}

func TestConversationPicker_DefaultShowsResolvedModelAndAcceptsTaskEffort(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	global := createAgent(t, repo, func(a *models.LLMConfig) {
		a.Name = "Global model"
		a.Provider = models.ProviderOpenAI
		a.Model = "gpt-5.5"
		a.ReasoningEffort = "medium"
	})
	projectModel := createAgent(t, repo, func(a *models.LLMConfig) {
		a.Name = "Project model"
		a.Provider = models.ProviderOpenAI
		a.Model = "gpt-5.5"
		a.ReasoningEffort = "medium"
		a.IsDefault = false
	})
	project := createProject(t, h, "Picker default")
	project.DefaultAgentConfigID = &projectModel.ID
	require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), project))
	task := createTask(t, h, project.ID, "Picker task", func(tk *models.Task) { tk.AgentID = &global.ID })
	for _, tc := range []struct{ path, id string }{
		{"/chat?project_id=" + project.ID, projectModel.ID},
		{"/tasks/new?project_id=" + project.ID, projectModel.ID},
		{"/tasks/" + task.ID + "/thread", projectModel.ID},
	} {
		t.Run(tc.path, func(t *testing.T) {
			response := htmxGet(e, tc.path)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			options := response.Body.String()
			if strings.HasPrefix(tc.path, "/tasks/new?") {
				options = newTaskCatalogHTML(t, h, e, options, project.ID)
			}
			require.Contains(t, options, `data-picker-detail="gpt-5.5 · OpenAI">Default</li>`)
			require.Contains(t, options, `data-picker-effective-id="`+tc.id+`"`)
		})
	}
	fallbackProject := createProject(t, h, "Picker global fallback")
	fallbackPage := htmxGet(e, "/chat?project_id="+fallbackProject.ID)
	require.Equal(t, http.StatusOK, fallbackPage.Code, fallbackPage.Body.String())
	require.Contains(t, fallbackPage.Body.String(), `data-picker-detail="gpt-5.5 · OpenAI">Default</li>`)
	require.Contains(t, fallbackPage.Body.String(), `data-picker-effective-id="`+global.ID+`"`)
	for _, tc := range []struct {
		projectID, modelID string
	}{
		{project.ID, projectModel.ID},
		{fallbackProject.ID, global.ID},
	} {
		activeTask := createTask(t, h, tc.projectID, "Active chat", func(tk *models.Task) {
			tk.Category = models.CategoryChat
			tk.Status = models.StatusRunning
			tk.AgentID = &global.ID
		})
		createExec(t, h, activeTask.ID, global.ID, func(ex *models.Execution) {
			ex.Status = models.ExecRunning
		})
		response := htmxPost(e, "/chat/send?project_id="+tc.projectID, url.Values{
			"message":          {"queued with default"},
			"agent_id":         {"default"},
			"reasoning_effort": {"high"},
		})
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		queued, err := h.threadInputRepo.ListPendingForChat(targetOwnerContext(t), tc.projectID)
		require.NoError(t, err)
		require.Len(t, queued, 1)
		require.Equal(t, tc.modelID, queued[0].AgentConfigID)
		require.Equal(t, "high", queued[0].ReasoningEffort)
	}
	endpoint := "/tasks/" + task.ID + "/thread/model"
	require.Equal(t, http.StatusNoContent, postForm(e, endpoint, url.Values{"agent_id": {"default"}, "reasoning_effort": {"high"}}).Code)
	response := htmxGet(e, endpoint+"?agent_id=default")
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"reasoning_effort":"high"`)
	saved, err := repo.GetByID(targetOwnerContext(t), projectModel.ID)
	require.NoError(t, err)
	require.Equal(t, "medium", saved.ReasoningEffort)
}

func TestConversationEffort_NewDeferredTaskPreservesSelection(t *testing.T) {
	for _, scheduled := range []bool{false, true} {
		name := "backlog"
		if scheduled {
			name = "scheduled"
		}
		t.Run(name, func(t *testing.T) {
			h, e, repo := setupTestHandler(t)
			agent := createAgent(t, repo, func(a *models.LLMConfig) {
				a.Provider = models.ProviderOpenAI
				a.Model = "gpt-5.5"
				a.ReasoningEffort = "medium"
			})
			project := createProject(t, h, "Deferred effort")
			form := url.Values{"message": {"Future work"}, "category": {"backlog"}, "agent_id": {agent.ID}, "reasoning_effort": {"high"}}
			if scheduled {
				form.Set("add_schedule", "on")
				form.Set("run_at", "2035-01-02T09:30")
				form.Set("repeat_type", "once")
			}
			response := htmxPost(e, "/tasks?project_id="+project.ID+"&from=new&thread=1", form)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			id := response.Header().Get("X-Created-Task-ID")
			require.NotEmpty(t, id)
			effort, err := h.taskRepo.ModelEffort(targetOwnerContext(t), id, *agent)
			require.NoError(t, err)
			require.Equal(t, "high", effort)
			task, err := h.taskRepo.GetByID(targetOwnerContext(t), id)
			require.NoError(t, err)
			resolved, _, err := h.resolveTaskThreadExecutionAgent(targetOwnerContext(t), task)
			require.NoError(t, err)
			require.Equal(t, "high", resolved.ReasoningEffort)
			saved, err := repo.GetByID(targetOwnerContext(t), agent.ID)
			require.NoError(t, err)
			require.Equal(t, "medium", saved.ReasoningEffort)
			form.Set("reasoning_effort", "invalid")
			response = htmxPost(e, "/tasks?project_id="+project.ID+"&from=new&thread=1", form)
			require.Equal(t, http.StatusBadRequest, response.Code)
		})
	}
}

func TestManagedConversationPickerAndOverrides(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, repo, func(a *models.LLMConfig) {
		a.Provider = models.ProviderOpenAICompatible
		a.PresetSlug = "openvibely"
		a.Model = "deepseek-v4-flash"
		a.ReasoningEffort = "high"
		a.ExtraBodyJSON = `{"reasoning":{"enabled":true}}`
		a.ModelCapabilitiesJSON = `{"model_id":"deepseek-v4-flash","reasoning":{"supported":true,"can_disable":true,"supported_efforts":["high","max"],"effort_requires_thinking":true}}`
	})
	project := createProject(t, h, "Managed picker")
	task := createTask(t, h, project.ID, "Managed task", func(tk *models.Task) { tk.AgentID = &agent.ID })
	for _, path := range []string{"/chat?project_id=" + project.ID, "/tasks/" + task.ID + "/thread", "/tasks/new?project_id=" + project.ID} {
		response := htmxGet(e, path)
		require.Equal(t, http.StatusOK, response.Code)
		options := response.Body.String()
		if strings.HasPrefix(path, "/tasks/new?") {
			options = newTaskCatalogHTML(t, h, e, options, project.ID)
		}
		require.Contains(t, options, `data-picker-efforts="high,max"`)
	}
	endpoint := "/tasks/" + task.ID + "/thread/model"
	// Use the same route as the existing composer tests.
	response := postForm(e, endpoint, url.Values{"agent_id": {agent.ID}, "reasoning_effort": {"max"}})
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	settings, err := h.taskRepo.TaskModelSettings(ctx, task.ID, agent.ID)
	require.NoError(t, err)
	require.Equal(t, "max", settings.Effort)
	require.Equal(t, http.StatusBadRequest, postForm(e, endpoint, url.Values{"agent_id": {agent.ID}, "reasoning_effort": {"medium"}}).Code)
	agent.ExtraBodyJSON = `{"reasoning":{"enabled":false}}`
	agent.ReasoningEffort = ""
	require.NoError(t, repo.Update(ctx, agent))
	settings, err = h.taskRepo.TaskModelSettings(ctx, task.ID, agent.ID)
	require.NoError(t, err)
	require.Empty(t, settings.Effort, "previous conversation override must be ignored")
	require.Equal(t, http.StatusBadRequest, postForm(e, endpoint, url.Values{"agent_id": {agent.ID}, "reasoning_effort": {"max"}}).Code)
	response = htmxGet(e, "/tasks/"+task.ID+"/thread")
	require.Equal(t, http.StatusOK, response.Code)
	require.NotContains(t, response.Body.String(), `data-picker-efforts="high,max"`)
}
