package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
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
	task := &models.Task{ID: "task-123", Title: "Avoid retrying rate limits", Prompt: "Find a bug", WorktreeBranch: "scheduled"}
	e := &models.Execution{Output: "[Tool shell done]\nprivate tool data\n[/Tool]\n\nRetry tests passed."}
	const valid = `{"title":"Avoid retrying rate limits","body":"## Summary\n- Stop retries on HTTP 429.\n\n## Testing\n- Test results unavailable."}`
	for _, tc := range []struct {
		name, output string
		err          error
		reason       string
	}{
		{"same title as task", valid, nil, ""},
		{"timeout", valid, context.DeadlineExceeded, "timeout"},
		{"canceled", valid, context.Canceled, "canceled"},
		{"provider error", valid, errors.New("private provider error"), "provider_error"},
		{"invalid JSON", "not JSON", nil, "invalid_json"},
		{"missing tests", strings.Replace(valid, "## Testing", "Other", 1), nil, "invalid_sections"},
		{"untrusted issue", strings.Replace(valid, "Stop retries", "Closes #456", 1), nil, "invalid_body"},
		{"multiline title", strings.Replace(valid, "Avoid", `Avoid\n`, 1), nil, "invalid_title"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			mock := &testutil.MockLLMCaller{Response: tc.output, Err: tc.err}
			mock.OnCall = func(ctx context.Context, _ testutil.MockLLMCall) {
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.WithinDuration(t, time.Now().Add(45*time.Second), deadline, 3*time.Second)
			}
			svc.SetLLMCaller(mock)
			fallback := prContent{Title: "Commit subject", Body: "Diff stat and check"}
			d := prDraft{prContent: fallback, heading: "Testing", changes: "+return false"}
			svc.generatePRContent(ctx, task, e, &d)
			require.Equal(t, 1, mock.CallCount())
			const prefix = "PR generation fallback task="
			require.NotContains(t, logs.String(), tc.output)
			require.NotContains(t, logs.String(), "+return false")
			require.NotContains(t, logs.String(), "private provider error")
			if tc.reason != "" {
				require.Equal(t, 1, strings.Count(logs.String(), prefix))
				require.Contains(t, logs.String(), prefix+task.ID+" reason="+tc.reason)
				require.Equal(t, fallback, d.prContent)
				return
			}
			require.NotContains(t, logs.String(), prefix)
			require.Equal(t, task.Title, d.Title)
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
	task := &models.Task{Title: "Respect rate limits", WorktreePath: dir, WorktreeBranch: "scheduled"}
	writeAndCommitTestFile(t, dir, "retry.go", "one", "WIP")
	draft := prepareAutomaticPR(t.Context(), task, "main", "1 file changed", false)
	require.Equal(t, "Update retry.go", draft.Title)
	require.Contains(t, draft.Body, "`git diff --check` passed")
	prompt := draft.prompt(task.WorktreeBranch)
	require.NotContains(t, prompt, "Verified check:")
	require.NotContains(t, prompt, "git diff --check")
	require.NotContains(t, prompt, "Retry tests passed.")
	writeAndCommitTestFile(t, dir, "retry.go", "two", task.Title)
	writeAndCommitTestFile(t, dir, "retry.go", "three", "Update changes")
	writeAndCommitTestFile(t, dir, "retry.go", "four", "Fixes #99")
	draft = prepareAutomaticPR(t.Context(), task, "main", "1 file changed", true)
	require.Equal(t, "Respect rate limits", draft.Title)
	require.NotContains(t, draft.Body, "#99")
	require.Contains(t, draft.Body, task.Title)
	require.NotContains(t, draft.Body, "WIP")
	require.NotContains(t, draft.Body, "Update changes")
	require.Contains(t, draft.Body, "retry.go")
	require.NoError(t, validateGitHubSDLCReviewPRBody(draft.Body+"\n\nCloses #42", 42))
}

func TestPRWriterConfig(t *testing.T) {
	agent := models.LLMConfig{Provider: models.ProviderOpenAICompatible, Model: "qwen4-max", ReasoningEffort: "high"}
	require.Equal(t, "low", prWriterConfig(agent).ReasoningEffort)
	require.Equal(t, "high", agent.ReasoningEffort)
	agent.Model = "unknown-model"
	require.Equal(t, agent, prWriterConfig(agent))
}

func TestPRContextBudget(t *testing.T) {
	d := prDraft{base: "main", heading: "Testing", changes: "+patch" + strings.Repeat("字", 40000)}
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
	d := prepareAutomaticPR(t.Context(), &models.Task{WorktreePath: dir}, "main", "1 file changed", false)
	require.Equal(t, "Changed files only:\nlarge.txt", d.changes)
	require.Contains(t, d.prompt("large"), d.changes)
}

func TestPRTitleAndLocalizedSections(t *testing.T) {
	const localized = `{"title":"Corriger les tentatives","body":"## Résumé\n- Correction.\n\n## Tests\n- Vérifiés."}`
	_, reason := parsePRContent(localized, "Testing")
	require.Empty(t, reason)
	_, reason = parsePRContent(localized, "Validation")
	require.Equal(t, "invalid_sections", reason)
	for _, tc := range []struct {
		title string
		valid bool
	}{{strings.Repeat("é", 119), true}, {strings.Repeat("é", 120), false}, {"Fix retries.", false}} {
		_, reason := parsePRContent(strings.Replace(localized, "Corriger les tentatives", tc.title, 1), "Testing")
		require.Equal(t, tc.valid, reason == "")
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
		_, reason := parsePRContent(string(output), "Testing")
		require.Equal(t, tc.valid, reason == "")
	}
}

func TestManualPRGeneration(t *testing.T) {
	dir := createTestGitRepo(t)
	runGitTest(t, dir, "checkout", "-b", "feature")
	task := &models.Task{WorktreePath: dir, WorktreeBranch: "feature", MergeTargetBranch: "main"}
	db := teststores.New(t).Stores
	agent := models.LLMConfig{Name: "Writer", Provider: models.ProviderTest, Model: "test-model", IsDefault: true}
	require.NoError(t, db.LLMConfigs.Create(t.Context(), &agent))
	svc := NewLLMService(db.LLMConfigs, nil, nil, nil, nil, nil)
	mock := &testutil.MockLLMCaller{Response: "invalid"}
	svc.SetLLMCaller(mock)
	file := filepath.Join(dir, "usage.txt")
	require.NoError(t, os.WriteFile(file, []byte("initial report\n"), 0644))
	title, body := svc.GenerateManualPR(t.Context(), task, "")
	require.Equal(t, "Add usage.txt", title)
	require.Contains(t, body, "usage.txt")
	require.Contains(t, mock.LastCall().Prompt, "initial report")

	runGitTest(t, dir, "add", "usage.txt")
	runGitTest(t, dir, "commit", "-m", "Add usage report")
	mock.Response = `{"title":"Report usage","body":"## Summary\n- Show usage.\n\n## Testing\n- Results unavailable."}`
	title, _ = svc.GenerateManualPR(t.Context(), task, "release")
	require.Equal(t, "Report usage", title)
	require.Contains(t, mock.LastCall().Prompt, "Base: release\nHead: feature")
	require.Contains(t, mock.LastCall().Prompt, "+initial report")

	require.NoError(t, os.WriteFile(file, []byte("latest report\n"), 0644))
	svc.GenerateManualPR(t.Context(), task, "")
	require.Equal(t, 3, mock.CallCount())
	require.Contains(t, mock.LastCall().Prompt, "+latest report")
	require.NotContains(t, mock.LastCall().Prompt, "initial report")
}
