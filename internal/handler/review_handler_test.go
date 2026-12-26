package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func setupReviewHandler(t *testing.T) (*Handler, *echo.Echo, persistence.ReviewCommentStore, persistence.ExecutionStore, *testutil.MockLLMCaller, string) {
	b := events.NewBroadcaster()
	return setupReviewHandlerForStores(t, teststores.New(t, teststores.WithBroadcaster(b)), b)
}

func setupReviewHandlerForStores(t *testing.T, stores *teststores.Env, broadcaster *events.Broadcaster) (*Handler, *echo.Echo, persistence.ReviewCommentStore, persistence.ExecutionStore, *testutil.MockLLMCaller, string) {
	t.Helper()

	env := wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: broadcaster})
	h, e := env.Handler, env.Echo
	wireStreamingIdentity(h, stores.Stores)
	projectSvc, llmConfigRepo, taskRepo, execRepo, mockLLM := env.ProjectSvc, env.LLMConfigRepo, env.TaskRepo, env.ExecRepo, env.LLM
	env.WorkerSvc.SetProjectRepo(env.ProjectRepo)
	env.WorkerSvc.SetTaskRepo(taskRepo)
	env.WorkerSvc.SetLLMConfigRepo(llmConfigRepo)
	reviewCommentRepo := stores.ReviewComments
	h.SetReviewCommentRepo(reviewCommentRepo)
	threadInputRepo := stores.ThreadInputs
	h.SetThreadInputRepo(threadInputRepo)
	env.LLMSvc.SetThreadInputRepo(threadInputRepo)

	// Create a project and task
	project := &models.Project{Name: "Review Test"}
	if err := projectSvc.Create(testOrgContext(t), project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	agent := &models.LLMConfig{
		Name:       "Review Test Agent",
		Provider:   models.ProviderTest,
		Model:      "test-model",
		APIKey:     "test-key",
		IsDefault:  true,
		MaxWorkers: 0,
	}
	if err := llmConfigRepo.Create(testOrgContext(t), agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	task := &models.Task{
		ProjectID: project.ID,
		Title:     "Review Test Task",
		Category:  models.CategoryCompleted,
		Status:    models.StatusCompleted,
		Prompt:    "test prompt",
		AgentID:   &agent.ID,
	}
	if err := taskRepo.Create(testOrgContext(t), task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	return h, e, reviewCommentRepo, execRepo, mockLLM, task.ID
}

func TestListReviewComments_Empty(t *testing.T) {
	_, e, _, _, _, taskID := setupReviewHandler(t)

	req := httptest.NewRequest(http.MethodGet, "/tasks/"+taskID+"/reviews", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "review-comments-list") {
		t.Error("expected review comments list container")
	}
	if !strings.Contains(body, `data-comment-count="0"`) {
		t.Error("expected 0 comments")
	}
}

func TestAddReviewComment(t *testing.T) {
	_, e, _, _, _, taskID := setupReviewHandler(t)

	form := url.Values{}
	form.Set("file_path", "main.go")
	form.Set("line_number", "42")
	form.Set("line_type", "new")
	form.Set("comment_text", "Needs error handling")

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/reviews", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	if !strings.Contains(body, "Needs error handling") {
		t.Error("expected comment text in response")
	}
	if !strings.Contains(body, "main.go:42") {
		t.Error("expected file:line reference in response")
	}
}

func TestAddReviewComment_MissingFields(t *testing.T) {
	_, e, _, _, _, taskID := setupReviewHandler(t)

	// Missing comment_text
	form := url.Values{}
	form.Set("file_path", "main.go")
	form.Set("line_number", "42")

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/reviews", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", rec.Code)
	}
}

