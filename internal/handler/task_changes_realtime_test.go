package handler

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

// TestGetTaskChanges_ShowsRealtimeDiffDuringExecution verifies that the Changes tab
// displays in-progress diffs from running executions, not just completed ones.
// This is the end-to-end test for the realtime diff update feature.
func TestGetTaskChanges_ShowsRealtimeDiffDuringExecution(t *testing.T) {
	env := teststores.New(t)
	ctx := targetOwnerContext(t)

	projectRepo := env.Projects
	taskRepo := env.Tasks
	execRepo := env.Executions
	llmConfigRepo := env.LLMConfigs

	// Create test project
	project := &models.Project{
		Name:     "test-project",
		RepoPath: t.TempDir(),
	}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Create agent
	agent := &models.LLMConfig{
		Name:      "test-agent",
		Provider:  models.ProviderTest,
		Model:     "test-model",
		IsDefault: true,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	// Create task
	task := &models.Task{
		ProjectID: project.ID,
		Title:     "test realtime changes",
		Prompt:    "test prompt",
		Category:  models.CategoryActive,
		Status:    models.StatusRunning, // Task is running
		Priority:  2,
	}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	// Create running execution
	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning, // Execution is in progress
		PromptSent:    task.Prompt,
	}
	if err := execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	// BEFORE FIX: DiffOutput would be empty during execution
	// AFTER FIX: Simulate periodic diff update during execution
	testDiff := `diff --git a/main.go b/main.go
new file mode 100644
index 0000000..d3103f9
--- /dev/null
+++ b/main.go
@@ -0,0 +1,3 @@
+package main
+
+func main() {}
`

	// Update the running execution's diff output (this is what broadcastDiffSnapshots does)
	if err := execRepo.UpdateDiffOutput(ctx, exec.ID, testDiff); err != nil {
		t.Fatalf("update diff output: %v", err)
	}

	// Set up handler
	attachmentRepo := env.Attachments
	h := &Handler{
		projectRepo:       projectRepo,
		taskRepo:          taskRepo,
		execRepo:          execRepo,
		reviewCommentRepo: env.ReviewComments,
		taskSvc:           service.NewTaskService(taskRepo, attachmentRepo, nil),
	}

	// Create Echo instance
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(bootstrapRequest(req), rec)
	c.SetParamNames("taskId")
	c.SetParamValues(task.ID)

	// Call the handler
	if err := h.GetTaskChanges(c); err != nil {
		t.Fatalf("GetTaskChanges error: %v", err)
	}

	// Verify the response includes the in-progress diff
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got: %d", rec.Code)
	}

	body := loadInlineTaskDiffCards(t, h, e, task.ID, rec.Body.String())

	// The response should contain the diff content from the running execution
	if !strings.Contains(body, "func main") {
		t.Errorf("response should contain diff content from running execution, got:\n%s", body)
	}

	// Should show the file being added
	if !strings.Contains(body, "main.go") {
		t.Errorf("response should contain filename from diff, got:\n%s", body)
	}

	// Verify the diff is visible even though execution is still running
	freshExec, err := execRepo.GetByID(ctx, exec.ID)
	if err != nil {
		t.Fatalf("get execution: %v", err)
	}
	if freshExec.Status != models.ExecRunning {
		t.Errorf("expected execution to still be running, got: %s", freshExec.Status)
	}
}

