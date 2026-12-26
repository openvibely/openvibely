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
				require.NoError(t, stores.Tasks.Create(targetOwnerContext(t), task))
				before, err := stores.Tasks.GetByID(targetOwnerContext(t), task.ID)
				require.NoError(t, err)
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks/"+task.ID+"/thread?project_id="+project.ID, url.Values{"message": {"Follow up"}, "agent_id": {"default"}}))
				require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
				require.Equal(t, "none", rec.Header().Get("HX-Reswap"))
				var triggers map[string]struct {
					Message  string `json:"message"`
					ClickURL string `json:"click_url"`
					LinkURL  string `json:"link_url"`
					Status   string `json:"status"`
				}
				require.NoError(t, json.Unmarshal([]byte(rec.Header().Get("HX-Trigger")), &triggers))
				require.Equal(t, expected, triggers["openvibelyToast"].Message)
				require.Equal(t, "failed", triggers["openvibelyToast"].Status)
				if mode == "local-off" {
					require.Empty(t, rec.Header().Get("Retry-After"))
					require.Equal(t, "/servers", triggers["openvibelyToast"].ClickURL)
					require.Equal(t, "/servers", triggers["openvibelyToast"].LinkURL)
				} else {
					require.Empty(t, triggers["openvibelyToast"].ClickURL)
				}
				after, err := stores.Tasks.GetByID(targetOwnerContext(t), task.ID)
				require.NoError(t, err)
				require.Equal(t, before, after)
				executions, err := stores.Executions.ListByTask(targetOwnerContext(t), task.ID)
				require.NoError(t, err)
				require.Empty(t, executions)
				queued, err := h.threadInputRepo.ListPendingForTask(targetOwnerContext(t), task.ID)
				require.NoError(t, err)
				require.Empty(t, queued)
				require.Zero(t, tracker.Active().Total())
			}
		})
	}
}

func TestNewTaskAdmissionClosesAfterCreationRollsBack(t *testing.T) {
	for _, mode := range []string{"local-off", "update-drain"} {
		t.Run(mode, func(t *testing.T) {
			h, app, _, stores := setupTestHandlerWithStores(t)
			project := createProject(t, h, "First send rollback")
			tracker := update.NewWorkTracker()
			h.SetUpdateWorkTracker(tracker)
			checks := 0
			h.SetLocalServicesGate(func() bool {
				checks++
				if checks == 1 {
					return true // Allow creation; close admission before the first send.
				}
				if mode == "update-drain" {
					tracker.Close()
					return true
				}
				return false
			})
			starts := 0
			h.startStreamingResponseOverride = func(params streamingResponseParams) error {
				starts++
				if params.updateWorkDone != nil {
					params.updateWorkDone()
				}
				return nil
			}
			before, err := stores.Tasks.CountByProjectAndCategory(targetOwnerContext(t), project.ID)
			require.NoError(t, err)
			submit := func() *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, serversRequest(http.MethodPost, "/tasks?project_id="+models.AllProjectsID+"&from=new&thread=1", url.Values{
					"destination_project": {project.ID}, "title": {"First message"}, "message": {"Do the work"}, "category": {"active"}, "agent_id": {"default"},
				}))
				return rec
			}
			rejected := submit()
			require.Equal(t, http.StatusServiceUnavailable, rejected.Code, rejected.Body.String())
			require.Equal(t, "none", rejected.Header().Get("HX-Reswap"))
			require.Contains(t, rejected.Header().Get("HX-Trigger"), "openvibelyToast")
			require.Empty(t, rejected.Header().Get("X-Created-Task-ID"))
			require.Zero(t, starts)
			require.Zero(t, tracker.Active().Total())
			after, err := stores.Tasks.CountByProjectAndCategory(targetOwnerContext(t), project.ID)
			require.NoError(t, err)
			require.Equal(t, before, after, "rejected first send must not leave a backlog task")

			h.SetLocalServicesGate(func() bool { return true })
			tracker.Open()
			accepted := submit()
			require.Equal(t, http.StatusOK, accepted.Code, accepted.Body.String())
			require.NotEmpty(t, accepted.Header().Get("X-Created-Task-ID"))
			require.Equal(t, 1, starts)
			task, err := stores.Tasks.GetByID(targetOwnerContext(t), accepted.Header().Get("X-Created-Task-ID"))
			require.NoError(t, err)
			require.Equal(t, models.CategoryActive, task.Category)
			after, err = stores.Tasks.CountByProjectAndCategory(targetOwnerContext(t), project.ID)
			require.NoError(t, err)
			require.Equal(t, 1, after[string(models.CategoryActive)])
			require.Zero(t, after[string(models.CategoryBacklog)])
			require.Zero(t, tracker.Active().Total())
		})
	}
}
