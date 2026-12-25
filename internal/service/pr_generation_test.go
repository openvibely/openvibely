package service

import (
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestAutomaticPRGeneration(t *testing.T) {
	ctx := t.Context()
	db := teststores.New(t).Stores
	agent := models.LLMConfig{Name: "Writer", Provider: models.ProviderTest, Model: "test-model", IsDefault: true}
	require.NoError(t, db.LLMConfigs.Create(ctx, &agent))
	svc := NewLLMService(db.LLMConfigs, nil, nil, nil, nil, nil)
	task := &models.Task{Title: "Standalone Bug Finder", Prompt: "Find a bug", WorktreeBranch: "scheduled"}
	e := &models.Execution{Output: "[Tool shell done]\nprivate tool data\n[/Tool]\n\nRetry tests passed."}
	const valid = `{"title":"Avoid retrying rate limits","body":"## Summary\n- Stop retries on HTTP 429.\n\n## Testing\n- Retry tests passed."}`
	for _, tc := range []struct {
		name, output string
		err          error
	}{
		{"success", valid, nil},
		{"timeout", valid, context.DeadlineExceeded},
		{"invalid JSON", "not JSON", nil},
		{"generic title", strings.Replace(valid, "Avoid retrying rate limits", task.Title, 1), nil},
		{"missing tests", strings.Replace(valid, "## Testing", "Other", 1), nil},
		{"untrusted issue", strings.Replace(valid, "Stop retries", "Closes #456", 1), nil},
		{"multiline title", strings.Replace(valid, "Avoid", `Avoid\n`, 1), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &testutil.MockLLMCaller{Response: tc.output, Err: tc.err}
			svc.SetLLMCaller(mock)
			fallback := prContent{Title: "Commit subject", Body: "Diff stat and check"}
			d := automaticPRDraft{prContent: fallback, heading: "Testing", patch: "+return false"}
			svc.generateAutomaticPR(ctx, task, e, &d)
			require.Equal(t, 1, mock.CallCount())
			if tc.name != "success" {
				require.Equal(t, fallback, d.prContent)
				return
			}
			require.Equal(t, "Avoid retrying rate limits", d.Title)
			require.Contains(t, d.Body, "Retry tests passed.")
			prompt := mock.LastCall().Prompt
			require.Contains(t, prompt, "Retry tests passed.")
			require.NotContains(t, prompt, "private tool data")
		})
	}
}

func TestAutomaticPRFallbackSkipsGenericSubjects(t *testing.T) {
	dir := createTestGitRepo(t)
	runGitTest(t, dir, "checkout", "-b", "scheduled")
	task := &models.Task{Title: "Standalone Bug Finder", WorktreePath: dir, WorktreeBranch: "scheduled"}
	writeAndCommitTestFile(t, dir, "retry.go", "one", task.Title)
	draft := prepareAutomaticPR(t.Context(), task, "main", "refs", "1 file changed", false)
	require.Equal(t, "Update retry.go", draft.Title)
	writeAndCommitTestFile(t, dir, "retry.go", "two", "Respect rate limits")
	writeAndCommitTestFile(t, dir, "retry.go", "three", "Update changes")
	writeAndCommitTestFile(t, dir, "retry.go", "four", "Fixes #99")
	draft = prepareAutomaticPR(t.Context(), task, "main", "refs", "1 file changed", true)
	require.Equal(t, "Respect rate limits", draft.Title)
	require.NotContains(t, draft.Body, "#99")
	require.NotContains(t, draft.Body, task.Title)
	require.Contains(t, draft.Body, "retry.go")
	require.NoError(t, validateGitHubSDLCReviewPRBody(draft.Body+"\n\nCloses #42", 42))
}

func TestAutomaticPRRejectsStaleDraft(t *testing.T) {
	ctx := t.Context()
	db := teststores.New(t).Stores
	p := &models.Project{Name: "Scheduled task", RepoPath: createTestGitRepo(t), RepoURL: "https://github.com/openvibely/openvibely"}
	require.NoError(t, db.Projects.Create(ctx, p))
	agent := models.LLMConfig{Name: "Writer", Provider: models.ProviderTest, Model: "test-model", IsDefault: true}
	require.NoError(t, db.LLMConfigs.Create(ctx, &agent))
	task := &models.Task{ProjectID: p.ID, Title: "Standalone Bug Finder", Category: models.CategoryActive, Status: models.StatusRunning, GitAutoAction: models.GitCreatePR, MergeTargetBranch: "main"}
	require.NoError(t, db.Tasks.Create(ctx, task))
	ws := NewWorktreeService(db.Tasks, db.Projects, db.Settings)
	dir, _, err := ws.SetupWorktree(ctx, task, p.RepoPath)
	require.NoError(t, err)
	writeAndCommitTestFile(t, dir, "retry.go", "one", "Respect rate limits")
	svc := NewLLMService(db.LLMConfigs, db.Executions, db.Tasks, db.Projects, nil, nil)
	svc.taskPullRequestRepo = db.TaskPullRequests
	svc.githubIssueRuntime = &fakeGitHubIssueRuntimeProvider{}
	ws.SetLLMService(svc)
	mock := &testutil.MockLLMCaller{OnCall: func(context.Context, testutil.MockLLMCall) {
		writeAndCommitTestFile(t, dir, "retry.go", "two", "Change while writing")
	}}
	svc.SetLLMCaller(mock)
	e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "check"}
	require.NoError(t, db.Executions.Create(ctx, e))
	require.ErrorContains(t, ws.FinalizeGit(ctx, task.ID, e, nil), "PR branches changed")
	require.Equal(t, 1, mock.CallCount())
}
