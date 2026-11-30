package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/stretchr/testify/require"
)

func TestTaskThreadDisabledServicesRejectsWithoutMutation(t *testing.T) {
	for _, mode := range []string{"local-off", "update-drain"} {
		t.Run(mode, func(t *testing.T) {
			h, app, _, stores := setupTestHandlerWithStores(t)
			project := createProject(t, h, "Existing local task")
			tracker := update.NewWorkTracker()
			h.SetUpdateWorkTracker(tracker)
			expected := update.ErrLocalServicesDisabled.Error()
			if mode == "local-off" {
				h.SetLocalServicesGate(func() bool { return false })
				tracker.SetAdmissionGate(func() bool { return false })
			} else {
				tracker.Close()
				expected = update.ErrDraining.Error()
			}
			for _, category := range []models.TaskCategory{models.CategoryCompleted, models.CategoryBacklog, models.CategoryActive} {
				task := &models.Task{ProjectID: project.ID, Title: "Preserve task " + string(category), Status: models.StatusCompleted, Category: category, Priority: 2}
				require.NoError(t, stores.Tasks.Create(t.Context(), task))
				before, err := stores.Tasks.GetByID(t.Context(), task.ID)
				require.NoError(t, err)
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+task.ID+"/thread?project_id="+project.ID, url.Values{"message": {"Follow up"}, "agent_id": {"default"}}))
				require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
				require.Equal(t, "none", rec.Header().Get("HX-Reswap"))
				var triggers map[string]struct {
					Message string `json:"message"`
					Status  string `json:"status"`
				}
				require.NoError(t, json.Unmarshal([]byte(rec.Header().Get("HX-Trigger")), &triggers))
				require.Equal(t, expected, triggers["openvibelyToast"].Message)
				require.Equal(t, "failed", triggers["openvibelyToast"].Status)
				if mode == "local-off" {
					require.Empty(t, rec.Header().Get("Retry-After"))
				}
				after, err := stores.Tasks.GetByID(t.Context(), task.ID)
				require.NoError(t, err)
				require.Equal(t, before, after)
				executions, err := stores.Executions.ListByTask(t.Context(), task.ID)
				require.NoError(t, err)
				require.Empty(t, executions)
				queued, err := h.threadInputRepo.ListPendingForTask(t.Context(), task.ID)
				require.NoError(t, err)
				require.Empty(t, queued)
				require.Zero(t, tracker.Active().Total())
			}
		})
	}
}
