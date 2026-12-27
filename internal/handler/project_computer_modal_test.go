package handler

import (
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestProjectModalComputerPreference(t *testing.T) {
	tc, app := organizationTestApp(t, false)
	tc.echo = app
	tc.handler.computerSvc = service.NewProjectComputerService(tc.handler.projectRepo, liveComputerFixture{})
	form := url.Values{"name": {"Computer project"}, "repo_source": {"local"}, "repo_path": {""}, "computer_setting_present": {"1"}}
	rec := tc.HTTP().Post("/projects").WithForm(form).Execute()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	id := strings.TrimPrefix(rec.Header().Get("Location"), "/tasks?project_id=")
	state, err := tc.handler.computerSvc.Get(targetOwnerContext(t), id)
	require.NoError(t, err)
	require.False(t, state.Enabled)
	rec = tc.HTTP().Get("/projects/" + id + "/edit").Execute()
	require.Equal(t, 200, rec.Code)
	require.Contains(t, rec.Body.String(), `name="computer_enabled"`)
	require.Less(t, strings.Index(rec.Body.String(), `name="max_workers"`), strings.Index(rec.Body.String(), `name="computer_enabled"`))
	require.NotContains(t, rec.Body.String(), `Computer settings`)
	form.Set("computer_enabled", "on")
	rec = tc.HTTP().Put("/projects/" + id).WithForm(form).Execute()
	require.Less(t, rec.Code, 400, rec.Body.String())
	state, err = tc.handler.computerSvc.Get(targetOwnerContext(t), id)
	require.NoError(t, err)
	require.True(t, state.Enabled)
	rec = tc.HTTP().Get("/projects/new").Execute()
	require.Contains(t, rec.Body.String(), `name="computer_enabled"`)
	require.Less(t, strings.Index(rec.Body.String(), `name="max_workers"`), strings.Index(rec.Body.String(), `name="computer_enabled"`))
}

func TestProjectModalComputerSaveOrder(t *testing.T) {
	tc, app := organizationTestApp(t, false)
	tc.echo = app
	h, ctx := tc.handler, targetOwnerContext(t)
	h.computerSvc = service.NewProjectComputerService(h.projectRepo, liveComputerFixture{})
	project := createProject(t, h, "Original")
	path := "/projects/" + project.ID
	require.NoError(t, h.computerSvc.SetEnabled(ctx, project.ID, true))

	// A model removed while the dialog was open makes the project write fail.
	form := url.Values{"name": {"Renamed"}, "repo_source": {"local"}, "computer_setting_present": {"1"}, "default_agent_config_id": {"missing-model"}}
	rec := tc.HTMX().Put(path).WithForm(form).Execute()
	require.Empty(t, rec.Header().Get("X-Project-Settings-Saved"))
	require.NotEmpty(t, rec.Header().Get("HX-Trigger"))
	require.Empty(t, rec.Header().Get("HX-Refresh"))
	state, err := h.computerSvc.Get(ctx, project.ID)
	require.NoError(t, err)
	require.True(t, state.Enabled)
	saved, err := h.projectRepo.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, "Original", saved.Name)

	// A busy computer cannot be disabled, but the corrected project edit succeeds.
	form.Del("default_agent_config_id")
	repo := h.projectRepo.Computers()
	require.NoError(t, repo.Reserve(ctx, project.ID, "viewer"))
	rec = tc.HTMX().Put(path).WithForm(form).Execute()
	require.Empty(t, rec.Header().Get("HX-Refresh"))
	require.Equal(t, "true", rec.Header().Get("X-Project-Settings-Saved"))
	require.Contains(t, rec.Header().Get("HX-Trigger"), "Project settings saved, but Project Computer could not be updated.")
	saved, err = h.projectRepo.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, "Renamed", saved.Name)
	state, err = h.computerSvc.Get(ctx, project.ID)
	require.NoError(t, err)
	require.True(t, state.Enabled)

	require.NoError(t, repo.Release(ctx, project.ID, "viewer"))
	rec = tc.HTMX().Put(path).WithForm(form).Execute()
	require.Equal(t, "true", rec.Header().Get("HX-Refresh"))
	state, err = h.computerSvc.Get(ctx, project.ID)
	require.NoError(t, err)
	require.False(t, state.Enabled)
}
