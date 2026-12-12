package handler

import (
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
}
