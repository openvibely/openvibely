package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/httpretry"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestAutomaticGitPublication(t *testing.T) {
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	for _, tc := range []struct {
		name, trigger        string
		webhookProjectTarget bool
		useDefaultBranch     bool
	}{
		{name: models.GitCompletion, trigger: models.GitCompletion},
		{name: models.GitGoal, trigger: models.GitGoal},
		{name: "webhook selects project over upstream", trigger: models.GitCompletion, webhookProjectTarget: true},
		{name: "default branch on existing worktree", trigger: models.GitCompletion, useDefaultBranch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trigger := tc.trigger
			ctx := testOrgContext(t)
			db := teststores.New(t).Stores
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			p := &models.Project{Name: "Auto PR", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
			task := &models.Task{Title: "Standalone Bug Finder", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2, GitAutoAction: models.GitCreatePR, GitAutoTrigger: trigger, MergeTargetBranch: GetDefaultBranch(p.RepoPath)}
			if tc.webhookProjectTarget {
				p.AutoPRTargetURL = "https://github.com/maintainer/original"
				task.CreatedVia = models.TaskOriginWebhook
				task.AutoPRTargetURL = new(string)
			}
			check(db.Projects.Create(ctx, p))
			task.ProjectID = p.ID
			check(db.Tasks.Create(ctx, task))
			read := func() *models.Task { fresh, err := db.Tasks.GetByID(ctx, task.ID); check(err); return fresh }
			ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
			goals := NewTaskGoalService(db.TaskGoals, db.Tasks, nil)
			ws.SetTaskGoalService(goals)
			dir, branch, err := ws.SetupWorktree(ctx, task, p.RepoPath)
			check(err)
			// Switching back to Default branch in Details clears the saved target.
			runGitTest(t, p.RepoPath, "branch", "release", "main")
			check(db.Settings.Set(ctx, "worktree_merge_target", "release"))
			wantBase := "main"
			if tc.useDefaultBranch {
				check(db.Tasks.UpdateDetailProperty(ctx, task.ID, "merge_target_branch", ""))
				wantBase = "release"
			}
			goal, err := goals.SetGoal(ctx, task.ID, "Check work", GoalOptions{})
			check(err)
			var calls, created int
			var sha string
			remote := filepath.Join(t.TempDir(), "remote.git")
			runGitTest(t, dir, "init", "--bare", remote)
			require.NoError(t, db.Settings.Set(ctx, GitHubSettingPAT, "ghp_test"))
			publisher := NewGitHubService(db.Settings, "", "", "", "")
			publisher.runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
				if args[0] == "push" {
					args[len(args)-2] = remote
					env = nil
				}
				return defaultRunGit(ctx, dir, env, args...)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				out, err := defaultRunGit(ctx, remote, nil, "rev-parse", "--verify", "refs/heads/"+branch)
				if err != nil {
					w.WriteHeader(http.StatusNotFound)
					io.WriteString(w, `{"message":"Reference does not exist"}`)
					return
				}
				io.WriteString(w, `{"object":{"sha":"`+strings.TrimSpace(string(out))+`"}}`)
			}))
			defer server.Close()
			github := &fakeGitHubIssueRuntimeProvider{publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, r GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
				require.Equal(t, wantBase, r.BaseBranch)
				require.Equal(t, sha, r.ExpectedHeadSHA, "publisher must guard the last published commit")
				require.Equal(t, models.StatusRunning, read().Status)
				calls++
				if calls == 1 {
					return nil, errors.New("offline")
				}
				require.True(t, r.PreserveLocalHistory)
				repo, err := ParseGitHubRepoURL(p.RepoURL)
				check(err)
				repo.APIBaseURL = server.URL
				result, err := publisher.PublishBranch(ctx, &repo, r)
				check(err)
				sha = gitRevParseTest(t, dir, "HEAD")
				require.Equal(t, sha, result.HeadSHA)
				require.Equal(t, sha, gitRevParseTest(t, remote, "refs/heads/"+branch))
				return result, nil
			}, createPRFn: func(_ context.Context, _ *GitHubRepoRef, r GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
				created++
				require.Equal(t, "Add feature", r.Title)
				require.Contains(t, r.Body, "feature.txt")
				require.Contains(t, r.Body, "## Testing")
				if r.Draft || r.Base != wantBase || r.Head != branch || !strings.Contains(r.Body, "`git diff --check` passed") {
					t.Errorf("unexpected PR %+v", r)
				}
				return &GitHubPullRequest{Number: 1, State: "open", URL: p.RepoURL + "/pull/1", HeadRef: branch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: sha}, nil
			}, getPullRequestFn: func(_ context.Context, _ *GitHubRepoRef, n int) (*GitHubPullRequest, error) {
				return &GitHubPullRequest{Number: n, State: "open", URL: p.RepoURL + "/pull/1", HeadRef: branch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: sha}, nil
			}}
			ws.SetLLMService(&LLMService{execRepo: db.Executions, githubIssueRuntime: github, taskPullRequestRepo: db.TaskPullRequests})
			run := func() error {
				check(db.Tasks.UpdateStatus(ctx, task.ID, models.StatusRunning))
				e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "test"}
				check(db.Executions.Create(ctx, e))
				if err := ws.FinalizeGit(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task.ID, e, nil); err != nil {
					check(db.Executions.Complete(ctx, e.ID, models.ExecFailed, "", err.Error(), 0, 1))
					check(db.Tasks.UpdateStatus(ctx, task.ID, models.StatusFailed))
					return err
				}
				_, err := db.Tasks.CompleteExecutionSuccess(ctx, e.ID, "done", 0, 1)
				return err
			}
			if trigger == models.GitCompletion {
				ws.llmSvc.githubIssueRuntime = nil // Empty branches need no publication credentials.
				check(run())
				ws.llmSvc.githubIssueRuntime = github
				require.Zero(t, calls)
			}
			writeAndCommitTestFile(t, dir, "feature.txt", "content", "Add feature")
			check(db.Tasks.UpdateStatus(ctx, task.ID, models.StatusCompleted))
			require.Empty(t, read().GitAutoRun)
			if trigger == models.GitGoal {
				check(run())
				require.Zero(t, calls)
				pending := read().GitAutoRun
				require.NotEmpty(t, pending)
				check(db.Tasks.UpdateStatus(ctx, task.ID, models.StatusRunning))
				require.Empty(t, read().GitAutoRun)
				check(run())
				edited := read()
				require.NotEmpty(t, edited.GitAutoRun)
				require.NotEqual(t, pending, edited.GitAutoRun)
				// A full task save writes status even when only priority changed.
				edited.Priority = 3
				check(db.Tasks.Update(ctx, edited))
				saved := read()
				require.Equal(t, edited.Priority, saved.Priority)
				require.Equal(t, edited.GitAutoRun, saved.GitAutoRun)
				require.Zero(t, calls)
				_, err = goals.MarkAchieved(ctx, task.ID, goal.GoalID, "verified")
				check(err)
				check(ws.ReconcileGoalAutoMerges(persistence.WithServerMaintenance(ctx)))
			} else {
				require.Error(t, run())
			}
			require.Equal(t, models.StatusFailed, read().Status)
			require.NotEmpty(t, read().GitAutoError)
			check(ws.ReconcileGoalAutoMerges(persistence.WithServerMaintenance(ctx)))
			require.Equal(t, 1, calls)
			check(db.Tasks.UpdateStatus(ctx, task.ID, models.StatusRunning))
			e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "test"}
			check(db.Executions.Create(ctx, e))
			check(db.Tasks.BeginGitAction(ctx, task.ID, e.ID, "checkpoint", 1, 20, false))
			check(ws.RecoverGitActions(persistence.WithServerMaintenance(ctx)))
			check(ws.RecoverGitActions(persistence.WithServerMaintenance(ctx)))
			require.Equal(t, models.StatusCompleted, read().Status)
			require.Equal(t, 2, calls)
			require.Equal(t, 1, created)
			check(run())
			require.Equal(t, 2, calls)
			writeAndCommitTestFile(t, dir, "next.txt", "more", "Follow-up")
			published := sha
			sha = strings.Repeat("a", 40)
			require.ErrorIs(t, run(), errRemotePRChanged)
			require.Equal(t, 2, calls)
			require.Equal(t, errRemotePRChanged.Error(), read().GitAutoError)
			sha = published
			check(run())
			require.Equal(t, 3, calls)
			require.Equal(t, 1, created)
			runGitTest(t, dir, "revert", "--no-edit", "HEAD~2..HEAD")
			runGitTest(t, dir, "diff", "--exit-code", wantBase+"...HEAD")
			reverted := strings.TrimSpace(string(runGitTest(t, dir, "rev-parse", "HEAD")))
			check(run())
			if calls != 4 || created != 1 || sha != reverted || read().GitAutoRun != "" {
				t.Fatalf("expected existing PR to receive the revert, pushes=%d PRs=%d head=%s want=%s", calls, created, sha, reverted)
			}
			if tc.useDefaultBranch {
				// Cleaning up the local base must not break a conversation-only follow-up.
				runGitTest(t, p.RepoPath, "branch", "-d", "release")
				check(run())
				require.Equal(t, models.StatusCompleted, read().Status)

				check(db.TaskPullRequests.SetNeedsRepublish(ctx, task.ID, true))
				require.ErrorContains(t, run(), "Check that the target branch exists locally.")
				check(db.TaskPullRequests.SetNeedsRepublish(ctx, task.ID, false))
				writeAndCommitTestFile(t, dir, "another.txt", "more", "Another change")
				require.ErrorContains(t, run(), "Check that the target branch exists locally.")
				require.Equal(t, 4, calls)
				require.Equal(t, 1, created)
			}
		})
	}
}

