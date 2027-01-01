package handler

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestTaskThreadReactivatesOnlyWhenFollowupAdmitted(t *testing.T) {
	h, app, configs, stores := setupTestHandlerWithStores(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Hidden threads")
	task := &models.Task{ProjectID: project.ID, Title: "Read and reply", Status: models.StatusCompleted, Category: models.CategoryCompleted, Priority: 2, AgentID: &agent.ID}
	require.NoError(t, stores.Tasks.Create(ctx, task))
	for _, action := range []string{"archive", "trash"} {
		changed, err := stores.Tasks.SetTaskVisibility(ctx, project.ID, task.ID, action)
		require.NoError(t, err)
		require.True(t, changed)
	}
	thread := "/tasks/" + task.ID + "/thread?project_id=" + project.ID
	rec := htmxGet(app, thread)
	assertCode(t, rec, http.StatusOK)
	require.Contains(t, rec.Body.String(), `id="task-thread-form"`)
	require.Contains(t, rec.Body.String(), `data-attachment-state-key`)
	assertCode(t, htmxPost(app, thread, url.Values{"message": {"   "}}), http.StatusBadRequest)
	hidden, err := stores.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, hidden.ArchivedAt)
	require.NotNil(t, hidden.TrashedAt)
	var started *models.Task
	h.startStreamingResponseOverride = func(params streamingResponseParams) error {
		started = params.Task
		if params.updateWorkDone != nil {
			params.updateWorkDone()
		}
		return nil
	}
	assertCode(t, htmxPost(app, thread, url.Values{"message": {"One more change"}}), http.StatusOK)
	require.NotNil(t, started)
	require.False(t, started.Hidden())
	require.Equal(t, models.CategoryActive, started.Category)
	require.Equal(t, task.ID, started.ID)
}
