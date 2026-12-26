package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestBreadcrumbSelectorTaskResultsAreProjectScopedAndPreserveAllowlistedTab(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	owning := createProject(t, h, "Selector owning")
	foreign := createProject(t, h, "Selector foreign")
	current := createTask(t, h, owning.ID, "Current selector task")
	other := createTask(t, h, owning.ID, "Other selector task")
	secret := createTask(t, h, foreign.ID, "Foreign selector secret")

	req := httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?project_id="+owning.ID+"&current_id="+current.ID+"&search=selector&tab=changes", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	require.Contains(t, body, current.Title)
	require.Contains(t, body, `aria-selected="true"`)
	require.Contains(t, body, other.Title)
	require.Contains(t, body, "/tasks/"+other.ID+"?project_id="+owning.ID+"&amp;tab=changes")
	require.NotContains(t, body, secret.Title)
	require.NotContains(t, body, secret.ID)

	req = httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?project_id=missing&current_id="+secret.ID+"&search=selector", nil)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.NotContains(t, rec.Body.String(), secret.Title)
}

func TestBreadcrumbSelectorTaskResultsGroupCurrentTaskWithinStatusSection(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	project := createProject(t, h, "Task selector running project")
	current := createTask(t, h, project.ID, "Selected task", func(task *models.Task) {
		task.Status = models.StatusRunning
	})
	running := createTask(t, h, project.ID, "Running selector task", func(task *models.Task) {
		task.Status = models.StatusRunning
	})
	recent := createTask(t, h, project.ID, "Recent selector task")

	req := httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?project_id="+project.ID+"&current_id="+current.ID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	require.Contains(t, body, current.Title)
	require.Contains(t, body, running.Title)
	require.Contains(t, body, recent.Title)
	require.Contains(t, body, `data-breadcrumb-selector-section`)
	require.Contains(t, body, `<span>Running</span>`)
	require.Contains(t, body, `<span>Recent</span>`)
	require.Contains(t, body, `data-task-state="running"`)
	require.Less(t, strings.Index(body, `<span>Running</span>`), strings.Index(body, current.Title))
	require.Less(t, strings.Index(body, current.Title), strings.Index(body, running.Title))
	require.Less(t, strings.Index(body, running.Title), strings.Index(body, `<span>Recent</span>`))

	req = httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?project_id="+project.ID+"&current_id="+current.ID+"&search=running", nil)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body = rec.Body.String()
	require.NotContains(t, body, current.Title)
	require.NotContains(t, body, `aria-selected="true"`)
	require.Contains(t, body, running.Title)
	require.Contains(t, body, `<span>Running</span>`)
	require.NotContains(t, body, recent.Title)
}

func TestBreadcrumbSelectorTaskResultsExposeTwentyRowBoundaryAndHasMore(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	project := createProject(t, h, "Task selector boundary project")
	for i := 0; i < 21; i++ {
		createTask(t, h, project.ID, fmt.Sprintf("Boundary selector task %02d", i))
	}
	current := createTask(t, h, project.ID, "Boundary selector current task")

	req := httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?project_id="+project.ID+"&current_id="+current.ID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	require.Equal(t, 20, strings.Count(body, `data-breadcrumb-selector-option`))
	require.Contains(t, body, `aria-selected="true"`)
	require.Contains(t, body, current.Title)
	require.Contains(t, body, "More matches are available")

	exactProject := createProject(t, h, "Task selector exact boundary project")
	for i := 0; i < 19; i++ {
		createTask(t, h, exactProject.ID, fmt.Sprintf("Exact boundary selector task %02d", i))
	}
	exactCurrent := createTask(t, h, exactProject.ID, "Exact boundary selector current task")

	req = httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?project_id="+exactProject.ID+"&current_id="+exactCurrent.ID, nil)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body = rec.Body.String()
	require.Equal(t, 20, strings.Count(body, `data-breadcrumb-selector-option`))
	require.Contains(t, body, exactCurrent.Title)
	require.Equal(t, 19, strings.Count(body, "Exact boundary selector task"))
	require.NotContains(t, body, "More matches are available")
}