func TestAutomaticGitPublicationAfterClosedPR(t *testing.T) {
	for _, state := range []string{"closed", "merged", "open", "legacy"} {
		t.Run("recorded_"+state, func(t *testing.T) {
			ctx := testOrgContext(t)
			db := teststores.New(t).Stores
			p := &models.Project{Name: "Follow-up", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
			require.NoError(t, db.Projects.Create(ctx, p))
			task := &models.Task{ProjectID: p.ID, Title: "Follow-up", Category: models.CategoryActive, Status: models.StatusRunning, GitAutoAction: models.GitCreatePR, GitAutoTrigger: models.GitCompletion, MergeTargetBranch: "main"}
			require.NoError(t, db.Tasks.Create(ctx, task))
			ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
			dir, branch, err := ws.SetupWorktree(ctx, task, p.RepoPath)
			require.NoError(t, err)
			old := gitRevParseTest(t, dir, "HEAD")
			legacy := state == "legacy"
			if legacy {
				state = "closed"
				old = strings.Repeat("a", 40)
			}
			require.NoError(t, db.TaskPullRequests.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 1, PRURL: p.RepoURL + "/pull/1", PRState: state, BaseBranch: "main", PublishedHeadSHA: old}))
			writeAndCommitTestFile(t, dir, "report.txt", "new", "Add report")
			head := gitRevParseTest(t, dir, "HEAD")
			remote := old
			pushes, creates := 0, 0
			github := &fakeGitHubIssueRuntimeProvider{
				getPullRequestFn: func(_ context.Context, _ *GitHubRepoRef, n int) (*GitHubPullRequest, error) {
					require.Equal(t, 1, n)
					return &GitHubPullRequest{Number: n, State: "closed", Merged: state == "merged", HeadRef: branch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: old, BaseRef: "main"}, nil
				},
				publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
					pushes++
					require.True(t, req.AllowMissingBranch)
					require.Equal(t, remote, req.ExpectedHeadSHA)
					if legacy && pushes == 1 {
						// API publication reports the old SHA when the trees match.
						return &GitHubPublishBranchResult{HeadSHA: old}, nil
					}
					remote = head
					return &GitHubPublishBranchResult{HeadSHA: head}, nil
				},
				createPRFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
					creates++
					require.Equal(t, "Add report", req.Title)
					require.Contains(t, req.Body, "report.txt")
					if state == "open" && creates == 1 {
						return nil, errors.New("interrupted after push")
					}
					return &GitHubPullRequest{Number: 2, URL: p.RepoURL + "/pull/2", State: "open", HeadRef: branch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: head}, nil
				},
			}
			ws.SetLLMService(&LLMService{execRepo: db.Executions, githubIssueRuntime: github, taskPullRequestRepo: db.TaskPullRequests})
			run := func() error {
				require.NoError(t, db.Tasks.UpdateStatus(ctx, task.ID, models.StatusRunning))
				e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "follow-up"}
				require.NoError(t, db.Executions.Create(ctx, e))
				if err := ws.FinalizeGit(ctx, task.ID, e, nil); err != nil {
					require.NoError(t, db.Executions.Complete(ctx, e.ID, models.ExecFailed, "", err.Error(), 0, 1))
					require.NoError(t, db.Tasks.UpdateStatus(ctx, task.ID, models.StatusFailed))
					return err
				}
				_, err := db.Tasks.CompleteExecutionSuccess(ctx, e.ID, "done", 0, 1)
				return err
			}
			if legacy {
				require.NoError(t, run())
				require.Equal(t, 1, pushes)
				require.Zero(t, creates)
				return
			}
			if state == "open" {
				require.Error(t, run())
				require.Equal(t, 1, creates)
			}
			require.NoError(t, run())
			record, err := db.TaskPullRequests.GetByTaskID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, 2, record.PRNumber)
			require.Equal(t, "open", record.PRState)
			require.False(t, record.NeedsRepublish)
			require.Equal(t, creates, pushes)
			// A conversation-only follow-up after closure must leave the PR closed.
			record.PRState = "closed"
			require.NoError(t, db.TaskPullRequests.Upsert(ctx, record))
			before := creates
			require.NoError(t, run())
			require.Equal(t, before, creates)
			require.Equal(t, before, pushes)
		})
	}
}

