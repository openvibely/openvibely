package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

// These submissions match the draft panel after removal and replacement (#1976).
func TestHandler_NewTaskRemovedAndReplacementSchedule(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		name := "removed"
		if replacement {
			name = "replacement"
		}
		t.Run(name, func(t *testing.T) {
			h, e, _ := setupTestHandler(t)
			project := createProject(t, h, "Schedule draft")
			form := url.Values{"message": {"Run later"}, "category": {"backlog"}, "add_schedule": {""}, "run_at": {""}, "repeat_type": {"once"}, "repeat_interval": {"1"}, "clear_context_on_start": {"true"}, "schedule_enabled": {"true"}}
			runAt := time.Date(2099, time.February, 1, 10, 30, 0, 0, time.Local)
			if replacement {
				form.Set("add_schedule", "on")
				form.Set("run_at", runAt.Format("2006-01-02T15:04"))
			}
			req := httptest.NewRequest(http.MethodPost, "/tasks?project_id="+project.ID+"&from=new&thread=1", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("HX-Request", "true")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			id := rec.Header().Get("X-Created-Task-ID")
			require.NotEmpty(t, id)
			schedules, err := h.scheduleRepo.ListByTask(context.Background(), id)
			require.NoError(t, err)
			if !replacement {
				require.Empty(t, schedules)
				return
			}
			require.Len(t, schedules, 1)
			require.True(t, schedules[0].Enabled)
			require.True(t, schedules[0].ClearContextOnStart)
			require.Equal(t, models.RepeatOnce, schedules[0].RepeatType)
			require.Equal(t, 1, schedules[0].RepeatInterval)
			require.NotNil(t, schedules[0].NextRun)
			require.True(t, runAt.Equal(*schedules[0].NextRun), "NextRun = %s, want %s", schedules[0].NextRun, runAt)
		})
	}
}
