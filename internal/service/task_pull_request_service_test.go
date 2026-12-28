package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type fakeTaskPullRequestGitHubProvider struct {
	globalAPIEndpoint   string
	resolveRepoFn       func(context.Context, string, string) (*GitHubRepoRef, error)
	defaultBranchFn     func(context.Context, *GitHubRepoRef) (string, error)
	publishBranchFn     func(context.Context, *GitHubRepoRef, GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error)
	replaceBranchHeadFn func(context.Context, *GitHubRepoRef, GitHubReplaceBranchHeadRequest) (string, error)
	getPullRequestFn    func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error)
	updatePRBodyFn      func(context.Context, *GitHubRepoRef, int, string) error
	findPRFn            func(context.Context, *GitHubRepoRef, string) (*GitHubPullRequest, error)
	createPRFn          func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error)
}

func (f *fakeTaskPullRequestGitHubProvider) ResolveRepo(ctx context.Context, repoURL, repoPath string) (*GitHubRepoRef, error) {
	if f.resolveRepoFn != nil {
		return f.resolveRepoFn(ctx, repoURL, repoPath)
	}
	return &GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
}

func (f *fakeTaskPullRequestGitHubProvider) DefaultBranch(ctx context.Context, repo *GitHubRepoRef) (string, error) {
	if f.defaultBranchFn != nil {
		return f.defaultBranchFn(ctx, repo)
	}
	return "main", nil
}

func (f *fakeTaskPullRequestGitHubProvider) PublishBranch(ctx context.Context, repo *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
	if f.publishBranchFn != nil {
		return f.publishBranchFn(ctx, repo, req)
	}
	return &GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
}

func (f *fakeTaskPullRequestGitHubProvider) ReplaceBranchHead(ctx context.Context, repo *GitHubRepoRef, req GitHubReplaceBranchHeadRequest) (string, error) {
	if f.replaceBranchHeadFn != nil {
		return f.replaceBranchHeadFn(ctx, repo, req)
	}
	return "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil
}

func (f *fakeTaskPullRequestGitHubProvider) GetPullRequest(ctx context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
	if f.getPullRequestFn != nil {
		return f.getPullRequestFn(ctx, repo, number)
	}
	return &GitHubPullRequest{Number: number, URL: fmt.Sprintf("https://github.com/openvibely/openvibely/pull/%d", number), State: "open", HeadRef: "task/clean-history", HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
}

func (f *fakeTaskPullRequestGitHubProvider) UpdatePullRequestBody(ctx context.Context, repo *GitHubRepoRef, number int, body string) error {
	if f.updatePRBodyFn != nil {
		return f.updatePRBodyFn(ctx, repo, number, body)
	}
	return nil
}

func (f *fakeTaskPullRequestGitHubProvider) FindPullRequestByBranch(ctx context.Context, repo *GitHubRepoRef, branch string) (*GitHubPullRequest, error) {
	if f.findPRFn != nil {
		return f.findPRFn(ctx, repo, branch)
	}
	return nil, nil
}

func (f *fakeTaskPullRequestGitHubProvider) CreatePullRequest(ctx context.Context, repo *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
	if f.createPRFn != nil {
		return f.createPRFn(ctx, repo, req)
	}
	return &GitHubPullRequest{Number: 42, URL: "https://github.com/openvibely/openvibely/pull/42", State: "open", HeadRef: req.Head, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
}

func (f *fakeTaskPullRequestGitHubProvider) GlobalAPIEndpoint(_ context.Context) string {
	return f.globalAPIEndpoint
}

func TestTaskPullRequestServiceOpenForTaskUsesCanonicalRepositoryMutationBoundary(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	aliasRoot := t.TempDir()
	alias := filepath.Join(aliasRoot, "repo-alias")
	if err := os.Symlink(repoDir, alias); err != nil {
		t.Skipf("symlink repository alias: %v", err)
	}
	storeEnv := teststores.New(t)
	prRepo := storeEnv.Stores.TaskPullRequests
	publishEntered := make(chan struct{}, 1)
	github := &fakeTaskPullRequestGitHubProvider{
		publishBranchFn: func(context.Context, *GitHubRepoRef, GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			publishEntered <- struct{}{}
			return nil, errors.New("stop after publication entry")
		},
	}
	service := NewTaskPullRequestService(github, prRepo)
	project := &models.Project{ID: "project", RepoPath: alias, RepoURL: "https://github.com/openvibely/openvibely"}
	task := &models.Task{ID: "task", ProjectID: project.ID, Title: "Publish", WorktreeBranch: "task/publish", MergeTargetBranch: "main"}

	leaseEntered := make(chan struct{})
	releaseLease := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseLease) })
	defer release()
	leaseDone := make(chan error, 1)
	go func() {
		leaseDone <- WithRepositoryMutation(repoDir, func() error {
			close(leaseEntered)
			<-releaseLease
			return nil
		})
	}()
	select {
	case <-leaseEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("repository mutation lease was not acquired")
	}

	openDone := make(chan error, 1)
	go func() {
		_, err := service.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{})
		openDone <- err
	}()
	select {
	case <-publishEntered:
		t.Fatal("direct pull-request publication bypassed canonical repository mutation boundary")
	case err := <-openDone:
		t.Fatalf("direct pull-request publication returned before lease release: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case err := <-leaseDone:
		if err != nil {
			t.Fatalf("repository mutation lease: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("repository mutation lease did not finish")
	}
	// Publication may already have finished, leaving both channels ready. Check
	// entry independently so select cannot mistake completion for missing entry.
	select {
	case <-publishEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("publication did not resume after lease release")
	}
	select {
	case err := <-openDone:
		if err == nil || !strings.Contains(err.Error(), "stop after publication entry") {
			t.Fatalf("unexpected publication result: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("publication did not return")
	}
}

func TestTaskPullRequestServiceReplaceBranchHeadForTaskUsesLinkedPRAndTaskBranch(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Replacement Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Clean PR history", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: t.TempDir(), WorktreeBranch: "task/clean-history"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	previousHead := strings.Repeat("a", 40)
	replacementHead := strings.Repeat("b", 40)
	stored := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 4, PRURL: "https://github.com/openvibely/openvibely/pull/4", PRState: "open", PublishedHeadSHA: previousHead}
	if err := prRepo.Upsert(ctx, stored); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}

	liveHead := previousHead
	var gotReq GitHubReplaceBranchHeadRequest
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(_ context.Context, _ *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: number, State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: liveHead}, nil
		},
		replaceBranchHeadFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubReplaceBranchHeadRequest) (string, error) {
			gotReq = req
			liveHead = replacementHead
			return replacementHead, nil
		},
	}, prRepo)
	got, err := svc.ReplaceBranchHeadForTask(ctx, project, task, previousHead)
	if err != nil {
		t.Fatalf("ReplaceBranchHeadForTask: %v", err)
	}
	if got.PRNumber != 4 || gotReq.WorktreePath != task.WorktreePath || gotReq.Branch != task.WorktreeBranch || gotReq.ExpectedHead != previousHead {
		t.Fatalf("unexpected record/request: record=%#v request=%#v", got, gotReq)
	}
	if got.PublishedHeadSHA != replacementHead {
		t.Fatalf("returned published head = %q, want replacement head %q", got.PublishedHeadSHA, replacementHead)
	}
	reloaded, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("reload PR record: %v", err)
	}
	if reloaded == nil || reloaded.PublishedHeadSHA != replacementHead {
		t.Fatalf("persisted published head = %#v, want %q", reloaded, replacementHead)
	}
}

