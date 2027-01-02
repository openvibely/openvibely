package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

type countedProjectLookup struct {
	persistence.ProjectStore
	calls atomic.Int32
}

func (s *countedProjectLookup) ListAPIProjects(ctx context.Context) ([]models.ProjectAPIItem, error) {
	s.calls.Add(1)
	return s.ProjectStore.ListAPIProjects(ctx)
}

type emptyCatalogStore struct {
	persistence.ProjectStore
	err error
}

func (s emptyCatalogStore) ListAPIProjects(context.Context) ([]models.ProjectAPIItem, error) {
	return nil, s.err
}

func TestWorkspaceCleanupRequiresCompleteCatalog(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	project := createProject(t, h, "Keep this tab")
	ctx := withProjectLookups(targetOwnerContext(t))
	projects, err := h.projectSvc.ListSelectorOptions(ctx)
	require.NoError(t, err)
	renderTabs := func(options []models.Project) string {
		var page strings.Builder
		prefs := layout.UIPreferences{WorkspaceAvailability: h.workspaceAvailability(ctx, nil)}
		require.NoError(t, layout.DesktopProjectTabs(options, project.ID).Render(layout.WithUIPreferences(ctx, prefs), &page))
		return page.String()
	}
	refresh := func(query string) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/ui/project-catalog"+query, nil).WithContext(ctx)
		require.NoError(t, h.ProjectCatalog(e.NewContext(req, rec)))
		return rec.Body.String()
	}
	const cleanup = `id="workspace-availability"`
	require.NotContains(t, refresh(""), cleanup)
	require.Contains(t, refresh("?workspace=1"), cleanup)
	require.NotContains(t, renderTabs(nil), cleanup)
	require.NotContains(t, renderTabs([]models.Project{models.AllProjectsOption()}), cleanup)
	require.Contains(t, renderTabs(projects), cleanup)
	h.projectSvc = service.NewProjectService(emptyCatalogStore{h.projectRepo, context.DeadlineExceeded})
	ctx = withProjectLookups(targetOwnerContext(t))
	h.repoGroups(ctx, nil) // The failed lookup can already be cached when the shell renders.
	require.NotContains(t, renderTabs(projects), cleanup)
	require.NotContains(t, refresh("?workspace=1"), cleanup)
	require.True(t, h.repositoryLookupsPending(ctx))
	h.projectSvc = service.NewProjectService(emptyCatalogStore{h.projectRepo, nil})
	ctx = withProjectLookups(targetOwnerContext(t))
	require.Contains(t, renderTabs(nil), cleanup, "successful empty catalog must still remove revoked tabs")
}

func TestBrowserFunctional_WorkspaceIncompleteSelectorBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	prefs := layout.UIPreferences{
		WorkspaceAvailability: &layout.WorkspaceAvailability{LocalProjects: []models.ProjectAPIItem{{ID: "a"}, {ID: "b"}}},
		PinnedProjectIDs:      []string{"a", "b"},
		WorkspaceTabs:         `{"version":1,"selected":"a","tabs":[{"id":"a","kind":"project","project_id":"a"},{"id":"b","kind":"project","project_id":"b"}]}`,
	}
	ctx := layout.WithUIPreferences(t.Context(), prefs)
	var loads atomic.Int32
	runLiveBrowser(t, handlerTestChromePath(t), "/chat", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat" {
			http.NotFound(w, r)
			return
		}
		var projects []models.Project
		if loads.Add(1) > 1 {
			projects = []models.Project{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}}
		}
		var page strings.Builder
		if err := layout.Base("Chat", projects, "a").Render(ctx, &page); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(strings.Replace(page.String(), "<head>", `<head><script>
 const originalFetch = window.fetch;
 const writes = [];
 window.fetch = (url, options) => {
   if (url === '/ui/preferences') {
     const data = JSON.parse(options.body);
     if (data.workspace_tabs || data.pinned_project_ids) writes.push(data);
     return Promise.resolve(new Response(null,{status:204}));
   }
   return originalFetch(url, options);
 };
 window.addEventListener('load',()=>{
   const report = body => fetch('/browser-result',{method:'POST',body});
   if (!window.openVibelyTaskTabs) return report('tabs not installed');
   if (!sessionStorage.checked) {
     window.openVibelyProjectTabsRender();
     window.openVibelyProjectTabsSync();
     if (writes.length) return report('incomplete selector saved '+JSON.stringify(writes));
     const select = document.getElementById('project-selector');
     select.add(new Option('A','a')); select.add(new Option('B','b'));
     select.value='a';
     window.openVibelyProjectTabsRender();
     window.dispatchEvent(new CustomEvent('openvibely-project-catalog-updated',{detail:{availability:{textContent:'{}'}}}));
     if (!document.querySelector('[data-project-tab="b"]')) return report('lost background pin on recovery');
     select.value='b';window.openVibelyProjectTabsSync();
     if (window.openVibelyTaskTabs.snapshot().selected !== 'b') return report('sync did not resume');
     sessionStorage.checked='yes';location.reload();return;
   }
   const tabs=Array.from(document.querySelectorAll('[data-project-tab]'),el=>el.dataset.projectTab);
   report(tabs.join(',')==='a,b'?'pass':'restored '+tabs);
 });
 </script>`, 1)))
	}))
}