func TestBreadcrumbSelectorTaskResultsKeepCurrentWhenHasMoreProbeAddsExtraRow(t *testing.T) {
	h, e, _ := setupTestHandler(t)

	for _, test := range []struct {
		name  string
		query string
	}{
		{name: "empty", query: ""},
		{name: "search", query: "&search=selector+edge"},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := createProject(t, h, "Task selector current trim "+test.name)
			for i := 0; i < breadcrumbSelectorLimit; i++ {
				createTask(t, h, project.ID, fmt.Sprintf("Selector edge running %02d", i), func(task *models.Task) {
					task.Status = models.StatusRunning
				})
			}
			current := createTask(t, h, project.ID, "Selector edge current task")

			req := httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?project_id="+project.ID+"&current_id="+current.ID+test.query, nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			body := rec.Body.String()
			require.Equal(t, breadcrumbSelectorLimit, strings.Count(body, `data-breadcrumb-selector-option`))
			require.Contains(t, body, current.Title)
			require.Contains(t, body, `aria-selected="true"`)
			require.Contains(t, body, "More matches are available")
			require.Equal(t, breadcrumbSelectorLimit-1, strings.Count(body, "Selector edge running"))
			require.Less(t, strings.Index(body, `<span>Running</span>`), strings.Index(body, "Selector edge running"))
			require.Less(t, strings.Index(body, "Selector edge running"), strings.Index(body, `<span>`+breadcrumbSelectorTrailingSectionLabel(test.query)+`</span>`))
			require.Less(t, strings.Index(body, `<span>`+breadcrumbSelectorTrailingSectionLabel(test.query)+`</span>`), strings.Index(body, current.Title))
		})
	}
}

func breadcrumbSelectorTrailingSectionLabel(query string) string {
	if query != "" {
		return "Matches"
	}
	return "Recent"
}

