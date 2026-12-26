package handler

import (
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestTaskTabPresenceRequiresProjectAccess(t *testing.T) {
	tc := NewStoreTestContext(t)
	h, ctx := tc.handler, t.Context()
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "tab-presence-reader", "long-password-value", "")
	require.NoError(t, err)
	project := createProject(t, h, "Private tasks")
	other := createProject(t, h, "Other tasks")
	policy, err := tc.stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), project.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	task := createTask(t, h, project.ID, "Still present")
	createTask(t, h, project.ID, "Not requested")
	foreign := createTask(t, h, other.ID, "Foreign task")
	query := url.Values{"project_id": {project.ID}, "task_id": {task.ID, foreign.ID, "deleted-task"}}
	read := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/tasks/presence?"+query.Encode(), nil).WithContext(models.WithPrincipal(ctx, user.Principal))
		rec := httptest.NewRecorder()
		tc.echo.ServeHTTP(rec, req)
		return rec
	}
	rec := read()
	require.Equal(t, 404, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "missing")
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, "viewer"))
	rec = read()
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"titles":{"`+task.ID+`":"Still present"},"missing":["`+foreign.ID+`","deleted-task"]}`, rec.Body.String())
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	require.NoError(t, tc.stores.Tasks.Delete(targetOwnerContext(t), task.ID))
	rec = read()
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), task.ID)
	query.Set("project_id", "missing-project")
	rec = read()
	require.Equal(t, 404, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "missing\"")
}