func TestAutomaticGitPublicationRechecksEditAfterPush(t *testing.T) {
	ctx := testOrgContext(t)
	db := teststores.New(t).Stores
	p := &models.Project{Name: "Auto PR", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
	require.NoError(t, db.Projects.Create(testOrgContext(t), p))
	org := NewOrganizationService(db.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "auto-pr-user", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, db.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, user.UserID, "editor"))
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

	pushed, created := false, false
	github := &fakeGitHubIssueRuntimeProvider{
		publishBranchFn: func(context.Context, *GitHubRepoRef, GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			pushed = true
			require.NoError(t, db.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, user.UserID, "viewer"))
			return &GitHubPublishBranchResult{HeadSHA: strings.TrimSpace(string(runGitTest(t, dir, "rev-parse", "HEAD")))}, nil
		},
		createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			created = true
			return nil, errors.New("unexpected PR creation")
		},
	}
	ws.SetLLMService(&LLMService{execRepo: db.Executions, githubIssueRuntime: github, taskPullRequestRepo: db.TaskPullRequests})
	const want = "Branch published, but the new commit ID could not be saved locally. OpenVibely denied access. Check that the task runner has Edit permission on this project."
	require.EqualError(t, ws.FinalizeGit(ctx, task.ID, e, nil), want)
	fresh, err := db.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.True(t, pushed, fresh.GitAutoError)
	require.False(t, created)
	require.Equal(t, want, fresh.GitAutoError)
}

func TestAutomaticGitPublicationForAuthenticatedSwarmParent(t *testing.T) {
	ctx := testOrgContext(t)
	db := teststores.New(t).Stores
	p := &models.Project{Name: "Swarm Auto PR", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
	require.NoError(t, db.Projects.Create(testOrgContext(t), p))
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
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
	ws.SetLLMService(&LLMService{execRepo: db.Executions, githubIssueRuntime: github, taskPullRequestRepo: db.TaskPullRequests})
	require.NoError(t, ws.FinalizeGit(ctx, parent.ID, result, nil))
	require.NoError(t, db.Tasks.CompleteManagedGitRun(ctx, parent.ID, result.ID))
	fresh, err := db.Tasks.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Empty(t, fresh.GitAutoError)
	require.Empty(t, fresh.GitAutoRun)
	require.True(t, created)
}

func TestScheduledGitAutoMergeFinalization(t *testing.T) {
	for _, trigger := range []string{models.GitCompletion, models.GitGoal} {
		t.Run(trigger, func(t *testing.T) {
			ctx := testOrgContext(t)
			db := teststores.New(t).Stores
			p := &models.Project{Name: "Scheduled merge", RepoPath: createTestGitRepo(t)}
			require.NoError(t, db.Projects.Create(ctx, p))
			task := &models.Task{ProjectID: p.ID, Title: "Scheduled integration", Category: models.CategoryScheduled, Status: models.StatusRunning, Priority: 2, GitAutoAction: models.GitMerge, GitAutoTrigger: trigger, MergeTargetBranch: GetDefaultBranch(p.RepoPath)}
			require.NoError(t, db.Tasks.Create(ctx, task))
			ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
			goals := NewTaskGoalService(db.TaskGoals, db.Tasks, nil)
			ws.SetTaskGoalService(goals)
			goals.SetGoalAchievedHandler(ws.AutoMergeOnGoalAchieved)
			dir, _, err := ws.SetupWorktree(ctx, task, p.RepoPath)
			require.NoError(t, err)
			writeAndCommitTestFile(t, dir, "scheduled.txt", "change", "Scheduled change")
			goal, err := goals.SetGoal(ctx, task.ID, "Validate", GoalOptions{})
			require.NoError(t, err)
			e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "update"}
			require.NoError(t, db.Executions.Create(ctx, e))
			merges := 0
			ws.SetAutoMergeHandler(func(ctx context.Context, id, _, _ string) {
				current, err := db.Tasks.GetByID(ctx, id)
				require.NoError(t, err)
				require.Equal(t, models.StatusRunning, current.Status)
				merges++
			})
			require.NoError(t, ws.FinalizeGit(ctx, task.ID, e, nil))
			require.NoError(t, db.Executions.Complete(ctx, e.ID, models.ExecCompleted, "done", "", 0, 1))
			require.NoError(t, db.Tasks.CompleteManagedGitRun(ctx, task.ID, e.ID))
			ws.ReconcilePendingGit(ctx, task.ID)
			if trigger == models.GitGoal {
				require.Zero(t, merges)
				_, err = goals.MarkAchieved(ctx, task.ID, goal.GoalID, "checked")
				require.NoError(t, err)
			}
			require.Equal(t, 1, merges)
			current, err := db.Tasks.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.StatusCompleted, current.Status, current.GitAutoError)
			require.Equal(t, models.CategoryScheduled, current.Category)
			require.Equal(t, models.MergeStatusMerged, current.MergeStatus)
			require.Empty(t, current.WorktreePath)
			require.NoDirExists(t, dir)
		})
	}
}