func TestBreadcrumbSelectorScheduleOriginShowsOnlyTasksWithScheduleRows(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	project := createProject(t, h, "Schedule selector project")
	staleScheduledCategory := createTask(t, h, project.ID, "Stale scheduled category selector task", func(task *models.Task) {
		task.Category = models.CategoryScheduled
	})
	activeWithSchedule := createTask(t, h, project.ID, "Active scheduled selector task")
	createSchedule(t, h, activeWithSchedule.ID, time.Now().UTC().Add(time.Hour))
	scheduledWithSchedule := createTask(t, h, project.ID, "Scheduled selector task with row", func(task *models.Task) {
		task.Category = models.CategoryScheduled
	})
	createSchedule(t, h, scheduledWithSchedule.ID, time.Now().UTC().Add(2*time.Hour))
	ordinary := createTask(t, h, project.ID, "Ordinary selector task")
	foreignProject := createProject(t, h, "Foreign schedule selector project")
	foreignScheduled := createTask(t, h, foreignProject.ID, "Foreign scheduled selector secret", func(task *models.Task) {
		task.Category = models.CategoryScheduled
	})
	createSchedule(t, h, foreignScheduled.ID, time.Now().UTC().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?project_id="+project.ID+"&current_id="+activeWithSchedule.ID+"&search=selector&tab=schedules&from=schedule", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	require.Contains(t, body, activeWithSchedule.Title)
	require.Contains(t, body, scheduledWithSchedule.Title)
	require.Contains(t, body, `aria-selected="true"`)
	require.NotContains(t, body, staleScheduledCategory.Title)
	require.NotContains(t, body, ordinary.Title)
	require.NotContains(t, body, foreignScheduled.Title)
	require.Contains(t, body, "/tasks/"+scheduledWithSchedule.ID+"?from=schedule&amp;project_id="+project.ID+`"`)

	req = httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/tasks?project_id="+project.ID+"&current_id="+activeWithSchedule.ID+"&search=selector&tab=schedules&from=chat", nil)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body = rec.Body.String()
	require.Contains(t, body, ordinary.Title)
	require.Contains(t, body, staleScheduledCategory.Title)
	require.NotContains(t, body, foreignScheduled.Title)
	require.Contains(t, body, "/tasks/"+ordinary.ID+"?from=chat&amp;project_id="+project.ID+`"`)
}

func TestBreadcrumbSelectorAutomationResultsAreProjectScopedBoundedAndPreserveViews(t *testing.T) {
	tc := NewStoreTestContext(t)
	owning := tc.CreateProject().WithName("Automation selector owning").Build()
	foreign := tc.CreateProject().WithName("Automation selector foreign").Build()
	repo := tc.stores.Automations
	tc.handler.SetAutomationServices(service.NewAutomationGraphService(repo), nil)

	insertPublished := func(projectID, id, name string) {
		t.Helper()
		versionID := id + "-version"
		require.NoError(t, tc.stores.Fixtures.SeedAutomation(t.Context(), models.Automation{ID: id, ProjectID: projectID, StableKey: id, Name: name, AutomationType: "custom", LifecycleState: models.AutomationActive, PublishedVersionID: &versionID}))
		require.NoError(t, tc.stores.Fixtures.SeedAutomationVersion(t.Context(), models.AutomationVersion{ID: versionID, ProjectID: projectID, AutomationID: id, Version: 1, State: models.AutomationVersionPublished, Source: "manual", AdapterKey: "custom"}))
	}

	for i := 0; i < 24; i++ {
		insertPublished(owning.ID, fmt.Sprintf("automation-%02d", i), fmt.Sprintf("Selector Automation %02d", i))
	}
	insertPublished(foreign.ID, "foreign-automation", "Selector Automation foreign secret")

	// The selected item is always included; other items can fall outside the
	// bounded result when fixture creation crosses an updated_at timestamp boundary.
	for _, test := range []struct {
		name         string
		view         string
		wantURL      string
		forbiddenURL string
	}{
		{name: "live", view: "live", wantURL: "/automations/automation-23?project_id=" + owning.ID, forbiddenURL: "/builder"},
		{name: "edit", view: "edit", wantURL: "/automations/automation-23/builder?project_id=" + owning.ID},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/breadcrumb-selectors/automations?project_id="+owning.ID+"&current_id=automation-23&search=selector&view="+test.view, nil)
			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			body := rec.Body.String()
			require.Equal(t, 20, strings.Count(body, `data-breadcrumb-selector-option`), "Automation results must stay bounded")
			require.Contains(t, body, `aria-selected="true"`)
			require.Contains(t, body, "Selector Automation 23")
			require.Contains(t, body, test.wantURL)
			if test.forbiddenURL != "" {
				require.NotContains(t, body, test.forbiddenURL)
			}
			require.NotContains(t, body, "Selector Automation foreign secret")
			require.NotContains(t, body, "foreign-automation")
			require.Contains(t, body, "More matches are available")
		})
	}
}

