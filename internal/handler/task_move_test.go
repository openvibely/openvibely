package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func moveTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := moveGit(context.Background(), dir, nil, args...)
	require.NoError(t, err)
	return out
}
func moveTestRepo(t *testing.T) (string, string) {
	t.Helper()
	repo := t.TempDir()
	moveTestGit(t, repo, "init", "-b", "main")
	moveTestGit(t, repo, "config", "user.email", "test@example.com")
	moveTestGit(t, repo, "config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "file.txt"), []byte("base\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("secret.env\n.worktrees/\n"), 0600))
	moveTestGit(t, repo, "add", ".")
	moveTestGit(t, repo, "commit", "-m", "base")
	target := filepath.Join(t.TempDir(), "target")
	moveTestGit(t, repo, "clone", repo, target)
	moveTestGit(t, repo, "remote", "add", "origin", "https://github.com/acme/task-move.git")
	moveTestGit(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	moveTestGit(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "committed.txt"), []byte("unpushed\n"), 0600))
	moveTestGit(t, repo, "add", ".")
	moveTestGit(t, repo, "commit", "-m", "local commit")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "file.txt"), []byte("staged\n"), 0600))
	moveTestGit(t, repo, "add", "file.txt")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "file.txt"), []byte("unstaged\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "new.txt"), []byte("new file\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "secret.env"), []byte("secret\n"), 0600))
	return repo, target
}
func TestTaskMoveGitPreservesCheckout(t *testing.T) {
	source, target := moveTestRepo(t)
	ctx := context.Background()
	before := moveTestGit(t, source, "status", "--porcelain")
	head := moveTestGit(t, source, "rev-parse", "HEAD")
	index := moveTestGit(t, source, "diff", "--cached")
	snapshot := models.TaskMoveSnapshot{TransferID: generateSessionID(), RepoURL: "https://github.com/acme/task-move.git"}
	temp := t.TempDir()
	require.NoError(t, snapshotTaskGit(ctx, source, temp, &snapshot))
	require.Equal(t, before, moveTestGit(t, source, "status", "--porcelain"))
	require.Equal(t, head, moveTestGit(t, source, "rev-parse", "HEAD"))
	require.Equal(t, index, moveTestGit(t, source, "diff", "--cached"))
	dest := filepath.Join(target, ".worktrees", "moved")
	require.NoError(t, restoreTaskGit(ctx, target, filepath.Join(temp, "code.bundle"), dest, "task/moved-followup-transfer", snapshot))
	require.Equal(t, head, moveTestGit(t, dest, "rev-parse", "HEAD"))
	require.Equal(t, before, moveTestGit(t, dest, "status", "--porcelain"))
	require.Equal(t, index, moveTestGit(t, dest, "diff", "--cached"))
	data, err := os.ReadFile(filepath.Join(dest, "file.txt"))
	require.NoError(t, err)
	require.Equal(t, "unstaged\n", string(data))
	_, err = os.Stat(filepath.Join(dest, "secret.env"))
	require.True(t, os.IsNotExist(err))
}