func TestUpdateReviewComment(t *testing.T) {
	h, e, reviewRepo, _, _, taskID := setupReviewHandler(t)
	ctx := targetOwnerContext(t)
	task, lookupErr := h.taskRepo.GetByID(ctx, taskID)
	require.NoError(t, lookupErr)

	comment := &models.ReviewComment{
		TaskID:      taskID,
		FilePath:    "main.go",
		LineNumber:  10,
		LineType:    "new",
		CommentText: "Original comment",
		ReviewedBy:  "user",
	}
	if err := reviewRepo.Create(ctx, comment); err != nil {
		t.Fatalf("create comment: %v", err)
	}

	form := url.Values{}
	form.Set("comment_text", "Edited comment text")
	req := httptest.NewRequest(http.MethodPatch, "/reviews/"+comment.ID+"?project_id="+task.ProjectID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	comments, err := reviewRepo.ListByTask(ctx, taskID)
	if err != nil {
		t.Fatalf("ListByTask: %v", err)
	}
	if len(comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(comments))
	}
	if comments[0].CommentText != "Edited comment text" {
		t.Fatalf("expected updated text, got %q", comments[0].CommentText)
	}
}

func TestDeleteReviewComment(t *testing.T) {
	h, e, reviewRepo, _, _, taskID := setupReviewHandler(t)
	ctx := targetOwnerContext(t)
	task, lookupErr := h.taskRepo.GetByID(ctx, taskID)
	require.NoError(t, lookupErr)

	// Create a comment first
	comment := &models.ReviewComment{
		TaskID:      taskID,
		FilePath:    "main.go",
		LineNumber:  10,
		LineType:    "new",
		CommentText: "To be deleted",
		ReviewedBy:  "user",
	}
	if err := reviewRepo.Create(ctx, comment); err != nil {
		t.Fatalf("create comment: %v", err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/reviews/"+comment.ID+"?project_id="+task.ProjectID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}

	// Verify comment is gone
	storedComments, err := reviewRepo.ListByTask(ctx, taskID)
	require.NoError(t, err)
	count := len(storedComments)
	if count != 0 {
		t.Errorf("expected 0 comments after delete, got %d", count)
	}
}

func TestUpdateReviewComment_MissingText(t *testing.T) {
	_, e, reviewRepo, _, _, taskID := setupReviewHandler(t)
	ctx := targetOwnerContext(t)

	comment := &models.ReviewComment{
		TaskID:      taskID,
		FilePath:    "main.go",
		LineNumber:  10,
		LineType:    "new",
		CommentText: "Original",
		ReviewedBy:  "user",
	}
	if err := reviewRepo.Create(ctx, comment); err != nil {
		t.Fatalf("create comment: %v", err)
	}

	form := url.Values{}
	form.Set("comment_text", "   ")
	req := httptest.NewRequest(http.MethodPatch, "/reviews/"+comment.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestAddReviewComment_InvalidLineNumber(t *testing.T) {
	_, e, _, _, _, taskID := setupReviewHandler(t)

	form := url.Values{}
	form.Set("file_path", "main.go")
	form.Set("line_number", "not_a_number")
	form.Set("comment_text", "test")

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/reviews", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", rec.Code)
	}
}

func TestSubmitReview_NoComments(t *testing.T) {
	_, e, _, _, _, taskID := setupReviewHandler(t)

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/reviews/submit", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 when no comments, got %d", rec.Code)
	}
}

