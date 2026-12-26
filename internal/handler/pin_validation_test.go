package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
)

func TestPinValidationWhileRemoteCatalogLoads(t *testing.T) {
	te := newTabEnv(t)
	local := createProject(t, te.h, "New local pin")
	backend, _, owner := fakeRemoteOV(t, "secret")
	project := createProject(t, owner, "Existing remote project")
	base, err := url.Parse(backend.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(base)
	release := make(chan struct{})
	// Complete the connection handshake, but withhold project discovery. This
	// reproduces the interval in which a connected server has no cached list.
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
		_ = wsjson.Write(r.Context(), ws, remote.Frame{Event: "ready"})
		<-release
	}))
	t.Cleanup(srv.Close)
	server := te.addServer(t, "Starting remote", srv.URL)
	t.Cleanup(func() { te.h.remoteHub().Close(models.BootstrapUserID, server) })
	t.Cleanup(func() { close(release) })
	require.Eventually(t, func() bool {
		return te.h.remoteHub().Get(models.BootstrapUserID, server).Connected()
	}, time.Second, 5*time.Millisecond)

	remoteID := remoteid.ID(server, project.ID)
	repoKey := "github.com/acme/remote-only"
	sharedID := models.SharedProjectID(repoKey)
	key := remoteSessionKey{models.BootstrapUserID, server}
	known := []pages.RemoteProject{{ID: remoteID, ServerID: server, Name: project.Name, RepoKey: repoKey}}
	seedPins := func() {
		data, err := json.Marshal([]string{remoteID, sharedID})
		require.NoError(t, err)
		require.NoError(t, te.h.settingsRepo.Set(te.ctx, uiPreferencePinnedProjectIDsKey, string(data)))
	}
	cases := []struct {
		name     string
		snapshot *remoteProjectsCache
		keep     bool
	}{
		{"not received", nil, true},
		{"invalidated", &remoteProjectsCache{projects: known}, true},
		{"expired", &remoteProjectsCache{at: time.Now().Add(-time.Minute), projects: known}, true},
		{"loaded existing", &remoteProjectsCache{at: time.Now(), projects: known}, true},
		{"loaded missing", &remoteProjectsCache{at: time.Now(), projects: []pages.RemoteProject{{ID: remoteid.ID(server, "another"), Name: "Another project"}}}, false},
		{"loaded empty", &remoteProjectsCache{at: time.Now()}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			te.h.remoteSessions.Lock()
			delete(te.h.remoteSessions.projects, key)
			if tc.snapshot != nil {
				if te.h.remoteSessions.projects == nil {
					te.h.remoteSessions.projects = map[remoteSessionKey]remoteProjectsCache{}
				}
				te.h.remoteSessions.projects[key] = *tc.snapshot
			}
			te.h.remoteSessions.Unlock()
			availability := te.h.workspaceAvailability(te.ctx, te.h.remoteServerGroups(te.ctx))
			require.NotNil(t, availability)
			pending := tc.snapshot == nil || time.Since(tc.snapshot.at) >= 30*time.Second
			require.Equal(t, pending, availability.RepositoriesPending)
			if pending {
				require.Equal(t, []string{server}, availability.WaitingServers)
			} else {
				require.Empty(t, availability.WaitingServers)
			}
			seedPins()
			start := time.Now()
			te.pin(t, remoteID, local.ID, sharedID)
			require.Less(t, time.Since(start), 500*time.Millisecond, "saving pins waited for the remote")
			want := []string{local.ID}
			if tc.keep {
				want = []string{remoteID, local.ID, sharedID}
			}
			require.Equal(t, want, te.h.pinnedProjectIDs(te.ctx))
			// Deliberate unpinning still replaces the full saved list; neither
			// the old database value nor a delayed snapshot may restore a pin.
			te.pin(t, local.ID)
			require.Equal(t, []string{local.ID}, te.h.pinnedProjectIDs(te.ctx))

			// Pin the repository for the first time: the picker can still
			// offer it from the last loaded list while that list refreshes.
			start = time.Now()
			te.pin(t, local.ID, sharedID)
			require.Less(t, time.Since(start), 500*time.Millisecond)
			want = []string{local.ID}
			if tc.snapshot != nil {
				for _, p := range tc.snapshot.projects {
					if p.RepoKey == repoKey {
						want = append(want, sharedID)
						break
					}
				}
			}
			require.Equal(t, want, te.h.pinnedProjectIDs(te.ctx), "new pins must use the last loaded list")
			te.pin(t, local.ID)
			require.Equal(t, []string{local.ID}, te.h.pinnedProjectIDs(te.ctx))
		})
	}
	t.Run("offline", func(t *testing.T) {
		te.h.remoteHub().Close(models.BootstrapUserID, server)
		seedPins()
		te.pin(t, remoteID, local.ID, sharedID)
		require.Equal(t, []string{remoteID, local.ID, sharedID}, te.h.pinnedProjectIDs(te.ctx))
		te.pin(t, local.ID)
		require.Equal(t, []string{local.ID}, te.h.pinnedProjectIDs(te.ctx))
	})
}
