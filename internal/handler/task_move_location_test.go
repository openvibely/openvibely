package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestTaskMoveLocationFindsRemoteAndDoesNotRevealPrivateTasks(t *testing.T) {
	hub := &remote.Hub{}
	stores := remote.Wrap(teststores.New(t).Stores, &remote.Router{Hub: hub})
	env := wireTestHandler(t, stores, testHandlerOptions{})
	h, e := env.Handler, env.Echo
	h.SetRemote(hub, nil)
	h.SetProjectAccessService(service.NewProjectAccessService(stores.ProjectAccess))
	t.Cleanup(hub.Shutdown)
	srv, _, owner := fakeRemoteOV(t, "secret")
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := createProject(t, owner, "Moved remote task")
	task := createTask(t, owner, project.ID, "Task now remote")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Oldmac"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}).WithContext(ctx))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(ctx)) == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, remoteid.ID(sid, task.ID), h.findMovedTask(ctx, task.ID))
	req := serversRequest(http.MethodGet, "/tasks/"+task.ID, nil).WithContext(ctx)
	req.Header.Del("HX-Request")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	require.Equal(t, "/tasks/"+remoteid.ID(sid, task.ID)+"?tab=chat", rec.Header().Get("Location"))
	// Another user cannot use the owner's saved-server session for discovery.
	other := models.WithPrincipal(t.Context(), models.Principal{UserID: "other-user", OrgID: models.DefaultOrgID})
	require.Empty(t, h.findMovedTask(other, task.ID))
	require.Empty(t, h.findMovedTask(ctx, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	// A present local task is never replaced by another server's copy.
	localProject := createProject(t, h, "Local existing")
	local := createTask(t, h, localProject.ID, "Still local")
	require.Empty(t, h.findMovedTask(ctx, local.ID))
	// An unavailable old server must not prevent finding a connected destination.
	unavailable := remoteid.ID("aaaaaaaaaaaaaaaa", task.ID)
	req = serversRequest(http.MethodGet, "/tasks/"+unavailable, nil).WithContext(ctx)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Header().Get("HX-Location"), remoteid.ID(sid, task.ID))

	// Oldmac is now disconnected. Its stale URL must still reach a local task.
	hub.Close(models.BootstrapUserID, sid)
	for _, suffix := range []string{"", "/detail-status"} {
		req = serversRequest(http.MethodGet, "/tasks/"+remoteid.ID(sid, local.ID)+suffix, nil).WithContext(ctx)
		req.Header.Del("HX-Request")
		req.Header.Set("Accept", "text/html")
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
		require.Equal(t, "/tasks/"+local.ID+"?tab=chat", rec.Header().Get("Location"))
	}
	require.Empty(t, h.findMovedTask(other, remoteid.ID(sid, local.ID)))

}

// Full-page HTMX recovery is handled by HTMX itself, without a mounted composer.
func TestTaskMoveLocationNavigationResponse(t *testing.T) {
	for _, suffix := range []string{"", "/detail-status"} {
		t.Run(suffix, func(t *testing.T) {
			e := echo.New()
			req := httptest.NewRequest(http.MethodGet, "/tasks/old"+suffix, nil)
			req.Header.Set("HX-Request", "true")
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPath("/tasks/:taskId" + suffix)
			require.NoError(t, taskMoveLocationResponse(c, "new"))
			if suffix == "" {
				var location map[string]string
				require.NoError(t, json.Unmarshal([]byte(rec.Header().Get("HX-Location")), &location))
				require.Equal(t, map[string]string{"path": "/tasks/new?tab=chat", "target": "#main-content", "swap": "innerHTML"}, location)
				require.Empty(t, rec.Header().Get("X-Task-Location"))
			} else {
				require.Empty(t, rec.Header().Get("HX-Location"))
				require.Equal(t, "/tasks/new?tab=chat", rec.Header().Get("X-Task-Location"))
			}
		})
	}
}
