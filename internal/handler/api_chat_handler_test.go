package handler

import (
	"bytes"
	"context"

	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Helper function to create int pointers
func intPtr(i int) *int {
	return &i
}

func TestAPIChatMessage_MissingMessage(t *testing.T) {
	_, e, _ := setupTestHandler(t)

	form := url.Values{}
	form.Set("project_id", "some-project")

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)

	var resp map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "message is required", resp["error"])
}

func TestAPIChatMessage_RejectsWhitespaceOnlyMessageBeforeIdleAdmission(t *testing.T) {
	whitespaceMessages := []struct {
		name    string
		message string
	}{
		{name: "spaces", message: "   "},
		{name: "tabs", message: "\t\t"},
		{name: "newlines", message: "\n\r\n"},
		{name: "mixed", message: " \t\n\r "},
	}

	for _, tc := range whitespaceMessages {
		t.Run(tc.name, func(t *testing.T) {
			h, e, llmConfigRepo, env := setupTestHandlerWithStores(t)
			ctx := context.Background()
			createAgent(t, llmConfigRepo)
			project := createProject(t, h, "API Chat Whitespace Project")
			mock := testutil.NewMockLLMCaller()
			h.llmSvc.SetLLMCaller(mock)

			form := url.Values{}
			form.Set("message", tc.message)
			form.Set("project_id", project.ID)
			req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assertAPIChatMessageRequired(t, rec)
			tasks, err := h.taskRepo.ListByProject(ctx, project.ID, "")
			require.NoError(t, err)
			assert.Empty(t, tasks)
			executions, err := env.Fixtures.ProjectExecutions(ctx, project.ID, 50)
			require.NoError(t, err)
			assert.Empty(t, executions)
			inputs, err := h.threadInputRepo.ListPendingForChat(ctx, project.ID)
			require.NoError(t, err)
			assert.Empty(t, inputs)
			assert.Zero(t, mock.CallCount())
		})
	}
}

func TestAPIChatMessage_RejectsWhitespaceOnlyMultipartWithoutStagingAttachments(t *testing.T) {
	h, e, llmConfigRepo, env := setupTestHandlerWithStores(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, llmConfigRepo)
	project := createProject(t, h, "API Chat Multipart Whitespace Project")
	activeTask := createTask(t, h, project.ID, "Active Multipart API Chat", func(task *models.Task) {
		task.Category = models.CategoryChat
		task.Status = models.StatusRunning
		task.AgentID = &agent.ID
	})
	activeExec := createExec(t, h, activeTask.ID, agent.ID, func(exec *models.Execution) {
		exec.Status = models.ExecRunning
		exec.PromptSent = "active multipart API chat"
	})
	mock := testutil.NewMockLLMCaller()
	h.llmSvc.SetLLMCaller(mock)
	beforeTasks, err := h.taskRepo.ListByProject(ctx, project.ID, "")
	require.NoError(t, err)
	beforeExecutions, err := env.Fixtures.ProjectExecutions(ctx, project.ID, 50)
	require.NoError(t, err)
	beforeInputs, err := h.threadInputRepo.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)

	whitespaceMessages := []struct {
		name    string
		message string
	}{
		{name: "spaces", message: "   "},
		{name: "tabs", message: "\t\t"},
		{name: "newlines", message: "\n\r\n"},
		{name: "mixed", message: " \t\n\r "},
	}
	for _, tc := range whitespaceMessages {
		t.Run(tc.name, func(t *testing.T) {
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			require.NoError(t, writer.WriteField("message", tc.message))
			require.NoError(t, writer.WriteField("project_id", project.ID))
			part, err := writer.CreateFormFile("attachments", "should-not-stage.txt")
			require.NoError(t, err)
			_, err = part.Write([]byte("attachment content"))
			require.NoError(t, err)
			require.NoError(t, writer.Close())

			req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &body)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assertAPIChatMessageRequired(t, rec)
			tasks, err := h.taskRepo.ListByProject(ctx, project.ID, "")
			require.NoError(t, err)
			assert.Equal(t, beforeTasks, tasks)
			executions, err := env.Fixtures.ProjectExecutions(ctx, project.ID, 50)
			require.NoError(t, err)
			assert.Equal(t, beforeExecutions, executions)
			inputs, err := h.threadInputRepo.ListPendingForChat(ctx, project.ID)
			require.NoError(t, err)
			assert.Equal(t, beforeInputs, inputs)
			active, err := h.execRepo.FindLatestActiveChatExecution(ctx, project.ID)
			require.NoError(t, err)
			require.NotNil(t, active)
			assert.Equal(t, activeExec.ID, active.ID)
			assert.Equal(t, models.ExecRunning, active.Status)
			assert.Equal(t, "active multipart API chat", active.PromptSent)
			assert.Zero(t, mock.CallCount())
			assert.NoDirExists(t, filepath.Join(uploadsDir, "chat", "pending"))
		})
	}
}

func TestAPIChatMessage_RejectsWhitespaceOnlyMessageWithActiveTurn(t *testing.T) {
	h, e, llmConfigRepo, env := setupTestHandlerWithStores(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, llmConfigRepo)
	project := createProject(t, h, "API Chat Active Whitespace Project")
	activeTask := createTask(t, h, project.ID, "Active API Chat", func(task *models.Task) {
		task.Category = models.CategoryChat
		task.Status = models.StatusRunning
		task.AgentID = &agent.ID
	})
	activeExec := createExec(t, h, activeTask.ID, agent.ID, func(exec *models.Execution) {
		exec.Status = models.ExecRunning
		exec.PromptSent = "active API chat"
	})
	existingInput := &models.ThreadInput{
		Scope:          models.ThreadInputScopeChat,
		ProjectID:      project.ID,
		RunExecutionID: activeExec.ID,
		AgentConfigID:  agent.ID,
		InputMode:      models.ThreadInputModeQueued,
		InputStatus:    models.ThreadInputPending,
		Content:        "existing queued input",
		ChatMode:       models.ChatModeOrchestrate,
	}
	require.NoError(t, h.threadInputRepo.CreateQueued(ctx, existingInput))
	mock := testutil.NewMockLLMCaller()
	h.llmSvc.SetLLMCaller(mock)

	beforeTasks, err := h.taskRepo.ListByProject(ctx, project.ID, "")
	require.NoError(t, err)
	beforeExecutions, err := env.Fixtures.ProjectExecutions(ctx, project.ID, 50)
	require.NoError(t, err)
	beforeInputs, err := h.threadInputRepo.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)

	whitespaceMessages := []struct {
		name    string
		message string
	}{
		{name: "spaces", message: "   "},
		{name: "tabs", message: "\t\t"},
		{name: "newlines", message: "\n\r\n"},
		{name: "mixed", message: " \t\n\r "},
	}
	for _, tc := range whitespaceMessages {
		t.Run(tc.name, func(t *testing.T) {
			form := url.Values{}
			form.Set("message", tc.message)
			form.Set("project_id", project.ID)
			req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assertAPIChatMessageRequired(t, rec)
			tasks, err := h.taskRepo.ListByProject(ctx, project.ID, "")
			require.NoError(t, err)
			assert.Equal(t, beforeTasks, tasks)
			executions, err := env.Fixtures.ProjectExecutions(ctx, project.ID, 50)
			require.NoError(t, err)
			assert.Equal(t, beforeExecutions, executions)
			inputs, err := h.threadInputRepo.ListPendingForChat(ctx, project.ID)
			require.NoError(t, err)
			assert.Equal(t, beforeInputs, inputs)
			active, err := h.execRepo.FindLatestActiveChatExecution(ctx, project.ID)
			require.NoError(t, err)
			require.NotNil(t, active)
			assert.Equal(t, activeExec.ID, active.ID)
			assert.Equal(t, models.ExecRunning, active.Status)
			assert.Equal(t, "active API chat", active.PromptSent)
			assert.Zero(t, mock.CallCount())
		})
	}
}

func TestAPIChatMessage_AllowsPaddedNonWhitespaceMessage(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	createAgent(t, llmConfigRepo)
	project := createProject(t, h, "API Chat Padded Message Project")
	mock := testutil.NewMockLLMCaller()
	providerCalled := make(chan struct{}, 1)
	mock.OnCall = func(context.Context, testutil.MockLLMCall) {
		providerCalled <- struct{}{}
	}
	h.llmSvc.SetLLMCaller(mock)

	message := " \tvalid API chat message\n "
	form := url.Values{}
	form.Set("message", message)
	form.Set("project_id", project.ID)
	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var response ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	assert.Equal(t, "processing", response.Status)
	assert.False(t, response.Queued)

	select {
	case <-providerCalled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for padded message to reach the provider")
	}
	execution, err := h.execRepo.GetByID(ctx, response.MessageID)
	require.NoError(t, err)
	require.NotNil(t, execution)
	assert.Equal(t, message, execution.PromptSent)
	task, err := h.taskRepo.GetByID(ctx, execution.TaskID)
	require.NoError(t, err)
	require.NotNil(t, task)
	assert.Equal(t, message, task.Prompt)
}

func assertAPIChatMessageRequired(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	var response map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	assert.Equal(t, "message is required", response["error"])
}

func TestAPIChatMessage_MissingProjectID(t *testing.T) {
	_, e, _ := setupTestHandler(t)

	form := url.Values{}
	form.Set("message", "Hello world")

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)

	var resp map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "project_id is required", resp["error"])
}

func TestAPIChatMessage_ProjectNotFound(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	// Create an agent so we can get past the agent check
	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	form := url.Values{}
	form.Set("message", "Hello world")
	form.Set("project_id", "nonexistent-project-id")

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)

	var resp map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "project not found", resp["error"])
}

func TestAPIChatMessage_TextOnly_CreatesTaskAndExecution(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	// Create an agent
	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	// Get default project
	projects, err := h.projectSvc.List(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, projects)
	projectID := projects[0].ID

	form := url.Values{}
	form.Set("message", "Create a task to fix the login bug")
	form.Set("project_id", projectID)

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	// Should return 201 immediately (async processing)
	body := rec.Body.String()
	t.Logf("Response code: %d, body: %s", rec.Code, body)
	assert.Equal(t, http.StatusCreated, rec.Code)

	// Verify the async accepted response format
	var resp ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "processing", resp.Status)
	assert.False(t, resp.Queued)
	assert.NotEmpty(t, resp.MessageID)
	assert.Contains(t, resp.StatusURL, "/api/chat/message/")

	// Verify a chat task was created
	tasks, err := h.taskRepo.ListByProject(ctx, projectID, "")
	require.NoError(t, err)

	var chatTask *models.Task
	for i := range tasks {
		if tasks[i].Category == models.CategoryChat {
			chatTask = &tasks[i]
			break
		}
	}

	require.NotNil(t, chatTask, "expected chat task to be created")
	assert.Equal(t, models.CategoryChat, chatTask.Category)
	assert.Equal(t, "Create a task to fix the login bug", chatTask.Prompt)
	assert.Equal(t, projectID, chatTask.ProjectID)
}

func TestAPIChatMessage_UnsupportedFileType(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	// Create multipart form with a .exe file
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Check this file")
	writer.WriteField("project_id", projectID)

	part, err := writer.CreateFormFile("attachments", "malware.exe")
	require.NoError(t, err)
	part.Write([]byte("fake exe content"))
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)

	var resp map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Contains(t, resp["error"], "not allowed")
}

