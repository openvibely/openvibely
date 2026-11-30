package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

func TestProjectCatalogIncludesSavedServerIcons(t *testing.T) {
	h, e := setupHubHandler(t)
	backend, _, owner := fakeRemoteOV(t, "secret")
	local := createProject(t, h, "Shared")
	remote := createProject(t, owner, "Shared")
	standalone := createProject(t, owner, "Remote only")
	const repo = "https://github.com/acme/catalog-icons.git"
	setRepoURL(t, h, local.ID, repo)
	setRepoURL(t, owner, remote.ID, repo)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Oldmac"}, "url": {backend.URL}, "username": {"alice"}, "password": {"secret"}, "icon": {"spider"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool {
		return len(h.sharedProjects(context.Background(), h.remoteServerGroups(context.Background()))) == 1
	}, 5*time.Second, 50*time.Millisecond)
	var icon strings.Builder
	require.NoError(t, layout.ServerIcon("spider", "server").Render(context.Background(), &icon))
	group := h.sharedProjects(context.Background(), h.remoteServerGroups(context.Background()))[0].ID
	remoteID := remoteid.ID(savedServerID(t, h), standalone.ID)
	for _, current := range []string{local.ID, group, remoteID} {
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(httptest.NewRequest(http.MethodGet, "/ui/project-catalog?current="+url.QueryEscape(current), nil)))
		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		for _, id := range []string{group, remoteID} {
			start := strings.Index(body, `data-project-id="`+id+`"`)
			require.NotEqual(t, -1, start)
			row := strings.SplitN(body[start:], "</button>", 2)[0]
			require.Contains(t, row, icon.String(), "catalog row %s must retain the saved icon", id)
			require.Contains(t, row, `aria-label="Oldmac"`)
		}
		require.Contains(t, body, ">Local</span>")
	}
}