func TestSubmitReview_UsesBoundedChronologicalHistory(t *testing.T) {
	broadcaster := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithIOCounting(), teststores.WithBroadcaster(broadcaster))
	counter := stores.IO
	h, e, reviewRepo, execRepo, mockLLM, taskID := setupReviewHandlerForStores(t, stores, broadcaster)
	ctx := targetOwnerContext(t)

	task, err := h.taskRepo.GetByID(ctx, taskID)
	require.NoError(t, err)
	require.NotNil(t, task.AgentID)
	for i := 1; i <= 25; i++ {
		exec := &models.Execution{
			ID:               fmt.Sprintf("review-history-%02d", i),
			TaskID:           taskID,
			AgentConfigID:    *task.AgentID,
			Status:           models.ExecCompleted,
			PromptSent:       fmt.Sprintf("prior-%02d", i),
			StartsNewContext: i == 16,
		}
		require.NoError(t, execRepo.Create(ctx, exec))
		require.NoError(t, execRepo.Complete(ctx, exec.ID, models.ExecCompleted, fmt.Sprintf("output-%02d", i), strings.Repeat("history-error-", 64), 0, 0))
		at := time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC)
		require.NoError(t, stores.Fixtures.SetExecutionStartedAt(ctx, exec.ID, at))
		require.NoError(t, stores.Fixtures.SetExecutionCompletedAt(ctx, exec.ID, at))
	}
	require.NoError(t, reviewRepo.Create(ctx, &models.ReviewComment{
		TaskID: taskID, FilePath: "main.go", LineNumber: 42, LineType: "new", CommentText: "address the review",
	}))

	counter.Reset()
	counter.SetEnabled(true)
	req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/reviews/submit", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	counter.SetEnabled(false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Equal(t, 1, counter.Snapshot().ExecutionHistoryReads, "expected one physical review history read")

	require.Eventually(t, func() bool { return mockLLM.CallCount() > 0 }, time.Second, 10*time.Millisecond)
	history := mockLLM.LastAgentRequest().ChatHistory
	require.Len(t, history, 10, "history should start at the recent context boundary")
	for i, execution := range history {
		want := fmt.Sprintf("review-history-%02d", i+16)
		require.Equal(t, want, execution.ID)
		require.Equal(t, models.ExecCompleted, execution.Status)
	}

	comments, err := reviewRepo.ListByTask(ctx, taskID)
	require.NoError(t, err)
	require.Empty(t, comments, "direct admission should clear submitted review comments")
	allHistory, err := execRepo.ListByTaskChronological(ctx, taskID)
	require.NoError(t, err)
	var oldest *models.Execution
	for i := range allHistory {
		if allHistory[i].ID == "review-history-01" {
			oldest = &allHistory[i]
			break
		}
	}
	require.NotNil(t, oldest, "full execution history must retain rows outside the follow-up window")
	require.Equal(t, "output-01", oldest.Output)
}

func TestAddMultipleComments_SameFile(t *testing.T) {
	_, e, reviewRepo, _, _, taskID := setupReviewHandler(t)
	ctx := targetOwnerContext(t)

	// Add two comments to different lines
	for _, lineNum := range []string{"10", "20"} {
		form := url.Values{}
		form.Set("file_path", "main.go")
		form.Set("line_number", lineNum)
		form.Set("line_type", "new")
		form.Set("comment_text", "Comment on line "+lineNum)

		req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/reviews", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Errorf("expected 200 for line %s, got %d", lineNum, rec.Code)
		}
	}

	// Verify both comments exist
	storedComments, err := reviewRepo.ListByTask(ctx, taskID)
	require.NoError(t, err)
	count := len(storedComments)
	if count != 2 {
		t.Errorf("expected 2 comments, got %d", count)
	}
}

func TestSubmitReview_WorktreeFailurePreservesExistingQueuedFIFO(t *testing.T) {
	h, e, reviewRepo, execRepo, _, taskID := setupReviewHandler(t)
	ctx := targetOwnerContext(t)

	repoDir := t.TempDir()
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	project, err := h.projectRepo.GetByID(ctx, task.ProjectID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	project.RepoPath = repoDir
	if err := h.projectRepo.Update(ctx, project); err != nil {
		t.Fatalf("update project repo path: %v", err)
	}
	h.worktreeSvc = service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo)

	if err := reviewRepo.Create(ctx, &models.ReviewComment{
		TaskID: taskID, FilePath: "main.go", LineNumber: 10, LineType: "new", CommentText: "Fix this",
	}); err != nil {
		t.Fatalf("create review comment: %v", err)
	}
	queued := &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: taskID,
		AgentConfigID: *task.AgentID, InputMode: models.ThreadInputModeQueued,
		InputStatus: models.ThreadInputPending, Content: "queued after review", Source: models.TaskOriginWeb,
	}
	if err := h.threadInputRepo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("create queued input: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/reviews/submit", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("submit review: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	require.Eventually(t, func() bool {
		execs, listErr := execRepo.ListByTaskChronological(ctx, taskID)
		return listErr == nil && len(execs) == 2 && execs[0].PromptSent == queued.Content && strings.Contains(execs[1].PromptSent, "Fix this")
	}, time.Second, 10*time.Millisecond, "expected existing queued input to run before the newer review follow-up")
}

