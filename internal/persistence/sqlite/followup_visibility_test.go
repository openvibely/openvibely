package sqlite

import (
	"testing"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestFollowupVisibility(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	tasks := NewTaskRepo(db, nil)
	executions := NewExecutionRepo(db)
	inputs := NewThreadInputRepo(db)
	bus := events.NewBroadcaster()
	inputs.broadcaster, executions.broadcaster = bus, bus
	for _, test := range []struct {
		name, mode     string
		archive, trash bool
	}{
		{"archived", "direct", true, false},
		{"trashed", "direct", false, true},
		{"trashed from archive", "direct", true, true},
		{"queued behind a turn", "queue", true, true},
		{"queued during admission", "busy", true, false},
		{"admission rollback", "failure", true, true},
		{"queued rollback", "queue failure", true, true},
		{"system continuation", "system", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			task := &models.Task{ProjectID: "default", Title: test.name, Status: models.StatusCompleted, Category: models.CategoryCompleted, Priority: 2}
			require.NoError(t, tasks.Create(ctx, task))
			_, err := db.Exec(`UPDATE tasks SET category='completed',status=CASE WHEN ? THEN 'running' ELSE 'completed' END,
                archived_at=CASE WHEN ? THEN CURRENT_TIMESTAMP END,trashed_at=CASE WHEN ? THEN CURRENT_TIMESTAMP END WHERE id=?`, test.mode == "busy", test.archive, test.trash, task.ID)
			require.NoError(t, err)
			before, err := tasks.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.True(t, before.Hidden())
			sub, err := bus.SubscribeProject(task.ProjectID)
			require.NoError(t, err)
			defer bus.Unsubscribe(sub)
			msg := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, Source: models.TaskOriginWeb, Content: "Continue", AttachmentSessionID: "session"}
			switch test.mode {
			case "queue failure":
				_, err = db.Exec(`CREATE TRIGGER reject_reactivation BEFORE UPDATE OF archived_at ON tasks BEGIN SELECT RAISE(ABORT,'reactivation failed'); END`)
				require.NoError(t, err)
				defer db.Exec(`DROP TRIGGER reject_reactivation`)
				require.ErrorContains(t, inputs.CreateQueued(ctx, msg), "reactivation failed")
				pending, err := inputs.ListPendingForTask(ctx, task.ID)
				require.NoError(t, err)
				require.Empty(t, pending)
			case "queue", "system":
				if test.mode == "system" {
					msg.Source = models.TaskOriginSystemAgent
				}
				require.NoError(t, inputs.CreateQueued(ctx, msg))
				if test.mode == "system" {
					ids, err := inputs.ListRecoverableQueuedTaskIDs(ctx, 100)
					require.NoError(t, err)
					require.NotContains(t, ids, task.ID)
					exec := &models.Execution{TaskID: task.ID, IsFollowup: true}
					require.ErrorIs(t, inputs.ClaimQueuedForTaskExecution(ctx, msg.ID, exec), persistence.ErrInputNotPending)
					_, err = executions.CreateDirectTaskFollowupOrQueue(ctx, exec, msg)
					require.ErrorIs(t, err, persistence.ErrActiveLaneTaskChanged)
				}
			default:
				if test.mode == "failure" {
					_, err = db.Exec(`CREATE TRIGGER reject_followup BEFORE INSERT ON executions BEGIN SELECT RAISE(ABORT,'admission failed'); END`)
					require.NoError(t, err)
					defer db.Exec(`DROP TRIGGER reject_followup`)
				}
				exec := &models.Execution{TaskID: task.ID, IsFollowup: true, PromptSent: msg.Content}
				started, err := executions.CreateDirectTaskFollowupOrQueue(ctx, exec, msg)
				if test.mode == "failure" {
					require.ErrorContains(t, err, "admission failed")
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, test.mode == "direct", started)
			}
			after, err := tasks.GetByID(ctx, task.ID)
			require.NoError(t, err)
			if test.mode == "failure" || test.mode == "queue failure" || test.mode == "system" {
				require.Equal(t, before, after)
				require.Empty(t, sub)
				return
			}
			require.False(t, after.Hidden())
			require.Equal(t, models.CategoryActive, after.Category)
			if test.mode == "direct" {
				require.Equal(t, models.StatusQueued, after.Status)
			} else {
				require.Equal(t, before.Status, after.Status)
				require.NotEmpty(t, msg.ID)
				require.Equal(t, "session", msg.AttachmentSessionID)
			}
			require.Len(t, sub, 1)
			event := <-sub
			require.Equal(t, events.TaskBoardUpdated, event.Type)
			require.Equal(t, task.ID, event.TaskID)
		})
	}
}
