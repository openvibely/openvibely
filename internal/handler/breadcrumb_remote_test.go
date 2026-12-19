package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/stretchr/testify/require"
)

func TestTaskBreadcrumbCombinesServersRegardlessOfCurrentTask(t *testing.T) {
	h, e := setupHubHandler(t)
	backend, _, owner := fakeRemoteOV(t, "secret")
	local := createProject(t, h, "Breadcrumb workspace")
	other := createProject(t, owner, "Breadcrumb workspace")
	const repo = "https://github.com/acme/breadcrumb.git"
	setRepoURL(t, h, local.ID, repo)
	setRepoURL(t, owner, other.ID, repo)
	second := createProject(t, h, "Another checkout")
	setRepoURL(t, h, second.ID, repo)
	sibling := createTask(t, h, second.ID, "Another breadcrumb checkout")
	// More local rows than the menu limit must not crowd out newer remote rows.
	for i := 0; i < 25; i++ {
		createTask(t, h, local.ID, fmt.Sprintf("Older local %02d", i))
	}
	// SQLite task timestamps have second precision. Separate the newer rows
	// from the crowded older list so recency, not random IDs, decides the cutoff.
	time.Sleep(time.Second)
	localTask := createTask(t, h, local.ID, "Local breadcrumb current")
	remoteTask := createTask(t, owner, other.ID, "Remote breadcrumb recent")
	unrelated := createProject(t, owner, "Unrelated")
	createTask(t, owner, unrelated.ID, "Must not leak")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Oldmac"}, "url": {backend.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool {
		groups := h.sharedProjects(context.Background(), h.remoteServerGroups(context.Background()))
		return len(groups) == 1 && len(groups[0].Members) == 3
	}, 5*time.Second, 50*time.Millisecond)
	group := h.sharedProjects(context.Background(), h.remoteServerGroups(context.Background()))[0].ID
	remoteID := remoteid.ID(savedServerID(t, h), remoteTask.ID)
	for _, origin := range []string{"", local.ID, second.ID} {
		q := url.Values{"project_id": {group}, "search": {"breadcrumb"}, "mention_project": {origin}}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?"+q.Encode(), nil)))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), remoteTask.Title)
		for _, task := range []struct{ id, title string }{{local.ID, localTask.Title}, {second.ID, sibling.Title}} {
			if origin == "" || origin == task.id {
				require.Contains(t, rec.Body.String(), task.title)
			} else {
				require.NotContains(t, rec.Body.String(), task.title)
			}
		}
	}
	for _, current := range []string{localTask.ID, remoteID} {
		for _, scope := range []string{group, models.AllProjectsID} {
			for _, search := range []string{"", "breadcrumb"} {
				t.Run(scope+"/"+current+"/"+search, func(t *testing.T) {
					rec := httptest.NewRecorder()
					q := url.Values{"project_id": {scope}, "current_id": {current}, "search": {search}}
					e.ServeHTTP(rec, signedIn(httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?"+q.Encode(), nil)))
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					require.Contains(t, rec.Body.String(), localTask.Title)
					require.Contains(t, rec.Body.String(), remoteTask.Title)
					require.Contains(t, rec.Body.String(), "/tasks/"+remoteID)
					require.Contains(t, rec.Body.String(), `data-selector-project="`+remoteid.ID(savedServerID(t, h), other.ID)+`"`)
					require.Contains(t, rec.Body.String(), `aria-selected="true"`)
					if scope == group {
						require.NotContains(t, rec.Body.String(), "Must not leak")
					}
				})
			}
		}
	}
}