func TestSubmitReview_RejectsForeignProjectTaskBeforeSideEffects(t *testing.T) {
	h, e, reviewRepo, execRepo, mockLLM, foreignTaskID := setupReviewHandler(t)
	ctx := targetOwnerContext(t)

	foreignTask, err := h.taskRepo.GetByID(ctx, foreignTaskID)
	require.NoError(t, err)
	require.NotNil(t, foreignTask)

	otherProject := &models.Project{Name: "Other Review Project"}
	require.NoError(t, h.projectSvc.Create(ctx, otherProject))

	goal, err := h.taskGoalSvc.SetGoal(ctx, foreignTaskID, "foreign task goal", service.GoalOptions{})
	require.NoError(t, err)
	require.NoError(t, h.taskGoalSvc.PauseActiveGoalStoppedByUser(ctx, foreignTaskID))

	require.NoError(t, reviewRepo.Create(ctx, &models.ReviewComment{
		TaskID:      foreignTaskID,
		FilePath:    "foreign.go",
		LineNumber:  42,
		LineType:    "new",
		CommentText: "Do not submit across projects",
		ReviewedBy:  "user",
	}))

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+foreignTaskID+"/reviews/submit?project_id="+url.QueryEscape(otherProject.ID), nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)

	storedComments, err := reviewRepo.ListByTask(ctx, foreignTaskID)
	commentCount := len(storedComments)
	require.NoError(t, err)
	require.Equal(t, 1, commentCount, "foreign task comments must not be cleared")

	execs, err := execRepo.ListByTaskChronological(ctx, foreignTaskID)
	require.NoError(t, err)
	require.Empty(t, execs, "foreign task execution must not be created")

	pendingInputs, err := h.threadInputRepo.ListPendingForTask(ctx, foreignTaskID)
	require.NoError(t, err)
	require.Empty(t, pendingInputs, "foreign task thread inputs must not be queued")

	unchangedGoal, err := h.taskGoalSvc.GetGoal(ctx, foreignTaskID)
	require.NoError(t, err)
	require.NotNil(t, unchangedGoal)
	require.Equal(t, goal.GoalID, unchangedGoal.GoalID)
	require.Equal(t, models.TaskGoalStatusPaused, unchangedGoal.Status)
	require.Equal(t, "stopped by user", unchangedGoal.Reason)
	require.Equal(t, 0, mockLLM.CallCount(), "foreign task must not start background LLM work")
	require.NotEqual(t, otherProject.ID, foreignTask.ProjectID)
}

