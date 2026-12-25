package service

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/pkg/gitidentity"
	"github.com/stretchr/testify/require"
)

func TestPersonalGitProductionAutoCommitAndMerge(t *testing.T) {
	for _, mode := range []string{"merge", "squash"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			stores := teststores.New(t)
			repo := createTestGitRepo(t)
			project := &models.Project{Name: "Personal Git", RepoPath: repo}
			require.NoError(t, stores.Projects.Create(ctx, project))
			_, err := gitOutput(repo, "checkout", "-b", "task/personal")
			require.NoError(t, err)
			task := &models.Task{ProjectID: project.ID, Title: "Personal commit", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: repo, WorktreeBranch: "task/personal", MergeTargetBranch: "main"}
			require.NoError(t, stores.Tasks.Create(ctx, task))
			github := personalServiceForTest(t)
			// Execution belongs to Alice even though the task's fallback owner is Bob.
			github.SetGitRunIdentities(gitIdentityRunStore{executionUser: "alice", executionFound: true})
			llm := &LLMService{gitCredentials: github}
			before, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(repo, "personal.txt"), []byte("execution change"), 0600))
			require.NoError(t, llm.CommitTaskWorktreeChanges(ctx, task, &models.Execution{ID: "execution"}, repo, "Execution commit"))
			identity, err := gitOutput(repo, "show", "-s", "--format=%an|%ae|%cn|%ce", "HEAD")
			require.NoError(t, err)
			require.Equal(t, "Alice|alice@example.com|Alice|alice@example.com", strings.TrimSpace(string(identity)))
			// The merge requester is Bob, independently of the task execution author.
			require.NoError(t, os.WriteFile(filepath.Join(repo, "personal.txt"), []byte("merge-time change"), 0600))
			ws := NewWorktreeService(stores.Tasks, stores.Projects, stores.Settings)
			ws.SetLLMService(llm)
			result, err := ws.MergeBranch(models.WithPrincipal(ctx, models.Principal{UserID: "bob"}), task, repo, mode)
			require.NoError(t, err)
			require.True(t, result.Success, result.ErrorMessage)
			identity, err = gitOutput(repo, "show", "-s", "--format=%an|%ae|%cn|%ce", "main")
			require.NoError(t, err)
			require.Equal(t, "Bob|bob@example.com|Bob|bob@example.com", strings.TrimSpace(string(identity)))
			after, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
			require.NoError(t, err)
			require.Equal(t, string(before), string(after))
		})
	}
}

func TestPersonalGitProductionPRAndIssueCredentials(t *testing.T) {
	s := personalServiceForTest(t)
	repo := &GitHubRepoRef{Owner: "acme", Name: "app"}
	for _, user := range []string{"alice", "bob"} {
		t.Run(user, func(t *testing.T) {
			requests := 0
			s.httpClient = &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				require.Equal(t, "Bearer "+user+"-token", r.Header.Get("Authorization"))
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"number":1,"html_url":"https://github.com/acme/app/pull/1"}`))}, nil
			})}
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: user})
			_, err := s.CreatePullRequest(ctx, repo, GitHubCreatePullRequestRequest{Title: "Change", Head: "task", Base: "main"})
			require.NoError(t, err)
			_, err = s.GetIssue(ctx, repo, 1)
			require.NoError(t, err)
			require.Equal(t, 2, requests)
			_, err = s.CreatePullRequest(models.WithPrincipal(t.Context(), models.Principal{UserID: "unconfigured"}), repo, GitHubCreatePullRequestRequest{Title: "Change", Head: "task", Base: "main"})
			require.Error(t, err)
			require.Equal(t, 2, requests, "missing personal credentials must fail before transport")
		})
	}
}

func TestPersonalGitAppModeLeavesGitContextUnchanged(t *testing.T) {
	stores := teststores.New(t)
	require.NoError(t, stores.Settings.Set(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), GitHubSettingAuthMode, GitHubAuthModeApp))
	s := personalServiceForTest(t)
	s.settingsRepo = stores.Settings
	seedResourceMember(t, stores.Organizations, "alice")
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: "alice", OrgID: models.DefaultOrgID})
	require.False(t, gitidentity.Configured(s.GitContext(ctx)), "App mode must not inject a personal PAT")
}

func TestTaskGitCredentialsRecheckProjectGrant(t *testing.T) {
	for _, mode := range []string{GitHubAuthModeApp, GitHubAuthModePAT} {
		t.Run(mode, func(t *testing.T) {
			stores := teststores.New(t)
			seedResourceMember(t, stores.Organizations, "alice")
			project := &models.Project{Name: "Git grant"}
			require.NoError(t, stores.Projects.Create(t.Context(), project))
			task := &models.Task{ProjectID: project.ID, Title: "Publish", Status: models.StatusCompleted, Category: models.CategoryActive, GitAutoAction: "create_pr"}
			require.NoError(t, stores.Tasks.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), task))
			setRole := func(role string) {
				require.NoError(t, stores.ProjectAccess.SetMember(t.Context(), models.BootstrapUserID, project.ID, "alice", role))
			}
			setRole("maintainer")
			require.NoError(t, stores.Settings.Set(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), GitHubSettingAuthMode, mode))
			s := personalServiceForTest(t)
			s.settingsRepo = stores.Settings
			s.SetGitRunIdentities(stores.RunIdentities)
			actor := models.WithPrincipal(t.Context(), models.Principal{UserID: "alice", OrgID: models.DefaultOrgID})
			ctx, err := s.TaskGitContext(actor, task.ID, "")
			require.NoError(t, err)
			require.Equal(t, mode == GitHubAuthModePAT, gitidentity.Configured(ctx))
			calls := 0
			s.httpClient = &http.Client{Transport: githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			})}
			s.runGit = func(context.Context, string, []string, ...string) ([]byte, error) { calls++; return nil, nil }
			request := func() error {
				req, err := s.newGitHubJSONRequest(ctx, http.MethodGet, "https://api.github.com/user", "issued-token", nil)
				require.NoError(t, err)
				return s.doGitHubJSON(req, nil)
			}
			require.NoError(t, request())
			setRole("editor")
			_, err = s.createOperationAccessToken(ctx, "https://api.github.com")
			require.ErrorIs(t, err, persistence.ErrProjectDenied)
			require.ErrorIs(t, request(), persistence.ErrProjectDenied)
			require.ErrorIs(t, s.cloneWithToken(ctx, "https://github.com/acme/app.git", "dest", "issued-token"), persistence.ErrProjectDenied)
			require.Equal(t, 1, calls)
		})
	}
}
