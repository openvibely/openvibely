package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestAutomaticGitPublication(t *testing.T) {
	for _, trigger := range []string{models.GitCompletion, models.GitGoal} {
		t.Run(trigger, func(t *testing.T) {
			ctx := context.Background()
			db := teststores.New(t).Stores
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			p := &models.Project{Name: "Auto PR", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
			check(db.Projects.Create(ctx, p))
			task := &models.Task{ProjectID: p.ID, Title: "Publish a change", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2, GitAutoAction: models.GitCreatePR, GitAutoTrigger: trigger, MergeTargetBranch: GetDefaultBranch(p.RepoPath)}
			check(db.Tasks.Create(ctx, task))
			read := func() *models.Task { fresh, err := db.Tasks.GetByID(ctx, task.ID); check(err); return fresh }
			ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
			goals := NewTaskGoalService(db.TaskGoals, db.Tasks, nil)
			ws.SetTaskGoalService(goals)
			dir, branch, err := ws.SetupWorktree(ctx, task, p.RepoPath)
			check(err)
			goal, err := goals.SetGoal(ctx, task.ID, "Check work", GoalOptions{})
			check(err)
			var calls, created int
			var sha string
			github := &fakeGitHubIssueRuntimeProvider{publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, r GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
				require.Equal(t, sha, r.ExpectedHeadSHA, "publisher must guard the last published commit")
				calls++
				if calls == 1 {
					return nil, errors.New("offline")
				}
				sha = strings.TrimSpace(string(runGitTest(t, dir, "rev-parse", "HEAD")))
				return &GitHubPublishBranchResult{HeadSHA: sha}, nil
			}, createPRFn: func(_ context.Context, _ *GitHubRepoRef, r GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
				created++
				if r.Draft || r.Base != task.MergeTargetBranch || r.Head != branch || !strings.Contains(r.Body, "`git diff --check` passed") {
					t.Errorf("unexpected PR %+v", r)
				}
				return &GitHubPullRequest{Number: 1, State: "open", URL: p.RepoURL + "/pull/1", HeadRef: branch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: sha}, nil
			}, getPullRequestFn: func(_ context.Context, _ *GitHubRepoRef, n int) (*GitHubPullRequest, error) {
				return &GitHubPullRequest{Number: n, State: "open", URL: p.RepoURL + "/pull/1", HeadRef: branch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: sha}, nil
			}}
			ws.SetLLMService(&LLMService{githubIssueRuntime: github, taskPullRequestRepo: db.TaskPullRequests})
			status := func(v models.TaskStatus) {
				if v == models.StatusCompleted {
					e := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "test"}
					check(db.Executions.Create(ctx, e))
					check(db.Tasks.CompleteManagedGitRun(ctx, task.ID, e.ID))
					return
				}
				check(db.Tasks.UpdateStatus(ctx, task.ID, v))
			}
			if trigger == models.GitCompletion {
				status(models.StatusCompleted)
				ws.RunCompletedGit(ctx, task.ID, read().GitAutoRun, false)
				if calls != 0 || created != 0 || read().GitAutoRun != "" {
					t.Fatal("empty initial diff should finish without publication")
				}
				status(models.StatusRunning)
			}
			writeAndCommitTestFile(t, dir, "feature.txt", "content", "Add feature")
			check(db.Tasks.UpdateStatus(ctx, task.ID, models.StatusCompleted))
			if read().GitAutoRun != "" {
				t.Fatal("manual status change queued publication")
			}
			status(models.StatusFailed)
			ws.RunCompletedGit(ctx, task.ID, read().GitAutoRun, false)
			status(models.StatusRunning)
			status(models.StatusCompleted)
			if trigger == models.GitGoal {
				ws.RunCompletedGit(ctx, task.ID, read().GitAutoRun, false)
				if calls != 0 {
					t.Fatal("published before goal")
				}
				_, err = goals.MarkAchieved(ctx, task.ID, goal.GoalID, "verified")
				check(err)
			}
			check(ws.ReconcileGoalAutoMerges(ctx))
			failed := read()
			if failed.GitAutoError == "" || calls != 1 {
				t.Fatalf("missing retry, calls=%d token=%s error=%s", calls, failed.GitAutoRun, failed.GitAutoError)
			}
			check(ws.ReconcileGoalAutoMerges(ctx))
			if calls != 1 {
				t.Fatal("repeated failed action")
			}
			ws.RetryGitPublication(ctx, failed)
			ws.RetryGitPublication(ctx, failed)
			if fresh := read(); fresh.GitAutoRun != "" || created != 1 || calls != 2 {
				t.Fatalf("retry failed: %s %d %d", fresh.GitAutoError, created, calls)
			}
			status(models.StatusRunning)
			status(models.StatusCompleted)
			ws.RunCompletedGit(ctx, task.ID, read().GitAutoRun, false)
			if calls != 2 {
				t.Fatal("republished unchanged head")
			}
			status(models.StatusRunning)
			writeAndCommitTestFile(t, dir, "next.txt", "more", "Follow-up")
			followup := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "follow-up", IsFollowup: true}
			check(db.Executions.Create(ctx, followup))
			_, err = db.Tasks.CompleteExecutionSuccess(ctx, followup.ID, "finished", 0, 20)
			check(err)
			if read().GitAutoRun != followup.ID {
				t.Fatal("follow-up did not queue its execution")
			}
			ws.RunCompletedGit(ctx, task.ID, failed.GitAutoRun, false)
			if calls != 2 {
				t.Fatal("stale callback published newer changes")
			}
			published := sha
			sha = strings.Repeat("a", 40)
			ws.RunCompletedGit(ctx, task.ID, read().GitAutoRun, false)
			require.Equal(t, 2, calls)
			require.Equal(t, errRemotePRChanged.Error(), read().GitAutoError)
			sha = published
			ws.RetryGitPublication(ctx, read())
			if calls != 3 || created != 1 || read().GitAutoRun != "" {
				t.Fatalf("failed to reuse PR %d %d %s", calls, created, read().GitAutoError)
			}

			status(models.StatusRunning)
			runGitTest(t, dir, "revert", "--no-edit", "HEAD~2..HEAD")
			runGitTest(t, dir, "diff", "--exit-code", task.MergeTargetBranch+"...HEAD")
			reverted := strings.TrimSpace(string(runGitTest(t, dir, "rev-parse", "HEAD")))
			status(models.StatusCompleted)
			ws.RunCompletedGit(ctx, task.ID, read().GitAutoRun, false)
			if calls != 4 || created != 1 || sha != reverted || read().GitAutoRun != "" {
				t.Fatalf("expected existing PR to receive the revert, pushes=%d PRs=%d head=%s want=%s", calls, created, sha, reverted)
			}
		})
	}
}

