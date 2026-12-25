package handler

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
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
	require.NoError(t, tc.projectRepo.Create(t.Context(), project))
	path := "/projects/" + project.ID
	endpoint := path + "/repository-sync"
	get := func() service.RepositorySyncOptions {
		rec := tc.HTTP().Get(endpoint).Execute()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result service.RepositorySyncOptions
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		return result
	}
	require.Equal(t, models.SyncManual, get().Settings.Trigger)
	form := url.Values{"name": {"Example"}, "repo_source": {"local"}, "repo_path": {dir}, "sync_mode": {"mirror"}, "sync_remote": {"origin"}, "sync_branch": {"main"}, "sync_trigger": {"before_task"}}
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
	form = url.Values{"name": {"Example"}, "repo_source": {"local"}, "repo_path": {upstream}}
	rec = tc.HTMX().Put(path).WithForm(form).Execute()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	p, err := tc.projectRepo.GetByID(t.Context(), project.ID)
	require.NoError(t, err)
	require.Zero(t, p.RepositorySync)
}