func TestBrowserFunctional_WorkspaceTaskCatalogRecoveryBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	ctx := layout.WithUIPreferences(t.Context(), layout.UIPreferences{
		WorkspaceAvailability: &layout.WorkspaceAvailability{LocalProjects: []models.ProjectAPIItem{{ID: "a"}}, WaitingServers: []string{"bbbbbbbbbbbbbbbb"}, RepositoriesPending: true},
		PinnedProjectIDs:      []string{"a", "removed", "r-bbbbbbbbbbbbbbbb-p"},
		WorkspaceTabs:         `{"version":1,"selected":"saved","tabs":[{"id":"a","kind":"project","project_id":"a"},{"id":"removed","kind":"project","project_id":"removed"},{"id":"saved","kind":"split","focused_task_id":"gone","tasks":[{"task_id":"gone","project_id":"removed"},{"task_id":"one","project_id":"a"}]},{"id":"offline","kind":"task","tasks":[{"task_id":"remote","project_id":"r-bbbbbbbbbbbbbbbb-p"}]}]}`,
	})
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ui/project-catalog" {
			if r.URL.Query().Get("workspace") != "1" {
				t.Error("missing availability request")
			}
			if err := layout.ProjectCatalog([]models.Project{{ID: "a", Name: "A"}}, "a").Render(ctx, w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path == "/chat" {
			w.Write([]byte(`<div id="new-page">Chat</div>`))
			return
		}
		if r.URL.Path != "/tasks" {
			http.NotFound(w, r)
			return
		}
		var page strings.Builder
		if err := layout.Base("Tasks", nil, "a").Render(ctx, &page); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(strings.Replace(page.String(), "<head>", `<head><script>
 window.addEventListener('load',async()=>{
  const report=body=>fetch('/browser-result',{method:'POST',body});
  try {
   const tabs=window.openVibelyTaskTabs;
   if (tabs.snapshot().selected!=='saved'||document.querySelector('[data-workspace-tab-host]')) return report('expected deferred task');
   const restore=tabs.restore;
   let calls=0;
   tabs.restore=()=>{calls++;restore()};
   const navigate=location.hash==='#navigate';
   if (navigate) await htmx.ajax('GET','/chat',{target:'#main-content',swap:'innerHTML'});
   window.dispatchEvent(new CustomEvent('openvibely-project-catalog-updated',{detail:{availability:null}}));
   if (calls||!tabs.hasTask('one')||!tabs.hasTask('gone')) return report('incomplete refresh changed the workspace');
   const refreshed=new Promise(resolve=>window.addEventListener('openvibely-project-catalog-updated',resolve,{once:true}));
   window.dispatchEvent(new Event('openvibely-servers-changed'));
   await refreshed;
   window.dispatchEvent(new Event('openvibely-project-catalog-updated'));
   const saved=JSON.parse(document.documentElement.dataset.workspaceTabs);
   if (tabs.hasTask('gone')||saved.tabs.some(tab=>tab.project_id==='removed'||tab.tasks?.some(ref=>ref.task_id==='gone'))) return report('revoked tab survived recovery');
   if (!tabs.hasTask('remote')||!tabs.hasTask('one')) return report('available or offline task lost');
   if (navigate) return report(!calls&&document.getElementById('new-page')?'pass':'interrupted newer navigation');
   if (calls!==1||new URL(location.href).searchParams.get('workspace_task')!=='one'||!document.querySelector('[data-workspace-tab-host]')) return report('task restoration count '+calls+' at '+location.href);
   report('pass');
  } catch(e) { report(String(e)+' '+e.stack); }
 });
 </script>`, 1)))
	})
	// Use separate browser sessions so pending saves cannot seed the next case.
	t.Run("restore", func(t *testing.T) {
		runLiveBrowser(t, handlerTestChromePath(t), "/tasks?resume=organization", app)
	})
	t.Run("navigate", func(t *testing.T) {
		runLiveBrowser(t, handlerTestChromePath(t), "/tasks#navigate", app)
	})
}