func TestTaskPullRequestServiceReplaceBranchHeadForTaskDoesNotPersistHeadWhenReplacementFails(t *testing.T) {
	ctx := testOrgContext(t)
	for _, tc := range []struct {
		name    string
		replace error
	}{
		{name: "dirty worktree", replace: errors.New("worktree must be clean before replacing pull request branch history")},
		{name: "force with lease", replace: errors.New("lease-guarded branch replacement failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storeEnv := teststores.New(t)
			projectRepo := storeEnv.Stores.Projects
			taskRepo := storeEnv.Stores.Tasks
			prRepo := storeEnv.Stores.TaskPullRequests
			project := &models.Project{Name: "Replacement failure", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
			if err := projectRepo.Create(ctx, project); err != nil {
				t.Fatalf("create project: %v", err)
			}
			task := &models.Task{ProjectID: project.ID, Title: "Clean PR history", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: t.TempDir(), WorktreeBranch: "task/clean-history"}
			if err := taskRepo.Create(ctx, task); err != nil {
				t.Fatalf("create task: %v", err)
			}
			previousHead := strings.Repeat("a", 40)
			if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 4, PRURL: "https://github.com/openvibely/openvibely/pull/4", PRState: "open", PublishedHeadSHA: previousHead}); err != nil {
				t.Fatalf("seed PR record: %v", err)
			}
			svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
				getPullRequestFn: func(_ context.Context, _ *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
					return &GitHubPullRequest{Number: number, State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: previousHead}, nil
				},
				replaceBranchHeadFn: func(context.Context, *GitHubRepoRef, GitHubReplaceBranchHeadRequest) (string, error) {
					return "", tc.replace
				},
			}, prRepo)

			_, err := svc.ReplaceBranchHeadForTask(ctx, project, task, previousHead)
			if err == nil || !strings.Contains(err.Error(), tc.replace.Error()) {
				t.Fatalf("expected replacement error %q, got %v", tc.replace, err)
			}
			reloaded, err := prRepo.GetByTaskID(ctx, task.ID)
			if err != nil {
				t.Fatalf("reload PR record: %v", err)
			}
			if reloaded == nil || reloaded.PublishedHeadSHA != previousHead {
				t.Fatalf("persisted published head = %#v, want unchanged %q", reloaded, previousHead)
			}
		})
	}
}

func TestTaskPullRequestServiceReplaceBranchHeadForTaskRejectsLinkedPRHeadMismatch(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Replacement Guard Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Replacement guard", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: t.TempDir(), WorktreeBranch: "task/clean-history"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	previousHead := strings.Repeat("a", 40)
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 4, PRURL: "https://github.com/openvibely/openvibely/pull/4", PRState: "open", PublishedHeadSHA: previousHead}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	replaceCalled := false
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(_ context.Context, _ *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: number, State: "open", HeadRef: "task/different-branch", HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		replaceBranchHeadFn: func(_ context.Context, _ *GitHubRepoRef, _ GitHubReplaceBranchHeadRequest) (string, error) {
			replaceCalled = true
			return "", nil
		},
	}, prRepo)

	_, err := svc.ReplaceBranchHeadForTask(ctx, project, task, strings.Repeat("a", 40))
	if err == nil || !strings.Contains(err.Error(), "head branch") {
		t.Fatalf("expected linked PR head mismatch error, got %v", err)
	}
	if replaceCalled {
		t.Fatal("branch replacement must not run when linked PR head differs")
	}
	reloaded, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("reload PR record: %v", err)
	}
	if reloaded == nil || reloaded.PublishedHeadSHA != previousHead {
		t.Fatalf("persisted published head = %#v, want unchanged %q", reloaded, previousHead)
	}
}

func TestTaskPullRequestServiceReplaceBranchHeadForTaskRejectsLinkedPRHeadRepositoryMismatch(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Fork Guard Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Fork guard", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: t.TempDir(), WorktreeBranch: "task/clean-history"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	previousHead := strings.Repeat("a", 40)
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 4, PRURL: "https://github.com/openvibely/openvibely/pull/4", PRState: "open", PublishedHeadSHA: previousHead}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	replaceCalled := false
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(_ context.Context, _ *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: number, State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "contributor/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		replaceBranchHeadFn: func(_ context.Context, _ *GitHubRepoRef, _ GitHubReplaceBranchHeadRequest) (string, error) {
			replaceCalled = true
			return "", nil
		},
	}, prRepo)

	_, err := svc.ReplaceBranchHeadForTask(ctx, project, task, strings.Repeat("a", 40))
	if err == nil || !strings.Contains(err.Error(), "head repository") {
		t.Fatalf("expected linked PR head repository mismatch error, got %v", err)
	}
	if replaceCalled {
		t.Fatal("branch replacement must not run when linked PR head repository differs")
	}
	reloaded, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("reload PR record: %v", err)
	}
	if reloaded == nil || reloaded.PublishedHeadSHA != previousHead {
		t.Fatalf("persisted published head = %#v, want unchanged %q", reloaded, previousHead)
	}
}

func TestTaskPullRequestServiceReplaceBranchHeadForTaskRejectsClosedLinkedPRWithoutReplacing(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Closed PR Guard Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Closed PR guard", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: t.TempDir(), WorktreeBranch: "task/clean-history"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	previousHead := strings.Repeat("a", 40)
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 4, PRURL: "https://github.com/openvibely/openvibely/pull/4", PRState: "open", PublishedHeadSHA: previousHead, NeedsRepublish: true}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	replaceCalled := false
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(_ context.Context, _ *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: number, State: "closed", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: previousHead}, nil
		},
		replaceBranchHeadFn: func(_ context.Context, _ *GitHubRepoRef, _ GitHubReplaceBranchHeadRequest) (string, error) {
			replaceCalled = true
			return strings.Repeat("b", 40), nil
		},
	}, prRepo)

	_, err := svc.ReplaceBranchHeadForTask(ctx, project, task, previousHead)
	if err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected closed linked PR error, got %v", err)
	}
	if replaceCalled {
		t.Fatal("branch replacement must not run when linked PR is closed")
	}
	reloaded, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("reload PR record: %v", err)
	}
	if reloaded == nil || reloaded.PublishedHeadSHA != previousHead || !reloaded.NeedsRepublish {
		t.Fatalf("persisted PR changed after closed rejection: %#v", reloaded)
	}
}

func TestTaskPullRequestServiceReplaceBranchHeadForTaskFailsClosedWhenLinkedPRCannotBeFetched(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Replacement Guard Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Replacement guard", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: t.TempDir(), WorktreeBranch: "task/clean-history"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	previousHead := strings.Repeat("a", 40)
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 4, PRURL: "https://github.com/openvibely/openvibely/pull/4", PRState: "open", PublishedHeadSHA: previousHead}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			return nil, fmt.Errorf("github unavailable")
		},
		replaceBranchHeadFn: func(context.Context, *GitHubRepoRef, GitHubReplaceBranchHeadRequest) (string, error) {
			t.Fatal("branch replacement must not run when linked PR cannot be fetched")
			return "", nil
		},
	}, prRepo)

	_, err := svc.ReplaceBranchHeadForTask(ctx, project, task, strings.Repeat("a", 40))
	if err == nil || !strings.Contains(err.Error(), "fetching linked pull request") {
		t.Fatalf("expected linked PR fetch error, got %v", err)
	}
}

func TestTaskPullRequestServiceReplaceBranchHeadForTaskRequiresLinkedPR(t *testing.T) {
	ctx := context.Background()
	storeEnv := teststores.New(t)
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	task := &models.Task{ID: "task-id", WorktreePath: t.TempDir(), WorktreeBranch: "task/clean-history"}
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{}, prRepo)

	_, err := svc.ReplaceBranchHeadForTask(ctx, project, task, strings.Repeat("a", 40))
	if err == nil || !strings.Contains(err.Error(), "no linked pull request") {
		t.Fatalf("expected linked PR error, got %v", err)
	}
}

func TestTaskPullRequestServiceBuildCreatePullRequestRequestUsesGenericFallbackWithoutInternalMetadata(t *testing.T) {
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{}, nil)
	issueNumber := 262

	request := svc.buildCreatePullRequestRequest(context.Background(), &models.Project{RepoPath: t.TempDir()}, &models.Task{
		ID:                "4465e3079fae6b5c4a3ce4ba81d623ee",
		Title:             "Narrow template dashboard/list SQL projection (#262)",
		WorktreeBranch:    "task/narrow-template-sql",
		MergeTargetBranch: "main",
	}, OpenTaskPullRequestOptions{IssueNumber: &issueNumber}, &GitHubRepoRef{})

	want := "## Summary\n- Narrow template dashboard/list SQL projection"
	if request.Body != want {
		t.Fatalf("default PR body = %q, want %q", request.Body, want)
	}

}

