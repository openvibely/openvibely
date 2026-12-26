package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestScheduleCalendarActionBulkSelectionAndProjectIsolation(t *testing.T) {
	storeEnv := teststores.New(t)
	repo := storeEnv.Stores.Schedules
	tasks := storeEnv.Stores.Tasks
	h := &Handler{scheduleRepo: repo}
	ctx := targetOwnerContext(t)
	var ids []string
	for i := 0; i < 2; i++ {
		task := &models.Task{ProjectID: "default", Title: fmt.Sprintf("Calendar %d", i), Prompt: "test", Category: models.CategoryScheduled, Status: models.StatusPending}
		require.NoError(t, tasks.Create(ctx, task))
		s := &models.Schedule{TaskID: task.ID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
		require.NoError(t, repo.Create(ctx, s))
		ids = append(ids, s.ID)
	}
	call := func(project string, action models.ScheduleCalendarAction) (*httptest.ResponseRecorder, error) {
		data, err := json.Marshal(action)
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/schedule/calendar-action?project_id="+project, bytes.NewReader(data))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		err = h.ScheduleCalendarAction(echo.New().NewContext(req, rec))
		return rec, err
	}
	other := &models.Project{Name: "Other project"}
	require.NoError(t, storeEnv.Stores.Projects.Create(ctx, other))
	_, err := call(other.ID, models.ScheduleCalendarAction{Action: "pause", ScheduleIDs: ids})
	var httpErr *echo.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusBadRequest, httpErr.Code)
	for _, id := range ids {
		s, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.True(t, s.Enabled)
	}
	rec, err := call("default", models.ScheduleCalendarAction{Action: "pause", ScheduleIDs: ids})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	for _, id := range ids {
		s, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.False(t, s.Enabled)
	}
	var result struct {
		Undo models.ScheduleCalendarAction `json:"undo"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	_, err = call("default", result.Undo)
	require.NoError(t, err)
	for _, id := range ids {
		s, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.True(t, s.Enabled)
	}
}

func TestScheduleCalendarRoutesPersistAndRenderState(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	action := models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{{StartAt: time.Now().Truncate(time.Hour).Unix(), EndAt: time.Now().Truncate(time.Hour).Add(time.Hour).Unix()}}}
	data, err := json.Marshal(action)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/schedule/calendar-action?project_id="+project.ID, bytes.NewReader(data))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	tc.echo.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stateResponse := tc.HTTP().Get("/schedule/calendar-state?project_id=" + project.ID).Execute()
	require.Equal(t, http.StatusOK, stateResponse.Code)
	var state models.ScheduleCalendarState
	require.NoError(t, json.Unmarshal(stateResponse.Body.Bytes(), &state))
	require.Equal(t, action.Skips, state.Skips)
	page := tc.HTMX().Get("/schedule?project_id=" + project.ID).Execute()
	require.Equal(t, http.StatusOK, page.Code)
	require.Contains(t, page.Body.String(), fmt.Sprint(action.Skips[0].StartAt))
	require.Contains(t, page.Body.String(), "schedule-calendar-controls")
}

func TestScheduleCalendarRejectsNoOpRestore(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	post := func(projectID string, action models.ScheduleCalendarAction) *httptest.ResponseRecorder {
		data, err := json.Marshal(action)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/schedule/calendar-action?project_id="+projectID, bytes.NewReader(data))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		tc.echo.ServeHTTP(rec, req)
		return rec
	}
	require.Equal(t, http.StatusOK, post(project.ID, models.ScheduleCalendarAction{Action: "pause_all"}).Code)
	start := time.Now().Add(time.Hour).Unix()
	for _, scope := range []string{project.ID, models.AllProjectsID} {
		rec := post(scope, models.ScheduleCalendarAction{Action: "restore", Skips: []models.ScheduleSkip{{StartAt: start, EndAt: start + 1}}})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "no skipped runs to restore")
	}
}
