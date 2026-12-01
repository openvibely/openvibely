package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/stretchr/testify/require"
)

func TestAllProjectsComposerIncludesRemoteProjects(t *testing.T) {
	h, app := setupHubHandler(t)
	local := createProject(t, h, "Local project")
	remote, _, owner := fakeRemoteOV(t, "secret")
	project := createProject(t, owner, "Remote project")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box"}, "url": {remote.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	serverID := savedServerID(t, h)
	require.Eventually(t, func() bool {
		groups := h.remoteServerGroups(context.Background())
		for _, group := range groups {
			for _, copy := range group.Projects {
				if copy.ID == remoteid.ID(serverID, project.ID) {
					return true
				}
			}
		}
		return false
	}, 5*time.Second, 50*time.Millisecond)
	for _, hx := range []bool{false, true} {
		req := serversRequest(http.MethodGet, "/tasks/new?project_id="+models.AllProjectsID, nil)
		if hx {
			req.Header.Set("HX-Request", "true")
		}
		rec = httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), `data-value="`+local.ID+`"`)
		require.Regexp(t, `data-value="`+serverID+`">Box\s*<span data-server-icon`, rec.Body.String())
		require.Contains(t, rec.Body.String(), `data-value="`+remoteid.ID(serverID, project.ID)+`"`)
	}
}