func TestTaskPullRequestServiceOpenForTaskCreatesAndPersistsPR(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	var publishedReq GitHubPublishBranchRequest
	var createdReq GitHubCreatePullRequestRequest
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			publishedReq = req
			return &GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		createPRFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			createdReq = req
			return &GitHubPullRequest{Number: 77, URL: "https://github.com/openvibely/openvibely/pull/77", State: "open", HeadRef: req.Head, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
	}, prRepo)
	project := &models.Project{Name: "PR Service Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Implement runtime PR", WorktreePath: createTestGitRepo(t), Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/runtime-pr", MergeTargetBranch: "develop"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	issueNumber := 99

	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{
		Title:       "Custom PR",
		Body:        "Custom body",
		Draft:       true,
		IssueNumber: &issueNumber,
		IssueURL:    "https://github.com/openvibely/openvibely/issues/99",
	})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if !result.Created || result.PullRequest.Number != 77 || publishedReq.Branch != task.WorktreeBranch || publishedReq.BaseBranch != "develop" {
		t.Fatalf("unexpected result=%#v publishedReq=%#v", result, publishedReq)
	}
	if publishedReq.CommitMessage != "Custom PR" {
		t.Fatalf("clean worktree publication should use PR title, got %q", publishedReq.CommitMessage)
	}
	if createdReq.Title != "Custom PR" || createdReq.Body != "Custom body" || createdReq.Head != task.WorktreeBranch || createdReq.Base != "develop" || !createdReq.Draft {
		t.Fatalf("unexpected create request: %#v", createdReq)
	}
	record, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if record == nil || record.PRNumber != 77 || record.PublishedHeadSHA != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || record.IssueNumber == nil || *record.IssueNumber != 99 || record.IssueURL == "" {
		t.Fatalf("unexpected persisted PR record: %#v", record)
	}
}

func TestTaskPullRequestServiceOpenForTaskFallbackRoundTripsGitSpecialPaths(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	statRepo := storeEnv.Stores.TaskCommitStats

	repoDir := createTestGitRepo(t)
	if out, err := gitOutput(repoDir, "checkout", "-b", "task/publish-special-paths"); err != nil {
		t.Fatalf("checkout task branch: %v\n%s", err, out)
	}
	wantPaths := []string{
		"reports/odd\tname.go",
		"reports/line\nname.go",
		"reports/quote\"name.go",
		"reports/back\\name.go",
	}
	for _, path := range wantPaths {
		fullPath := filepath.Join(repoDir, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			t.Fatalf("mkdir for %q: %v", path, err)
		}
		if err := os.WriteFile(fullPath, []byte("package published\n\nfunc Added() {}\n"), 0644); err != nil {
			t.Fatalf("write %q: %v", path, err)
		}
	}
	if err := CommitWorktreeChanges(repoDir, "Add special publication paths"); err != nil {
		t.Fatalf("commit special publication paths: %v", err)
	}

	project := &models.Project{Name: "Published Special Paths", RepoPath: repoDir, RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Publish special paths", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: repoDir, WorktreeBranch: "task/publish-special-paths", MergeTargetBranch: "main"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	publishedSHA := strings.Repeat("e", 40)
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			if req.BaseBranch != "main" || req.Branch != task.WorktreeBranch || req.WorktreePath != repoDir {
				t.Fatalf("unexpected publish request: %#v", req)
			}
			return &GitHubPublishBranchResult{HeadSHA: publishedSHA, CreatedCommit: true}, nil
		},
		createPRFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 89, URL: "https://github.com/openvibely/openvibely/pull/89", State: "open", HeadRef: req.Head, HeadRepoFullName: "openvibely/openvibely", HeadSHA: publishedSHA}, nil
		},
	}, prRepo).SetTaskCommitStatRepo(statRepo)

	if _, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{}); err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	stats, err := storeEnv.Fixtures.ProducedCommitStats(ctx, project.ID, time.Now().UTC().Add(-time.Minute))
	if err != nil {
		t.Fatalf("list stats: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("stats count = %d, want 1", len(stats))
	}
	var gotPaths []string
	if err := json.Unmarshal([]byte(stats[0].ChangedFilesJSON), &gotPaths); err != nil {
		t.Fatalf("decode changed files: %v", err)
	}
	gotSet := make(map[string]bool, len(gotPaths))
	for _, path := range gotPaths {
		gotSet[path] = true
	}
	wantSet := make(map[string]bool, len(wantPaths))
	for _, path := range wantPaths {
		wantSet[path] = true
	}
	if !reflect.DeepEqual(gotSet, wantSet) || len(gotPaths) != len(wantPaths) {
		t.Fatalf("changed files = %#v, want exact paths %#v", gotPaths, wantPaths)
	}
	if stats[0].Insertions != len(wantPaths)*3 || stats[0].FilesChanged != len(wantPaths) {
		t.Fatalf("fallback totals = insertions=%d files=%d, want %d/%d", stats[0].Insertions, stats[0].FilesChanged, len(wantPaths)*3, len(wantPaths))
	}
	if fileTypes := fileTypeCountsFromFiles(gotPaths); !reflect.DeepEqual(fileTypes, []models.FileTypeCount{{Extension: ".go", Count: len(wantPaths)}}) {
		t.Fatalf("fallback file types = %#v, want all .go", fileTypes)
	}
}

func TestTaskPullRequestServiceOpenForTaskRecordsPublishedCommitStat(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	statRepo := storeEnv.Stores.TaskCommitStats

	repoDir := createTestGitRepo(t)
	if out, err := gitOutput(repoDir, "checkout", "-b", "task/publish-stat"); err != nil {
		t.Fatalf("checkout task branch: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Test\n\nPublished update\n"), 0644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "published.go"), []byte("package published\n\nfunc Added() {}\n"), 0644); err != nil {
		t.Fatalf("write published.go: %v", err)
	}
	project := &models.Project{Name: "Published Commit Stats", RepoPath: repoDir, RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Publish stat task", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: repoDir, WorktreeBranch: "task/publish-stat", MergeTargetBranch: "main"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	publishedSHA := strings.Repeat("c", 40)
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			if req.BaseBranch != "main" || req.Branch != task.WorktreeBranch || req.WorktreePath != repoDir {
				t.Fatalf("unexpected publish request: %#v", req)
			}
			return &GitHubPublishBranchResult{HeadSHA: publishedSHA, CreatedCommit: true}, nil
		},
		createPRFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 87, URL: "https://github.com/openvibely/openvibely/pull/87", State: "open", HeadRef: req.Head, HeadRepoFullName: "openvibely/openvibely", HeadSHA: publishedSHA}, nil
		},
	}, prRepo).SetTaskCommitStatRepo(statRepo)

	_, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{DiffSummary: "Publish task stats"})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	stats, err := storeEnv.Fixtures.ProducedCommitStats(ctx, project.ID, time.Now().UTC().Add(-time.Minute))
	if err != nil {
		t.Fatalf("list stats: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("stats count = %d, want 1", len(stats))
	}
	stat := stats[0]
	if stat.CommitSHA != publishedSHA || stat.ShortSHA != publishedSHA[:7] || stat.Subject != "Publish task stats" {
		t.Fatalf("unexpected published stat metadata: %#v", stat)
	}
	if stat.Insertions != 5 || stat.FilesChanged != 2 || stat.ChangedFilesJSON != `["README.md","published.go"]` {
		t.Fatalf("unexpected published stat totals: insertions=%d files=%d changed=%s", stat.Insertions, stat.FilesChanged, stat.ChangedFilesJSON)
	}
}

