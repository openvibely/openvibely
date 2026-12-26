package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
)

func TestHandler_GetTaskChangesFile_LoadsRequestedInlineFile(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	defer db.Close()

	ctx := targetOwnerContext(t)
	projectRepo := db.Projects
	projects, err := projectRepo.List(ctx)
	if err != nil || len(projects) == 0 {
		t.Fatalf("expected default project, err=%v", err)
	}
	project := projects[0]
	reviewRepo := db.ReviewComments
	h.SetReviewCommentRepo(reviewRepo)

	task := &models.Task{
		ProjectID: project.ID,
		Title:     "Per-file load test",
		Category:  models.CategoryCompleted,
		Status:    models.StatusCompleted,
		Prompt:    "test",
	}
	if err := h.taskSvc.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	comment := &models.ReviewComment{
		TaskID:      task.ID,
		FilePath:    "b.txt",
		LineNumber:  1,
		LineType:    "new",
		CommentText: "Review this lazy file",
		ReviewedBy:  "user",
	}
	if err := reviewRepo.Create(ctx, comment); err != nil {
		t.Fatalf("create review comment: %v", err)
	}

	agents, err := h.llmConfigRepo.List(ctx)
	if err != nil || len(agents) == 0 {
		t.Fatalf("list agents: %v", err)
	}
	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agents[0].ID,
		Status:        models.ExecCompleted,
		PromptSent:    "prompt",
	}
	if err := h.execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	diff := `diff --git a/a.txt b/a.txt
--- a/a.txt
+++ b/a.txt
@@ -1 +1 @@
-old
+new
diff --git a/b.txt b/b.txt
--- a/b.txt
+++ b/b.txt
@@ -1 +1 @@
-foo
+bar
`
	if err := h.execRepo.UpdateDiffOutput(ctx, exec.ID, diff); err != nil {
		t.Fatalf("update diff output: %v", err)
	}

	// Exercise the real project-boundary middleware with All projects selected.
	if err := h.settingsRepo.Set(ctx, uiPreferenceSelectedProjectIDKey, models.AllProjectsID); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{models.AllProjectsID, project.ID} {
		for _, view := range []string{"inline", "split"} {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes/file?chunk=0&file_index=1&view="+view+"&project_id="+scope, nil))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "data-diff-chunk-response") {
				t.Fatalf("%s/%s: %d %s", scope, view, rec.Code, rec.Body.String())
			}
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes/file?chunk=0&file_index=1&view=inline", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(bootstrapRequest(req), rec)
	c.SetParamNames("taskId")
	c.SetParamValues(task.ID)

	if err := h.GetTaskChangesFile(c); err != nil {
		t.Fatalf("GetTaskChangesFile failed: %v", err)
	}

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="diff-file-1"`) {
		t.Fatalf("expected inline file card for file index 1, got: %s", body)
	}
	if !strings.Contains(body, "b.txt") {
		t.Fatalf("expected loaded card to include requested file name, got: %s", body)
	}
	if !strings.Contains(body, `data-comment-id="`+comment.ID+`"`) || !strings.Contains(body, comment.CommentText) {
		t.Fatalf("expected review comment in review-enabled lazy card, got: %s", body)
	}

	for _, identity := range []struct {
		path   string
		status int
	}{{"b.txt", http.StatusOK}, {"a.txt", http.StatusConflict}, {"removed.txt", http.StatusConflict}} {
		req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes/file?chunk=0&file_index=1&view=inline&file_path="+url.QueryEscape(identity.path), nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("taskId")
		c.SetParamValues(task.ID)
		if err := h.GetTaskChangesFile(c); err != nil {
			e.HTTPErrorHandler(err, c)
		}
		if rec.Code != identity.status {
			t.Fatalf("file identity %q: status=%d want=%d", identity.path, rec.Code, identity.status)
		}
	}

	for _, tc := range []struct {
		query  string
		status int
	}{
		{"chunk=0", http.StatusOK},
		{"chunk=", http.StatusBadRequest},
		{"chunk=-1", http.StatusBadRequest},
		{"chunk=999", http.StatusBadRequest},
		{"chunk=0&revision=stale", http.StatusConflict},
		{"chunk=0&anchor_old_line=-1", http.StatusBadRequest},
		{"chunk=0&anchor_new_line=oops", http.StatusBadRequest},
	} {
		req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes/file?file_index=1&view=split&"+tc.query, nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("taskId")
		c.SetParamValues(task.ID)
		if err := h.GetTaskChangesFile(c); err != nil {
			e.HTTPErrorHandler(err, c)
		}
		if rec.Code != tc.status {
			t.Fatalf("%s: got %d want %d", tc.query, rec.Code, tc.status)
		}
		if tc.status == http.StatusOK && !strings.Contains(rec.Body.String(), "data-diff-chunk-response") {
			t.Fatal("missing chunk metadata")
		}
	}

	largeDiff := "diff --git a/large.txt b/large.txt\n--- a/large.txt\n+++ b/large.txt\n@@ -1,1000 +1,1000 @@\n" + strings.Repeat("-old\n+new\n", 1000)
	if err := h.execRepo.UpdateDiffOutput(ctx, exec.ID, largeDiff); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ view, anchor, chunk string }{
		{"inline", "anchor_new_line=401", "4"},
		{"split", "anchor_new_line=401", "2"},
		{"split", "anchor_old_line=401", "2"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes/file?file_index=0&chunk=0&view="+tc.view+"&"+tc.anchor, nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("taskId")
		c.SetParamValues(task.ID)
		if err := h.GetTaskChangesFile(c); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rec.Body.String(), `data-chunk="`+tc.chunk+`"`) {
			t.Fatalf("%s %s did not return anchor chunk %s", tc.view, tc.anchor, tc.chunk)
		}
	}

}

func TestHandlerLoadTaskReviewComments_PreservesOptionalReadContract(t *testing.T) {
	h, _, _, db := setupTestHandlerWithStores(t)
	defer db.Close()

	ctx := targetOwnerContext(t)
	project := createProject(t, h, "Review comment loader")
	task := createTask(t, h, project.ID, "Review comment loader task")
	reviewRepo := db.ReviewComments
	h.SetReviewCommentRepo(reviewRepo)
	comment := &models.ReviewComment{
		TaskID:      task.ID,
		FilePath:    "main.go",
		LineNumber:  4,
		LineType:    "new",
		CommentText: "Keep this comment",
		ReviewedBy:  "user",
	}
	if err := reviewRepo.Create(ctx, comment); err != nil {
		t.Fatalf("create review comment: %v", err)
	}

	comments := h.loadTaskReviewComments(ctx, task.ID)
	if len(comments) != 1 || comments[0].ID != comment.ID || comments[0].CommentText != comment.CommentText {
		t.Fatalf("expected persisted review comment, got %+v", comments)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if comments := h.loadTaskReviewComments(cancelledCtx, task.ID); len(comments) != 0 {
		t.Fatalf("expected listing errors to be suppressed, got %+v", comments)
	}

	h.SetReviewCommentRepo(nil)
	if comments := h.loadTaskReviewComments(ctx, task.ID); comments != nil {
		t.Fatalf("expected nil comments without a configured repository, got %+v", comments)
	}
}

func TestHandler_GetTaskChangesFile_RecoversLiveWorktreeLineage(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	defer db.Close()

	ctx := targetOwnerContext(t)
	repoDir := t.TempDir()
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "config", "user.email", "test@example.com")
	runGit(repoDir, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", "base.txt")
	runGit(repoDir, "commit", "-m", "initial")

	project := &models.Project{Name: "lazy diff recovery", RepoPath: repoDir}
	if err := h.projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := createTask(t, h, project.ID, "Recover lazy diff lineage", func(task *models.Task) {
		task.Category = models.CategoryActive
		task.Status = models.StatusRunning
		task.MergeTargetBranch = "main"
	})

	worktreePath := filepath.Join(repoDir, ".worktrees", "task_"+task.ID)
	worktreeBranch := "task/" + task.ID[:8] + "-current-lineage"
	runGit(repoDir, "worktree", "add", "-b", worktreeBranch, worktreePath, "main")
	if err := os.WriteFile(filepath.Join(worktreePath, "live.txt"), []byte("live lineage\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(worktreePath, "add live lineage"); err != nil {
		t.Fatalf("commit live change: %v", err)
	}

	agents, err := h.llmConfigRepo.List(ctx)
	if err != nil || len(agents) == 0 {
		t.Fatalf("list agents: %v", err)
	}
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: agents[0].ID, Status: models.ExecRunning, PromptSent: task.Prompt}
	if err := h.execRepo.Create(ctx, execution); err != nil {
		t.Fatalf("create execution: %v", err)
	}
	staleDiff := "diff --git a/stale.txt b/stale.txt\nnew file mode 100644\n--- /dev/null\n+++ b/stale.txt\n@@ -0,0 +1 @@\n+stale execution\n"
	if err := h.execRepo.UpdateDiffOutput(ctx, execution.ID, staleDiff); err != nil {
		t.Fatalf("store stale execution diff: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes/file?chunk=0&file_index=0&view=inline", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(bootstrapRequest(req), rec)
	c.SetParamNames("taskId")
	c.SetParamValues(task.ID)
	if err := h.GetTaskChangesFile(c); err != nil {
		t.Fatalf("GetTaskChangesFile: %v", err)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "live.txt") || !strings.Contains(body, "live lineage") {
		t.Fatalf("expected lazy file diff from recovered live lineage, got:\n%s", body)
	}
	if strings.Contains(body, "stale.txt") || strings.Contains(body, "stale execution") {
		t.Fatalf("expected stored execution fallback to be ignored when live worktree exists, got:\n%s", body)
	}
	updated, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("reload task: %v", err)
	}
	if updated.WorktreePath != worktreePath || updated.WorktreeBranch != worktreeBranch {
		t.Fatalf("expected recovered current lineage path=%q branch=%q, got path=%q branch=%q", worktreePath, worktreeBranch, updated.WorktreePath, updated.WorktreeBranch)
	}

	liveReq := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/changes/live?diff_output="+url.QueryEscape(staleDiff), nil)
	liveRec := httptest.NewRecorder()
	liveContext := e.NewContext(bootstrapRequest(liveReq), liveRec)
	liveContext.SetParamNames("taskId")
	liveContext.SetParamValues(task.ID)
	if err := h.GetTaskChangesLive(liveContext); err != nil {
		t.Fatalf("GetTaskChangesLive: %v", err)
	}
	liveBody := liveRec.Body.String()
	if !strings.Contains(liveBody, "live.txt") || strings.Contains(liveBody, "stale.txt") {
		t.Fatalf("expected live fragment to resolve the same recovered worktree diff, got:\n%s", liveBody)
	}
}

func TestHandler_GetTaskChangesFile_LoadsTargetedWorktreeUntrackedFile(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	defer db.Close()

	ctx := targetOwnerContext(t)
	repoDir := t.TempDir()
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "config", "user.email", "test@example.com")
	runGit(repoDir, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", "tracked.txt")
	runGit(repoDir, "commit", "-m", "initial")

	project := &models.Project{Name: "targeted lazy worktree", RepoPath: repoDir}
	if err := h.projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := createTask(t, h, project.ID, "Target lazy untracked", func(task *models.Task) {
		task.Category = models.CategoryActive
		task.Status = models.StatusRunning
		task.MergeTargetBranch = "main"
	})
	worktreePath := filepath.Join(repoDir, ".worktrees", "task_"+task.ID)
	worktreeBranch := "task/" + task.ID[:8] + "-targeted-lazy"
	runGit(repoDir, "worktree", "add", "-b", worktreeBranch, worktreePath, "main")
	if err := os.WriteFile(filepath.Join(worktreePath, "tracked.txt"), []byte("base\ntracked change\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreePath, "untracked.txt"), []byte("untracked lazy body\n"), 0644); err != nil {
		t.Fatal(err)
	}
	task.WorktreePath = worktreePath
	task.WorktreeBranch = worktreeBranch
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, worktreePath, worktreeBranch); err != nil {
		t.Fatalf("update task worktree metadata: %v", err)
	}

	// Tracked git diff files are ordered before synthetic untracked files, so the
	// second lazy card should resolve only the untracked file and not the tracked
	// file's body.
	req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes/file?chunk=0&file_index=1&view=split", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(bootstrapRequest(req), rec)
	c.SetParamNames("taskId")
	c.SetParamValues(task.ID)
	if err := h.GetTaskChangesFile(c); err != nil {
		t.Fatalf("GetTaskChangesFile: %v", err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="diff-file-split-1"`) || !strings.Contains(body, "untracked.txt") || !strings.Contains(body, "untracked lazy body") {
		t.Fatalf("expected split lazy card for untracked file, got:\n%s", body)
	}
	if strings.Contains(body, "tracked change") {
		t.Fatalf("expected targeted lazy response to omit other file hunks, got:\n%s", body)
	}
}

