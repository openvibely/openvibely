package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
)

func TestWebhookAutoPRRepository(t *testing.T) {
	ctx := targetOwnerContext(t)
	w := newWebhookTestContext(t)
	project := w.CreateProject().WithName("Webhook fork").Build()
	project.RepoURL = "https://github.com/contributor/fork"
	require.NoError(t, w.handler.projectSvc.UpdateSettings(ctx, project))
	provider := &changesGitHubProvider{fakeGitHubService: &fakeGitHubService{resolveRepoFn: func(_ context.Context, raw, path string) (*service.GitHubRepoRef, error) {
		require.Equal(t, project.RepoURL, raw)
		ref, err := service.ParseGitHubRepoURL(raw)
		return &ref, err
	}}}
	w.handler.SetGitHubService(provider)
	const upstream = "https://github.com/maintainer/original"
	query := "?project_id=" + project.ID
	route := "/channels/webhooks"
	save := func(method, action, choice string, status int) *httptest.ResponseRecorder {
		t.Helper()
		form := url.Values{"name": {"Hook"}, "enabled": {"true"}, "git_auto_action": {action}, "merge_target_branch": {"main"}}
		if choice != "" {
			form.Set("auto_pr_target", choice)
		}
		req := httptest.NewRequest(method, route+query, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		w.echo.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, rec.Body.String())
		return rec
	}
	var endpoint models.WebhookEndpoint
	save("POST", models.GitCreatePR, "upstream:team/previous", http.StatusBadRequest)
	rec := save("POST", models.GitCreatePR, "upstream:maintainer/original", http.StatusCreated)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &endpoint))
	require.Equal(t, upstream, *endpoint.TaskDefaults.AutoPRTargetURL)
	route += "/" + endpoint.ID
	save("PUT", models.GitCreatePR, "https://github.com/unrelated/repo", http.StatusBadRequest)
	save("PUT", models.GitCreatePR, "", http.StatusOK) // Legacy edits keep the choice.
	deliver := func() *models.Task {
		t.Helper()
		rec := w.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, `{"auto_pr_target":"project","auto_pr_target_url":"https://github.com/unrelated/repo"}`, map[string]string{"X-Webhook-Secret": endpoint.Secret})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		submitted := w.expectSubmittedTasks(t, 1)[0]
		task, err := w.taskRepo.GetByID(ctx, submitted.ID)
		require.NoError(t, err)
		require.Equal(t, submitted.AutoPRTargetURL, task.AutoPRTargetURL)
		return task
	}
	first := deliver()
	require.Equal(t, upstream, *first.AutoPRTargetURL)
	var panel strings.Builder
	require.NoError(t, pages.TaskAutoMergePanel(first).Render(ctx, &panel))
	require.Contains(t, panel.String(), `data-detail-property="auto_pr_target" data-value="upstream"`)
	require.Contains(t, panel.String(), "Upstream parent")
	rec = httptest.NewRecorder()
	w.echo.ServeHTTP(rec, httptest.NewRequest("POST", route+"/test"+query, nil))
	require.Equal(t, http.StatusAccepted, rec.Code)
	testTask := w.expectSubmittedTasks(t, 1)[0]
	require.False(t, testTask.HasGitAutomation())
	require.Nil(t, testTask.AutoPRTargetURL)
	provider.parentURL = "https://github.com/team/renamed"
	save("PUT", models.GitCreatePR, "upstream", http.StatusOK) // Unrelated edit keeps the saved URL.
	save("PUT", models.GitCreatePR, "upstream:unrelated/repo", http.StatusBadRequest)
	require.Equal(t, upstream, *deliver().AutoPRTargetURL)
	save("PUT", models.GitCreatePR, "upstream:team/renamed", http.StatusOK)
	require.Equal(t, provider.parentURL, *deliver().AutoPRTargetURL)
	save("PUT", models.GitCreatePR, "project", http.StatusOK)
	require.Equal(t, "", *deliver().AutoPRTargetURL)
	save("PUT", models.GitCreatePR, "inherit", http.StatusOK)
	require.Nil(t, deliver().AutoPRTargetURL)
	save("PUT", models.GitMerge, "upstream", http.StatusOK)
	local := deliver()
	require.Equal(t, models.GitMerge, local.GitAutoAction)
	require.Nil(t, local.AutoPRTargetURL)
	previous, err := w.taskRepo.GetByID(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, upstream, *previous.AutoPRTargetURL)
	stored, err := w.handler.projectSvc.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, stored.AutoPRTargetURL)
	project.RepoURL = upstream
	require.NoError(t, w.handler.projectSvc.UpdateSettings(ctx, project))
	save("PUT", models.GitCreatePR, "upstream", http.StatusBadRequest)
}
