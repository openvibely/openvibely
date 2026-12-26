package handler

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/pkg/attachmentcontext"
	"github.com/stretchr/testify/require"
)

func TestTaskThreadFollowupSeesPanelUploadAndAttachmentsBeyondHistoryLimit(t *testing.T) {
	h, e, configs := setupTestHandler(t)
	withTaskAttachmentUploadsDir(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Panel uploads")
	task := createTask(t, h, project.ID, "Thread", func(tk *models.Task) {
		tk.Category = models.CategoryCompleted
		tk.Status = models.StatusCompleted
		tk.AgentID = &agent.ID
	})
	first := createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) {
		ex.Status = models.ExecCompleted
		ex.PromptSent = "first"
	})
	require.NoError(t, h.attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, ExecutionID: first.ID, FileName: "ancient.png", FilePath: "/missing/ancient.png", MediaType: "image/png", FileSize: 1}))
	for i := 0; i < taskThreadHistoryLimit+3; i++ {
		createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) {
			ex.Status = models.ExecCompleted
			ex.PromptSent = "turn"
			// A context reset excludes the old turn even when the provider
			// expands history beyond the handler's initial bounded window.
			ex.StartsNewContext = i == 0
		})
	}

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	fw, err := w.CreateFormFile("files", "spec.pdf")
	require.NoError(t, err)
	_, _ = fw.Write([]byte("%PDF-1.4"))
	require.NoError(t, w.Close())
	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/attachments?project_id="+url.QueryEscape(project.ID), &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	chatRows, err := h.chatAttachmentRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, chatRows)

	current := createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning; ex.IsFollowup = true })
	mock := testutil.NewMockLLMCaller()
	mock.Response, mock.TextOnly = "ok", "ok"
	h.llmSvc.SetLLMCaller(mock)
	h.processStreamingResponse(streamingResponseParams{CancellationContext: ctx, ExecID: current.ID, TaskID: task.ID, Task: task, Message: "Read the spec", Agent: *agent, ProjectID: project.ID, IsTaskFollowup: true, DeferHistoryLoad: true, suppressQueuedTurnPromotion: true})

	require.Len(t, mock.AgentRequests, 1)
	request := mock.AgentRequests[0]
	text := attachmentcontext.Text(request.Ctx)
	require.Contains(t, text, "spec.pdf")
	require.Contains(t, text, "ancient.png")
	require.NotContains(t, text, "[message ")
	require.NotContains(t, text, "[task]")
	require.Empty(t, request.Attachments, "historical files are references, not re-sent inputs")
	require.NotContains(t, request.Message, "spec.pdf")
	for _, hist := range request.ChatHistory {
		require.NotEqual(t, first.ID, hist.ID, "attachment must be included even when its turn is outside history")
	}
}

func TestTaskThreadAttachmentContextRefreshesOnAddAndDelete(t *testing.T) {
	h, _, configs := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Live attachments")
	task := createTask(t, h, project.ID, "Thread", func(tk *models.Task) { tk.Category = models.CategoryActive })
	exec := createExec(t, h, task.ID, agent.ID)
	params := streamingResponseParams{ExecID: exec.ID, TaskID: task.ID, Task: task, IsTaskFollowup: true, Message: "go"}
	_, err := h.prepareChatAttachmentContext(ctx, &params)
	require.NoError(t, err)
	reqCtx := params.withAttachmentContext(ctx)
	require.Empty(t, attachmentcontext.Text(reqCtx))

	att := &models.Attachment{TaskID: task.ID, FileName: "added.pdf", FilePath: "/missing/added.pdf", MediaType: "application/pdf", FileSize: 1}
	require.NoError(t, h.attachmentRepo.Create(ctx, att))
	require.Contains(t, attachmentcontext.Text(reqCtx), "added.pdf")

	type msg struct{ role, text string }
	read := func(m msg) (string, string) { return m.role, m.text }
	mk := func(s string) msg { return msg{"user", s} }
	history := attachmentcontext.Ensure(reqCtx, []msg{{"user", "go"}}, read, mk)
	require.Len(t, history, 2)

	require.NoError(t, h.attachmentRepo.Delete(ctx, att.ID))
	require.Empty(t, attachmentcontext.Text(reqCtx))
	history = attachmentcontext.Ensure(reqCtx, append(history, msg{"assistant", "done"}), read, mk)
	require.Len(t, history, 4)
	require.Contains(t, history[0].text, "added.pdf", "already-sent context is not rewritten")
	require.Contains(t, history[len(history)-1].text, "No files are currently attached")
	require.NotContains(t, history[len(history)-1].text, "added.pdf")
}