func TestAPIChatMessage_FileSizeExceeded(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	// Create multipart form with an oversized file
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Check this file")
	writer.WriteField("project_id", projectID)

	// Create a file that exceeds the 10MB limit
	part, err := writer.CreateFormFile("attachments", "large.png")
	require.NoError(t, err)
	// Write slightly more than 10MB
	largeData := make([]byte, apiMaxFileSize+1)
	part.Write(largeData)
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)

	var resp map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "request body too large", resp["error"])
}

func TestAPIChatMessage_OversizedMultipartRequestIsRejectedBeforeSideEffects(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	projects, err := h.projectSvc.List(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, projects)
	projectID := projects[0].ID
	tmpMultipartDir := t.TempDir()
	t.Setenv("TMPDIR", tmpMultipartDir)

	req, body, _ := newSizedMultipartUploadRequest(t, http.MethodPost, "/api/chat/message", map[string]string{
		"message":    "Check this large upload",
		"project_id": projectID,
	}, "attachments", "too-large.txt", "text/plain", attachmentRequestLimit(apiMaxFileSize, apiMaxFilesPerReq), true)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	assert.Equal(t, int64(0), body.bytesRead)
	chatHistory, err := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NoError(t, err)
	assert.Empty(t, chatHistory)
	pendingRoot := filepath.Join(uploadsDir, "chat", "pending")
	if _, err := os.Stat(pendingRoot); !os.IsNotExist(err) {
		t.Fatalf("expected no pending attachment root, stat err=%v", err)
	}
	assertDirEmpty(t, tmpMultipartDir)
}

func TestAPIChatMessage_OversizedMultipartWithSplitFileHeaderIsBounded(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	projects, err := h.projectSvc.List(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, projects)
	projectID := projects[0].ID
	tmpMultipartDir := t.TempDir()
	t.Setenv("TMPDIR", tmpMultipartDir)

	req, body, totalSize := newSizedMultipartUploadRequestWithFilePrefix(t, http.MethodPost, "/api/chat/message", map[string]string{
		"message":    "Check this large upload",
		"project_id": projectID,
	}, "attachments", "too-large.txt", "text/plain", 30<<20, invalidMultipartBoundaryPayloadPrefix(), false)
	body.limitReadChunkSize(1)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	maxRead := attachmentRequestLimit(apiMaxFileSize, 1) + 1
	assert.LessOrEqual(t, body.bytesRead, maxRead)
	assert.Less(t, body.bytesRead, totalSize)
	chatHistory, err := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NoError(t, err)
	assert.Empty(t, chatHistory)
	pendingRoot := filepath.Join(uploadsDir, "chat", "pending")
	if _, err := os.Stat(pendingRoot); !os.IsNotExist(err) {
		t.Fatalf("expected no pending attachment root, stat err=%v", err)
	}
	assertDirEmpty(t, tmpMultipartDir)
}

func TestAPIChatMessage_WithImageAttachment(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	// Create multipart form with an image attachment
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Look at this screenshot")
	writer.WriteField("project_id", projectID)

	part, err := writer.CreateFormFile("attachments", "screenshot.png")
	require.NoError(t, err)
	pngData := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A} // PNG magic bytes
	part.Write(pngData)
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	// Should return 201 with attachment URLs
	body := rec.Body.String()
	t.Logf("Response code: %d, body: %s", rec.Code, body)
	assert.Equal(t, http.StatusCreated, rec.Code)

	var resp ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "processing", resp.Status)
	assert.NotEmpty(t, resp.MessageID)

	// Verify chat task was created
	tasks, err := h.taskRepo.ListByProject(ctx, projectID, "")
	require.NoError(t, err)

	var chatTask *models.Task
	for i := range tasks {
		if tasks[i].Category == models.CategoryChat {
			chatTask = &tasks[i]
			break
		}
	}
	require.NotNil(t, chatTask, "expected chat task to be created")

	// Verify execution was created
	chatHistory, err := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NoError(t, err)
	require.NotEmpty(t, chatHistory)

	// Verify attachment was saved
	execID := chatHistory[0].ID
	attachments, err := h.chatAttachmentRepo.ListByExecution(ctx, execID)
	require.NoError(t, err)
	require.Len(t, attachments, 1)
	assert.Equal(t, "screenshot.png", attachments[0].FileName)
	assert.Equal(t, "image/png", attachments[0].MediaType)

	// Verify file exists on disk
	assert.FileExists(t, attachments[0].FilePath)
}

func TestAPIChatMessage_WithMultipleAttachments(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	// Create multipart form with multiple attachments
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Check these files")
	writer.WriteField("project_id", projectID)

	// Image file
	part1, err := writer.CreateFormFile("attachments", "screenshot.png")
	require.NoError(t, err)
	part1.Write([]byte{0x89, 0x50, 0x4E, 0x47})

	// Text file
	part2, err := writer.CreateFormFile("attachments", "notes.txt")
	require.NoError(t, err)
	part2.Write([]byte("These are my notes about the bug."))

	// Markdown file
	part3, err := writer.CreateFormFile("attachments", "readme.md")
	require.NoError(t, err)
	part3.Write([]byte("# README\nSome content"))

	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	body := rec.Body.String()
	t.Logf("Response code: %d, body: %s", rec.Code, body)
	assert.Equal(t, http.StatusCreated, rec.Code)

	// Verify all attachments were saved
	chatHistory, err := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NoError(t, err)
	require.NotEmpty(t, chatHistory)

	execID := chatHistory[0].ID
	attachments, err := h.chatAttachmentRepo.ListByExecution(ctx, execID)
	require.NoError(t, err)
	assert.Len(t, attachments, 3)

	// Verify each file
	fileNames := make(map[string]bool)
	for _, att := range attachments {
		fileNames[att.FileName] = true
		assert.FileExists(t, att.FilePath)
	}
	assert.True(t, fileNames["screenshot.png"], "expected screenshot.png attachment")
	assert.True(t, fileNames["notes.txt"], "expected notes.txt attachment")
	assert.True(t, fileNames["readme.md"], "expected readme.md attachment")
}

func TestAPIChatMessage_AllowsPaddedBoundaryDelimiterWhitespace(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, err := h.projectSvc.List(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, projects)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	files := []taskAttachmentTestFile{
		{name: "padded-first.pdf", contentType: "text/plain", content: bytes.Repeat([]byte("a"), 14<<20)},
		{name: "padded-second.pdf", contentType: "text/plain", content: bytes.Repeat([]byte("b"), 14<<20)},
	}
	body, contentType := newPaddedDelimiterMultipartBody(t, map[string]string{
		"message":    "Check these padded boundary files",
		"project_id": projectID,
	}, "attachments", files)
	require.Greater(t, int64(body.Len()), attachmentRequestLimit(apiMaxFileSize, 1))
	require.LessOrEqual(t, int64(body.Len()), attachmentRequestLimit(apiMaxFileSize, apiMaxFilesPerReq))

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	chatHistory, err := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NoError(t, err)
	require.NotEmpty(t, chatHistory)
	attachments, err := h.chatAttachmentRepo.ListByExecution(ctx, chatHistory[0].ID)
	require.NoError(t, err)
	require.Len(t, attachments, 2)
	for _, attachment := range attachments {
		assert.Equal(t, int64(14<<20), attachment.FileSize)
		assert.FileExists(t, attachment.FilePath)
	}
}

func TestAPIChatMessage_NoAgents(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	// Don't create any agents — the default agent from migration 003 exists,
	// so we delete it to simulate no agents available.
	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	// Delete all agents via repo
	agents, _ := h.llmConfigRepo.List(ctx)
	for _, a := range agents {
		h.llmConfigRepo.Delete(ctx, a.ID)
	}

	form := url.Values{}
	form.Set("message", "Hello")
	form.Set("project_id", projectID)

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	// Should fail because no agents configured
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	var resp map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Contains(t, resp["error"], "no agents available")
}

func TestAPIChatMessage_HydratesSingleConfiguredModelWithoutEmbeddingCatalog(t *testing.T) {
	db := teststores.New(t, teststores.WithIOCounting())
	counter := db.IO
	wired := wireTestHandler(t, db.Stores, testHandlerOptions{})
	h, e, llmConfigRepo := wired.Handler, wired.Echo, wired.LLMConfigRepo
	ctx := targetOwnerContext(t)
	teststores.ClearLLMConfigs(t, db.LLMConfigs)

	largeProviderJSON := strings.Repeat("large-provider-json", 4096)
	agent := &models.LLMConfig{
		Name: "Hydrated API Chat Model", Provider: models.ProviderTest, AuthMethod: models.AuthMethodAPIKey,
		Model: "claude-sonnet-api-chat", APIKey: "secret-api-key", OAuthAccessToken: "secret-oauth-token",
		OAuthRefreshToken: "secret-refresh-token", OAuthClientSecret: "secret-client-secret",
		BaseURL: "https://example.com/v1/", ExtraHeadersJSON: `{"X-Secret":"value"}`,
		ExtraBodyJSON: largeProviderJSON, CustomAuthConfigJSON: `{"signing_secret":"secret"}`,
		CustomAuthStateJSON: `{"access":"secret"}`, MixtureConfigJSON: `{"large":"` + largeProviderJSON + `"}`,
		IsDefault: true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, err := h.projectSvc.List(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, projects)
	projectID := projects[0].ID

	mock := testutil.NewMockLLMCaller()
	providerCalled := make(chan struct{}, 1)
	mock.OnCall = func(context.Context, testutil.MockLLMCall) {
		providerCalled <- struct{}{}
	}
	h.llmSvc.SetLLMCaller(mock)

	form := url.Values{}
	form.Set("message", "Hello from compact API chat")
	form.Set("project_id", projectID)

	counter.Reset()
	counter.SetEnabled(true)
	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	counter.SetEnabled(false)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	select {
	case <-providerCalled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mock provider call")
	}

	require.Equal(t, 1, counter.Snapshot().ModelSelectionReads)
	call := mock.LastCall()
	require.Equal(t, agent.ID, call.Agent.ID)
	require.Equal(t, "secret-api-key", call.Agent.APIKey)
	require.Equal(t, "secret-oauth-token", call.Agent.OAuthAccessToken)
	require.Equal(t, "secret-refresh-token", call.Agent.OAuthRefreshToken)
	require.Equal(t, "secret-client-secret", call.Agent.OAuthClientSecret)
	require.Equal(t, largeProviderJSON, call.Agent.ExtraBodyJSON)
	require.NotEmpty(t, call.Agent.CustomAuthConfigJSON)
	require.NotEmpty(t, call.Agent.CustomAuthStateJSON)
	require.NotEmpty(t, call.Agent.MixtureConfigJSON)

	request := mock.LastAgentRequest()
	require.NotContains(t, request.ChatSystemContext, agent.Name)
	require.NotContains(t, request.ChatSystemContext, "Available models")
	require.NotContains(t, request.ChatSystemContext, "Available Agent definitions")
	require.NotContains(t, request.ChatSystemContext, "Current tasks in this project")
	require.NotContains(t, request.ChatSystemContext, "secret-api-key")
	require.NotContains(t, request.ChatSystemContext, largeProviderJSON)
}

func TestAPIChatMessage_MultipleModelsDefaultFallbackHydratesSelectedModel(t *testing.T) {
	h, e, llmConfigRepo, db := setupTestHandlerWithStores(t)
	ctx := targetOwnerContext(t)
	teststores.ClearLLMConfigs(t, db.LLMConfigs)

	nonDefault := &models.LLMConfig{
		Name: "API Chat Non Default Opus", Provider: models.ProviderTest, Model: "claude-opus-non-default",
		APIKey: "non-default-secret",
	}
	require.NoError(t, llmConfigRepo.Create(ctx, nonDefault))
	defaultModel := &models.LLMConfig{
		Name: "API Chat Default Opus", Provider: models.ProviderTest, Model: "claude-opus-default",
		APIKey: "default-secret", ExtraBodyJSON: `{"execution":"config"}`, IsDefault: true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, defaultModel))

	projects, err := h.projectSvc.List(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, projects)

	mock := testutil.NewMockLLMCaller()
	providerCalled := make(chan struct{}, 1)
	mock.OnCall = func(context.Context, testutil.MockLLMCall) {
		providerCalled <- struct{}{}
	}
	h.llmSvc.SetLLMCaller(mock)

	form := url.Values{}
	form.Set("message", "rename this")
	form.Set("project_id", projects[0].ID)
	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	select {
	case <-providerCalled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mock provider call")
	}
	call := mock.LastCall()
	require.Equal(t, defaultModel.ID, call.Agent.ID)
	require.Equal(t, "default-secret", call.Agent.APIKey)
	require.Equal(t, `{"execution":"config"}`, call.Agent.ExtraBodyJSON)
}

