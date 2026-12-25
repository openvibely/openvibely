package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
	const valid = `{"title":"Avoid retrying rate limits","body":"## Summary\n- Stop retries on HTTP 429.\n\n## Testing\n- Test results unavailable."}`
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
			mock.OnCall = func(ctx context.Context, _ testutil.MockLLMCall) {
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.WithinDuration(t, time.Now().Add(45*time.Second), deadline, 3*time.Second)
			}
			svc.SetLLMCaller(mock)
			fallback := prContent{Title: "Commit subject", Body: "Diff stat and check"}
			d := automaticPRDraft{prContent: fallback, heading: "Testing", changes: "+return false"}
			svc.generateAutomaticPR(ctx, task, e, &d)
			require.Equal(t, 1, mock.CallCount())
			if tc.name != "success" {
				require.Equal(t, fallback, d.prContent)
				return
			}
			require.Equal(t, "Avoid retrying rate limits", d.Title)
			require.Contains(t, d.Body, "Test results unavailable.")
			prompt := mock.LastCall().Prompt
			require.NotContains(t, prompt, "Retry tests passed.")
			require.NotContains(t, prompt, "private tool data")
			require.NotContains(t, prompt, task.Prompt)
			require.Contains(t, prompt, "+return false")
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
	require.Contains(t, draft.Body, "`git diff --check` passed")
	prompt := draft.prompt(task.WorktreeBranch)
	require.NotContains(t, prompt, "Verified check:")
	require.NotContains(t, prompt, "git diff --check")
	require.NotContains(t, prompt, "Retry tests passed.")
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

func TestPRWriterConfig(t *testing.T) {
	agent := models.LLMConfig{Provider: models.ProviderOpenAICompatible, Model: "qwen4-max", ReasoningEffort: "high"}
	require.Equal(t, "low", prWriterConfig(agent).ReasoningEffort)
	require.Equal(t, "high", agent.ReasoningEffort)
	agent.Model = "unknown-model"
	require.Equal(t, agent, prWriterConfig(agent))
}

func TestPRContextBudget(t *testing.T) {
	d := automaticPRDraft{base: "main", heading: "Testing", changes: "+patch" + strings.Repeat("字", 40000)}
	prompt := d.prompt("feature")
	_, data, ok := strings.Cut(prompt, "\n\n")
	require.True(t, ok)
	require.True(t, utf8.ValidString(data))
	require.Equal(t, 30000, utf8.RuneCountInString(data))
	require.Contains(t, data, "Base: main\nHead: feature")
	require.Contains(t, data, "+patch")
	require.Greater(t, strings.Count(data, "字"), 29000)
}

func TestPRFileListWhenPatchTooLarge(t *testing.T) {
	dir := createTestGitRepo(t)
	runGitTest(t, dir, "checkout", "-b", "large")
	writeAndCommitTestFile(t, dir, "large.txt", strings.Repeat("line\n", 21000), "Add a large fixture")
	d := prepareAutomaticPR(t.Context(), &models.Task{WorktreePath: dir}, "main", "refs", "1 file changed", false)
	require.Equal(t, "Changed files only:\nlarge.txt", d.changes)
	require.Contains(t, d.prompt("large"), d.changes)
}

func TestPRTitleAndLocalizedSections(t *testing.T) {
	const localized = `{"title":"Corriger les tentatives","body":"## Résumé\n- Correction.\n\n## Tests\n- Vérifiés."}`
	_, ok := parsePRContent(localized, "Testing", "Recurring")
	require.True(t, ok)
	_, ok = parsePRContent(localized, "Validation", "Recurring")
	require.False(t, ok)
	for _, tc := range []struct {
		title string
		valid bool
	}{{strings.Repeat("é", 119), true}, {strings.Repeat("é", 120), false}, {"Fix retries.", false}} {
		_, ok := parsePRContent(strings.Replace(localized, "Corriger les tentatives", tc.title, 1), "Testing", "Recurring")
		require.Equal(t, tc.valid, ok)
	}
}

func TestPRBodyCharacterLimit(t *testing.T) {
	const prefix = "## Summary\n- 改善\n\n## Testing\n- "
	body := prefix + strings.Repeat("字", 30_000-utf8.RuneCountInString(prefix))
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{body, true},
		{body + "字", false},
	} {
		output, err := json.Marshal(prContent{Title: "Improve retry handling", Body: tc.body})
		require.NoError(t, err)
		_, ok := parsePRContent(string(output), "Testing", "Recurring")
		require.Equal(t, tc.valid, ok)
	}
}
