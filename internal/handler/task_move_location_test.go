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
	require.Equal(t, TaskRef{TaskID: remoteid.ID(sid, task.ID), ProjectID: remoteid.ID(sid, project.ID)}, h.findMovedTask(ctx, task.ID))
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
	presence := func(sourceProject, sourceTask string) string {
		t.Helper()
		query := url.Values{"project_id": {sourceProject}, "task_id": {sourceTask}}
		request := httptest.NewRequest(http.MethodGet, "/tasks/presence?"+query.Encode(), nil).WithContext(ctx)
		response := httptest.NewRecorder()
		e.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		return response.Body.String()
	}
	// The source no longer has a row after retirement. Reconnect must
	// recover the authorized destination in either direction.
	remoteProject, remoteTask := remoteid.ID(sid, project.ID), remoteid.ID(sid, task.ID)
	require.JSONEq(t, `{"missing":[],"moved":{"`+task.ID+`":{"task_id":"`+remoteTask+`","project_id":"`+remoteProject+`"}}}`, presence(localProject.ID, task.ID))
	require.JSONEq(t, `{"missing":[],"moved":{"`+remoteid.ID(sid, local.ID)+`":{"task_id":"`+local.ID+`","project_id":"`+localProject.ID+`"}}}`, presence(remoteProject, remoteid.ID(sid, local.ID)))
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
	require.JSONEq(t, `{"missing":[]}`, presence(localProject.ID, task.ID))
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
	for _, suffix := range []string{"", "/detail-status", "?task_pane=1"} {
		t.Run(suffix, func(t *testing.T) {
			e := echo.New()
			req := httptest.NewRequest(http.MethodGet, "/tasks/old"+suffix, nil)
			req.Header.Set("HX-Request", "true")
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPath("/tasks/:taskId")
			if suffix == "/detail-status" {
				c.SetPath("/tasks/:taskId/detail-status")
			}
			c.SetParamNames("taskId")
			c.SetParamValues("old")
			require.NoError(t, taskMoveLocationResponse(c, TaskRef{TaskID: "new", ProjectID: "destination"}))
			if suffix == "" {
				var location map[string]string
				require.NoError(t, json.Unmarshal([]byte(rec.Header().Get("HX-Location")), &location))
				require.Equal(t, map[string]string{"path": "/tasks/new?tab=chat", "target": "#main-content", "swap": "innerHTML"}, location)
				require.Empty(t, rec.Header().Get("X-Task-Location"))
			} else {
				require.Empty(t, rec.Header().Get("HX-Location"))
				require.Equal(t, "old", rec.Header().Get("X-Task-Location-Source"))
				require.Equal(t, "destination", rec.Header().Get("X-Task-Handoff-Project"))
				require.Equal(t, "/tasks/new?tab=chat", rec.Header().Get("X-Task-Location"))
			}
		})
	}
}
