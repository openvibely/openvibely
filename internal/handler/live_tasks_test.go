package handler

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func watchTaskState(t *testing.T, h *Handler, project string) (*liveTestClient, func() taskPatch) {
	e := echo.New()
	// Match the authenticated request context used by aggregate remote reads.
	e.GET("/events/ws", func(c echo.Context) error {
		r := c.Request()
		c.SetRequest(r.WithContext(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID})))
		return h.LiveWebSocket(c)
	})
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)
	client := dialLive(t, server.URL)
	client.conn.SetReadLimit(8 << 20)
	client.send(t, liveCommand{Op: "live", ID: "view", ProjectID: project, TaskState: true})
	var seq uint64
	return client, func() taskPatch {
		t.Helper()
		f := client.next(t, "view", "task_state")
		b, err := json.Marshal(f.Data)
		require.NoError(t, err)
		var patch taskPatch
		require.NoError(t, json.Unmarshal(b, &patch))
		seq++
		require.Equal(t, seq, patch.Sequence)
		require.Equal(t, project, patch.Scope)
		return patch
	}
}

func TestLiveTasksSnapshotAndMutations(t *testing.T) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: b}), stores)
	ctx := context.Background()
	repo := tc.taskRepo
	other := createAutomationLiveBoardTask(t, ctx, repo, "default", "Unchanged", models.CategoryBacklog)
	client, next := watchTaskState(t, tc.handler, "default")
	first := next()
	require.True(t, first.Snapshot)
	require.Len(t, first.Tasks, 1)
	require.Contains(t, first.Tasks[other.ID].Row, "Unchanged")
	require.Contains(t, first.Tasks[other.ID].Card, "Unchanged")
	task := createAutomationLiveBoardTask(t, ctx, repo, "default", "Added", models.CategoryBacklog)
	added := next()
	require.False(t, added.Snapshot)
	require.Len(t, added.Tasks, 1)
	require.Equal(t, "Added", added.Tasks[task.ID].Title)
	task.Title = "Renamed"
	require.NoError(t, repo.Update(ctx, task))
	edit := next()
	require.Len(t, edit.Tasks, 1)
	require.Greater(t, edit.Tasks[task.ID].Revision, added.Tasks[task.ID].Revision)
	require.Contains(t, edit.Tasks[task.ID].Row, "Renamed")
	require.Contains(t, edit.Tasks[task.ID].Card, "Renamed")
	require.NoError(t, repo.Delete(ctx, task.ID))
	removed := next()
	require.Equal(t, []string{task.ID}, removed.Removed)
	client.send(t, liveCommand{ID: "view", Op: "refresh_tasks", ProjectID: "different"})
	snapshot := next()
	require.True(t, snapshot.Snapshot)
	require.Len(t, snapshot.Tasks, 1)
	require.Contains(t, snapshot.Tasks, other.ID)
}
