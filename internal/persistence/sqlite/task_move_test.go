package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestTaskMoveAdmissionAndImportRecovery(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: "default", Title: "Move admission", Category: models.CategoryActive, Status: models.StatusCompleted}
	require.NoError(t, repo.Create(ctx, task))
	move, err := repo.BeginTaskMove(ctx, task.ID, "cloud")
	require.NoError(t, err)
	source, err := repo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryCompleted, source.Category)
	_, err = db.Exec(`INSERT INTO executions(id,task_id,status) VALUES(?,?,'queued')`, persistence.NewID(), task.ID)
	require.ErrorContains(t, err, "moving or has moved")
	_, err = db.Exec(`UPDATE tasks SET status='running' WHERE id=?`, task.ID)
	require.ErrorContains(t, err, "moving or has moved")
	same, err := repo.BeginTaskMove(ctx, task.ID, "cloud")
	require.NoError(t, err)
	require.Equal(t, move, same)
	_, err = repo.BeginTaskMove(ctx, task.ID, "other-cloud")
	require.Error(t, err)
	require.NoError(t, repo.AbortTaskMove(ctx, task.ID, move.ID))
	frozen, err := repo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, frozen)

	snapshot := models.TaskMoveSnapshot{TransferID: persistence.NewID(), Task: models.Task{ID: persistence.NewID(), ProjectID: "default", Title: "Recovered import", Prompt: "Continue with context"}, Executions: []models.TaskMoveExecution{{Execution: models.Execution{ID: "old", Status: models.ExecCompleted, PromptSent: "Original request", Output: "Original answer"}}}}
	imported, err := repo.ImportTaskMove(ctx, snapshot)
	require.NoError(t, err)
	require.False(t, imported.Ready)
	claimed, err := repo.ClaimTaskMoveFollowup(ctx, imported.TaskID, snapshot.TransferID)
	require.NoError(t, err)
	require.False(t, claimed)
	frozen, err = repo.GetTaskMove(ctx, imported.TaskID)
	require.NoError(t, err)
	require.Equal(t, "receiving", frozen.State)
	_, err = db.Exec(`INSERT INTO executions(id,task_id,status) VALUES(?,?,'queued')`, persistence.NewID(), imported.TaskID)
	require.ErrorContains(t, err, "transfer is not finished")
	retried, err := repo.ImportTaskMove(ctx, snapshot)
	require.NoError(t, err)
	require.Equal(t, imported, retried)
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM executions WHERE task_id=?`, imported.TaskID).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, repo.FinishTaskMoveImport(ctx, imported.TaskID, snapshot.TransferID, "/tmp/transferred", "task/transferred"))
	claimed, err = repo.ClaimTaskMoveFollowup(ctx, imported.TaskID, snapshot.TransferID)
	require.NoError(t, err)
	require.True(t, claimed)
	// A new repository instance observes the durable receipt after reconnect.
	claimed, err = NewTaskRepo(db, nil).ClaimTaskMoveFollowup(ctx, imported.TaskID, snapshot.TransferID)
	require.NoError(t, err)
	require.False(t, claimed)

	frozen, err = repo.GetTaskMove(ctx, imported.TaskID)
	require.NoError(t, err)
	require.Nil(t, frozen)
	retried, err = repo.ImportTaskMove(ctx, snapshot)
	require.NoError(t, err)
	require.True(t, retried.Ready)
	require.Equal(t, imported.TaskID, retried.TaskID)
	_, err = db.Exec(`INSERT INTO executions(id,task_id,status) VALUES(?,?,'queued')`, persistence.NewID(), imported.TaskID)
	require.NoError(t, err)
}

func TestTaskMoveInvalidHistoryRollsBackImport(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	snapshot := models.TaskMoveSnapshot{TransferID: persistence.NewID(), Task: models.Task{ID: persistence.NewID(), ProjectID: "default", Title: "Invalid import"}, Executions: []models.TaskMoveExecution{{Execution: models.Execution{Status: models.ExecRunning}}}}
	_, err := repo.ImportTaskMove(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), snapshot)
	require.ErrorContains(t, err, "active execution")
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE title='Invalid import'`).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM task_move_imports`).Scan(&count))
	require.Zero(t, count)
}

func TestTaskMoveReturnRequiresLatestLineage(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Round trip identity", Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreePath: "/original/worktree", WorktreeBranch: "task/original"}
	require.NoError(t, repo.Create(ctx, task))
	snapshot := models.TaskMoveSnapshot{TransferID: persistence.NewID(), Task: *task}
	_, err := repo.ImportTaskMove(ctx, snapshot)
	require.ErrorContains(t, err, "already owns")
	outgoing, err := repo.BeginTaskMove(ctx, task.ID, "remote")
	require.NoError(t, err)
	require.NoError(t, repo.FinishTaskMove(ctx, task.ID, outgoing.ID, task.ID))
	_, err = repo.ImportTaskMove(ctx, snapshot)
	require.ErrorContains(t, err, "stale")
	snapshot.Lineage = []string{outgoing.ID}
	imported, err := repo.ImportTaskMove(ctx, snapshot)
	require.NoError(t, err)
	require.Equal(t, task.ID, imported.TaskID)
	restored, err := repo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task.WorktreePath, restored.WorktreePath)
	require.NoError(t, repo.FinishTaskMoveImport(ctx, task.ID, snapshot.TransferID, task.WorktreePath, task.WorktreeBranch))
	next, err := repo.BeginTaskMove(ctx, task.ID, "remote")
	require.NoError(t, err)
	require.Contains(t, next.Lineage, snapshot.TransferID)
	require.NoError(t, repo.FinishTaskMove(ctx, task.ID, next.ID, task.ID))
	snapshot.TransferID = persistence.NewID()
	_, err = repo.ImportTaskMove(ctx, snapshot)
	require.ErrorContains(t, err, "stale")
}

func TestTaskMoveRetirementRequiresConfirmedTransfer(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: "default", Title: "Retirement", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, repo.Create(ctx, task))
	poster := generatedPoster(t, db, task)
	var canceled []string
	repo.SetThumbnailCanceler(func(ids ...string) { canceled = append(canceled, ids...) })
	move, err := repo.BeginTaskMove(ctx, task.ID, "cloud")
	require.NoError(t, err)
	require.Error(t, repo.RetireTaskMove(ctx, task.ID, move.ID))
	_, err = db.Exec(`DELETE FROM tasks WHERE id=?`, task.ID)
	require.ErrorContains(t, err, "transfer is not finished")
	require.NoError(t, repo.FinishTaskMove(ctx, task.ID, move.ID, task.ID))
	require.Error(t, repo.RetireTaskMove(ctx, task.ID, persistence.NewID()))
	require.Empty(t, canceled)
	require.FileExists(t, poster)
	require.NoError(t, repo.RetireTaskMove(ctx, task.ID, move.ID))
	require.Equal(t, []string{task.ID}, canceled)
	require.NoFileExists(t, poster)
	gone, err := repo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, gone)
	receipt, err := repo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, receipt)
	snapshot := models.TaskMoveSnapshot{TransferID: persistence.NewID(), Task: *task}
	imported, err := repo.ImportTaskMove(ctx, snapshot)
	require.NoError(t, err)
	require.Equal(t, task.ID, imported.TaskID)
	_, err = db.Exec(`DELETE FROM tasks WHERE id=?`, task.ID)
	require.ErrorContains(t, err, "transfer is not finished")
	require.NoError(t, repo.FinishTaskMoveImport(ctx, task.ID, snapshot.TransferID, "/new/worktree", "task/return"))
	require.NoError(t, repo.AcknowledgeTaskMoveImport(ctx, task.ID, snapshot.TransferID))
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM task_move_imports WHERE task_id=?`, task.ID).Scan(&count))
	require.Zero(t, count)
	restored, err := repo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, restored)
}