// TestGetTaskChanges_RealtimeUpdateFlow simulates the complete realtime update flow:
// 1. Task starts running
// 2. Agent makes file changes
// 3. Diff broadcaster updates execution diff
// 4. User opens Changes tab
// 5. Changes tab shows current diff (not waiting for completion)
func TestGetTaskChanges_RealtimeUpdateFlow(t *testing.T) {
	env := teststores.New(t)
	ctx := targetOwnerContext(t)

	projectRepo := env.Projects
	taskRepo := env.Tasks
	execRepo := env.Executions
	llmConfigRepo := env.LLMConfigs

	project := &models.Project{
		Name:     "test-project",
		RepoPath: t.TempDir(),
	}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	agent := &models.LLMConfig{
		Name:      "test-agent",
		Provider:  models.ProviderTest,
		Model:     "test-model",
		IsDefault: true,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	task := &models.Task{
		ProjectID: project.ID,
		Title:     "test realtime flow",
		Prompt:    "create a new file",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Priority:  2,
	}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	// Step 1: Task starts running
	claimed, err := taskRepo.ClaimTask(ctx, task.ID)
	if err != nil || !claimed {
		t.Fatalf("claim task: claimed=%v err=%v", claimed, err)
	}

	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    task.Prompt,
	}
	if err := execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	// Step 2 & 3: Agent makes changes, diff broadcaster captures and persists
	// (Simulating what broadcastDiffSnapshots does every 2 seconds)
	initialDiff := `diff --git a/file1.txt b/file1.txt
new file mode 100644
index 0000000..ce01362
--- /dev/null
+++ b/file1.txt
@@ -0,0 +1 @@
+hello
`

	if err := execRepo.UpdateDiffOutput(ctx, exec.ID, initialDiff); err != nil {
		t.Fatalf("first diff update: %v", err)
	}

	// Step 4: User opens Changes tab while task is running
	attachmentRepo := env.Attachments
	h := &Handler{
		projectRepo:       projectRepo,
		taskRepo:          taskRepo,
		execRepo:          execRepo,
		reviewCommentRepo: env.ReviewComments,
		taskSvc:           service.NewTaskService(taskRepo, attachmentRepo, nil),
	}

	e := echo.New()
	req1 := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
	rec1 := httptest.NewRecorder()
	c1 := e.NewContext(bootstrapRequest(req1), rec1)
	c1.SetParamNames("taskId")
	c1.SetParamValues(task.ID)

	if err := h.GetTaskChanges(c1); err != nil {
		t.Fatalf("GetTaskChanges (first): %v", err)
	}

	// Step 5: Verify Changes tab shows current diff
	if !strings.Contains(rec1.Body.String(), "file1.txt") {
		t.Error("expected first diff to show file1.txt")
	}

	// Step 6: Agent continues working, diff is updated again
	time.Sleep(100 * time.Millisecond) // Simulate passage of time
	updatedDiff := `diff --git a/file1.txt b/file1.txt
new file mode 100644
index 0000000..ce01362
--- /dev/null
+++ b/file1.txt
@@ -0,0 +1 @@
+hello
diff --git a/file2.txt b/file2.txt
new file mode 100644
index 0000000..b6fc4c6
--- /dev/null
+++ b/file2.txt
@@ -0,0 +1 @@
+world
`

	if err := execRepo.UpdateDiffOutput(ctx, exec.ID, updatedDiff); err != nil {
		t.Fatalf("second diff update: %v", err)
	}

	// Step 7: User refreshes Changes tab (or SSE triggers refresh)
	req2 := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
	rec2 := httptest.NewRecorder()
	c2 := e.NewContext(bootstrapRequest(req2), rec2)
	c2.SetParamNames("taskId")
	c2.SetParamValues(task.ID)

	if err := h.GetTaskChanges(c2); err != nil {
		t.Fatalf("GetTaskChanges (second): %v", err)
	}

	// Step 8: Verify updated diff is shown (now includes file2.txt)
	body := rec2.Body.String()
	if !strings.Contains(body, "file1.txt") {
		t.Error("expected updated diff to still show file1.txt")
	}
	if !strings.Contains(body, "file2.txt") {
		t.Error("expected updated diff to show new file2.txt")
	}

	// Execution should still be running (not completed)
	freshExec, err := execRepo.GetByID(ctx, exec.ID)
	if err != nil {
		t.Fatalf("get execution: %v", err)
	}
	if freshExec.Status != models.ExecRunning {
		t.Errorf("execution should still be running, got: %s", freshExec.Status)
	}
}

