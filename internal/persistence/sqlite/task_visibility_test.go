package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestTaskVisibilityLifecycleAndUserPins(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('viewer','viewer'); INSERT INTO org_memberships VALUES('default','viewer','member'); INSERT INTO project_members(project_id,user_id,role) VALUES('default','viewer','viewer')`)
	require.NoError(t, err)
	viewer := models.WithPrincipal(context.Background(), models.Principal{UserID: "viewer", OrgID: "default"})
	task := &models.Task{Title: "Visibility", ProjectID: "default", Category: models.CategoryBacklog, Status: models.StatusFailed}
	require.NoError(t, repo.Create(ctx, task))
	get := func(ctx context.Context) *models.Task {
		t.Helper()
		got, err := repo.GetByID(ctx, task.ID)
		require.NoError(t, err)
		require.NotNil(t, got)
		return got
	}
	change := func(action string) {
		t.Helper()
		changed, err := repo.SetTaskVisibility(ctx, "default", task.ID, action)
		require.NoError(t, err)
		require.True(t, changed)
		got := get(ctx)
		require.Equal(t, task.Category, got.Category)
		require.Equal(t, task.Status, got.Status)
	}
	require.NoError(t, repo.SetTaskPinned(viewer, "default", task.ID, true))
	require.False(t, get(ctx).Pinned)
	require.True(t, get(viewer).Pinned)
	board, err := repo.ListBoardByProjectWithCategorySorts(viewer, "default", "", "", "")
	require.NoError(t, err)
	require.Len(t, board, 1)
	require.True(t, board[0].Pinned)
	require.NoError(t, repo.SetTaskPinned(ctx, "default", task.ID, true))
	require.True(t, get(ctx).Pinned)
	_, err = repo.SetTaskVisibility(viewer, "default", task.ID, "trash")
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	_, err = repo.SetTaskVisibility(ctx, "other", task.ID, "archive")
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	stale := persistence.WithTaskVisibilitySelection(ctx, get(ctx))
	change("archive")
	require.False(t, get(ctx).Pinned)
	require.False(t, get(viewer).Pinned)
	require.Error(t, repo.SetTaskPinned(viewer, "default", task.ID, true))
	changed, err := repo.SetTaskVisibility(stale, "default", task.ID, "trash")
	require.NoError(t, err)
	require.False(t, changed)
	visible, err := repo.ListByProject(ctx, "default", "")
	require.NoError(t, err)
	require.Empty(t, visible)
	archived, err := repo.ListHiddenTasks(viewer, models.AllProjectsID, false)
	require.NoError(t, err)
	require.Len(t, archived, 1)
	require.NotNil(t, archived[0].ArchivedAt)
	change("trash")
	archivedNow, err := repo.ListHiddenTasks(ctx, "default", false)
	require.NoError(t, err)
	require.Empty(t, archivedNow)
	trash, err := repo.ListHiddenTasks(ctx, "default", true)
	require.NoError(t, err)
	require.Len(t, trash, 1)
	require.NotNil(t, trash[0].TrashedAt)
	change("restore")
	require.Equal(t, archived[0].ArchivedAt, get(ctx).ArchivedAt)
	require.Nil(t, get(ctx).TrashedAt)
	change("restore")
	require.False(t, get(ctx).Hidden())
	change("archive")
	change("trash")
	change("move:backlog")
	require.False(t, get(ctx).Hidden())
}

func TestTaskVisibilityExpiryFencesCleanup(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())
	task := createTestTask(t, repo)
	change := func(action string) {
		t.Helper()
		changed, err := repo.SetTaskVisibility(ctx, "default", task.ID, action)
		require.NoError(t, err)
		require.True(t, changed)
	}
	change("trash")
	cutoff := time.Now().UTC().Add(-14 * 24 * time.Hour)
	_, err := db.Exec(`UPDATE tasks SET trashed_at=datetime('now','-15 days') WHERE id=?`, task.ID)
	require.NoError(t, err)
	expired, err := repo.ListExpiredTrash(ctx, cutoff)
	require.NoError(t, err)
	require.Len(t, expired, 1)
	purge := func(when time.Time, want bool) {
		t.Helper()
		called := false
		_, deleted, err := repo.DeleteWithCleanupManifestIfTrashed(ctx, "default", task.ID, when, func(persistence.TaskDeletionManifest) error { called = true; return nil })
		require.NoError(t, err)
		require.Equal(t, want, deleted)
		require.Equal(t, want, called)
	}
	change("restore")
	purge(cutoff, false)
	change("trash")
	purge(cutoff, false)
	got, err := repo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, got.TrashedAt)
	_, deleted, err := repo.DeleteWithCleanupManifestIfTrashed(ctx, "default", task.ID, *got.TrashedAt, func(persistence.TaskDeletionManifest) error { return errors.New("abort") })
	require.Error(t, err)
	require.False(t, deleted)
	purge(*got.TrashedAt, true)
}

func TestTaskVisibilityAutoArchiveRechecksEligibility(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())
	cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour)
	create := func(name string) string {
		t.Helper()
		task := &models.Task{Title: name, ProjectID: "default", Category: models.CategoryCompleted, Status: models.StatusCompleted}
		require.NoError(t, repo.Create(ctx, task))
		_, err := db.Exec(`UPDATE tasks SET completed_at=datetime('now','-8 days'),updated_at=datetime('now','-8 days') WHERE id=?`, task.ID)
		require.NoError(t, err)
		return task.ID
	}
	id, scheduled, unmerged, busy := create("eligible"), create("scheduled"), create("unmerged"), create("busy")
	require.NoError(t, NewScheduleRepo(db).Create(ctx, &models.Schedule{TaskID: scheduled, RunAt: time.Now().UTC(), RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}))
	_, err := db.Exec(`UPDATE tasks SET worktree_branch='topic' WHERE id=?`, unmerged)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE tasks SET status='running' WHERE id=?`, busy)
	require.NoError(t, err)
	candidates, err := repo.ListAutoArchiveCandidates(ctx, cutoff)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Equal(t, id, candidates[0].ID)
	require.NoError(t, repo.SetTaskPinned(ctx, "default", id, true))
	for _, candidate := range []string{id, scheduled, unmerged, busy} {
		changed, err := repo.AutoArchiveTask(ctx, "default", candidate, cutoff)
		require.NoError(t, err)
		require.False(t, changed)
	}
	require.NoError(t, repo.SetTaskPinned(ctx, "default", id, false))
	changed, err := repo.AutoArchiveTask(ctx, "default", id, cutoff)
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = repo.SetTaskVisibility(ctx, "default", id, "restore")
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = repo.AutoArchiveTask(ctx, "default", id, cutoff)
	require.NoError(t, err)
	require.False(t, changed)
}