func TestAPIChatMessage_QueuedBehindActiveTurnStoresSelectedModelWithoutFullList(t *testing.T) {
	db := teststores.New(t, teststores.WithIOCounting())
	counter := db.IO
	wired := wireTestHandler(t, db.Stores, testHandlerOptions{})
	h, e, llmConfigRepo := wired.Handler, wired.Echo, wired.LLMConfigRepo
	ctx := targetOwnerContext(t)
	teststores.ClearLLMConfigs(t, db.LLMConfigs)

	agent := &models.LLMConfig{
		Name: "Queued API Chat Model", Provider: models.ProviderTest, Model: "claude-sonnet-queued",
		APIKey: "queued-secret", ExtraBodyJSON: strings.Repeat("queued-large", 4096), IsDefault: true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	projects, err := h.projectSvc.List(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, projects)
	projectID := projects[0].ID

	chatTask := &models.Task{ProjectID: projectID, Title: "Active Chat", Prompt: "active", Status: models.StatusRunning, Category: models.CategoryChat}
	require.NoError(t, h.taskRepo.Create(ctx, chatTask))
	activeExec := &models.Execution{TaskID: chatTask.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	require.NoError(t, h.execRepo.Create(ctx, activeExec))

	form := url.Values{}
	form.Set("message", "queue me")
	form.Set("project_id", projectID)
	counter.Reset()
	counter.SetEnabled(true)
	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	counter.SetEnabled(false)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var resp ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.True(t, resp.Queued)
	queued, err := h.threadInputRepo.GetByID(ctx, resp.MessageID)
	require.NoError(t, err)
	require.NotNil(t, queued)
	require.Equal(t, agent.ID, queued.AgentConfigID)
	require.Equal(t, 1, counter.Snapshot().ModelSelectionReads)
	require.Zero(t, counter.Snapshot().ModelFullCatalogReads)
}

func TestAPIChatMessage_QueuedPromotionHydratesSelectedModelWithoutEmbeddingCatalog(t *testing.T) {
	db := teststores.New(t, teststores.WithIOCounting())
	counter := db.IO
	wired := wireTestHandler(t, db.Stores, testHandlerOptions{})
	h, e, llmConfigRepo := wired.Handler, wired.Echo, wired.LLMConfigRepo
	wireStreamingIdentity(h, db.Stores)
	ctx := targetOwnerContext(t)
	teststores.ClearLLMConfigs(t, db.LLMConfigs)

	largeProviderJSON := strings.Repeat("queued-promotion-large", 4096)
	agent := &models.LLMConfig{
		Name: "Queued Promotion API Chat Model", Provider: models.ProviderTest, AuthMethod: models.AuthMethodAPIKey,
		Model: "claude-sonnet-queued-promotion", APIKey: "queued-promotion-secret",
		OAuthAccessToken: "queued-promotion-token", OAuthRefreshToken: "queued-promotion-refresh",
		OAuthClientSecret: "queued-promotion-client-secret", BaseURL: "https://example.com/v1/",
		ExtraHeadersJSON: `{"X-Secret":"value"}`, ExtraBodyJSON: largeProviderJSON,
		CustomAuthConfigJSON: `{"signing_secret":"secret"}`, CustomAuthStateJSON: `{"access":"secret"}`,
		MixtureConfigJSON: `{"large":"` + largeProviderJSON + `"}`, IsDefault: true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	projects, err := h.projectSvc.List(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, projects)
	projectID := projects[0].ID

	chatTask := &models.Task{ProjectID: projectID, Title: "Active Chat", Prompt: "active", Status: models.StatusRunning, Category: models.CategoryChat}
	require.NoError(t, h.taskRepo.Create(ctx, chatTask))
	activeExec := &models.Execution{TaskID: chatTask.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	require.NoError(t, h.execRepo.Create(ctx, activeExec))

	form := url.Values{}
	form.Set("message", "queue promotion")
	form.Set("project_id", projectID)
	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var resp ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.True(t, resp.Queued)

	require.NoError(t, h.execRepo.Complete(ctx, activeExec.ID, models.ExecCompleted, "active done", "", 0, 0))
	mock := testutil.NewMockLLMCaller()
	providerCalled := make(chan struct{}, 1)
	mock.OnCall = func(context.Context, testutil.MockLLMCall) {
		providerCalled <- struct{}{}
	}
	h.llmSvc.SetLLMCaller(mock)

	counter.Reset()
	counter.SetEnabled(true)
	h.PromoteQueuedChatInput(projectID)
	select {
	case <-providerCalled:
	case <-time.After(5 * time.Second):
		counter.SetEnabled(false)
		t.Fatal("timed out waiting for queued promotion provider call")
	}
	counter.SetEnabled(false)

	require.Zero(t, counter.Snapshot().ModelFullCatalogReads)
	call := mock.LastCall()
	require.Equal(t, agent.ID, call.Agent.ID)
	require.Equal(t, "queued-promotion-secret", call.Agent.APIKey)
	require.Equal(t, "queued-promotion-token", call.Agent.OAuthAccessToken)
	require.Equal(t, "queued-promotion-refresh", call.Agent.OAuthRefreshToken)
	require.Equal(t, "queued-promotion-client-secret", call.Agent.OAuthClientSecret)
	require.Equal(t, largeProviderJSON, call.Agent.ExtraBodyJSON)
	require.NotEmpty(t, call.Agent.CustomAuthConfigJSON)
	require.NotEmpty(t, call.Agent.CustomAuthStateJSON)
	require.NotEmpty(t, call.Agent.MixtureConfigJSON)

	request := mock.LastAgentRequest()
	require.NotContains(t, request.ChatSystemContext, agent.Name)
	require.NotContains(t, request.ChatSystemContext, "Available models")
	require.NotContains(t, request.ChatSystemContext, "Available Agent definitions")
	require.NotContains(t, request.ChatSystemContext, "Current tasks in this project")
	require.NotContains(t, request.ChatSystemContext, "queued-promotion-secret")
	require.NotContains(t, request.ChatSystemContext, largeProviderJSON)
}

func TestAPIChatMessage_ResponseFormat(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	form := url.Values{}
	form.Set("message", "Hello")
	form.Set("project_id", projectID)

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	// Should return 201 for async processing
	assert.Equal(t, http.StatusCreated, rec.Code)

	// The response should be JSON
	contentType := rec.Header().Get("Content-Type")
	assert.Contains(t, contentType, "application/json")

	var resp ChatMessageAcceptedResponse
	err := json.Unmarshal(rec.Body.Bytes(), &resp)
	require.NoError(t, err, "response should be valid JSON")

	// Verify async accepted response fields
	assert.Equal(t, "processing", resp.Status)
	assert.NotEmpty(t, resp.MessageID)
	assert.Contains(t, resp.StatusURL, "/api/chat/message/"+resp.MessageID)
}

func TestAPIChatMessage_AttachmentURLsInResponse(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	// Create multipart form with attachment
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Check this image")
	writer.WriteField("project_id", projectID)

	part, err := writer.CreateFormFile("attachments", "test.png")
	require.NoError(t, err)
	part.Write([]byte{0x89, 0x50, 0x4E, 0x47})
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	body := rec.Body.String()
	t.Logf("Response code: %d, body: %s", rec.Code, body)

	// Should return 201 with attachment URLs in the accepted response
	assert.Equal(t, http.StatusCreated, rec.Code)

	var resp ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.AttachmentURLs, 1)
	assert.Contains(t, resp.AttachmentURLs[0], "/chat/attachments/")
	assert.Contains(t, resp.AttachmentURLs[0], "/download")

	// Verify attachment was saved in DB
	chatHistory, _ := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NotEmpty(t, chatHistory)
	atts, _ := h.chatAttachmentRepo.ListByExecution(ctx, chatHistory[0].ID)
	assert.Len(t, atts, 1)
}

func TestIsAllowedFileType(t *testing.T) {
	tests := []struct {
		filename string
		allowed  bool
	}{
		// Images
		{"photo.jpg", true},
		{"photo.jpeg", true},
		{"photo.JPG", true},
		{"screenshot.png", true},
		{"animation.gif", true},
		{"image.webp", true},
		// Documents
		{"document.pdf", true},
		{"notes.txt", true},
		{"readme.md", true},
		{"data.csv", true},
		// Code files (now allowed)
		{"code.go", true},
		{"page.html", true},
		{"style.css", true},
		{"script.js", true},
		{"app.py", true},
		{"app.ts", true},
		{"component.jsx", true},
		{"component.tsx", true},
		{"lib.rs", true},
		{"Main.java", true},
		{"config.json", true},
		{"config.yaml", true},
		{"config.yml", true},
		{"deploy.sh", true},
		{"query.sql", true},
		// Rejected
		{"script.exe", false},
		{"archive.zip", false},
		{"binary.bin", false},
		{"image.svg", true},
		{"noext", false},
		{"app.wasm", false},
		{"lib.so", false},
	}

	for _, tc := range tests {
		t.Run(tc.filename, func(t *testing.T) {
			result := isAllowedFileType(tc.filename)
			assert.Equal(t, tc.allowed, result, "isAllowedFileType(%q)", tc.filename)
		})
	}
}

func TestAPIChatMessage_SavesFilesToDisk(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	// Create multipart form with a text attachment
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Save this file")
	writer.WriteField("project_id", projectID)

	textContent := "This is the file content for testing"
	part, err := writer.CreateFormFile("attachments", "test.txt")
	require.NoError(t, err)
	part.Write([]byte(textContent))
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	t.Logf("Response code: %d", rec.Code)
	assert.Equal(t, http.StatusCreated, rec.Code)

	// Verify file was saved to disk
	chatHistory, _ := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NotEmpty(t, chatHistory)

	execID := chatHistory[0].ID
	attachments, _ := h.chatAttachmentRepo.ListByExecution(ctx, execID)
	require.Len(t, attachments, 1)

	// Verify the file exists and has correct content
	savedContent, err := os.ReadFile(attachments[0].FilePath)
	require.NoError(t, err)
	assert.Equal(t, textContent, string(savedContent))

	// Verify the file is in the right directory structure
	assert.Contains(t, attachments[0].FilePath, filepath.Join("chat", execID))
}

func TestAPIChatMessage_PDFFileType(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	// Create multipart form with a PDF
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Check this document")
	writer.WriteField("project_id", projectID)

	part, err := writer.CreateFormFile("attachments", "document.pdf")
	require.NoError(t, err)
	part.Write([]byte("%PDF-1.4 fake pdf content"))
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	t.Logf("Response code: %d", rec.Code)
	assert.Equal(t, http.StatusCreated, rec.Code)

	// Verify PDF attachment was saved
	chatHistory, _ := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NotEmpty(t, chatHistory)

	attachments, _ := h.chatAttachmentRepo.ListByExecution(ctx, chatHistory[0].ID)
	require.Len(t, attachments, 1)
	assert.Equal(t, "document.pdf", attachments[0].FileName)
	assert.Equal(t, "application/pdf", attachments[0].MediaType)
}

func TestAPIChatMessageStatus_NotFound(t *testing.T) {
	_, e, _ := setupTestHandler(t)

	req := httptest.NewRequest(http.MethodGet, "/api/chat/message/nonexistent-id", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)

	var resp map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "message not found", resp["error"])
}

func TestAPIChatMessage_QueuesBehindActiveTurn(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, llmConfigRepo)
	project := createProject(t, h, "API Chat Queue Project")
	activeTask := createTask(t, h, project.ID, "API Active Chat", func(tk *models.Task) {
		tk.Category = models.CategoryChat
		tk.Status = models.StatusRunning
		tk.AgentID = &agent.ID
	})
	activeExec := createExec(t, h, activeTask.ID, agent.ID, func(ex *models.Execution) {
		ex.Status = models.ExecRunning
		ex.PromptSent = "active api chat"
	})

	form := url.Values{}
	form.Set("message", "queued api chat")
	form.Set("project_id", project.ID)
	form.Set("agent_id", agent.ID)
	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code)
	var resp ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "queued", resp.Status)
	assert.True(t, resp.Queued)
	assert.NotEqual(t, activeExec.ID, resp.MessageID)
	input, err := h.threadInputRepo.GetByID(ctx, resp.MessageID)
	require.NoError(t, err)
	require.NotNil(t, input)
	assert.Equal(t, models.ThreadInputModeQueued, input.InputMode)
	assert.Equal(t, models.ThreadInputPending, input.InputStatus)
	assert.Equal(t, activeExec.ID, input.RunExecutionID)
}

