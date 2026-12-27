package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/stretchr/testify/require"
)

func TestRemoteWithoutAuthConnectsAndRestores(t *testing.T) {
	h, e, stores := setupPersistentHubHandler(t)
	owner, remoteEcho, _, env := setupTestHandlerWithStores(t)
	access := &authz.Authorizer{Store: env.Stores.ProjectAccess}
	owner.SetRemote(nil, &remote.Executor{Stores: env.Stores, Projects: authz.NewProjectStore(env.Stores.Projects, access), Authorizer: access})
	var unavailable atomic.Bool
	var logins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			logins.Add(1)
			w.WriteHeader(500)
			return
		}
		if unavailable.Load() {
			w.WriteHeader(503)
			return
		}
		if r.URL.Path == "/auth/me" {
			_, _ = w.Write([]byte(`{"authenticated":false}`))
			return
		}
		remoteEcho.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID})))
	}))
	defer srv.Close()
	createProject(t, owner, "Anonymous remote")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"No auth"}, "url": {srv.URL}}))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "Connected")
	id := savedServerID(t, h)
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(preferenceOwnerContext(t))) > 0 }, 5*time.Second, 20*time.Millisecond)
	// Restart while the remote is temporarily unavailable. The cookie-free session
	// must survive persistence and retry once the remote comes back.
	unavailable.Store(true)
	restarted := restartedHandler(t, stores)
	restarted.RestoreRemoteSessions(context.Background())
	require.NotNil(t, restarted.remoteSessions.get(models.BootstrapUserID, id))
	unavailable.Store(false)
	require.Eventually(t, func() bool { return len(restarted.remoteServerGroups(preferenceOwnerContext(t))) > 0 }, 10*time.Second, 20*time.Millisecond)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers/"+id+"/connect", url.Values{}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Zero(t, logins.Load())
}

func TestRemoteWithoutCredentialsRequiresSignIn(t *testing.T) {
	h, e := setupHubHandler(t)
	srv, _, _ := fakeRemoteOV(t, "secret")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Protected"}, "url": {srv.URL}}))
	require.Contains(t, rec.Header().Get("HX-Trigger"), "requires a username and password")
	id := savedServerID(t, h)
	require.Nil(t, h.remoteSessions.get(models.BootstrapUserID, id))
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers/"+id+"/connect", url.Values{}))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "requires a username and password")
}

func TestAuthOffRemoteOwnerFromMiddleware(t *testing.T) {
	tc, e := organizationTestApp(t, false)
	hub := &remote.Hub{}
	t.Cleanup(hub.Shutdown)
	tc.handler.SetRemote(hub, nil)
	srv, _, _ := fakeRemoteOV(t, "secret")
	rec := orgRequest(e, http.MethodPost, "/servers", url.Values{"name": {"Box"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	id := savedServerID(t, tc.handler)
	require.True(t, tc.handler.remoteSignedIn(preferenceOwnerContext(t), id))
	require.False(t, tc.handler.remoteSignedIn(t.Context(), id))
}
