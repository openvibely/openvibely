package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/stretchr/testify/require"
)

func TestSharedProjectAlertActionsReachRemoteCopy(t *testing.T) {
	h, e := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	const repo = "https://github.com/acme/foo.git"
	ctx := targetOwnerContext(t)

	localProject := createProject(t, h, "Foo")
	setRepoURL(t, h, localProject.ID, repo)
	remoteProject := createProject(t, owner, "Foo")
	setRepoURL(t, owner, remoteProject.ID, repo)
	unrelated := createProject(t, owner, "Unrelated")

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	serverID := savedServerID(t, h)
	require.Eventually(t, func() bool {
		return len(h.sharedProjects(ctx, h.remoteServerGroups(ctx))) == 1
	}, 5*time.Second, 50*time.Millisecond)
	scope := "?project_id=" + h.sharedProjects(ctx, h.remoteServerGroups(ctx))[0].ID

	newAlert := func(on *Handler, projectID string) *models.Alert {
		a := &models.Alert{ProjectID: projectID, Title: "CI failed", Type: models.AlertTaskFailed, Severity: models.SeverityError}
		require.NoError(t, on.alertSvc.Create(ctx, a))
		return a
	}
	send := func(method, path string, ids ...string) *httptest.ResponseRecorder {
		body, err := json.Marshal(bulkIDsRequest{IDs: ids})
		require.NoError(t, err)
		req := httptest.NewRequest(method, path+scope, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://example.com")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(req))
		return rec
	}
	requireDeleted := func(on *Handler, a *models.Alert) {
		t.Helper()
		_, err := on.alertSvc.GetByID(ctx, a.ProjectID, a.ID)
		require.ErrorIs(t, err, persistence.ErrAlertNotFound)
	}
	requireRead := func(a *models.Alert) {
		t.Helper()
		reader := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
		got, err := owner.alertSvc.GetByID(reader, a.ProjectID, a.ID)
		require.NoError(t, err)
		require.True(t, got.IsRead)
	}

	t.Run("bulk", func(t *testing.T) {
		localAlert, remoteAlert := newAlert(h, localProject.ID), newAlert(owner, remoteProject.ID)
		remoteID := remoteid.ID(serverID, remoteAlert.ID)
		rec := send(http.MethodPost, "/alerts/read-bulk", remoteID)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		requireRead(remoteAlert)
		rec = send(http.MethodDelete, "/alerts/bulk", localAlert.ID, remoteID)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		requireDeleted(h, localAlert)
		requireDeleted(owner, remoteAlert)
	})

	t.Run("single", func(t *testing.T) {
		a := newAlert(owner, remoteProject.ID)
		path := "/alerts/" + remoteid.ID(serverID, a.ID)
		rec := send(http.MethodPost, path+"/read")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		requireRead(a)
		rec = send(http.MethodDelete, path)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		requireDeleted(owner, a)
	})

	t.Run("other remote projects stay out of scope", func(t *testing.T) {
		a := newAlert(owner, unrelated.ID)
		id := remoteid.ID(serverID, a.ID)
		require.GreaterOrEqual(t, send(http.MethodDelete, "/alerts/bulk", id).Code, 400)
		require.GreaterOrEqual(t, send(http.MethodDelete, "/alerts/"+id).Code, 400)
		_, err := owner.alertSvc.GetByID(ctx, unrelated.ID, a.ID)
		require.NoError(t, err)
	})
}