func TestAPIChatMessage_QueuesBehindActiveTurnWithAttachments(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, llmConfigRepo)
	project := createProject(t, h, "API Chat Queue Attachments Project")
	activeTask := createTask(t, h, project.ID, "API Active Chat Attachments", func(tk *models.Task) {
		tk.Category = models.CategoryChat
		tk.Status = models.StatusRunning
		tk.AgentID = &agent.ID
	})
	activeExec := createExec(t, h, activeTask.ID, agent.ID, func(ex *models.Execution) {
		ex.Status = models.ExecRunning
		ex.PromptSent = "active api chat"
	})

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	require.NoError(t, writer.WriteField("message", "queued api chat with file"))
	require.NoError(t, writer.WriteField("project_id", project.ID))
	part, err := writer.CreateFormFile("attachments", "queued.txt")
	require.NoError(t, err)
	_, err = part.Write([]byte("queued attachment content"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code)
	var resp ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "queued", resp.Status)
	input, err := h.threadInputRepo.GetByID(ctx, resp.MessageID)
	require.NoError(t, err)
	require.NotNil(t, input)
	assert.Equal(t, activeExec.ID, input.RunExecutionID)
	require.NotEmpty(t, input.AttachmentSessionID)
	entries, err := os.ReadDir(filepath.Join(uploadsDir, "chat", "pending", input.AttachmentSessionID))
	require.NoError(t, err)
	require.Len(t, entries, 2)
	names, err := apiChatPendingNames(filepath.Join(uploadsDir, "chat", "pending", input.AttachmentSessionID))
	require.NoError(t, err)
	require.Len(t, names, 1)
	for _, name := range names {
		assert.Equal(t, "queued.txt", name)
	}
}

func TestAPIChatMessage_QueuedAttachmentMetadataFailureRemovesPendingSession(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var options []teststores.Option
			if production {
				options = append(options, teststores.WithProductionTopology())
			}
			h, e, llmConfigRepo, db := setupTestHandlerWithStores(t, options...)
			agent := createAgent(t, llmConfigRepo)
			project := createProject(t, h, "API Chat Queue Rollback Project")
			activeTask := createTask(t, h, project.ID, "API Active Chat Rollback", func(tk *models.Task) {
				tk.Category = models.CategoryChat
				tk.Status = models.StatusRunning
				tk.AgentID = &agent.ID
			})
			createExec(t, h, activeTask.ID, agent.ID, func(ex *models.Execution) {
				ex.Status = models.ExecRunning
				ex.PromptSent = "active api chat"
			})
			require.NoError(t, db.Fixtures.SetQueuedInputCreationFailure(context.Background(), "", true))

			var buf bytes.Buffer
			writer := multipart.NewWriter(&buf)
			require.NoError(t, writer.WriteField("message", "queued api chat rollback"))
			require.NoError(t, writer.WriteField("project_id", project.ID))
			part, err := writer.CreateFormFile("attachments", "queued.txt")
			require.NoError(t, err)
			_, err = part.Write([]byte("queued attachment content"))
			require.NoError(t, err)
			require.NoError(t, writer.Close())

			req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			require.Equal(t, http.StatusInternalServerError, rec.Code)

			retiredSessions, err := db.Fixtures.RetiredAttachmentSessions(context.Background())
			require.NoError(t, err)
			require.Len(t, retiredSessions, 1)
			retiredSessionID := retiredSessions[0]
			require.NotEmpty(t, retiredSessionID)
			require.NoDirExists(t, filepath.Join(uploadsDir, "chat", "pending", retiredSessionID))
		})
	}
}

func TestAPIChatMessage_ImmediateAttachmentMetadataFailureRemovesFile(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var options []teststores.Option
			if production {
				options = append(options, teststores.WithProductionTopology())
			}
			h, e, llmConfigRepo, db := setupTestHandlerWithStores(t, options...)
			createAgent(t, llmConfigRepo)
			project := createProject(t, h, "API Chat Immediate Rollback Project")
			require.NoError(t, db.Fixtures.FailChatAttachmentCreation(context.Background()))

			var buf bytes.Buffer
			writer := multipart.NewWriter(&buf)
			require.NoError(t, writer.WriteField("message", "immediate api chat rollback"))
			require.NoError(t, writer.WriteField("project_id", project.ID))
			part, err := writer.CreateFormFile("attachments", "immediate.txt")
			require.NoError(t, err)
			_, err = part.Write([]byte("immediate attachment content"))
			require.NoError(t, err)
			require.NoError(t, writer.Close())

			req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			require.Equal(t, http.StatusInternalServerError, rec.Code)
			var files []string
			require.NoError(t, filepath.Walk(filepath.Join(uploadsDir, "chat"), func(path string, info os.FileInfo, walkErr error) error {
				if walkErr != nil {
					if os.IsNotExist(walkErr) {
						return nil
					}
					return walkErr
				}
				if !info.IsDir() {
					files = append(files, path)
				}
				return nil
			}))
			require.Empty(t, files, "failed immediate metadata publication must remove its file")
			chatEntries, readErr := os.ReadDir(filepath.Join(uploadsDir, "chat"))
			if !os.IsNotExist(readErr) {
				require.NoError(t, readErr)
				require.Empty(t, chatEntries, "failed immediate metadata publication must remove its empty execution directory")
			}
		})
	}
}

func TestAPIChatMessage_MultipartAttachmentDirectoryFailureTerminalizesAndUnblocksChat(t *testing.T) {
	h, e, llmConfigRepo := setupStreamingHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, llmConfigRepo)
	project := createProject(t, h, "API Chat Directory Failure Project")

	originalUploadsDir := uploadsDir
	blockedUploadsDir := filepath.Join(t.TempDir(), "uploads-file")
	require.NoError(t, os.WriteFile(blockedUploadsDir, []byte("not a directory"), 0600))
	uploadsDir = blockedUploadsDir
	defer func() { uploadsDir = originalUploadsDir }()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	require.NoError(t, writer.WriteField("message", "directory failure message"))
	require.NoError(t, writer.WriteField("project_id", project.ID))
	part, err := writer.CreateFormFile("attachments", "failure.txt")
	require.NoError(t, err)
	_, err = part.Write([]byte("attachment content"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	var errorResponse map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errorResponse))
	assert.Equal(t, "failed to create upload directory", errorResponse["error"])

	chatHistory, err := h.execRepo.ListChatHistory(ctx, project.ID, 50)
	require.NoError(t, err)
	require.Len(t, chatHistory, 1)
	failedExec := chatHistory[0]
	assert.Equal(t, models.ExecFailed, failedExec.Status)
	statusReq := httptest.NewRequest(http.MethodGet, "/api/chat/message/"+failedExec.ID, nil)
	statusRec := httptest.NewRecorder()
	e.ServeHTTP(statusRec, statusReq)
	require.Equal(t, http.StatusOK, statusRec.Code)
	var statusResponse ChatMessageStatusResponse
	require.NoError(t, json.Unmarshal(statusRec.Body.Bytes(), &statusResponse))
	assert.Equal(t, "failed", statusResponse.Status)
	active, err := h.execRepo.FindLatestActiveChatExecution(ctx, project.ID)
	require.NoError(t, err)
	assert.Nil(t, active)
	failedTask, err := h.taskRepo.GetByID(ctx, failedExec.TaskID)
	require.NoError(t, err)
	require.NotNil(t, failedTask)
	assert.Equal(t, models.StatusFailed, failedTask.Status)

	uploadsDir = originalUploadsDir
	providerCalled := make(chan struct{}, 1)
	mock := testutil.NewMockLLMCaller()
	mock.OnCall = func(context.Context, testutil.MockLLMCall) {
		providerCalled <- struct{}{}
	}
	h.llmSvc.SetLLMCaller(mock)
	secondForm := url.Values{}
	secondForm.Set("message", "subsequent message")
	secondForm.Set("project_id", project.ID)
	secondForm.Set("agent_id", agent.ID)
	secondReq := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(secondForm.Encode()))
	secondReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	secondRec := httptest.NewRecorder()
	e.ServeHTTP(secondRec, secondReq)

	require.Equal(t, http.StatusCreated, secondRec.Code, secondRec.Body.String())
	var secondResponse ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(secondRec.Body.Bytes(), &secondResponse))
	assert.Equal(t, "processing", secondResponse.Status)
	assert.False(t, secondResponse.Queued)
	assert.NotEqual(t, failedExec.ID, secondResponse.MessageID)
	select {
	case <-providerCalled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the subsequent message to reach the provider")
	}
	require.Eventually(t, func() bool {
		execution, err := h.execRepo.GetByID(ctx, secondResponse.MessageID)
		return err == nil && execution != nil && execution.Status == models.ExecCompleted
	}, 5*time.Second, 25*time.Millisecond, "subsequent message should finish after bypassing the failed turn")
}