func TestAutomaticGitPublicationInterruptedFirstPR(t *testing.T) {
	ctx := testOrgContext(t)
	db := teststores.New(t).Stores
	p := &models.Project{Name: "Interrupted PR", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
	require.NoError(t, db.Projects.Create(ctx, p))
	task := &models.Task{ProjectID: p.ID, Title: "Publish", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2, GitAutoAction: models.GitCreatePR, MergeTargetBranch: GetDefaultBranch(p.RepoPath)}
	require.NoError(t, db.Tasks.Create(ctx, task))
	ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
	dir, branch, err := ws.SetupWorktree(ctx, task, p.RepoPath)
	require.NoError(t, err)
	writeAndCommitTestFile(t, dir, "change.txt", "change", "Add change")
	pushed := strings.Repeat("a", 40)
	remote := ""
	pushes, creates := 0, 0
	provider := &fakeGitHubIssueRuntimeProvider{
		publishBranchFn: func(_ context.Context, _ *GitHubRepoRef, r GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			require.Equal(t, r.ExpectedHeadSHA == "", r.RequireNewBranch)
			if r.RequireNewBranch && remote != "" {
				return nil, errRemoteBranchExists
			}
			if remote != "" {
				require.Equal(t, pushed, r.ExpectedHeadSHA)
			}
			if r.ExpectedHeadSHA != "" && r.ExpectedHeadSHA != remote {
				return nil, errRemotePRChanged
			}
			pushes++
			remote = pushed
			return &GitHubPublishBranchResult{HeadSHA: pushed}, nil
		}, createPRFn: func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			creates++
			if creates == 1 {
				return nil, &httpretry.ResponseError{StatusCode: 403, Err: errors.New("sensitive provider response")}
			}
			return &GitHubPullRequest{Number: 7, State: "open", URL: p.RepoURL + "/pull/7", HeadRef: branch, HeadRepoFullName: "openvibely/openvibely", HeadSHA: remote}, nil
		}}
	run := func() error {
		ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
		ws.SetLLMService(&LLMService{execRepo: db.Executions, githubIssueRuntime: provider, taskPullRequestRepo: db.TaskPullRequests})
		require.NoError(t, db.Tasks.UpdateStatus(ctx, task.ID, models.StatusRunning))
		e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "publish"}
		require.NoError(t, db.Executions.Create(ctx, e))
		if err := ws.FinalizeGit(ctx, task.ID, e, nil); err != nil {
			require.NoError(t, db.Executions.Complete(ctx, e.ID, models.ExecFailed, "", err.Error(), 0, 1))
			require.NoError(t, db.Tasks.UpdateStatus(ctx, task.ID, models.StatusFailed))
			return err
		}
		_, err := db.Tasks.CompleteExecutionSuccess(ctx, e.ID, "done", 0, 1)
		return err
	}
	remote = strings.Repeat("c", 40)
	require.ErrorIs(t, run(), errRemoteBranchExists)
	failed, err := db.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusFailed, failed.Status)
	require.Equal(t, errRemoteBranchExists.Error(), failed.GitAutoError)
	require.Zero(t, pushes)
	require.Zero(t, creates)
	remote = ""
	const want = "Branch published, but PR creation failed. GitHub returned HTTP 403. Check repository permissions for the connected GitHub account or app."
	require.EqualError(t, run(), want)
	failed, err = db.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, want, failed.GitAutoError)
	require.Equal(t, 1, creates)
	record, err := db.TaskPullRequests.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, record)
	remote = strings.Repeat("b", 40)
	require.ErrorIs(t, run(), errRemotePRChanged)
	require.Equal(t, 1, pushes)
	require.Equal(t, 1, creates)
	remote = pushed
	require.NoError(t, run())
	require.Equal(t, 2, creates)
	record, err = db.TaskPullRequests.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, pushed, record.PublishedHeadSHA)
	pending, err := db.TaskPullRequests.GetPendingHead(ctx, task.ID, record.HeadRepoURL, branch)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestAutoMergeRestartBeforeTaskCompletion(t *testing.T) {
	ctx := testOrgContext(t)
	db := teststores.New(t).Stores
	p := &models.Project{Name: "Restart", RepoPath: createTestGitRepo(t)}
	require.NoError(t, db.Projects.Create(ctx, p))
	task := &models.Task{ProjectID: p.ID, Title: "Merge before restart", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2, GitAutoAction: models.GitMerge, MergeTargetBranch: GetDefaultBranch(p.RepoPath)}
	require.NoError(t, db.Tasks.Create(ctx, task))
	ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
	dir, _, err := ws.SetupWorktree(ctx, task, p.RepoPath)
	require.NoError(t, err)
	writeAndCommitTestFile(t, dir, "change.txt", "content", "change")
	e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "update"}
	require.NoError(t, db.Executions.Create(ctx, e))
	require.NoError(t, ws.FinalizeGit(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task.ID, e, nil))
	current, err := db.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusRunning, current.Status)
	require.Equal(t, models.MergeStatusMerged, current.MergeStatus)
	require.Equal(t, e.ID, current.GitAutoRun)
	require.DirExists(t, dir)
	head := gitRevParseTest(t, p.RepoPath, "HEAD")

	// Simulate restart before the worker saves either completion record.
	ws = NewWorktreeService(db.Tasks, db.Projects, db.Settings)
	ws.SetLLMService(&LLMService{execRepo: db.Executions})
	require.NoError(t, ws.RecoverGitActions(persistence.WithServerMaintenance(ctx)))
	current, err = db.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCompleted, current.Status, current.GitAutoError)
	require.Empty(t, current.GitAutoRun)
	require.Empty(t, current.WorktreePath)
	require.NoDirExists(t, dir)
	require.Equal(t, head, gitRevParseTest(t, p.RepoPath, "HEAD"))
	exec, err := db.Executions.GetByID(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecCompleted, exec.Status)
}