func TestSubmitReview_CreatesFollowupExecutionAndClearsComments(t *testing.T) {
	h, e, reviewRepo, execRepo, mockLLM, taskID := setupReviewHandler(t)
	ctx := targetOwnerContext(t)
	reviewGoal := "Review follow-ups must preserve the persisted task goal context"
	goal, err := h.taskGoalSvc.SetGoal(ctx, taskID, reviewGoal, service.GoalOptions{})
	if err != nil {
		t.Fatalf("set goal: %v", err)
	}
	if err := h.taskGoalSvc.PauseActiveGoalStoppedByUser(ctx, taskID); err != nil {
		t.Fatalf("pause goal after user stop: %v", err)
	}

	for _, input := range []struct {
		line string
		text string
	}{
		{line: "10", text: "Fix nil handling"},
		{line: "20", text: "Add test coverage"},
	} {
		form := url.Values{}
		form.Set("file_path", "main.go")
		form.Set("line_number", input.line)
		form.Set("line_type", "new")
		form.Set("comment_text", input.text)

		req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/reviews", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("add review comment line %s: expected 200, got %d", input.line, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/reviews/submit", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("HX-Redirect"); got != "/tasks/"+taskID+"?tab=chat" {
		t.Fatalf("expected HX-Redirect to chat tab, got %q", got)
	}

	storedComments, err := reviewRepo.ListByTask(ctx, taskID)
	count := len(storedComments)
	if err != nil {
		t.Fatalf("CountByTask: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected comments to be cleared after submit, got %d", count)
	}

	execs, err := execRepo.ListByTaskChronological(ctx, taskID)
	if err != nil {
		t.Fatalf("ListByTaskChronological: %v", err)
	}
	if len(execs) != 1 {
		t.Fatalf("expected 1 follow-up execution, got %d", len(execs))
	}
	if !execs[0].IsFollowup {
		t.Fatal("expected review submission execution to be marked as follow-up")
	}
	if !strings.Contains(execs[0].PromptSent, "Fix nil handling") || !strings.Contains(execs[0].PromptSent, "Add test coverage") {
		t.Fatalf("expected submitted review prompt to include all comments, got %q", execs[0].PromptSent)
	}

	// Wait briefly for the background goroutine to acquire worker slots and call the LLM.
	// With IsTaskFollowup=true, the goroutine acquires project+model slots before calling.
	for i := 0; i < 50; i++ {
		if mockLLM.CallCount() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if mockLLM.CallCount() == 0 {
		t.Fatal("expected review submission to trigger background LLM processing")
	}
	lastCall := mockLLM.LastCall()
	if !strings.Contains(lastCall.Prompt, "Fix nil handling") || !strings.Contains(lastCall.Prompt, "Add test coverage") {
		t.Fatalf("expected LLM prompt to include all comments, got %q", lastCall.Prompt)
	}
	resumed, err := h.taskGoalSvc.GetGoal(ctx, taskID)
	if err != nil {
		t.Fatalf("get resumed goal: %v", err)
	}
	if resumed == nil || resumed.GoalID != goal.GoalID || resumed.Status != models.TaskGoalStatusActive || resumed.Reason != "resumed by web" {
		t.Fatalf("expected review submission to resume user-stopped goal, got %+v", resumed)
	}
	chatCtx := mockLLM.LastAgentRequest().ChatSystemContext
	if !strings.Contains(chatCtx, "Task goal (active):") || !strings.Contains(chatCtx, reviewGoal) {
		t.Fatalf("expected review follow-up system context to include persisted task goal context, got %q", chatCtx)
	}
	if !strings.Contains(chatCtx, "Goal completion and blocker evaluation are handled by the protected Goal Agent") {
		t.Fatalf("expected ungranted review follow-up system context to include Goal Agent status-tool guidance, got %q", chatCtx)
	}
}

// interleavingReviewStore runs onSnapshot once, right after SubmitReview reads its
// comment snapshot, to simulate another save/edit landing during submission.
type interleavingReviewStore struct {
	persistence.ReviewCommentStore
	onSnapshot func()
	ran        bool
}

func (s *interleavingReviewStore) ListByTask(ctx context.Context, taskID string) ([]models.ReviewComment, error) {
	comments, err := s.ReviewCommentStore.ListByTask(ctx, taskID)
	if !s.ran {
		s.ran = true
		s.onSnapshot()
	}
	return comments, err
}

func TestSubmitReview_ConcurrentSaveAndEditSurviveSubmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queued bool
	}{
		{name: "direct execution", queued: false},
		{name: "queued admission", queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e, reviewRepo, execRepo, _, taskID := setupReviewHandler(t)
			ctx := targetOwnerContext(t)

			if tc.queued {
				task, err := h.taskRepo.GetByID(ctx, taskID)
				require.NoError(t, err)
				task.Category = models.CategoryActive
				task.Status = models.StatusRunning
				require.NoError(t, h.taskRepo.Update(ctx, task))
				require.NoError(t, execRepo.Create(ctx, &models.Execution{
					TaskID: taskID, AgentConfigID: *task.AgentID, Status: models.ExecRunning, PromptSent: "active",
				}))
			}

			a := &models.ReviewComment{TaskID: taskID, FilePath: "main.go", LineNumber: 10, LineType: "new", CommentText: "comment A", ReviewedBy: "user"}
			require.NoError(t, reviewRepo.Create(ctx, a))

			store := &interleavingReviewStore{ReviewCommentStore: reviewRepo}
			store.onSnapshot = func() {
				b := &models.ReviewComment{TaskID: taskID, FilePath: "b.go", LineNumber: 20, LineType: "new", CommentText: "comment B", ReviewedBy: "user"}
				if err := reviewRepo.Create(ctx, b); err != nil {
					t.Errorf("create concurrent comment B: %v", err)
				}
				if err := reviewRepo.UpdateText(ctx, a.ID, "comment A edited"); err != nil {
					t.Errorf("edit comment A: %v", err)
				}
			}
			h.SetReviewCommentRepo(store)

			req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/reviews/submit", nil)
			req.Header.Set("HX-Request", "true")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.True(t, store.ran, "expected SubmitReview to read its comment snapshot")

			var submitted string
			if tc.queued {
				pending, err := h.threadInputRepo.ListPendingForTask(ctx, taskID)
				require.NoError(t, err)
				require.Len(t, pending, 1, "expected the review follow-up to be queued")
				submitted = pending[0].Content
			} else {
				execs, err := execRepo.ListByTaskChronological(ctx, taskID)
				require.NoError(t, err)
				require.Len(t, execs, 1, "expected one review follow-up execution")
				submitted = execs[0].PromptSent
			}
			require.Contains(t, submitted, "line 10**: comment A\n", "submitted message must keep the snapshot text of A")
			require.NotContains(t, submitted, "comment A edited", "submitted message must not include the concurrent edit")
			require.NotContains(t, submitted, "comment B", "submitted message must not include the concurrent comment")

			remaining, err := reviewRepo.ListByTask(ctx, taskID)
			require.NoError(t, err)
			texts := map[string]bool{}
			for _, c := range remaining {
				texts[c.CommentText] = true
			}
			require.Len(t, remaining, 2, "expected edited A and new B to remain as drafts, got %+v", remaining)
			require.True(t, texts["comment A edited"], "edited A must remain a draft")
			require.True(t, texts["comment B"], "concurrent B must remain a draft")
		})
	}
}

func TestReviewCommentsWithAllProjectsSelected(t *testing.T) {
	h, app, repo, _, _, taskID := setupReviewHandler(t)
	ctx := targetOwnerContext(t)
	task, err := h.taskSvc.GetByID(ctx, taskID)
	require.NoError(t, err)
	require.NoError(t, h.settingsRepo.Set(ctx, uiPreferenceSelectedProjectIDKey, models.AllProjectsID))
	for _, scope := range []string{task.ProjectID, models.AllProjectsID} {
		endpoint := "/tasks/" + taskID + "/reviews?project_id=" + scope
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader("file_path=file.go&line_number=1&line_type=new&comment_text=Scoped+comment"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		rec = httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, endpoint, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "Scoped comment")
	}
	comments, err := repo.ListByTask(ctx, taskID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	other := createProject(t, h, "Other review project")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/"+taskID+"/reviews?project_id="+other.ID, nil))
	require.Equal(t, http.StatusNotFound, rec.Code)
}