func TestAPIChatMessageStatus_Queued(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, llmConfigRepo)
	project := createProject(t, h, "API Chat Queued Status Project")
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "queued"}
	require.NoError(t, h.threadInputRepo.CreateQueued(ctx, input))

	req := httptest.NewRequest(http.MethodGet, "/api/chat/message/"+input.ID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	var resp ChatMessageStatusResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "queued", resp.Status)
}

func TestAPIChatMessageStatus_AppliedQueuedFollowsPromotedExecution(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, llmConfigRepo)
	project := createProject(t, h, "API Chat Applied Queued Status Project")
	chatTask := createTask(t, h, project.ID, "Promoted Chat", func(tk *models.Task) {
		tk.Category = models.CategoryChat
		tk.AgentID = &agent.ID
	})
	exec := createExec(t, h, chatTask.ID, agent.ID, func(ex *models.Execution) {
		ex.Status = models.ExecRunning
	})
	require.NoError(t, h.execRepo.Complete(ctx, exec.ID, models.ExecCompleted, "promoted response", "", 7, 11))
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "queued"}
	require.NoError(t, h.threadInputRepo.CreateQueued(ctx, input))
	require.NoError(t, h.threadInputRepo.MarkApplied(ctx, input.ID, exec.ID, exec.ID))

	req := httptest.NewRequest(http.MethodGet, "/api/chat/message/"+input.ID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	var resp ChatMessageStatusResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, exec.ID, resp.MessageID)
	assert.Equal(t, "completed", resp.Status)
	assert.Equal(t, "promoted response", resp.Response)
	assert.Equal(t, 7, resp.TokensUsed)
	assert.Equal(t, int64(11), resp.DurationMs)
}

func TestAPIChatMessageStatus_Processing(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	// Create a running execution directly
	task := &models.Task{
		ProjectID: projectID,
		Title:     "Test Chat",
		Prompt:    "Hello",
		Status:    models.StatusPending,
		Category:  models.CategoryChat,
		AgentID:   &agent.ID,
	}
	require.NoError(t, h.taskRepo.Create(ctx, task))

	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "Hello",
	}
	require.NoError(t, h.execRepo.Create(ctx, exec))

	// Poll for status
	req := httptest.NewRequest(http.MethodGet, "/api/chat/message/"+exec.ID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	var resp ChatMessageStatusResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "processing", resp.Status)
	assert.Equal(t, exec.ID, resp.MessageID)
	assert.Empty(t, resp.Response)
}

func TestAPIChatMessageStatus_CompletedManyTaskMarkersUsesCompactQueries(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t, teststores.WithIOCounting())
	counter := db.IO
	execID, expectedTaskIDs := setupAPIChatStatusMarkerFixture(t, h, db, 25, false)

	counter.Reset()
	counter.SetEnabled(true)
	rec := serveAPIChatMessageStatusCompact(t, h, e, execID)
	counter.SetEnabled(false)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp ChatMessageStatusResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "completed", resp.Status)
	assert.Equal(t, execID, resp.MessageID)
	assert.Equal(t, expectedTaskIDs, resp.TaskIDs)

	assertAPIChatStatusIO(t, db, 1)
}

func TestAPIChatMessageStatus_CompletedWithoutTaskMarkersSkipsTaskLookup(t *testing.T) {
	h, e, llmConfigRepo, db := setupTestHandlerWithStores(t, teststores.WithIOCounting())
	counter := db.IO
	ctx := targetOwnerContext(t)
	agent := createAgentTB(t, llmConfigRepo)
	project := createProjectTB(t, h, "API Chat Status No Markers Project")
	chatTask := createTaskTB(t, h, project.ID, "No Marker Chat", func(tk *models.Task) {
		tk.Category = models.CategoryChat
		tk.Status = models.StatusCompleted
		tk.AgentID = &agent.ID
	})
	exec := &models.Execution{TaskID: chatTask.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: strings.Repeat("prompt ", 1024)}
	require.NoError(t, h.execRepo.Create(ctx, exec))
	require.NoError(t, h.execRepo.Complete(ctx, exec.ID, models.ExecCompleted, "AI response text", "", 100, 2500))
	require.NoError(t, setAPIChatStatusHeavyExecutionFields(ctx, db, exec.ID))

	counter.Reset()
	counter.SetEnabled(true)
	rec := serveAPIChatMessageStatusCompact(t, h, e, exec.ID)
	counter.SetEnabled(false)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp ChatMessageStatusResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "completed", resp.Status)
	assert.Equal(t, "AI response text", resp.Response)
	assert.Empty(t, resp.TaskIDs)
	assertAPIChatStatusIO(t, db, 0)
}

func BenchmarkAPIChatMessageStatusCompactProjection(b *testing.B) {
	h, e, _, db := setupTestHandlerWithStores(b, teststores.WithIOCounting())
	counter := db.IO
	execID, _ := setupAPIChatStatusMarkerFixture(b, h, db, 25, true)

	counter.SetEnabled(true)
	serveAPIChatMessageStatusCompact(b, h, e, execID)
	counter.SetEnabled(false)
	statementCount := counter.Snapshot().Requests

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		serveAPIChatMessageStatusCompact(b, h, e, execID)
	}
	b.ReportMetric(float64(statementCount), "sqlite-statements/op")
}

func setupAPIChatStatusMarkerFixture(tb testing.TB, h *Handler, db *teststores.Env, markerCount int, large bool) (string, []string) {
	tb.Helper()
	ctx := targetOwnerContext(tb)
	agent := createAgentTB(tb, h.llmConfigRepo)
	project := createProjectTB(tb, h, "API Chat Status Marker Project")

	largeTaskPayload := "task prompt"
	if large {
		largeTaskPayload = strings.Repeat("large task payload ", 4096)
	}
	taskIDs := make([]string, 0, markerCount)
	for i := 0; i < markerCount; i++ {
		task := createTaskTB(tb, h, project.ID, fmt.Sprintf("Referenced Task %02d", i), func(tk *models.Task) {
			tk.Category = models.CategoryBacklog
			tk.Status = models.StatusPending
			tk.Prompt = largeTaskPayload
			tk.ChainConfig = largeTaskPayload
			tk.SwarmConfig = largeTaskPayload
		})
		taskIDs = append(taskIDs, task.ID)
	}
	chatMarkerTask := createTaskTB(tb, h, project.ID, "Referenced Chat Task", func(tk *models.Task) {
		tk.Category = models.CategoryChat
		tk.Status = models.StatusCompleted
		tk.Prompt = largeTaskPayload
		tk.ChainConfig = largeTaskPayload
		tk.SwarmConfig = largeTaskPayload
	})
	chatTask := createTaskTB(tb, h, project.ID, "Status Chat Execution", func(tk *models.Task) {
		tk.Category = models.CategoryChat
		tk.Status = models.StatusCompleted
		tk.AgentID = &agent.ID
		tk.Prompt = largeTaskPayload
	})

	var output strings.Builder
	expected := make([]string, 0, markerCount+1)
	for i, taskID := range taskIDs {
		fmt.Fprintf(&output, "created task %02d [TASK_ID:%s]\n", i, taskID)
		expected = append(expected, taskID)
		if i == 5 {
			fmt.Fprintf(&output, "duplicate marker [TASK_ID:%s]\n", taskIDs[0])
			expected = append(expected, taskIDs[0])
		}
	}
	fmt.Fprintf(&output, "chat task should be hidden [TASK_ID:%s]\n", chatMarkerTask.ID)
	fmt.Fprintln(&output, "missing task should be hidden [TASK_ID:missing-task-id]")

	promptSent := "chat prompt"
	if large {
		promptSent = strings.Repeat("large prompt sent ", 8192)
	}
	exec := &models.Execution{TaskID: chatTask.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: promptSent}
	require.NoError(tb, h.execRepo.Create(ctx, exec))
	require.NoError(tb, h.execRepo.Complete(ctx, exec.ID, models.ExecCompleted, output.String(), "", 123, 4567))
	require.NoError(tb, setAPIChatStatusHeavyExecutionFields(ctx, db, exec.ID))
	return exec.ID, expected
}

func setAPIChatStatusHeavyExecutionFields(ctx context.Context, db *teststores.Env, execID string) error {
	largeReasoning := strings.Repeat("large reasoning content ", 8192)
	largeDiff := strings.Repeat("large diff output ", 8192)
	execs := db.Executions
	if err := execs.ReplaceReasoningReplay(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), execID, largeReasoning, nil); err != nil {
		return err
	}
	return execs.UpdateDiffOutput(ctx, execID, largeDiff)
}

func serveAPIChatMessageStatusCompact(tb testing.TB, h *Handler, e *echo.Echo, execID string) *httptest.ResponseRecorder {
	tb.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/chat/message/"+execID, nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(bootstrapRequest(req), rec)
	c.SetParamNames("id")
	c.SetParamValues(execID)
	require.NoError(tb, h.APIChatMessageStatus(c))
	return rec
}

func assertAPIChatStatusIO(t *testing.T, env *teststores.Env, wantTasks int) {
	t.Helper()
	stats := env.IO.Snapshot()
	require.Equal(t, 1, stats.APIChatStatusReads)
	require.Equal(t, 1, stats.ExecutionReads)
	require.Equal(t, wantTasks, stats.TaskMarkerReads)
	require.Equal(t, wantTasks, stats.TaskReads)
}

func TestAPIChatMessageStatus_Failed(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	// Create a failed execution
	task := &models.Task{
		ProjectID: projectID,
		Title:     "Test Chat",
		Prompt:    "Hello",
		Status:    models.StatusFailed,
		Category:  models.CategoryChat,
		AgentID:   &agent.ID,
	}
	require.NoError(t, h.taskRepo.Create(ctx, task))

	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "Hello",
	}
	require.NoError(t, h.execRepo.Create(ctx, exec))

	// Fail the execution
	require.NoError(t, h.execRepo.Complete(ctx, exec.ID, models.ExecFailed, "", "LLM connection timeout", 0, 5000))

	// Poll for status
	req := httptest.NewRequest(http.MethodGet, "/api/chat/message/"+exec.ID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	var resp ChatMessageStatusResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "failed", resp.Status)
	assert.Equal(t, exec.ID, resp.MessageID)
	assert.Equal(t, "LLM connection timeout", resp.Error)
	assert.Equal(t, int64(5000), resp.DurationMs)
}