func TestHandler_GetTaskChangesFile_FallsBackToPreservedDiffWhenNonActiveBranchAlreadyMerged(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	defer db.Close()

	ctx := targetOwnerContext(t)
	repoDir := t.TempDir()
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "config", "user.email", "test@example.com")
	runGit(repoDir, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", "base.txt")
	runGit(repoDir, "commit", "-m", "initial")

	project := &models.Project{Name: "already merged lazy fallback", RepoPath: repoDir}
	if err := h.projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := createTask(t, h, project.ID, "Already merged lazy fallback", func(task *models.Task) {
		task.Category = models.CategoryCompleted
		task.Status = models.StatusCompleted
		task.MergeStatus = ""
		task.MergeTargetBranch = "main"
	})

	worktreePath := filepath.Join(repoDir, ".worktrees", "task_"+task.ID)
	worktreeBranch := "task/" + task.ID[:8] + "-already-merged"
	runGit(repoDir, "worktree", "add", "-b", worktreeBranch, worktreePath, "main")
	if err := os.WriteFile(filepath.Join(worktreePath, "merged.txt"), []byte("merged task output\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(worktreePath, "add merged task output"); err != nil {
		t.Fatalf("commit task output: %v", err)
	}
	runGit(repoDir, "merge", "--no-ff", "--no-edit", worktreeBranch)

	task.WorktreePath = worktreePath
	task.WorktreeBranch = worktreeBranch
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, worktreePath, worktreeBranch); err != nil {
		t.Fatalf("update task worktree metadata: %v", err)
	}

	agents, err := h.llmConfigRepo.List(ctx)
	if err != nil || len(agents) == 0 {
		t.Fatalf("list agents: %v", err)
	}
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: agents[0].ID, Status: models.ExecCompleted, PromptSent: task.Prompt}
	if err := h.execRepo.Create(ctx, execution); err != nil {
		t.Fatalf("create execution: %v", err)
	}
	preservedDiff := "diff --git a/merged.txt b/merged.txt\nnew file mode 100644\n--- /dev/null\n+++ b/merged.txt\n@@ -0,0 +1 @@\n+merged task output\n"
	if err := h.execRepo.UpdateDiffOutput(ctx, execution.ID, preservedDiff); err != nil {
		t.Fatalf("store preserved execution diff: %v", err)
	}
	if diff, ok := service.GetWorktreeDiffFileWithUncommitted(targetOwnerContext(t), repoDir, worktreeBranch, "main", worktreePath, 0); ok || strings.TrimSpace(diff) != "" {
		t.Fatalf("expected already-merged live targeted diff to be empty before fallback, ok=%v diff:\n%s", ok, diff)
	}

	req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes/file?chunk=0&file_index=0&view=inline", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(bootstrapRequest(req), rec)
	c.SetParamNames("taskId")
	c.SetParamValues(task.ID)
	if err := h.GetTaskChangesFile(c); err != nil {
		t.Fatalf("GetTaskChangesFile: %v", err)
	}

	body := rec.Body.String()
	if strings.Contains(body, "Unable to load diff file") {
		t.Fatalf("expected already-merged stale task to fall back to preserved diff, got:\n%s", body)
	}
	if !strings.Contains(body, "merged.txt") || !strings.Contains(body, "merged task output") {
		t.Fatalf("expected preserved execution diff for already-merged stale task, got:\n%s", body)
	}
}