func TestTaskMovePullRequestImportIsAtomic(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)
	snapshot := models.TaskMoveSnapshot{
		TransferID:  persistence.NewID(),
		Task:        models.Task{ID: persistence.NewID(), ProjectID: "default", Title: "Transfer PR"},
		PullRequest: &models.TaskPullRequest{TaskID: "source-task", PRNumber: 42, PRURL: "https://github.com/acme/repo/pull/42", PRState: "open"},
		Attachments: []models.Attachment{{ExecutionID: "missing-execution"}},
	}
	_, err := repo.ImportTaskMove(ctx, snapshot)
	require.ErrorContains(t, err, "Attachment message is missing")
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM task_pull_requests WHERE task_id=?`, snapshot.Task.ID).Scan(&count))
	require.Zero(t, count)
	task, err := repo.GetByID(ctx, snapshot.Task.ID)
	require.NoError(t, err)
	require.Nil(t, task)
	snapshot.Attachments = nil
	imported, err := repo.ImportTaskMove(ctx, snapshot)
	require.NoError(t, err)
	prRepo := NewTaskPullRequestRepo(db)
	pr, err := prRepo.GetByTaskID(ctx, imported.TaskID)
	require.NoError(t, err)
	require.NotNil(t, pr)
	require.Equal(t, snapshot.Task.ID, pr.TaskID)
	// An acknowledged retry must not overwrite newer destination publication state.
	require.NoError(t, prRepo.SetNeedsRepublish(ctx, imported.TaskID, true))
	_, err = repo.ImportTaskMove(ctx, snapshot)
	require.NoError(t, err)
	pr, err = prRepo.GetByTaskID(ctx, imported.TaskID)
	require.NoError(t, err)
	require.True(t, pr.NeedsRepublish)
}

// Production repositories read through a query-only pool. Handoff writes must
// use the registered writer, not the repository's reader connection directly.
func TestTaskMoveDedicatedWriter(t *testing.T) {
	connections, err := database.NewReadWrite(filepath.Join(t.TempDir(), "handoff.db"))
	require.NoError(t, err)
	defer connections.Close()
	unregister := RegisterDedicatedWriter(connections.Reader, connections.Writer)
	defer unregister()
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	var queryOnly int
	require.NoError(t, connections.Reader.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly))
	require.Equal(t, 1, queryOnly)
	_, err = connections.Writer.ExecContext(ctx, "INSERT INTO projects(id,name) VALUES('handoff-project','Handoff project')")
	require.NoError(t, err)
	repo := NewTaskRepo(connections.Reader, nil)
	task := &models.Task{ProjectID: "handoff-project", Title: "Outgoing", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, repo.Create(ctx, task))
	move, err := repo.BeginTaskMove(ctx, task.ID, "cloud")
	require.NoError(t, err)
	require.NoError(t, repo.AbortTaskMove(ctx, task.ID, move.ID))
	move, err = repo.BeginTaskMove(ctx, task.ID, "cloud")
	require.NoError(t, err)
	target := "r-713d761760b93621-" + task.ID
	require.NoError(t, repo.FinishTaskMove(ctx, task.ID, move.ID, target))
	require.NoError(t, repo.FinishTaskMove(ctx, task.ID, move.ID, target))
	finished, err := repo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "moved", finished.State)
	require.Equal(t, target, finished.TargetTaskID)
	require.NoError(t, repo.RetireTaskMove(ctx, task.ID, move.ID))
	source, err := repo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, source)
	snapshot := models.TaskMoveSnapshot{TransferID: persistence.NewID(), Task: models.Task{ID: task.ID, ProjectID: "handoff-project", Title: "Incoming"}}
	imported, err := repo.ImportTaskMove(ctx, snapshot)
	require.NoError(t, err)
	claimed, err := repo.ClaimTaskMoveFollowup(ctx, imported.TaskID, snapshot.TransferID)
	require.NoError(t, err)
	require.False(t, claimed)
	require.NoError(t, repo.FinishTaskMoveImport(ctx, imported.TaskID, snapshot.TransferID, "/task/worktree", "task/branch"))
	claimed, err = repo.ClaimTaskMoveFollowup(ctx, imported.TaskID, snapshot.TransferID)
	require.NoError(t, err)
	require.True(t, claimed)
	claimed, err = repo.ClaimTaskMoveFollowup(ctx, imported.TaskID, snapshot.TransferID)
	require.NoError(t, err)
	require.False(t, claimed, "retry must not admit another prompt")
	require.NoError(t, repo.AcknowledgeTaskMoveImport(ctx, imported.TaskID, snapshot.TransferID))
	var receipts int
	require.NoError(t, connections.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_move_imports WHERE transfer_id=?", snapshot.TransferID).Scan(&receipts))
	require.Zero(t, receipts)
}

func TestTaskMoveDeleteRollbackAndConflict(t *testing.T) {
	repo := NewTaskRepo(testutil.NewTestDB(t), nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Frozen source", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, repo.Create(ctx, task))
	move, err := repo.BeginTaskMove(ctx, task.ID, "cloud")
	require.NoError(t, err)
	_, deleted, err := repo.DeleteWithCleanupManifestIfCategory(ctx, task.ID, task.ProjectID, task.Category, nil)
	require.NoError(t, err)
	require.False(t, deleted)
	selected := persistence.WithTaskDeletionSelection(ctx, task.ID, move)
	_, deleted, err = repo.DeleteWithCleanupManifest(selected, task.ID, func(persistence.TaskDeletionManifest) error { return context.Canceled })
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, deleted)
	lock, err := repo.GetTaskMove(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, move, lock)
	require.NoError(t, repo.FinishTaskMove(ctx, task.ID, move.ID, "target"))
	_, deleted, err = repo.DeleteWithCleanupManifest(selected, task.ID, nil)
	require.ErrorIs(t, err, persistence.ErrTaskMoveChanged)
	require.False(t, deleted)
}

func TestTaskMoveDeleteImportRollbackAndCompletion(t *testing.T) {
	repo := NewTaskRepo(testutil.NewTestDB(t), nil)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	snapshot := models.TaskMoveSnapshot{TransferID: persistence.NewID(), Task: models.Task{ID: persistence.NewID(), ProjectID: "default", Title: "Receiving"}}
	imported, err := repo.ImportTaskMove(ctx, snapshot)
	require.NoError(t, err)
	id := imported.TaskID
	move, err := repo.GetTaskMove(ctx, id)
	require.NoError(t, err)
	selected := persistence.WithTaskDeletionSelection(ctx, id, move)
	_, deleted, err := repo.DeleteWithCleanupManifest(ctx, id, nil)
	require.NoError(t, err)
	require.False(t, deleted)
	_, deleted, err = repo.DeleteWithCleanupManifest(selected, id, func(persistence.TaskDeletionManifest) error { return context.Canceled })
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, deleted)
	current, err := repo.GetTaskMove(ctx, id)
	require.NoError(t, err)
	require.Equal(t, move, current)
	require.NoError(t, repo.FinishTaskMoveImport(ctx, id, move.ID, "/tmp/restored", "task/restored"))
	_, deleted, err = repo.DeleteWithCleanupManifest(selected, id, nil)
	require.ErrorIs(t, err, persistence.ErrTaskMoveChanged)
	require.False(t, deleted)
}