func TestAPIChatMessageStatus_Cancelled(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{Name: "Test Agent", Provider: models.ProviderTest, Model: "test-model", APIKey: "test-key", MaxTokens: 4096, Temperature: 1.0, IsDefault: true}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID
	task := &models.Task{ProjectID: projectID, Title: "Test Chat", Prompt: "Hello", Status: models.StatusCancelled, Category: models.CategoryChat, AgentID: &agent.ID}
	require.NoError(t, h.taskRepo.Create(ctx, task))
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "Hello"}
	require.NoError(t, h.execRepo.Create(ctx, exec))
	require.NoError(t, h.execRepo.Complete(ctx, exec.ID, models.ExecCancelled, "partial output", "cancelled", 0, 1500))

	req := httptest.NewRequest(http.MethodGet, "/api/chat/message/"+exec.ID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	var resp ChatMessageStatusResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "cancelled", resp.Status)
	assert.Equal(t, "cancelled", resp.Error)
	assert.Equal(t, "partial output", resp.Response)
	assert.Equal(t, int64(1500), resp.DurationMs)
}

func TestAPIChatMessage_AsyncReturns201(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	form := url.Values{}
	form.Set("message", "What is the meaning of life?")
	form.Set("project_id", projectID)

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	// Must return 201 Created, not 200
	assert.Equal(t, http.StatusCreated, rec.Code)

	var resp ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	// Verify the accepted response structure
	assert.Equal(t, "processing", resp.Status)
	assert.NotEmpty(t, resp.MessageID)
	assert.Equal(t, "/api/chat/message/"+resp.MessageID, resp.StatusURL)

	// Verify the status endpoint works for this message
	statusReq := httptest.NewRequest(http.MethodGet, resp.StatusURL, nil)
	statusRec := httptest.NewRecorder()
	e.ServeHTTP(statusRec, statusReq)

	assert.Equal(t, http.StatusOK, statusRec.Code)

	var statusResp ChatMessageStatusResponse
	require.NoError(t, json.Unmarshal(statusRec.Body.Bytes(), &statusResp))
	assert.Equal(t, resp.MessageID, statusResp.MessageID)
	// Status can be processing or already terminal depending on async timing
	assert.Contains(t, []string{"processing", "completed", "failed"}, statusResp.Status)
}

func TestAPIChatMessage_WithGoCodeAttachment(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	// Create multipart form with a Go source file
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Review this Go code for bugs")
	writer.WriteField("project_id", projectID)

	goCode := `package main

import "fmt"

func main() {
	fmt.Println("Hello, World!")
}
`
	part, err := writer.CreateFormFile("attachments", "main.go")
	require.NoError(t, err)
	part.Write([]byte(goCode))
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code)

	// Verify attachment was saved
	chatHistory, err := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NoError(t, err)
	require.NotEmpty(t, chatHistory)

	execID := chatHistory[0].ID
	attachments, err := h.chatAttachmentRepo.ListByExecution(ctx, execID)
	require.NoError(t, err)
	require.Len(t, attachments, 1)
	assert.Equal(t, "main.go", attachments[0].FileName)
	assert.Equal(t, "text/x-go", attachments[0].MediaType)

	// Verify file content on disk
	savedContent, readErr := os.ReadFile(attachments[0].FilePath)
	require.NoError(t, readErr)
	assert.Equal(t, goCode, string(savedContent))
}

func TestAPIChatMessage_WithPythonCodeAttachment(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Help fix this Python script")
	writer.WriteField("project_id", projectID)

	pyCode := "def hello():\n    print('Hello')\n\nhello()\n"
	part, err := writer.CreateFormFile("attachments", "script.py")
	require.NoError(t, err)
	part.Write([]byte(pyCode))
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code)

	chatHistory, _ := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NotEmpty(t, chatHistory)
	attachments, _ := h.chatAttachmentRepo.ListByExecution(ctx, chatHistory[0].ID)
	require.Len(t, attachments, 1)
	assert.Equal(t, "script.py", attachments[0].FileName)
	assert.Equal(t, "text/x-python", attachments[0].MediaType)
}

func TestAPIChatMessage_WithMixedCodeAndImageAttachments(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "This screenshot shows the error from this code")
	writer.WriteField("project_id", projectID)

	// Image attachment
	part1, _ := writer.CreateFormFile("attachments", "error.png")
	part1.Write([]byte{0x89, 0x50, 0x4E, 0x47})

	// Code attachment
	part2, _ := writer.CreateFormFile("attachments", "handler.go")
	part2.Write([]byte("package handler\n\nfunc broken() {\n}\n"))

	// Config attachment
	part3, _ := writer.CreateFormFile("attachments", "config.yaml")
	part3.Write([]byte("server:\n  port: 8080\n"))

	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code)

	chatHistory, _ := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NotEmpty(t, chatHistory)
	attachments, _ := h.chatAttachmentRepo.ListByExecution(ctx, chatHistory[0].ID)
	assert.Len(t, attachments, 3)

	fileNames := make(map[string]string) // name -> mediaType
	for _, att := range attachments {
		fileNames[att.FileName] = att.MediaType
	}
	assert.Equal(t, "image/png", fileNames["error.png"])
	assert.Equal(t, "text/x-go", fileNames["handler.go"])
	assert.Equal(t, "text/x-yaml", fileNames["config.yaml"])
}

func TestAPIChatMessage_WithJSONAttachment(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Parse this JSON config")
	writer.WriteField("project_id", projectID)

	part, _ := writer.CreateFormFile("attachments", "config.json")
	part.Write([]byte(`{"database": {"host": "localhost", "port": 5432}}`))
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code)

	chatHistory, _ := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NotEmpty(t, chatHistory)
	attachments, _ := h.chatAttachmentRepo.ListByExecution(ctx, chatHistory[0].ID)
	require.Len(t, attachments, 1)
	assert.Equal(t, "config.json", attachments[0].FileName)
	assert.Equal(t, "application/json", attachments[0].MediaType)
}

func TestAPIChatMessage_WithSQLAttachment(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Review this migration")
	writer.WriteField("project_id", projectID)

	part, _ := writer.CreateFormFile("attachments", "migration.sql")
	part.Write([]byte("CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT NOT NULL);"))
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code)

	chatHistory, _ := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NotEmpty(t, chatHistory)
	attachments, _ := h.chatAttachmentRepo.ListByExecution(ctx, chatHistory[0].ID)
	require.Len(t, attachments, 1)
	assert.Equal(t, "migration.sql", attachments[0].FileName)
	assert.Equal(t, "text/x-sql", attachments[0].MediaType)
}

func TestAPIChatMessage_TooManyFiles(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	// Create multipart form with more than apiMaxFilesPerReq files
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Check all these files")
	writer.WriteField("project_id", projectID)

	for i := 0; i < apiMaxFilesPerReq+1; i++ {
		part, _ := writer.CreateFormFile("attachments", fmt.Sprintf("file%d.txt", i))
		part.Write([]byte("content"))
	}
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)

	var resp map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Contains(t, resp["error"], "maximum")
}

func TestAPIChatMessage_CopyChatAttachmentsToTask(t *testing.T) {
	h, _, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	// Create a chat task and execution
	chatTask := &models.Task{
		ProjectID: projectID,
		Title:     "Chat test",
		Prompt:    "test message",
		Status:    models.StatusPending,
		Category:  models.CategoryChat,
		AgentID:   &agent.ID,
	}
	require.NoError(t, h.taskRepo.Create(ctx, chatTask))

	exec := &models.Execution{
		TaskID:        chatTask.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "test message",
	}
	require.NoError(t, h.execRepo.Create(ctx, exec))

	// Create attachment files in the chat execution directory
	execDir := filepath.Join(tmpDir, "chat", exec.ID)
	require.NoError(t, os.MkdirAll(execDir, 0755))

	// Create a Go file attachment
	goContent := "package main\n\nfunc main() {}\n"
	require.NoError(t, os.WriteFile(filepath.Join(execDir, "main.go"), []byte(goContent), 0644))

	chatAtt1 := &models.ChatAttachment{
		ExecutionID: exec.ID,
		FileName:    "main.go",
		FilePath:    filepath.Join(execDir, "main.go"),
		MediaType:   "text/x-go",
		FileSize:    int64(len(goContent)),
	}
	require.NoError(t, h.chatAttachmentRepo.Create(ctx, chatAtt1))

	// Create a target task that would be created by AI
	targetTask := &models.Task{
		ProjectID: projectID,
		Title:     "Fix the bug in main.go",
		Prompt:    "Fix the bug described in the chat",
		Status:    models.StatusPending,
		Category:  models.CategoryBacklog,
		AgentID:   &agent.ID,
	}
	require.NoError(t, h.taskRepo.Create(ctx, targetTask))

	// Copy attachments to the target task
	copiedCount, err := h.copyChatAttachmentsToTask(ctx, exec.ID, targetTask.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, copiedCount)

	// Verify the attachment was copied
	taskAttachments, err := h.attachmentRepo.ListByTask(ctx, targetTask.ID)
	require.NoError(t, err)
	require.Len(t, taskAttachments, 1)
	assert.Equal(t, "main.go", taskAttachments[0].FileName)
	assert.Equal(t, "text/x-go", taskAttachments[0].MediaType)

	// Verify file exists on disk in task directory
	assert.FileExists(t, taskAttachments[0].FilePath)
	assert.Contains(t, taskAttachments[0].FilePath, filepath.Join("tasks", targetTask.ID))

	// Verify the task prompt was updated with attachment reference
	updatedTask, err := h.taskRepo.GetByID(ctx, targetTask.ID)
	require.NoError(t, err)
	assert.Contains(t, updatedTask.Prompt, "[Attached files:")
	assert.Contains(t, updatedTask.Prompt, "main.go (path: ")
	// Verify the path is absolute (starts with tmpDir since uploadsDir was set to tmpDir)
	assert.Contains(t, updatedTask.Prompt, filepath.Join(tmpDir, "tasks", targetTask.ID, "main.go"))
}

func TestAPIChatMessage_CopyChatAttachmentsToTask_MultipleFiles(t *testing.T) {
	h, _, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	// Create execution and attachments
	chatTask := &models.Task{
		ProjectID: projectID,
		Title:     "Chat test",
		Prompt:    "test",
		Status:    models.StatusPending,
		Category:  models.CategoryChat,
		AgentID:   &agent.ID,
	}
	require.NoError(t, h.taskRepo.Create(ctx, chatTask))

	exec := &models.Execution{
		TaskID:        chatTask.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "test",
	}
	require.NoError(t, h.execRepo.Create(ctx, exec))

	execDir := filepath.Join(tmpDir, "chat", exec.ID)
	require.NoError(t, os.MkdirAll(execDir, 0755))

	// Create multiple attachment files
	files := map[string]string{
		"main.go":     "package main\n",
		"config.yaml": "port: 8080\n",
		"notes.txt":   "Bug description\n",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(execDir, name), []byte(content), 0644))
		att := &models.ChatAttachment{
			ExecutionID: exec.ID,
			FileName:    name,
			FilePath:    filepath.Join(execDir, name),
			MediaType:   "text/plain",
			FileSize:    int64(len(content)),
		}
		require.NoError(t, h.chatAttachmentRepo.Create(ctx, att))
	}

	// Create target task
	targetTask := &models.Task{
		ProjectID: projectID,
		Title:     "Fix issues",
		Prompt:    "Fix the reported issues",
		Status:    models.StatusPending,
		Category:  models.CategoryBacklog,
		AgentID:   &agent.ID,
	}
	require.NoError(t, h.taskRepo.Create(ctx, targetTask))

	// Copy all attachments
	copiedCount, err := h.copyChatAttachmentsToTask(ctx, exec.ID, targetTask.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, copiedCount)

	// Verify all files were copied
	taskAttachments, err := h.attachmentRepo.ListByTask(ctx, targetTask.ID)
	require.NoError(t, err)
	assert.Len(t, taskAttachments, 3)

	// Verify the task prompt references all files
	updatedTask, err := h.taskRepo.GetByID(ctx, targetTask.ID)
	require.NoError(t, err)
	assert.Contains(t, updatedTask.Prompt, "[Attached files:")
	for name := range files {
		assert.Contains(t, updatedTask.Prompt, name)
	}
}