func TestBreadcrumbSelectorItemURLPreservesOnlySupportedContext(t *testing.T) {
	for _, tab := range []string{"details", "computer", "schedules", "chaining", "attachments", "lifecycle"} {
		require.NotContains(t, breadcrumbSelectorItemURL("tasks", "task", "project", tab, "", "", "", ""), "tab=")
	}
	taskURL := breadcrumbSelectorItemURL("tasks", "task/id", "project id", "changes", "", "", "", "")
	require.Equal(t, "/tasks/task%2Fid?project_id=project+id&tab=changes", taskURL)
	require.NotContains(t, breadcrumbSelectorItemURL("tasks", "task", "project", "../../admin", "", "", "", ""), "tab=")
	require.Equal(t, "/tasks/task?from=schedule&project_id=project", breadcrumbSelectorItemURL("tasks", "task", "project", "schedules", "", "schedule", "", ""))
	require.Equal(t, "/tasks/task?from=chat&project_id=project&tab=chat", breadcrumbSelectorItemURL("tasks", "task", "project", "chat", "", "chat", "", ""))
	require.Equal(t, "/tasks/task?from=alerts&project_id=project", breadcrumbSelectorItemURL("tasks", "task", "project", "details", "", "alerts", "", ""))
	require.Equal(t, "/tasks/task%2Fid?automation_id=automation%2Fid&automation_name=Build+%26+Ship&from=automation&project_id=project+id&tab=chat", breadcrumbSelectorItemURL("tasks", "task/id", "project id", "chat", "", "automation", "automation/id", "Build & Ship"))
	unknownURL := breadcrumbSelectorItemURL("tasks", "task", "project", "", "", "other", "automation", "Ignored")
	require.NotContains(t, unknownURL, "from=")
	require.NotContains(t, unknownURL, "automation_id=")
	require.NotContains(t, unknownURL, "automation_name=")
	chatURL := breadcrumbSelectorItemURL("tasks", "task", "project", "", "", "chat", "automation", "Ignored")
	require.NotContains(t, chatURL, "automation_id=")
	require.NotContains(t, chatURL, "automation_name=")
	require.Equal(t, "/automations/automation/builder?project_id=project", breadcrumbSelectorItemURL("automations", "automation", "project", "", "edit", "", "", ""))
	require.Equal(t, "/automations/automation?project_id=project", breadcrumbSelectorItemURL("automations", "automation", "project", "", strings.Repeat("x", 20), "", "", ""))
}

func TestCustomPageBreadcrumbSelector(t *testing.T) {
	env := setupPluginPages(t)
	for _, scope := range []string{env.projA.ID, models.AllProjectsID} {
		rec := env.do(t, http.MethodGet, "/breadcrumb-selectors/custom-pages?project_id="+scope+"&current_id="+env.inA.ID, "", nil)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "/p/"+env.inA.ID+"?project_id="+scope)
		require.Contains(t, rec.Body.String(), `aria-selected="true"`)
		if scope == models.AllProjectsID {
			require.Contains(t, rec.Body.String(), "/p/"+env.inB.ID)
		} else {
			require.NotContains(t, rec.Body.String(), env.inB.ID)
		}
	}
	rec := env.do(t, http.MethodGet, "/breadcrumb-selectors/custom-pages?project_id="+env.projA.ID+"&search=missing-title", "", nil)
	require.Contains(t, rec.Body.String(), "No Custom pages found")
	require.NoError(t, env.mgr.Disable(t.Context(), env.inB.ID))
	rec = env.do(t, http.MethodGet, "/breadcrumb-selectors/custom-pages?project_id="+models.AllProjectsID, "", nil)
	require.NotContains(t, rec.Body.String(), env.inB.ID)
	rec = env.do(t, http.MethodGet, "/p/"+env.inA.ID+"?project_id="+env.projA.ID, "", map[string]string{"HX-Request": "true"})
	require.Contains(t, rec.Body.String(), `aria-label="Breadcrumb"`)
	require.Contains(t, rec.Body.String(), `/breadcrumb-selectors/custom-pages?project_id=`+env.projA.ID)
	require.Contains(t, rec.Body.String(), `data-breadcrumb-title`)
}

