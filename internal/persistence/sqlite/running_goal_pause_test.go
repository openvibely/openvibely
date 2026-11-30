package sqlite

import (
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestGoalChangesDoNotInterruptRunningContinuation(t *testing.T) {
	for _, change := range []string{"pause", "clear", "replace"} {
		t.Run(change, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
			task := createThreadInputTask(t, ctx, db, "default")
			require.NoError(t, NewTaskRepo(db, nil).UpdateStatus(ctx, task.ID, models.StatusCompleted))
			goals := NewTaskGoalRepo(db)
			goal := models.TaskGoal{TaskID: task.ID, GoalID: "running-goal", Objective: "Finish"}
			require.NoError(t, goals.CreateOrReplace(ctx, &goal))
			input := models.ThreadInput{Content: "Continue", Source: models.TaskOriginSystemAgent, OriginAgent: models.AgentSystemKindGoal, GoalID: goal.GoalID}
			execution := models.Execution{TaskID: task.ID, IsFollowup: true}
			executions := NewExecutionRepo(db)
			started, err := executions.CreateDirectTaskFollowupOrQueue(ctx, &execution, &input)
			require.NoError(t, err)
			require.True(t, started)
			require.NoError(t, executions.MarkRunning(ctx, execution.ID))

			switch change {
			case "pause":
				_, err = goals.UpdateStatus(ctx, task.ID, goal.GoalID, models.TaskGoalStatusPaused, "paused by user", false)
			case "clear":
				err = goals.Clear(ctx, task.ID, "cleared by user")
			case "replace":
				replacement := models.TaskGoal{TaskID: task.ID, GoalID: "replacement", Objective: "Different work"}
				err = goals.CreateOrReplace(ctx, &replacement)
			}
			require.NoError(t, err)

			// Worker/tool authorization, the next provider send, and recovery all
			// allow the admitted run to finish independently of the goal's state.
			identities := NewRunIdentityRepo(db)
			require.NoError(t, identities.CheckExecutionGoal(ctx, execution.ID, task.ID))
			require.NoError(t, NewThreadInputRepo(db).CheckSteeringDelivery(ctx, execution.ID, nil))
			require.NoError(t, executions.MarkRunning(ctx, execution.ID))
			require.ErrorIs(t, identities.CheckExecutionGoal(ctx, execution.ID, "another-task"), persistence.ErrProjectDenied)
			stored, err := executions.GetByID(ctx, execution.ID)
			require.NoError(t, err)
			require.Equal(t, models.ExecRunning, stored.Status)

			// Status changes do not block work submitted by the existing goal.
			// A replaced goal still cannot impersonate the new goal identity.
			next := models.Execution{TaskID: task.ID, IsFollowup: true}
			nextInput := models.ThreadInput{Content: "Continue again", Source: models.TaskOriginSystemAgent, OriginAgent: models.AgentSystemKindGoal, GoalID: goal.GoalID}
			started, err = executions.CreateDirectTaskFollowupOrQueue(ctx, &next, &nextInput)
			if change == "replace" {
				require.ErrorIs(t, err, persistence.ErrProjectDenied)
			} else {
				require.NoError(t, err)
				require.NotEmpty(t, nextInput.ID)
			}
			require.False(t, started)
		})
	}
}

func TestPausedGoalAllowsQueuedContinuationStartup(t *testing.T) {
	for _, timing := range []string{"before admission", "while queued"} {
		t.Run(timing, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
			task := createThreadInputTask(t, ctx, db, "default")
			require.NoError(t, NewTaskRepo(db, nil).UpdateStatus(ctx, task.ID, models.StatusCompleted))
			goals := NewTaskGoalRepo(db)
			goal := models.TaskGoal{TaskID: task.ID, GoalID: "queued-goal", Objective: "Finish"}
			require.NoError(t, goals.CreateOrReplace(ctx, &goal))
			pause := func() {
				_, err := goals.UpdateStatus(ctx, task.ID, goal.GoalID, models.TaskGoalStatusPaused, "paused by user", false)
				require.NoError(t, err)
			}
			if timing == "before admission" {
				pause()
			}
			input := models.ThreadInput{Content: "Continue", Source: models.TaskOriginSystemAgent, OriginAgent: models.AgentSystemKindGoal, GoalID: goal.GoalID}
			execution := models.Execution{TaskID: task.ID, IsFollowup: true}
			executions := NewExecutionRepo(db)
			started, err := executions.CreateDirectTaskFollowupOrQueue(ctx, &execution, &input)
			require.NoError(t, err)
			require.True(t, started)
			if timing == "while queued" {
				pause()
			}
			require.NoError(t, NewRunIdentityRepo(db).CheckExecutionGoal(ctx, execution.ID, task.ID))
			require.NoError(t, executions.MarkRunning(ctx, execution.ID))
			require.NoError(t, NewThreadInputRepo(db).CheckSteeringDelivery(ctx, execution.ID, nil))
			stored, err := executions.GetByID(ctx, execution.ID)
			require.NoError(t, err)
			require.Equal(t, models.ExecRunning, stored.Status)
			storedGoal, err := goals.GetByTaskID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.TaskGoalStatusPaused, storedGoal.Status)
		})
	}
}