// TestGetTaskChanges_StableDOMOnUnchangedDiff verifies that repeated requests to the
// Changes endpoint with the same diff produce identical HTML. This is a regression test
// for the viewport-jump bug: the frontend uses a content fingerprint to skip DOM
// replacement when the diff hasn't changed, so stable server responses are critical.
func TestGetTaskChanges_StableDOMOnUnchangedDiff(t *testing.T) {
	env := teststores.New(t)
	ctx := targetOwnerContext(t)

	projectRepo := env.Projects
	taskRepo := env.Tasks
	execRepo := env.Executions
	llmConfigRepo := env.LLMConfigs

	project := &models.Project{
		Name:     "test-project",
		RepoPath: t.TempDir(),
	}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	agent := &models.LLMConfig{
		Name:      "test-agent",
		Provider:  models.ProviderTest,
		Model:     "test-model",
		IsDefault: true,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	task := &models.Task{
		ProjectID: project.ID,
		Title:     "stable DOM test",
		Prompt:    "test",
		Category:  models.CategoryActive,
		Status:    models.StatusRunning,
		Priority:  2,
	}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    task.Prompt,
	}
	if err := execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	diffContent := `diff --git a/main.go b/main.go
new file mode 100644
--- /dev/null
+++ b/main.go
@@ -0,0 +1,5 @@
+package main
+
+func main() {
+	println("hello")
+}
diff --git a/util.go b/util.go
new file mode 100644
--- /dev/null
+++ b/util.go
@@ -0,0 +1,3 @@
+package main
+
+func helper() {}
`
	if err := execRepo.UpdateDiffOutput(ctx, exec.ID, diffContent); err != nil {
		t.Fatalf("update diff: %v", err)
	}

	attachmentRepo := env.Attachments
	h := &Handler{
		projectRepo:       projectRepo,
		taskRepo:          taskRepo,
		execRepo:          execRepo,
		reviewCommentRepo: env.ReviewComments,
		taskSvc:           service.NewTaskService(taskRepo, attachmentRepo, nil),
	}

	e := echo.New()

	// Make 3 identical requests with the same unchanged diff
	var hashes []string
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("taskId")
		c.SetParamValues(task.ID)

		if err := h.GetTaskChanges(c); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d", i, rec.Code)
		}

		body := rec.Body.String()
		// Verify content is present
		if !strings.Contains(body, "main.go") {
			t.Fatalf("request %d: expected main.go in response", i)
		}
		if !strings.Contains(body, "util.go") {
			t.Fatalf("request %d: expected util.go in response", i)
		}

		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		hashes = append(hashes, hash)
	}

	// All responses must be byte-identical (stable DOM) so the frontend
	// fingerprint can reliably detect no-change and skip DOM replacement.
	for i := 1; i < len(hashes); i++ {
		if hashes[i] != hashes[0] {
			t.Errorf("response %d differs from response 0: server returns non-deterministic HTML for the same diff; this causes unnecessary DOM replacement and viewport jumps", i)
		}
	}
}