func TestProjectLookupRequestReuse(t *testing.T) {
	h, _, _ := setupTestHandler(t)
	project := createProject(t, h, "Project 1")
	setRepoURL(t, h, project.ID, "https://example.com/team/project.git")
	counter := &countedProjectLookup{ProjectStore: h.projectRepo}
	h.projectSvc = service.NewProjectService(counter)
	ctx := withProjectLookups(targetOwnerContext(t))
	id := models.SharedProjectID("example.com/team/project")
	require.NotNil(t, h.sharedProject(ctx, id))
	require.NotNil(t, h.virtualProject(ctx, id))
	require.NotEmpty(t, h.repoGroups(layout.WithDesktopMode(ctx, true), nil))
	require.EqualValues(t, 1, counter.calls.Load())
	require.NotNil(t, h.sharedProject(withProjectLookups(targetOwnerContext(t)), id))
	require.EqualValues(t, 2, counter.calls.Load(), "a new request must read current data")
	// A changed principal or routing scope cannot reuse another caller's result.
	selectMap := func(c *projectLookupCache) map[string][]layout.SharedProject { return c.groups }
	calls := 0
	load := func() []layout.SharedProject { calls++; return nil }
	root := withProjectLookups(targetOwnerContext(t))
	memoProjectLookup(root, selectMap, load)
	memoProjectLookup(models.WithPrincipal(root, models.Principal{UserID: "another-user"}), selectMap, load)
	memoProjectLookup(remote.WithServer(root, "0123456789abcdef"), selectMap, load)
	memoProjectLookup(models.WithScopeProjects(root, []string{project.ID}), selectMap, load)
	require.Equal(t, 4, calls)
}

