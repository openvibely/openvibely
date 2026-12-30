package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestScheduleVisibilitySuspendsClaimsAndSkipsMissedStarts(t *testing.T) {
	for _, action := range []string{"archive", "trash"} {
		t.Run(action, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			tasks := NewTaskRepo(db, nil)
			schedules := NewScheduleRepo(db)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			task := createTestTask(t, tasks)
			now := time.Now().UTC().Truncate(time.Second)
			past := now.Add(-125 * time.Minute)
			future := now.Add(3 * time.Hour)
			series := []models.Schedule{
				{RunAt: past, RepeatType: models.RepeatMinutes, RepeatInterval: 30, Enabled: true},
				{RunAt: past, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true},
				{RunAt: future, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true},
				{RunAt: past, RepeatType: models.RepeatMinutes, RepeatInterval: 30, Enabled: false},
			}
			for i := range series {
				series[i].TaskID = task.ID
				require.NoError(t, schedules.Create(ctx, &series[i]))
			}
			setVisibility := func(action string) {
				t.Helper()
				changed, err := tasks.SetTaskVisibility(ctx, task.ProjectID, task.ID, action)
				require.NoError(t, err)
				require.True(t, changed)
			}
			stale, err := schedules.ListDue(ctx, now)
			require.NoError(t, err)
			require.Len(t, stale, 2)
			setVisibility(action)
			due, err := schedules.ListDue(ctx, now)
			require.NoError(t, err)
			require.Empty(t, due)
			listed, err := schedules.ListByProject(ctx, task.ProjectID)
			require.NoError(t, err)
			require.Empty(t, listed)
			_, count, err := schedules.ListSchedulesForDiscovery(ctx, task.ProjectID, persistence.ScheduleDiscoveryFilter{})
			require.NoError(t, err)
			require.Zero(t, count)
			for _, schedule := range stale {
				claimed, err := schedules.ClaimCalendarOccurrence(ctx, schedule, now, schedule.ComputeNextRun(now))
				require.NoError(t, err)
				require.False(t, claimed)
			}
			if action == "archive" {
				setVisibility("trash")
				setVisibility("restore")
				// Returning to Archive is still suspended.
				restored, err := schedules.GetByID(ctx, series[0].ID)
				require.NoError(t, err)
				require.True(t, restored.NextRun.Equal(past))
			}
			setVisibility("restore")
			expected := []*time.Time{series[0].ComputeNextRun(now), nil, &future, &past}
			for i, original := range series {
				restored, err := schedules.GetByID(ctx, original.ID)
				require.NoError(t, err)
				require.Equal(t, original.Enabled, restored.Enabled)
				require.Nil(t, restored.LastRun)
				if expected[i] == nil {
					require.Nil(t, restored.NextRun)
				} else {
					require.NotNil(t, restored.NextRun)
					require.True(t, restored.NextRun.Equal(*expected[i]))
				}
			}
			due, err = schedules.ListDue(ctx, *expected[0])
			require.NoError(t, err)
			require.Len(t, due, 1)
			require.Equal(t, series[0].ID, due[0].ID)
		})
	}
}

func TestHiddenScheduleCannotLeasePendingAutomation(t *testing.T) {
	db := testutil.NewTestDB(t)
	seedDispatchOrderRows(t, db, 3)
	_, err := db.Exec(`UPDATE tasks SET archived_at = CURRENT_TIMESTAMP WHERE id='dispatch-000002'`)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE tasks SET trashed_at = CURRENT_TIMESTAMP WHERE id='dispatch-000001'`)
	require.NoError(t, err)
	repo := NewAutomationRepo(db)
	dispatch, err := repo.LeaseNextDispatch(t.Context(), "scheduler", dispatchOrderNow, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	require.Equal(t, "dispatch-000000", dispatch.ID)
	dispatch, err = repo.LeaseNextDispatch(t.Context(), "scheduler", dispatchOrderNow, time.Minute)
	require.NoError(t, err)
	require.Nil(t, dispatch)
}

func TestHiddenScheduleExcludedFromPulseAndManualAutomation(t *testing.T) {
	for _, action := range []string{"archive", "trash"} {
		t.Run(action, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			fixture := seedAutomationLiveCountsDefinition(t, db, map[string]string{"trigger": "trigger"})
			tasks := NewTaskRepo(db, nil)
			task := createRuntimeScheduledTask(t, ctx, tasks, fixture.ProjectID, "Suspended")
			now := time.Now().UTC()
			createRuntimeAutomationSchedule(t, ctx, db, fixture, task.ID, fixture.Nodes["trigger"], now.Add(time.Hour))
			checkPulse := func(count int) {
				t.Helper()
				rows, err := NewUpcomingRepo(db).ListUpcomingScheduledTasks(ctx, fixture.ProjectID, now.Add(24*time.Hour))
				require.NoError(t, err)
				require.Len(t, rows, count)
			}
			checkPulse(1)
			changed, err := tasks.SetTaskVisibility(ctx, fixture.ProjectID, task.ID, action)
			require.NoError(t, err)
			require.True(t, changed)
			checkPulse(0)
			_, dispatches, err := NewAutomationRepo(db).ClaimManualAutomationRun(ctx, fixture.ProjectID, fixture.AutomationID, now)
			require.ErrorIs(t, err, persistence.ErrAutomationNoScheduleEntries)
			require.Empty(t, dispatches)
			changed, err = tasks.SetTaskVisibility(ctx, fixture.ProjectID, task.ID, "restore")
			require.NoError(t, err)
			require.True(t, changed)
			checkPulse(1)
		})
	}
}