// TestGetTaskChanges_DiffUpdateProducesDifferentDOM verifies that when the diff changes,
// the server returns different HTML. This complements TestGetTaskChanges_StableDOMOnUnchangedDiff
// and ensures the frontend fingerprint correctly detects actual content changes.
func TestGetTaskChanges_DiffUpdateProducesDifferentDOM(t *testing.T) {
	env := teststores.New(t)
	ctx := targetOwnerContext(t)

	projectRepo := env.Projects
	taskRepo := env.Tasks
	execRepo := env.Executions
	llmConfigRepo := env.LLMConfigs

	project := &models.Project{
		Name:     "test-project",
		RepoPath: t.TempDir(),
	}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	agent := &models.LLMConfig{
		Name:      "test-agent",
		Provider:  models.ProviderTest,
		Model:     "test-model",
		IsDefault: true,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	task := &models.Task{
		ProjectID: project.ID,
		Title:     "diff update DOM test",
		Prompt:    "test",
		Category:  models.CategoryActive,
		Status:    models.StatusRunning,
		Priority:  2,
	}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    task.Prompt,
	}
	if err := execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	attachmentRepo := env.Attachments
	h := &Handler{
		projectRepo:       projectRepo,
		taskRepo:          taskRepo,
		execRepo:          execRepo,
		reviewCommentRepo: env.ReviewComments,
		taskSvc:           service.NewTaskService(taskRepo, attachmentRepo, nil),
	}

	e := echo.New()

	// First request with initial diff
	diff1 := `diff --git a/file1.go b/file1.go
new file mode 100644
--- /dev/null
+++ b/file1.go
@@ -0,0 +1 @@
+package main
`
	if err := execRepo.UpdateDiffOutput(ctx, exec.ID, diff1); err != nil {
		t.Fatalf("update diff 1: %v", err)
	}

	req1 := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
	rec1 := httptest.NewRecorder()
	c1 := e.NewContext(bootstrapRequest(req1), rec1)
	c1.SetParamNames("taskId")
	c1.SetParamValues(task.ID)
	if err := h.GetTaskChanges(c1); err != nil {
		t.Fatalf("first request: %v", err)
	}
	body1 := rec1.Body.String()

	// Second request with updated diff (new file added)
	diff2 := diff1 + `diff --git a/file2.go b/file2.go
new file mode 100644
--- /dev/null
+++ b/file2.go
@@ -0,0 +1 @@
+package util
`
	if err := execRepo.UpdateDiffOutput(ctx, exec.ID, diff2); err != nil {
		t.Fatalf("update diff 2: %v", err)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
	rec2 := httptest.NewRecorder()
	c2 := e.NewContext(bootstrapRequest(req2), rec2)
	c2.SetParamNames("taskId")
	c2.SetParamValues(task.ID)
	if err := h.GetTaskChanges(c2); err != nil {
		t.Fatalf("second request: %v", err)
	}
	body2 := rec2.Body.String()

	// Responses must differ (new file added)
	hash1 := fmt.Sprintf("%x", sha256.Sum256([]byte(body1)))
	hash2 := fmt.Sprintf("%x", sha256.Sum256([]byte(body2)))
	if hash1 == hash2 {
		t.Error("expected different HTML when diff content changes; same content would hide updates from users")
	}

	// Second response should contain the new file
	if !strings.Contains(body2, "file2.go") {
		t.Error("second response should contain file2.go")
	}
}

func TestGetTaskChanges_WorktreeFollowupReeditingCommittedFileRendersSingleDiffEntry(t *testing.T) {
	h, e, llmConfigRepo, db := setupStreamingHandlerWithStores(t)
	defer db.Close()
	ctx := targetOwnerContext(t)

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
		}
	}

	repoDir := t.TempDir()
	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "config", "user.email", "test@example.com")
	runGit(repoDir, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repoDir, "shared.txt"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", "shared.txt")
	runGit(repoDir, "commit", "-m", "initial")

	project := &models.Project{Name: "followup diff project", RepoPath: repoDir}
	if err := h.projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	agents, err := llmConfigRepo.List(ctx)
	if err != nil || len(agents) == 0 {
		t.Fatalf("expected seeded agent config, got %d err=%v", len(agents), err)
	}

	task := &models.Task{
		ProjectID:         project.ID,
		Title:             "Follow-up re-edits file",
		Prompt:            "initial edit",
		Category:          models.CategoryActive,
		Status:            models.StatusRunning,
		Priority:          2,
		WorktreeBranch:    "task/followup-reedit",
		MergeTargetBranch: "main",
		MergeStatus:       models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	wtPath := filepath.Join(repoDir, ".worktrees", "task_"+task.ID)
	runGit(repoDir, "worktree", "add", "-b", task.WorktreeBranch, wtPath, "main")
	runGit(wtPath, "config", "user.email", "test@example.com")
	runGit(wtPath, "config", "user.name", "Test User")
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, wtPath, task.WorktreeBranch); err != nil {
		t.Fatalf("update worktree info: %v", err)
	}

	if err := os.WriteFile(filepath.Join(wtPath, "shared.txt"), []byte("first run\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(wtPath, "first run edit"); err != nil {
		t.Fatalf("commit first run change: %v", err)
	}

	initialExec := &models.Execution{TaskID: task.ID, AgentConfigID: agents[0].ID, Status: models.ExecCompleted, PromptSent: task.Prompt}
	if err := h.execRepo.Create(ctx, initialExec); err != nil {
		t.Fatalf("create initial execution: %v", err)
	}
	followupExec := &models.Execution{TaskID: task.ID, AgentConfigID: agents[0].ID, Status: models.ExecRunning, PromptSent: "follow-up edit same file", IsFollowup: true}
	if err := h.execRepo.Create(ctx, followupExec); err != nil {
		t.Fatalf("create followup execution: %v", err)
	}

	if err := os.WriteFile(filepath.Join(wtPath, "shared.txt"), []byte("followup running\n"), 0644); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(bootstrapRequest(req), rec)
	c.SetParamNames("taskId")
	c.SetParamValues(task.ID)
	if err := h.GetTaskChanges(c); err != nil {
		t.Fatalf("GetTaskChanges: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
	}

	body := loadInlineTaskDiffCards(t, h, e, task.ID, rec.Body.String())
	if !strings.Contains(body, `data-file-count="1"`) {
		t.Fatalf("expected one rendered diff file in response, got:\n%s", body)
	}
	if !strings.Contains(body, "followup running") {
		t.Fatalf("expected latest in-progress follow-up content in changes response")
	}
	if strings.Contains(body, "first run") {
		t.Fatalf("expected intermediate first-run content to be collapsed from active net diff")
	}
}

func TestTaskChangesSummaryAuthoritativePreservedDiffAndScope(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
	project := tc.CreateProject().Build()
	foreign := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	path := "/tasks/" + task.ID + "/changes/summary?project_id=" + project.ID
	read := func() map[string]any {
		t.Helper()
		rec := requestWithAccept(tc, http.MethodGet, path, "application/json", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("summary status %d: %s", rec.Code, rec.Body.String())
		}
		var summary map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
			t.Fatal(err)
		}
		return summary
	}
	if got := read()["files"]; got != float64(0) {
		t.Fatalf("empty files = %v", got)
	}
	execution := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	if err := tc.execRepo.Create(ctx, execution); err != nil {
		t.Fatal(err)
	}
	diff := "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1 +1,2 @@\n-old\n+new\n+more\ndiff --git a/image.png b/image.png\nBinary files a/image.png and b/image.png differ\n"
	if err := tc.execRepo.UpdateDiffOutput(ctx, execution.ID, diff); err != nil {
		t.Fatal(err)
	}
	for _, status := range []models.TaskStatus{models.StatusRunning, models.StatusCompleted, models.StatusFailed} {
		task.Status = status
		if status == models.StatusCompleted {
			task.MergeStatus = models.MergeStatusMerged
			task.MergeTargetBranch = "develop"
			if err := tc.taskRepo.UpdateMergeTargetBranch(ctx, task.ID, task.MergeTargetBranch); err != nil {
				t.Fatal(err)
			}
			if err := tc.taskRepo.UpdateMergeStatus(ctx, task.ID, task.MergeStatus); err != nil {
				t.Fatal(err)
			}
		}
		if err := tc.taskRepo.Update(ctx, task); err != nil {
			t.Fatal(err)
		}
		got := read()
		for key, want := range map[string]any{"title": task.Title, "files": float64(2), "insertions": float64(2), "deletions": float64(1), "status": string(status), "merge_status": string(task.MergeStatus), "target_branch": task.MergeTargetBranch, "worktree_summary": "", "has_worktree": false, "worktree_branch": "", "worktree_path": "", "review_comments": float64(0)} {
			if got[key] != want {
				t.Errorf("%s: %s = %v, want %v", status, key, got[key], want)
			}
		}
	}
	if err := tc.settingsRepo.Set(ctx, uiPreferenceSelectedProjectIDKey, ""); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"", foreign.ID} {
		rec := requestWithAccept(tc, http.MethodGet, "/tasks/"+task.ID+"/changes/summary?project_id="+scope, "application/json", "")
		want := http.StatusBadRequest
		if scope != "" {
			want = http.StatusNotFound
		}
		if rec.Code != want {
			t.Fatalf("scope %q: %d %s", scope, rec.Code, rec.Body.String())
		}
	}
}
