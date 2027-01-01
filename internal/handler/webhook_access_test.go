package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/stretchr/testify/require"
)

func TestWebhookRunAsUsesProjectOrganization(t *testing.T) {
	tc := newWebhookTestContext(t)
	h := tc.handler
	require.NoError(t, tc.stores.Fixtures.SeedOrganizationOwner(t.Context(), "second", models.BootstrapUserID))
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	project := &models.Project{Name: "Second project"}
	require.NoError(t, tc.stores.Projects.Create(owner, project))
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	h.SetAuthMode(auth.AuthModeLocal)
	endpoint := &models.WebhookEndpoint{ProjectID: project.ID, Name: "Org hook", Enabled: true, RunAsUserID: models.BootstrapUserID}
	require.NoError(t, tc.webhookRepo.Create(owner, endpoint))
	task, err := h.createWebhookTaskFromEndpoint(t.Context(), endpoint, webhookEvent{eventType: "test", summary: "signed", raw: "{}"})
	require.NoError(t, err)
	require.NotNil(t, task)
	endpoint.RunAsUserID = "revoked"
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "first", Role: "owner"})
	task, err = h.createWebhookTaskFromEndpoint(ctx, endpoint, webhookEvent{eventType: "test", summary: "revoked", raw: "{}"})
	require.ErrorIs(t, err, authz.ErrDenied)
	require.Nil(t, task)
}

func TestWebhookSavedIdentityAndRevocation(t *testing.T) {
	tc := newWebhookTestContext(t)
	h := tc.handler
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	h.SetAuthMode(auth.AuthModeLocal)
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "webhook-user", "long-password-value", "")
	require.NoError(t, err)
	userCtx := models.WithPrincipal(ctx, user.Principal)
	endpoint := &models.WebhookEndpoint{ProjectID: "default", Name: "Owned hook", Enabled: true, DefaultPriority: 2, RunAsUserID: models.BootstrapUserID}
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	require.ErrorIs(t, tc.webhookRepo.Create(userCtx, endpoint), authz.ErrDenied, "editor cannot create privileged webhook")
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "maintainer"))
	require.NoError(t, tc.webhookRepo.Create(userCtx, endpoint))
	require.Equal(t, user.UserID, endpoint.RunAsUserID, "caller cannot forge run-as")
	loaded, err := tc.webhookRepo.GetByPathToken(ctx, endpoint.PathToken)
	require.NoError(t, err)
	require.Equal(t, user.UserID, loaded.RunAsUserID)
	// A signed inbound request has no browser principal; restore the endpoint owner.
	task, err := h.createWebhookTaskFromEndpoint(ctx, loaded, webhookEvent{eventType: "test", summary: "first", raw: "{}"})
	require.NoError(t, err)
	saved, err := tc.stores.RunIdentities.TaskUser(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, user.UserID, saved)
	// Updating settings cannot transfer the saved identity.
	loaded.RunAsUserID = models.BootstrapUserID
	require.NoError(t, tc.webhookRepo.Update(ctx, loaded))
	loaded, err = tc.webhookRepo.GetByID(ctx, loaded.ID)
	require.NoError(t, err)
	require.Equal(t, user.UserID, loaded.RunAsUserID)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	denied, err := h.createWebhookTaskFromEndpoint(models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID}), loaded, webhookEvent{eventType: "test", summary: "denied", raw: "{}"})
	require.ErrorIs(t, err, authz.ErrDenied)
	require.Nil(t, denied, "test endpoint must not borrow the testing owner's access")
	request := httptest.NewRequest(http.MethodPost, "/webhooks/inbound/"+loaded.PathToken, nil)
	request.Header.Set("X-Webhook-Secret", loaded.Secret)
	recorder := httptest.NewRecorder()
	inbound := echo.New().NewContext(request, recorder)
	inbound.SetParamNames("pathToken")
	inbound.SetParamValues(loaded.PathToken)
	require.NoError(t, h.HandleWebhookInbound(inbound))
	require.Equal(t, http.StatusForbidden, recorder.Code, "valid webhook secret cannot bypass revoked creator access")
	loaded.RunAsUserID = ""
	_, err = h.createWebhookTaskFromEndpoint(ctx, loaded, webhookEvent{eventType: "test", summary: "missing", raw: "{}"})
	require.ErrorIs(t, err, authz.ErrDenied)
	h.SetAuthMode(auth.AuthModeDisabled)
	task, err = h.createWebhookTaskFromEndpoint(ctx, loaded, webhookEvent{eventType: "test", summary: "auth-off", raw: "{}"})
	require.NoError(t, err)
	saved, err = tc.stores.RunIdentities.TaskUser(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.BootstrapUserID, saved)
}

