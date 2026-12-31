package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/taskmention"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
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

func TestTaskMoveGitReplacesDestinationState(t *testing.T) {
	source, target := moveTestRepo(t)
	ctx := context.Background()
	snapshot := models.TaskMoveSnapshot{TransferID: generateSessionID()}
	temp := t.TempDir()
	require.NoError(t, snapshotTaskGit(ctx, source, temp, &snapshot))
	bundle := filepath.Join(temp, "code.bundle")
	dest := filepath.Join(target, ".worktrees", "replace")
	branch := "task/replace"
	require.NoError(t, restoreTaskGit(ctx, target, bundle, dest, branch, snapshot))
	moveTestGit(t, dest, "config", "user.email", "test@example.com")
	moveTestGit(t, dest, "config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(dest, "destination-commit.txt"), []byte("discard"), 0600))
	moveTestGit(t, dest, "add", "-A")
	moveTestGit(t, dest, "commit", "-m", "destination-only commit")
	require.NoError(t, os.WriteFile(filepath.Join(dest, "file.txt"), []byte("destination staged"), 0600))
	moveTestGit(t, dest, "add", "file.txt")
	require.NoError(t, os.WriteFile(filepath.Join(dest, "file.txt"), []byte("destination unstaged"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dest, "extra.txt"), []byte("discard"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dest, "secret.env"), []byte("discard"), 0600))
	incomingBranch := "task/replace-followup-12345"
	require.NoError(t, restoreTaskGit(ctx, target, bundle, dest, incomingBranch, snapshot, branch))
	require.Equal(t, incomingBranch, moveTestGit(t, dest, "symbolic-ref", "--short", "HEAD"))
	require.Equal(t, snapshot.Head, moveTestGit(t, dest, "rev-parse", "HEAD"))
	require.Equal(t, moveTestGit(t, source, "diff", "--cached"), moveTestGit(t, dest, "diff", "--cached"))
	require.Equal(t, moveTestGit(t, source, "diff"), moveTestGit(t, dest, "diff"))
	require.Equal(t, moveTestGit(t, source, "status", "--porcelain"), moveTestGit(t, dest, "status", "--porcelain"))
	for _, name := range []string{"destination-commit.txt", "extra.txt", "secret.env"} {
		_, err := os.Stat(filepath.Join(dest, name))
		require.True(t, os.IsNotExist(err), name)
	}
}

func TestTaskMoveGitRejectsUnrelatedCheckout(t *testing.T) {
	source, target := moveTestRepo(t)
	ctx := context.Background()
	snapshot := models.TaskMoveSnapshot{TransferID: generateSessionID()}
	temp := t.TempDir()
	require.NoError(t, snapshotTaskGit(ctx, source, temp, &snapshot))
	bundle := filepath.Join(temp, "code.bundle")
	// A different repository with the expected branch must not be reset.
	foreign, _ := moveTestRepo(t)
	before := moveTestGit(t, foreign, "status", "--porcelain")
	head := moveTestGit(t, foreign, "rev-parse", "HEAD")
	require.ErrorContains(t, restoreTaskGit(ctx, target, bundle, foreign, "main", snapshot), "another repository")
	require.Equal(t, before, moveTestGit(t, foreign, "status", "--porcelain"))
	require.Equal(t, head, moveTestGit(t, foreign, "rev-parse", "HEAD"))
	// Nor may a checkout of another branch in the correct repository be reset.
	dest := filepath.Join(target, ".worktrees", "other")
	moveTestGit(t, target, "worktree", "add", "-b", "task/other", dest)
	require.NoError(t, os.WriteFile(filepath.Join(dest, "file.txt"), []byte("keep"), 0600))
	require.ErrorContains(t, restoreTaskGit(ctx, target, bundle, dest, "task/expected", snapshot), "another branch")
	data, err := os.ReadFile(filepath.Join(dest, "file.txt"))
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
}

func TestTaskMoveLocalToRemoteAndRetry(t *testing.T) {
	h, e := setupHubHandler(t)
	e.GET("/tasks/:taskId/owner-check", func(c echo.Context) error { return c.String(200, c.Param("taskId")) })
	previousUploads := uploadsDir
	uploadsDir = t.TempDir()
	t.Cleanup(func() { uploadsDir = previousUploads })
	originalErrorHandler := e.HTTPErrorHandler
	e.HTTPErrorHandler = func(err error, c echo.Context) { t.Logf("HTTP error: %v", err); originalErrorHandler(err, c) }
	srv, _, owner := fakeRemoteOV(t, "secret")
	wireStreamingIdentity(owner, owner.remoteExecutor.Stores)
	owner.broadcaster = events.NewBroadcaster()
	h.broadcaster = events.NewBroadcaster()
	remoteEvents, err := owner.broadcaster.Subscribe()
	require.NoError(t, err)
	defer owner.broadcaster.Unsubscribe(remoteEvents)
	localEvents, err := h.broadcaster.Subscribe()
	require.NoError(t, err)
	defer h.broadcaster.Unsubscribe(localEvents)
	source, target := moveTestRepo(t)
	addMoveHistoryAhead(t, target)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := createProject(t, h, "Move project")
	project.RepoPath = source
	project.RepoURL = "https://github.com/acme/task-move.git"
	require.NoError(t, h.projectSvc.Update(ctx, project))
	failClone := true
	cloneCalls := 0
	owner.SetGitHubService(&fakeGitHubService{cloneFn: func(context.Context, string, string) (string, string, error) {
		cloneCalls++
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
	group := generateSessionID()
	dir := h.checklistDir(task.ID, group)
	require.NoError(t, os.MkdirAll(dir, 0700))
	privateFile := filepath.Join(dir, "0")
	require.NoError(t, os.WriteFile(privateFile, []byte("unsent file"), 0600))
	checklist, changed, err := h.taskRepo.SaveTaskChecklist(ctx, task.ID, models.TaskChecklist{Items: []models.ChecklistItem{{ID: "first", Title: "First", Content: "Quote", Note: "Note", FileGroup: group, Attachments: []string{"private.txt"}}}, Collapsed: true, Mutation: "save"})
	require.NoError(t, err)
	require.True(t, changed)
	// Probe Delete from the destination as cloneRemoteProject starts, before
	// it looks up the repository. Reject that attempt to test release on error.
	deleteArgs, err := remote.Encode(TaskRef{TaskID: task.ID})
	require.NoError(t, err)
	probeRetry := make(chan struct{}, 1)
	deleteResult := make(chan string, 1)
	owner.SetLocalServicesGate(func() bool {
		select {
		case <-probeRetry:
			res := owner.runRemoteAction(ctx, remote.Action{Name: "task.delete", Args: deleteArgs})
			deleteResult <- res.Code
			return false
		default:
			return true
		}
	})
	// Start in the same checkout and branch format as an ordinary local task.
	initialPath := filepath.Join(source, ".worktrees", "task_"+task.ID+"_followup_12345")
	initialBranch := "task/" + task.ID[:8] + "-followup-12345"
	require.NoError(t, service.CreateTaskCheckout(ctx, source, initialPath, initialBranch, "HEAD"))
	initial := models.TaskMoveSnapshot{TransferID: generateSessionID()}
	initialBundle := t.TempDir()
	require.NoError(t, snapshotTaskGit(ctx, source, initialBundle, &initial))
	require.NoError(t, restoreTaskGit(ctx, source, filepath.Join(initialBundle, "code.bundle"), initialPath, initialBranch, initial))
	require.NoError(t, h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, initialPath, initialBranch))
	task.WorktreePath, task.WorktreeBranch = initialPath, initialBranch
	issueNumber := 17
	linkedPR := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 42,
		PRURL: "https://github.com/acme/task-move/pull/42", PRState: "open",
		HeadRepoURL: "https://github.com/acme/task-move", BaseBranch: "main",
		PublishedHeadSHA: initial.Head, NeedsRepublish: false,
		IssueNumber: &issueNumber, IssueURL: "https://github.com/acme/task-move/issues/17"}
	require.NoError(t, h.taskPullRequestRepo.Upsert(ctx, linkedPR))
	github := owner.githubSvc.(*fakeGitHubService)
	github.resolveRepoFn = func(context.Context, string, string) (*service.GitHubRepoRef, error) {
		repo, err := service.ParseGitHubRepoURL(linkedPR.HeadRepoURL)
		return &repo, err
	}
	github.getPullRequestFn = func(_ context.Context, _ *service.GitHubRepoRef, number int) (*service.GitHubPullRequest, error) {
		require.Equal(t, linkedPR.PRNumber, number)
		return &service.GitHubPullRequest{Number: number, State: "open", HeadRef: initialBranch, HeadRepoFullName: "acme/task-move", HeadSHA: initial.Head}, nil
	}

	assertLinkedPR := func(handler *Handler) {
		t.Helper()
		actual, err := handler.taskPullRequestRepo.GetByTaskID(ctx, task.ID)
		require.NoError(t, err)
		require.NotNil(t, actual)
		expected := *linkedPR
		expected.ID = actual.ID // Database row identity is local; task identity is retained.
		require.Equal(t, expected, *actual)
	}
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
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+task.ID+"/thread", url.Values{"message": {"Review [myself](ov://task/" + task.ID + ")"}, "server_id": {sid}}))
	require.Equal(t, "none", rec.Header().Get("HX-Reswap"))
	require.Contains(t, rec.Header().Get("HX-Trigger"), "Task transfer failed")
	require.NotContains(t, rec.Header().Get("HX-Trigger"), "code=400")
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	untouched, err := h.taskRepo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, untouched)
	require.Equal(t, 1, cloneCalls, "self-mentions allow creating a destination")
	failClone = false
	other := createTask(t, h, project.ID, "Stays here")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+task.ID+"/thread", url.Values{"message": {"Review [alice](ov://user/missing)"}, "server_id": {sid}}))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	// The transfer toast handles both types of mention. A person-specific
	// response body would also fire the composer’s responseError toast.
	personWarning := rec.Header().Get("HX-Trigger")
	require.Contains(t, personWarning, errMoveMentions.Error())
	require.Contains(t, rec.Body.String(), errMoveMentions.Error())
	require.NotContains(t, rec.Body.String(), "is no longer available in this project")
	require.Equal(t, "none", rec.Header().Get("HX-Reswap"))
	require.Equal(t, 1, cloneCalls, "invalid user must not start a clone")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+task.ID+"/thread", url.Values{"message": {"Compare [Stays here](ov://task/" + other.ID + ")"}, "server_id": {sid}}))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, personWarning, rec.Header().Get("HX-Trigger"))
	require.Equal(t, "none", rec.Header().Get("HX-Reswap"))
	require.Empty(t, rec.Header().Get("X-Task-Handoff-URL"))
	require.Equal(t, 1, cloneCalls, "blocked send must not start another clone")
	copies, err := owner.projectSvc.List(ctx)
	require.NoError(t, err)
	for _, copy := range copies {
		require.NotEqual(t, project.RepoURL, copy.RepoURL, "blocked send must not create a project")
	}
	require.NoError(t, h.taskRepo.Delete(ctx, other.ID))
	untouched, err = h.taskRepo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, untouched)
	// A previous attempt may have stopped before creating any remote row.
	_, err = h.taskRepo.BeginTaskMove(ctx, task.ID, sid)
	require.NoError(t, err)
	// Fail after the destination has imported history, then retry the same transfer.
	moveTestGit(t, target, "update-ref", "refs/heads/task", "HEAD")
	rec = httptest.NewRecorder()
	rec = moveRequest(t, h, ctx, task.ID, sid)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	projects, err := owner.projectSvc.List(ctx)
	require.NoError(t, err)
	var receiving *models.Task
	for _, p := range projects {
		if p.RepoURL == project.RepoURL {
			receiving, err = owner.taskRepo.GetByID(ctx, task.ID)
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
	probeRetry <- struct{}{}
	rec = moveRequest(t, h, ctx, task.ID, sid)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	select {
	case code := <-deleteResult:
		require.Equal(t, "status:409", code)
	default:
		t.Fatal("retry did not reach the destination project lookup")
	}
	releaseRetry, available := owner.reserveTaskDeletion(task.ID)
	require.True(t, available, "failed project lookup must release the destination")
	releaseRetry()
	moveTestGit(t, target, "update-ref", "-d", "refs/heads/task")
	var result taskMoveResult
	for i := 0; i < 2; i++ {
		// Both the initial import and a retry after finalization must block
		// destination deletion until the coordinator finishes submitting.
		submitted := false
		current, err := h.moveTask(ctx, task.ID, sid, moveDraft{}, func(run context.Context, a taskMoveSendArgs, _ string) {
			submitted = true
			require.Equal(t, remoteid.ID(sid, receiving.ID), a.Send.TaskID)
			_, res := runAction[string](t, owner, run, "task.delete", TaskRef{TaskID: receiving.ID})
			require.Equal(t, "status:409", res.Code)
			a.Lease = "stale"
			_, err := actSendTaskMove(h, run, a)
			require.Error(t, err)
		})
		require.NoError(t, err)
		require.True(t, submitted)
		release, ok := owner.reserveTaskDeletion(receiving.ID)
		require.True(t, ok)
		release()
		if i > 0 {
			require.Equal(t, result, current)
		}
		result = current
	}
	destID := remoteid.Strip(sid, result.TaskID)
	require.Equal(t, task.ID, destID)
	require.Equal(t, receiving.ID, destID)
	require.NotEqual(t, result.TaskID, destID)
	imported, err := owner.taskRepo.GetByID(ctx, destID)
	require.NoError(t, err)
	require.Equal(t, initialBranch, imported.WorktreeBranch)
	// A destination lookup must use the remote project and return a server-local link.
	var existing remoteProjectCopyResult
	require.NoError(t, h.remoteHub().Act(ctx, sid, "project.lookup_copy", remoteProjectSource{Name: project.Name, RepoURL: project.RepoURL}, &existing))
	require.Equal(t, remoteid.ID(sid, imported.ProjectID), existing.ProjectID)
	link, err := h.resolveTaskMentions(ctx, existing.ProjectID, "[old](ov://task/"+destID+")", "another-task")
	require.NoError(t, err)
	require.Equal(t, "["+imported.Title+"](ov://task/"+destID+")", link)
	prRepo, err := service.ParseGitHubRepoURL(linkedPR.HeadRepoURL)
	require.NoError(t, err)
	require.NoError(t, service.ValidateTaskPullRequestLiveState(nil, imported, &prRepo, &service.GitHubPullRequest{Number: 42, State: "open", HeadRef: initialBranch, HeadRepoFullName: "acme/task-move"}))
	assertLinkedPR(owner)
	transferred, err := h.taskRepo.GetTaskChecklist(ctx, result.TaskID)
	require.NoError(t, err)
	require.Equal(t, checklist, transferred)
	restored, err := os.ReadFile(filepath.Join(owner.checklistDir(destID, group), "0"))
	require.NoError(t, err)
	require.Equal(t, "unsent file", string(restored))
	require.NotNil(t, imported)
	destinationModel, err := owner.llmConfigRepo.GetDefault(ctx)
	require.NoError(t, err)
	require.NotNil(t, destinationModel)
	require.Equal(t, &destinationModel.ID, imported.AgentID)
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
	// A lost import reply must acknowledge the existing import even if the
	// destination has since changed; it must never restore the old bundle again.
	archive := filepath.Join(t.TempDir(), "retry.zip")
	require.NoError(t, h.exportTaskMove(ctx, task, result.TransferID, project.RepoURL, archive))
	packageData, err := os.ReadFile(archive)
	require.NoError(t, err)
	token := generateSessionID()
	incoming := taskMoveImportArgs{ProjectID: imported.ProjectID, TaskID: imported.ID, Token: token, TransferID: result.TransferID, Data: packageData}
	_, importLease, releaseImport, err := owner.reserveExpiringMove(ctx, incoming.reservation())
	require.NoError(t, err)
	incoming.Lease = importLease.LeaseID
	_, err = actStageTaskMove(owner, ctx, incoming)
	require.NoError(t, err)
	newWork := filepath.Join(imported.WorktreePath, "after-import.txt")
	require.NoError(t, os.WriteFile(newWork, []byte("keep this work"), 0600))
	incoming.Data = nil
	ack, err := actImportTaskMove(owner, ctx, incoming)
	releaseImport()
	require.NoError(t, err)
	require.Equal(t, imported.ID, ack.TaskID)
	preservedImportWork, err := os.ReadFile(newWork)
	require.NoError(t, err)
	require.Equal(t, "keep this work", string(preservedImportWork))
	require.NoError(t, os.Remove(newWork))
	move, err := h.taskRepo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "moved", move.State)
	require.Error(t, h.execRepo.Create(ctx, &models.Execution{TaskID: task.ID, Status: models.ExecQueued}))
	// The first remote follow-up must reuse the transferred checkout.
	ws := service.NewWorktreeService(owner.taskRepo, owner.projectRepo, owner.settingsRepo)
	path, _, _, err := ws.SetupFollowupWorktree(ctx, imported, target)
	require.NoError(t, err)
	require.Equal(t, imported.WorktreePath, path)
	// Existing transport-qualified URLs load the destination directly.
	route := httptest.NewRecorder()
	require.True(t, assertHandoffEvent(t, remoteEvents, events.TaskBoardUpdated, task.ID).TaskMoved)
	e.ServeHTTP(route, serversRequest(http.MethodGet, "/tasks/"+result.TaskID+"/owner-check", nil))
	require.Equal(t, 200, route.Code, route.Body.String())
	require.Equal(t, result.TaskID, route.Body.String())
	// A real follow-up is admitted on the destination and receives the old conversation.
	owner.workerSvc = nil
	createAgent(t, owner.llmConfigRepo)
	owner.SetWorktreeService(ws)
	owner.llmSvc.SetWorktreeService(ws)
	mock := testutil.NewMockLLMCaller()
	mock.Response = "Continued remotely"
	mock.TextOnly = mock.Response
	release := make(chan struct{})
	executionContext := make(chan error, 1)
	mock.OnCall = func(runCtx context.Context, call testutil.MockLLMCall) {
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
		if err := os.WriteFile(filepath.Join(call.WorkDir, "cloud-work.txt"), []byte("created remotely"), 0600); err != nil {
			executionContext <- err
			return
		}
		executionContext <- runCtx.Err()
	}
	owner.llmSvc.SetLLMCaller(mock)
	session := generateSessionID()
	require.NoError(t, bindPendingProject(session, project.ID))
	pending := filepath.Join(uploadsDir, "chat", "pending", session)
	require.NoError(t, os.MkdirAll(pending, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(pending, "cloud.txt"), []byte("local draft"), 0600))
	rec = httptest.NewRecorder()
	require.NoError(t, h.settingsRepo.Set(ctx, taskServerKey(ctx, task.ID), sid))
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+task.ID+"/thread", url.Values{"message": {"Continue on the cloud"}, "agent_id": {models.TaskModelAuto}, "server_id": {sid}, "attachment_session_id": {session}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "true", rec.Header().Get("X-Task-Handoff-Accepted"))
	require.Equal(t, "/tasks/"+result.TaskID+"?tab=chat", rec.Header().Get("X-Task-Handoff-URL"))
	pendingServer, err := h.settingsRepo.Get(ctx, taskServerKey(ctx, task.ID))
	require.NoError(t, err)
	require.Empty(t, pendingServer)
	require.Equal(t, remoteid.ID(sid, imported.ProjectID), rec.Header().Get("X-Task-Handoff-Project"))
	retry := httptest.NewRecorder()
	assertHandoffEvent(t, localEvents, events.TaskBoardUpdated, task.ID)
	e.ServeHTTP(retry, serversRequest(http.MethodPost, "/tasks/"+task.ID+"/thread", url.Values{"message": {"Continue on the cloud"}, "server_id": {sid}, "agent_id": {models.TaskModelAuto}}))
	require.Equal(t, http.StatusNotFound, retry.Code, retry.Body.String())
	require.Empty(t, retry.Header().Get("X-Task-Handoff-Accepted"))
	require.Eventually(t, func() bool { return mock.CallCount() == 1 }, 5*time.Second, 20*time.Millisecond)
	require.NoDirExists(t, pending)
	transferredFiles, err := owner.attachmentRepo.ListByTask(ctx, imported.ID)
	require.NoError(t, err)
	var received []byte
	for _, f := range transferredFiles {
		if f.FileName == "cloud.txt" {
			received, err = os.ReadFile(f.FilePath)
			require.NoError(t, err)
		}
	}
	require.Equal(t, "local draft", string(received))
	require.Equal(t, imported.WorktreePath, mock.LastCall().WorkDir)
	request := mock.LastAgentRequest()
	require.Len(t, request.ChatHistory, 1)
	require.Equal(t, "Remember the design decision", request.ChatHistory[0].PromptSent)
	require.Equal(t, "Use the existing interface", request.ChatHistory[0].Output)
	// Disconnect the initiating computer while the remote turn is still running.
	h.remoteHub().Close(models.BootstrapUserID, sid)
	close(release)
	require.NoError(t, <-executionContext)
	require.Eventually(t, func() bool {
		current, e := owner.taskRepo.GetByID(ctx, destID)
		return e == nil && models.IsTerminalStatus(current.Status)
	}, 5*time.Second, 20*time.Millisecond)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers/"+sid+"/connect", url.Values{"password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(ctx)) == 1 }, 5*time.Second, 10*time.Millisecond)
	// Only the owning server lists the task.
	localTasks, err := h.taskRepo.ListByProject(ctx, project.ID, "")
	require.NoError(t, err)
	require.Empty(t, localTasks)
	remoteTasks, err := owner.taskRepo.ListByProject(ctx, imported.ProjectID, "")
	require.NoError(t, err)
	require.Len(t, remoteTasks, 1)
	require.Equal(t, models.TaskModelAuto, remoteTasks[0].ModelChoice())
	// Switching back updates the original task and its original checkout.
	h.SetGitHubService(&fakeGitHubService{cloneFn: func(context.Context, string, string) (string, string, error) {
		t.Fatal("existing local repository should be reused")
		return "", "", nil
	}})
	// The source record has been retired. Returning finds the original follow-up
	// checkout by its branch and restores the remote bundle there.
	retired, err := h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, retired)
	retiredPR, err := h.taskPullRequestRepo.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, retiredPR)
	require.NoFileExists(t, privateFile)
	assertLinkedPR(owner)

	rec = moveRequest(t, h, ctx, result.TaskID, "local")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var returned taskMoveResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &returned))
	_, remote := remoteid.ServerOf(returned.TaskID)
	require.False(t, remote)
	returnedBytes, err := os.ReadFile(privateFile)
	require.NoError(t, err)
	require.Equal(t, "unsent file", string(returnedBytes))
	back, err := h.taskRepo.GetByID(ctx, returned.TaskID)
	require.NoError(t, err)
	require.Equal(t, task.ID, back.ID)
	resolvedInitialPath, err := filepath.EvalSymlinks(initialPath)
	require.NoError(t, err)
	require.Equal(t, resolvedInitialPath, back.WorktreePath)
	require.Equal(t, initialBranch, back.WorktreeBranch)
	assertLinkedPR(h)
	require.Equal(t, project.ID, back.ProjectID)
	require.Equal(t, moveTestGit(t, imported.WorktreePath, "status", "--porcelain"), moveTestGit(t, back.WorktreePath, "status", "--porcelain"))
	data, err = os.ReadFile(filepath.Join(back.WorktreePath, "cloud-work.txt"))
	require.NoError(t, err)
	require.Equal(t, "created remotely", string(data))
	returnedHistory, err := h.execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, returnedHistory, 2)
	localTasks, err = h.taskRepo.ListByProject(ctx, project.ID, "")
	require.NoError(t, err)
	require.Len(t, localTasks, 1)
	_, err = actRetireTaskMove(h, ctx, taskMoveArgs{TaskID: result.TaskID, TransferID: returned.TransferID})
	require.NoError(t, err)
	_, err = actAcknowledgeTaskMove(h, ctx, taskMoveArgs{TaskID: returned.TaskID, TransferID: returned.TransferID})
	require.NoError(t, err)
	remoteTasks, err = owner.taskRepo.ListByProject(ctx, imported.ProjectID, "")
	require.NoError(t, err)
	require.Empty(t, remoteTasks)
	// The incoming task state replaces independent edits in its old checkout.
	priorFile, err := os.ReadFile(filepath.Join(back.WorktreePath, "file.txt"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(imported.WorktreePath, "file.txt"), []byte("independent edit"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(imported.WorktreePath, "extra.txt"), []byte("discard"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(imported.WorktreePath, "secret.env"), []byte("discard ignored"), 0600))
	rec = moveRequest(t, h, ctx, task.ID, sid)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	replaced, err := os.ReadFile(filepath.Join(imported.WorktreePath, "file.txt"))
	require.NoError(t, err)
	require.Equal(t, string(priorFile), string(replaced))
	for _, name := range []string{"extra.txt", "secret.env"} {
		_, err = os.Stat(filepath.Join(imported.WorktreePath, name))
		require.True(t, os.IsNotExist(err))
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.Equal(t, task.ID, remoteid.Strip(sid, result.TaskID))
	_, err = actRetireTaskMove(h, ctx, taskMoveArgs{TaskID: task.ID, TransferID: result.TransferID})
	require.NoError(t, err)
	_, err = actAcknowledgeTaskMove(h, ctx, taskMoveArgs{TaskID: result.TaskID, TransferID: result.TransferID})
	require.NoError(t, err)
	// Simulate removal of the abandoned local checkout. The next return must
	// recreate it from the current remote bundle, preserving history and files.
	moveTestGit(t, source, "worktree", "remove", "--force", back.WorktreePath)
	rec = moveRequest(t, h, ctx, result.TaskID, "local")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &returned))
	back, err = h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(source, ".worktrees", "task_"+task.ID), back.WorktreePath)
	require.Equal(t, initialBranch, back.WorktreeBranch)
	assertLinkedPR(h)
	data, err = os.ReadFile(filepath.Join(back.WorktreePath, "cloud-work.txt"))
	require.NoError(t, err)
	require.Equal(t, "created remotely", string(data))
	returnedHistory, err = h.execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, returnedHistory, 2)
}