func TestCustomPageAllProjectsNavigationKeepsScope(t *testing.T) {
	env := setupPluginPages(t)
	scope := models.AllProjectsID
	nav := env.do(t, http.MethodGet, "/plugin-pages/nav?project_id="+scope, "", nil)
	require.Contains(t, nav.Body.String(), `/p/`+env.inA.ID+`?project_id=`+scope)
	for _, instance := range []*models.PagePluginInstance{env.inA, env.inB} {
		for _, headers := range []map[string]string{nil, {"HX-Request": "true"}} {
			page := env.do(t, http.MethodGet, "/p/"+instance.ID+"?project_id="+scope, "", headers)
			require.Equal(t, http.StatusOK, page.Code)
			require.Empty(t, page.Header().Get("HX-Redirect"))
			require.Contains(t, page.Body.String(), `/settings/plugin-pages?project_id=`+scope)
			require.Contains(t, page.Body.String(), `/breadcrumb-selectors/custom-pages?project_id=`+scope)
			require.Contains(t, page.Body.String(), `/api/plugin-pages/`+instance.ID+`/bridge?project_id=`+instance.ProjectID)
		}
	}
	selector := env.do(t, http.MethodGet, "/breadcrumb-selectors/custom-pages?project_id="+scope, "", nil)
	require.Contains(t, selector.Body.String(), `/p/`+env.inB.ID+`?project_id=`+scope)
	settings := env.do(t, http.MethodGet, "/settings/plugin-pages?project_id="+scope, "", nil)
	require.Equal(t, http.StatusOK, settings.Code)
}

func TestBreadcrumbCombinedRankingBeforeLimit(t *testing.T) {
	for _, kind := range []string{"Automation", "Custom page"} {
		t.Run(kind, func(t *testing.T) {
			var items []models.BreadcrumbSelectorItem
			for i := 0; i < 25; i++ {
				items = append(items, models.BreadcrumbSelectorItem{ID: fmt.Sprintf("local-%02d", i), Name: "Zebra item", UpdatedAt: time.Unix(100, 0)})
			}
			items = append(items,
				models.BreadcrumbSelectorItem{ID: "remote-selected", Name: "Selected item", UpdatedAt: time.Unix(50, 0)},
				models.BreadcrumbSelectorItem{ID: "remote-recent", Name: "Alpha item", UpdatedAt: time.Unix(200, 0)},
			)
			sortBreadcrumbItems(items, "remote-selected", "", kind)
			visible, more := trimBreadcrumbSelectorItems(items, 20, "remote-selected")
			require.True(t, more)
			require.Equal(t, "remote-selected", visible[0].ID)
			require.Equal(t, "remote-recent", visible[1].ID)
			// An exact search match must outrank a newer prefix match on another server.
			items = []models.BreadcrumbSelectorItem{{ID: "local", Name: "Alpha item", UpdatedAt: time.Unix(300, 0)}, {ID: "remote", Name: "Alpha", UpdatedAt: time.Unix(100, 0)}}
			sortBreadcrumbItems(items, "", "alpha", kind)
			require.Equal(t, "remote", items[0].ID)
		})
	}
}

func TestCustomPageBreadcrumbIncludesSelectedItemBeyondFirstProjects(t *testing.T) {
	env := setupPluginPages(t)
	for i := 0; i < 22; i++ {
		p := createProject(t, env.h, fmt.Sprintf("Extra project %02d", i))
		in, err := env.mgr.CreateInstance(targetOwnerContext(t), p.ID, env.inA.PackageID, "")
		require.NoError(t, err)
		require.NoError(t, env.mgr.Enable(targetOwnerContext(t), in.ID))
	}
	entries, err := env.h.pluginNavigation(targetOwnerContext(t), models.AllProjectsID)
	require.NoError(t, err)
	require.Greater(t, len(entries), 21)
	selected := entries[len(entries)-1]
	rec := env.do(t, http.MethodGet, "/breadcrumb-selectors/custom-pages?project_id="+models.AllProjectsID+"&current_id="+selected.InstanceID, "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "/p/"+selected.InstanceID)
	require.Contains(t, rec.Body.String(), `aria-selected="true"`)
	require.Equal(t, 20, strings.Count(rec.Body.String(), "data-breadcrumb-selector-option"))
}