func TestTaskPullRequestServiceOpenForTaskRecordsPublishedUpdateCommitStat(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	statRepo := storeEnv.Stores.TaskCommitStats

	repoDir := createTestGitRepo(t)
	if out, err := gitOutput(repoDir, "checkout", "-b", "task/publish-update-stat"); err != nil {
		t.Fatalf("checkout task branch: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Test\n\nPreviously published branch change\n"), 0644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "update.go"), []byte("package update\n\nfunc Later() {}\n"), 0644); err != nil {
		t.Fatalf("write update.go: %v", err)
	}
	project := &models.Project{Name: "Published Update Stats", RepoPath: repoDir, RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Publish update stat task", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: repoDir, WorktreeBranch: "task/publish-update-stat", MergeTargetBranch: "main"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	previousSHA := strings.Repeat("b", 40)
	publishedSHA := strings.Repeat("d", 40)
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 88, PRURL: "https://github.com/openvibely/openvibely/pull/88", PRState: "open", PublishedHeadSHA: previousSHA}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			if req.BaseBranch != "main" || req.Branch != task.WorktreeBranch || req.WorktreePath != repoDir {
				t.Fatalf("unexpected publish request: %#v", req)
			}
			return &GitHubPublishBranchResult{
				HeadSHA:       publishedSHA,
				CreatedCommit: true,
				ParentSHA:     previousSHA,
				CommitStats:   &GitHubPublishedCommitStats{Insertions: 3, FilesChanged: 1, ChangedFiles: []string{"update.go"}},
			}, nil
		},
		getPullRequestFn: func(_ context.Context, _ *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: number, URL: "https://github.com/openvibely/openvibely/pull/88", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: publishedSHA}, nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			t.Fatal("existing open PR should be reused")
			return nil, nil
		},
	}, prRepo).SetTaskCommitStatRepo(statRepo)

	_, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{DiffSummary: "Publish update stats"})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	stats, err := storeEnv.Fixtures.ProducedCommitStats(ctx, project.ID, time.Now().UTC().Add(-time.Minute))
	if err != nil {
		t.Fatalf("list stats: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("stats count = %d, want 1", len(stats))
	}
	stat := stats[0]
	if stat.CommitSHA != publishedSHA || stat.ShortSHA != publishedSHA[:7] || stat.Subject != "Publish update stats" {
		t.Fatalf("unexpected published update stat metadata: %#v", stat)
	}
	if stat.Insertions != 3 || stat.Deletions != 0 || stat.FilesChanged != 1 || stat.ChangedFilesJSON != `["update.go"]` {
		t.Fatalf("unexpected published update stat totals: insertions=%d deletions=%d files=%d changed=%s", stat.Insertions, stat.Deletions, stat.FilesChanged, stat.ChangedFilesJSON)
	}
}

func TestTaskPullRequestServiceOpenForTaskReusesExistingRecord(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Existing PR Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Existing PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/existing"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 22, PRURL: "https://github.com/openvibely/openvibely/pull/22", PRState: "open", NeedsRepublish: true}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	createCalls := 0
	getCalls := 0
	publishCalls := 0
	updateBodyCalls := 0
	updatedBody := ""
	var publishedReq GitHubPublishBranchRequest
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			publishCalls++
			publishedReq = req
			return &GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			getCalls++
			return &GitHubPullRequest{Number: 22, URL: "https://github.com/openvibely/openvibely/pull/22", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		updatePRBodyFn: func(_ context.Context, _ *GitHubRepoRef, number int, body string) error {
			if number != 22 {
				t.Fatalf("unexpected pull request number for body update: %d", number)
			}
			updateBodyCalls++
			updatedBody = body
			return nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			createCalls++
			return nil, fmt.Errorf("should not create")
		},
	}, prRepo)

	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{Body: "Refreshed body"})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if publishedReq.CommitMessage != task.Title {
		t.Fatalf("expected task title for republish, got %q", publishedReq.CommitMessage)
	}
	if !result.ReusedExistingRecord || result.PullRequest.Number != 22 || createCalls != 0 || getCalls != 1 || publishCalls != 1 || updateBodyCalls != 1 || updatedBody != "Refreshed body" || publishedReq.Branch != task.WorktreeBranch {
		t.Fatalf("expected existing PR reuse with branch publish, body refresh, and live verification, result=%#v createCalls=%d getCalls=%d publishCalls=%d updateBodyCalls=%d updatedBody=%q publishedReq=%#v", result, createCalls, getCalls, publishCalls, updateBodyCalls, updatedBody, publishedReq)
	}
	record, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if record == nil || record.PublishedHeadSHA != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || record.NeedsRepublish {
		t.Fatalf("expected existing PR record to store current publication head, got %#v", record)
	}
}

func TestTaskPullRequestServiceOpenForTaskRejectsOldOpenPullRequestHead(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Old Head PR Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Old Head PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/old-head"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 22, PRURL: "https://github.com/openvibely/openvibely/pull/22", PRState: "open", PublishedHeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	createCalls := 0
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			if req.Branch != task.WorktreeBranch {
				t.Fatalf("unexpected publish request: %#v", req)
			}
			return &GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 22, URL: "https://github.com/openvibely/openvibely/pull/22", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}, nil
		},
		findPRFn: func(_ context.Context, _ *GitHubRepoRef, branch string) (*GitHubPullRequest, error) {
			if branch != task.WorktreeBranch {
				t.Fatalf("unexpected branch lookup: %s", branch)
			}
			return &GitHubPullRequest{Number: 22, URL: "https://github.com/openvibely/openvibely/pull/22", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}, nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			createCalls++
			return nil, fmt.Errorf("should not create while GitHub reports an open branch PR")
		},
	}, prRepo)

	_, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{})
	if err == nil || !strings.Contains(err.Error(), "does not match published branch head") {
		t.Fatalf("expected stale head publication error, got %v", err)
	}
	if createCalls != 0 {
		t.Fatalf("did not expect create call, got %d", createCalls)
	}
	record, getErr := prRepo.GetByTaskID(ctx, task.ID)
	if getErr != nil {
		t.Fatalf("GetByTaskID: %v", getErr)
	}
	if record == nil || record.PublishedHeadSHA != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("stale publication row should not be updated on failed verification: %#v", record)
	}
}

func TestTaskPullRequestServiceOpenForTaskReplacesStaleOpenRecordWithOpenPR(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Stale Open PR Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Stale Open PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/stale-open"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 22, PRURL: "https://github.com/openvibely/openvibely/pull/22", PRState: "open"}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	getCalls := 0
	findCalls := 0
	createCalls := 0
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			getCalls++
			return &GitHubPullRequest{Number: 22, URL: "https://github.com/openvibely/openvibely/pull/22", State: "closed", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		findPRFn: func(_ context.Context, _ *GitHubRepoRef, branch string) (*GitHubPullRequest, error) {
			findCalls++
			if branch != task.WorktreeBranch {
				t.Fatalf("unexpected branch lookup: %s", branch)
			}
			return nil, nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			createCalls++
			return &GitHubPullRequest{Number: 33, URL: "https://github.com/openvibely/openvibely/pull/33", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
	}, prRepo)

	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if result.ReusedExistingRecord || !result.Created || result.PullRequest.Number != 33 || getCalls != 1 || findCalls != 1 || createCalls != 1 {
		t.Fatalf("expected stale open record replacement, result=%#v getCalls=%d findCalls=%d createCalls=%d", result, getCalls, findCalls, createCalls)
	}
	record, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if record == nil || record.PRNumber != 33 || record.PRState != "open" {
		t.Fatalf("expected open replacement PR record, got %#v", record)
	}
}

func TestTaskPullRequestServiceOpenForTaskReplacesClosedRecordWithOpenPR(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Closed PR Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Closed PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/closed"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 22, PRURL: "https://github.com/openvibely/openvibely/pull/22", PRState: "closed"}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	publishCalls := 0
	findCalls := 0
	createCalls := 0
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			publishCalls++
			if req.Branch != task.WorktreeBranch {
				t.Fatalf("unexpected publish request: %#v", req)
			}
			return &GitHubPublishBranchResult{HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		findPRFn: func(_ context.Context, _ *GitHubRepoRef, branch string) (*GitHubPullRequest, error) {
			findCalls++
			if branch != task.WorktreeBranch {
				t.Fatalf("unexpected branch lookup: %s", branch)
			}
			return &GitHubPullRequest{Number: 22, URL: "https://github.com/openvibely/openvibely/pull/22", State: "closed"}, nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			createCalls++
			return &GitHubPullRequest{Number: 33, URL: "https://github.com/openvibely/openvibely/pull/33", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
	}, prRepo)

	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if result.ReusedExistingRecord || !result.Created || result.PullRequest.Number != 33 || publishCalls != 1 || findCalls != 1 || createCalls != 1 {
		t.Fatalf("expected closed record replacement, result=%#v publishCalls=%d findCalls=%d createCalls=%d", result, publishCalls, findCalls, createCalls)
	}
	record, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if record == nil || record.PRNumber != 33 || record.PRState != "open" {
		t.Fatalf("expected open replacement PR record, got %#v", record)
	}
}

func TestTaskPullRequestServiceGuardedUpdateTrustsSuccessfulPublication(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Startup PR publication", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Startup PR publication", Prompt: "Continue work", Category: models.CategoryActive, Status: models.StatusRunning, WorktreeBranch: "task/startup-publication"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	previousHead := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	publishedHead := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 1196, PRState: "open", PublishedHeadSHA: previousHead, NeedsRepublish: true}); err != nil {
		t.Fatal(err)
	}
	getCalls := 0
	createCalls := 0
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			getCalls++
			return &GitHubPullRequest{Number: 1196, URL: "https://github.com/openvibely/openvibely/pull/1196", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: previousHead}, nil
		},
		publishBranchFn: func(context.Context, *GitHubRepoRef, GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			return &GitHubPublishBranchResult{HeadSHA: publishedHead}, nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			createCalls++
			return nil, errors.New("must reuse the verified PR")
		},
	}, prRepo)

	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{automatic: true, followupPR: 1196})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if getCalls != 1 {
		t.Fatalf("GetPullRequest calls = %d, want one pre-publication verification", getCalls)
	}
	if createCalls != 0 {
		t.Fatalf("CreatePullRequest calls = %d, want zero", createCalls)
	}
	if result == nil || result.PullRequest == nil || result.PullRequest.HeadSHA != publishedHead {
		t.Fatalf("result = %#v, want published head %s", result, publishedHead)
	}
	recorded, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recorded == nil || recorded.PublishedHeadSHA != publishedHead || recorded.NeedsRepublish {
		t.Fatalf("recorded PR = %#v, want published head without a pending publication", recorded)
	}
}

