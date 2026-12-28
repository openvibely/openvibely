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
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func worktreeFormRequest(method, path string, form url.Values) *http.Request {
	var body string
	if form != nil {
		body = form.Encode()
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return req
}

func taskCardActionDisabled(body, mergeType string) bool {
	marker := `data-merge-type="` + mergeType + `"`
	markerIndex := strings.Index(body, marker)
	if markerIndex < 0 {
		return false
	}
	buttonIndex := strings.LastIndex(body[:markerIndex], "<button")
	return buttonIndex >= 0 && strings.Contains(body[buttonIndex:markerIndex], " disabled")
}

func worktreeExecute(e *echo.Echo, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestHandler_TaskBoardRelationshipSnapshotSupportsShallowRepositories(t *testing.T) {
	ctx := targetOwnerContext(t)
	originDir := createHandlerTestGitRepo(t)
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(originDir, "README.md"), []byte(fmt.Sprintf("base %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, originDir, "add", "README.md")
		runGit(t, originDir, "commit", "-m", fmt.Sprintf("base %d", i))
	}

	repoDir := filepath.Join(t.TempDir(), "shallow")
	runGit(t, t.TempDir(), "clone", "--depth", "2", "--branch", "main", "file://"+originDir, repoDir)
	runGit(t, repoDir, "config", "user.email", "test@example.com")
	runGit(t, repoDir, "config", "user.name", "Test User")
	worktreePath := filepath.Join(repoDir, ".worktrees", "shallow-task")
	runGit(t, repoDir, "worktree", "add", "-b", "task/shallow", worktreePath, "main")
	if err := os.WriteFile(filepath.Join(worktreePath, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, worktreePath, "add", "feature.txt")
	runGit(t, worktreePath, "commit", "-m", "shallow feature")

	h, e, _, db := setupTestHandlerWithStores(t)
	h.taskPullRequestRepo = db.TaskPullRequests
	project := &models.Project{Name: "Shallow Relationship", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{
		ProjectID: project.ID, Title: "Shallow task", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, WorktreePath: worktreePath, WorktreeBranch: "task/shallow",
		MergeTargetBranch: "main", MergeStatus: models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/tasks?project_id="+project.ID, nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("HX-Target", "kanban-board")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tasks refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `data-task-card-merge-options`) || strings.Contains(rec.Body.String(), `data-merge-type="merge"`) {
		t.Fatalf("task board did not defer shallow repository merge inspection: %s", rec.Body.String())
	}
	optionsReq := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/card/merge-options?project_id="+project.ID, nil)
	optionsRec := httptest.NewRecorder()
	e.ServeHTTP(optionsRec, optionsReq)
	if optionsRec.Code != http.StatusOK {
		t.Fatalf("merge options status=%d body=%s", optionsRec.Code, optionsRec.Body.String())
	}
	if taskCardActionDisabled(optionsRec.Body.String(), "merge") || taskCardActionDisabled(optionsRec.Body.String(), "ff") {
		t.Fatalf("shallow repository disabled canonically eligible Local actions: %s", optionsRec.Body.String())
	}
	if !taskCardActionDisabled(optionsRec.Body.String(), "rebase") {
		t.Fatalf("shallow repository exposed Rebase without two-sided divergence: %s", optionsRec.Body.String())
	}
}

func TestHandler_TaskBoardDefersTerminalCardGitState(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.taskPullRequestRepo = db.TaskPullRequests
	ctx := targetOwnerContext(t)
	repoDir := createHandlerTestGitRepo(t)
	project := &models.Project{Name: "Terminal Git Budget", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}

	const taskCount = 24
	targets := []string{"target-one", "target-two", "target-three"}
	tasks := make([]*models.Task, 0, taskCount)
	for _, target := range targets {
		runGit(t, repoDir, "branch", target, "main")
	}
	for i := 0; i < taskCount; i++ {
		branch := fmt.Sprintf("task/terminal-%02d", i)
		target := targets[i%len(targets)]
		worktreePath := filepath.Join(repoDir, ".worktrees", fmt.Sprintf("terminal-%02d", i))
		runGit(t, repoDir, "worktree", "add", "-b", branch, worktreePath, target)
		if err := os.WriteFile(filepath.Join(worktreePath, fmt.Sprintf("terminal-%02d.txt", i)), []byte("task\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, worktreePath, "add", ".")
		runGit(t, worktreePath, "commit", "-m", fmt.Sprintf("terminal %02d", i))
		if i == taskCount-1 {
			if err := os.WriteFile(filepath.Join(worktreePath, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		task := &models.Task{
			ProjectID: project.ID, Title: fmt.Sprintf("Terminal %02d", i), Prompt: "test", Category: models.CategoryCompleted,
			Status: models.StatusCompleted, WorktreePath: worktreePath, WorktreeBranch: branch, MergeTargetBranch: target, MergeStatus: models.MergeStatusPending,
		}
		if err := h.taskRepo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
		tasks = append(tasks, task)
	}
	runGit(t, repoDir, "checkout", "target-two")
	if err := os.WriteFile(filepath.Join(repoDir, "target-two.txt"), []byte("target advance\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "advance target two")
	runGit(t, repoDir, "checkout", "main")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	wrapperDir := t.TempDir()
	logPath := filepath.Join(wrapperDir, "git.log")
	wrapperPath := filepath.Join(wrapperDir, "git")
	wrapper := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$OPENVIBELY_GIT_LOG\"\nexec \"$OPENVIBELY_REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(wrapperPath, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENVIBELY_GIT_LOG", logPath)
	t.Setenv("OPENVIBELY_REAL_GIT", realGit)
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	req := httptest.NewRequest(http.MethodGet, "/tasks?project_id="+project.ID, nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("HX-Target", "kanban-board")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tasks refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for i := 0; i < taskCount; i++ {
		if !strings.Contains(body, fmt.Sprintf("Terminal %02d", i)) {
			t.Fatalf("terminal card %d missing from board refresh", i)
		}
	}
	if got := strings.Count(body, `data-task-card-merge-options data-task-card-merge-options-url=`); got != taskCount {
		t.Fatalf("lazy merge option loaders=%d, want %d", got, taskCount)
	}
	if strings.Contains(body, `data-merge-type="merge"`) {
		t.Fatal("task board eagerly rendered terminal merge actions")
	}
	logData, err := os.ReadFile(logPath)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(strings.TrimSpace(string(logData))) != 0 {
		t.Fatalf("task board executed Git while rendering lazy merge options:\n%s", logData)
	}
}

func TestHandler_TaskBoardRecoversPendingAndBlockedBranchesForCreatePR(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.taskPullRequestRepo = db.TaskPullRequests
	prNumber := 90
	h.SetGitHubService(&fakeGitHubService{
		resolveRepoFn: func(_ context.Context, _, _ string) (*service.GitHubRepoRef, error) {
			return &service.GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely", CloneURL: "https://github.com/openvibely/openvibely.git", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
		},
		publishBranchFn: func(_ context.Context, _ *service.GitHubRepoRef, _ service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			return &service.GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		findPRFn: func(context.Context, *service.GitHubRepoRef, string) (*service.GitHubPullRequest, error) {
			return nil, nil
		},
		createPRFn: func(_ context.Context, _ *service.GitHubRepoRef, req service.GitHubCreatePullRequestRequest) (*service.GitHubPullRequest, error) {
			prNumber++
			return &service.GitHubPullRequest{Number: prNumber, URL: fmt.Sprintf("https://github.com/openvibely/openvibely/pull/%d", prNumber), State: "open", HeadRef: req.Head, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
	})
	ctx := targetOwnerContext(t)
	repoDir := createHandlerTestGitRepo(t)
	project := &models.Project{Name: "PR Recovery", RepoPath: repoDir, RepoURL: "https://github.com/openvibely/openvibely", IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}

	var tasks []*models.Task
	for _, status := range []models.TaskStatus{models.StatusPending, models.StatusBlocked} {
		task := &models.Task{
			ProjectID: project.ID, Title: "Recover " + string(status), Prompt: "test", Category: models.CategoryBacklog,
			Status: status, MergeTargetBranch: "main", MergeStatus: models.MergeStatusPending,
		}
		if err := h.taskRepo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
		branch := expectedTaskBranchName(task)
		worktreePath := filepath.Join(repoDir, ".worktrees", "task_"+task.ID)
		runGit(t, repoDir, "worktree", "add", "-b", branch, worktreePath, "main")
		tasks = append(tasks, task)
	}

	req := httptest.NewRequest(http.MethodGet, "/tasks?project_id="+project.ID, nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("HX-Target", "kanban-board")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tasks refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, task := range tasks {
		updated, err := h.taskRepo.GetByID(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if updated.WorktreePath != "" || updated.WorktreeBranch != "" {
			t.Fatalf("%s card persisted request-local recovery metadata: %#v", task.Status, updated)
		}
		if !strings.Contains(rec.Body.String(), `data-task-card-merge-options-url="/tasks/`+task.ID+`/card/merge-options`) {
			t.Fatalf("%s card missing lazy merge options loader", task.Status)
		}
		optionsReq := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/card/merge-options?project_id="+project.ID, nil)
		optionsRec := httptest.NewRecorder()
		e.ServeHTTP(optionsRec, optionsReq)
		if optionsRec.Code != http.StatusOK {
			t.Fatalf("%s merge options status=%d body=%s", task.Status, optionsRec.Code, optionsRec.Body.String())
		}
		button := findButtonWithAttributes(optionsRec.Body.String(),
			`data-task-card-pr-action`,
			`data-task-id="`+task.ID+`"`,
			`data-project-id="`+project.ID+`"`,
			`data-target-branch="main"`,
			`data-merge-type="pr"`,
		)
		if button == "" {
			t.Fatalf("%s card missing Create PR action", task.Status)
		}
		if strings.Contains(button, " disabled") {
			t.Fatalf("%s card disabled Create PR after conventional worktree recovery", task.Status)
		}

		form := url.Values{"merge_source": {"task_card"}, "project_id": {project.ID}}
		post := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", strings.NewReader(form.Encode()))
		post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		post.Header.Set("HX-Request", "true")
		postRec := httptest.NewRecorder()
		e.ServeHTTP(postRec, post)
		if postRec.Code != http.StatusOK || !strings.Contains(postRec.Body.String(), `id="kanban-board"`) {
			t.Fatalf("%s recovered Create PR status=%d body=%s trigger=%s", task.Status, postRec.Code, postRec.Body.String(), postRec.Header().Get("HX-Trigger"))
		}
		record, err := h.taskPullRequestRepo.GetByTaskID(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if record == nil || record.PRState != "open" {
			t.Fatalf("%s recovered Create PR did not persist open PR: %#v", task.Status, record)
		}
	}
}

func findButtonWithAttributes(body string, attributes ...string) string {
	for remaining := body; ; {
		start := strings.Index(remaining, "<button")
		if start == -1 {
			return ""
		}
		remaining = remaining[start:]
		end := strings.Index(remaining, "</button>")
		if end == -1 {
			return ""
		}
		button := remaining[:end]
		matches := true
		for _, attribute := range attributes {
			if !strings.Contains(button, attribute) {
				matches = false
				break
			}
		}
		if matches {
			return button
		}
		remaining = remaining[end+len("</button>"):]
	}
}

func TestHandler_TaskCardMenuUsesRepositoryDefaultMergeTarget(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.taskPullRequestRepo = db.TaskPullRequests
	h.SetGitHubService(&fakeGitHubService{})
	ctx := targetOwnerContext(t)
	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "develop")
	runGit(t, repoDir, "config", "user.email", "test@example.com")
	runGit(t, repoDir, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "base")
	runGit(t, repoDir, "checkout", "-b", "task/default-target")
	if err := os.WriteFile(filepath.Join(repoDir, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "feature.txt")
	runGit(t, repoDir, "commit", "-m", "feature")
	runGit(t, repoDir, "checkout", "develop")
	runGit(t, repoDir, "update-ref", "refs/remotes/origin/develop", "refs/heads/develop")
	runGit(t, repoDir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/develop")

	project := &models.Project{Name: "Default Target", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{
		ProjectID: project.ID, Title: "Implicit target", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, WorktreeBranch: "task/default-target", MergeStatus: models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/tasks?project_id="+project.ID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tasks status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `data-task-card-merge-options`) {
		t.Fatalf("implicit merge target card missing lazy merge options: %s", rec.Body.String())
	}
	optionsReq := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/card/merge-options?project_id="+project.ID, nil)
	optionsRec := httptest.NewRecorder()
	e.ServeHTTP(optionsRec, optionsReq)
	if optionsRec.Code != http.StatusOK {
		t.Fatalf("merge options status=%d body=%s", optionsRec.Code, optionsRec.Body.String())
	}
	if !strings.Contains(optionsRec.Body.String(), "Rebase onto develop") || strings.Contains(optionsRec.Body.String(), "Rebase onto main") {
		t.Fatalf("implicit merge target should render repository default branch, body=%s", optionsRec.Body.String())
	}
}

func TestHandler_TaskCardMergeOptionsUseCanonicalMergeEligibility(t *testing.T) {
	tests := []struct {
		name       string
		status     models.TaskStatus
		branch     string
		target     string
		wantReason string
		wantPR     bool
	}{
		{name: "pending task", status: models.StatusPending, branch: "task/existing", target: "main", wantReason: "pending", wantPR: true},
		{name: "blocked task", status: models.StatusBlocked, branch: "task/existing", target: "main", wantReason: "blocked", wantPR: true},
		{name: "missing task branch", status: models.StatusCompleted, branch: "task/missing", target: "main", wantReason: "task branch does not exist", wantPR: true},
		{name: "missing target branch", status: models.StatusCompleted, branch: "task/existing", target: "missing-target", wantReason: "target branch does not exist", wantPR: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, e, _, db := setupTestHandlerWithStores(t)
			h.taskPullRequestRepo = db.TaskPullRequests
			h.SetGitHubService(&fakeGitHubService{})
			ctx := targetOwnerContext(t)
			repoDir := createHandlerTestGitRepo(t)
			target := service.GetCurrentBranch(repoDir)
			runGit(t, repoDir, "checkout", "-b", "task/existing")
			if err := os.WriteFile(filepath.Join(repoDir, "card-eligibility.txt"), []byte("task branch\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, repoDir, "add", "card-eligibility.txt")
			runGit(t, repoDir, "commit", "-m", "add task branch change")
			runGit(t, repoDir, "checkout", target)
			project := &models.Project{Name: tt.name, RepoPath: repoDir, IsDefault: true}
			if err := h.projectSvc.Create(ctx, project); err != nil {
				t.Fatal(err)
			}
			mergeTarget := tt.target
			if mergeTarget == "main" {
				mergeTarget = target
			}
			task := &models.Task{
				ProjectID: project.ID, Title: "Card eligibility", Prompt: "test", Category: models.CategoryCompleted,
				Status: tt.status, WorktreeBranch: tt.branch, MergeTargetBranch: mergeTarget, MergeStatus: models.MergeStatusPending,
			}
			if err := h.taskRepo.Create(ctx, task); err != nil {
				t.Fatal(err)
			}

			rec := worktreeExecute(e, httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/card/merge-options?project_id="+project.ID, nil))
			body := rec.Body.String()
			if rec.Code != http.StatusOK {
				t.Fatalf("options status=%d body=%s", rec.Code, body)
			}
			if !taskCardActionDisabled(body, "merge") || strings.Contains(body, "Merge unavailable") {
				t.Fatalf("ineligible card state did not retain a disabled local action without unavailable copy: %s", body)
			}
			if got := !taskCardActionDisabled(body, "pr"); got != tt.wantPR {
				t.Fatalf("PR eligibility changed: got enabled=%v want=%v body=%s", got, tt.wantPR, body)
			}
		})
	}
}

func TestHandler_TaskCardCreatePROptionUsesAuthoritativeEligibility(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.taskPullRequestRepo = db.TaskPullRequests
	ctx := targetOwnerContext(t)
	repoDir := t.TempDir()
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	project := &models.Project{Name: "PR eligibility", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "No branch", Prompt: "test", Category: models.CategoryBacklog, Status: models.StatusPending}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}

	requestOptions := func() string {
		t.Helper()
		rec := worktreeExecute(e, httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/card/merge-options?project_id="+project.ID, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("options status=%d body=%s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if body := requestOptions(); !taskCardActionDisabled(body, "pr") || strings.Contains(body, "Create PR unavailable") {
		t.Fatalf("task without branch should pre-render a disabled Create PR option: %s", body)
	}

	task.WorktreeBranch = "task/pr-eligibility"
	task.Status = models.StatusRunning
	if err := h.taskRepo.Update(ctx, task); err != nil {
		t.Fatal(err)
	}
	if body := requestOptions(); !taskCardActionDisabled(body, "pr") || strings.Contains(body, "Create PR unavailable") {
		t.Fatalf("running task should pre-render a disabled Create PR option: %s", body)
	}
}

func TestHandler_UpdateTask_UnchecksAutoMerge(t *testing.T) {
	// Bug: unchecking auto_merge in the edit form didn't update the task
	// because unchecked checkboxes send no value and the handler skipped the update.
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	project := &models.Project{
		Name: "Test Project", Description: "Test", RepoPath: "/tmp/test", IsDefault: true,
	}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}

	// Create task with auto_merge enabled
	task := &models.Task{
		ProjectID:               project.ID,
		Title:                   "Auto Merge Test",
		Prompt:                  "do something",
		Category:                models.CategoryActive,
		Status:                  models.StatusPending,
		AutoMerge:               true,
		AutoMergeOnGoalAchieved: true,
		MergeTargetBranch:       "main",
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}

	// Verify auto_merge is true
	got, _ := h.taskSvc.GetByID(ctx, task.ID)
	if !got.AutoMerge {
		t.Fatal("expected auto_merge=true after create")
	}

	// Submit edit form WITHOUT auto_merge checked (simulates unchecking)
	// The hidden sentinel field auto_merge_present=1 tells the handler
	// that the edit form was submitted, so it should set auto_merge=false.
	form := url.Values{
		"title":                               {"Auto Merge Test"},
		"prompt":                              {"do something"},
		"category":                            {"active"},
		"priority":                            {"2"},
		"auto_merge_present":                  {"1"},
		"auto_merge_on_goal_achieved_present": {"1"},
		// Unchecked checkboxes send no value; both independent sentinels clear them.
	}

	req := worktreeFormRequest(http.MethodPut, "/tasks/"+task.ID, form)
	req.Header.Set("HX-Request", "true")
	rec := worktreeExecute(e, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify auto_merge is now false
	updated, _ := h.taskSvc.GetByID(ctx, task.ID)
	if updated.AutoMerge {
		t.Error("expected auto_merge=false after unchecking, but got true")
	}
	if updated.AutoMergeOnGoalAchieved {
		t.Error("expected auto_merge_on_goal_achieved=false after unchecking, but got true")
	}
}

func TestHandler_UpdateTaskAutoMerge_Toggle(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	project := &models.Project{
		Name: "Test Project", Description: "Test", RepoPath: "/tmp/test", IsDefault: true,
	}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}

	task := &models.Task{
		ProjectID:               project.ID,
		Title:                   "Worktree Auto-merge Toggle",
		Prompt:                  "test",
		Category:                models.CategoryActive,
		Status:                  models.StatusPending,
		AutoMerge:               false,
		AutoMergeOnGoalAchieved: false,
		MergeTargetBranch:       "",
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}

	// Enable auto-merge via the worktree panel endpoint
	form := url.Values{
		"auto_merge":                  {"on"},
		"auto_merge_on_goal_achieved": {"on"},
		"merge_target_branch":         {"develop"},
	}
	req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/auto-merge", form)
	req.Header.Set("HX-Request", "true")
	rec := worktreeExecute(e, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, _ := h.taskSvc.GetByID(ctx, task.ID)
	if !updated.AutoMerge {
		t.Error("expected auto_merge=true after toggle on")
	}
	if !updated.AutoMergeOnGoalAchieved {
		t.Error("expected auto_merge_on_goal_achieved=true after toggle on")
	}
	if updated.MergeTargetBranch != "develop" {
		t.Errorf("expected merge_target_branch=develop, got %q", updated.MergeTargetBranch)
	}

	legacyReq := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/auto-merge", url.Values{
		"merge_target_branch": {"develop"},
	})
	legacyReq.Header.Set("HX-Request", "true")
	if legacyRec := worktreeExecute(e, legacyReq); legacyRec.Code != http.StatusOK {
		t.Fatalf("legacy update expected 200, got %d: %s", legacyRec.Code, legacyRec.Body.String())
	}
	updated, _ = h.taskSvc.GetByID(ctx, task.ID)
	if updated.AutoMerge || !updated.AutoMergeOnGoalAchieved {
		t.Fatalf("legacy update did not independently preserve goal setting: completion=%v goal=%v", updated.AutoMerge, updated.AutoMergeOnGoalAchieved)
	}

	disableReq := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/auto-merge", url.Values{
		"auto_merge_on_goal_achieved_present": {"1"},
		"merge_target_branch":                 {"develop"},
	})
	disableReq.Header.Set("HX-Request", "true")
	if disableRec := worktreeExecute(e, disableReq); disableRec.Code != http.StatusOK {
		t.Fatalf("disable update expected 200, got %d: %s", disableRec.Code, disableRec.Body.String())
	}
	updated, _ = h.taskSvc.GetByID(ctx, task.ID)
	if updated.AutoMergeOnGoalAchieved {
		t.Fatal("dedicated update surface did not disable goal auto-merge")
	}
}

func TestHandler_GetTaskWorktreeInfo(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	project := &models.Project{
		Name: "Test Project", Description: "Test", RepoPath: "/tmp/test", IsDefault: true,
	}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}

	task := &models.Task{
		ProjectID: project.ID,
		Title:     "Worktree Info Task",
		Prompt:    "test",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}

	// Task without worktree - should show "no worktree" message
	req := worktreeFormRequest(http.MethodGet, "/tasks/"+task.ID+"/worktree", nil)
	req.Header.Set("HX-Request", "true")
	rec := worktreeExecute(e, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "data-copy-git") {
		t.Error("worktree properties visible before creation")
	}

	// Set worktree info manually
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, "/tmp/wt", "task/abc-test"); err != nil {
		t.Fatal(err)
	}
	if err := h.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusPending); err != nil {
		t.Fatal(err)
	}

	// Task with worktree - should show branch info
	req = worktreeFormRequest(http.MethodGet, "/tasks/"+task.ID+"/worktree", nil)
	req.Header.Set("HX-Request", "true")
	rec = worktreeExecute(e, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body = rec.Body.String()
	if !strings.Contains(body, "task/abc-test") {
		t.Error("expected branch name in response")
	}
	if !strings.Contains(body, `data-worktree-badge="pending"`) {
		t.Error("expected merge status badge")
	}
}

func TestHandler_CreateTask_WithAutoMerge(t *testing.T) {
	for _, tt := range []struct {
		name             string
		values           url.Values
		completion, goal bool
	}{
		{"unchecked", nil, false, false},
		{"completion", url.Values{"auto_merge": {"on"}}, true, false},
		{"goal", url.Values{"auto_merge_on_goal_achieved": {"on"}}, false, true},
		{"both", url.Values{"auto_merge": {"on"}, "auto_merge_on_goal_achieved": {"on"}}, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, e, _ := setupTestHandler(t)
			ctx := targetOwnerContext(t)
			project := &models.Project{Name: "Test Project", RepoPath: "/tmp/test", IsDefault: true}
			if err := h.projectSvc.Create(ctx, project); err != nil {
				t.Fatal(err)
			}
			form := url.Values{"title": {"Task with Auto Merge"}, "prompt": {"do work"}, "category": {"backlog"}, "priority": {"1"}}
			for key, values := range tt.values {
				form[key] = values
			}
			req := worktreeFormRequest(http.MethodPost, "/tasks?project_id="+project.ID, form)
			req.Header.Set("HX-Request", "true")
			rec := worktreeExecute(e, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
			tasks, err := h.taskSvc.ListByProject(ctx, project.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(tasks) != 1 {
				t.Fatalf("expected one task, got %d", len(tasks))
			}
			if tasks[0].AutoMerge != tt.completion || tasks[0].AutoMergeOnGoalAchieved != tt.goal {
				t.Fatalf("merge settings = (%v, %v), want (%v, %v)", tasks[0].AutoMerge, tasks[0].AutoMergeOnGoalAchieved, tt.completion, tt.goal)
			}
		})
	}
}

func TestHandler_UpdateTask_AutoMergePresence(t *testing.T) {
	for _, tt := range []struct {
		name             string
		values           url.Values
		completion, goal bool
	}{
		{"omitted sentinels", nil, true, true},
		{"values without sentinels", url.Values{"auto_merge": {"false"}, "auto_merge_on_goal_achieved": {"false"}}, true, true},
		{"clear completion only", url.Values{"auto_merge_present": {"1"}}, false, true},
		{"clear goal only", url.Values{"auto_merge_on_goal_achieved_present": {"1"}}, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, e, _ := setupTestHandler(t)
			ctx := targetOwnerContext(t)
			project := &models.Project{Name: "Test Project", RepoPath: "/tmp/test", IsDefault: true}
			if err := h.projectSvc.Create(ctx, project); err != nil {
				t.Fatal(err)
			}
			task := &models.Task{ProjectID: project.ID, Title: "Merge settings", Prompt: "do work", Category: models.CategoryBacklog, Status: models.StatusPending, AutoMerge: true, AutoMergeOnGoalAchieved: true}
			if err := h.taskRepo.Create(ctx, task); err != nil {
				t.Fatal(err)
			}
			form := url.Values{"title": {task.Title}, "prompt": {task.Prompt}, "category": {"backlog"}, "priority": {"2"}}
			for key, values := range tt.values {
				form[key] = values
			}
			req := worktreeFormRequest(http.MethodPut, "/tasks/"+task.ID, form)
			req.Header.Set("HX-Request", "true")
			rec := worktreeExecute(e, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
			updated, err := h.taskSvc.GetByID(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if updated.AutoMerge != tt.completion || updated.AutoMergeOnGoalAchieved != tt.goal {
				t.Fatalf("merge settings = (%v, %v), want (%v, %v)", updated.AutoMerge, updated.AutoMergeOnGoalAchieved, tt.completion, tt.goal)
			}
		})
	}
}

func TestHandler_ChangesMergeEligibilityBlocksUnsafeAndMissingStates(t *testing.T) {
	tests := []struct {
		name         string
		status       models.TaskStatus
		branch       string
		target       string
		wantPostCode int
		wantReason   string
	}{
		{name: "blocked task", status: models.StatusBlocked, branch: "task/blocked", target: "main", wantPostCode: http.StatusConflict, wantReason: "blocked"},
		{name: "missing task branch", status: models.StatusCompleted, branch: "task/missing", target: "main", wantPostCode: http.StatusConflict, wantReason: "does not exist"},
		{name: "missing target branch", status: models.StatusCompleted, branch: "task/existing", target: "missing-target", wantPostCode: http.StatusConflict, wantReason: "target branch"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, e, _ := setupTestHandler(t)
			h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
			ctx := targetOwnerContext(t)
			repoDir := createHandlerTestGitRepo(t)
			target := service.GetCurrentBranch(repoDir)
			project := &models.Project{Name: tt.name, RepoPath: repoDir, IsDefault: true}
			if err := h.projectSvc.Create(ctx, project); err != nil {
				t.Fatal(err)
			}
			branch := tt.branch
			if branch == "task/existing" {
				runGit(t, repoDir, "branch", branch, target)
			}
			mergeTarget := tt.target
			if mergeTarget == "main" {
				mergeTarget = target
			}
			task := &models.Task{
				ProjectID: project.ID, Title: tt.name, Prompt: "test", Category: models.CategoryCompleted,
				Status: tt.status, WorktreeBranch: branch, MergeTargetBranch: mergeTarget, MergeStatus: models.MergeStatusPending,
			}
			if err := h.taskRepo.Create(ctx, task); err != nil {
				t.Fatal(err)
			}

			getReq := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
			getRec := worktreeExecute(e, getReq)
			if getRec.Code != http.StatusOK {
				t.Fatalf("GET Changes returned %d: %s", getRec.Code, getRec.Body.String())
			}
			// The split action loads target-specific eligibility separately, so the
			// hidden transport may exist while the visible button stays disabled.
			eligibilityReq := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/worktree/action-local?target="+url.QueryEscape(mergeTarget), nil)
			eligibilityRec := worktreeExecute(e, eligibilityReq)
			var eligibility struct {
				MergeAvailable bool `json:"merge_available"`
			}
			if tt.target == "missing-target" {
				if eligibilityRec.Code != http.StatusBadRequest || !strings.Contains(eligibilityRec.Body.String(), "local target branch no longer exists") {
					t.Fatalf("missing target eligibility: %d %s", eligibilityRec.Code, eligibilityRec.Body.String())
				}
			} else {
				if eligibilityRec.Code != http.StatusOK {
					t.Fatalf("GET eligibility returned %d: %s", eligibilityRec.Code, eligibilityRec.Body.String())
				}
				if err := json.Unmarshal(eligibilityRec.Body.Bytes(), &eligibility); err != nil {
					t.Fatal(err)
				}
				if eligibility.MergeAvailable {
					t.Fatal("ineligible state allowed merge action")
				}
			}

			form := url.Values{"merge_type": {"merge"}, "merge_source": {"changes_tab"}}
			postReq := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/merge", form)
			postReq.Header.Set("HX-Request", "true")
			postRec := worktreeExecute(e, postReq)
			if postRec.Code != tt.wantPostCode || !strings.Contains(strings.ToLower(postRec.Body.String()), tt.wantReason) {
				t.Fatalf("POST merge got %d %q, want %d containing %q", postRec.Code, postRec.Body.String(), tt.wantPostCode, tt.wantReason)
			}
		})
	}
}

func TestHandler_TaskCardMutationRejectsProjectChangeDuringRepositoryLease(t *testing.T) {
	for _, tt := range []struct {
		name      string
		route     string
		mergeType string
	}{
		{name: "merge", route: "merge", mergeType: "ff"},
		{name: "rebase", route: "rebase"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, e, _, db := setupTestHandlerWithStores(t)
			h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
			ctx := targetOwnerContext(t)
			repoDir := createHandlerTestGitRepo(t)
			target := service.GetCurrentBranch(repoDir)
			project := &models.Project{Name: "Lease ownership " + tt.name, RepoPath: repoDir, IsDefault: true}
			if err := h.projectSvc.Create(ctx, project); err != nil {
				t.Fatal(err)
			}
			foreignProject := &models.Project{Name: "Foreign lease ownership " + tt.name, RepoPath: repoDir}
			if err := h.projectSvc.Create(ctx, foreignProject); err != nil {
				t.Fatal(err)
			}
			task := &models.Task{
				ProjectID: project.ID, Title: "Lease ownership " + tt.name, Prompt: "test", Category: models.CategoryCompleted,
				Status: models.StatusCompleted, MergeTargetBranch: target, MergeStatus: models.MergeStatusPending,
			}
			if err := h.taskRepo.Create(ctx, task); err != nil {
				t.Fatal(err)
			}
			wtPath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, wtPath, branchName); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wtPath, "lease-ownership.txt"), []byte("task change\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, wtPath, "add", "lease-ownership.txt")
			runGit(t, wtPath, "commit", "-m", "task change")
			if tt.route == "rebase" {
				if err := os.WriteFile(filepath.Join(repoDir, "target-change.txt"), []byte("target change\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				runGit(t, repoDir, "add", "target-change.txt")
				runGit(t, repoDir, "commit", "-m", "advance target")
			}

			beforeTarget := runGit(t, repoDir, "rev-parse", target)
			beforeTaskBranch := runGit(t, repoDir, "rev-parse", branchName)
			leaseEntered := make(chan struct{})
			releaseLease := make(chan struct{})
			leaseDone := make(chan error, 1)
			go func() {
				leaseDone <- h.worktreeSvc.WithRepositoryMutation(repoDir, func() error {
					close(leaseEntered)
					<-releaseLease
					return nil
				})
			}()
			<-leaseEntered

			result := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				form := url.Values{"merge_source": {"task_card"}, "project_id": {project.ID}}
				if tt.mergeType != "" {
					form.Set("merge_type", tt.mergeType)
				}
				req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/"+tt.route, form)
				req.Header.Set("HX-Request", "true")
				result <- worktreeExecute(e, req)
			}()
			select {
			case rec := <-result:
				close(releaseLease)
				t.Fatalf("card %s bypassed repository lease: %d %s", tt.route, rec.Code, rec.Body.String())
			case <-time.After(100 * time.Millisecond):
			}

			if err := db.Fixtures.MoveTaskProject(ctx, task.ID, foreignProject.ID); err != nil {
				close(releaseLease)
				t.Fatal(err)
			}
			close(releaseLease)
			if err := <-leaseDone; err != nil {
				t.Fatalf("release repository mutation lease: %v", err)
			}

			select {
			case rec := <-result:
				if rec.Code != http.StatusConflict {
					t.Fatalf("stale card %s returned %d, want 409: %s", tt.route, rec.Code, rec.Body.String())
				}
				if !strings.Contains(strings.ToLower(rec.Body.String()), "eligibility") && !strings.Contains(strings.ToLower(rec.Body.String()), "project") {
					t.Fatalf("stale card %s response did not report changed ownership: %s", tt.route, rec.Body.String())
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("card %s did not resume after repository lease release", tt.route)
			}
			if got := runGit(t, repoDir, "rev-parse", target); got != beforeTarget {
				t.Fatalf("stale card %s mutated target branch: before=%s after=%s", tt.route, beforeTarget, got)
			}
			if got := runGit(t, repoDir, "rev-parse", branchName); got != beforeTaskBranch {
				t.Fatalf("stale card %s mutated task branch: before=%s after=%s", tt.route, beforeTaskBranch, got)
			}
		})
	}
}

func TestHandler_TaskCardRebaseRevalidatesEligibilityAfterRepositoryLease(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	ctx := targetOwnerContext(t)
	repoDir := createHandlerTestGitRepo(t)
	target := service.GetCurrentBranch(repoDir)
	project := &models.Project{Name: "Card rebase lease", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{
		ProjectID: project.ID, Title: "Card rebase lease", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, MergeTargetBranch: target, MergeStatus: models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	wtPath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, wtPath, branchName); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "task-change.txt"), []byte("task change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(wtPath, "add task change"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "target-change.txt"), []byte("target change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "target-change.txt")
	runGit(t, repoDir, "commit", "-m", "advance target")

	leaseEntered := make(chan struct{})
	releaseLease := make(chan struct{})
	leaseDone := make(chan error, 1)
	go func() {
		leaseDone <- h.worktreeSvc.WithRepositoryMutation(repoDir, func() error {
			close(leaseEntered)
			<-releaseLease
			return nil
		})
	}()
	<-leaseEntered

	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/rebase", url.Values{
			"merge_source": {"task_card"}, "project_id": {project.ID},
		})
		req.Header.Set("HX-Request", "true")
		result <- worktreeExecute(e, req)
	}()
	select {
	case rec := <-result:
		close(releaseLease)
		t.Fatalf("card rebase bypassed repository lease: %d %s", rec.Code, rec.Body.String())
	case <-time.After(100 * time.Millisecond):
	}
	if err := h.taskRepo.UpdateStatus(ctx, task.ID, models.StatusBlocked); err != nil {
		close(releaseLease)
		t.Fatal(err)
	}
	close(releaseLease)
	if err := <-leaseDone; err != nil {
		t.Fatalf("release repository mutation lease: %v", err)
	}

	select {
	case rec := <-result:
		if rec.Code != http.StatusConflict {
			t.Fatalf("stale card rebase returned %d, want 409: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(strings.ToLower(rec.Body.String()), "blocked") {
			t.Fatalf("stale card rebase response missing authoritative reason: %s", rec.Body.String())
		}
		if trigger := rec.Header().Get("HX-Trigger"); !strings.Contains(trigger, "openvibelyToast") || !strings.Contains(strings.ToLower(trigger), "blocked") {
			t.Fatalf("stale card rebase response missing failure toast: %q", trigger)
		}
		if strings.Contains(rec.Body.String(), "changes-actions-dropdown") {
			t.Fatalf("stale card rebase returned Changes markup to the Kanban target: %s", rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("card rebase did not resume after repository lease release")
	}
}

func TestHandler_RebaseTaskBranchRejectsForgedIneligibleRequests(t *testing.T) {
	tests := []struct {
		name       string
		status     models.TaskStatus
		target     string
		wantReason string
	}{
		{name: "blocked task", status: models.StatusBlocked, wantReason: "blocked"},
		{name: "missing target", status: models.StatusCompleted, target: "missing-target", wantReason: "target branch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, e, _ := setupTestHandler(t)
			h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
			ctx := targetOwnerContext(t)
			repoDir := createHandlerTestGitRepo(t)
			target := service.GetCurrentBranch(repoDir)
			project := &models.Project{Name: "Forged rebase " + tt.name, RepoPath: repoDir, IsDefault: true}
			if err := h.projectSvc.Create(ctx, project); err != nil {
				t.Fatal(err)
			}
			mergeTarget := target
			task := &models.Task{
				ProjectID: project.ID, Title: "Forged rebase " + tt.name, Prompt: "test", Category: models.CategoryCompleted,
				Status: tt.status, MergeTargetBranch: mergeTarget, MergeStatus: models.MergeStatusPending,
			}
			if err := h.taskRepo.Create(ctx, task); err != nil {
				t.Fatal(err)
			}
			wtPath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, wtPath, branchName); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wtPath, "rebase-ahead.txt"), []byte("task change\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := service.CommitWorktreeChanges(wtPath, "rebase gate fixture"); err != nil {
				t.Fatal(err)
			}
			if tt.target != "" {
				if err := h.taskRepo.UpdateAutoMerge(ctx, task.ID, false, tt.target); err != nil {
					t.Fatal(err)
				}
			}

			req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/rebase", nil)
			req.Header.Set("HX-Request", "true")
			rec := worktreeExecute(e, req)
			if rec.Code != http.StatusConflict || !strings.Contains(strings.ToLower(rec.Body.String()), tt.wantReason) {
				t.Fatalf("forged rebase got %d %q, want 409 containing %q", rec.Code, rec.Body.String(), tt.wantReason)
			}
		})
	}
}

func TestHandler_RebaseTaskBranch_TaskCardConflictRefreshesOnlyCard(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	ctx := targetOwnerContext(t)
	repoDir := createHandlerTestGitRepo(t)
	target := service.GetCurrentBranch(repoDir)
	sharedPath := filepath.Join(repoDir, "card-rebase-conflict.txt")
	if err := os.WriteFile(sharedPath, []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "card-rebase-conflict.txt")
	runGit(t, repoDir, "commit", "-m", "rebase conflict base")
	project := &models.Project{Name: "Card rebase conflict", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{
		ProjectID: project.ID, Title: "Card rebase conflict", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, MergeTargetBranch: target, MergeStatus: models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	worktreePath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	task.WorktreePath, task.WorktreeBranch = worktreePath, branchName
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, worktreePath, branchName); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreePath, "card-rebase-conflict.txt"), []byte("task\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(worktreePath, "task conflict"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sharedPath, []byte("target\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "card-rebase-conflict.txt")
	runGit(t, repoDir, "commit", "-m", "target conflict")

	form := url.Values{"merge_source": {"task_card"}, "project_id": {project.ID}}
	req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/rebase", form)
	req.Header.Set("HX-Request", "true")
	rec := worktreeExecute(e, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("card rebase conflict status=%d, want swap-safe 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="task-`+task.ID+`"`) || strings.Contains(body, `id="kanban-board"`) {
		t.Fatalf("card rebase conflict did not return only the authoritative task card: %s", body)
	}
	if !strings.Contains(body, `data-task-state="merge-conflict"`) {
		t.Fatalf("card rebase conflict did not render merge-conflict state: %s", body)
	}
	if got := rec.Header().Get("HX-Trigger"); !strings.Contains(got, "openvibelyToast") {
		t.Fatalf("card rebase conflict missing toast trigger: %q", got)
	}
}

func TestHandler_ConflictRecoveryPreflightRejectsMissingTaskAndProjectRepository(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	assertRecoveryStatus := func(t *testing.T, taskID, operation string, wantStatus int) {
		t.Helper()
		rec := worktreeExecute(e, worktreeFormRequest(http.MethodPost, "/tasks/"+taskID+"/worktree/"+operation, nil))
		if rec.Code != wantStatus {
			t.Fatalf("%s recovery status = %d, want %d: %s", operation, rec.Code, wantStatus, rec.Body.String())
		}
	}

	if _, err := h.preflightTaskConflictRecovery(ctx, "missing-task", true, nil); err == nil {
		t.Fatal("missing task preflight succeeded")
	} else if httpErr, ok := err.(*echo.HTTPError); !ok || httpErr.Code != http.StatusNotFound {
		t.Fatalf("missing task preflight error = %v, want 404", err)
	}
	for _, operation := range []string{"resolve", "abort"} {
		assertRecoveryStatus(t, "missing-task", operation, http.StatusNotFound)
	}

	project := &models.Project{Name: "Conflict recovery without repository", IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{
		ProjectID: project.ID, Title: "Missing conflict repository", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, MergeStatus: models.MergeStatusConflict,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}

	if _, err := h.preflightTaskConflictRecovery(ctx, task.ID, false, nil); err == nil {
		t.Fatal("missing project repository preflight succeeded")
	} else if httpErr, ok := err.(*echo.HTTPError); !ok || httpErr.Code != http.StatusBadRequest {
		t.Fatalf("missing project repository preflight error = %v, want 400", err)
	}
	assertRecoveryStatus(t, task.ID, "resolve", http.StatusInternalServerError)
	assertRecoveryStatus(t, task.ID, "abort", http.StatusBadRequest)

	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	for _, operation := range []string{"resolve", "abort"} {
		assertRecoveryStatus(t, task.ID, operation, http.StatusBadRequest)
	}
}

func TestHandler_ResolveTaskConflicts_ResponsePaths(t *testing.T) {
	newFixture := func(t *testing.T, method string) (*Handler, *echo.Echo, *models.Task, string, string, *testutil.MockLLMCaller, events.Subscriber) {
		t.Helper()
		h, e, llmConfigRepo := setupTestHandler(t)
		mock := testutil.NewMockLLMCaller()
		h.llmSvc.SetLLMCaller(mock)
		createAgent(t, llmConfigRepo)

		worktreeSvc := service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo)
		worktreeSvc.SetLLMService(h.llmSvc)
		h.SetWorktreeService(worktreeSvc)

		ctx := targetOwnerContext(t)
		repoDir := createHandlerTestGitRepo(t)
		targetBranch := service.GetCurrentBranch(repoDir)
		conflictName := "resolve-conflict.txt"
		conflictPath := filepath.Join(repoDir, conflictName)
		if err := os.WriteFile(conflictPath, []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, repoDir, "add", conflictName)
		runGit(t, repoDir, "commit", "-m", "resolve conflict base")

		branchName := "task/resolve-conflict"
		runGit(t, repoDir, "checkout", "-b", branchName)
		if err := os.WriteFile(conflictPath, []byte("task branch\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, repoDir, "add", conflictName)
		runGit(t, repoDir, "commit", "-m", "resolve task change")
		runGit(t, repoDir, "checkout", targetBranch)
		if err := os.WriteFile(conflictPath, []byte("target branch\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, repoDir, "add", conflictName)
		runGit(t, repoDir, "commit", "-m", "resolve target change")
		flag := "--no-ff"
		if method == "squash" {
			flag = "--squash"
		}
		mergeCmd := exec.Command("git", "merge", flag, branchName)
		mergeCmd.Dir = repoDir
		if out, err := mergeCmd.CombinedOutput(); err == nil {
			t.Fatalf("expected fixture merge conflict, got success: %s", out)
		}

		project := &models.Project{Name: "Resolve conflict responses", RepoPath: repoDir, IsDefault: true}
		if err := h.projectSvc.Create(ctx, project); err != nil {
			t.Fatal(err)
		}
		task := &models.Task{
			ProjectID: project.ID, Title: "Resolve conflict response", Prompt: "test", Category: models.CategoryCompleted,
			Status: models.StatusCompleted, WorktreeBranch: branchName, MergeTargetBranch: targetBranch, MergeStatus: models.MergeStatusPending,
		}
		if err := h.taskRepo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
		if method == "squash" {
			if err := h.taskRepo.SetActiveMergeConflictOwner(ctx, project.ID, task.ID); err != nil {
				t.Fatal(err)
			}
		}
		h.broadcaster = events.NewBroadcaster()
		peer, err := h.broadcaster.SubscribeProject(task.ProjectID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.broadcaster.Unsubscribe(peer) })
		return h, e, task, repoDir, conflictPath, mock, peer
	}

	for _, method := range []string{"merge", "squash"} {
		t.Run("success/"+method, func(t *testing.T) {
			h, e, task, repoDir, conflictPath, mock, peer := newFixture(t, method)
			mock.OnCall = func(_ context.Context, call testutil.MockLLMCall) {
				if call.WorkDir != repoDir {
					t.Fatalf("AI work directory = %q, want %q", call.WorkDir, repoDir)
				}
				if err := os.WriteFile(conflictPath, []byte("resolved\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				runGit(t, repoDir, "add", filepath.Base(conflictPath))
			}

			if method == "squash" {
				// Exercise the owner action before rendering the Worktree panel, which
				// separately rechecks branch ancestry for non-ancestor squash commits.
				if _, err := actResolveConflicts(h, targetOwnerContext(t), conflictArgs{TaskID: task.ID}); err != nil {
					t.Fatal(err)
				}
			} else {
				rec := worktreeExecute(e, worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/resolve", nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("successful Resolve returned %d: %s", rec.Code, rec.Body.String())
				}
			}
			if mock.CallCount() != 1 {
				t.Fatalf("AI call count = %d, want 1", mock.CallCount())
			}
			if service.HasActiveMerge(repoDir) || len(service.ActiveConflictFiles(repoDir)) != 0 {
				t.Fatal("successful Resolve left active Git conflict state")
			}
			updated, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if updated.MergeStatus != models.MergeStatusMerged {
				t.Fatalf("successful Resolve persisted status = %q, want merged", updated.MergeStatus)
			}
			if len(peer) != 1 {
				t.Fatalf("got %d events, want one merge notification", len(peer))
			}
			event := <-peer
			if event.Type != events.TaskMerged || event.TaskID != task.ID || event.ProjectID != task.ProjectID || event.Merge == nil || event.Merge.Method != method || event.Merge.TargetBranch != task.MergeTargetBranch || event.Merge.ConfirmationKey == "" || event.Merge.WorktreeBranch != task.WorktreeBranch {
				t.Fatalf("unexpected resolved merge event: %+v, merge: %+v", event, event.Merge)
			}
		})
	}
	t.Run("partial resolution", func(t *testing.T) {
		_, e, task, repoDir, _, mock, peer := newFixture(t, "merge")
		req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/resolve", url.Values{"merge_source": {"changes_tab"}})
		req.Header.Set("HX-Request", "true")
		rec := worktreeExecute(e, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("partial Resolve returned %d: %s", rec.Code, rec.Body.String())
		}
		if len(peer) != 0 {
			t.Fatalf("unexpected event after unsuccessful resolution: %+v", <-peer)
		}
		if mock.CallCount() != 1 {
			t.Fatalf("AI call count = %d, want 1", mock.CallCount())
		}
		if !service.HasActiveMerge(repoDir) || len(service.ActiveConflictFiles(repoDir)) == 0 {
			t.Fatal("partial Resolve cleared active Git conflict state")
		}
		if trigger := rec.Header().Get("HX-Trigger"); !strings.Contains(trigger, "AI could not resolve all conflicts") {
			t.Fatalf("partial Resolve toast = %q, want partial-resolution message", trigger)
		}
		body := rec.Body.String()
		for _, want := range []string{"/tasks/" + task.ID + "/worktree/resolve", "/tasks/" + task.ID + "/worktree/abort"} {
			if !strings.Contains(body, want) {
				t.Fatalf("partial Resolve did not preserve conflict recovery action %q: %s", want, body)
			}
		}
	})

	t.Run("AI error", func(t *testing.T) {
		h, e, task, repoDir, _, mock, peer := newFixture(t, "merge")
		mock.Err = errors.New("resolution provider unavailable")

		rec := worktreeExecute(e, worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/resolve", nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Resolve AI error returned %d, want 400: %s", rec.Code, rec.Body.String())
		}
		if len(peer) != 0 {
			t.Fatalf("unexpected event after unsuccessful resolution: %+v", <-peer)
		}
		if mock.CallCount() != 1 {
			t.Fatalf("AI call count = %d, want 1", mock.CallCount())
		}
		if !strings.Contains(rec.Body.String(), "AI conflict resolution failed: resolution provider unavailable") {
			t.Fatalf("Resolve AI error response lost operation-specific message: %s", rec.Body.String())
		}
		if !service.HasActiveMerge(repoDir) || len(service.ActiveConflictFiles(repoDir)) == 0 {
			t.Fatal("Resolve AI error cleared active Git conflict state")
		}
		updated, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if updated.MergeStatus == models.MergeStatusMerged {
			t.Fatalf("Resolve AI error persisted merged status")
		}
	})
}

func TestHandler_StaleTerminalConflictRecoversChangesAndRecoveryPosts(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	ctx := targetOwnerContext(t)
	repoDir := createHandlerTestGitRepo(t)
	target := service.GetCurrentBranch(repoDir)
	project := &models.Project{Name: "Stale conflict recovery", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{
		ProjectID: project.ID, Title: "Stale conflict", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, MergeTargetBranch: target, MergeStatus: models.MergeStatusConflict,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	wtPath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	task.WorktreePath, task.WorktreeBranch = wtPath, branchName
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, wtPath, branchName); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "stale-conflict.txt"), []byte("recover\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(wtPath, "stale conflict recovery"); err != nil {
		t.Fatal(err)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
	getRec := worktreeExecute(e, getReq)
	if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), `hx-post="/tasks/`+task.ID+`/worktree/merge"`) {
		t.Fatalf("stale conflict did not recover merge actions: %d %s", getRec.Code, getRec.Body.String())
	}
	updated, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.MergeStatus != models.MergeStatusConflict {
		t.Fatalf("clean conflict status = %q, want conflict until another merge action replaces it", updated.MergeStatus)
	}

	if err := h.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusConflict); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"merge_source": {"changes_tab"}}
	for _, path := range []string{"resolve", "abort"} {
		req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/"+path, form)
		req.Header.Set("HX-Request", "true")
		rec := worktreeExecute(e, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/tasks/"+task.ID+"/worktree/merge") {
			t.Fatalf("stale conflict %s did not refresh recoverable Changes: %d %s", path, rec.Code, rec.Body.String())
		}
		if err := h.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusConflict); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHandler_MergeTaskBranch_CommitFailure_ReturnsHTMXErrorWithToast(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	repoDir := createHandlerTestGitRepo(t)
	targetBranch := service.GetCurrentBranch(repoDir)
	project := &models.Project{Name: "Test Project", Description: "Test", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	task := &models.Task{
		ProjectID: project.ID, Title: "Merge Failure", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, MergeTargetBranch: targetBranch, MergeStatus: models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	worktreePath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	task.WorktreePath, task.WorktreeBranch = worktreePath, branchName
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, worktreePath, branchName); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreePath, "dirty.txt"), []byte("dirty\n"), 0644); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(repoDir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}

	form := url.Values{"merge_type": {"merge"}}
	req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/merge", form)
	req.Header.Set("HX-Request", "true")
	rec := worktreeExecute(e, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Local merge failed") {
		t.Fatalf("expected merge failure body, got %s", rec.Body.String())
	}
	hxTrigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(hxTrigger, "openvibelyToast") {
		t.Fatalf("expected HX-Trigger toast, got %q", hxTrigger)
	}
	if !strings.Contains(hxTrigger, "Local merge failed") {
		t.Fatalf("expected toast message to include merge failure, got %q", hxTrigger)
	}
}

func TestHandler_MergeTaskBranch_ChangesTabRecoverableFailureRendersRetryAndSucceeds(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	ctx := targetOwnerContext(t)

	repoDir := createHandlerTestGitRepo(t)
	targetBranch := service.GetCurrentBranch(repoDir)
	project := &models.Project{Name: "Retry Merge Project", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{
		ProjectID:         project.ID,
		Title:             "Retry failed merge",
		Prompt:            "test",
		Category:          models.CategoryCompleted,
		Status:            models.StatusCompleted,
		MergeTargetBranch: targetBranch,
		MergeStatus:       models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	wtPath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	task.WorktreePath = wtPath
	task.WorktreeBranch = branchName
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, wtPath, branchName); err != nil {
		t.Fatal(err)
	}

	blockingName := "retry-after-refusal.txt"
	if err := os.WriteFile(filepath.Join(wtPath, blockingName), []byte("task branch\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(wtPath, "add retry fixture"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, blockingName), []byte("user checkout work\n"), 0644); err != nil {
		t.Fatal(err)
	}

	form := url.Values{"merge_type": {"merge"}, "merge_source": {"changes_tab"}}
	firstReq := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/merge", form)
	firstReq.Header.Set("HX-Request", "true")
	first := worktreeExecute(e, firstReq)
	if first.Code != http.StatusOK {
		t.Fatalf("expected recoverable failure to refresh Changes with 200, got %d: %s", first.Code, first.Body.String())
	}
	if body := first.Body.String(); !strings.Contains(body, "Worktree changes") || !strings.Contains(body, "Merge commit") || !strings.Contains(body, "Fast-forward only") {
		t.Fatalf("expected failed merge response to retain retry actions, got %s", body)
	}
	failedTask, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failedTask.MergeStatus != models.MergeStatusFailed {
		t.Fatalf("expected failed merge status, got %s", failedTask.MergeStatus)
	}
	if got, err := os.ReadFile(filepath.Join(repoDir, blockingName)); err != nil || string(got) != "user checkout work\n" {
		t.Fatalf("target checkout work was not preserved: %q, %v", got, err)
	}

	if err := os.Remove(filepath.Join(repoDir, blockingName)); err != nil {
		t.Fatal(err)
	}
	secondReq := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/merge", form)
	secondReq.Header.Set("HX-Request", "true")
	second := worktreeExecute(e, secondReq)
	if second.Code != http.StatusOK {
		t.Fatalf("expected retry to succeed, got %d: %s", second.Code, second.Body.String())
	}
	if body := second.Body.String(); strings.Contains(body, `hx-post="/tasks/`+task.ID+`/worktree/merge"`) {
		t.Fatalf("expected terminal merged response to hide retry actions, got %s", body)
	}
	mergedTask, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if mergedTask.MergeStatus != models.MergeStatusMerged {
		t.Fatalf("expected merged status after retry, got %s", mergedTask.MergeStatus)
	}
}

func TestHandler_MergeTaskBranch_ChangesTabSquashConflictRefreshesRetryWithoutRecoveryActions(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	ctx := targetOwnerContext(t)
	repoDir := createHandlerTestGitRepo(t)
	target := service.GetCurrentBranch(repoDir)
	conflictPath := filepath.Join(repoDir, "changes-squash-conflict.txt")
	if err := os.WriteFile(conflictPath, []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "changes-squash-conflict.txt")
	runGit(t, repoDir, "commit", "-m", "squash conflict base")
	project := &models.Project{Name: "Changes squash conflict", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{
		ProjectID: project.ID, Title: "Changes squash conflict", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, MergeTargetBranch: target, MergeStatus: models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	wtPath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	task.WorktreePath, task.WorktreeBranch = wtPath, branchName
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, wtPath, branchName); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "changes-squash-conflict.txt"), []byte("task\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(wtPath, "task squash conflict"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conflictPath, []byte("target\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "changes-squash-conflict.txt")
	runGit(t, repoDir, "commit", "-m", "target squash conflict")

	form := url.Values{"merge_type": {"squash"}, "merge_source": {"changes_tab"}}
	req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/merge", form)
	req.Header.Set("HX-Request", "true")
	rec := worktreeExecute(e, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected authoritative retry fragment, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Merge commit") || !strings.Contains(body, "Squash merge") {
		t.Fatalf("cleaned squash conflict did not restore retry actions: %s", body)
	}
	if strings.Contains(body, "/worktree/resolve") || strings.Contains(body, "/worktree/abort") {
		t.Fatalf("cleaned squash conflict exposed unusable recovery actions: %s", body)
	}
	if service.HasActiveMerge(repoDir) || len(service.ActiveConflictFiles(repoDir)) != 0 {
		t.Fatalf("squash conflict remained active after response: merge=%v conflicts=%v", service.HasActiveMerge(repoDir), service.ActiveConflictFiles(repoDir))
	}
	updated, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.MergeStatus != models.MergeStatusConflict {
		t.Fatalf("merge status=%q, want conflict", updated.MergeStatus)
	}
}

func TestHandler_GetTaskChanges_LiveConflictRecoverySurvivesStatusPersistenceFailure(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	defer db.Close()
	ctx := targetOwnerContext(t)
	repoDir := createHandlerTestGitRepo(t)
	targetBranch := service.GetCurrentBranch(repoDir)

	conflictFile := filepath.Join(repoDir, "persistence-conflict.txt")
	if err := os.WriteFile(conflictFile, []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "persistence-conflict.txt")
	runGit(t, repoDir, "commit", "-m", "conflict base")
	branchName := "task/live-conflict-persistence-failure"
	runGit(t, repoDir, "checkout", "-b", branchName)
	if err := os.WriteFile(conflictFile, []byte("task branch\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "persistence-conflict.txt")
	runGit(t, repoDir, "commit", "-m", "task conflict")
	runGit(t, repoDir, "checkout", targetBranch)
	if err := os.WriteFile(conflictFile, []byte("target branch\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "persistence-conflict.txt")
	runGit(t, repoDir, "commit", "-m", "target conflict")
	mergeCmd := exec.Command("git", "merge", "--no-ff", branchName)
	mergeCmd.Dir = repoDir
	if out, err := mergeCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected fixture merge conflict, got success: %s", out)
	}

	project := &models.Project{Name: "Conflict persistence failure", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{
		ProjectID: project.ID, Title: "Live conflict persistence failure", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, WorktreeBranch: branchName, MergeTargetBranch: targetBranch, MergeStatus: models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := db.Fixtures.FailConflictStatus(ctx); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
	rec := worktreeExecute(e, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET Changes returned %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"AI Resolve Conflicts", "Abort Merge", "merge conflict is active"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected live conflict recovery content %q despite persistence failure, got %s", want, body)
		}
	}
	if strings.Contains(body, "/tasks/"+task.ID+"/worktree/merge") {
		t.Fatalf("live conflict exposed ordinary merge actions after persistence failure: %s", body)
	}
	stored, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.MergeStatus != models.MergeStatusPending {
		t.Fatalf("fixture did not preserve stale pending status, got %q", stored.MergeStatus)
	}
}

func TestHandler_MergeTaskBranch_Conflict_ReturnsHTMXToast(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	repoDir := t.TempDir()
	mustRun := func(name string, args ...string) {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, out)
		}
	}
	mustRunOutput := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	mustRun("git", "init")
	mustRun("git", "config", "user.email", "test@example.com")
	mustRun("git", "config", "user.name", "Test User")
	defaultBranch := mustRunOutput("git", "branch", "--show-current")
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	conflictFile := filepath.Join(repoDir, "conflict.txt")
	if err := os.WriteFile(conflictFile, []byte("shared line\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mustRun("git", "add", "conflict.txt")
	mustRun("git", "commit", "-m", "base")

	worktreeBranch := "task/conflict-merge"
	mustRun("git", "checkout", "-b", worktreeBranch)
	if err := os.WriteFile(conflictFile, []byte("branch change\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mustRun("git", "add", "conflict.txt")
	mustRun("git", "commit", "-m", "branch change")

	mustRun("git", "checkout", defaultBranch)
	if err := os.WriteFile(conflictFile, []byte("target change\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mustRun("git", "add", "conflict.txt")
	mustRun("git", "commit", "-m", "target change")

	project := &models.Project{
		Name: "Test Project", Description: "Test", RepoPath: repoDir, IsDefault: true,
	}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}

	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))

	task := &models.Task{
		ProjectID:         project.ID,
		Title:             "Merge Conflict",
		Prompt:            "test",
		Category:          models.CategoryActive,
		Status:            models.StatusCompleted,
		WorktreeBranch:    worktreeBranch,
		MergeTargetBranch: defaultBranch,
		MergeStatus:       models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}

	form := url.Values{"merge_type": {"merge"}, "merge_source": {"changes_tab"}}
	req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/merge", form)
	req.Header.Set("HX-Request", "true")
	rec := worktreeExecute(e, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	hxTrigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(hxTrigger, "openvibelyToast") {
		t.Fatalf("expected conflict toast trigger, got %q", hxTrigger)
	}
	if !strings.Contains(hxTrigger, "Local merge has conflicts") {
		t.Fatalf("expected conflict toast message, got %q", hxTrigger)
	}
	body := rec.Body.String()
	for _, want := range []string{"Worktree changes", "AI Resolve Conflicts", "Abort Merge", "merge conflict is active"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected Changes conflict recovery content %q, got %s", want, body)
		}
	}
	if strings.Contains(body, `hx-post="/tasks/`+task.ID+`/worktree/merge"`) {
		t.Fatalf("conflicted Changes response must hide ordinary merge actions, got %s", body)
	}

	updated, err := h.taskSvc.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.MergeStatus != models.MergeStatusConflict {
		t.Fatalf("expected merge_status=conflict, got %s", updated.MergeStatus)
	}
	owner, err := h.taskRepo.ActiveMergeConflictOwner(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if owner != task.ID {
		t.Fatalf("active merge conflict owner = %q, want %q", owner, task.ID)
	}

	leaseStarted := make(chan struct{})
	leaseRelease := make(chan struct{})
	leaseDone := make(chan error, 1)
	stopLease := errors.New("stop handler recovery lease")
	go func() {
		_, leaseErr := h.worktreeSvc.MergeBranchValidated(ctx, &models.Task{}, repoDir, "merge", func() error {
			close(leaseStarted)
			<-leaseRelease
			return stopLease
		})
		leaseDone <- leaseErr
	}()
	<-leaseStarted
	abortForm := url.Values{"merge_source": {"changes_tab"}}
	abortReq := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/abort", abortForm)
	abortReq.Header.Set("HX-Request", "true")
	abortRec := worktreeExecute(e, abortReq)
	if abortRec.Code != http.StatusOK {
		close(leaseRelease)
		<-leaseDone
		t.Fatalf("expected busy Abort to refresh Changes, got %d: %s", abortRec.Code, abortRec.Body.String())
	}
	if !strings.Contains(abortRec.Body.String(), "/tasks/"+task.ID+"/worktree/abort") || strings.Contains(abortRec.Body.String(), "/tasks/"+task.ID+"/worktree/merge") {
		close(leaseRelease)
		<-leaseDone
		t.Fatalf("busy Abort did not preserve conflict recovery controls: %s", abortRec.Body.String())
	}
	if trigger := abortRec.Header().Get("HX-Trigger"); !strings.Contains(trigger, "already in progress") {
		close(leaseRelease)
		<-leaseDone
		t.Fatalf("busy Abort did not emit repository mutation feedback: %q", trigger)
	}
	if !service.HasActiveMerge(repoDir) || len(service.ActiveConflictFiles(repoDir)) == 0 {
		close(leaseRelease)
		<-leaseDone
		t.Fatal("busy Abort mutated the active conflict")
	}
	resolveReq := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/resolve", abortForm)
	resolveReq.Header.Set("HX-Request", "true")
	resolveRec := worktreeExecute(e, resolveReq)
	if resolveRec.Code != http.StatusOK || !strings.Contains(resolveRec.Body.String(), "/tasks/"+task.ID+"/worktree/resolve") {
		close(leaseRelease)
		<-leaseDone
		t.Fatalf("expected busy Resolve to preserve conflict Changes, got %d: %s", resolveRec.Code, resolveRec.Body.String())
	}
	if trigger := resolveRec.Header().Get("HX-Trigger"); !strings.Contains(trigger, "already in progress") {
		close(leaseRelease)
		<-leaseDone
		t.Fatalf("busy Resolve did not emit repository mutation feedback: %q", trigger)
	}
	if !service.HasActiveMerge(repoDir) || len(service.ActiveConflictFiles(repoDir)) == 0 {
		close(leaseRelease)
		<-leaseDone
		t.Fatal("busy Resolve mutated the active conflict")
	}
	close(leaseRelease)
	if leaseErr := <-leaseDone; !errors.Is(leaseErr, stopLease) {
		t.Fatalf("lease holder returned %v, want validator stop", leaseErr)
	}

	unrelatedBranch := "task/unrelated-during-conflict"
	mustRun("git", "branch", unrelatedBranch, defaultBranch)
	unrelated := &models.Task{
		ProjectID: project.ID, Title: "Unrelated conflict task", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, WorktreeBranch: unrelatedBranch, MergeTargetBranch: defaultBranch, MergeStatus: models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, unrelated); err != nil {
		t.Fatal(err)
	}
	unrelatedReq := httptest.NewRequest(http.MethodGet, "/tasks/"+unrelated.ID+"/changes", nil)
	unrelatedRec := worktreeExecute(e, unrelatedReq)
	if unrelatedRec.Code != http.StatusOK {
		t.Fatalf("unrelated Changes returned %d: %s", unrelatedRec.Code, unrelatedRec.Body.String())
	}
	if strings.Contains(unrelatedRec.Body.String(), "/tasks/"+unrelated.ID+"/worktree/resolve") || strings.Contains(unrelatedRec.Body.String(), "/tasks/"+unrelated.ID+"/worktree/abort") {
		t.Fatalf("unrelated task exposed another task's conflict recovery controls: %s", unrelatedRec.Body.String())
	}
	unrelatedUpdated, err := h.taskRepo.GetByID(ctx, unrelated.ID)
	if err != nil {
		t.Fatal(err)
	}
	if unrelatedUpdated.MergeStatus == models.MergeStatusConflict {
		t.Fatal("unrelated task inherited active repository conflict status")
	}

	finalAbortReq := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/abort", abortForm)
	finalAbortReq.Header.Set("HX-Request", "true")
	finalAbortRec := worktreeExecute(e, finalAbortReq)
	if finalAbortRec.Code != http.StatusOK {
		t.Fatalf("successful Abort returned %d: %s", finalAbortRec.Code, finalAbortRec.Body.String())
	}
	if service.HasActiveMerge(repoDir) || len(service.ActiveConflictFiles(repoDir)) != 0 {
		t.Fatal("successful Abort left active Git conflict state")
	}
	abortedTask, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if abortedTask.MergeStatus != models.MergeStatusPending {
		t.Fatalf("successful Abort persisted status = %q, want pending", abortedTask.MergeStatus)
	}
	if body := finalAbortRec.Body.String(); !strings.Contains(body, "/tasks/"+task.ID+"/worktree/merge") || strings.Contains(body, "/tasks/"+task.ID+"/worktree/abort") {
		t.Fatalf("successful Abort did not refresh retryable Changes actions: %s", body)
	}
}

func TestHandler_MergeTaskBranch_ActiveConflictBlocksDuplicateMerge(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)

	repoDir := t.TempDir()
	mustRun := func(name string, args ...string) {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, out)
		}
	}
	mustRunOutput := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	mustRun("git", "init")
	mustRun("git", "config", "user.email", "test@example.com")
	mustRun("git", "config", "user.name", "Test User")
	defaultBranch := mustRunOutput("git", "branch", "--show-current")
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	conflictFile := filepath.Join(repoDir, "conflict.txt")
	if err := os.WriteFile(conflictFile, []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mustRun("git", "add", "conflict.txt")
	mustRun("git", "commit", "-m", "base")

	worktreeBranch := "task/active-conflict"
	mustRun("git", "checkout", "-b", worktreeBranch)
	if err := os.WriteFile(conflictFile, []byte("branch\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mustRun("git", "add", "conflict.txt")
	mustRun("git", "commit", "-m", "branch")

	mustRun("git", "checkout", defaultBranch)
	if err := os.WriteFile(conflictFile, []byte("target\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mustRun("git", "add", "conflict.txt")
	mustRun("git", "commit", "-m", "target")
	mergeCmd := exec.Command("git", "merge", "--no-ff", worktreeBranch)
	mergeCmd.Dir = repoDir
	if out, err := mergeCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected manual setup merge to conflict, got success: %s", out)
	}

	project := &models.Project{Name: "Test Project", Description: "Test", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	task := &models.Task{
		ProjectID:         project.ID,
		Title:             "Active Conflict",
		Prompt:            "test",
		Category:          models.CategoryActive,
		Status:            models.StatusCompleted,
		WorktreeBranch:    worktreeBranch,
		MergeTargetBranch: defaultBranch,
		MergeStatus:       models.MergeStatusConflict,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}

	state := h.taskChangesState(ctx, task, true)
	if !state.ConflictRecovery || state.ComposerAction != nil {
		t.Fatal("an active conflict must expose recovery instead of a composer Git action")
	}

	form := url.Values{"merge_type": {"merge"}}
	req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/merge", form)
	req.Header.Set("HX-Request", "true")
	rec := worktreeExecute(e, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 while active conflict exists, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "merge conflict is already active") {
		t.Fatalf("expected active conflict message, got %s", rec.Body.String())
	}
}

func TestHandler_MergeTaskBranch_TaskCardFastForwardFailureRefreshesCardWithToast(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	ctx := targetOwnerContext(t)
	repoDir := createHandlerTestGitRepo(t)
	targetBranch := service.GetCurrentBranch(repoDir)
	project := &models.Project{Name: "Card Fast Forward Failure", RepoPath: repoDir, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{
		ProjectID: project.ID, Title: "Diverged card", Prompt: "test", Category: models.CategoryCompleted,
		Status: models.StatusCompleted, MergeTargetBranch: targetBranch, MergeStatus: models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	worktreePath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	task.WorktreePath, task.WorktreeBranch = worktreePath, branchName
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, worktreePath, branchName); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreePath, "README.md"), []byte("task conflict\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(worktreePath, "task change"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("target conflict\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "target change")
	targetTip := runGit(t, repoDir, "rev-parse", targetBranch)

	form := url.Values{"merge_type": {"ff"}, "merge_source": {"task_card"}, "project_id": {project.ID}}
	req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/merge", form)
	req.Header.Set("HX-Request", "true")
	rec := worktreeExecute(e, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("card fast-forward failure status=%d, want swap-safe 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("HX-Trigger"); !strings.Contains(got, "openvibelyToast") || !strings.Contains(got, "Local merge has conflicts") {
		t.Fatalf("card fast-forward failure missing toast trigger: %q", got)
	}
	if !strings.Contains(rec.Body.String(), `id="task-`+task.ID+`"`) || strings.Contains(rec.Body.String(), `id="kanban-board"`) {
		t.Fatalf("card fast-forward failure did not return only the authoritative task card: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `data-task-state="merge-conflict"`) {
		t.Fatalf("card fast-forward conflict did not render merge-conflict state: %s", rec.Body.String())
	}
	updated, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.MergeStatus != models.MergeStatusConflict {
		t.Fatalf("card fast-forward conflict status = %q, want conflict", updated.MergeStatus)
	}
	if got := runGit(t, repoDir, "rev-parse", targetBranch); got != targetTip {
		t.Fatalf("failed fast-forward mutated target from %s to %s", targetTip, got)
	}
}

func TestHandler_MergeTaskBranch_RefreshesOwningSurfaceOnce(t *testing.T) {
	for _, mergeType := range []string{"ff", "merge", "squash"} {
		for _, source := range []string{"changes_tab", "worktree", "live"} {
			t.Run(mergeType+"/"+source, func(t *testing.T) {

				h, e, _ := setupTestHandler(t)
				h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
				ctx := targetOwnerContext(t)

				repoDir := createHandlerTestGitRepo(t)
				targetBranch := service.GetCurrentBranch(repoDir)

				project := &models.Project{
					Name: "Fast Forward Project", RepoPath: repoDir, IsDefault: true,
				}
				if err := h.projectSvc.Create(ctx, project); err != nil {
					t.Fatal(err)
				}

				task := &models.Task{
					ProjectID:         project.ID,
					Title:             "Changes tab ff",
					Prompt:            "test",
					Category:          models.CategoryCompleted,
					Status:            models.StatusCompleted,
					MergeTargetBranch: targetBranch,
					MergeStatus:       models.MergeStatusPending,
				}
				if err := h.taskRepo.Create(ctx, task); err != nil {
					t.Fatal(err)
				}

				wtPath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoDir)
				if err != nil {
					t.Fatal(err)
				}
				task.WorktreePath = wtPath
				task.WorktreeBranch = branchName
				if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, wtPath, branchName); err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(filepath.Join(wtPath, "ff_from_changes.txt"), []byte("merged by changes tab ff\n"), 0644); err != nil {
					t.Fatal(err)
				}
				if err := service.CommitWorktreeChanges(wtPath, "ff change"); err != nil {
					t.Fatal(err)
				}
				branchTip := runGit(t, repoDir, "rev-parse", branchName)

				form := url.Values{
					"merge_type":   {mergeType},
					"merge_source": {source},
				}
				if source == "live" {
					form.Set("merge_source", "changes_tab")
				}
				h.broadcaster = events.NewBroadcaster()
				peers := []events.Subscriber{}
				for range 2 {
					peer, err := h.broadcaster.SubscribeProject(project.ID)
					if err != nil {
						t.Fatal(err)
					}
					defer h.broadcaster.Unsubscribe(peer)
					peers = append(peers, peer)
				}
				other, err := h.broadcaster.SubscribeProject("unrelated")
				if err != nil {
					t.Fatal(err)
				}
				defer h.broadcaster.Unsubscribe(other)
				req := worktreeFormRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/merge", form)
				req.Header.Set("HX-Request", "true")
				if source == "live" {
					req.Header.Set("X-OpenVibely-Live-Merge", "1")
				}
				rec := worktreeExecute(e, req)
				if len(other) != 0 {
					t.Fatal("merge reached unrelated project")
				}
				var token string
				for _, peer := range peers {
					if len(peer) != 1 {
						t.Fatalf("got %d notifications, response %d", len(peer), rec.Code)
					}
					event := <-peer
					if event.Type != events.TaskMerged || event.TaskID != task.ID || event.ProjectID != project.ID || event.Merge == nil || event.Merge.Method != mergeType || event.Merge.TargetBranch != targetBranch || event.Merge.ConfirmationKey == "" || token != "" && token != event.Merge.ConfirmationKey {
						t.Fatalf("unexpected merge notification %+v", event)
					}
					wantSummary := ""
					if len(service.GetWorktreeFileStats(repoDir, branchName, targetBranch)) > 0 {
						wantSummary = "1 file(s) changed (+1)"
					}
					if event.Merge.WorktreeSummary != wantSummary {
						t.Fatalf("live worktree summary = %q, want %q", event.Merge.WorktreeSummary, wantSummary)
					}
					token = event.Merge.ConfirmationKey
				}
				if source == "live" {
					if got := rec.Header().Get("X-OpenVibely-Merge-Token"); got != token {
						t.Fatalf("merge confirmation token = %q, want %q", got, token)
					}
					if rec.Code != 204 || rec.Body.Len() != 0 || rec.Header().Get("HX-Trigger") != "" {
						t.Fatalf("unexpected live response %d, %v", rec.Code, rec.Header())
					}
					return
				}

				if rec.Code != http.StatusOK {
					t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
				}
				if got := runGit(t, repoDir, "rev-parse", targetBranch); mergeType == "ff" && got != branchTip {
					t.Fatalf("expected %s to fast-forward to task branch tip %s, got %s", targetBranch, branchTip, got)
				}
				updated, err := h.taskRepo.GetByID(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				if mergeType == "ff" && updated.MergeStatus != models.MergeStatusMerged {
					t.Fatalf("expected merge_status merged, got %s", updated.MergeStatus)
				}
				if got := runGit(t, repoDir, "show", targetBranch+":ff_from_changes.txt"); got != "merged by changes tab ff" {
					t.Fatalf("merge did not land task content on target: %q", got)
				}
				trigger := rec.Header().Get("HX-Trigger")
				var triggerData map[string]any
				if err := json.Unmarshal([]byte(trigger), &triggerData); err != nil {
					t.Fatalf("expected valid HX-Trigger JSON, got %q: %v", trigger, err)
				}
				if source == "changes_tab" {
					if _, exists := triggerData["refreshChanges"]; exists {
						t.Fatalf("Changes response already contains the panel; extra refresh duplicates its swap: %q", trigger)
					}
				} else if triggerData["refreshChanges"] != true {
					t.Fatalf("worktree-panel merge must still refresh Changes: %q", trigger)
				}
				if _, ok := triggerData["showToast"]; ok {
					t.Fatalf("merge success must not emit legacy showToast trigger, got %q", trigger)
				}
				toast, ok := triggerData["openvibelyToast"].(map[string]any)
				if !ok {
					t.Fatalf("expected canonical success toast trigger, got %q", trigger)
				}
				if toast["message"] != "Merged locally into "+targetBranch || toast["status"] != "completed" || toast["task_id"] != task.ID {
					t.Fatalf("unexpected merge success toast payload: %#v", toast)
				}
				body := rec.Body.String()
				if source == "changes_tab" && !strings.Contains(body, "Worktree changes") {
					t.Fatalf("expected changes-tab partial response, got %s", body)
				}
				if mergeType == "ff" && source == "changes_tab" && strings.Contains(body, `hx-post="/tasks/`+task.ID+`/worktree/merge"`) {
					t.Fatalf("expected local merge actions hidden after successful ff merge, got %s", body)
				}

				if source == "worktree" && !strings.Contains(body, `id="worktree-info-panel"`) {
					t.Fatalf("expected worktree panel response, got %s", body)
				}
			})
		}
	}
}

func TestHandler_MergeTaskBranch_ActiveWorkerBlocksManualMerge(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	ctx := targetOwnerContext(t)
	project := &models.Project{Name: "Worker follow-up", RepoPath: createHandlerTestGitRepo(t)}
	require.NoError(t, h.projectSvc.Create(ctx, project))
	lead := &models.Task{ProjectID: project.ID, Title: "Lead", Category: models.CategoryActive, Status: models.StatusRunning, MergeTargetBranch: service.GetCurrentBranch(project.RepoPath)}
	require.NoError(t, h.taskRepo.Create(ctx, lead))
	dir, _, err := h.worktreeSvc.SetupWorktree(ctx, lead, project.RepoPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature"), 0644))
	require.NoError(t, service.CommitWorktreeChanges(dir, "feature"))
	worker := &models.Task{ProjectID: project.ID, Title: "Worker", ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm, Category: models.CategoryActive, Status: models.StatusRunning}
	require.NoError(t, h.taskRepo.Create(ctx, worker))
	require.NoError(t, h.taskRepo.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	require.NoError(t, h.taskRepo.UpdateStatus(ctx, lead.ID, models.StatusCompleted))
	lead, err = h.taskRepo.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.True(t, h.resolveTaskMergeEligibility(ctx, lead, project, false).MergeAvailable)
	require.NoError(t, h.taskRepo.UpdateStatus(ctx, worker.ID, models.StatusRunning))
	for _, mode := range []string{"merge", "squash", "ff"} {
		form := url.Values{"merge_type": {mode}, "merge_source": {"changes_tab"}}
		resp := worktreeExecute(e, worktreeFormRequest(http.MethodPost, "/tasks/"+lead.ID+"/worktree/merge", form))
		require.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
		require.Contains(t, resp.Body.String(), "Wait for swarm workers to finish before merging")
	}
	require.NoError(t, h.taskRepo.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	require.True(t, h.resolveTaskMergeEligibility(ctx, lead, project, false).MergeAvailable)
}
