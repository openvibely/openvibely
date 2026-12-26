package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAllProjectsSharedSidebarPages(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.insightsSvc = service.NewInsightsService(stores.Insights, stores.Tasks, stores.Projects, stores.LLMConfigs)
	second := createProject(t, h, "Second native workspace")
	for _, project := range []string{"default", second.ID} {
		task := &models.Task{ProjectID: project, Title: project + " shared pending", Category: models.CategoryActive, Status: models.StatusPending, Priority: 2}
		require.NoError(t, stores.Tasks.Create(targetOwnerContext(t), task))
		next := time.Now().UTC().Add(time.Hour)
		schedule := &models.Schedule{TaskID: task.ID, RunAt: next, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true, NextRun: &next}
		require.NoError(t, stores.Schedules.Create(targetOwnerContext(t), schedule))
		require.NoError(t, stores.Alerts.Create(targetOwnerContext(t), &models.Alert{ProjectID: project, Type: models.AlertCustom, Severity: models.SeverityInfo, Title: project + " shared alert", Scope: models.AlertScopeProject}))
	}
	for _, tc := range []struct{ path, marker, content string }{
		{"/upcoming", `id="upcoming-container"`, "shared pending"},
		{"/history", `id="history-container"`, ""},
		{"/schedule", `id="schedule-content"`, "shared pending"},
		{"/alerts", `id="alerts-container"`, "shared alert"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			url := tc.path + "?project_id=" + models.AllProjectsID
			if tc.path == "/schedule" {
				// A run one hour ahead can fall outside the current week late
				// Saturday. Both daily schedules recur in the following week.
				url += "&week=1"
			}
			app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
			require.Equal(t, 200, rec.Code, rec.Body.String())
			body := rec.Body.String()
			require.Contains(t, body, tc.marker)
			require.NotContains(t, body, `id="all-projects-choose"`)
			if tc.content != "" {
				require.Contains(t, body, "default "+tc.content)
				require.Contains(t, body, second.ID+" "+tc.content)
			}
		})
	}
	all, err := stores.Upcoming.GetTaskSummary(targetOwnerContext(t), models.AllProjectsID, time.Now())
	require.NoError(t, err)
	scoped, err := stores.Upcoming.GetTaskSummary(targetOwnerContext(t), second.ID, time.Now())
	require.NoError(t, err)
	require.NotEqual(t, all, scoped)
	count, err := stores.Alerts.CountUnread(targetOwnerContext(t), models.AllProjectsID)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	require.NoError(t, stores.Alerts.MarkAllRead(targetOwnerContext(t), models.AllProjectsID))
	count, err = stores.Alerts.CountUnread(targetOwnerContext(t), second.ID)
	require.NoError(t, err)
	require.Zero(t, count)
}