func TestTaskPullRequestServiceOpenForTaskReusesExistingRecordAndPersistsIssueMetadata(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Existing PR Metadata Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Existing PR Metadata", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/existing-metadata"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 23, PRURL: "https://github.com/openvibely/openvibely/pull/23", PRState: "open"}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	createCalls := 0
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 23, URL: "https://github.com/openvibely/openvibely/pull/23", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			createCalls++
			return nil, fmt.Errorf("should not create")
		},
	}, prRepo)
	issueNumber := 123

	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{
		IssueNumber: &issueNumber,
		IssueURL:    "https://github.com/openvibely/openvibely/issues/123",
	})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if !result.ReusedExistingRecord || result.PullRequest.Number != 23 || createCalls != 0 {
		t.Fatalf("expected existing PR reuse, result=%#v createCalls=%d", result, createCalls)
	}
	if result.Record.IssueNumber == nil || *result.Record.IssueNumber != 123 || result.Record.IssueURL == "" {
		t.Fatalf("expected result record issue metadata, got %#v", result.Record)
	}
	persisted, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if persisted == nil || persisted.IssueNumber == nil || *persisted.IssueNumber != 123 || persisted.IssueURL != "https://github.com/openvibely/openvibely/issues/123" {
		t.Fatalf("expected persisted issue metadata, got %#v", persisted)
	}
}

func TestTaskPullRequestServiceOpenForTaskClearsStaleIssueURLWhenIssueNumberChanges(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Existing PR Stale Issue URL Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Existing PR Stale Issue URL", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/existing-stale-issue-url"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	oldIssueNumber := 123
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 24, PRURL: "https://github.com/openvibely/openvibely/pull/24", PRState: "open", IssueNumber: &oldIssueNumber, IssueURL: "https://github.com/openvibely/openvibely/issues/123"}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 24, URL: "https://github.com/openvibely/openvibely/pull/24", Body: "Existing notes\n\nCloses #123", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		updatePRBodyFn: func(_ context.Context, _ *GitHubRepoRef, _ int, body string) error {
			if body != "Existing notes\n\nCloses https://github.com/openvibely/openvibely/issues/456" {
				t.Fatalf("updated body = %q, want old closing line replaced", body)
			}
			return nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			return nil, fmt.Errorf("should not create")
		},
	}, prRepo)
	newIssueNumber := 456

	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{IssueNumber: &newIssueNumber})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if !result.ReusedExistingRecord || result.PullRequest.Number != 24 {
		t.Fatalf("expected existing PR reuse, got %#v", result)
	}
	if result.PullRequest.Body != "Existing notes\n\nCloses https://github.com/openvibely/openvibely/issues/456" {
		t.Fatalf("result body = %q, want updated body", result.PullRequest.Body)
	}
	if result.Record.IssueNumber == nil || *result.Record.IssueNumber != 456 || result.Record.IssueURL != "" {
		t.Fatalf("expected result record with new issue number and cleared URL, got %#v", result.Record)
	}
	persisted, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if persisted == nil || persisted.IssueNumber == nil || *persisted.IssueNumber != 456 || persisted.IssueURL != "" {
		t.Fatalf("expected persisted issue number with cleared stale URL, got %#v", persisted)
	}
}

func TestTaskPullRequestServiceOpenForTaskClearsStaleIssueNumberWhenIssueURLChanges(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Existing PR Stale Issue Number Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Existing PR Stale Issue Number", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/existing-stale-issue-number"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	oldIssueNumber := 123
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 25, PRURL: "https://github.com/openvibely/openvibely/pull/25", PRState: "open", IssueNumber: &oldIssueNumber, IssueURL: "https://github.com/openvibely/openvibely/issues/123"}); err != nil {
		t.Fatalf("seed PR record: %v", err)
	}
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 25, URL: "https://github.com/openvibely/openvibely/pull/25", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			return nil, fmt.Errorf("should not create")
		},
	}, prRepo)

	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{IssueURL: "https://github.com/openvibely/openvibely/issues/456"})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if !result.ReusedExistingRecord || result.PullRequest.Number != 25 {
		t.Fatalf("expected existing PR reuse, got %#v", result)
	}
	if result.Record.IssueNumber != nil || result.Record.IssueURL != "https://github.com/openvibely/openvibely/issues/456" {
		t.Fatalf("expected result record with new issue URL and cleared number, got %#v", result.Record)
	}
	persisted, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if persisted == nil || persisted.IssueNumber != nil || persisted.IssueURL != "https://github.com/openvibely/openvibely/issues/456" {
		t.Fatalf("expected persisted issue URL with cleared stale number, got %#v", persisted)
	}
}

func TestTaskPullRequestServiceOpenForTaskRecoversAlreadyExistsByFindingPR(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Recovered PR Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Recovered PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/reused"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	findCalls := 0
	updateBodyCalls := 0
	updatedBody := ""
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		findPRFn: func(_ context.Context, _ *GitHubRepoRef, _ string) (*GitHubPullRequest, error) {
			findCalls++
			if findCalls == 1 {
				return nil, nil
			}
			return &GitHubPullRequest{Number: 88, URL: "https://github.com/openvibely/openvibely/pull/88", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			return nil, fmt.Errorf("Validation Failed: pull request already exists for openvibely:task/reused")
		},
		updatePRBodyFn: func(_ context.Context, _ *GitHubRepoRef, number int, body string) error {
			if number != 88 {
				t.Fatalf("unexpected pull request number for body update: %d", number)
			}
			updateBodyCalls++
			updatedBody = body
			return nil
		},
	}, prRepo)

	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{Body: "Refreshed recovered body"})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if result.Created || !result.ReusedRemote || result.PullRequest.Number != 88 || findCalls != 2 || updateBodyCalls != 1 || updatedBody != "Refreshed recovered body" {
		t.Fatalf("expected remote PR recovery and body refresh, result=%#v findCalls=%d updateBodyCalls=%d updatedBody=%q", result, findCalls, updateBodyCalls, updatedBody)
	}
	record, err := prRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if record == nil || record.PRNumber != 88 {
		t.Fatalf("expected recovered PR record, got %#v", record)
	}
}