func TestMessageAttachmentsRouteByConversationType(t *testing.T) {
	for _, tc := range []struct {
		category models.TaskCategory
		thread   bool
	}{{models.CategoryChat, false}, {models.CategoryActive, true}, {models.CategoryBacklog, true}} {
		t.Run(string(tc.category), func(t *testing.T) {
			h, _, configs := setupTestHandler(t)
			useTempUploadsDir(t)
			ctx := targetOwnerContext(t)
			agent := createAgent(t, configs)
			project := createProject(t, h, "Routing")
			task := createTask(t, h, project.ID, "Conversation", func(tk *models.Task) { tk.Category = tc.category })
			exec := createExec(t, h, task.ID, agent.ID)
			pending := filepath.Join(uploadsDir, "chat", "pending", "0123456789abcdef0123456789abcdef")
			require.NoError(t, os.MkdirAll(pending, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(pending, "doc.pdf"), []byte("%PDF"), 0o644))

			_, _, display, err := h.processAttachmentsWithReturn(ctx, "0123456789abcdef0123456789abcdef", exec.ID)
			require.NoError(t, err)
			require.Len(t, display, 1)
			taskRows, err := h.attachmentRepo.ListByTask(ctx, task.ID)
			require.NoError(t, err)
			chatRows, err := h.chatAttachmentRepo.ListByExecution(ctx, exec.ID)
			require.NoError(t, err)
			if tc.thread {
				require.Len(t, taskRows, 1)
				require.Equal(t, exec.ID, taskRows[0].ExecutionID)
				require.Equal(t, display[0].ID, taskRows[0].ID)
				require.Empty(t, chatRows)
				require.True(t, strings.HasPrefix(taskRows[0].FilePath, filepath.Join(uploadsDir, "chat", exec.ID)))
			} else {
				require.Empty(t, taskRows)
				require.Len(t, chatRows, 1)
			}
		})
	}
}

func TestCopyMessageAttachmentsToTaskFromTaskThread(t *testing.T) {
	h, _, configs := setupTestHandler(t)
	useTempUploadsDir(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Thread task creation")
	thread := createTask(t, h, project.ID, "Thread", func(tk *models.Task) { tk.Category = models.CategoryActive })
	exec := createExec(t, h, thread.ID, agent.ID)
	pending := filepath.Join(uploadsDir, "chat", "pending", "0123456789abcdef0123456789abcdef")
	require.NoError(t, os.MkdirAll(pending, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pending, "doc.pdf"), []byte("%PDF"), 0o644))
	_, _, _, err := h.processAttachmentsWithReturn(ctx, "0123456789abcdef0123456789abcdef", exec.ID)
	require.NoError(t, err)

	target := createTask(t, h, project.ID, "Created", func(tk *models.Task) { tk.Category = models.CategoryBacklog })
	copied, err := h.copyChatAttachmentsToTask(ctx, exec.ID, target.ID)
	require.NoError(t, err)
	require.Equal(t, 1, copied)
	rows, err := h.attachmentRepo.ListByTask(ctx, target.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "doc.pdf", rows[0].FileName)
	require.Empty(t, rows[0].ExecutionID)
	require.FileExists(t, rows[0].FilePath)
}

func TestTaskThreadFollowupHookFilesIncludeSwarmParent(t *testing.T) {
	h, _, configs := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Shared files")
	parent := createTask(t, h, project.ID, "Parent", func(task *models.Task) {
		task.Category = models.CategoryActive
		task.SwarmRole = models.SwarmRoleParent
	})
	worker := createTask(t, h, project.ID, "Worker", func(task *models.Task) {
		task.Category = models.CategoryActive
		task.SwarmRole = models.SwarmRoleWorker
		task.ParentTaskID = &parent.ID
	})
	exec := createExec(t, h, worker.ID, agent.ID)
	own := models.Attachment{TaskID: worker.ID, FileName: "worker.txt", FilePath: "/files/worker.txt", MediaType: "text/plain"}
	shared := models.Attachment{TaskID: parent.ID, FileName: "parent.pdf", FilePath: "/files/parent.pdf", MediaType: "application/pdf"}
	for _, file := range []*models.Attachment{&own, &shared} {
		require.NoError(t, h.attachmentRepo.Create(ctx, file))
	}
	params := streamingResponseParams{TaskID: worker.ID, Task: worker, ExecID: exec.ID, IsTaskFollowup: true, Message: "Review files", ImageAttachments: []models.Attachment{own}}
	files, err := h.prepareChatAttachmentContext(ctx, &params)
	require.NoError(t, err)
	require.Len(t, files, 2, "hook files include the parent and deduplicate current inputs")
	paths := []string{files[0].FilePath, files[1].FilePath}
	require.ElementsMatch(t, []string{own.FilePath, shared.FilePath}, paths)
	modelContext := attachmentcontext.Text(params.withAttachmentContext(ctx))
	for _, path := range paths {
		require.Contains(t, modelContext, path)
	}
	require.Len(t, params.ImageAttachments, 1, "parent files remain references, not direct uploads")
}