func TestAPIChatMessage_CopyChatAttachmentsToTask_NoAttachments(t *testing.T) {
	h, _, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	// Create a task and execution with no attachments
	chatTask := &models.Task{
		ProjectID: projectID,
		Title:     "Chat test",
		Prompt:    "test",
		Status:    models.StatusPending,
		Category:  models.CategoryChat,
		AgentID:   &agent.ID,
	}
	require.NoError(t, h.taskRepo.Create(ctx, chatTask))

	exec := &models.Execution{
		TaskID:        chatTask.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "test",
	}
	require.NoError(t, h.execRepo.Create(ctx, exec))

	targetTask := &models.Task{
		ProjectID: projectID,
		Title:     "Target task",
		Prompt:    "Original prompt",
		Status:    models.StatusPending,
		Category:  models.CategoryBacklog,
		AgentID:   &agent.ID,
	}
	require.NoError(t, h.taskRepo.Create(ctx, targetTask))

	// Copy with no attachments — should return 0 and not modify the task prompt
	copiedCount, err := h.copyChatAttachmentsToTask(ctx, exec.ID, targetTask.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, copiedCount)

	// Verify task prompt was NOT modified
	updatedTask, err := h.taskRepo.GetByID(ctx, targetTask.ID)
	require.NoError(t, err)
	assert.Equal(t, "Original prompt", updatedTask.Prompt)
}

func TestIsAllowedFileType_CodeFiles(t *testing.T) {
	codeFiles := []struct {
		filename string
		allowed  bool
	}{
		{"main.go", true},
		{"script.py", true},
		{"app.js", true},
		{"component.tsx", true},
		{"lib.rs", true},
		{"Main.java", true},
		{"main.c", true},
		{"main.cpp", true},
		{"header.h", true},
		{"app.rb", true},
		{"index.php", true},
		{"app.swift", true},
		{"app.kt", true},
		{"deploy.sh", true},
		{"setup.bash", true},
		{"query.sql", true},
		{"page.html", true},
		{"style.css", true},
		{"style.scss", true},
		{"config.xml", true},
		{"data.json", true},
		{"config.yaml", true},
		{"config.yml", true},
		{"config.toml", true},
		{"config.ini", true},
		{"settings.cfg", true},
		{"nginx.conf", true},
		{"app.log", true},
		{"changes.diff", true},
		{"fix.patch", true},
		{"data.csv", true},
		// Still rejected
		{"binary.exe", false},
		{"archive.zip", false},
		{"image.svg", true},
		{"binary.bin", false},
		{"app.wasm", false},
	}

	for _, tc := range codeFiles {
		t.Run(tc.filename, func(t *testing.T) {
			result := isAllowedFileType(tc.filename)
			assert.Equal(t, tc.allowed, result, "isAllowedFileType(%q)", tc.filename)
		})
	}
}

func TestAPIChatMessage_WithShellScriptAttachment(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Review this deployment script")
	writer.WriteField("project_id", projectID)

	part, _ := writer.CreateFormFile("attachments", "deploy.sh")
	part.Write([]byte("#!/bin/bash\nset -e\ndocker build -t myapp .\n"))
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code)

	chatHistory, _ := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NotEmpty(t, chatHistory)
	attachments, _ := h.chatAttachmentRepo.ListByExecution(ctx, chatHistory[0].ID)
	require.Len(t, attachments, 1)
	assert.Equal(t, "deploy.sh", attachments[0].FileName)
	assert.Equal(t, "text/x-shellscript", attachments[0].MediaType)
}

func TestAPIChatMessage_WithCSVAttachment(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	tmpDir := t.TempDir()
	oldUploadsDir := uploadsDir
	uploadsDir = tmpDir
	defer func() { uploadsDir = oldUploadsDir }()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	writer.WriteField("message", "Analyze this data")
	writer.WriteField("project_id", projectID)

	part, _ := writer.CreateFormFile("attachments", "data.csv")
	part.Write([]byte("name,value\nalpha,1\nbeta,2\n"))
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code)

	chatHistory, _ := h.execRepo.ListChatHistory(ctx, projectID, 50)
	require.NotEmpty(t, chatHistory)
	attachments, _ := h.chatAttachmentRepo.ListByExecution(ctx, chatHistory[0].ID)
	require.Len(t, attachments, 1)
	assert.Equal(t, "data.csv", attachments[0].FileName)
	assert.Equal(t, "text/csv", attachments[0].MediaType)
}

func TestAPIChatMessage_BypassesProjectCapacity(t *testing.T) {
	h, e, llmConfigRepo := setupStreamingHandler(t)

	// Create an agent
	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(testOrgContext(t), agent))

	// Create a project with max_workers=1
	project := &models.Project{
		Name:       "Test Project",
		MaxWorkers: intPtr(1),
	}
	err := h.projectSvc.Create(testOrgContext(t), project)
	require.NoError(t, err)

	// Wire projectRepo into workerSvc so project limits are enforced
	h.workerSvc.SetProjectRepo(h.projectRepo)

	// Acquire the project's worker slot to simulate task workers at capacity
	acquired := h.workerSvc.TryAcquireProjectSlot(project.ID)
	require.True(t, acquired, "should acquire project slot")
	defer h.workerSvc.ReleaseProjectSlot(project.ID)

	// API chat should still work even when project capacity is full
	form := url.Values{}
	form.Set("message", "Hello, agent!")
	form.Set("project_id", project.ID)

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	// Chat bypasses task worker limits — should succeed (201 Created)
	assert.Equal(t, http.StatusCreated, rec.Code, "API chat should not be blocked by project worker capacity")
}

func TestAPIChatMessage_BroadcastsChatResponseDone(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	// Set up chat broadcaster so we can verify events are published
	cb := events.NewChatBroadcaster()
	h.SetChatBroadcaster(cb)

	// Subscribe to receive events
	sub, err := cb.Subscribe()
	require.NoError(t, err)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	form := url.Values{}
	form.Set("message", "Test broadcast message")
	form.Set("project_id", projectID)

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusCreated, rec.Code)

	var resp ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	execID := resp.MessageID

	// Collect events: expect ChatNewMessage immediately, then ChatResponseDone after processing
	var gotNewMessage, gotResponseDone bool
	timeout := time.After(10 * time.Second)
	for !gotNewMessage || !gotResponseDone {
		select {
		case evt := <-sub:
			if evt.ExecID == execID {
				switch evt.Type {
				case events.ChatNewMessage:
					gotNewMessage = true
					assert.Equal(t, "api", evt.Source)
					assert.Equal(t, "Test broadcast message", evt.Message)
				case events.ChatResponseDone:
					gotResponseDone = true
				}
			}
		case <-timeout:
			t.Fatalf("timed out waiting for events: gotNewMessage=%v gotResponseDone=%v", gotNewMessage, gotResponseDone)
		}
	}

	assert.True(t, gotNewMessage, "should receive ChatNewMessage event")
	assert.True(t, gotResponseDone, "should receive ChatResponseDone event (API path uses shared processStreamingResponse)")
}

func TestAPIChatMessage_UsesSharedProcessingPath(t *testing.T) {
	// Verify that the API chat message uses the shared processStreamingResponse path
	// by checking that the execution completes and task status is updated properly
	// (the shared path updates task status BEFORE git diff capture).
	h, e, llmConfigRepo := setupStreamingHandler(t)
	ctx := targetOwnerContext(t)

	cb := events.NewChatBroadcaster()
	h.SetChatBroadcaster(cb)

	sub, err := cb.Subscribe()
	require.NoError(t, err)

	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	projects, _ := h.projectSvc.List(ctx)
	projectID := projects[0].ID

	form := url.Values{}
	form.Set("message", "Simple test message")
	form.Set("project_id", projectID)

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code)

	var resp ChatMessageAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	// Wait for ChatResponseDone to confirm processing completed
	timeout := time.After(10 * time.Second)
	for {
		select {
		case evt := <-sub:
			if evt.ExecID == resp.MessageID && evt.Type == events.ChatResponseDone {
				// Processing completed — verify execution and task state
				exec, err := h.execRepo.GetByID(ctx, resp.MessageID)
				require.NoError(t, err)
				require.NotNil(t, exec)
				assert.Equal(t, models.ExecCompleted, exec.Status, "execution should be completed")

				// Verify task status was updated (shared path calls completeWithSuccess
				// which updates task status BEFORE git diff capture)
				task, err := h.taskRepo.GetByID(ctx, exec.TaskID)
				require.NoError(t, err)
				require.NotNil(t, task)
				assert.Equal(t, models.StatusCompleted, task.Status, "task should be completed")
				return
			}
		case <-timeout:
			t.Fatal("timed out waiting for ChatResponseDone — shared processing path may not be broadcasting correctly")
		}
	}
}

func TestAPIChatMessage_BypassesModelCapacity(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	// Create a project
	project := &models.Project{
		Name: "Test Project",
	}
	err := h.projectSvc.Create(ctx, project)
	require.NoError(t, err)

	// Create an agent with max_workers=1
	agent := &models.LLMConfig{
		Name:        "Test Agent",
		Provider:    models.ProviderTest,
		Model:       "claude-3-sonnet-20240229",
		APIKey:      "test-key",
		MaxTokens:   4096,
		Temperature: 1.0,
		IsDefault:   true,
		MaxWorkers:  1,
	}
	err = llmConfigRepo.Create(ctx, agent)
	require.NoError(t, err)

	// Wire llmConfigRepo into workerSvc so model limits are enforced
	h.workerSvc.SetLLMConfigRepo(h.llmConfigRepo)

	// Acquire the model's worker slot to simulate task workers at capacity
	acquired := h.workerSvc.TryAcquireModelSlot(agent.ID)
	require.True(t, acquired, "should acquire model slot")
	defer h.workerSvc.ReleaseModelSlot(agent.ID)

	// API chat should still work even when model capacity is full
	form := url.Values{}
	form.Set("message", "Hello, agent!")
	form.Set("project_id", project.ID)

	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	// Chat bypasses task worker limits — should succeed (201 Created)
	assert.Equal(t, http.StatusCreated, rec.Code, "API chat should not be blocked by model worker capacity")
}