func TestTaskPullRequestServiceAutomationOperationsUseProjectURLOrLocalGitRemote(t *testing.T) {
	ctx := testOrgContext(t)
	t.Run("open", func(t *testing.T) {
		storeEnv := teststores.New(t)
		projectRepo := storeEnv.Stores.Projects
		taskRepo := storeEnv.Stores.Tasks
		prRepo := storeEnv.Stores.TaskPullRequests
		project := &models.Project{Name: "Automation PR Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
		if err := projectRepo.Create(ctx, project); err != nil {
			t.Fatalf("create project: %v", err)
		}
		task := &models.Task{ProjectID: project.ID, Title: "Automation PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/automation-pr"}
		if err := taskRepo.Create(ctx, task); err != nil {
			t.Fatalf("create Automation task: %v", err)
		}
		var resolvedURL, resolvedPath string
		resolveCalls := 0
		svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
			resolveRepoFn: func(_ context.Context, repoURL, repoPath string) (*GitHubRepoRef, error) {
				resolveCalls++
				resolvedURL, resolvedPath = repoURL, repoPath
				return &GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
			},
		}, prRepo)

		if _, err := svc.OpenForAutomationTask(ctx, project, task, OpenTaskPullRequestOptions{}); err != nil {
			t.Fatalf("OpenForAutomationTask: %v", err)
		}
		if resolvedURL != project.RepoURL || resolvedPath != "" {
			t.Fatalf("Automation repository resolution must use only the explicit URL, got url=%q path=%q", resolvedURL, resolvedPath)
		}

		project.RepoURL = ""
		localRemoteTask := &models.Task{ProjectID: project.ID, Title: "Local remote", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/local-remote"}
		if err := taskRepo.Create(ctx, localRemoteTask); err != nil {
			t.Fatalf("create local-remote Automation task: %v", err)
		}
		if _, err := svc.OpenForAutomationTask(ctx, project, localRemoteTask, OpenTaskPullRequestOptions{}); err != nil {
			t.Fatalf("Automation PR open must use the project local Git remote when repo_url is absent: %v", err)
		}
		if resolvedURL != "" || resolvedPath != project.RepoPath {
			t.Fatalf("Automation repository resolution must fall back to repo_path, got url=%q path=%q", resolvedURL, resolvedPath)
		}

		ordinaryTask := &models.Task{ProjectID: project.ID, Title: "Ordinary PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/ordinary-pr"}
		if err := taskRepo.Create(ctx, ordinaryTask); err != nil {
			t.Fatalf("create ordinary task: %v", err)
		}
		if _, err := svc.OpenForTask(ctx, project, ordinaryTask, OpenTaskPullRequestOptions{}); err != nil {
			t.Fatalf("ordinary OpenForTask must retain repository-path fallback: %v", err)
		}
		if resolvedURL != "" || resolvedPath != project.RepoPath {
			t.Fatalf("ordinary repository resolution must retain repo_path fallback, got url=%q path=%q", resolvedURL, resolvedPath)
		}
	})

	t.Run("replace branch", func(t *testing.T) {
		storeEnv := teststores.New(t)
		projectRepo := storeEnv.Stores.Projects
		taskRepo := storeEnv.Stores.Tasks
		prRepo := storeEnv.Stores.TaskPullRequests
		project := &models.Project{Name: "Automation Replace Project", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
		if err := projectRepo.Create(ctx, project); err != nil {
			t.Fatalf("create project: %v", err)
		}
		task := &models.Task{ProjectID: project.ID, Title: "Replace Automation PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: t.TempDir(), WorktreeBranch: "task/replace"}
		if err := taskRepo.Create(ctx, task); err != nil {
			t.Fatalf("create task: %v", err)
		}
		if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 42, PRURL: "https://github.com/openvibely/openvibely/pull/42", PRState: "open"}); err != nil {
			t.Fatalf("seed PR record: %v", err)
		}
		var resolvedURL, resolvedPath string
		resolveCalls := 0
		svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
			resolveRepoFn: func(_ context.Context, repoURL, repoPath string) (*GitHubRepoRef, error) {
				resolveCalls++
				resolvedURL, resolvedPath = repoURL, repoPath
				return &GitHubRepoRef{Owner: "openvibely", Name: "openvibely", FullName: "openvibely/openvibely", HTMLURL: "https://github.com/openvibely/openvibely"}, nil
			},
			getPullRequestFn: func(_ context.Context, _ *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
				return &GitHubPullRequest{Number: number, State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
			},
		}, prRepo)

		if _, err := svc.ReplaceBranchHeadForAutomationTask(ctx, project, task, strings.Repeat("a", 40)); err != nil {
			t.Fatalf("ReplaceBranchHeadForAutomationTask: %v", err)
		}
		if resolvedURL != project.RepoURL || resolvedPath != "" {
			t.Fatalf("Automation branch replacement must resolve only the explicit URL, got url=%q path=%q", resolvedURL, resolvedPath)
		}

		project.RepoURL = ""
		if _, err := svc.ReplaceBranchHeadForAutomationTask(ctx, project, task, strings.Repeat("a", 40)); err != nil {
			t.Fatalf("Automation branch replacement must use the project local Git remote when repo_url is absent: %v", err)
		}
		if resolvedURL != "" || resolvedPath != project.RepoPath {
			t.Fatalf("Automation branch replacement must fall back to repo_path, got url=%q path=%q", resolvedURL, resolvedPath)
		}

		if _, err := svc.ReplaceBranchHeadForTask(ctx, project, task, strings.Repeat("a", 40)); err != nil {
			t.Fatalf("ordinary ReplaceBranchHeadForTask must retain repository-path fallback: %v", err)
		}
		if resolvedURL != "" || resolvedPath != project.RepoPath {
			t.Fatalf("ordinary replacement resolution must retain repo_path fallback, got url=%q path=%q", resolvedURL, resolvedPath)
		}
	})
}

func TestTaskPullRequestServiceOpenForTaskRequiresWorktreeBranch(t *testing.T) {
	ctx := context.Background()
	storeEnv := teststores.New(t)
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{}, storeEnv.Stores.TaskPullRequests)
	project := &models.Project{ID: "project-1", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	task := &models.Task{ID: "task-1", ProjectID: project.ID, Title: "No Branch"}

	_, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{})
	if err == nil || !strings.Contains(err.Error(), "no worktree branch") {
		t.Fatalf("expected missing branch error, got %v", err)
	}
}

func TestTaskPullRequestServiceOpenForTaskReusedRecordAppliesDefaultIssueBody(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Existing PR Default Body", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Fix reused PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/default-body"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	issueNumber := 123
	if err := prRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 23, PRURL: "https://github.com/openvibely/openvibely/pull/23", PRState: "open", IssueNumber: &issueNumber, IssueURL: "https://github.com/upstream/app/issues/123"}); err != nil {
		t.Fatalf("seed PR: %v", err)
	}
	updatedBody := ""
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 23, URL: "https://github.com/openvibely/openvibely/pull/23", Body: "Existing review notes", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		updatePRBodyFn: func(_ context.Context, _ *GitHubRepoRef, _ int, body string) error { updatedBody = body; return nil },
	}, prRepo)
	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{IssueNumber: &issueNumber})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if updatedBody != "Existing review notes\n\nCloses https://github.com/upstream/app/issues/123" {
		t.Fatalf("updated body = %q, want existing body with closing line", updatedBody)
	}
	if result.PullRequest.Body != updatedBody {
		t.Fatalf("result body = %q, want updated body %q", result.PullRequest.Body, updatedBody)
	}
}

func TestTaskPullRequestServicePreservesRemotePullRequestBodyWhenGeneratingDraft(t *testing.T) {
	ctx := testOrgContext(t)
	stores := teststores.New(t).Stores
	project := &models.Project{Name: "Remote PR", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := stores.Projects.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Create PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/remote"}
	if err := stores.Tasks.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		findPRFn: func(context.Context, *GitHubRepoRef, string) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 24, URL: "https://github.com/openvibely/openvibely/pull/24", Body: "Remote review notes", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		updatePRBodyFn: func(context.Context, *GitHubRepoRef, int, string) error {
			t.Fatal("generated draft must not overwrite a PR discovered on GitHub")
			return nil
		},
	}, stores.TaskPullRequests)
	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{Body: "Generated draft", BodyForCreationOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if !result.ReusedRemote || result.PullRequest.Body != "Remote review notes" {
		t.Fatalf("expected remote PR with original description, got %#v", result)
	}
}

