package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestProjectAutoPRTarget(t *testing.T) {
	ctx := targetOwnerContext(t)
	h, e, _ := setupTestHandler(t)
	provider := &changesGitHubProvider{fakeGitHubService: &fakeGitHubService{resolveRepoFn: func(_ context.Context, raw, path string) (*service.GitHubRepoRef, error) {
		ref, err := service.ParseGitHubRepoURL(raw)
		return &ref, err
	}}}
	h.SetGitHubService(provider)
	p := &models.Project{Name: "My fork", RepoPath: t.TempDir(), RepoURL: "https://github.com/contributor/fork"}
	require.NoError(t, h.projectSvc.Create(ctx, p))
	const upstream = "https://github.com/maintainer/original"
	update := func(target string, status int, want string) {
		t.Helper()
		form := url.Values{"name": {p.Name}, "repo_source": {"github"}, "repo_url": {p.RepoURL}}
		if target != "" {
			form.Set("auto_pr_target", target)
		}
		req := httptest.NewRequest(http.MethodPut, "/projects/"+p.ID, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, rec.Body.String())
		if status == http.StatusNoContent {
			require.Contains(t, rec.Header().Get("HX-Trigger"), "failed")
		}
		stored, err := h.projectSvc.GetByID(ctx, p.ID)
		require.NoError(t, err)
		require.Equal(t, want, stored.AutoPRTargetURL)
		require.Equal(t, p.RepoURL, stored.RepoURL)
		require.Equal(t, p.RepoPath, stored.RepoPath)
	}
	update("project", http.StatusOK, "")
	require.Zero(t, provider.calls)
	update("upstream:team/previous", http.StatusNoContent, "")
	update("upstream:maintainer/original", http.StatusOK, upstream)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/projects/"+p.ID+"/edit", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `name="auto_pr_target"`)
	require.Contains(t, rec.Body.String(), `value="upstream" selected`)
	require.Contains(t, rec.Body.String(), upstream)
	provider.parentURL = "https://github.com/team/renamed"
	update("", http.StatusOK, upstream)
	update("upstream:maintainer/original", http.StatusNoContent, upstream)
	update("upstream:team/renamed", http.StatusOK, provider.parentURL)
	provider.parentURL = upstream
	provider.upstreamErr = errors.New("offline")
	update("upstream:maintainer/original", http.StatusNoContent, "https://github.com/team/renamed")
	provider.upstreamErr = nil
	update("upstream:maintainer/original", http.StatusOK, upstream)
	provider.upstreamErr = errors.New("offline")
	update("", http.StatusOK, upstream)         // Older clients preserve the saved setting.
	update("upstream", http.StatusOK, upstream) // Unrelated edits work offline.
	update("https://github.com/unrelated/repo", http.StatusNoContent, upstream)
	update("project", http.StatusOK, "")
	update("upstream", http.StatusNoContent, "")
	provider.upstreamErr = nil
	p = &models.Project{Name: "Original", RepoPath: t.TempDir(), RepoURL: upstream}
	require.NoError(t, h.projectSvc.Create(ctx, p))
	update("upstream", http.StatusNoContent, "")
}