func TestAutomaticGitPublicationRechecksManageAfterPush(t *testing.T) {
	ctx := t.Context()
	db := teststores.New(t).Stores
	p := &models.Project{Name: "Auto PR", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
	require.NoError(t, db.Projects.Create(ctx, p))
	org := NewOrganizationService(db.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "auto-pr-user", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, db.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, user.UserID, "maintainer"))
	caller := models.WithPrincipal(ctx, user.Principal)
	worker := NewWorkerService(nil, 1, db.Projects)
	worker.SetRunAuthorization(db.RunIdentities, db.Organizations, db.ProjectAccess, false)
	ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
	ws.SetGitWorker(worker)
	task := &models.Task{ProjectID: p.ID, Title: "Publish", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2, GitAutoAction: models.GitCreatePR, GitAutoTrigger: models.GitCompletion, MergeTargetBranch: GetDefaultBranch(p.RepoPath)}
	require.NoError(t, db.Tasks.Create(caller, task))
	dir, _, err := ws.SetupWorktree(caller, task, p.RepoPath)
	require.NoError(t, err)
	writeAndCommitTestFile(t, dir, "feature.txt", "content", "Add feature")
	e := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "test"}
	require.NoError(t, db.Executions.Create(caller, e))
	require.NoError(t, db.Tasks.CompleteManagedGitRun(caller, task.ID, e.ID))
	pushed, created := false, false
	github := &fakeGitHubIssueRuntimeProvider{
		publishBranchFn: func(context.Context, *GitHubRepoRef, GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			pushed = true
			require.NoError(t, db.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, user.UserID, "editor"))
			return &GitHubPublishBranchResult{HeadSHA: strings.TrimSpace(string(runGitTest(t, dir, "rev-parse", "HEAD")))}, nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			created = true
			return nil, errors.New("unexpected PR creation")
		},
	}
	ws.SetLLMService(&LLMService{githubIssueRuntime: github, taskPullRequestRepo: db.TaskPullRequests})
	ws.RunCompletedGit(ctx, task.ID, e.ID, false)
	fresh, err := db.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.True(t, pushed, fresh.GitAutoError)
	require.False(t, created)
	require.NotEmpty(t, fresh.GitAutoError)
}