func TestTaskMoveRejectsRunningAndReleasesFailedSnapshot(t *testing.T) {
	h, _ := setupHubHandler(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := createProject(t, h, "Move validation")
	setRepoURL(t, h, project.ID, "https://github.com/acme/validate.git")
	task := createTask(t, h, project.ID, "Running transfer", func(task *models.Task) { task.Status = models.StatusRunning })
	_, taskLease, taskRelease, err := h.reserveMove(ctx, task.ID, false)
	require.NoError(t, err)
	defer taskRelease()
	_, err = actPrepareTaskMove(h, ctx, taskMoveArgs{TaskID: task.ID, Lease: taskLease.LeaseID, Destination: "remote"})
	require.ErrorContains(t, err, "finish or stop")
	move, err := h.taskRepo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, move)
	missing := createTask(t, h, project.ID, "Deleted checkout", func(task *models.Task) {
		task.Status = models.StatusCompleted
		task.WorktreePath = filepath.Join(t.TempDir(), "missing")
		task.WorktreeBranch = "task/deleted"
	})
	_, err = actTaskMoveCommonCommits(h, ctx, taskMoveArgs{TaskID: missing.ID})
	require.ErrorContains(t, err, "missing or inaccessible")
	finished := createTask(t, h, project.ID, "Missing checkout", func(task *models.Task) { task.Status = models.StatusCompleted; task.WorktreeBranch = "task/missing" })
	_, finishedLease, finishedRelease, err := h.reserveMove(ctx, finished.ID, false)
	require.NoError(t, err)
	defer finishedRelease()
	_, err = actPrepareTaskMove(h, ctx, taskMoveArgs{TaskID: finished.ID, Lease: finishedLease.LeaseID, ConversationOnly: true, Destination: "remote"})
	require.ErrorContains(t, err, "no usable checkout")
	move, err = h.taskRepo.GetTaskMove(ctx, finished.ID)
	require.NoError(t, err)
	require.Nil(t, move)
}

