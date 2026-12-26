package sqlite

import (
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestTaskChecklistConflictsAndOwnership(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: "default", Title: "Checklist", Category: models.CategoryActive, Status: models.StatusCompleted}
	require.NoError(t, repo.Create(ctx, task))
	state, err := repo.GetTaskChecklist(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, state.Items)
	state.Items = []models.ChecklistItem{{ID: "a", Title: "First", Content: "Full text", Note: "Suggested fix"}, {ID: "b", Title: "Second", Content: "More text"}}
	state.Collapsed = true
	state.Mutation = "one"
	saved, changed, err := repo.SaveTaskChecklist(ctx, task.ID, state)
	require.NoError(t, err)
	require.True(t, changed)
	require.EqualValues(t, 1, saved.Revision)
	for _, id := range []string{"one", "conflicting"} {
		state.Mutation = id
		replay, changed, err := repo.SaveTaskChecklist(ctx, task.ID, state)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, saved, replay)
	}
	saved.Mutation = "invalid"
	saved.Items[0].Attachments = []string{"foreign.txt"}
	_, _, err = repo.SaveTaskChecklist(ctx, task.ID, saved)
	require.Error(t, err)
	_, err = db.Exec(`DELETE FROM tasks WHERE id=?`, task.ID)
	require.NoError(t, err)
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM task_checklists WHERE task_id=?`, task.ID).Scan(&count))
	require.Zero(t, count)
}