func TestTaskPullRequestServiceOpenForTaskReusedRemoteAppliesDefaultIssueBody(t *testing.T) {
	ctx := testOrgContext(t)
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	prRepo := storeEnv.Stores.TaskPullRequests
	project := &models.Project{Name: "Remote PR Default Body", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Fix remote PR", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/remote-default-body"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	updatedBody := ""
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		findPRFn: func(context.Context, *GitHubRepoRef, string) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 24, URL: "https://github.com/openvibely/openvibely/pull/24", Body: "Remote review notes", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		},
		updatePRBodyFn: func(_ context.Context, _ *GitHubRepoRef, _ int, body string) error { updatedBody = body; return nil },
	}, prRepo)
	issueNumber := 456
	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{IssueNumber: &issueNumber})
	if err != nil {
		t.Fatalf("OpenForTask: %v", err)
	}
	if updatedBody != "Remote review notes\n\nCloses https://github.com/openvibely/openvibely/issues/456" {
		t.Fatalf("updated body = %q, want existing body with closing line", updatedBody)
	}
	if result.PullRequest.Body != updatedBody {
		t.Fatalf("result body = %q, want updated body %q", result.PullRequest.Body, updatedBody)
	}
}

func TestReusedPullRequestBody(t *testing.T) {
	number, previous := 42, 41
	ref := "https://github.com/alice/app/issues/42"
	for _, tt := range []struct {
		name, existing, explicit, want string
		previous                       *int
		ref                            string
		update                         bool
	}{
		{name: "append", existing: "Notes", ref: ref, want: "Notes\n\nCloses " + ref, update: true},
		{name: "qualify legacy reference", existing: "Notes\n\n- Fixes #42.", ref: ref, want: "Notes\n\n- Fixes " + ref + ".", update: true},
		{name: "already qualified", existing: "Notes\n\nCloses " + ref, ref: ref},
		{name: "explicit automation body", explicit: "Summary\n\nCloses #42", ref: ref, want: "Summary\n\nCloses " + ref, update: true},
		{name: "relink", existing: "Notes\n\nCloses #41", previous: &previous, ref: ref, want: "Notes\n\nCloses " + ref, update: true},
		{name: "unknown source", existing: "Notes"},
		{name: "empty body", ref: ref, want: "Summary\n\nCloses " + ref, update: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body, update := reusedPullRequestBody(tt.existing, "Summary\n\nCloses "+ref, tt.previous, OpenTaskPullRequestOptions{IssueNumber: &number, Body: tt.explicit, closingIssueRef: tt.ref})
			if body != tt.want || update != tt.update {
				t.Fatalf("got (%q, %v), want (%q, %v)", body, update, tt.want, tt.update)
			}
		})
	}
}

func TestTaskPullRequestIssueClosingSource(t *testing.T) {
	number := 42
	svc := &TaskPullRequestService{}
	for _, tt := range []struct{ name, source, issueURL, want string }{
		{"fork issue", "https://github.com/alice/app", "", "https://github.com/alice/app/issues/42"},
		{"upstream issue", "https://github.com/alice/app", "https://github.com/company/app/issues/42", "https://github.com/company/app/issues/42"},
		{"unknown source", "", "", ""},
		{"mismatched issue", "https://github.com/alice/app", "https://github.com/company/app/issues/43", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := svc.buildCreatePullRequestRequest(context.Background(), &models.Project{RepoURL: tt.source}, &models.Task{Title: "Fix login", MergeTargetBranch: "main"}, OpenTaskPullRequestOptions{IssueNumber: &number, IssueURL: tt.issueURL}, &GitHubRepoRef{HTMLURL: "https://github.com/company/app"})
			want := "## Summary\n- Fix login"
			if tt.want != "" {
				want += "\n\nCloses " + tt.want
			}
			if req.Body != want {
				t.Fatalf("got %q, want %q", req.Body, want)
			}
		})
	}
}

func TestTaskPullRequestURLOnlyClosingReferences(t *testing.T) {
	const issueURL = "https://github.com/alice/app/issues/42"
	const body = "Fix login.\n\nCloses #42\nFixes #420\nCloses #7"
	const want = "Fix login.\n\nCloses " + issueURL + "\nFixes #420\nCloses #7"
	opts := OpenTaskPullRequestOptions{IssueURL: issueURL, Body: body}
	svc := &TaskPullRequestService{}
	req := svc.buildCreatePullRequestRequest(context.Background(), &models.Project{RepoURL: "https://github.com/alice/app"}, &models.Task{Title: "Fix login", MergeTargetBranch: "main"}, opts, &GitHubRepoRef{HTMLURL: "https://github.com/company/app"})
	if req.Body != want {
		t.Fatalf("new PR body = %q, want %q", req.Body, want)
	}
	opts.closingIssueRef = taskIssueClosingRef(opts, "https://github.com/alice/app")
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("reused explicit=%v", explicit), func(t *testing.T) {
			reuseOpts := opts
			if !explicit {
				reuseOpts.Body = ""
			}
			got, update := reusedPullRequestBody(body, req.Body, nil, reuseOpts)
			if !update || got != want {
				t.Fatalf("reused body = (%q, %v), want (%q, true)", got, update, want)
			}
			reuseOpts.Body = ""
			if _, update := reusedPullRequestBody(got, req.Body, nil, reuseOpts); update {
				t.Fatal("already qualified body should not be updated again")
			}
		})
	}
}

func TestReusedPullRequestBodyURLOnlyRelinking(t *testing.T) {
	const oldURL = "https://github.com/alice/app/issues/42"
	const newURL = "https://github.com/alice/app/issues/43"
	for _, tt := range []struct {
		name, previousURL, nextURL, existing, want string
		update                                     bool
	}{
		{"replace qualified", oldURL, newURL, "Notes\n\nCloses " + oldURL, "Notes\n\nCloses " + newURL, true},
		{"replace shorthand", oldURL, newURL, "Notes\n\n- Fixes #42.", "Notes\n\nCloses " + newURL, true},
		{"preserve unrelated references", oldURL, newURL, "Notes\n\nCloses " + oldURL + "\n\nCloses #7", "Notes\n\nCloses #7\n\nCloses " + newURL, true},
		{"new reference already present", oldURL, newURL, "Notes\n\nCloses " + oldURL + "\n\nCloses " + newURL, "Notes\n\nCloses " + newURL, true},
		{"same number different repository", oldURL, "https://github.com/company/app/issues/42", "Notes\n\nCloses " + oldURL, "Notes\n\nCloses https://github.com/company/app/issues/42", true},
		{"same issue unchanged", oldURL, oldURL, "Notes\n\nCloses " + oldURL, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := OpenTaskPullRequestOptions{IssueURL: tt.nextURL}
			opts.closingIssueRef = taskIssueClosingRef(opts, "")
			opts.previousClosingIssueRef = taskIssueClosingRef(OpenTaskPullRequestOptions{IssueURL: tt.previousURL}, "")
			body, update := reusedPullRequestBody(tt.existing, "Notes\n\nCloses "+tt.nextURL, nil, opts)
			if body != tt.want || update != tt.update {
				t.Fatalf("got (%q, %v), want (%q, %v)", body, update, tt.want, tt.update)
			}
		})
	}
}

func TestTaskPullRequestServiceURLOnlyRelinkUpdatesExistingPR(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	project := &models.Project{Name: "Relink", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	if err := env.Stores.Projects.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Fix login", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/relink", MergeTargetBranch: "main"}
	if err := env.Stores.Tasks.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	const oldURL = "https://github.com/openvibely/openvibely/issues/42"
	const newURL = "https://github.com/openvibely/openvibely/issues/43"
	const prURL = "https://github.com/openvibely/openvibely/pull/23"
	if err := env.Stores.TaskPullRequests.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 23, PRURL: prURL, PRState: "open", IssueURL: oldURL}); err != nil {
		t.Fatal(err)
	}
	updated := ""
	svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 23, URL: prURL, Body: "Notes\n\nCloses " + oldURL, State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: strings.Repeat("a", 40)}, nil
		},
		updatePRBodyFn: func(_ context.Context, _ *GitHubRepoRef, _ int, body string) error { updated = body; return nil },
	}, env.Stores.TaskPullRequests)
	result, err := svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{IssueURL: newURL})
	if err != nil {
		t.Fatal(err)
	}
	if !result.ReusedExistingRecord || updated != "Notes\n\nCloses "+newURL {
		t.Fatalf("unexpected relink result: %+v body=%q", result, updated)
	}
	saved, err := env.Stores.TaskPullRequests.GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.IssueURL != newURL {
		t.Fatalf("saved issue URL = %q", saved.IssueURL)
	}
}