func TestTaskVisibilityPurgeDoesNotDeleteOrCancelChildren(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title,category,status,swarm_role,swarm_status,parent_task_id,trashed_at) VALUES
 ('lead','default','Lead','completed','completed','swarm_parent','dynamic',NULL,'2026-01-01'),
 ('worker','default','Worker','active','running','worker','dynamic','lead',NULL),
 ('later','default','Later','completed','completed','worker','dynamic','lead','2026-03-01')`)
	require.NoError(t, err)
	cutoff := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	_, deleted, err := repo.DeleteWithCleanupManifestIfTrashed(ctx, "default", "lead", cutoff, func(persistence.TaskDeletionManifest) error {
		t.Fatal("cleanup would disrupt a live worker")
		return nil
	})
	require.NoError(t, err)
	require.False(t, deleted)
	_, err = db.Exec(`UPDATE tasks SET category='completed', status='completed' WHERE id='worker'`)
	require.NoError(t, err)
	manifest, deleted, err := repo.DeleteWithCleanupManifestIfTrashed(ctx, "default", "lead", cutoff, nil)
	require.NoError(t, err)
	require.True(t, deleted)
	require.Equal(t, []string{"lead"}, manifest.TaskIDs)
	require.Empty(t, manifest.SwarmChildTaskIDs)
	for _, id := range []string{"worker", "later"} {
		task, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, task)
		require.Nil(t, task.ParentTaskID)
		require.Equal(t, models.StatusCompleted, task.Status)
		require.Equal(t, id == "later", task.Hidden())
	}
}

func TestTaskVisibilityTrashFencesTransferAndRollsBackPins(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	task := createTestTask(t, repo)
	require.NoError(t, repo.SetTaskPinned(ctx, task.ProjectID, task.ID, true))
	_, err := db.Exec(`INSERT INTO task_moves(task_id,id,destination,state) VALUES(?,'transfer','other','preparing')`, task.ID)
	require.NoError(t, err)
	trash := func(transfer string) (bool, error) {
		selected := persistence.WithTaskDeletionSelection(ctx, task.ID, &models.TaskMove{ID: transfer, State: "preparing"})
		return repo.SetTaskVisibility(selected, task.ProjectID, task.ID, "trash")
	}
	changed, err := trash("stale")
	require.ErrorIs(t, err, persistence.ErrTaskMoveChanged)
	require.False(t, changed)
	_, err = db.Exec(`CREATE TRIGGER reject_trash BEFORE UPDATE OF trashed_at ON tasks BEGIN SELECT RAISE(ABORT,'reject'); END;`)
	require.NoError(t, err)
	changed, err = trash("transfer")
	require.ErrorContains(t, err, "reject")
	require.False(t, changed)
	got, err := repo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.True(t, got.Pinned)
	require.False(t, got.Hidden())
	_, err = db.Exec(`DROP TRIGGER reject_trash`)
	require.NoError(t, err)
	changed, err = trash("transfer")
	require.NoError(t, err)
	require.True(t, changed)
	got, err = repo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.False(t, got.Pinned)
	require.NotNil(t, got.TrashedAt)
	move, err := repo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, move)
}

func TestTaskVisibilityRestoredActiveSurvivesNormalizationUntilTransition(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)
	for _, status := range []models.TaskStatus{models.StatusCancelled, models.StatusFailed} {
		task := &models.Task{ProjectID: "default", Title: string(status), Category: models.CategoryActive, Status: status}
		require.NoError(t, repo.Create(ctx, task))
		for _, action := range []string{"trash", "restore"} {
			changed, err := repo.SetTaskVisibility(ctx, task.ProjectID, task.ID, action)
			require.NoError(t, err)
			require.True(t, changed)
		}
		changes, err := repo.NormalizeProjectedActiveTerminalTasks(ctx, task.ProjectID)
		require.NoError(t, err)
		require.Empty(t, changes)
		board, err := repo.ListBoardByProjectWithCategorySorts(ctx, task.ProjectID, "active", "", "")
		require.NoError(t, err)
		require.Len(t, board, 1)
		require.True(t, board[0].RestoredActive)
		_, err = db.Exec(`UPDATE tasks SET status=status WHERE id=?`, task.ID)
		require.NoError(t, err)
		got, err := repo.GetByID(ctx, task.ID)
		require.NoError(t, err)
		require.True(t, got.RestoredActive)
		_, err = db.Exec(`UPDATE tasks SET status='pending' WHERE id=?`, task.ID)
		require.NoError(t, err)
		_, err = db.Exec(`UPDATE tasks SET status=? WHERE id=?`, status, task.ID)
		require.NoError(t, err)
		changes, err = repo.NormalizeProjectedActiveTerminalTasks(ctx, task.ProjectID)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		require.Equal(t, models.CategoryBacklog, changes[0].Category)
	}
}

func TestDisablingChainPreservesHiddenChildren(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title,category,status,parent_task_id,archived_at,trashed_at) VALUES
 ('parent','default','Parent','completed','completed',NULL,NULL,NULL),
 ('arch','default','Archived','backlog','blocked','parent',CURRENT_TIMESTAMP,NULL),
 ('pinned','default','Pinned','backlog','blocked','parent',NULL,NULL),
 ('trash','default','Trashed','backlog','blocked','parent',NULL,CURRENT_TIMESTAMP),
 ('child','default','Descendant','backlog','blocked','trash',NULL,NULL)`)
	require.NoError(t, err)
	require.NoError(t, repo.SetTaskPinned(ctx, "default", "pinned", true))
	require.NoError(t, repo.DeleteBlockedChildrenByParent(ctx, "parent"))
	for _, id := range []string{"arch", "trash", "child", "pinned"} {
		task, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, task)
		require.Equal(t, models.StatusBlocked, task.Status)
	}
}

