package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestTaskMoveAdmissionAndImportRecovery(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := context.Background()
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

	snapshot := models.TaskMoveSnapshot{TransferID: persistence.NewID(), Task: models.Task{ProjectID: "default", Title: "Recovered import", Prompt: "Continue with context"}, Executions: []models.TaskMoveExecution{{Execution: models.Execution{ID: "old", Status: models.ExecCompleted, PromptSent: "Original request", Output: "Original answer"}}}}
	imported, err := repo.ImportTaskMove(ctx, snapshot)
	require.NoError(t, err)
	require.False(t, imported.Ready)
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
	snapshot := models.TaskMoveSnapshot{TransferID: persistence.NewID(), Task: models.Task{ProjectID: "default", Title: "Invalid import"}, Executions: []models.TaskMoveExecution{{Execution: models.Execution{Status: models.ExecRunning}}}}
	_, err := repo.ImportTaskMove(context.Background(), snapshot)
	require.ErrorContains(t, err, "active execution")
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE title='Invalid import'`).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM task_move_imports`).Scan(&count))
	require.Zero(t, count)
}