func TestTaskMoveRejectsInvalidSourceCheckout(t *testing.T) {
	h, _ := setupHubHandler(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	source, other := moveTestRepo(t)
	project := createProject(t, h, "Source validation")
	project.RepoPath, project.RepoURL = source, "https://github.com/acme/task-move.git"
	require.NoError(t, h.projectSvc.Update(ctx, project))

	damaged := filepath.Join(source, ".worktrees", "damaged")
	moveTestGit(t, source, "worktree", "add", "-b", "task/damaged", damaged, "HEAD")
	require.NoError(t, os.Remove(filepath.Join(damaged, ".git")))
	require.Equal(t, moveTestGit(t, source, "rev-parse", "--show-toplevel"), moveTestGit(t, damaged, "rev-parse", "--show-toplevel"))

	for name, path := range map[string]string{"missing git file": damaged, "unrelated clone": other} {
		t.Run(name, func(t *testing.T) {
			task := createTask(t, h, project.ID, name, func(task *models.Task) {
				task.Status = models.StatusCompleted
				task.Category = models.CategoryCompleted
				task.WorktreePath = path
				task.WorktreeBranch = "task/damaged"
			})
			_, grant, release, err := h.reserveMove(ctx, task.ID, false)
			require.NoError(t, err)
			defer release()
			_, err = actPrepareTaskMove(h, ctx, taskMoveArgs{TaskID: task.ID, Lease: grant.LeaseID, Destination: "remote"})
			require.ErrorContains(t, err, "Could not verify the source task checkout")
			move, err := h.taskRepo.GetTaskMove(ctx, task.ID)
			require.NoError(t, err)
			require.Nil(t, move, "failed verification must release the source task")
		})
	}
}

func TestTaskMoveRejectsSourceBranchMismatch(t *testing.T) {
	h, _ := setupHubHandler(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	source, _ := moveTestRepo(t)
	project := createProject(t, h, "Source branch validation")
	project.RepoPath, project.RepoURL = source, "https://github.com/acme/task-move.git"
	require.NoError(t, h.projectSvc.Update(ctx, project))
	for _, tc := range []struct{ name, branch, checkout, want string }{
		{"wrong branch", "task/review", "other", `Switch the source task worktree back to "task/review"`},
		{"missing branch record", "", "unrecorded", "No source branch is recorded"},
		{"detached HEAD", "task/review", "", `Switch the source task worktree back to "task/review"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(source, ".worktrees", tc.name)
			if tc.checkout == "" {
				moveTestGit(t, source, "worktree", "add", "--detach", path, "HEAD")
			} else {
				moveTestGit(t, source, "worktree", "add", "-b", tc.checkout, path, "HEAD")
			}
			require.NoError(t, os.WriteFile(filepath.Join(path, "file.txt"), []byte("unsaved edit"), 0600))
			before := moveTestGit(t, path, "status", "--porcelain", "--branch")
			task := createTask(t, h, project.ID, tc.name, func(task *models.Task) {
				task.Status = models.StatusCompleted
				task.Category = models.CategoryCompleted
				task.WorktreePath, task.WorktreeBranch = path, tc.branch
			})
			_, grant, release, err := h.reserveMove(ctx, task.ID, false)
			require.NoError(t, err)
			defer release()
			_, err = actPrepareTaskMove(h, ctx, taskMoveArgs{TaskID: task.ID, Lease: grant.LeaseID, Destination: "remote"})
			require.ErrorContains(t, err, tc.want)
			move, err := h.taskRepo.GetTaskMove(ctx, task.ID)
			require.NoError(t, err)
			require.Nil(t, move)
			require.Equal(t, before, moveTestGit(t, path, "status", "--porcelain", "--branch"))
			data, err := os.ReadFile(filepath.Join(path, "file.txt"))
			require.NoError(t, err)
			require.Equal(t, "unsaved edit", string(data))
		})
	}
}

func TestTaskMoveGitRoundTripRemovesDeletedUntrackedFiles(t *testing.T) {
	source, target := moveTestRepo(t)
	ctx := context.Background()
	first := models.TaskMoveSnapshot{TransferID: generateSessionID()}
	outgoing := t.TempDir()
	require.NoError(t, snapshotTaskGit(ctx, source, outgoing, &first))
	dest := filepath.Join(target, ".worktrees", "roundtrip")
	require.NoError(t, restoreTaskGit(ctx, target, filepath.Join(outgoing, "code.bundle"), dest, "task/roundtrip", first))
	require.NoError(t, os.Remove(filepath.Join(dest, "new.txt")))
	require.NoError(t, os.WriteFile(filepath.Join(dest, "cloud.txt"), []byte("cloud"), 0600))
	back := models.TaskMoveSnapshot{TransferID: generateSessionID()}
	incoming := t.TempDir()
	require.NoError(t, snapshotTaskGit(ctx, dest, incoming, &back))
	require.NoError(t, restoreTaskGit(ctx, source, filepath.Join(incoming, "code.bundle"), source, "main", back))
	_, err := os.Stat(filepath.Join(source, "new.txt"))
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(source, "secret.env"))
	require.True(t, os.IsNotExist(err))
	require.Equal(t, moveTestGit(t, dest, "status", "--porcelain"), moveTestGit(t, source, "status", "--porcelain"))
}

func TestTaskMoveGitIncludesCommitsMissingAtDestination(t *testing.T) {
	source, target := moveTestRepo(t)
	ctx := context.Background()
	known, err := taskMoveKnownCommits(ctx, target, "https://github.com/acme/task-move.git", "", 0)
	require.NoError(t, err)
	// A stale cached branch must not cause this unpushed commit to be excluded.
	moveTestGit(t, source, "update-ref", "refs/remotes/origin/deleted-task", "HEAD")
	snapshot := models.TaskMoveSnapshot{TransferID: generateSessionID(), RepoURL: "https://github.com/acme/task-move.git"}
	temp := t.TempDir()
	require.NoError(t, snapshotTaskGit(ctx, source, temp, &snapshot, known...))
	// Make all network fetching impossible; restoration must be self-contained.
	moveTestGit(t, target, "remote", "remove", "origin")
	dest := filepath.Join(target, ".worktrees", "stale")
	require.NoError(t, restoreTaskGit(ctx, target, filepath.Join(temp, "code.bundle"), dest, "task/stale", snapshot))
	require.Equal(t, snapshot.Head, moveTestGit(t, dest, "rev-parse", "HEAD"))
}

func TestTaskMoveUploadLimit(t *testing.T) {
	h, _ := setupHubHandler(t)
	previousUploads := uploadsDir
	uploadsDir = t.TempDir()
	t.Cleanup(func() { uploadsDir = previousUploads })
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := createProject(t, h, "Transfer upload limit")
	args := taskMoveImportArgs{ProjectID: project.ID, TaskID: generateSessionID(), Token: generateSessionID(), Data: []byte("x")}
	_, lease, release, err := h.reserveExpiringMove(ctx, args.reservation())
	require.NoError(t, err)
	defer release()
	args.Lease = lease.LeaseID
	_, err = actStageTaskMove(h, ctx, args)
	require.NoError(t, err)
	path, err := stagedUploadPath(project.ID, args.Token, "move.zip")
	require.NoError(t, err)
	// Sparse files exercise chunk offsets at both limits without a 100 MB fixture.
	require.NoError(t, os.Truncate(path, 25<<20))
	args.Offset = 25 << 20
	_, err = actStageTaskMove(h, ctx, args)
	require.NoError(t, err, "task transfers must cross the ordinary attachment limit")
	_, err = actStageUpload(h, ctx, stageUploadArgs{ProjectID: args.ProjectID, Token: args.Token, Name: "move.zip", Data: args.Data, Offset: args.Offset})
	require.ErrorContains(t, err, "request body too large", "ordinary uploads retain their 25 MB limit, even for move.zip")
	require.NoError(t, os.Truncate(path, taskMoveLimit-1))
	args.Offset = taskMoveLimit - 1
	_, err = actStageTaskMove(h, ctx, args)
	require.NoError(t, err, "exactly 100 MB is allowed")
	args.Offset = taskMoveLimit
	_, err = actStageTaskMove(h, ctx, args)
	require.ErrorContains(t, err, "request body too large")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, int64(taskMoveLimit), info.Size(), "rejected chunks must not be written")
}

// Exercise the internal coordinator independently of the Send endpoint.
func moveRequest(t *testing.T, h *Handler, ctx context.Context, taskID, serverID string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	result, err := h.moveTask(ctx, taskID, serverID, moveDraft{}, nil)
	if err != nil {
		var status *echo.HTTPError
		code := 500
		if errors.As(err, &status) {
			code = status.Code
		}
		rec.WriteHeader(code)
		_, _ = rec.WriteString(err.Error())
	} else {
		require.NoError(t, json.NewEncoder(rec).Encode(result))
	}
	return rec
}

type rejectMoveExecution struct{ persistence.ExecutionStore }

func (rejectMoveExecution) CreateDirectTaskFollowupOrQueue(context.Context, *models.Execution, *models.ThreadInput) (bool, error) {
	return false, errors.New("temporary admission failure")
}

func TestTaskMoveSingleSendFromRemoteToLocal(t *testing.T) {
	t.Run("conversation", func(t *testing.T) { testTaskMoveSend(t, false, false, true) })
	t.Run("retry conversation", func(t *testing.T) { testTaskMoveSend(t, true, false, true) })
	t.Run("auto", func(t *testing.T) { testTaskMoveSend(t, false, true, false) })
	t.Run("accepted", func(t *testing.T) { testTaskMoveSend(t, false, false, false) })
	t.Run("retry transferred draft", func(t *testing.T) { testTaskMoveSend(t, true, false, false) })
}

func testTaskMoveSend(t *testing.T, reject, auto, conversation bool) {
	hub := &remote.Hub{}
	localStores := teststores.New(t)
	stores := remote.Wrap(localStores.Stores, &remote.Router{Hub: hub})
	env := wireTestHandler(t, stores, testHandlerOptions{})
	h, e := env.Handler, env.Echo
	wireStreamingIdentity(h, stores)
	h.SetRemote(hub, nil)
	t.Cleanup(hub.Shutdown)
	request := serversRequest
	serversRequest := func(method, target string, form url.Values) *http.Request {
		return request(method, target, form).WithContext(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}))
	}
	srv, _, owner := fakeRemoteOV(t, "secret")
	previous := uploadsDir
	uploadsDir = t.TempDir()
	t.Cleanup(func() { uploadsDir = previous })
	source, target := moveTestRepo(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	remoteProject := createProject(t, owner, "Remote origin")
	remoteProject.RepoPath = source
	remoteProject.RepoURL = "https://github.com/acme/task-move.git"
	require.NoError(t, owner.projectSvc.Update(ctx, remoteProject))
	localProject := createProject(t, h, "Local copy")
	localProject.RepoPath = target
	localProject.RepoURL = remoteProject.RepoURL
	require.NoError(t, h.projectSvc.Update(ctx, localProject))
	task := createTask(t, owner, remoteProject.ID, "Remote-first task", func(task *models.Task) {
		task.Status = models.StatusCompleted
		task.Category = models.CategoryCompleted
		if !conversation {
			task.WorktreePath = source
			task.WorktreeBranch = "main"
		}
	})
	if !conversation {
		branch := service.TaskWorktreeBranch(task)
		path := service.TaskWorktreePath(source, task.ID)
		bundleDir := t.TempDir()
		snapshot := models.TaskMoveSnapshot{TransferID: generateSessionID()}
		require.NoError(t, snapshotTaskGit(ctx, source, bundleDir, &snapshot))
		require.NoError(t, restoreTaskGit(ctx, source, filepath.Join(bundleDir, "code.bundle"), path, branch, snapshot))
		require.NoError(t, owner.taskRepo.UpdateWorktreeInfo(ctx, task.ID, path, branch))
	}
	sibling := createTask(t, owner, remoteProject.ID, "Sibling", backlog)
	local := createTask(t, h, localProject.ID, "Local target", backlog)
	oldID := remoteid.ID("1234567890abcdef", local.ID)
	oldPrompt := "Remote work " + taskmention.Link("Earlier name", sibling.ID) + " and " + taskmention.Link("Local", localProject.ID+"/"+oldID) + " and " + taskmention.Link("Self", task.ID)
	previousTurn := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted, PromptSent: oldPrompt, Output: "Remember this"}
	require.NoError(t, owner.execRepo.Create(ctx, previousTurn))
	require.NoError(t, owner.execRepo.ReplaceReasoningReplay(ctx, previousTurn.ID, "", []models.ExecutionReplayMessage{{UserContent: oldPrompt, AssistantContent: "Remember this"}}))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Cloud"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(ctx)) == 1 }, 5*time.Second, 10*time.Millisecond)
	// A second client reaches the source directly, without the desktop's map.
	remoteTaskID := remoteid.ID(sid, task.ID)
	_, lease, release, err := h.reserveMove(ctx, remoteTaskID, true)
	require.NoError(t, err)
	require.NotEmpty(t, lease)
	_, err = actRenewMove(h, ctx, taskMoveArgs{TaskID: remoteTaskID, Lease: lease.LeaseID})
	require.NoError(t, err)
	_, err = owner.taskRepo.BeginTaskMove(ctx, task.ID, "local")
	require.NoError(t, err)
	_, denied := runAction[string](t, owner, ctx, "task.delete", TaskRef{TaskID: task.ID})
	require.Equal(t, "status:409", denied.Code)
	release()
	h.workerSvc = nil
	choice := createAgent(t, h.llmConfigRepo).ID
	if auto {
		choice = models.TaskModelAuto
	}
	ws := service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo)
	h.SetWorktreeService(ws)
	h.llmSvc.SetWorktreeService(ws)
	mock := testutil.NewMockLLMCaller()
	mock.Response = "Continued locally"
	mock.TextOnly = mock.Response
	historyPrompt := make(chan [2]string, 4)
	mock.OnCall = func(_ context.Context, call testutil.MockLLMCall) {
		history := mock.LastAgentRequest().ChatHistory
		if len(history) == 1 {
			historyPrompt <- [2]string{history[0].PromptSent, call.Prompt}
		}
	}
	h.llmSvc.SetLLMCaller(mock)
	endpoint := "/tasks/" + remoteid.ID(sid, task.ID) + "/thread"
	session := generateSessionID()
	pending := filepath.Join(uploadsDir, "chat", "pending", session)
	form := url.Values{"message": {"Continue locally"}, "server_id": {"local"}, "agent_id": {choice}, "attachment_session_id": {remoteid.ID(sid, session)}}
	if auto {
		form.Set("message", "Continue [myself](ov://task/"+task.ID+") with "+taskmention.Link("Sibling", remoteProject.ID+"/"+remoteid.ID(sid, sibling.ID)))
	}
	// A missing upload must not admit a follow-up or remove the source task.
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, endpoint, form))
	require.GreaterOrEqual(t, rec.Code, 400)
	require.Empty(t, rec.Header().Get("X-Task-Handoff-URL"))
	require.NoError(t, bindPendingProject(session, remoteProject.ID))
	require.NoError(t, os.MkdirAll(pending, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(pending, "notes.txt"), []byte("remote draft"), 0600))
	// A separate, unsent composer draft must survive the popup send.
	unsent := generateSessionID()
	unsentDir := filepath.Join(uploadsDir, "chat", "pending", unsent)
	form.Set("draft_attachment_session_id", remoteid.ID(sid, unsent))
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, endpoint, form))
	require.GreaterOrEqual(t, rec.Code, 400)
	require.Empty(t, rec.Header().Get("X-Task-Handoff-URL"))
	require.FileExists(t, filepath.Join(pending, "notes.txt"))
	require.NoError(t, bindPendingProject(unsent, remoteProject.ID))
	require.NoError(t, os.MkdirAll(unsentDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(unsentDir, "notes.txt"), []byte("private unsent draft"), 0600))
	execStore := h.execRepo
	if reject {
		h.execRepo = rejectMoveExecution{execStore}
	}
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, endpoint, form))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	if reject {
		require.Empty(t, rec.Header().Get("X-Task-Handoff-Accepted"))
		retrySession := rec.Header().Get("X-Task-Handoff-Session")
		require.NotEmpty(t, retrySession)
		dir := filepath.Join(uploadsDir, "chat", "pending", retrySession)
		retry := url.Values{"message": {"Continue locally"}, "agent_id": {choice}, "attachment_session_id": {retrySession}}
		for _, code := range []int{500, 200} {
			data, err := os.ReadFile(filepath.Join(dir, "notes.txt"))
			require.NoError(t, err)
			require.Equal(t, "remote draft", string(data))
			if code == 200 {
				h.execRepo = execStore
			}
			response := httptest.NewRecorder()
			e.ServeHTTP(response, serversRequest(http.MethodPost, "/tasks/"+task.ID+"/thread", retry))
			require.Equal(t, code, response.Code, response.Body.String())
		}
		require.NoDirExists(t, dir)
	} else {
		require.Equal(t, "true", rec.Header().Get("X-Task-Handoff-Accepted"))
		require.NoDirExists(t, pending)
	}
	restored := rec.Header().Get("X-Task-Handoff-Draft-Session")
	require.NotEmpty(t, restored)
	require.Equal(t, localProject.ID, rec.Header().Get("X-Task-Handoff-Project"))
	private, err := os.ReadFile(filepath.Join(uploadsDir, "chat", "pending", restored, "notes.txt"))
	require.NoError(t, err)
	require.Equal(t, "private unsent draft", string(private))
	require.NoDirExists(t, unsentDir)
	require.Equal(t, "/tasks/"+task.ID+"?tab=chat", rec.Header().Get("X-Task-Handoff-URL"))
	require.Equal(t, localProject.ID, rec.Header().Get("X-Task-Handoff-Project"))
	require.Eventually(t, func() bool {
		current, err := h.taskRepo.GetByID(ctx, task.ID)
		return err == nil && current != nil && models.IsTerminalStatus(current.Status)
	}, 5*time.Second, 20*time.Millisecond)
	imported, err := h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, localProject.ID, imported.ProjectID)
	require.Equal(t, choice, imported.ModelChoice())
	require.Equal(t, imported.WorktreePath, mock.LastCall().WorkDir)
	select {
	case prompt := <-historyPrompt:
		expected := "Remote work " + taskmention.Link("Earlier name", remoteProject.ID+"/"+remoteid.ID(sid, sibling.ID)) + " and " + taskmention.Link("Local", local.ID) + " and " + taskmention.Link("Self", task.ID)
		require.Equal(t, taskmention.Prompt(expected), prompt[0])
		turns, err := h.execRepo.ListByTaskChronologicalPage(ctx, task.ID, 0, 2)
		require.NoError(t, err)
		require.Len(t, turns, 2)
		original := turns[0]
		if original.IsFollowup {
			original = turns[1]
		}
		require.Equal(t, expected, original.PromptSent)
		replay, err := h.execRepo.ReplayMessagesByExecutionIDs(ctx, []string{original.ID})
		require.NoError(t, err)
		require.Len(t, replay[original.ID], 1)
		require.Equal(t, expected, replay[original.ID][0].UserContent)
		if auto {
			require.Contains(t, prompt[1], "[Task: Remote-first task, task_id="+task.ID+"]")
			require.Contains(t, prompt[1], "[Task: Sibling, task_id="+remoteid.ID(sid, sibling.ID)+"]")
		}
	default:
		t.Fatal("remote history missing from follow-up")
	}
	data, err := os.ReadFile(filepath.Join(imported.WorktreePath, "file.txt"))
	require.NoError(t, err)
	if conversation {
		require.Equal(t, "base\n", string(data))
		require.NotEqual(t, target, imported.WorktreePath)
	} else {
		require.Equal(t, "unstaged\n", string(data))
	}
	turns, err := h.execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, turns, 2)
	files, err := h.attachmentRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, files, 1)
	draft, err := os.ReadFile(files[0].FilePath)
	require.NoError(t, err)
	require.Equal(t, "remote draft", string(draft))
	// Another window still has the old remote URL, including its polling URLs.
	for _, suffix := range []string{"", "/detail-status", "/thread", "/thread/pending-inputs"} {
		for _, htmx := range []bool{false, true} {
			req := serversRequest(http.MethodGet, "/tasks/"+remoteid.ID(sid, task.ID)+suffix, nil)
			if htmx {
				req.Header.Set("HX-Request", "true")
			} else {
				req.Header.Del("HX-Request")
			}
			response := httptest.NewRecorder()
			e.ServeHTTP(response, req)
			if htmx {
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				if suffix == "" {
					require.Contains(t, response.Header().Get("HX-Location"), "/tasks/"+task.ID+"?tab=chat")
				} else {
					require.Equal(t, "/tasks/"+task.ID+"?tab=chat", response.Header().Get("X-Task-Location"))
				}
				require.Equal(t, "none", response.Header().Get("HX-Reswap"))
			} else {
				require.Equal(t, http.StatusFound, response.Code, response.Body.String())
				require.Equal(t, "/tasks/"+task.ID+"?tab=chat", response.Header().Get("Location"))
			}
		}
	}
	// Retrying the old transport address never admits the prompt twice.
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, endpoint, url.Values{"message": {"Continue locally"}, "server_id": {"local"}, "agent_id": {choice}}))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Empty(t, rec.Header().Get("X-Task-Handoff-Accepted"))
	turns, err = h.execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, turns, 2)
}

func TestTaskMoveCheckoutRejectsUnrelatedBranchLocation(t *testing.T) {
	source, _ := moveTestRepo(t)
	ctx := context.Background()
	taskID := "abcdef0123456789abcdef0123456789"
	branch := "task/abcdef01-followup-12345"
	path := filepath.Join(source, ".worktrees", "unrelated")
	require.NoError(t, service.CreateTaskCheckout(ctx, source, path, branch, "HEAD"))
	_, err := findTaskMoveCheckout(ctx, source, taskID, branch)
	require.ErrorContains(t, err, "outside this task's worktrees")
}

func assertHandoffEvent(t *testing.T, sub events.Subscriber, kind events.TaskEventType, taskID string) events.TaskEvent {
	t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case event := <-sub:
			if event.TaskID == taskID {
				require.NotEqual(t, events.TaskDeleted, event.Type, "handoff must not close the open conversation")
			}
			if event.Type == kind && event.TaskID == taskID {
				require.NotEmpty(t, event.ProjectID)
				return event
			}
		case <-timeout.C:
			t.Fatalf("missing %s event for task %s", kind, taskID)
		}
	}
}

func TestTaskMoveGitRoundTripWithUpstreamWithoutHEAD(t *testing.T) {
	source, target := moveTestRepo(t)
	ctx := context.Background()
	repoURL := "https://github.com/acme/task-move.git"
	moveTestGit(t, target, "remote", "set-url", "origin", repoURL)
	moveTestGit(t, target, "remote", "rename", "origin", "upstream")
	moveTestGit(t, target, "symbolic-ref", "--delete", "refs/remotes/upstream/HEAD")
	first := models.TaskMoveSnapshot{TransferID: generateSessionID(), RepoURL: repoURL}
	outgoing := t.TempDir()
	known, err := taskMoveKnownCommits(ctx, target, "https://github.com/acme/task-move.git", "", 0)
	require.NoError(t, err)
	require.NoError(t, snapshotTaskGit(ctx, source, outgoing, &first, known...))
	dest := filepath.Join(target, ".worktrees", "roundtrip")
	require.NoError(t, restoreTaskGit(ctx, target, filepath.Join(outgoing, "code.bundle"), dest, "task/roundtrip", first))
	require.NoError(t, os.WriteFile(filepath.Join(dest, "cloud.txt"), []byte("cloud edit"), 0600))
	back := models.TaskMoveSnapshot{TransferID: generateSessionID(), RepoURL: repoURL}
	incoming := t.TempDir()
	known, err = taskMoveKnownCommits(ctx, source, "https://github.com/acme/task-move.git", "main", 0)
	require.NoError(t, err)
	require.NoError(t, snapshotTaskGit(ctx, dest, incoming, &back, known...))
	// A prerequisite in the bundle header proves published history was excluded.
	bundle, err := os.ReadFile(filepath.Join(incoming, "code.bundle"))
	require.NoError(t, err)
	base := first.Head
	require.Contains(t, string(bundle), "\n-"+base+" ")
	require.NoError(t, restoreTaskGit(ctx, source, filepath.Join(incoming, "code.bundle"), source, "main", back))
	data, err := os.ReadFile(filepath.Join(source, "cloud.txt"))
	require.NoError(t, err)
	require.Equal(t, "cloud edit", string(data))
	require.Equal(t, moveTestGit(t, dest, "status", "--porcelain"), moveTestGit(t, source, "status", "--porcelain"))
}

func TestTaskMoveGitNoSharedHistoryCreatesFullBundle(t *testing.T) {
	source, _ := moveTestRepo(t)
	moveTestGit(t, source, "remote", "remove", "origin")
	snapshot := models.TaskMoveSnapshot{TransferID: generateSessionID()}
	temp := t.TempDir()
	require.NoError(t, snapshotTaskGit(context.Background(), source, temp, &snapshot))
	empty := t.TempDir()
	moveTestGit(t, empty, "init", "-b", "main")
	require.NoError(t, restoreTaskGit(context.Background(), empty, filepath.Join(temp, "code.bundle"), filepath.Join(empty, ".worktrees", "new"), "task/new", snapshot))
}

// Populate another destination branch so the shared base is beyond the first page.
func addMoveHistoryAhead(t *testing.T, repo string) string {
	t.Helper()
	// A fetch after this import can start a detached commit-graph write during TempDir cleanup.
	moveTestGit(t, repo, "config", "--local", "maintenance.auto", "false")
	base := moveTestGit(t, repo, "rev-parse", "HEAD")
	var input strings.Builder
	for i := 1; i <= taskMoveHistoryBatchSize; i++ {
		fmt.Fprintf(&input, "commit refs/heads/ahead\nmark :%d\ncommitter Test <test@example.com> %d +0000\ndata 4\ntest\n", i, 1900000000+i)
		if i == 1 {
			fmt.Fprintf(&input, "from %s\n", base)
		} else {
			fmt.Fprintf(&input, "from :%d\n", i-1)
		}
		input.WriteString("\n")
	}
	cmd := exec.Command("git", "fast-import", "--quiet")
	cmd.Dir = repo
	cmd.Stdin = strings.NewReader(input.String())
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return base
}

func TestTaskMoveHistoryBeyondFirstPage(t *testing.T) {
	source, target := moveTestRepo(t)
	base := addMoveHistoryAhead(t, target)
	ctx := context.Background()
	var offsets []int
	known, err := negotiateTaskMoveHistory(ctx, func(offset int) ([]string, error) {
		offsets = append(offsets, offset)
		return taskMoveKnownCommits(ctx, target, "https://github.com/acme/task-move.git", "ahead", offset)
	}, func(commits []string) ([]string, error) {
		return taskMoveCommonCommits(ctx, source, commits)
	})
	require.NoError(t, err)
	require.Equal(t, []int{0, taskMoveHistoryBatchSize}, offsets)
	require.Contains(t, known, base)
	snap := models.TaskMoveSnapshot{TransferID: generateSessionID()}
	temp := t.TempDir()
	require.NoError(t, snapshotTaskGit(ctx, source, temp, &snap, known...))
	bundle, err := os.ReadFile(filepath.Join(temp, "code.bundle"))
	require.NoError(t, err)
	header := strings.SplitN(string(bundle), "\n\n", 2)[0]
	require.Contains(t, header, "\n-"+base+" ")
	require.NoError(t, restoreTaskGit(ctx, target, filepath.Join(temp, "code.bundle"), filepath.Join(target, ".worktrees", "paged"), "task/paged", snap))
}

func TestTaskMoveHistoryExhaustionAndErrors(t *testing.T) {
	ctx := context.Background()
	var offsets []int
	known, err := negotiateTaskMoveHistory(ctx, func(offset int) ([]string, error) {
		offsets = append(offsets, offset)
		if offset == 0 {
			return make([]string, taskMoveHistoryBatchSize), nil
		}
		return []string{"last"}, nil
	}, func([]string) ([]string, error) { return nil, nil })
	require.NoError(t, err)
	require.Empty(t, known)
	require.Equal(t, []int{0, taskMoveHistoryBatchSize}, offsets)
	failure := errors.New("destination disconnected")
	_, err = negotiateTaskMoveHistory(ctx, func(int) ([]string, error) { return nil, failure }, func([]string) ([]string, error) { t.Fatal("must not match after read failure"); return nil, nil })
	require.ErrorIs(t, err, failure)
	_, err = negotiateTaskMoveHistory(ctx, func(int) ([]string, error) { return []string{"commit"}, nil }, func([]string) ([]string, error) { return nil, failure })
	require.ErrorIs(t, err, failure)
}

func TestTaskMoveHistoryUsesTaskBranchOrPrimary(t *testing.T) {
	source, target := moveTestRepo(t)
	ctx := context.Background()
	base := moveTestGit(t, target, "rev-parse", "main")
	// Unrelated newer branch history must not affect fallback to primary.
	addMoveHistoryAhead(t, target)
	known, err := taskMoveKnownCommits(ctx, target, "https://github.com/acme/task-move.git", "task/returning", 0)
	require.NoError(t, err)
	require.Equal(t, []string{base}, known)
	moveTestGit(t, target, "fetch", source, "main:refs/heads/task/returning")
	taskHead := moveTestGit(t, source, "rev-parse", "HEAD")
	known, err = taskMoveKnownCommits(ctx, target, "https://github.com/acme/task-move.git", "task/returning", 0)
	require.NoError(t, err)
	require.Equal(t, taskHead, known[0])
	require.Contains(t, known, base)
	// No task worktree is required; the branch itself suffices.
	moveTestGit(t, target, "branch", "-D", "task/returning")
	moveTestGit(t, target, "branch", "-m", "main", "trunk")
	moveTestGit(t, target, "update-ref", "refs/remotes/origin/trunk", base)
	moveTestGit(t, target, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/trunk")
	moveTestGit(t, target, "remote", "set-url", "origin", "git@github.com:acme/task-move.git")
	moveTestGit(t, target, "remote", "rename", "origin", "upstream")
	known, err = taskMoveKnownCommits(ctx, target, "https://github.com/acme/task-move.git", "task/returning", 0)
	require.NoError(t, err)
	require.Equal(t, []string{base}, known)
}

func TestTaskMovePrimaryFallbacks(t *testing.T) {
	_, target := moveTestRepo(t)
	ctx := context.Background()
	url := "https://github.com/acme/task-move.git"
	base := moveTestGit(t, target, "rev-parse", "main")
	moveTestGit(t, target, "remote", "remove", "origin")
	known, err := taskMoveKnownCommits(ctx, target, url, "task/missing", 0)
	require.NoError(t, err)
	require.Equal(t, []string{base}, known)
	moveTestGit(t, target, "branch", "-m", "main", "master")
	known, err = taskMoveKnownCommits(ctx, target, url, "task/missing", 0)
	require.NoError(t, err)
	require.Equal(t, []string{base}, known)
	moveTestGit(t, target, "branch", "-m", "master", "trunk")
	moveTestGit(t, target, "remote", "add", "origin", "https://github.com/other/repo.git")
	moveTestGit(t, target, "update-ref", "refs/remotes/origin/trunk", base)
	moveTestGit(t, target, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/trunk")
	_, err = taskMoveKnownCommits(ctx, target, url, "task/missing", 0)
	require.ErrorContains(t, err, "Cannot determine destination primary branch")
	// The task branch still takes precedence without a known primary branch.
	moveTestGit(t, target, "branch", "task/existing", "trunk")
	known, err = taskMoveKnownCommits(ctx, target, url, "task/existing", 0)
	require.NoError(t, err)
	require.Equal(t, []string{base}, known)
}

func TestTaskMoveDeleteInterruptedSource(t *testing.T) {
	previous := uploadsDir
	uploadsDir = t.TempDir()
	t.Cleanup(func() { uploadsDir = previous })
	h, e, _ := setupTestHandler(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := createProject(t, h, "Interrupted switch")
	task := createTask(t, h, project.ID, "Delete interrupted source", func(task *models.Task) {
		task.Status = models.StatusCompleted
		task.Category = models.CategoryCompleted
	})
	move, err := h.taskRepo.BeginTaskMove(ctx, task.ID, "offline")
	require.NoError(t, err)
	path, err := taskMovePath(move.ID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte("archive"), 0600))
	_, _, release, err := h.reserveMove(ctx, task.ID, false)
	require.NoError(t, err)
	assertCode(t, htmxDelete(e, "/tasks/"+task.ID), http.StatusConflict)
	release()
	require.FileExists(t, path)
	rec := htmxDelete(e, "/tasks/"+task.ID)
	assertCode(t, rec, http.StatusOK)
	assertNotContains(t, rec, task.Title)
	require.NoFileExists(t, path)
	remaining, err := h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, remaining.TrashedAt)
	lock, err := h.taskRepo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, lock)
}

func TestTaskMoveLeaseExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &Handler{}
		id := "source"
		first, err := h.acquireMove(id, "", taskMoveTTL)
		require.NoError(t, err)
		a := taskMoveArgs{TaskID: id, Lease: first}
		time.Sleep(taskMoveTTL * 2 / 3)
		l, err := h.lockMoveLease(a)
		require.NoError(t, err)
		l.arm(h, id, taskMoveTTL)
		l.mu.Unlock()
		time.Sleep(taskMoveTTL * 2 / 3)
		unpin, err := h.pinMove(a)
		require.NoError(t, err)
		time.Sleep(taskMoveTTL)
		synctest.Wait()
		_, err = h.acquireMove(id, "", taskMoveTTL)
		require.Error(t, err, "in-flight source operation still owns the task")
		unpin()
		second, err := h.acquireMove(id, "", taskMoveTTL)
		require.NoError(t, err)
		require.NotEqual(t, first, second)
		_, err = h.lockMoveLease(a)
		require.Error(t, err, "expired attempt cannot release or renew its replacement")
		time.Sleep(taskMoveTTL + time.Second)
		synctest.Wait()
		_, busy := h.taskTransfers.Load(id)
		require.False(t, busy)
	})
}

func TestTaskMoveDeleteAbandonedImport(t *testing.T) {
	env := newActionEnv(t)
	snapshot := models.TaskMoveSnapshot{TransferID: generateSessionID(), Task: models.Task{ID: generateSessionID(), ProjectID: env.project.ID, Title: "Partial import"}}
	imported, err := env.h.taskRepo.ImportTaskMove(env.ctx, snapshot)
	require.NoError(t, err)
	ref := TaskRef{TaskID: imported.TaskID, ProjectID: env.project.ID}
	// A retry has reserved the destination but has not started the import yet.
	retry := taskMoveImportArgs{ProjectID: ref.ProjectID, TaskID: ref.TaskID, TransferID: snapshot.TransferID, Token: generateSessionID()}
	previous := uploadsDir
	uploadsDir = t.TempDir()
	t.Cleanup(func() { uploadsDir = previous })
	func() {
		ctx, lease, release, err := env.h.reserveExpiringMove(env.ctx, retry.reservation())
		require.NoError(t, err)
		defer release()
		retry.Lease = lease.LeaseID
		_, res := runAction[string](t, env.h, env.ctx, "task.delete", ref)
		require.Equal(t, "status:409", res.Code, "delete before first chunk")
		retry.Data = []byte("partial archive")
		_, err = actStageTaskMove(env.h, ctx, retry)
		require.NoError(t, err)
		_, res = runAction[string](t, env.h, env.ctx, "task.delete", ref)
		require.Equal(t, "status:409", res.Code, "delete between chunks")
	}()
	move, err := env.h.taskRepo.GetTaskMove(env.ctx, ref.TaskID)
	require.NoError(t, err)
	require.Equal(t, "receiving", move.State)
	_, res := runAction[string](t, env.h, env.ctx, "task.delete", ref)
	requireOK(t, res)
	require.Nil(t, env.reload(t, ref.TaskID))
	move, err = env.h.taskRepo.GetTaskMove(env.ctx, ref.TaskID)
	require.NoError(t, err)
	require.Nil(t, move)
	// Late traffic from the released attempt cannot restore the deleted task.
	retry.Offset = int64(len(retry.Data))
	_, err = actStageTaskMove(env.h, env.ctx, retry)
	require.ErrorContains(t, err, "Transfer expired")
	_, err = actImportTaskMove(env.h, env.ctx, retry)
	require.ErrorContains(t, err, "Transfer expired")
	require.Nil(t, env.reload(t, ref.TaskID))
}

func TestTaskMoveDeleteCleansArchiveAndRetainsAttachments(t *testing.T) {
	previous := uploadsDir
	uploadsDir = t.TempDir()
	t.Cleanup(func() { uploadsDir = previous })
	env := newActionEnv(t)
	task, ref := env.task(t, "Archive cleanup", func(task *models.Task) {
		task.Status = models.StatusCompleted
		task.Category = models.CategoryCompleted
	})
	// Nonempty directories fail os.Remove even when the test runs as root.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "child"), nil, 0600))
	require.NoError(t, env.h.attachmentRepo.Create(env.ctx, &models.Attachment{TaskID: task.ID, FileName: "bad.txt", FilePath: dir, MediaType: "text/plain"}))
	move, err := env.h.taskRepo.BeginTaskMove(env.ctx, task.ID, "offline")
	require.NoError(t, err)
	path, err := taskMovePath(move.ID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte("archive"), 0600))
	_, err = actDeleteTask(env.h, env.ctx, ref)
	require.NoError(t, err)
	require.NotNil(t, env.reload(t, task.ID).TrashedAt)
	require.FileExists(t, filepath.Join(dir, "child"))
	require.NoFileExists(t, path)
}

func TestTaskMoveArchiveCleanupRetries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "move.zip")
	require.NoError(t, os.Mkdir(path, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "child"), nil, 0600))
	synctest.Test(t, func(t *testing.T) {
		removeTransferZip(path, "test", 0)
		require.NoError(t, os.RemoveAll(path))
		require.NoError(t, os.WriteFile(path, nil, 0600))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.NoFileExists(t, path)
	})
}

func TestTaskMoveBulkDeleteSkipsReadyImport(t *testing.T) {
	env := newActionEnv(t)
	id := generateSessionID()
	snapshot := models.TaskMoveSnapshot{TransferID: generateSessionID(), Task: models.Task{ID: id, ProjectID: env.project.ID, Title: "Incoming"}}
	other, _ := env.task(t, "Unrelated", func(tk *models.Task) { tk.Status = models.StatusCompleted; tk.Category = models.CategoryCompleted })
	func() {
		ctx, _, release, err := env.h.reserveExpiringMove(env.ctx, taskMoveArgs{TaskID: id, ImportProjectID: env.project.ID})
		require.NoError(t, err)
		defer release()
		_, err = env.h.taskRepo.ImportTaskMove(ctx, snapshot)
		require.NoError(t, err)
		require.NoError(t, env.h.taskRepo.FinishTaskMoveImport(ctx, id, snapshot.TransferID, t.TempDir(), "task/incoming"))
		// The destination is already completed, but the source has not finalized.
		n, res := runAction[int](t, env.h, env.ctx, "board.delete_completed", env.project.ID)
		requireOK(t, res)
		require.Equal(t, 1, n)
		require.NotNil(t, env.reload(t, other.ID).TrashedAt)
		require.NotNil(t, env.reload(t, id))
	}()
	n, res := runAction[int](t, env.h, env.ctx, "board.delete_completed", env.project.ID)
	requireOK(t, res)
	require.Equal(t, 1, n)
	require.NotNil(t, env.reload(t, id).TrashedAt)
}

func TestTaskMoveBulkDeleteSkipsReservedSource(t *testing.T) {
	for _, category := range []models.TaskCategory{models.CategoryBacklog, models.CategoryActive, models.CategoryCompleted} {
		t.Run(string(category), func(t *testing.T) {
			env := newActionEnv(t)
			task, _ := env.task(t, "Source", func(tk *models.Task) {
				tk.Category = category
				tk.Status = models.StatusCompleted
				if category == models.CategoryActive {
					tk.Status = models.StatusPending
				}
			})
			_, _, release, err := env.h.reserveMove(env.ctx, task.ID, false)
			require.NoError(t, err)
			defer release()
			_, res := runAction[int](t, env.h, env.ctx, "board.delete_"+string(category), env.project.ID)
			requireOK(t, res)
			require.Nil(t, env.reload(t, task.ID).TrashedAt)
		})
	}
}

func TestTaskMoveConversationRoundTrip(t *testing.T) {
	h, e := setupHubHandler(t)
	previous := uploadsDir
	uploadsDir = t.TempDir()
	t.Cleanup(func() { uploadsDir = previous })
	srv, _, owner := fakeRemoteOV(t, "secret")
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	source, target := moveTestRepo(t)
	project := createProject(t, h, "Local origin")
	project.RepoPath, project.RepoURL = source, "https://github.com/acme/task-move.git"
	require.NoError(t, h.projectSvc.Update(ctx, project))
	dest := createProject(t, owner, "Remote copy")
	dest.RepoPath, dest.RepoURL = target, project.RepoURL
	require.NoError(t, owner.projectSvc.Update(ctx, dest))
	task := createTask(t, h, project.ID, "Review only", func(task *models.Task) {
		task.Status = models.StatusCompleted
		task.Category = models.CategoryCompleted
	})
	_, _, err := h.taskRepo.SaveTaskChecklist(ctx, task.ID, models.TaskChecklist{Items: []models.ChecklistItem{{ID: "one", Title: "Verify", Content: "Check the test output"}}, Mutation: "save"})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Cloud"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(ctx)) == 1 }, 5*time.Second, 10*time.Millisecond)
	branch := service.TaskWorktreeBranch(task)
	moveTestGit(t, target, "branch", branch)
	_, err = h.moveTask(ctx, task.ID, sid, moveDraft{}, nil)
	require.ErrorContains(t, err, "branch already exists")
	move, err := h.taskRepo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, move, "collision must not freeze source")
	moveTestGit(t, target, "branch", "-d", branch)
	for _, step := range []struct {
		from, to string
		handler  *Handler
		repo     string
	}{{task.ID, sid, owner, target}, {remoteid.ID(sid, task.ID), "local", h, source}} {
		result, err := h.moveTask(ctx, step.from, step.to, moveDraft{}, nil)
		require.NoError(t, err)
		imported, err := step.handler.taskRepo.GetByID(ctx, task.ID)
		require.NoError(t, err)
		require.NotNil(t, imported)
		require.Empty(t, imported.WorktreePath)
		require.Empty(t, imported.WorktreeBranch)
		require.Equal(t, models.MergeStatusNone, imported.MergeStatus)
		require.NoDirExists(t, service.TaskWorktreePath(step.repo, task.ID))
		checklist, err := step.handler.taskRepo.GetTaskChecklist(ctx, task.ID)
		require.NoError(t, err)
		require.Len(t, checklist.Items, 1)
		require.Equal(t, "Verify", checklist.Items[0].Title)
		_, err = actRetireTaskMove(h, ctx, taskMoveArgs{TaskID: step.from, TransferID: result.TransferID})
		require.NoError(t, err)
		_, err = actAcknowledgeTaskMove(h, ctx, taskMoveArgs{TaskID: result.TaskID, TransferID: result.TransferID})
		require.NoError(t, err)
	}
}

func TestTaskMoveArchiveModes(t *testing.T) {
	sha := strings.Repeat("a", 40)
	legacy := models.TaskMoveSnapshot{Head: sha, Index: sha, Worktree: sha}
	require.NoError(t, validateTaskMoveArchive(legacy, true))
	require.Error(t, validateTaskMoveArchive(legacy, false))
	require.Error(t, validateTaskMoveArchive(models.TaskMoveSnapshot{}, false))
	legacy.Mode = models.TaskMoveConversation
	require.Error(t, validateTaskMoveArchive(legacy, false))
	conversation := models.TaskMoveSnapshot{Mode: models.TaskMoveConversation}
	require.NoError(t, validateTaskMoveArchive(conversation, false))
	require.Error(t, validateTaskMoveArchive(conversation, true))
	conversation.Task.MergeStatus = models.MergeStatusPending
	require.Error(t, validateTaskMoveArchive(conversation, false))
	conversation.Task.MergeStatus = models.MergeStatusNone
	conversation.PullRequest = &models.TaskPullRequest{NeedsRepublish: true}
	require.Error(t, validateTaskMoveArchive(conversation, false))
	require.Error(t, validateTaskMoveArchive(models.TaskMoveSnapshot{Mode: "unknown"}, false))
}

func TestTaskMoveLegacyGrant(t *testing.T) {
	type legacyGrant struct{ LeaseID, ProjectID string }
	old := legacyGrant{LeaseID: generateSessionID(), ProjectID: generateSessionID()}
	data, err := remote.Encode(old)
	require.NoError(t, err)
	var grant moveGrant
	require.NoError(t, remote.Decode(data, &grant))
	require.False(t, grant.ConversationMoves)
	grant.ConversationMoves = true
	data, err = remote.Encode(grant)
	require.NoError(t, err)
	var decoded legacyGrant
	require.NoError(t, remote.Decode(data, &decoded))
	require.Equal(t, old, decoded)
}