func TestTaskMoveLocalToRemoteAndRetry(t *testing.T) {
	h, e := setupHubHandler(t)
	previousUploads := uploadsDir
	uploadsDir = t.TempDir()
	t.Cleanup(func() { uploadsDir = previousUploads })
	originalErrorHandler := e.HTTPErrorHandler
	e.HTTPErrorHandler = func(err error, c echo.Context) { t.Logf("HTTP error: %v", err); originalErrorHandler(err, c) }
	srv, _, owner := fakeRemoteOV(t, "secret")
	source, target := moveTestRepo(t)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := createProject(t, h, "Move project")
	project.RepoPath = source
	project.RepoURL = "https://github.com/acme/task-move.git"
	require.NoError(t, h.projectSvc.Update(ctx, project))
	failClone := true
	owner.SetGitHubService(&fakeGitHubService{cloneFn: func(context.Context, string, string) (string, string, error) {
		if failClone {
			return "", "", errors.New("Git access unavailable")
		}
		return target, project.RepoURL, nil
	}})
	task := createTask(t, h, project.ID, "Move this task", func(task *models.Task) {
		task.Status = models.StatusCompleted
		task.Category = models.CategoryCompleted
		task.WorktreePath = source
		task.WorktreeBranch = "main"
	})
	agent := createAgent(t, h.llmConfigRepo)
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "Remember the design decision"}
	require.NoError(t, h.execRepo.Create(ctx, execution))
	require.NoError(t, h.execRepo.Complete(ctx, execution.ID, models.ExecCompleted, "Use the existing interface", "", 42, 3))
	replay := []models.ExecutionReplayMessage{{UserContent: "Remember the design decision", AssistantContent: "Use the existing interface"}}
	require.NoError(t, h.execRepo.ReplaceReasoningReplay(ctx, execution.ID, "", replay))
	file := filepath.Join(t.TempDir(), "note.txt")
	require.NoError(t, os.WriteFile(file, []byte("attachment content"), 0600))
	require.NoError(t, h.attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, ExecutionID: execution.ID, FileName: "note.txt", FilePath: file, MediaType: "text/plain", FileSize: 18}))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Cloud"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(ctx)) == 1 }, 5*time.Second, 10*time.Millisecond)
	endpoint := "/tasks/" + task.ID + "/move"
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, endpoint, url.Values{"server_id": {sid}}))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	untouched, err := h.taskRepo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, untouched)
	failClone = false
	// Fail after the destination has imported history, then retry the same transfer.
	obstruction := filepath.Join(target, ".worktrees")
	require.NoError(t, os.WriteFile(obstruction, []byte("blocked checkout directory"), 0600))
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, endpoint, url.Values{"server_id": {sid}}))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	projects, err := owner.projectSvc.List(ctx)
	require.NoError(t, err)
	var receiving *models.Task
	for _, p := range projects {
		if p.RepoURL == project.RepoURL {
			receiving, err = owner.taskRepo.GetByProjectAndTitle(ctx, p.ID, task.Title)
			require.NoError(t, err)
		}
	}
	require.NotNil(t, receiving)
	frozen, err := owner.taskRepo.GetTaskMove(ctx, receiving.ID)
	require.NoError(t, err)
	require.Equal(t, "receiving", frozen.State)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+remoteid.ID(sid, receiving.ID)+"/thread", url.Values{"message": {"Not ready yet"}}))
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.NoError(t, os.Remove(obstruction))
	var result taskMoveResult
	for i := 0; i < 2; i++ {
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, serversRequest(http.MethodPost, endpoint, url.Values{"server_id": {sid}}))
		require.Equal(t, 200, rec.Code, rec.Body.String())
		var current taskMoveResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &current))
		if i > 0 {
			require.Equal(t, result, current)
		}
		result = current
	}
	destID := remoteid.Strip(sid, result.TaskID)
	require.Equal(t, receiving.ID, destID)
	require.NotEqual(t, result.TaskID, destID)
	imported, err := owner.taskRepo.GetByID(ctx, destID)
	require.NoError(t, err)
	require.NotNil(t, imported)
	require.Nil(t, imported.AgentID)
	require.Equal(t, moveTestGit(t, source, "rev-parse", "HEAD"), moveTestGit(t, imported.WorktreePath, "rev-parse", "HEAD"))
	require.Equal(t, moveTestGit(t, source, "status", "--porcelain"), moveTestGit(t, imported.WorktreePath, "status", "--porcelain"))
	turns, err := owner.execRepo.ListByTaskChronological(ctx, destID)
	require.NoError(t, err)
	require.Len(t, turns, 1)
	require.Equal(t, "Use the existing interface", turns[0].Output)
	messages, err := owner.execRepo.ReplayMessagesByExecutionIDs(ctx, []string{turns[0].ID})
	require.NoError(t, err)
	require.Equal(t, replay[0].UserContent, messages[turns[0].ID][0].UserContent)
	attachments, err := owner.attachmentRepo.ListByTask(ctx, destID)
	require.NoError(t, err)
	require.Len(t, attachments, 1)
	data, err := os.ReadFile(attachments[0].FilePath)
	require.NoError(t, err)
	require.Equal(t, "attachment content", string(data))
	require.Equal(t, turns[0].ID, attachments[0].ExecutionID)
	move, err := h.taskRepo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "moved", move.State)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+task.ID+"/thread", url.Values{"message": {"Do not execute here"}}))
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Error(t, h.execRepo.Create(ctx, &models.Execution{TaskID: task.ID, Status: models.ExecQueued}))
	// The first remote follow-up must reuse the transferred checkout.
	ws := service.NewWorktreeService(owner.taskRepo, owner.projectRepo, owner.settingsRepo)
	path, _, _, err := ws.SetupFollowupWorktree(ctx, imported, target)
	require.NoError(t, err)
	require.Equal(t, imported.WorktreePath, path)
	// A real follow-up is admitted on the destination and receives the old conversation.
	owner.workerSvc = nil
	createAgent(t, owner.llmConfigRepo)
	owner.SetWorktreeService(ws)
	owner.llmSvc.SetWorktreeService(ws)
	mock := testutil.NewMockLLMCaller()
	mock.Response = "Continued remotely"
	mock.TextOnly = mock.Response
	owner.llmSvc.SetLLMCaller(mock)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+result.TaskID+"/thread", url.Values{"message": {"Continue on the cloud"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return mock.CallCount() == 1 }, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, imported.WorktreePath, mock.LastCall().WorkDir)
	request := mock.LastAgentRequest()
	require.Len(t, request.ChatHistory, 1)
	require.Equal(t, "Remember the design decision", request.ChatHistory[0].PromptSent)
	require.Equal(t, "Use the existing interface", request.ChatHistory[0].Output)
	require.Eventually(t, func() bool {
		current, e := owner.taskRepo.GetByID(ctx, destID)
		return e == nil && models.IsTerminalStatus(current.Status)
	}, 5*time.Second, 20*time.Millisecond)
	// Switching back uses the same flow and avoids colliding with the read-only original.
	h.SetGitHubService(&fakeGitHubService{cloneFn: func(context.Context, string, string) (string, string, error) {
		t.Fatal("existing local repository should be reused")
		return "", "", nil
	}})
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+result.TaskID+"/move", url.Values{"server_id": {"local"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var returned taskMoveResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &returned))
	_, remote := remoteid.ServerOf(returned.TaskID)
	require.False(t, remote)
	back, err := h.taskRepo.GetByID(ctx, returned.TaskID)
	require.NoError(t, err)
	require.Equal(t, project.ID, back.ProjectID)
	require.Equal(t, moveTestGit(t, imported.WorktreePath, "status", "--porcelain"), moveTestGit(t, back.WorktreePath, "status", "--porcelain"))

}

func TestTaskMoveRejectsRunningAndReleasesFailedSnapshot(t *testing.T) {
	h, _ := setupHubHandler(t)
	ctx := context.Background()
	project := createProject(t, h, "Move validation")
	setRepoURL(t, h, project.ID, "https://github.com/acme/validate.git")
	task := createTask(t, h, project.ID, "Running transfer", func(task *models.Task) { task.Status = models.StatusRunning })
	_, err := actPrepareTaskMove(h, ctx, taskMoveArgs{TaskID: task.ID, Destination: "remote"})
	require.ErrorContains(t, err, "finish or stop")
	move, err := h.taskRepo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, move)
	finished := createTask(t, h, project.ID, "No checkout", func(task *models.Task) { task.Status = models.StatusCompleted })
	_, err = actPrepareTaskMove(h, ctx, taskMoveArgs{TaskID: finished.ID, Destination: "remote"})
	require.ErrorContains(t, err, "no checkout")
	move, err = h.taskRepo.GetTaskMove(ctx, finished.ID)
	require.NoError(t, err)
	require.Nil(t, move)
}
