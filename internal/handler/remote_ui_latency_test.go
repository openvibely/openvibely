package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/stretchr/testify/require"
)

// An established socket that stops answering reads is different from a failed
// dial: it continues to be selected by the hub until its watchdog fires.
func TestLocalUIPagesDoNotWaitForUnresponsiveRemote(t *testing.T) {
	te := newTabEnv(t)
	backend, _, owner := fakeRemoteOV(t, "secret")
	local := createProject(t, te.h, "Local")
	other := createProject(t, owner, "Remote")
	setRepoURL(t, te.h, local.ID, fooRepo)
	setRepoURL(t, owner, other.ID, fooRepo)
	task := createTask(t, te.h, local.ID, "Local work")
	createAlert(t, te.h, local.ID, "Local unread alert")
	base, _ := url.Parse(backend.URL)
	proxy := httputil.NewSingleHostReverseProxy(base)
	var stalled atomic.Bool
	var reads atomic.Int32
	var projectionChanges atomic.Int32
	hub := te.h.remoteHub()
	onChange := hub.OnProjectionChange
	hub.OnProjectionChange = func(user, server string) {
		onChange(user, server)
		projectionChanges.Add(1)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events/ws" {
			proxy.ServeHTTP(w, r)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live"}})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx := models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID})
		if wsjson.Write(ctx, ws, remote.Frame{Event: "ready"}) != nil {
			return
		}
		projects, _ := owner.remoteExecutor.Projects.ListAPIProjects(ctx)
		data, _ := json.Marshal(projects)
		if wsjson.Write(ctx, ws, remote.Frame{Event: "repository_projects", Data: data}) != nil {
			return
		}
		for {
			var cmd struct {
				Op   string      `json:"op"`
				ID   string      `json:"id"`
				Read remote.Read `json:"read"`
			}
			if wsjson.Read(ctx, ws, &cmd) != nil {
				return
			}
			if cmd.Op != "read" {
				continue
			}
			reads.Add(1)
			if stalled.Load() {
				continue
			}
			result := owner.remoteExecutor.Run(ctx, cmd.Read)
			data, _ := json.Marshal(result)
			if wsjson.Write(ctx, ws, remote.Frame{ID: cmd.ID, Event: "result", Data: data}) != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	sid := te.addServer(t, "Stalled", srv.URL)
	t.Cleanup(func() { te.h.remoteHub().Close(models.BootstrapUserID, sid) })
	require.Eventually(t, func() bool { return len(te.h.sharedProjects(te.ctx, te.h.remoteServerGroups(te.ctx))) == 1 }, 5*time.Second, 10*time.Millisecond)
	workspace := te.h.sharedTabOf(te.ctx, local.ID)
	require.NotEmpty(t, workspace)
	stalled.Store(true)
	te.h.remoteSessions.serverChanged(models.BootstrapUserID, sid)
	endpoints := []string{
		"/ui/project-catalog?current=" + workspace,
		"/tasks/" + task.ID + "?project_id=" + workspace,
		"/tasks/" + task.ID + "/detail-status?project_id=" + workspace,
		"/tasks/" + task.ID + "/changes?project_id=" + workspace,
		"/chat/input-requests?project_id=" + local.ID,
		"/alerts/unread-count?project_id=" + workspace,
		"/events/running-executions",
	}
	for _, endpoint := range endpoints {
		t.Run(endpoint, func(t *testing.T) {
			req := signedIn(httptest.NewRequest(http.MethodGet, endpoint, nil))
			req.Header.Set("HX-Request", "true")
			rec := httptest.NewRecorder()
			start := time.Now()
			te.e.ServeHTTP(rec, req)
			elapsed := time.Since(start)
			t.Logf("response in %v", elapsed)
			require.Less(t, elapsed, 500*time.Millisecond, "UI waited for a remote")
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			if strings.HasPrefix(endpoint, "/alerts/unread-count") {
				require.Contains(t, rec.Body.String(), ">1</span>")
				require.Contains(t, rec.Body.String(), `data-remote-stale="true"`)
			}
		})
	}
	require.Eventually(t, func() bool { return reads.Load() > 0 }, time.Second, 5*time.Millisecond)
	// A failed read must not mark a still-connected peer offline. Cached data
	// remains usable while the read backs off independently.
	require.Eventually(t, func() bool { return projectionChanges.Load() > 0 }, 3*time.Second, 10*time.Millisecond)
	require.False(t, te.h.remoteDown(te.ctx, sid))
	// Actual connection loss still shows cached project names as offline.
	te.h.remoteHub().Close(models.BootstrapUserID, sid)

	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	groups := te.h.navigationServers(ctx, te.h.remoteServerGroups(ctx))
	require.Len(t, groups, 1)
	require.True(t, groups[0].Offline)
	require.NotEmpty(t, groups[0].Projects)
}
