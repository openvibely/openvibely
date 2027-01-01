package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestTaskVisibilityRestoreAndPurge(t *testing.T) {
	ctx := testOrgContext(t)
	db := teststores.New(t)
	svc := NewTaskService(db.Tasks, db.Attachments, nil)
	task := &models.Task{ProjectID: "default", Title: "Keep the history", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, db.Tasks.Create(ctx, task))
	path := filepath.Join(t.TempDir(), "example.txt")
	require.NoError(t, os.WriteFile(path, []byte("example"), 0600))
	require.NoError(t, db.Attachments.Create(ctx, &models.Attachment{TaskID: task.ID, FileName: "example.txt", FilePath: path, MediaType: "text/plain"}))
	reload := func() *models.Task {
		t.Helper()
		v, err := svc.GetByID(ctx, task.ID)
		require.NoError(t, err)
		return v
	}
	require.NoError(t, svc.SetTaskPinned(ctx, task.ID, true))
	require.True(t, reload().Pinned)
	require.NoError(t, svc.ArchiveTask(ctx, task.ID))
	require.False(t, reload().Pinned)
	require.ErrorIs(t, svc.RunTask(ctx, task.ID), ErrTaskHidden)
	require.ErrorIs(t, svc.UpdateCategory(ctx, task.ID, models.CategoryBacklog), ErrTaskHidden)
	require.ErrorIs(t, svc.PurgeTask(ctx, task.ID), ErrTaskVisibilityChanged)
	require.NoError(t, svc.TrashTask(ctx, task.ID))
	trashed := reload()
	require.NotNil(t, trashed.ArchivedAt)
	require.NotNil(t, trashed.TrashedAt)
	require.FileExists(t, path)
	hidden, err := svc.ListHiddenTasks(ctx, task.ProjectID, true)
	require.NoError(t, err)
	require.Len(t, hidden, 1)
	purged, err := svc.PurgeTrashedTask(ctx, task.ProjectID, task.ID, trashed.TrashedAt.Add(-time.Hour))
	require.NoError(t, err)
	require.False(t, purged)
	purged, _ = svc.PurgeTrashedTask(ctx, "another-project", task.ID, time.Time{})
	require.False(t, purged)
	require.NoError(t, svc.RestoreTask(ctx, task.ID))
	require.Nil(t, reload().TrashedAt)
	require.NotNil(t, reload().ArchivedAt)
	stale := persistence.WithTaskVisibilitySelection(ctx, trashed)
	require.ErrorIs(t, svc.RestoreTask(stale, task.ID), ErrTaskVisibilityChanged)
	require.NotNil(t, reload().ArchivedAt)
	purged, err = svc.PurgeTrashedTask(ctx, task.ProjectID, task.ID, time.Time{})
	require.NoError(t, err)
	require.False(t, purged)
	require.NoError(t, svc.RestoreTask(ctx, task.ID))
	restored := reload()
	require.False(t, restored.Hidden())
	require.Equal(t, task.Category, restored.Category)
	require.Equal(t, task.Status, restored.Status)
	require.FileExists(t, path)
	require.NoError(t, svc.TrashTask(ctx, task.ID))
	require.ErrorIs(t, svc.PurgeTask(stale, task.ID), ErrTaskVisibilityChanged)
	require.NoError(t, svc.PurgeTask(ctx, task.ID))
	require.Nil(t, reload())
	require.NoFileExists(t, path)
}

func TestTaskVisibilityStopsOnlyObservedRun(t *testing.T) {
	ctx := testOrgContext(t)
	db := teststores.New(t)
	pool := newTestWorkerService(t)
	pool.taskRepo = db.Tasks
	svc := NewTaskService(db.Tasks, db.Attachments, pool)
	task := &models.Task{ProjectID: "default", Title: "Active work", Category: models.CategoryActive, Status: models.StatusPending}
	require.NoError(t, db.Tasks.Create(ctx, task))
	observed, err := svc.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NoError(t, db.Tasks.UpdateStatus(ctx, task.ID, models.StatusRunning))
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	pool.RegisterCancel(task.ID, cancel)
	changed, err := svc.TrashObservedTask(ctx, observed)
	require.NoError(t, err)
	require.False(t, changed)
	require.NoError(t, run.Err())
	svc.SetHiddenTaskStopHooks(func(context.Context, string) error { return persistence.ErrProjectDenied }, nil)
	require.ErrorIs(t, svc.TrashTask(ctx, task.ID), persistence.ErrProjectDenied)
	require.NoError(t, run.Err())
	svc.SetHiddenTaskStopHooks(nil, nil)
	require.NoError(t, svc.ArchiveTask(ctx, task.ID))
	require.ErrorIs(t, run.Err(), context.Canceled)
	archived, err := svc.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCancelled, archived.Status)
	require.NotNil(t, archived.ArchivedAt)
	moved, err := svc.normalizeActiveTerminalTasks(ctx, []models.Task{*archived})
	require.NoError(t, err)
	require.Zero(t, moved)
	require.NoError(t, svc.RestoreTask(ctx, task.ID))
	restored, err := svc.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryBacklog, restored.Category)
	require.Equal(t, models.StatusCancelled, restored.Status)
}
