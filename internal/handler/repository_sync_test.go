package handler

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRepositorySyncRoutes(t *testing.T) {
	t.Setenv("OPENVIBELY_ENABLE_LOCAL_REPO_PATH", "true")
	tc := NewStoreTestContext(t)
	tc.handler.SetWorktreeService(service.NewWorktreeService(tc.taskRepo, tc.projectRepo, tc.settingsRepo))
	upstream := createHandlerTestGitRepo(t)
	dir := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, exec.Command("git", "clone", upstream, dir).Run())
	project := &models.Project{Name: "Example", RepoPath: dir}
	require.NoError(t, tc.projectRepo.Create(testOrgContext(t), project))
	path := "/projects/" + project.ID
	endpoint := path + "/repository-sync"
	openSettings := func() string {
		rec := tc.HTTP().Get(path + "/edit").Execute()
		require.Equal(t, http.StatusOK, rec.Code)
		match := regexp.MustCompile(`data-sync-fingerprint="([a-f0-9]+)"`).FindStringSubmatch(rec.Body.String())
		require.Len(t, match, 2)
		return match[1]
	}
	fingerprint := openSettings()
	get := func() service.RepositorySyncOptions {
		rec := tc.HTTP().Get(endpoint + "?sync_fingerprint=" + fingerprint).Execute()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result service.RepositorySyncOptions
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		return result
	}
	require.Equal(t, models.SyncManual, get().Settings.Trigger)
	form := url.Values{"name": {"Example"}, "repo_source": {"local"}, "repo_path": {dir}, "sync_mode": {"mirror"}, "sync_remote": {"origin"}, "sync_branch": {"main"}, "sync_trigger": {"before_task"}}
	require.Equal(t, http.StatusConflict, tc.HTTP().Post(endpoint).WithForm(form).Execute().Code)
	form.Set("sync_fingerprint", fingerprint)
	require.Equal(t, http.StatusBadRequest, tc.HTTP().Post(endpoint).WithForm(form).Execute().Code)
	require.Equal(t, http.StatusBadRequest, tc.HTTP().Put(path).WithForm(form).Execute().Code)
	require.Equal(t, models.SyncManual, get().Settings.Trigger)
	form.Set("confirm_mirror", "1")
	rec := tc.HTMX().Put(path).WithForm(form).Execute()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, models.SyncBeforeTask, get().Settings.Trigger)
	rec = tc.HTTP().Post(endpoint).WithForm(form).Execute()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Positive(t, get().LastSync)
	form.Set("sync_remote", "nonexistent")
	require.Equal(t, http.StatusConflict, tc.HTTP().Post(endpoint).WithForm(form).Execute().Code)
	require.NoError(t, exec.Command("git", "-C", dir, "remote", "remove", "origin").Run())
	require.NotEmpty(t, get().Warning)
	form.Set("sync_remote", "origin")
	form.Set("sync_trigger", "manual")
	rec = tc.HTMX().Put(path).WithForm(form).Execute()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, exec.Command("git", "-C", dir, "remote", "add", "origin", upstream).Run())
	require.Equal(t, models.SyncManual, get().Settings.Trigger)
	// A second tab switches to a different checkout with the same origin/main names.
	stale := form
	unopenedTab := openSettings()
	replacement := filepath.Join(t.TempDir(), "replacement")
	require.NoError(t, exec.Command("git", "clone", createHandlerTestGitRepo(t), replacement).Run())
	readme := filepath.Join(replacement, "README.md")
	require.NoError(t, os.WriteFile(readme, []byte("unsaved work"), 0644))
	form = url.Values{"name": {"Example"}, "repo_source": {"local"}, "repo_path": {replacement}}
	rec = tc.HTMX().Put(path).WithForm(form).Execute()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	p, err := tc.projectRepo.GetByID(testOrgContext(t), project.ID)
	require.NoError(t, err)
	require.Zero(t, p.RepositorySync)
	rec = tc.HTTP().Get(endpoint + "?sync_fingerprint=" + unopenedTab).Execute()
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "Repository changed. Reopen Project Settings.")
	rec = tc.HTTP().Post(endpoint).WithForm(stale).Execute()
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "Repository changed. Reopen Project Settings.")
	content, err := os.ReadFile(readme)
	require.NoError(t, err)
	require.Equal(t, "unsaved work", string(content))
	stale.Set("sync_fingerprint", openSettings())
	require.Equal(t, http.StatusOK, tc.HTTP().Post(endpoint).WithForm(stale).Execute().Code)
}

func TestRepositorySyncFingerprintChangesOnReclone(t *testing.T) {
	p := &models.Project{RepoPath: "/managed/project", RepoURL: "https://github.com/example/a"}
	before := p.RepositorySyncFingerprint()
	p.RepoURL = "https://github.com/example/b"
	require.NotEqual(t, before, p.RepositorySyncFingerprint())
}
