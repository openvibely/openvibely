package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/stretchr/testify/require"
)

func TestAlertHTTPPermissionsAndRevocation(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	ctx := t.Context()
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	project := createProject(t, h, "Alert permissions")
	foreign := createProject(t, h, "Foreign alerts")
	alert := models.Alert{ProjectID: project.ID, Title: "Keep", Type: "custom", Severity: "info"}
	other := models.Alert{ProjectID: foreign.ID, Title: "Other", Type: "custom", Severity: "info"}
	require.NoError(t, h.alertSvc.Create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), &alert))
	require.NoError(t, h.alertSvc.Create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), &other))
	policy, err := tc.stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), project.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, token, "alert-user", "long-password-value", "")
	require.NoError(t, err)
	routes := []struct{ method, path string }{
		{"GET", "/alerts"}, {"GET", "/alerts/:id/details"}, {"GET", "/api/alerts/pending-count"},
		{"POST", "/alerts/:id/read"}, {"POST", "/alerts/:id/approve"}, {"POST", "/alerts/:id/reject"}, {"POST", "/alerts/:id/dismiss"},
		{"POST", "/alerts/read-all"}, {"POST", "/alerts/read-bulk"}, {"DELETE", "/alerts/bulk"}, {"DELETE", "/alerts/:id"}, {"DELETE", "/alerts"},
	}
	e := echo.New()
	e.Use(h.projectAccessBoundary)
	for _, route := range routes {
		e.Add(route.method, route.path, func(c echo.Context) error { return c.NoContent(204) })
	}
	request := func(method, path string, p models.Principal, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(models.WithPrincipal(ctx, p))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, role := range []string{"", "viewer", "editor", "maintainer", "owner"} {
		principal := user.Principal
		if role == "owner" {
			principal = models.Principal{UserID: models.BootstrapUserID}
		} else {
			require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, role))
		}
		for _, route := range routes {
			minimum := 2
			if route.method == "GET" || strings.HasSuffix(route.path, "/read") || route.path == "/alerts/read-all" || route.path == "/alerts/read-bulk" {
				minimum = 1
			}
			want := 404
			if role != "" {
				want = 403
			}
			if authz.Rank(role) >= minimum {
				want = 204
			}
			path := strings.ReplaceAll(route.path, ":id", alert.ID) + "?project_id=" + project.ID
			require.Equal(t, want, request(route.method, path, principal, ""), role+" "+route.path)
		}
	}
	owner := models.Principal{UserID: models.BootstrapUserID}
	require.Equal(t, 404, request("GET", "/alerts/"+other.ID+"/details?project_id="+project.ID, owner, ""))
	require.Equal(t, 400, request("GET", "/api/alerts/pending-count", owner, ""))
	// Exercise real deletion handlers and check that denied mutations leave both rows.
	e.DELETE("/alerts/:id", h.DeleteAlert)
	e.DELETE("/alerts/bulk", h.DeleteAlertsBulk)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, "viewer"))
	require.Equal(t, 403, request("DELETE", "/alerts/"+alert.ID+"?project_id="+project.ID, user.Principal, ""))
	require.Equal(t, 403, request("DELETE", "/alerts/bulk?project_id="+project.ID, user.Principal, `{"ids":["`+alert.ID+`"]}`))
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, "editor"))
	require.Equal(t, http.StatusBadRequest, request("DELETE", "/alerts/bulk?project_id="+project.ID, user.Principal, `{"ids":["`+alert.ID+`","`+other.ID+`"]}`))
	retained, err := h.alertSvc.GetByID(models.WithPrincipal(ctx, owner), project.ID, alert.ID)
	require.NoError(t, err)
	require.NotNil(t, retained)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, ""))
	require.Equal(t, 404, request("GET", "/alerts?project_id="+project.ID, user.Principal, ""))
	// Auth-off middleware supplies this same default owner principal.
	require.Equal(t, 204, request("GET", "/alerts?project_id="+project.ID, owner, ""))
}

func TestOrganizationAlertHTTP(t *testing.T) {
	tc, server := liveTestServer(t)
	h := tc.handler
	h.alertSvc = service.NewAlertService(tc.stores.Alerts, h.broadcaster)
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	owner := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"}
	ctx := models.WithPrincipal(t.Context(), owner)
	project := createProject(t, h, "Channel alerts")
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	token, err := org.Invite(ctx, owner.UserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, token, "channel-viewer", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, owner.UserID, project.ID, user.UserID, "viewer"))
	c := channel.Connection{ID: "support", Provider: "slack", OwnerKind: "organization", OwnerID: owner.OrgID, Scope: "T1", Account: "U1", Enabled: true, CredentialRef: "channel_bots", Revision: 1}
	require.NoError(t, tc.stores.ChannelConnections.Save(ctx, c, 0))
	require.NoError(t, tc.stores.ChannelConnections.Assign(ctx, project.ID, c.ID, true, false, 0))
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "sidebar", ProjectID: models.AllProjectsID, AlertBadge: true})
	client.next(t, "sidebar", "subscribed")
	wantUnread := func(n int) { t.Helper(); require.EqualValues(t, n, client.next(t, "sidebar", "alert_count").Data) }
	wantUnread(0)
	store := tc.stores.Alerts.(interface {
		SetConnectionAlert(context.Context, channel.Connection, string, string, string, bool) (bool, error)
	})
	changed, err := store.SetConnectionAlert(persistence.WithServerMaintenance(ctx), c, "channel_auth", "Slack failure", "Reconnect", true)
	require.NoError(t, err)
	require.True(t, changed)
	h.broadcaster.PublishOrganizationAlertsChanged(owner.OrgID, "")
	wantUnread(1)
	rows, err := h.alertSvc.ListSummariesByProject(ctx, models.AllProjectsID, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	id := rows[0].ID
	e := echo.New()
	e.Use(h.projectAccessBoundary)
	e.GET("/alerts", h.ListAlerts)
	e.GET("/alerts/:id/details", h.GetAlertDetail)
	e.POST("/alerts/:id/read", h.MarkAlertRead)
	e.DELETE("/alerts/:id", h.DeleteAlert)
	request := func(p models.Principal, method, path, scope string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/alerts"+path+"?project_id="+scope, nil).WithContext(models.WithPrincipal(t.Context(), p))
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, want, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	all := models.AllProjectsID
	require.Contains(t, request(owner, "GET", "", all, 200), "/channels#connection-support")
	memberList := request(user.Principal, "GET", "", project.ID, 200)
	require.Contains(t, memberList, "Slack failure")
	require.NotContains(t, memberList, "Open connection")
	request(user.Principal, "GET", "/"+id+"/details", all, 200)
	request(user.Principal, "POST", "/"+id+"/read", all, 200)
	count, err := h.alertSvc.CountUnread(models.WithPrincipal(t.Context(), user.Principal), project.ID)
	require.NoError(t, err)
	require.Zero(t, count)
	request(owner, "DELETE", "/"+id, project.ID, 404)
	request(owner, "POST", "/"+id+"/read", project.ID, 200)
	wantUnread(0)
	require.NoError(t, tc.stores.ChannelConnections.Assign(ctx, project.ID, c.ID, false, false, 1))
	require.NotContains(t, request(user.Principal, "GET", "", all, 200), "Slack failure")
	request(user.Principal, "GET", "/"+id+"/details", all, 404)
	require.Contains(t, request(owner, "GET", "", all, 200), "Slack failure")
}