func TestWebhookRegrantUsesGrantingUser(t *testing.T) {
	tc := newWebhookTestContext(t)
	ctx := targetOwnerContext(t)
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	creator, err := org.Accept(ctx, invite, "hook-creator", "long-password-value", "")
	require.NoError(t, err)
	project := "default"
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project, creator.UserID, "maintainer"))
	hook := &models.WebhookEndpoint{ProjectID: project, Name: "Deployment", Enabled: true, DefaultPriority: 2, TaskDefaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog}}
	require.NoError(t, tc.webhookRepo.Create(models.WithPrincipal(t.Context(), creator.Principal), hook))
	r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
	db := tc.stores.ChannelConnections
	r.ConfigureConnections(db, nil, db.Authorize)
	tc.handler.SetChannelMessageRouter(r)
	tc.handler.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	tc.handler.SetAuthMode(auth.AuthModeLocal)
	send := func(status int) {
		t.Helper()
		res := tc.jsonRequest(http.MethodPost, "/webhooks/inbound/"+hook.PathToken, `{}`, map[string]string{"X-Webhook-Secret": hook.Secret})
		require.Equal(t, status, res.Code, res.Body.String())
	}
	rows, _, err := r.ProjectChannels(ctx, project, nil, false)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	grant := func(active bool) {
		t.Helper()
		rows[0].Active = active
		rows, _, err = r.ProjectChannels(ctx, project, rows, false)
		require.NoError(t, err)
	}
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project, creator.UserID, "editor"))
	grant(true) // Saving without changing access must not transfer the identity.
	send(http.StatusForbidden)
	grant(false)
	send(http.StatusForbidden)
	grant(true)
	send(http.StatusAccepted)
	tasks, err := tc.taskRepo.ListByProject(ctx, project, "")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	actor, err := tc.stores.RunIdentities.TaskUser(ctx, tasks[0].ID)
	require.NoError(t, err)
	require.Equal(t, models.BootstrapUserID, actor)
}

func TestWebhookManagementBoundary(t *testing.T) {
	tc := newWebhookTestContext(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	h := tc.handler
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "hook-reader", "long-password-value", "")
	require.NoError(t, err)
	endpoint := tc.createEndpoint(t, "default", "Secret", true)
	foreignProject := createProject(t, h, "Foreign webhook project")
	foreign := tc.createEndpoint(t, foreignProject.ID, "Foreign", true)
	ownerCtx := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	c := echo.New().NewContext(httptest.NewRequest("GET", "/channels/webhooks/"+foreign.ID+"?project_id=default", nil).WithContext(ownerCtx), httptest.NewRecorder())
	c.SetPath("/channels/webhooks/:id")
	c.SetParamNames("id")
	c.SetParamValues(foreign.ID)
	require.ErrorIs(t, h.authorizeWebhookResource(c), authz.ErrDenied)
	for _, role := range []string{"viewer", "editor", "maintainer"} {
		policy, err := tc.stores.ProjectAccess.Get(ctx, "default")
		require.NoError(t, err)
		policy.OrgRole = "viewer"
		require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
		require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, role))
		for _, method := range []string{"GET", "PUT", "DELETE", "POST"} {
			req := httptest.NewRequest(method, "/channels/webhooks/"+endpoint.ID+"?project_id=default", nil).WithContext(models.WithPrincipal(ctx, user.Principal))
			c := echo.New().NewContext(req, httptest.NewRecorder())
			c.SetPath("/channels/webhooks/:id")
			c.SetParamNames("id")
			c.SetParamValues(endpoint.ID)
			called := false
			err := h.projectAccessBoundary(func(c echo.Context) error { called = true; return c.NoContent(http.StatusNoContent) })(c)
			if role == "maintainer" {
				require.NoError(t, err)
				require.True(t, called)
			} else {
				require.Error(t, err)
				require.False(t, called)
			}
		}
	}
}