func TestAutoPRRestartAfterExecutionFailure(t *testing.T) {
	ctx := testOrgContext(t)
	db := teststores.New(t).Stores
	p := &models.Project{Name: "Restart", RepoPath: createTestGitRepo(t)}
	require.NoError(t, db.Projects.Create(ctx, p))
	task := &models.Task{ProjectID: p.ID, Title: "Interrupted publication", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2, GitAutoAction: models.GitCreatePR}
	require.NoError(t, db.Tasks.Create(ctx, task))
	ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
	_, _, err := ws.SetupWorktree(ctx, task, p.RepoPath)
	require.NoError(t, err)
	e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "update"}
	require.NoError(t, db.Executions.Create(ctx, e))
	const reason = "GitHub publication failed"
	require.NoError(t, db.Tasks.BeginGitAction(ctx, task.ID, e.ID, "", 0, 1, false))
	require.NoError(t, db.Tasks.FinishGitPublication(ctx, task.ID, e.ID, reason))
	require.NoError(t, db.Executions.Complete(ctx, e.ID, models.ExecFailed, "", reason, 0, 1))

	// Restart after the execution failed but before the task status was saved.
	ws.SetLLMService(&LLMService{execRepo: db.Executions})
	require.NoError(t, ws.RecoverGitActions(persistence.WithServerMaintenance(ctx)))
	_, err = db.Tasks.ResetOrphanedRunning(ctx)
	require.NoError(t, err)
	current, err := db.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusFailed, current.Status)
	require.Equal(t, models.CategoryCompleted, current.Category)
	require.Equal(t, reason, current.GitAutoError)
	require.Empty(t, current.GitAutoRun)
	exec, err := db.Executions.GetByID(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecFailed, exec.Status)
	require.Equal(t, reason, exec.ErrorMessage)
}

func TestDeferredGitReportsRevokedEditPermission(t *testing.T) {
	ctx := testOrgContext(t)
	db := teststores.New(t).Stores
	p := &models.Project{Name: "Deferred Git", RepoPath: createTestGitRepo(t)}
	require.NoError(t, db.Projects.Create(testOrgContext(t), p))
	org := NewOrganizationService(db.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "deferred-user", "long-password-value", "")
	require.NoError(t, err)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	caller := models.WithPrincipal(ctx, user.Principal)
	worker := NewWorkerService(nil, 1, db.Projects)
	worker.SetRunAuthorization(db.RunIdentities, db.Organizations, db.ProjectAccess, false)
	ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
	ws.SetGitWorker(worker)
	goals := NewTaskGoalService(db.TaskGoals, db.Tasks, nil)
	goals.SetProjectAuthorization(NewProjectAccessService(db.ProjectAccess), false)
	ws.SetTaskGoalService(goals)
	goals.SetGoalAchievedHandler(ws.AutoMergeOnGoalAchieved)
	for _, action := range []string{models.GitCreatePR, models.GitMerge} {
		t.Run(action, func(t *testing.T) {
			require.NoError(t, db.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, user.UserID, "editor"))
			task := &models.Task{ProjectID: p.ID, Title: action, Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2, GitAutoAction: action, GitAutoTrigger: models.GitGoal}
			require.NoError(t, db.Tasks.Create(caller, task))
			_, _, err := ws.SetupWorktree(caller, task, p.RepoPath)
			require.NoError(t, err)
			goal, err := goals.SetGoal(owner, task.ID, "Check work", GoalOptions{})
			require.NoError(t, err)
			e := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "test"}
			require.NoError(t, db.Executions.Create(caller, e))
			require.NoError(t, db.Tasks.CompleteManagedGitRun(caller, task.ID, e.ID))
			require.NoError(t, db.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, user.UserID, "viewer"))
			require.NoError(t, ws.ReconcileGoalAutoMerges(persistence.WithServerMaintenance(ctx)))
			pending, err := db.Tasks.GetByID(owner, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.StatusCompleted, pending.Status)
			require.Equal(t, e.ID, pending.GitAutoRun)
			_, err = goals.MarkAchieved(owner, task.ID, goal.GoalID, "verified")
			require.NoError(t, err)
			failed, err := db.Tasks.GetByID(owner, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.StatusFailed, failed.Status)
			require.Contains(t, failed.GitAutoError, "Edit permission")
			require.Empty(t, failed.GitAutoRun)
		})
	}
}

func TestGitPublicationError(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{context.Canceled, "The operation was canceled."},
		{context.DeadlineExceeded, "The operation timed out."},
		{&httpretry.ResponseError{StatusCode: 422, Err: errors.New("No commits between private-base and private-branch")}, "GitHub returned HTTP 422. GitHub found no commits between the base and task branches."},
		{&httpretry.ResponseError{StatusCode: 401, Err: errors.New("private credentials")}, "GitHub returned HTTP 401. Reconnect GitHub to refresh your credentials."},
		{errors.New("private details"), ""},
	} {
		err := &gitPublicationError{message: "Branch published, but PR creation failed.", cause: tc.cause}
		require.EqualError(t, err, strings.TrimSpace(err.message+" "+tc.want))
		require.ErrorIs(t, err, tc.cause)
	}
}