func TestRemoteRepositoryIdentityPushUpdatesCachedProjects(t *testing.T) {
	h, e := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	project := createProject(t, owner, "Project 1")
	other := createProject(t, owner, "Project 2")
	setRepoURL(t, owner, other.ID, "https://example.com/team/other.git")
	var deltas atomic.Int32
	originalDelta := h.remoteHub().OnProjectChanges
	h.remoteHub().OnProjectChanges = func(user, server string, changes remote.ProjectChanges) {
		originalDelta(user, server, changes)
		deltas.Add(1)
	}
	setRepoURL(t, owner, project.ID, "https://example.com/team/project.git")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Remote 1"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	key := remoteSessionKey{models.BootstrapUserID, sid}
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.Eventually(t, func() bool {
		groups := h.remoteServerGroups(ctx)
		return len(groups) > 0 && len(groups[0].Projects) > 0
	}, 5*time.Second, 10*time.Millisecond)
	has := func(want string) bool {
		h.remoteSessions.Lock()
		defer h.remoteSessions.Unlock()
		for _, p := range h.remoteSessions.projects[key].projects {
			if p.Name == "Project 1" {
				return p.RepoKey == want
			}
		}
		return false
	}
	require.True(t, has("example.com/team/project"))
	// Do not poll project APIs: only the pushed snapshot may change this cache.
	setRepoURL(t, owner, project.ID, "https://example.com/team/changed.git")
	require.Eventually(t, func() bool { return has("example.com/team/changed") }, 5*time.Second, 10*time.Millisecond)
	// Removing the saved URL starts a background disk lookup on the OWNER.
	root := t.TempDir()
	output, initErr := exec.Command("git", "init", "-q", root).CombinedOutput()
	require.NoError(t, initErr, string(output))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[remote \"origin\"]\n url = https://example.com/team/from-disk.git\n"), 0600))
	p, err := owner.projectSvc.GetByID(targetOwnerContext(t), project.ID)
	require.NoError(t, err)
	p.RepoURL = ""
	p.RepoPath = root
	require.NoError(t, owner.projectSvc.Update(targetOwnerContext(t), p))
	require.Eventually(t, func() bool { return has("example.com/team/from-disk") }, 5*time.Second, 10*time.Millisecond)
	p.RepoPath = ""
	require.NoError(t, owner.projectSvc.Update(targetOwnerContext(t), p))
	require.Eventually(t, func() bool { return has("") }, 5*time.Second, 10*time.Millisecond)
	require.Greater(t, deltas.Load(), int32(0), "subsequent updates must be deltas")
	require.NoError(t, owner.projectSvc.Delete(targetOwnerContext(t), project.ID))
	require.Eventually(t, func() bool {
		h.remoteSessions.Lock()
		defer h.remoteSessions.Unlock()
		foundOther := false
		for _, p := range h.remoteSessions.projects[key].projects {
			if p.Name == "Project 1" {
				return false
			}
			if p.Name == "Project 2" {
				foundOther = true
			}
		}
		return foundOther
	}, 5*time.Second, 10*time.Millisecond, "deletion must remove only the deleted remote project")

}

func TestRepositoryIdentityPushFiltersPrivateProjects(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	h := tc.handler
	access := &authz.Authorizer{Store: tc.stores.ProjectAccess}
	h.SetRemote(nil, &remote.Executor{Stores: tc.stores.Stores, Projects: authz.NewProjectStore(tc.stores.Projects, access), Authorizer: access})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	invite, err := h.organizationSvc.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := h.organizationSvc.Accept(ctx, invite, "repository-viewer", "long-password-value", "")
	require.NoError(t, err)
	token, err := h.organizationSvc.NewSession(ctx, user.UserID, time.Hour)
	require.NoError(t, err)
	project := createProject(t, h, "Project 1")
	policy, err := tc.stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), project.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	server := httptest.NewServer(e)
	defer server.Close()
	conn, _, err := websocket.Dial(ctx, strings.Replace(server.URL, "http", "ws", 1)+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {server.URL}, "Cookie": {auth.DefaultCookieName + "=" + token}}})
	require.NoError(t, err)
	defer conn.CloseNow()
	var frame struct {
		Event string
		Data  json.RawMessage
	}
	require.NoError(t, wsjson.Read(ctx, conn, &frame))
	require.Equal(t, "ready", frame.Event)
	setRepoURL(t, h, project.ID, "https://example.com/team/private.git")
	for {
		require.NoError(t, wsjson.Read(ctx, conn, &frame))
		if frame.Event != "repository_projects" {
			continue
		}
		var items []models.ProjectAPIItem
		require.NoError(t, json.Unmarshal(frame.Data, &items))
		for _, item := range items {
			require.NotEqual(t, project.ID, item.ID)
		}
		break
	}
}

type pendingRepositoryStore struct {
	persistence.ProjectStore
	pending   atomic.Bool
	projectID string
}