func TestReorderPreservesAutoArchiveEligibility(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(t.Context())
	var ids []string
	for i, title := range []string{"First", "Middle", "Last"} {
		task := &models.Task{Title: title, ProjectID: "default", Category: models.CategoryCompleted, Status: models.StatusCompleted}
		require.NoError(t, repo.Create(ctx, task))
		_, err := db.Exec(`UPDATE tasks SET display_order=?, updated_at=datetime('now','-8 days'), completed_at=datetime('now','-8 days') WHERE id=?`, i, task.ID)
		require.NoError(t, err)
		ids = append(ids, task.ID)
	}
	check := func(want ...string) {
		t.Helper()
		rows, err := repo.ListByProject(ctx, "default", string(models.CategoryCompleted))
		require.NoError(t, err)
		require.Len(t, rows, len(want))
		for i, id := range want {
			require.Equal(t, id, rows[i].ID)
		}
		eligible, err := repo.ListAutoArchiveCandidates(ctx, time.Now().UTC().Add(-7*24*time.Hour))
		require.NoError(t, err)
		require.Len(t, eligible, len(ids), "both dragged and displaced tasks must remain eligible")
	}
	require.NoError(t, repo.ReorderTask(ctx, ids[2], 0))
	check(ids[2], ids[0], ids[1])
	require.NoError(t, repo.ReorderTaskRelative(ctx, ids[2], ids[1], false, "default"))
	check(ids...)
}