func postAPIChatAttachments(t *testing.T, e *echo.Echo, projectID string, names []string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.WriteField("message", "read every attached report"))
	require.NoError(t, writer.WriteField("project_id", projectID))
	for i, name := range names {
		part, err := writer.CreateFormFile("attachments", name)
		require.NoError(t, err)
		_, err = fmt.Fprintf(part, "report payload %d", i)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	req := httptest.NewRequest(http.MethodPost, "/api/chat/message", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestAPIChatMessage_LongAttachmentNames(t *testing.T) {
	for _, queued := range []bool{false, true} {
		for _, size := range []int{246, 247, 250, 255} {
			for _, mixed := range []bool{false, true} {
				t.Run(fmt.Sprintf("queued=%t/bytes=%d/mixed=%t", queued, size, mixed), func(t *testing.T) {
					h, e, configs := setupStreamingHandler(t)
					ctx := targetOwnerContext(t)
					agent := createAgent(t, configs)
					project := createProject(t, h, "long attachment names")
					names := []string{strings.Repeat("a", size-4) + ".txt"}
					if mixed {
						names = append([]string{"baseline.txt"}, names...)
						// Differ only at the end of a long common prefix.
						names = append(names, strings.Repeat("a", size-5)+"b.txt")
					}
					probe := t.TempDir()
					require.NoError(t, os.WriteFile(filepath.Join(probe, names[len(names)-1]), nil, 0600))
					require.Error(t, os.WriteFile(filepath.Join(probe, strings.Repeat("x", 256)), nil, 0600), "test requires a 255-byte component limit")
					calls := make(chan testutil.MockLLMCall, 1)
					mock := testutil.NewMockLLMCaller()
					mock.OnCall = func(_ context.Context, call testutil.MockLLMCall) { calls <- call }
					h.llmSvc.SetLLMCaller(mock)
					var active *models.Execution
					if queued {
						task := createTask(t, h, project.ID, "active", func(task *models.Task) { task.Category = models.CategoryChat; task.AgentID = &agent.ID })
						active = createExec(t, h, task.ID, agent.ID, func(exec *models.Execution) { exec.Status = models.ExecRunning })
					}
					rec := postAPIChatAttachments(t, e, project.ID, names)
					require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
					var response ChatMessageAcceptedResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
					var sessionDir string
					if queued {
						require.True(t, response.Queued)
						require.Empty(t, calls)
						input, err := h.threadInputRepo.GetByID(ctx, response.MessageID)
						require.NoError(t, err)
						sessionDir = filepath.Join(uploadsDir, "chat", "pending", input.AttachmentSessionID)
						preview, _, err := h.previewPendingAttachments(input.AttachmentSessionID)
						require.NoError(t, err)
						for _, name := range names {
							require.Contains(t, preview, name)
						}
						require.NoError(t, h.execRepo.Complete(ctx, active.ID, models.ExecCompleted, "done", "done", 0, 0))
						h.PromoteQueuedChatInput(project.ID)
					} else {
						require.Len(t, response.AttachmentURLs, len(names))
					}
					var call testutil.MockLLMCall
					select {
					case call = <-calls:
					case <-time.After(5 * time.Second):
						t.Fatal("model was not started")
					}
					records, err := h.chatAttachmentRepo.ListByExecution(ctx, call.ExecID)
					require.NoError(t, err)
					require.Len(t, records, len(names))
					byName := make(map[string]models.ChatAttachment)
					paths := make(map[string]bool)
					for _, record := range records {
						byName[record.FileName] = record
						paths[record.FilePath] = true
					}
					require.Len(t, paths, len(names))
					for i, name := range names {
						record, ok := byName[name]
						require.True(t, ok, "missing original name %s", name)
						require.Equal(t, ".txt", filepath.Ext(record.FilePath))
						require.LessOrEqual(t, len(filepath.Base(record.FilePath)), 255)
						downloadURL := components.ChatAttachmentDownloadURL(record.ID, project.ID)
						if !queued {
							require.Contains(t, response.AttachmentURLs, downloadURL)
						}
						download := httptest.NewRecorder()
						e.ServeHTTP(download, httptest.NewRequest(http.MethodGet, downloadURL, nil))
						require.Equal(t, http.StatusOK, download.Code, download.Body.String())
						require.Equal(t, fmt.Sprintf("report payload %d", i), download.Body.String())
						require.Contains(t, call.Prompt, name)
						require.Contains(t, call.Prompt, record.FilePath)
					}
					if queued {
						require.NoDirExists(t, sessionDir)
					}
				})
			}
		}
	}
}

// Remove directory write permission after the first publication to force the
// second destination's creation to fail, while permitting rollback to clean up.
type failSecondAPIChatDestination struct {
	persistence.ChatAttachmentStore
	dir string
}

func (r *failSecondAPIChatDestination) Create(ctx context.Context, att *models.ChatAttachment) error {
	if err := r.ChatAttachmentStore.Create(ctx, att); err != nil {
		return err
	}
	r.dir = filepath.Dir(att.FilePath)
	return os.Chmod(r.dir, 0500)
}
func (r *failSecondAPIChatDestination) Delete(ctx context.Context, id string) error {
	if err := os.Chmod(r.dir, 0700); err != nil {
		return err
	}
	return r.ChatAttachmentStore.Delete(ctx, id)
}

func TestAPIChatMessage_SecondDestinationFailureRollsBackAndUnblocks(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions cannot force creation failure as root")
	}
	h, e, configs := setupTestHandler(t)
	createAgent(t, configs)
	project := createProject(t, h, "second destination failure")
	repo := &failSecondAPIChatDestination{ChatAttachmentStore: h.chatAttachmentRepo}
	h.chatAttachmentRepo = repo
	defer func() {
		if repo.dir != "" {
			_ = os.Chmod(repo.dir, 0700)
		}
	}()
	var calls []streamingResponseParams
	h.startStreamingResponseOverride = func(params streamingResponseParams) error { calls = append(calls, params); return nil }
	rec := postAPIChatAttachments(t, e, project.ID, []string{"first.txt", "second.txt"})
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "failed to save attachments")
	require.Empty(t, calls)
	ctx := targetOwnerContext(t)
	history, err := h.execRepo.ListChatHistory(ctx, project.ID, 50)
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Equal(t, models.ExecFailed, history[0].Status)
	task, err := h.taskRepo.GetByID(ctx, history[0].TaskID)
	require.NoError(t, err)
	require.Equal(t, models.StatusFailed, task.Status)
	records, err := h.chatAttachmentRepo.ListByExecution(ctx, history[0].ID)
	require.NoError(t, err)
	require.Empty(t, records)
	require.NoDirExists(t, repo.dir)
	active, err := h.execRepo.FindLatestActiveChatExecution(ctx, project.ID)
	require.NoError(t, err)
	require.Nil(t, active)
	h.chatAttachmentRepo = repo.ChatAttachmentStore
	next := postAPIChatAttachments(t, e, project.ID, []string{"retry.txt"})
	require.Equal(t, http.StatusCreated, next.Code, next.Body.String())
	require.Len(t, calls, 1)
}

// Fail a later metadata publication after its file has been written, then
// optionally fail deletion of the first record during request rollback.
type failAPIChatAttachmentRollback struct {
	persistence.ChatAttachmentStore
	creates         int
	retainedID      string
	failDelete      bool
	unpublishedPath string
}

func (r *failAPIChatAttachmentRollback) Create(ctx context.Context, att *models.ChatAttachment) error {
	r.creates++
	if r.creates == 3 {
		r.unpublishedPath = att.FilePath
		return fmt.Errorf("injected later attachment metadata failure")
	}
	if err := r.ChatAttachmentStore.Create(ctx, att); err != nil {
		return err
	}
	if r.creates == 1 {
		r.retainedID = att.ID
	}
	return nil
}

func (r *failAPIChatAttachmentRollback) Delete(ctx context.Context, id string) error {
	if r.failDelete && id == r.retainedID {
		return fmt.Errorf("injected metadata deletion failure")
	}
	return r.ChatAttachmentStore.Delete(ctx, id)
}

func TestAPIChatMessage_LaterAttachmentFailurePreservesReferencedFiles(t *testing.T) {
	for _, failDelete := range []bool{false, true} {
		t.Run(fmt.Sprintf("metadataDeletionFails=%t", failDelete), func(t *testing.T) {
			h, e, configs := setupTestHandler(t)
			createAgent(t, configs)
			project := createProject(t, h, "attachment rollback retention")
			repo := &failAPIChatAttachmentRollback{ChatAttachmentStore: h.chatAttachmentRepo, failDelete: failDelete}
			h.chatAttachmentRepo = repo
			var calls []streamingResponseParams
			h.startStreamingResponseOverride = func(params streamingResponseParams) error { calls = append(calls, params); return nil }

			rec := postAPIChatAttachments(t, e, project.ID, []string{"retained.txt", "removed.txt", "unpublished.txt"})
			require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "failed to save attachment metadata")
			require.Empty(t, calls, "a failed attachment batch must not start the model")
			require.Equal(t, 3, repo.creates)
			require.NotEmpty(t, repo.unpublishedPath)
			require.NoFileExists(t, repo.unpublishedPath)

			ctx := targetOwnerContext(t)
			history, err := h.execRepo.ListChatHistory(ctx, project.ID, 50)
			require.NoError(t, err)
			require.Len(t, history, 1)
			require.Equal(t, models.ExecFailed, history[0].Status)
			task, err := h.taskRepo.GetByID(ctx, history[0].TaskID)
			require.NoError(t, err)
			require.Equal(t, models.StatusFailed, task.Status)
			active, err := h.execRepo.FindLatestActiveChatExecution(ctx, project.ID)
			require.NoError(t, err)
			require.Nil(t, active)
			records, err := h.chatAttachmentRepo.ListByExecution(ctx, history[0].ID)
			require.NoError(t, err)
			execDir := filepath.Dir(repo.unpublishedPath)
			if failDelete {
				require.Len(t, records, 1)
				require.Equal(t, repo.retainedID, records[0].ID)
				require.Equal(t, "retained.txt", records[0].FileName)
				entries, err := os.ReadDir(execDir)
				require.NoError(t, err)
				require.Len(t, entries, 1, "only the still-referenced file may remain")
				require.Equal(t, filepath.Base(records[0].FilePath), entries[0].Name())
				download := httptest.NewRecorder()
				e.ServeHTTP(download, httptest.NewRequest(http.MethodGet, components.ChatAttachmentDownloadURL(records[0].ID, project.ID), nil))
				require.Equal(t, http.StatusOK, download.Code, download.Body.String())
				require.Equal(t, "report payload 0", download.Body.String())
			} else {
				require.Empty(t, records)
				require.NoDirExists(t, execDir)
			}

			h.chatAttachmentRepo = repo.ChatAttachmentStore
			next := postAPIChatAttachments(t, e, project.ID, []string{"retry.txt"})
			require.Equal(t, http.StatusCreated, next.Code, next.Body.String())
			var response ChatMessageAcceptedResponse
			require.NoError(t, json.Unmarshal(next.Body.Bytes(), &response))
			require.False(t, response.Queued)
			require.Equal(t, "processing", response.Status)
			require.Len(t, response.AttachmentURLs, 1)
			require.Len(t, calls, 1)
			require.Equal(t, response.MessageID, calls[0].ExecID)
		})
	}
}
