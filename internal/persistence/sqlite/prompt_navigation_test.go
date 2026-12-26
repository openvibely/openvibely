package sqlite

import (
	"database/sql"
	"fmt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
	"time"
)

func TestPromptNavigationIndexAndDistantWindow(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewExecutionRepo(db)
	tasks := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	for _, category := range []models.TaskCategory{models.CategoryCompleted, models.CategoryChat} {
		t.Run(string(category), func(t *testing.T) {
			task := &models.Task{ProjectID: "default", Title: "navigation " + string(category), Prompt: "Original task prompt", Category: category, Status: models.StatusCompleted}
			require.NoError(t, tasks.Create(ctx, task))
			ids := []string{}
			for i := 0; i < 125; i++ {
				e := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted, IsFollowup: i != 0, PromptSent: fmt.Sprintf("Prompt %d", i), StartedAt: time.Unix(1000, 0)}
				require.NoError(t, repo.Create(ctx, e))
				ids = append(ids, e.ID)
			}
			// Force identical timestamps to exercise the stable tiebreaker.
			_, err := db.Exec("UPDATE executions SET started_at='2026-01-01 00:00:00' WHERE task_id=?", task.ID)
			require.NoError(t, err)
			project, taskID := "", task.ID
			if category == models.CategoryChat {
				project, taskID = "default", ""
			}
			first, err := repo.ReadPromptNavigation(ctx, project, taskID, "", "index")
			require.NoError(t, err)
			require.Len(t, first.Items, 100)
			require.True(t, first.HasEarlier)
			require.Empty(t, first.Executions)
			second, err := repo.ReadPromptNavigation(ctx, project, taskID, first.Items[0].ID, "index")
			require.NoError(t, err)
			require.Len(t, second.Items, 25)
			require.False(t, second.HasEarlier)
			require.Equal(t, ids[0], second.Items[0].ID)
			require.Equal(t, ids[124], first.Items[99].ID)
			require.Empty(t, second.Items[0].Label)
			require.NotEmpty(t, second.Items[0].Order)
			reference, err := repo.ReadPromptNavigation(ctx, project, taskID, ids[124], "reference")
			require.NoError(t, err)
			require.Len(t, reference.Items, 1)
			require.Equal(t, first.Items[99], reference.Items[0])
			require.Empty(t, reference.Executions)
			window, err := repo.ReadPromptNavigation(ctx, project, taskID, ids[20], "window")
			require.NoError(t, err)
			require.Len(t, window.Executions, 9)
			require.Equal(t, ids[16], window.Items[0].ID)
			require.Equal(t, ids[24], window.Items[8].ID)
			require.True(t, window.HasEarlier)
			require.True(t, window.HasNewer)
			older, err := repo.ReadPromptNavigation(ctx, project, taskID, ids[16], "older")
			require.NoError(t, err)
			require.Len(t, older.Executions, 5)
			require.Equal(t, ids[11], older.Items[0].ID)
			require.Equal(t, ids[15], older.Items[4].ID)
			newer, err := repo.ReadPromptNavigation(ctx, project, taskID, ids[24], "newer")
			require.NoError(t, err)
			require.Len(t, newer.Executions, 5)
			require.Equal(t, ids[25], newer.Items[0].ID)
			require.Equal(t, ids[29], newer.Items[4].ID)
			oldest, err := repo.ReadPromptNavigation(ctx, project, taskID, ids[0], "older")
			require.NoError(t, err)
			require.Empty(t, oldest.Items)
			require.False(t, oldest.HasEarlier)
			latest, err := repo.ReadPromptNavigation(ctx, project, taskID, ids[123], "newer")
			require.NoError(t, err)
			require.Len(t, latest.Items, 1)
			require.False(t, latest.HasNewer)
			_, err = repo.ReadPromptNavigation(ctx, project, taskID, "wrong-owner", "window")
			require.ErrorIs(t, err, sql.ErrNoRows)
			if taskID != "" {
				rerun := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "retry", StartedAt: time.Now()}
				require.NoError(t, repo.Create(ctx, rerun))
				index, err := repo.ReadPromptNavigation(ctx, project, taskID, "", "index")
				require.NoError(t, err)
				require.Equal(t, ids[124], index.Items[99].ID)
				ref, err := repo.ReadPromptNavigation(ctx, project, taskID, rerun.ID, "reference")
				require.NoError(t, err)
				require.Empty(t, ref.Items)
				require.NotNil(t, ref.Items, "empty references serialize as an array")
				rerunWindow, err := repo.ReadPromptNavigation(ctx, project, taskID, rerun.ID, "window")
				require.NoError(t, err)
				require.False(t, rerunWindow.Items[len(rerunWindow.Items)-1].ShowPrompt)
			}
			require.NoError(t, repo.Complete(ctx, ids[20], models.ExecCompleted, strings.Repeat("response\n[Using tool: shell | echo]\n[Tool shell done]\n"+strings.Repeat("result\n", 10000)+"[/Tool]\n", 20), "", 0, 0))
			preview, err := repo.ReadPromptNavigation(ctx, project, taskID, ids[20], "preview")
			require.NoError(t, err)
			require.Len(t, preview.Executions, 1)
			require.Less(t, len(preview.Executions[0].Output), 400000)
		})
	}
}
