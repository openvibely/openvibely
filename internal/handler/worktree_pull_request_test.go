package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

func TestCreateTaskPullRequest_RequiresWorktreeBranch(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)

	project := &models.Project{Name: "PR Project", RepoPath: "/tmp/repo", RepoURL: "https://github.com/openvibely/openvibely"}
	if err := h.projectSvc.Create(context.Background(), project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "No Branch", Category: models.CategoryActive, Status: models.StatusPending}
	if err := h.taskRepo.Create(context.Background(), task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d", rec.Code)
	}
	trigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(trigger, "openvibelyToast") {
		t.Fatalf("expected openvibelyToast trigger on error, got %s", trigger)
	}
	if !strings.Contains(trigger, "worktree branch") {
		t.Fatalf("expected toast message about worktree branch, got %s", trigger)
	}
}

func TestCreateTaskPullRequest_TaskDetailRejectsForeignProjectTaskBeforeGitHubSideEffects(t *testing.T) {
	ctx := context.Background()
	h, e, _, db := setupTestHandlerWithStores(t)
	prRepo := db.TaskPullRequests
	h.SetTaskPullRequestRepo(prRepo)

	githubCalls := 0
	h.SetGitHubService(&fakeGitHubService{
		resolveRepoFn: func(context.Context, string, string) (*service.GitHubRepoRef, error) {
			githubCalls++
			return &service.GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely"}, nil
		},
		publishBranchFn: func(context.Context, *service.GitHubRepoRef, service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			githubCalls++
			return &service.GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		findPRFn: func(context.Context, *service.GitHubRepoRef, string) (*service.GitHubPullRequest, error) {
			githubCalls++
			return nil, nil
		},
		createPRFn: func(_ context.Context, _ *service.GitHubRepoRef, createReq service.GitHubCreatePullRequestRequest) (*service.GitHubPullRequest, error) {
			githubCalls++
			return &service.GitHubPullRequest{Number: 1313, URL: "https://github.com/openvibely/openvibely/pull/1313", State: "open", HeadRef: createReq.Head, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
	})

	current := &models.Project{Name: "Current Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/current"}
	if err := h.projectSvc.Create(ctx, current); err != nil {
		t.Fatalf("create current project: %v", err)
	}
	foreign := &models.Project{Name: "Foreign Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/foreign"}
	if err := h.projectSvc.Create(ctx, foreign); err != nil {
		t.Fatalf("create foreign project: %v", err)
	}
	if err := h.settingsRepo.Set(ctx, uiPreferenceSelectedProjectIDKey, current.ID); err != nil {
		t.Fatalf("select current project: %v", err)
	}
	task := &models.Task{ProjectID: foreign.ID, Title: "Foreign PR", Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreeBranch: "task/foreign-pr", MergeTargetBranch: "main"}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code < 400 {
		t.Fatalf("foreign task-detail PR should return non-success, got %d body=%q trigger=%q", rec.Code, rec.Body.String(), rec.Header().Get("HX-Trigger"))
	}
	if githubCalls != 0 {
		t.Fatalf("foreign task-detail PR reached GitHub service %d times", githubCalls)
	}
	record, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("load task pull request: %v", err)
	}
	if record != nil {
		t.Fatalf("foreign task-detail PR inserted pull request record: %#v", record)
	}
}

func TestCreateTaskPullRequest_TaskDetailAllowsSelectedProjectTask(t *testing.T) {
	ctx := context.Background()
	h, e, _, db := setupTestHandlerWithStores(t)
	prRepo := db.TaskPullRequests
	h.SetTaskPullRequestRepo(prRepo)

	createCalls := 0
	h.SetGitHubService(&fakeGitHubService{
		resolveRepoFn: func(context.Context, string, string) (*service.GitHubRepoRef, error) {
			return &service.GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
		},
		publishBranchFn: func(context.Context, *service.GitHubRepoRef, service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			return &service.GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		findPRFn: func(context.Context, *service.GitHubRepoRef, string) (*service.GitHubPullRequest, error) {
			return nil, nil
		},
		createPRFn: func(_ context.Context, _ *service.GitHubRepoRef, createReq service.GitHubCreatePullRequestRequest) (*service.GitHubPullRequest, error) {
			createCalls++
			return &service.GitHubPullRequest{Number: 77, URL: "https://github.com/openvibely/openvibely/pull/77", State: "open", HeadRef: createReq.Head, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
	})

	project := &models.Project{Name: "Selected PR Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	other := &models.Project{Name: "Other Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/other"}
	if err := h.projectSvc.Create(ctx, other); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	if err := h.settingsRepo.Set(ctx, uiPreferenceSelectedProjectIDKey, project.ID); err != nil {
		t.Fatalf("select project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Selected PR", Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreeBranch: "task/selected-pr", MergeTargetBranch: "main"}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("selected task-detail PR status=%d body=%q trigger=%q", rec.Code, rec.Body.String(), rec.Header().Get("HX-Trigger"))
	}
	if trigger := rec.Header().Get("HX-Trigger"); !strings.Contains(trigger, `"click_url":"https://github.com/openvibely/openvibely/pull/77"`) {
		t.Fatalf("expected Changes toast to open created PR, got %s", trigger)
	}
	if createCalls != 1 {
		t.Fatalf("expected one GitHub create call, got %d", createCalls)
	}
	record, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("load task pull request: %v", err)
	}
	if record == nil || record.PRNumber != 77 {
		t.Fatalf("expected persisted PR #77, got %#v", record)
	}
}

func TestCreateTaskPullRequest_TaskCardOwnershipFailuresAreIndistinguishable(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)

	project := &models.Project{Name: "PR Project", RepoPath: "/tmp/repo", RepoURL: "https://github.com/openvibely/openvibely"}
	if err := h.projectSvc.Create(context.Background(), project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Scoped PR", Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreeBranch: "task/scoped-pr"}
	if err := h.taskRepo.Create(context.Background(), task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	request := func(taskID string) *httptest.ResponseRecorder {
		t.Helper()
		form := url.Values{"merge_source": {"task_card"}, "project_id": {"foreign"}}
		req := httptest.NewRequest(http.MethodPost, "/tasks/"+taskID+"/worktree/pull-request", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	missing := request("missing-task")
	foreign := request(task.ID)
	for name, rec := range map[string]*httptest.ResponseRecorder{"missing": missing, "foreign": foreign} {
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s task-card PR should return 404, got %d: %s", name, rec.Code, rec.Body.String())
		}
		trigger := rec.Header().Get("HX-Trigger")
		if !strings.Contains(trigger, "openvibelyToast") || !strings.Contains(strings.ToLower(trigger), "task not found") {
			t.Fatalf("%s task-card PR should emit the same failure toast, got %s", name, trigger)
		}
		if strings.Contains(rec.Body.String(), "kanban-board") || strings.Contains(rec.Body.String(), "changes-actions-dropdown") {
			t.Fatalf("%s task-card PR should not return a replacement fragment: %s", name, rec.Body.String())
		}
	}
	if missing.Body.String() != foreign.Body.String() || missing.Header().Get("HX-Trigger") != foreign.Header().Get("HX-Trigger") {
		t.Fatalf("missing and foreign task-card ownership responses must be indistinguishable: missing=%d %q %q foreign=%d %q %q",
			missing.Code, missing.Body.String(), missing.Header().Get("HX-Trigger"), foreign.Code, foreign.Body.String(), foreign.Header().Get("HX-Trigger"))
	}
}

func TestCreateTaskPullRequest_TaskCardRevalidatesProjectContextInsideRepositoryLease(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(context.Context, *testing.T, *models.Project, *models.Project, *models.Task, *teststores.Env)
	}{
		{
			name: "task moved to another project",
			mutate: func(ctx context.Context, t *testing.T, _ *models.Project, foreign *models.Project, task *models.Task, db *teststores.Env) {
				if err := db.Fixtures.SetTaskProject(ctx, task.ID, foreign.ID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "project repository changed",
			mutate: func(ctx context.Context, t *testing.T, project, _ *models.Project, _ *models.Task, db *teststores.Env) {
				projects := db.Projects
				stored, err := projects.GetByID(ctx, project.ID)
				if err != nil {
					t.Fatal(err)
				}
				stored.RepoPath = t.TempDir()
				if err := projects.Update(ctx, stored); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			h, e, _, db := setupTestHandlerWithStores(t)
			h.SetTaskPullRequestRepo(db.TaskPullRequests)
			repositoryCalls := 0
			h.SetGitHubService(&fakeGitHubService{
				resolveRepoFn: func(context.Context, string, string) (*service.GitHubRepoRef, error) {
					repositoryCalls++
					return &service.GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely"}, nil
				},
			})

			repoDir := t.TempDir()
			project := &models.Project{Name: "PR lease project", RepoPath: repoDir, RepoURL: "https://github.com/openvibely/openvibely"}
			if err := h.projectSvc.Create(ctx, project); err != nil {
				t.Fatal(err)
			}
			foreign := &models.Project{Name: "Foreign PR lease project", RepoPath: t.TempDir(), RepoURL: "https://github.com/foreign/repository"}
			if err := h.projectSvc.Create(ctx, foreign); err != nil {
				t.Fatal(err)
			}
			task := &models.Task{ProjectID: project.ID, Title: "Lease PR", Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreeBranch: "task/lease-pr", MergeTargetBranch: "main"}
			if err := h.taskRepo.Create(ctx, task); err != nil {
				t.Fatal(err)
			}

			leaseEntered := make(chan struct{})
			releaseLease := make(chan struct{})
			leaseDone := make(chan error, 1)
			go func() {
				leaseDone <- service.WithRepositoryMutation(repoDir, func() error {
					close(leaseEntered)
					<-releaseLease
					return nil
				})
			}()
			<-leaseEntered

			result := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				form := url.Values{"merge_source": {"task_card"}, "project_id": {project.ID}}
				req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("HX-Request", "true")
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				result <- rec
			}()
			select {
			case rec := <-result:
				close(releaseLease)
				t.Fatalf("card Create PR bypassed repository lease: %d %s", rec.Code, rec.Body.String())
			case <-time.After(100 * time.Millisecond):
			}

			tt.mutate(ctx, t, project, foreign, task, db)
			close(releaseLease)
			if err := <-leaseDone; err != nil {
				t.Fatal(err)
			}
			select {
			case rec := <-result:
				if rec.Code != http.StatusConflict {
					t.Fatalf("stale card Create PR returned %d, want 409: %s", rec.Code, rec.Body.String())
				}
				if !strings.Contains(strings.ToLower(rec.Body.String()), "project") && !strings.Contains(strings.ToLower(rec.Body.String()), "eligibility") {
					t.Fatalf("stale card Create PR did not report changed project context: %s", rec.Body.String())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("card Create PR did not resume after repository lease release")
			}
			if repositoryCalls != 0 {
				t.Fatalf("stale card Create PR reached GitHub repository resolution %d times", repositoryCalls)
			}
		})
	}
}

func TestCreateTaskPullRequest_UsesGlobalEnterpriseEndpointAndIgnoresRequestOverride(t *testing.T) {
	const enterpriseEndpoint = "https://github.example.com/api/v3"
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)

	// Seed the global GitHub API endpoint setting.
	settingsRepo := db.Settings
	if err := settingsRepo.Set(context.Background(), service.GitHubSettingAPIEndpoint, enterpriseEndpoint); err != nil {
		t.Fatal(err)
	}

	var publishedEndpoint string
	h.SetGitHubService(&fakeGitHubService{
		globalAPIEndpoint: enterpriseEndpoint,
		resolveRepoFn: func(_ context.Context, _, _ string) (*service.GitHubRepoRef, error) {
			return &service.GitHubRepoRef{Owner: "acme", Name: "widgets", FullName: "acme/widgets", CloneURL: "https://github.example.com/acme/widgets.git", HTMLURL: "https://github.example.com/acme/widgets"}, nil
		},
		publishBranchFn: func(_ context.Context, repo *service.GitHubRepoRef, _ service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			publishedEndpoint = repo.APIBaseURL
			return &service.GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		findPRFn: func(context.Context, *service.GitHubRepoRef, string) (*service.GitHubPullRequest, error) {
			return nil, nil
		},
		createPRFn: func(_ context.Context, _ *service.GitHubRepoRef, createReq service.GitHubCreatePullRequestRequest) (*service.GitHubPullRequest, error) {
			return &service.GitHubPullRequest{Number: 81, URL: "https://github.example.com/acme/widgets/pull/81", State: "open", HeadRef: createReq.Head, HeadRepoFullName: "acme/widgets", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		}})
	project := &models.Project{Name: "Enterprise PR", RepoPath: "/tmp/repo"}
	if err := h.projectSvc.Create(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Enterprise PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/enterprise", MergeTargetBranch: "main"}
	if err := h.taskRepo.Create(context.Background(), task); err != nil {
		t.Fatal(err)
	}

	// A request-time override must be ignored; the global setting must win.
	form := url.Values{"github_api_endpoint": {"https://evil.example/api/v3"}}
	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s trigger=%s", rec.Code, rec.Body.String(), rec.Header().Get("HX-Trigger"))
	}
	if publishedEndpoint != enterpriseEndpoint {
		t.Fatalf("published endpoint = %q, want global endpoint %q", publishedEndpoint, enterpriseEndpoint)
	}
	// Global setting must remain unchanged after PR creation.
	storedEndpoint, err := settingsRepo.Get(context.Background(), service.GitHubSettingAPIEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	if storedEndpoint != enterpriseEndpoint {
		t.Fatalf("global endpoint after PR creation = %q, want %q", storedEndpoint, enterpriseEndpoint)
	}
}

func TestCreateTaskPullRequest_CreatesAndPersistsPR(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)

	h.SetGitHubService(&fakeGitHubService{
		resolveRepoFn: func(_ context.Context, repoURL, repoPath string) (*service.GitHubRepoRef, error) {
			return &service.GitHubRepoRef{Owner: "openvibely", Name: "openvibely", CloneURL: "https://github.com/openvibely/openvibely.git", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
		},
		publishBranchFn: func(_ context.Context, repo *service.GitHubRepoRef, publishReq service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			return &service.GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		findPRFn: func(_ context.Context, repo *service.GitHubRepoRef, branch string) (*service.GitHubPullRequest, error) {
			return nil, nil
		},
		createPRFn: func(_ context.Context, repo *service.GitHubRepoRef, createReq service.GitHubCreatePullRequestRequest) (*service.GitHubPullRequest, error) {
			return &service.GitHubPullRequest{Number: 77, URL: "https://github.com/openvibely/openvibely/pull/77", State: "open", HeadRef: createReq.Head, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
	})

	project := &models.Project{Name: "PR Project", RepoPath: "/tmp/repo", RepoURL: "https://github.com/openvibely/openvibely"}
	if err := h.projectSvc.Create(context.Background(), project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Create PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/abc-create-pr", MergeTargetBranch: "main"}
	if err := h.taskRepo.Create(context.Background(), task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	form := url.Values{"merge_source": {"task_card"}, "project_id": {project.ID}}
	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="kanban-board"`) {
		t.Fatalf("expected authoritative board status 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	trigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(trigger, "openvibelyToast") {
		t.Fatalf("expected openvibelyToast trigger, got %s", trigger)
	}
	if !strings.Contains(trigger, "GitHub PR created (#77)") || !strings.Contains(trigger, `"click_url":"https://github.com/openvibely/openvibely/pull/77"`) {
		t.Fatalf("expected success toast trigger, got %s", trigger)
	}

	record, err := h.taskPullRequestRepo.GetByTaskID(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("load task pull request: %v", err)
	}
	if record == nil {
		t.Fatal("expected task pull request record")
	}
	if record.PRNumber != 77 {
		t.Fatalf("expected PR number 77, got %d", record.PRNumber)
	}
}

func TestCreateTaskPullRequest_PublishesDirtyWorktreeWithDiffSummaryMessage(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)
	var publishedReq service.GitHubPublishBranchRequest
	h.SetGitHubService(&fakeGitHubService{
		resolveRepoFn: func(_ context.Context, repoURL, repoPath string) (*service.GitHubRepoRef, error) {
			return &service.GitHubRepoRef{Owner: "openvibely", Name: "openvibely", CloneURL: "https://github.com/openvibely/openvibely.git", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
		},
		publishBranchFn: func(_ context.Context, repo *service.GitHubRepoRef, publishReq service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			publishedReq = publishReq
			return &service.GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		findPRFn: func(_ context.Context, repo *service.GitHubRepoRef, branch string) (*service.GitHubPullRequest, error) {
			return nil, nil
		},
		createPRFn: func(_ context.Context, repo *service.GitHubRepoRef, createReq service.GitHubCreatePullRequestRequest) (*service.GitHubPullRequest, error) {
			return &service.GitHubPullRequest{Number: 78, URL: "https://github.com/openvibely/openvibely/pull/78", State: "open", HeadRef: createReq.Head, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
	})

	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "config", "user.email", "test@example.com")
	runGit(t, repoDir, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("base\n"), 0644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "base")
	runGit(t, repoDir, "checkout", "-b", "task/pr-prep")
	if err := os.WriteFile(filepath.Join(repoDir, "analytics.templ"), []byte("model usage breakdown\n"), 0644); err != nil {
		t.Fatalf("write analytics template: %v", err)
	}

	project := &models.Project{Name: "PR Project", RepoPath: repoDir, RepoURL: "https://github.com/openvibely/openvibely"}
	if err := h.projectSvc.Create(context.Background(), project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Create PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: repoDir, WorktreeBranch: "task/pr-prep", MergeTargetBranch: "main"}
	if err := h.taskRepo.Create(context.Background(), task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", strings.NewReader(url.Values{}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if status := runGit(t, repoDir, "status", "--porcelain"); !strings.Contains(status, "?? analytics.templ") {
		t.Fatalf("expected local worktree to remain dirty after API branch publish, got %q", status)
	}
	if publishedReq.Branch != "task/pr-prep" || publishedReq.BaseBranch != "main" {
		t.Fatalf("unexpected publish request: %#v", publishedReq)
	}
	if publishedReq.CommitMessage != "Add analytics template" {
		t.Fatalf("expected diff-derived API commit subject, got %q", publishedReq.CommitMessage)
	}
	if strings.Contains(publishedReq.CommitMessage, "Task updates") || strings.Contains(publishedReq.CommitMessage, "Create PR") {
		t.Fatalf("expected no static task PR-prep wording, got %q", publishedReq.CommitMessage)
	}
}

func TestCreateTaskPullRequest_StaleCreateDoesNotRepublish(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	prRepo := db.TaskPullRequests
	h.SetTaskPullRequestRepo(prRepo)

	createCalls := 0
	publishCalls := 0
	h.SetGitHubService(&fakeGitHubService{
		resolveRepoFn: func(_ context.Context, repoURL, repoPath string) (*service.GitHubRepoRef, error) {
			return &service.GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
		},
		publishBranchFn: func(_ context.Context, _ *service.GitHubRepoRef, publishReq service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			publishCalls++
			return &service.GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		getPullRequestFn: func(context.Context, *service.GitHubRepoRef, int) (*service.GitHubPullRequest, error) {
			return &service.GitHubPullRequest{Number: 22, URL: "https://github.com/openvibely/openvibely/pull/22", State: "open", HeadRef: "task/existing", HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		createPRFn: func(_ context.Context, repo *service.GitHubRepoRef, createReq service.GitHubCreatePullRequestRequest) (*service.GitHubPullRequest, error) {
			createCalls++
			return &service.GitHubPullRequest{Number: 1, URL: "https://github.com/x/y/pull/1", State: "open", HeadRef: createReq.Head, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
	})

	project := &models.Project{Name: "Existing PR Project", RepoPath: "/tmp/repo", RepoURL: "https://github.com/openvibely/openvibely"}
	if err := h.projectSvc.Create(context.Background(), project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Existing PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/existing"}
	if err := h.taskRepo.Create(context.Background(), task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := prRepo.Upsert(context.Background(), &models.TaskPullRequest{TaskID: task.ID, PRNumber: 22, PRURL: "https://github.com/openvibely/openvibely/pull/22", PRState: "open"}); err != nil {
		t.Fatalf("insert existing task PR: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d body=%q trigger=%q", rec.Code, rec.Body.String(), rec.Header().Get("HX-Trigger"))
	}
	if createCalls != 0 {
		t.Fatalf("expected create PR not to run, got %d calls", createCalls)
	}
	if publishCalls != 0 {
		t.Fatalf("stale Create PR published %d times", publishCalls)
	}
	trigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(trigger, "openvibelyToast") {
		t.Fatalf("expected openvibelyToast trigger, got %s", trigger)
	}
	if !strings.Contains(trigger, "GitHub PR already exists (#22)") {
		t.Fatalf("expected existing PR toast trigger, got %s", trigger)
	}
}

func TestCreateTaskPullRequest_NoGitHubServiceShowsToast(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)
	// Do NOT set GitHub service — simulates missing GitHub integration

	project := &models.Project{Name: "No GH Project", RepoPath: "/tmp/repo", RepoURL: "https://github.com/openvibely/openvibely"}
	if err := h.projectSvc.Create(context.Background(), project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "No GH", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/no-gh"}
	if err := h.taskRepo.Create(context.Background(), task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d", rec.Code)
	}
	trigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(trigger, "openvibelyToast") {
		t.Fatalf("expected openvibelyToast trigger, got %s", trigger)
	}
	if !strings.Contains(trigger, "not configured") {
		t.Fatalf("expected toast about GitHub not configured, got %s", trigger)
	}
}

func TestCreateTaskPullRequest_PublishBranchFailureShowsToast(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)

	h.SetGitHubService(&fakeGitHubService{
		resolveRepoFn: func(_ context.Context, repoURL, repoPath string) (*service.GitHubRepoRef, error) {
			return &service.GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
		},
		publishBranchFn: func(_ context.Context, repo *service.GitHubRepoRef, publishReq service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			return nil, fmt.Errorf("authentication failed: bad credentials")
		},
	})

	project := &models.Project{Name: "Publish Fail Project", RepoPath: "/tmp/repo", RepoURL: "https://github.com/openvibely/openvibely"}
	if err := h.projectSvc.Create(context.Background(), project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Publish Fail", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/publish-fail"}
	if err := h.taskRepo.Create(context.Background(), task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d", rec.Code)
	}
	trigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(trigger, "openvibelyToast") {
		t.Fatalf("expected openvibelyToast trigger, got %s", trigger)
	}
	if !strings.Contains(trigger, "publish branch") {
		t.Fatalf("expected toast about publish failure, got %s", trigger)
	}
}

func TestCreateTaskPullRequest_CreatePRAlreadyExistsRecoversByFindingPR(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)

	findCalls := 0
	h.SetGitHubService(&fakeGitHubService{
		resolveRepoFn: func(_ context.Context, repoURL, repoPath string) (*service.GitHubRepoRef, error) {
			return &service.GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
		},
		publishBranchFn: func(_ context.Context, repo *service.GitHubRepoRef, publishReq service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			return &service.GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		findPRFn: func(_ context.Context, repo *service.GitHubRepoRef, branch string) (*service.GitHubPullRequest, error) {
			findCalls++
			if findCalls == 1 {
				return nil, nil
			}
			return &service.GitHubPullRequest{Number: 88, URL: "https://github.com/openvibely/openvibely/pull/88", State: "open", HeadRef: branch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		createPRFn: func(_ context.Context, repo *service.GitHubRepoRef, createReq service.GitHubCreatePullRequestRequest) (*service.GitHubPullRequest, error) {
			return nil, fmt.Errorf("github API request failed (422): Validation Failed; A pull request already exists for openvibely:task/create-fail")
		},
	})

	project := &models.Project{Name: "Create Exists Project", RepoPath: "/tmp/repo", RepoURL: "https://github.com/openvibely/openvibely"}
	if err := h.projectSvc.Create(context.Background(), project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Create Exists", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/create-fail", MergeTargetBranch: "main"}
	if err := h.taskRepo.Create(context.Background(), task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	trigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(trigger, "openvibelyToast") {
		t.Fatalf("expected openvibelyToast trigger, got %s", trigger)
	}
	if !strings.Contains(trigger, "GitHub PR reused (#88)") {
		t.Fatalf("expected recovered success toast, got %s", trigger)
	}

	record, err := h.taskPullRequestRepo.GetByTaskID(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("load task pull request: %v", err)
	}
	if record == nil || record.PRNumber != 88 {
		t.Fatalf("expected persisted PR #88, got %#v", record)
	}
}

func TestCreateTaskPullRequest_CreatePRFailureShowsToast(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)

	h.SetGitHubService(&fakeGitHubService{
		resolveRepoFn: func(_ context.Context, repoURL, repoPath string) (*service.GitHubRepoRef, error) {
			return &service.GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
		},
		publishBranchFn: func(_ context.Context, repo *service.GitHubRepoRef, publishReq service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			return &service.GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		findPRFn: func(_ context.Context, repo *service.GitHubRepoRef, branch string) (*service.GitHubPullRequest, error) {
			return nil, nil
		},
		createPRFn: func(_ context.Context, repo *service.GitHubRepoRef, createReq service.GitHubCreatePullRequestRequest) (*service.GitHubPullRequest, error) {
			return nil, fmt.Errorf("github API request failed (422): Validation Failed; No commits between main and task/create-fail")
		},
	})

	project := &models.Project{Name: "Create Fail Project", RepoPath: "/tmp/repo", RepoURL: "https://github.com/openvibely/openvibely"}
	if err := h.projectSvc.Create(context.Background(), project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Create Fail", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/create-fail", MergeTargetBranch: "main"}
	if err := h.taskRepo.Create(context.Background(), task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d", rec.Code)
	}
	trigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(trigger, "openvibelyToast") {
		t.Fatalf("expected openvibelyToast trigger, got %s", trigger)
	}
	if !strings.Contains(trigger, "No commits between") {
		t.Fatalf("expected actionable error detail in toast, got %s", trigger)
	}
}

func TestHandler_GetTaskChanges_ShowsMergeOptions(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := context.Background()

	repoPath := createHandlerTestGitRepo(t)
	targetBranch := service.GetCurrentBranch(repoPath)
	project := &models.Project{Name: "Merge Options Project", RepoPath: repoPath, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	h.SetWorktreeService(service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo))
	task := &models.Task{
		ProjectID:         project.ID,
		Title:             "Merge Options Task",
		Category:          models.CategoryCompleted,
		Status:            models.StatusCompleted,
		MergeTargetBranch: targetBranch,
		MergeStatus:       models.MergeStatusPending,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	worktreePath, branchName, err := h.worktreeSvc.SetupWorktree(ctx, task, repoPath)
	if err != nil {
		t.Fatalf("setup worktree: %v", err)
	}
	if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, worktreePath, branchName); err != nil {
		t.Fatalf("update worktree info: %v", err)
	}
	if err := os.WriteFile(filepath.Join(worktreePath, "merge-options.txt"), []byte("merge options\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitWorktreeChanges(worktreePath, "merge options"); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("taskId")
	c.SetParamValues(task.ID)

	if err := h.GetTaskChanges(c); err != nil {
		t.Fatalf("GetTaskChanges failed: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Merge commit") {
		t.Fatalf("expected merge options to be rendered, body=%s", body)
	}
	if !strings.Contains(body, "merge_source") {
		t.Fatalf("expected changes-tab merge actions to include merge_source marker, body=%s", body)
	}
	if !strings.Contains(body, `data-local-available="true"`) {
		t.Fatalf("expected Local section header in actions dropdown, body=%s", body)
	}
	if !strings.Contains(body, "data-changes-pr-fields") {
		t.Fatalf("expected GitHub section header in actions dropdown, body=%s", body)
	}
	// The composer endpoint shares eligibility but returns only the action fragment.
	req = httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes?composer_action=1", nil)
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.SetParamNames("taskId")
	c.SetParamValues(task.ID)
	if err := h.GetTaskChanges(c); err != nil {
		t.Fatal(err)
	}
	body = rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `data-composer-action="true"`) || !strings.Contains(body, `id="composer-changes-split-settings"`) || !strings.Contains(body, `data-local-available="true"`) || strings.Contains(body, `id="diff-viewer"`) {
		t.Fatalf("unexpected composer action fragment: status %d, body %s", rec.Code, body)
	}

}

func TestHandler_GetTaskChanges_HidesMergeOptionsForFailedMergedTask(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := context.Background()

	repoPath := t.TempDir()
	project := &models.Project{Name: "Failed Merged Project", RepoPath: repoPath, IsDefault: true}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{
		ProjectID:         project.ID,
		Title:             "Failed merged task",
		Category:          models.CategoryCompleted,
		Status:            models.StatusFailed,
		WorktreePath:      "",
		WorktreeBranch:    "task/failed-merged",
		MergeTargetBranch: "main",
		MergeStatus:       models.MergeStatusMerged,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("taskId")
	c.SetParamValues(task.ID)

	if err := h.GetTaskChanges(c); err != nil {
		t.Fatalf("GetTaskChanges failed: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, `hx-post="/tasks/`+task.ID+`/worktree/merge"`) {
		t.Fatalf("did not expect local merge options for already-merged failed task, body=%s", body)
	}
	if strings.Contains(body, `data-local-available="true"`) {
		t.Fatalf("did not expect Local section header for already-merged failed task, body=%s", body)
	}
	if !strings.Contains(body, "data-changes-pr-fields") {
		t.Fatalf("expected GitHub section to remain available for already-merged failed task, body=%s", body)
	}
}

func TestCreateTaskPullRequest_ChangesRechecksRunningStatusInsideLease(t *testing.T) {
	ctx := context.Background()
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)
	githubCalls := 0
	h.SetGitHubService(&fakeGitHubService{resolveRepoFn: func(context.Context, string, string) (*service.GitHubRepoRef, error) {
		githubCalls++
		return nil, fmt.Errorf("unexpected GitHub call")
	}})
	project := &models.Project{Name: "Running PR", RepoPath: t.TempDir(), RepoURL: "https://github.com/example/repo"}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Running PR", Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreeBranch: "task/pr", MergeTargetBranch: "main"}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- service.WithRepositoryMutation(project.RepoPath, func() error { close(entered); <-release; return nil })
	}()
	<-entered
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		form := url.Values{"project_id": {project.ID}}
		req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		result <- rec
	}()
	select {
	case rec := <-result:
		t.Fatalf("request bypassed lock: %d %s", rec.Code, rec.Body.String())
	case <-time.After(100 * time.Millisecond):
	}
	if err := h.taskRepo.UpdateStatus(ctx, task.ID, models.StatusRunning); err != nil {
		t.Fatal(err)
	}
	close(release)
	released = true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case rec := <-result:
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Wait for the task to finish") {
			t.Fatalf("expected running-task rejection, got %d %s", rec.Code, rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request did not resume")
	}
	if githubCalls != 0 {
		t.Fatalf("running task reached GitHub %d times", githubCalls)
	}
}

type failPRConfirmationStore struct {
	persistence.TaskPullRequestStore
}

func (s failPRConfirmationStore) Upsert(ctx context.Context, pr *models.TaskPullRequest) error {
	if pr.PendingHeadSHA == "" {
		return fmt.Errorf("simulated confirmation failure")
	}
	return s.TaskPullRequestStore.Upsert(ctx, pr)
}

type manualPRProvider struct {
	*fakeGitHubService
	reopen func(*service.GitHubRepoRef, int) (*service.GitHubPullRequest, error)
}

func (p *manualPRProvider) ReopenPullRequest(_ context.Context, repo *service.GitHubRepoRef, number int) (*service.GitHubPullRequest, error) {
	return p.reopen(repo, number)
}

type reviewRestoreTracker struct {
	persistence.AutomationStore
	calls                         int
	projectID, taskID, resourceID string
}

func (r *reviewRestoreTracker) RestorePullRequestReview(ctx context.Context, projectID, taskID, resourceID string) error {
	r.calls++
	r.projectID, r.taskID, r.resourceID = projectID, taskID, resourceID
	return r.AutomationStore.RestorePullRequestReview(ctx, projectID, taskID, resourceID)
}

func TestTaskPullRequestManualUpdate(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.TaskPullRequests)
	reviews := &reviewRestoreTracker{AutomationStore: db.Automations}
	h.SetAutomationExternalStateService(service.NewAutomationExternalStateService(reviews, db.TaskPullRequests, db.Projects, nil))
	ctx := context.Background()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "commit", "--allow-empty", "-m", "base")
	runGit(t, dir, "checkout", "-b", "task/update")
	commit := func(content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", "README.md")
		runGit(t, dir, "commit", "-m", content)
		return strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
	}
	first := commit("first")
	project := &models.Project{Name: "Update", RepoPath: dir, RepoURL: "https://github.com/example/repo"}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Update", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: dir, WorktreeBranch: "task/update", MergeTargetBranch: "main"}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	remote := strings.Repeat("a", 40)
	live := &service.GitHubPullRequest{Number: 42, URL: project.RepoURL + "/pull/42", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "example/repo", HeadSHA: remote, BaseRef: "main"}
	calls, creates := 0, 0
	candidate := strings.Repeat("b", 40)
	rejectPush := false
	reopens := 0
	failReopen := true
	h.SetGitHubService(&manualPRProvider{reopen: func(repo *service.GitHubRepoRef, number int) (*service.GitHubPullRequest, error) {
		if number != 42 || repo.FullName != "example/repo" || live.State != "closed" || live.Merged {
			t.Fatal("unexpected reopen")
		}
		if failReopen {
			return nil, fmt.Errorf("reopen denied")
		}
		reopens++
		live.State = "open"
		return live, nil
	}, fakeGitHubService: &fakeGitHubService{
		resolveRepoFn: func(context.Context, string, string) (*service.GitHubRepoRef, error) {
			return &service.GitHubRepoRef{Owner: "example", Name: "repo", FullName: "example/repo", HTMLURL: project.RepoURL}, nil
		},
		findPRFn: func(context.Context, *service.GitHubRepoRef, string) (*service.GitHubPullRequest, error) {
			return nil, nil
		},
		createPRFn: func(context.Context, *service.GitHubRepoRef, service.GitHubCreatePullRequestRequest) (*service.GitHubPullRequest, error) {
			creates++
			return live, nil
		},
		getPullRequestFn: func(context.Context, *service.GitHubRepoRef, int) (*service.GitHubPullRequest, error) {
			return live, nil
		},
		publishBranchFn: func(_ context.Context, _ *service.GitHubRepoRef, r service.GitHubPublishBranchRequest) (*service.GitHubPublishBranchResult, error) {
			if live.State != "open" {
				t.Fatal("published before reopening")
			}
			calls++
			if calls > 1 {
				if r.ExpectedRemoteHead != remote || r.Branch != task.WorktreeBranch || r.BaseBranch != "main" {
					t.Fatalf("unexpected publication %+v", r)
				}
				if r.BeforeBranchUpdate == nil {
					t.Fatal("missing pending update callback")
				}
				if err := r.BeforeBranchUpdate(candidate); err != nil {
					return nil, err
				}
				if rejectPush {
					return nil, fmt.Errorf("simulated push failure")
				}
				live.HeadSHA = candidate
			}
			return &service.GitHubPublishBranchResult{HeadSHA: live.HeadSHA}, nil
		},
	}})
	post := func(form url.Values) string {
		req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/pull-request", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Header().Get("HX-Trigger")
	}
	check := func(want string) {
		t.Helper()
		o, err := h.changesActionSettings(ctx, task.ID)
		if err != nil || o.LinkedPR == nil || o.LinkedPR.Number != 42 || o.LinkedPR.URL != live.URL || o.UpdateHead != want || (want != "" && o.UpdatePR != 42) {
			t.Fatalf("want pending head %q, got %+v err=%v", want, o, err)
		}
	}
	linkedControl := func(surface string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/changes?linked_action="+surface, nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	if rec := linkedControl("changes"); rec.Code != http.StatusNoContent {
		t.Fatalf("unlinked task returned %d", rec.Code)
	}
	if msg := post(nil); !strings.Contains(msg, "created (#42)") {
		t.Fatal(msg)
	}
	for _, surface := range []string{"changes", "composer"} {
		rec := linkedControl(surface)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, "View PR #42") || strings.Contains(body, "data-changes-pr-transport") || strings.Contains(body, "diff-viewer") || strings.Contains(body, `data-composer-action="true"`) != (surface == "composer") {
			t.Fatalf("unexpected %s control: %d %.200s", surface, rec.Code, body)
		}
	}
	check("")
	next := commit("second")
	if msg := post(nil); !strings.Contains(msg, "already exists (#42)") || calls != 1 || creates != 1 {
		t.Fatalf("stale create after follow-up: %s, calls=%d creates=%d", msg, calls, creates)
	}
	check(next)
	form := url.Values{"update_pr": {"42"}, "update_head": {first}}
	post(form)
	form.Set("update_head", next)
	live.State = "closed"
	if msg := post(form); !strings.Contains(msg, "reopen denied") {
		t.Fatal(msg)
	}
	failReopen = false
	live.HeadSHA = strings.Repeat("c", 40)
	post(form)
	if calls != 1 || creates != 1 || reopens != 0 {
		t.Fatal("stale or closed updates published")
	}
	live.HeadSHA = remote
	check(next)
	if msg := post(form); !strings.Contains(msg, "updated (#42)") {
		t.Fatal(msg)
	}
	check("")
	post(form)
	if reviews.calls != 1 || reviews.projectID != project.ID || reviews.taskID != task.ID || reviews.resourceID != "github:example/repo:pull:42" {
		t.Fatalf("review restore: %+v", reviews)
	}
	if calls != 2 || creates != 1 || reopens != 1 {
		t.Fatalf("published %d, created %d", calls, creates)
	}

	// Lose the confirmation after GitHub accepts a commit. The next request
	// must recover from SQLite, without creating a second remote commit.
	readRecord := func() *models.TaskPullRequest {
		t.Helper()
		record, err := db.TaskPullRequests.GetByTaskID(ctx, task.ID)
		if err != nil || record == nil {
			t.Fatalf("read publication: %v", err)
		}
		return record
	}
	interrupt := func(content, sha string) {
		t.Helper()
		remote = live.HeadSHA
		candidate = sha
		head := commit(content)
		form.Set("update_head", head)
		h.SetTaskPullRequestRepo(failPRConfirmationStore{db.TaskPullRequests})
		msg := post(form)
		h.SetTaskPullRequestRepo(db.TaskPullRequests)
		if !strings.Contains(msg, "simulated confirmation failure") {
			t.Fatalf("unexpected response %q", msg)
		}
		record := readRecord()
		if record.PublishedHeadSHA != remote || record.PendingHeadSHA != candidate || record.PendingLocalHeadSHA != head || live.HeadSHA != candidate {
			t.Fatalf("missing recovery pair: %+v", record)
		}
		check(head)
	}
	interrupt("third", strings.Repeat("d", 40))
	live.HeadSHA = strings.Repeat("e", 40)
	if msg := post(form); !strings.Contains(msg, "changed on GitHub") || calls != 3 {
		t.Fatalf("unrelated remote accepted: %q calls=%d", msg, calls)
	}
	live.HeadSHA = candidate
	if msg := post(form); !strings.Contains(msg, "updated (#42)") || calls != 3 {
		t.Fatalf("duplicate publication: %q calls=%d", msg, calls)
	}
	check("")
	if record := readRecord(); record.PendingHeadSHA != "" || record.PendingLocalHeadSHA != "" || record.PublishedHeadSHA != candidate {
		t.Fatalf("not confirmed: %+v", record)
	}
	// A newer follow-up can immediately publish on top of the recovered commit.
	interrupt("fourth", strings.Repeat("f", 40))
	previousLocal := form.Get("update_head")
	form.Set("update_head", commit("fifth"))
	remote = live.HeadSHA
	candidate = strings.Repeat("1", 40)
	rejectPush = true
	if msg := post(form); !strings.Contains(msg, "simulated push failure") {
		t.Fatal(msg)
	}
	if record := readRecord(); record.PublishedHeadSHA != remote || record.PublishedLocalHeadSHA != previousLocal || record.PendingHeadSHA != candidate {
		t.Fatalf("previous update not recovered: %+v", record)
	}
	// GitHub still has the old commit. Retry normally, even if the API creates a new SHA.
	rejectPush = false
	candidate = strings.Repeat("2", 40)
	if msg := post(form); !strings.Contains(msg, "updated (#42)") || calls != 6 || creates != 1 {
		t.Fatalf("retry failed: %q calls=%d creates=%d", msg, calls, creates)
	}
	check("")

	live.State = "closed"
	if err := db.TaskPullRequests.UpdateRemoteState(ctx, task.ID, 42, live.URL, "closed", live.URL); err != nil {
		t.Fatal(err)
	}
	remote = live.HeadSHA
	candidate = strings.Repeat("3", 40)
	form.Set("update_head", commit("sixth"))
	check(form.Get("update_head"))
	if msg := post(form); !strings.Contains(msg, "updated (#42)") || reopens != 2 || calls != 7 || creates != 1 || readRecord().PRState != "open" {
		t.Fatalf("known closed PR update failed: %s", msg)
	}
	check("")
	live.State = "closed"
	live.Merged = true
	form.Set("update_head", commit("seventh"))
	if msg := post(form); !strings.Contains(msg, "already been merged") || reopens != 2 || calls != 7 || creates != 1 || reviews.calls != 2 || readRecord().PRState != "merged" {
		t.Fatalf("merged PR handling failed: %s", msg)
	}
	check("")
}