func TestCaptureTaskDiffOutput_UsesCurrentWorktreeLineageWhenMetadataIsStale(t *testing.T) {
	h, _, _, db := setupTestHandlerWithStores(t)
	defer db.Close()

	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	repoDir := t.TempDir()
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "config", "user.email", "test@example.com")
	runGit(repoDir, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", "base.txt")
	runGit(repoDir, "commit", "-m", "initial")

	project := &models.Project{Name: "follow-up final diff", RepoPath: repoDir}
	if err := h.projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := createTask(t, h, project.ID, "Finalize current lineage", func(task *models.Task) {
		task.Category = models.CategoryActive
		task.Status = models.StatusRunning
		task.MergeTargetBranch = "main"
	})
	worktreePath := filepath.Join(repoDir, ".worktrees", "task_"+task.ID)
	worktreeBranch := "task/" + task.ID[:8] + "-followup-current"
	runGit(repoDir, "worktree", "add", "-b", worktreeBranch, worktreePath, "main")
	if err := os.WriteFile(filepath.Join(worktreePath, "committed.txt"), []byte("earlier task commit\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(worktreePath, "earlier task commit"); err != nil {
		t.Fatalf("commit earlier task output: %v", err)
	}
	if err := os.WriteFile(filepath.Join(worktreePath, "pending.txt"), []byte("later follow-up edit\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Simulate stale DB metadata after a follow-up worktree was created. Final
	// capture must still use the current managed worktree and target, not HEAD.
	task.WorktreePath = ""
	task.WorktreeBranch = ""
	diff, commitErr := h.captureTaskDiffOutput(ctx, task, nil, worktreePath, "follow-up complete")
	if commitErr != nil {
		t.Fatal(commitErr)
	}
	if !strings.Contains(diff, "committed.txt") || !strings.Contains(diff, "earlier task commit") {
		t.Fatalf("expected committed task output in target-based final diff:\n%s", diff)
	}
	if !strings.Contains(diff, "pending.txt") || !strings.Contains(diff, "later follow-up edit") {
		t.Fatalf("expected pending follow-up output in target-based final diff:\n%s", diff)
	}
}

func TestHandler_GetTaskChangesFile_InvalidIndexReturnsBadRequest(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	defer db.Close()

	ctx := targetOwnerContext(t)
	projectRepo := db.Projects
	projects, err := projectRepo.List(ctx)
	if err != nil || len(projects) == 0 {
		t.Fatalf("expected default project, err=%v", err)
	}
	project := projects[0]
	task := createTask(t, h, project.ID, "Invalid index task", func(task *models.Task) {
		task.Category = models.CategoryCompleted
		task.Status = models.StatusCompleted
	})

	req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes/file?file_index=oops&view=inline", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(bootstrapRequest(req), rec)
	c.SetParamNames("taskId")
	c.SetParamValues(task.ID)

	err = h.GetTaskChangesFile(c)
	if err == nil {
		t.Fatal("expected bad request error")
	}
	httpErr, ok := err.(*echo.HTTPError)
	if !ok {
		t.Fatalf("expected echo.HTTPError, got %T", err)
	}
	if httpErr.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", httpErr.Code)
	}
}