func (s *pendingRepositoryStore) ListAPIProjects(ctx context.Context) ([]models.ProjectAPIItem, error) {
	projects, err := s.ProjectStore.ListAPIProjects(ctx)
	for i := range projects {
		if projects[i].ID == s.projectID && s.pending.Load() {
			projects[i].RepoKey = ""
			projects[i].RepoPending = true
		}
	}
	return projects, err
}
func TestPendingRepositoryPreservesSharedTab(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	project := createProject(t, h, "Project 1")
	setRepoURL(t, h, project.ID, "https://example.com/team/project.git")
	store := &pendingRepositoryStore{ProjectStore: h.projectRepo, projectID: project.ID}
	store.pending.Store(true)
	h.projectSvc = service.NewProjectService(store)
	shared := models.SharedProjectID("example.com/team/project")
	pinned := `["` + shared + `"]`
	require.NoError(t, h.settingsRepo.Set(targetOwnerContext(t), uiPreferencePinnedProjectIDsKey, pinned))
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(req))
		return rec
	}
	rec := request(http.MethodGet, "/tasks?project_id="+shared, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "data-repository-waiting")
	rec = request(http.MethodPost, "/ui/preferences", `{"pinned_project_ids":`+pinned+`}`)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	saved, err := h.settingsRepo.Get(targetOwnerContext(t), uiPreferencePinnedProjectIDsKey)
	require.NoError(t, err)
	require.Equal(t, pinned, saved)
	store.pending.Store(false)
	rec = request(http.MethodGet, "/tasks?project_id="+shared, "")
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	require.Contains(t, rec.Header().Get("Location"), project.ID)
	// A confirmed missing repository must not remain in a loading state.
	setRepoURL(t, h, project.ID, "")
	rec = request(http.MethodGet, "/tasks?project_id="+shared, "")
	require.Equal(t, http.StatusNotFound, rec.Code)
}
func TestRemotePendingRepositoryPreservesSharedTab(t *testing.T) {
	h, e := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	project := createProject(t, owner, "Project 1")
	setRepoURL(t, owner, project.ID, "https://example.com/team/project.git")
	store := &pendingRepositoryStore{ProjectStore: owner.remoteExecutor.Projects, projectID: project.ID}
	store.pending.Store(true)
	owner.remoteExecutor.Projects = store
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Remote 1"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	key := remoteSessionKey{models.BootstrapUserID, sid}
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.Eventually(t, func() bool {
		groups := h.remoteServerGroups(ctx)
		for _, g := range groups {
			for _, p := range g.Projects {
				if p.Name == "Project 1" {
					return p.RepoPending
				}
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	shared := models.SharedProjectID("example.com/team/project")
	pinned := `["` + shared + `"]`
	require.NoError(t, h.settingsRepo.Set(targetOwnerContext(t), uiPreferencePinnedProjectIDsKey, pinned))
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(req))
		return rec
	}
	rec = request(http.MethodGet, "/tasks?project_id="+shared, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "data-repository-waiting")
	rec = request(http.MethodPost, "/ui/preferences", `{"pinned_project_ids":`+pinned+`}`)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	saved, err := h.settingsRepo.Get(targetOwnerContext(t), uiPreferencePinnedProjectIDsKey)
	require.NoError(t, err)
	require.Equal(t, pinned, saved)
	store.pending.Store(false)
	// Trigger the owner's change notification; do not poll the project API.
	setRepoURL(t, owner, project.ID, "https://example.com/team/project.git")
	require.Eventually(t, func() bool {
		h.remoteSessions.Lock()
		defer h.remoteSessions.Unlock()
		for _, p := range h.remoteSessions.projects[key].projects {
			if p.Name == "Project 1" {
				return !p.RepoPending && p.RepoKey == "example.com/team/project"
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	rec = request(http.MethodGet, "/tasks?project_id="+shared, "")
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
}

func TestKnownSharedProjectIgnoresUnrelatedPendingLookup(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	known := createProject(t, h, "Project 1")
	setRepoURL(t, h, known.ID, "https://example.com/team/known.git")
	other := createProject(t, h, "Project 2")
	store := &pendingRepositoryStore{ProjectStore: h.projectRepo, projectID: other.ID}
	store.pending.Store(true)
	h.projectSvc = service.NewProjectService(store)
	req := httptest.NewRequest(http.MethodGet, "/tasks?project_id="+models.SharedProjectID("example.com/team/known"), nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, signedIn(req))
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	require.Contains(t, rec.Header().Get("Location"), known.ID)
	require.NotContains(t, rec.Body.String(), "data-repository-waiting")
}