func TestAutomaticGitPublicationStepErrors(t *testing.T) {
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	ctx := testOrgContext(t)
	db := teststores.New(t).Stores
	require.NoError(t, db.Settings.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT))
	require.NoError(t, db.Settings.Set(ctx, GitHubSettingPAT, "ghp_private_token"))
	project := &models.Project{Name: "Publish", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
	require.NoError(t, db.Projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Publish", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2, WorktreeBranch: "task/publish", WorktreePath: project.RepoPath}
	require.NoError(t, db.Tasks.Create(ctx, task))
	runGitTest(t, project.RepoPath, "checkout", "-b", task.WorktreeBranch)
	// Exercise the snapshot API failure messages with an uncommitted edit.
	require.NoError(t, os.WriteFile(filepath.Join(project.RepoPath, "private-file.txt"), []byte("content"), 0600))
	// Small text edits go directly into the tree. Include a binary edit so
	// the upload error case still exercises POST /git/blobs.
	require.NoError(t, os.WriteFile(filepath.Join(project.RepoPath, "private-file.bin"), []byte{0, 1, 2}, 0600))
	const baseSHA = "1111111111111111111111111111111111111111"
	const missing = ` GitHub returned HTTP 404. The resource is missing or inaccessible to the GitHub connection.`
	const denied = ` GitHub returned HTTP 403. Check repository permissions for the connected GitHub account or app.`
	for _, tc := range []struct {
		request string
		status  int
		want    string
	}{
		{"GET ref/heads/main", 404, `Could not look up base branch "main" in "openvibely/openvibely".` + missing},
		{"GET ref/heads/task/publish", 403, `Could not look up task branch "task/publish" in "openvibely/openvibely".` + denied},
		{"GET commits/" + baseSHA, 404, `Could not read the remote commit for base branch "main" in "openvibely/openvibely".` + missing},
		{"POST blobs", 404, `Could not upload file contents for branch "task/publish" in "openvibely/openvibely".` + missing},
		{"POST trees", 404, `Could not create the Git tree for branch "task/publish" in "openvibely/openvibely".` + missing},
		{"POST commits", 404, `Could not create the Git commit for branch "task/publish" in "openvibely/openvibely".` + missing},
		{"POST refs", 404, `Could not create branch "task/publish" in "openvibely/openvibely".` + missing},
		{"PATCH refs/heads/task/publish", 403, `Could not update branch "task/publish" in "openvibely/openvibely".` + denied},
	} {
		t.Run(tc.request, func(t *testing.T) {
			update := strings.HasPrefix(tc.request, "PATCH")
			if update {
				require.NoError(t, db.TaskPullRequests.SavePendingHead(ctx, task.ID, project.RepoURL, task.WorktreeBranch, baseSHA))
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				step := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/repos/openvibely/openvibely/git/")
				if step == tc.request {
					w.WriteHeader(tc.status)
					io.WriteString(w, `{"message":"sensitive provider response ghp_private_token"}`)
					return
				}
				switch step {
				case "GET ref/heads/main", "GET ref/heads/task/publish":
					if step == "GET ref/heads/task/publish" && !update {
						w.WriteHeader(404)
						return
					}
					io.WriteString(w, `{"object":{"sha":"`+baseSHA+`"}}`)
				case "GET commits/" + baseSHA:
					io.WriteString(w, `{"tree":{"sha":"base-tree"}}`)
				case "POST blobs", "POST trees", "POST commits":
					io.WriteString(w, `{"sha":"new-object"}`)
				default:
					t.Errorf("unexpected request %s", step)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			github := NewGitHubService(db.Settings, "", "", "", "")
			github.runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
				require.NotEqual(t, "push", args[0], "dirty edits must stay on the snapshot path")
				return defaultRunGit(ctx, dir, env, args...)
			}
			provider := &fakeGitHubIssueRuntimeProvider{publishBranchFn: func(ctx context.Context, repo *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
				repo.APIBaseURL = server.URL
				return github.PublishBranch(ctx, repo, req)
			}}
			_, err := NewTaskPullRequestService(provider, db.TaskPullRequests).openForTask(ctx, project, task, OpenTaskPullRequestOptions{Base: "main", automatic: true})
			require.EqualError(t, err, tc.want)
			var response *httpretry.ResponseError
			require.ErrorAs(t, err, &response)
			require.Equal(t, tc.status, response.StatusCode)
		})
	}
}

type upstreamAutoPRProvider struct {
	*fakeGitHubIssueRuntimeProvider
	parent              *GitHubRepoRef
	baseErr             error
	checkedBase, lookup string
	openPR              *GitHubPullRequest
}

func (p *upstreamAutoPRProvider) RepositoryOptions(context.Context, *GitHubRepoRef) (*GitHubRepositoryOptions, error) {
	return &GitHubRepositoryOptions{Parent: p.parent}, nil
}

func (p *upstreamAutoPRProvider) ValidatePullRequestBase(_ context.Context, target *GitHubRepoRef, base string) error {
	p.checkedBase = target.FullName + ":" + base
	return p.baseErr
}

func (p *upstreamAutoPRProvider) FindPullRequestForTarget(_ context.Context, target *GitHubRepoRef, head, headRepo, base string) (*GitHubPullRequest, error) {
	p.lookup = strings.Join([]string{target.FullName, head, headRepo, base}, " ")
	if p.openPR != nil && p.openPR.BaseRef == base && strings.HasPrefix(p.openPR.URL, target.HTMLURL+"/pull/") {
		return p.openPR, nil
	}
	return nil, nil
}

func TestAutoPRReplacementValidatesConfiguredUpstream(t *testing.T) {
	ctx := testOrgContext(t)
	db := teststores.New(t).Stores
	project := &models.Project{Name: "Fork", RepoPath: t.TempDir(), RepoURL: "https://github.com/contributor/fork"}
	require.NoError(t, db.Projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Fix issue", Category: models.CategoryActive, Status: models.StatusRunning, WorktreeBranch: "task/fix"}
	require.NoError(t, db.Tasks.Create(ctx, task))
	fork, err := ParseGitHubRepoURL(project.RepoURL)
	require.NoError(t, err)
	parent, err := ParseGitHubRepoURL("https://github.com/team/original")
	require.NoError(t, err)
	closed := GitHubPullRequest{Number: 77, URL: parent.HTMLURL + "/pull/77", State: "closed", HeadRef: task.WorktreeBranch, HeadRepoFullName: fork.FullName, HeadSHA: strings.Repeat("a", 40), BaseRef: "release"}
	require.NoError(t, db.TaskPullRequests.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: closed.Number, PRURL: closed.URL, HeadRepoURL: fork.HTMLURL, PublishedHeadSHA: closed.HeadSHA, BaseBranch: closed.BaseRef}))
	pushes := 0
	github := &upstreamAutoPRProvider{fakeGitHubIssueRuntimeProvider: &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) { return &fork, nil },
		getPullRequestFn: func(_ context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
			require.Equal(t, parent.FullName, repo.FullName)
			require.Equal(t, closed.Number, number)
			return &closed, nil
		},
		publishBranchFn: func(_ context.Context, repo *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			pushes++
			require.Equal(t, fork.FullName, repo.FullName)
			require.Equal(t, closed.HeadSHA, req.ExpectedHeadSHA)
			return &GitHubPublishBranchResult{HeadSHA: strings.Repeat("b", 40)}, nil
		},
		createPRFn: func(_ context.Context, repo *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			require.Equal(t, parent.FullName, repo.FullName)
			require.Equal(t, closed.BaseRef, req.Base)
			return &GitHubPullRequest{Number: 78, URL: parent.HTMLURL + "/pull/78", State: "open", HeadRef: task.WorktreeBranch, HeadRepoFullName: fork.FullName, HeadSHA: strings.Repeat("b", 40), BaseRef: req.Base}, nil
		},
	}}
	svc := NewTaskPullRequestService(github, db.TaskPullRequests)
	replace := func() error {
		_, err := svc.OpenForAutomationTask(ctx, project, task, OpenTaskPullRequestOptions{automatic: true, TargetRepoURL: parent.HTMLURL, Base: closed.BaseRef, Body: "Replacement draft"})
		return err
	}
	require.ErrorContains(t, replace(), "upstream parent")
	github.parent = &parent
	github.baseErr = errors.New("unknown branch")
	require.ErrorContains(t, replace(), "target branch")
	require.Equal(t, "team/original:release", github.checkedBase)
	require.Zero(t, pushes)
	github.baseErr = nil
	require.NoError(t, replace())
	require.Equal(t, 1, pushes)
}

