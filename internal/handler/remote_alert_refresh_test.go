package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestRemoteAlertActionKeepsAllProjects(t *testing.T) {
	hub := &remote.Hub{}
	t.Cleanup(hub.Shutdown)
	local := teststores.New(t)
	env := wireTestHandler(t, remote.Wrap(local.Stores, &remote.Router{Hub: hub}), testHandlerOptions{})
	h, e := env.Handler, env.Echo
	h.SetRemote(hub, nil)
	p := &models.Project{Name: "Project 1"}
	require.NoError(t, local.Stores.Projects.Create(targetOwnerContext(t), p))
	require.NoError(t, local.Stores.Alerts.Create(targetOwnerContext(t), &models.Alert{ProjectID: p.ID, Title: "Local alert", Type: models.AlertCustom, Severity: models.SeverityInfo}))
	srv, _, owner := fakeRemoteOV(t, "secret")
	rp := &models.Project{Name: "Project 2"}
	require.NoError(t, owner.remoteExecutor.Stores.Projects.Create(targetOwnerContext(t), rp))
	a := &models.Alert{ProjectID: rp.ID, Title: "Remote alert", Type: models.AlertCustom, Severity: models.SeverityInfo}
	require.NoError(t, owner.remoteExecutor.Stores.Alerts.Create(targetOwnerContext(t), a))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Remote 1"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code)
	require.Eventually(t, func() bool { return len(hub.Servers(models.BootstrapUserID)) == 1 }, 5*time.Second, 20*time.Millisecond)
	sid := savedServerID(t, h)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/alerts/"+remoteid.ID(sid, a.ID)+"/read?project_id="+models.AllProjectsID, nil).WithContext(ctx))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "Local alert")
	updated, err := owner.remoteExecutor.Stores.Alerts.GetByIDForProject(ctx, rp.ID, a.ID)
	require.NoError(t, err)
	require.True(t, updated.IsRead)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodDelete, "/alerts/"+remoteid.ID(sid, a.ID)+"?project_id="+models.AllProjectsID, nil).WithContext(ctx))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "Local alert")
	require.NotContains(t, rec.Body.String(), "Remote alert")
}

func TestRemoteTaskSubscriptionUsesOwnerSession(t *testing.T) {
	hub := &remote.Hub{}
	t.Cleanup(hub.Shutdown)
	local := teststores.New(t)
	env := wireTestHandler(t, remote.Wrap(local.Stores, &remote.Router{Hub: hub}), testHandlerOptions{})
	h, e := env.Handler, env.Echo
	h.SetRemote(hub, nil)
	server, _, owner := fakeRemoteOV(t, "secret")
	project := &models.Project{Name: "Remote subscriptions"}
	require.NoError(t, owner.remoteExecutor.Stores.Projects.Create(preferenceOwnerContext(t), project))
	task := &models.Task{ProjectID: project.ID, Title: "Subscribe remotely", Prompt: "test", Category: models.CategoryActive, Status: models.StatusPending}
	require.NoError(t, owner.remoteExecutor.Stores.Tasks.Create(preferenceOwnerContext(t), task))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Remote"}, "url": {server.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code)
	require.Eventually(t, func() bool { return len(hub.Servers(models.BootstrapUserID)) == 1 }, 5*time.Second, 20*time.Millisecond)
	sid := savedServerID(t, h)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	remoteTask := remoteid.ID(sid, task.ID)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+remoteTask+"/subscription", url.Values{"subscribed": {"true"}}).WithContext(ctx))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	enabled, err := owner.remoteExecutor.Stores.Alerts.TaskSubscribed(ctx, task.ID)
	require.NoError(t, err)
	require.True(t, enabled)
	enabled, err = h.alertSvc.TaskSubscribed(ctx, remoteTask)
	require.NoError(t, err)
	require.True(t, enabled)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+remoteTask+"/subscription", url.Values{"subscribed": {"false"}}).WithContext(ctx))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	enabled, err = owner.remoteExecutor.Stores.Alerts.TaskSubscribed(ctx, task.ID)
	require.NoError(t, err)
	require.False(t, enabled)
}

func TestRemoteMentionPeople(t *testing.T) {
	h, e := setupHubHandler(t)
	server, _, owner := fakeRemoteOV(t, "secret")
	stores := owner.remoteExecutor.Stores
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := &models.Project{Name: "Remote team"}
	require.NoError(t, stores.Projects.Create(ctx, project))
	org := service.NewOrganizationService(stores.Organizations, "secret")
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := org.Accept(ctx, token, "remote-bob", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, member.UserID, "viewer"))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Remote"}, "url": {server.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code)
	projectID := remoteid.ID(savedServerID(t, h), project.ID)
	require.Eventually(t, func() bool {
		people, err := h.alertSvc.ListMentionPeople(ctx, projectID, "bob")
		return err == nil && len(people) == 1 && people[0].Username == "remote-bob" && people[0].UserID == member.UserID
	}, 5*time.Second, 20*time.Millisecond)
	ref := "[remote-bob](ov://user/" + member.UserID + ")"
	got, err := h.canonicalTaskMentions(ctx, projectID, ref)
	require.NoError(t, err)
	require.Equal(t, ref, got)
	require.NoError(t, stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, member.UserID, ""))
	_, err = h.canonicalTaskMentions(ctx, projectID, ref)
	require.ErrorContains(t, err, "@remote-bob is no longer available in this project")
	people, err := h.alertSvc.ListMentionPeople(ctx, projectID, "bob")
	require.NoError(t, err)
	require.Empty(t, people)
}
