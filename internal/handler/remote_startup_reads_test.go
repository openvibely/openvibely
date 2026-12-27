package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

// Hold the first socket attempt open, like an unreachable host whose dial has
// not timed out yet. Local reads must finish before that attempt is released.
func TestConnectingRemoteDoesNotDelayLocalReads(t *testing.T) {
	h, e := setupHubHandler(t)
	backend, _, owner := fakeRemoteOV(t, "secret")
	local := createProject(t, h, "Local workspace")
	localTask := createTask(t, h, local.ID, "Local task")
	other := createProject(t, owner, "Remote workspace")
	remoteTask := createTask(t, owner, other.ID, "Remote task")
	base, err := url.Parse(backend.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(base)
	entered, release := make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events/ws" {
			enteredOnce.Do(func() { close(entered) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(unblock)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Oldmac"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("socket attempt did not start")
	}
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	sid := savedServerID(t, h)
	require.False(t, h.remoteHub().Get(models.BootstrapUserID, sid).Down(), "first attempt has not failed")
	require.Empty(t, h.remoteHub().Servers(models.BootstrapUserID))
	done := make(chan struct{})
	go func() {
		defer close(done)
		groups := h.remoteServerGroups(ctx)
		if len(groups) != 0 {
			t.Error("connecting remote included in project menu")
		}
		tasks, err := h.taskRepo.ListByProject(ctx, models.AllProjectsID, "")
		if err != nil {
			t.Error(err)
			return
		}
		if len(tasks) != 1 || tasks[0].ID != localTask.ID {
			t.Errorf("expected only local task, got %v", tasks)
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		unblock()
		<-done
		t.Fatal("local reads waited for connecting remote")
	}
	unblock()
	require.Eventually(t, func() bool { return len(h.remoteHub().Servers(models.BootstrapUserID)) == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(ctx)) == 1 }, 5*time.Second, 10*time.Millisecond)
	tasks, err := h.taskRepo.ListByProject(ctx, models.AllProjectsID, "")
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	require.Contains(t, tasks[1].ID, remoteTask.ID)
}