func TestAutoPRTargetsVerifiedUpstream(t *testing.T) {
	t.Run("project default", func(t *testing.T) { testUpstreamPRPublication(t, false) })
	t.Run("webhook override", func(t *testing.T) { testUpstreamPRPublication(t, true) })
}

func testUpstreamPRPublication(t *testing.T, webhook bool) {
	ctx := testOrgContext(t)
	db := teststores.New(t).Stores
	p := &models.Project{Name: "Fork", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/contributor/fork", AutoPRTargetURL: "https://github.com/maintainer/original"}
	require.NoError(t, db.Projects.Create(ctx, p))
	task := &models.Task{ProjectID: p.ID, Title: "Fix login", Category: models.CategoryActive, Status: models.StatusRunning, GitAutoAction: models.GitCreatePR, GitAutoTrigger: models.GitCompletion, MergeTargetBranch: "main"}
	if webhook {
		task.CreatedVia = models.TaskOriginWebhook
		target := p.AutoPRTargetURL
		task.AutoPRTargetURL = &target
		p.AutoPRTargetURL = ""
		require.NoError(t, db.Projects.UpdateSettings(ctx, p))
	}
	require.NoError(t, db.Tasks.Create(ctx, task))
	ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
	dir, branch, err := ws.SetupWorktree(ctx, task, p.RepoPath)
	require.NoError(t, err)
	writeAndCommitTestFile(t, dir, "login.txt", "test", "Fix login")
	parent, err := ParseGitHubRepoURL("https://github.com/maintainer/original")
	require.NoError(t, err)
	pull := GitHubPullRequest{HeadRef: branch, HeadRepoFullName: "contributor/fork", BaseRef: "main"}
	pushes, creates := 0, 0
	var forkPR GitHubPullRequest
	wantFork := false
	github := &upstreamAutoPRProvider{fakeGitHubIssueRuntimeProvider: &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(_ context.Context, raw, path string) (*GitHubRepoRef, error) {
			require.Equal(t, p.RepoURL, raw)
			repo, err := ParseGitHubRepoURL(raw)
			return &repo, err
		},
		publishBranchFn: func(_ context.Context, repo *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			pushes++
			require.Equal(t, p.RepoURL, repo.HTMLURL)
			require.Equal(t, branch, req.Branch)
			require.True(t, req.PreserveLocalHistory)
			require.Equal(t, wantFork, req.AllowSnapshot)
			require.Equal(t, pull.HeadSHA, req.ExpectedHeadSHA)
			pull.HeadSHA = gitRevParseTest(t, dir, "HEAD")
			return &GitHubPublishBranchResult{HeadSHA: pull.HeadSHA}, nil
		},
		createPRFn: func(_ context.Context, repo *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			creates++
			if wantFork {
				require.Equal(t, p.RepoURL, repo.HTMLURL)
				require.Equal(t, branch, req.Head)
				forkPR = GitHubPullRequest{Number: 11 + creates, State: "open", URL: fmt.Sprintf("%s/pull/%d", p.RepoURL, 11+creates), HeadRef: branch, HeadRepoFullName: "contributor/fork", BaseRef: req.Base, HeadSHA: pull.HeadSHA}
				return &forkPR, nil
			}
			require.Equal(t, parent.HTMLURL, repo.HTMLURL)
			require.Equal(t, p.ID, repo.ProjectID)
			require.Equal(t, "contributor:"+branch, req.Head)
			require.Equal(t, "fork", req.HeadRepo)
			require.Equal(t, "main", req.Base)
			pull.Number = 11 + creates
			pull.BaseRef = req.Base
			pull.URL = fmt.Sprintf("%s/pull/%d", parent.HTMLURL, pull.Number)
			pull.State = "open"
			return &pull, nil
		},
		getPullRequestFn: func(_ context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
			require.Equal(t, parent.HTMLURL, repo.HTMLURL)
			require.Equal(t, pull.Number, number)
			return &pull, nil
		},
	}}
	ws.SetLLMService(&LLMService{execRepo: db.Executions, githubIssueRuntime: github, taskPullRequestRepo: db.TaskPullRequests})
	run := func() error {
		t.Helper()
		require.NoError(t, db.Tasks.UpdateStatus(ctx, task.ID, models.StatusRunning))
		e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "test"}
		require.NoError(t, db.Executions.Create(ctx, e))
		if err := ws.FinalizeGit(ctx, task.ID, e, nil); err != nil {
			require.NoError(t, db.Executions.Complete(ctx, e.ID, models.ExecFailed, "", err.Error(), 0, 1))
			require.NoError(t, db.Tasks.UpdateStatus(ctx, task.ID, models.StatusFailed))
			return err
		}
		_, err := db.Tasks.CompleteExecutionSuccess(ctx, e.ID, "done", 0, 1)
		return err
	}
	// First publication and replacement must both validate before pushing.
	for _, prior := range []int{0, 1} {
		if prior == 1 {
			// A GitHub retarget blocks updates while open. Once closed, the
			// replacement must validate and use the configured main branch.
			pull.BaseRef = "release"
			writeAndCommitTestFile(t, dir, "replacement.txt", "change", "After retarget")
			require.ErrorContains(t, run(), "now targets a different branch")
			require.Equal(t, prior, pushes)
			pull.State = "closed"
		}
		github.parent = nil
		require.ErrorContains(t, run(), "upstream parent")
		github.parent = &parent
		github.checkedBase = ""
		github.baseErr = errors.New("unknown branch")
		require.ErrorContains(t, run(), "target branch")
		require.Equal(t, "maintainer/original:main", github.checkedBase)
		require.Equal(t, prior, pushes)
		require.Equal(t, prior, creates)
		github.baseErr = nil
		require.NoError(t, run())
		require.Equal(t, prior+1, pushes)
		require.Equal(t, prior+1, creates)
	}
	require.Equal(t, "maintainer/original contributor:"+branch+" contributor/fork main", github.lookup)
	record, err := db.TaskPullRequests.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, pull.URL, record.PRURL)
	require.Equal(t, p.RepoURL, record.HeadRepoURL)
	// An explicit manual publication can use a different repository and branch
	// without modifying the automatic target, even with an identical head.
	wantFork = true
	current, err := db.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	result, err := NewTaskPullRequestService(github, db.TaskPullRequests).OpenForTask(ctx, p, current, OpenTaskPullRequestOptions{TargetRepoURL: p.RepoURL, Base: "release"})
	require.NoError(t, err)
	require.True(t, result.Created)
	require.Equal(t, "release", forkPR.BaseRef)
	require.Equal(t, "open", pull.State)
	github.openPR = &pull
	wantFork = false
	writeAndCommitTestFile(t, dir, "followup.txt", "more", "Add coverage")
	require.NoError(t, run())
	require.Equal(t, "maintainer/original contributor:"+branch+" contributor/fork main", github.lookup)
	require.Equal(t, 4, pushes)
	require.Equal(t, 3, creates)
	record, err = db.TaskPullRequests.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, forkPR.URL, record.PRURL, "reusing an older PR must not move View PR")
	require.Equal(t, pull.HeadSHA, record.PublishedHeadSHA)

	// A conversation-only follow-up after upstream closure needs no replacement.
	github.openPR = nil
	require.NoError(t, run())
	require.Equal(t, 4, pushes)
	require.Equal(t, 3, creates)

	// The latest link is still the fork PR. A full revert has no remaining
	// diff to draft, but its commits still belong on the shared PR branch.
	runGitTest(t, dir, "revert", "--no-edit", "main..HEAD")
	runGitTest(t, dir, "diff", "--exit-code", "main...HEAD")
	reverted := gitRevParseTest(t, dir, "HEAD")
	require.NotEqual(t, pull.HeadSHA, reverted)
	require.NoError(t, run())
	require.Equal(t, 4, pushes, "an empty diff must not open a new PR")
	require.Equal(t, 3, creates)
	diverged := pull
	diverged.HeadSHA = strings.Repeat("a", 40)
	github.openPR = &diverged
	require.ErrorIs(t, run(), errRemotePRChanged)
	require.Equal(t, 4, pushes)
	github.openPR = &pull
	require.NoError(t, run())
	require.Equal(t, 5, pushes)
	require.Equal(t, reverted, pull.HeadSHA)
	require.Equal(t, 3, creates)
	record, err = db.TaskPullRequests.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, forkPR.URL, record.PRURL)
	require.Equal(t, reverted, record.PublishedHeadSHA)
	require.NoError(t, run())
	require.Equal(t, 5, pushes, "the same revert must not be pushed twice")

	// An inherited default follows project edits. A webhook override remains pinned.
	p.AutoPRTargetURL = ""
	require.NoError(t, db.Projects.UpdateSettings(ctx, p))
	wantFork = !webhook
	writeAndCommitTestFile(t, dir, "extra.txt", "extra", "Additional coverage")
	require.NoError(t, run())
	if webhook {
		require.Equal(t, 3, creates)
		require.Equal(t, "maintainer/original contributor:"+branch+" contributor/fork main", github.lookup)
	} else {
		require.Equal(t, 4, creates)
		require.Equal(t, "contributor/fork "+branch+" contributor/fork main", github.lookup)
	}
}
