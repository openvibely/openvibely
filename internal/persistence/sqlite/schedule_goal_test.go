package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestScheduledGoalReactivation(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	broadcaster := events.NewBroadcaster()
	tasks, schedules, goals := NewTaskRepo(db, broadcaster), NewScheduleRepo(db), NewTaskGoalRepo(db)
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		status       models.TaskGoalStatus
		repeat       models.RepeatType
		clearContext bool
		reactivate   bool
	}{
		{models.TaskGoalStatusAchieved, models.RepeatHours, true, true},
		{models.TaskGoalStatusBlocked, models.RepeatDaily, false, true},
		{models.TaskGoalStatusPaused, models.RepeatHours, true, false},
		{models.TaskGoalStatusActive, models.RepeatHours, true, false},
		{models.TaskGoalStatusCleared, models.RepeatHours, true, false},
		{models.TaskGoalStatusFailed, models.RepeatHours, true, false},
		{models.TaskGoalStatusAchieved, models.RepeatOnce, true, false},
		{models.TaskGoalStatusBlocked, models.RepeatOnce, true, false},
	} {
		t.Run(string(tc.status)+"/"+string(tc.repeat), func(t *testing.T) {
			task := createRuntimeScheduledTask(t, ctx, tasks, "default", t.Name())
			s := models.Schedule{TaskID: task.ID, RunAt: now.Add(-time.Minute), RepeatType: tc.repeat, RepeatInterval: 1, Enabled: true, ClearContextOnStart: tc.clearContext}
			require.NoError(t, schedules.Create(ctx, &s))
			goal := &models.TaskGoal{TaskID: task.ID, GoalID: persistence.NewID(), Objective: "Verify the fix"}
			require.NoError(t, goals.CreateOrReplace(ctx, goal))
			var err error
			switch tc.status {
			case models.TaskGoalStatusAchieved:
				goal, err = goals.MarkAchieved(ctx, task.ID, goal.GoalID, "done")
			case models.TaskGoalStatusBlocked, models.TaskGoalStatusActive:
				// Keep an active goal's partial blocker count across runs.
				for i := 0; i < 3; i++ {
					goal, err = goals.RecordBlockedReport(ctx, task.ID, goal.GoalID, "offline", "unavailable")
					require.NoError(t, err)
					if tc.status == models.TaskGoalStatusActive {
						break
					}
				}
			default:
				goal, err = goals.UpdateStatus(ctx, task.ID, goal.GoalID, tc.status, "prior status", false)
			}
			require.NoError(t, err)
			require.Equal(t, tc.status, goal.Status)
			sub, err := broadcaster.SubscribeProject(task.ProjectID)
			require.NoError(t, err)
			defer broadcaster.Unsubscribe(sub)
			claimed, err := tasks.AdmitScheduledCalendarOccurrence(ctx, s, now, s.ComputeNextRun(now))
			require.NoError(t, err)
			require.True(t, claimed)
			saved, err := goals.GetByTaskID(ctx, task.ID)
			require.NoError(t, err)
			var updates []events.TaskEvent
			for len(sub) > 0 {
				if ev := <-sub; ev.Type == events.TaskGoalUpdated {
					updates = append(updates, ev)
				}
			}
			if !tc.reactivate {
				require.Empty(t, updates)
				require.Equal(t, goal, saved)
				return
			}
			require.Len(t, updates, 1)
			require.Equal(t, goal.GoalID, updates[0].GoalID)
			require.Equal(t, "active", updates[0].GoalStatus)
			require.True(t, saved.IsEvaluable())
			require.Equal(t, goal.GoalID, saved.GoalID)
			require.Equal(t, goal.Objective, saved.Objective)
			require.Equal(t, goal.RunAsUserID, saved.RunAsUserID)
			require.Nil(t, saved.AchievedAt)
			require.Nil(t, saved.LastCheckedAt)
			require.Nil(t, saved.BlockerLastSeenAt)
			require.Empty(t, saved.BlockerReason)
			require.Empty(t, saved.BlockerKey)
			require.Zero(t, saved.BlockerCount)

			// A stale scheduler retry must not undo a result from this run.
			finished, err := goals.MarkAchieved(ctx, task.ID, goal.GoalID, "done again")
			require.NoError(t, err)
			claimed, err = tasks.AdmitScheduledCalendarOccurrence(ctx, s, now, s.ComputeNextRun(now))
			require.NoError(t, err)
			require.False(t, claimed)
			saved, err = goals.GetByTaskID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, finished, saved)
		})
	}
}

func TestScheduledGoalAutomationOnlyReactivatesOnNewDispatch(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	fixture := seedAutomationLiveCountsDefinition(t, db, map[string]string{"trigger": "trigger"})
	repo, goals := NewAutomationRepo(db), NewTaskGoalRepo(db)
	now := time.Now().UTC().Truncate(time.Second)
	task := createRuntimeScheduledTask(t, ctx, NewTaskRepo(db, nil), fixture.ProjectID, "Recurring automation")
	s := createRuntimeAutomationSchedule(t, ctx, db, fixture, task.ID, fixture.Nodes["trigger"], now.Add(-time.Minute))
	s.RepeatType = models.RepeatHours
	require.NoError(t, NewScheduleRepo(db).Update(ctx, &s))
	goal := &models.TaskGoal{TaskID: task.ID, GoalID: persistence.NewID(), Objective: "Verify the fix", Status: models.TaskGoalStatusAchieved}
	require.NoError(t, goals.CreateOrReplace(ctx, goal))
	_, dispatch, err := repo.ClaimScheduledOccurrence(ctx, s, now, s.ComputeNextRun(now))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	saved, err := goals.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.True(t, saved.IsEvaluable())
	finished, err := goals.MarkAchieved(ctx, task.ID, goal.GoalID, "done")
	require.NoError(t, err)
	// The first dispatch still holds the task reservation, so the next one skips.
	later := now.Add(time.Hour)
	s.NextRun = s.ComputeNextRun(now)
	_, dispatch, err = repo.ClaimScheduledOccurrence(ctx, s, later, s.ComputeNextRun(later))
	require.NoError(t, err)
	require.Nil(t, dispatch)
	saved, err = goals.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, finished, saved)
}