func TestAutomaticPRInterruptedExistingUpdate(t *testing.T) {
	ctx := testOrgContext(t)
	db := teststores.New(t).Stores
	project := &models.Project{Name: "PR update", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
	require.NoError(t, db.Projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Update", Category: models.CategoryActive, Status: models.StatusRunning, WorktreeBranch: "task/update"}
	require.NoError(t, db.Tasks.Create(ctx, task))
	original := strings.Repeat("a", 40)
	remote := original
	require.NoError(t, db.TaskPullRequests.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 42, PRState: "open", PublishedHeadSHA: remote, NeedsRepublish: true}))
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	pushes := 0
	provider := &fakeTaskPullRequestGitHubProvider{
		getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 42, URL: project.RepoURL + "/pull/42", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: remote}, nil
		},
		publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			require.Equal(t, remote, req.ExpectedHeadSHA)
			pushes++
			remote = strings.Repeat("b", 40)
			cancel() // The push succeeded, but the run stopped before PR metadata was saved.
			return &GitHubPublishBranchResult{HeadSHA: remote}, nil
		},
	}
	publish := func(run context.Context) error {
		_, err := NewTaskPullRequestService(provider, db.TaskPullRequests).OpenForAutomationTask(run, project, task, OpenTaskPullRequestOptions{automatic: true, followupPR: 42})
		return err
	}
	require.ErrorIs(t, publish(interrupted), context.Canceled)
	saved, err := db.TaskPullRequests.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, original, saved.PublishedHeadSHA)
	pending, err := db.TaskPullRequests.GetPendingHead(ctx, task.ID, project.RepoURL, task.WorktreeBranch)
	require.NoError(t, err)
	require.Equal(t, remote, pending)
	require.True(t, saved.NeedsRepublish)
	remote = strings.Repeat("c", 40)
	require.ErrorIs(t, publish(ctx), errRemotePRChanged)
	require.Equal(t, 1, pushes)
	remote = pending
	require.NoError(t, publish(ctx))
	pending, err = db.TaskPullRequests.GetPendingHead(ctx, task.ID, project.RepoURL, task.WorktreeBranch)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestManualPullRequestRetryAfterSuccessfulPush(t *testing.T) {
	for _, step := range []string{"fetch", "search", "create", "manual-to-auto", "auto-to-manual"} {
		t.Run(step, func(t *testing.T) {
			ctx := testOrgContext(t)
			db := teststores.New(t).Stores
			project := &models.Project{Name: "Manual retry", RepoPath: t.TempDir(), RepoURL: "https://github.com/openvibely/openvibely"}
			require.NoError(t, db.Projects.Create(ctx, project))
			task := &models.Task{ProjectID: project.ID, Title: "Retry", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreeBranch: "task/retry"}
			require.NoError(t, db.Tasks.Create(ctx, task))
			original := strings.Repeat("a", 40)
			remote := original
			published := strings.Repeat("b", 40)
			require.NoError(t, db.TaskPullRequests.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 22, PRURL: project.RepoURL + "/pull/22", PRState: "open", PublishedHeadSHA: remote}))
			creates := 0
			interrupted := errors.New("interrupted after push")
			fail := true
			svc := NewTaskPullRequestService(&fakeTaskPullRequestGitHubProvider{
				publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
					if req.ExpectedHeadSHA != remote {
						return nil, errRemotePRChanged
					}
					remote = published
					return &GitHubPublishBranchResult{HeadSHA: remote}, nil
				},
				getPullRequestFn: func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
					if fail && step == "fetch" {
						return nil, interrupted
					}
					return &GitHubPullRequest{Number: 22, State: "closed", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: original}, nil
				},
				findPRFn: func(context.Context, *GitHubRepoRef, string) (*GitHubPullRequest, error) {
					if fail && step == "search" {
						return nil, interrupted
					}
					return nil, nil
				},
				createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
					creates++
					if fail {
						return nil, interrupted
					}
					return &GitHubPullRequest{Number: 33, URL: project.RepoURL + "/pull/33", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: published}, nil
				},
			}, db.TaskPullRequests)
			open := func() (*OpenTaskPullRequestResult, error) {
				if (fail && step == "auto-to-manual") || (!fail && step == "manual-to-auto") {
					return svc.OpenForAutomationTask(ctx, project, task, OpenTaskPullRequestOptions{automatic: true, followupPR: 22, Body: "Replacement draft"})
				}
				return svc.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{})
			}
			_, err := open()
			require.ErrorIs(t, err, interrupted)
			fail = false
			record, err := db.TaskPullRequests.GetByTaskID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, 22, record.PRNumber)
			require.Equal(t, original, record.PublishedHeadSHA)
			pending, err := db.TaskPullRequests.GetPendingHead(ctx, task.ID, project.RepoURL, task.WorktreeBranch)
			require.NoError(t, err)
			require.Equal(t, published, pending)
			before := creates

			remote = strings.Repeat("c", 40)
			_, err = open()
			require.ErrorIs(t, err, errRemotePRChanged)
			require.Equal(t, before, creates)

			remote = published
			result, err := open()
			require.NoError(t, err)
			require.Equal(t, 33, result.Record.PRNumber)
			pending, err = db.TaskPullRequests.GetPendingHead(ctx, task.ID, project.RepoURL, task.WorktreeBranch)
			require.NoError(t, err)
			require.Empty(t, pending)
			require.Equal(t, published, result.Record.PublishedHeadSHA)
		})
	}
}

func TestDynamicSwarmManualPullRequestWaitsForWorkerFollowup(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	project := models.Project{Name: "shared", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
	require.NoError(t, env.Projects.Create(ctx, &project))
	lead := models.Task{ProjectID: project.ID, Title: "Lead", Category: models.CategoryActive, Status: models.StatusRunning}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	ws := NewWorktreeService(env.Tasks, env.Projects, env.Settings)
	dir, _, err := ws.SetupWorktree(ctx, &lead, project.RepoPath)
	require.NoError(t, err)
	worker := models.Task{ProjectID: project.ID, Title: "Worker", Category: models.CategoryActive, Status: models.StatusRunning, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, lead.ID, models.StatusCompleted))
	current, err := env.Tasks.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "followup.txt"), []byte("unfinished"), 0644))
	published := 0
	github := &fakeTaskPullRequestGitHubProvider{publishBranchFn: func(context.Context, *GitHubRepoRef, GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
		published++
		return &GitHubPublishBranchResult{HeadSHA: strings.Repeat("a", 40)}, nil
	}}
	svc := NewTaskPullRequestService(github, env.Stores.TaskPullRequests).SetTaskRepo(env.Tasks)
	for _, status := range []models.TaskStatus{models.StatusPending, models.StatusQueued, models.StatusRunning} {
		require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, status))
		_, err := svc.OpenForTask(ctx, &project, current, OpenTaskPullRequestOptions{})
		require.ErrorContains(t, err, "Wait for swarm workers to finish", status)
	}
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	_, err = svc.OpenForTaskValidated(ctx, &project, current, OpenTaskPullRequestOptions{GenerateDraft: func(context.Context, *models.Task, string) (string, string) {
		require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusRunning))
		return "Draft", "Description"
	}}, func() (*models.Project, *models.Task, error) { return &project, current, nil })
	require.ErrorContains(t, err, "Wait for swarm workers to finish")
	require.Zero(t, published)
	require.Equal(t, "?? followup.txt", runGitTest(t, dir, "status", "--porcelain"))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	_, err = svc.OpenForTask(ctx, &project, current, OpenTaskPullRequestOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, published)
}