func TestAutomaticGitPublicationForAuthenticatedSwarmParent(t *testing.T) {
	ctx := t.Context()
	db := teststores.New(t).Stores
	p := &models.Project{Name: "Swarm Auto PR", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
	require.NoError(t, db.Projects.Create(ctx, p))
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	worker := NewWorkerService(nil, 1, db.Projects)
	worker.SetRunAuthorization(db.RunIdentities, db.Organizations, db.ProjectAccess, false)
	ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
	ws.SetGitWorker(worker)
	cfg, err := (models.SwarmConfig{MergerEnabled: true, Generation: 1, MergedGeneration: 1}).JSON()
	require.NoError(t, err)
	parent := &models.Task{
		ProjectID: p.ID, Title: "Integrated changes", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2,
		SwarmRole: models.SwarmRoleParent, SwarmConfig: cfg, GitAutoAction: models.GitCreatePR, MergeTargetBranch: GetDefaultBranch(p.RepoPath),
	}
	require.NoError(t, db.Tasks.Create(owner, parent))
	dir, branch, err := ws.SetupWorktree(owner, parent, p.RepoPath)
	require.NoError(t, err)
	writeAndCommitTestFile(t, dir, "feature.txt", "content", "Integrate changes")
	sha := strings.TrimSpace(string(runGitTest(t, dir, "rev-parse", "HEAD")))
	// Orchestration can record the result without the parent's principal in context.
	require.NoError(t, db.Executions.UpsertSwarmParentResult(ctx, parent.ID, "merger", "integrated", "diff", 100))
	result, err := db.Executions.GetLatestCompletedByTask(ctx, parent.ID)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NoError(t, db.Tasks.CompleteManagedGitRun(ctx, parent.ID, result.ID))
	created := false
	github := &fakeGitHubIssueRuntimeProvider{
		publishBranchFn: func(context.Context, *GitHubRepoRef, GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			return &GitHubPublishBranchResult{HeadSHA: sha}, nil
		},
		createPRFn: func(ctx context.Context, _ *GitHubRepoRef, _ GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			user, ok := models.PrincipalFromContext(ctx)
			require.True(t, ok)
			require.Equal(t, models.BootstrapUserID, user.UserID)
			created = true
			return &GitHubPullRequest{Number: 1, State: "open", URL: p.RepoURL + "/pull/1", HeadRef: branch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: sha}, nil
		},
	}
	ws.SetLLMService(&LLMService{githubIssueRuntime: github, taskPullRequestRepo: db.TaskPullRequests})
	ws.RunCompletedGit(ctx, parent.ID, "", false)
	fresh, err := db.Tasks.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Empty(t, fresh.GitAutoError)
	require.Empty(t, fresh.GitAutoRun)
	require.True(t, created)
}
