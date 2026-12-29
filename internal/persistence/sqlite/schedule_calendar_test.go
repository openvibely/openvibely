package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestScheduleCalendarBulkPauseIsAtomicAndUndoPreservesPriorPause(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	tasks := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	now := time.Now().UTC().Truncate(time.Second)
	var ids []string
	task := createTestTask(t, tasks)
	for _, enabled := range []bool{true, true, false} {
		s := &models.Schedule{TaskID: task.ID, RunAt: now.Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: enabled}
		require.NoError(t, repo.Create(ctx, s))
		ids = append(ids, s.ID)
	}
	_, err := repo.ApplyCalendarAction(ctx, "default", models.ScheduleCalendarAction{Action: "pause", ScheduleIDs: []string{ids[0], "not-in-project"}}, now)
	require.True(t, errors.Is(err, persistence.ErrScheduleCalendarSelection))
	unchanged, err := repo.GetByID(ctx, ids[0])
	require.NoError(t, err)
	require.True(t, unchanged.Enabled)
	inverse, err := repo.ApplyCalendarAction(ctx, "default", models.ScheduleCalendarAction{Action: "pause", ScheduleIDs: append(ids, ids[0])}, now)
	require.NoError(t, err)
	require.Equal(t, ids[:2], inverse.ScheduleIDs)
	for _, id := range ids {
		s, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.False(t, s.Enabled)
	}
	_, err = repo.ApplyCalendarAction(ctx, "default", inverse, now)
	require.NoError(t, err)
	for i, id := range ids {
		s, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, i < 2, s.Enabled)
	}
}

func TestScheduleCalendarDateSkipsAndProjectPause(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	tasks := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	day := time.Date(2026, 3, 8, 0, 0, 0, 0, loc) // 23-hour DST day
	task := createTestTask(t, tasks)
	s := &models.Schedule{TaskID: task.ID, RunAt: day.Add(2 * time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, s))
	skip := models.ScheduleSkip{StartAt: day.Unix(), EndAt: day.AddDate(0, 0, 1).Unix()}
	inverse, err := repo.ApplyCalendarAction(ctx, "default", models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{skip}}, day)
	require.NoError(t, err)
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{{day.Add(-time.Second), false}, {day, true}, {day.AddDate(0, 0, 1).Add(-time.Second), true}, {day.AddDate(0, 0, 1), false}, {day.AddDate(0, 0, 7), false}} {
		suppressed, _, err := repo.SuppressedOccurrence(ctx, s.ID, tc.at)
		require.NoError(t, err)
		require.Equal(t, tc.want, suppressed)
	}
	_, err = repo.ApplyCalendarAction(ctx, "default", inverse, day)
	require.NoError(t, err)
	suppressed, _, err := repo.SuppressedOccurrence(ctx, s.ID, s.RunAt)
	require.NoError(t, err)
	require.False(t, suppressed)
	_, err = repo.ApplyCalendarAction(ctx, "default", models.ScheduleCalendarAction{Action: "pause_all"}, day)
	require.NoError(t, err)
	// Project pause must cover newly created schedules too without modifying enabled.
	later := &models.Schedule{TaskID: task.ID, RunAt: day.Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, later))
	suppressed, _, err = repo.SuppressedOccurrence(ctx, later.ID, later.RunAt)
	require.NoError(t, err)
	require.True(t, suppressed)
	_, err = repo.ApplyCalendarAction(ctx, "default", models.ScheduleCalendarAction{Action: "pause", ScheduleIDs: []string{s.ID}}, day)
	require.NoError(t, err)
	_, err = repo.ApplyCalendarAction(ctx, "default", models.ScheduleCalendarAction{Action: "resume_all"}, day.Add(3*time.Hour))
	require.NoError(t, err)
	paused, err := repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	require.False(t, paused.Enabled)
	active, err := repo.GetByID(ctx, later.ID)
	require.NoError(t, err)
	require.True(t, active.Enabled)
	// A pause that ended while the scheduler was offline still suppresses missed runs.
	suppressed, _, err = repo.SuppressedOccurrence(ctx, later.ID, later.RunAt)
	require.NoError(t, err)
	require.True(t, suppressed)
	suppressed, _, err = repo.SuppressedOccurrence(ctx, later.ID, day.Add(3*time.Hour))
	require.NoError(t, err)
	require.False(t, suppressed)
}

func TestScheduleCalendarResumeDoesNotReplayMissedRuns(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	tasks := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	now := time.Now().UTC()
	task := createTestTask(t, tasks)
	for _, repeat := range []models.RepeatType{models.RepeatOnce, models.RepeatMinutes} {
		s := &models.Schedule{TaskID: task.ID, RunAt: now.Add(-time.Hour), RepeatType: repeat, RepeatInterval: 1, Enabled: false}
		require.NoError(t, repo.Create(ctx, s))
		_, err := repo.ApplyCalendarAction(ctx, "default", models.ScheduleCalendarAction{Action: "resume", ScheduleIDs: []string{s.ID}}, now)
		require.NoError(t, err)
		got, err := repo.GetByID(ctx, s.ID)
		require.NoError(t, err)
		if repeat == models.RepeatOnce {
			require.Nil(t, got.NextRun)
		} else {
			require.True(t, got.NextRun.After(now))
		}
	}
}

func TestCalendarDispatchAdmissionRechecksBlackout(t *testing.T) {
	for _, action := range []string{"pause", "pause_all", "skip"} {
		t.Run(action, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			repo := NewScheduleRepo(db)
			tasks := NewTaskRepo(db, nil)
			task := createTestTask(t, tasks)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			now := time.Now().UTC().Truncate(time.Second)
			schedule := &models.Schedule{TaskID: task.ID, RunAt: now, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
			require.NoError(t, repo.Create(ctx, schedule))
			suppressed, _, err := repo.SuppressedOccurrence(ctx, schedule.ID, now)
			require.NoError(t, err)
			require.False(t, suppressed)
			request := models.ScheduleCalendarAction{Action: action}
			if action == "pause" {
				request.ScheduleIDs = []string{schedule.ID}
			}
			if action == "skip" {
				request.Skips = []models.ScheduleSkip{{ScheduleID: schedule.ID, StartAt: now.Unix(), EndAt: now.Add(time.Hour).Unix()}}
			}
			inverse, err := repo.ApplyCalendarAction(ctx, "default", request, now)
			require.NoError(t, err)
			admitted, err := repo.ClaimCalendarOccurrence(ctx, *schedule, now, nil)
			require.NoError(t, err)
			require.False(t, admitted, "a stale preflight must not authorize ordinary dispatch")
			_, _, err = NewAutomationRepo(db).ClaimScheduledOccurrence(ctx, *schedule, now, nil)
			require.ErrorIs(t, err, persistence.ErrAutomationScheduleChanged, "automation admission must reject before loading ownership")
			stored, err := repo.GetByID(ctx, schedule.ID)
			require.NoError(t, err)
			require.Nil(t, stored.LastRun)
			require.Equal(t, schedule.NextRun, stored.NextRun)
			// Restore without consuming this due occurrence, then admit exactly once.
			if action == "pause" {
				_, err = repo.ApplyCalendarAction(ctx, "default", inverse, now.Add(-time.Second))
			} else {
				_, err = repo.ApplyCalendarAction(ctx, "default", inverse, now)
			}
			require.NoError(t, err)
			if action == "pause_all" {
				return
			} // resume-all deliberately consumes overdue runs
			admitted, err = repo.ClaimCalendarOccurrence(ctx, *schedule, now, nil)
			require.NoError(t, err)
			require.True(t, admitted)
			admitted, err = repo.ClaimCalendarOccurrence(ctx, *schedule, now, nil)
			require.NoError(t, err)
			require.False(t, admitted, "same occurrence is admitted only once")
		})
	}
}

func TestAutomationCalendarAdmissionRechecksBlackout(t *testing.T) {
	for _, action := range []string{"pause_all", "skip"} {
		t.Run(action, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := context.Background()
			fixture := seedAutomationLiveCountsDefinition(t, db, map[string]string{"trigger": "trigger"})
			tasks := NewTaskRepo(db, nil)
			task := createRuntimeScheduledTask(t, ctx, tasks, fixture.ProjectID, "Calendar admission")
			now := time.Now().UTC().Truncate(time.Second)
			schedule := createRuntimeAutomationSchedule(t, ctx, db, fixture, task.ID, fixture.Nodes["trigger"], now.Add(-time.Minute))
			schedules := NewScheduleRepo(db)
			suppressed, _, err := schedules.SuppressedOccurrence(ctx, schedule.ID, *schedule.NextRun)
			require.NoError(t, err)
			require.False(t, suppressed)
			request := models.ScheduleCalendarAction{Action: action}
			if action == "skip" {
				request.Skips = []models.ScheduleSkip{{ScheduleID: schedule.ID, StartAt: schedule.NextRun.Unix(), EndAt: now.Add(time.Hour).Unix()}}
			}
			_, err = schedules.ApplyCalendarAction(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), fixture.ProjectID, request, now)
			require.NoError(t, err)
			invocation, dispatch, err := NewAutomationRepo(db).ClaimScheduledOccurrence(ctx, schedule, now, schedule.ComputeNextRun(now))
			require.ErrorIs(t, err, persistence.ErrAutomationScheduleChanged)
			require.Nil(t, invocation)
			require.Nil(t, dispatch)
			var count int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM automation_invocations WHERE automation_id = ?`, fixture.AutomationID).Scan(&count))
			require.Zero(t, count)
		})
	}
}

func TestCalendarAdmissionReleasePreservesLaterEdit(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := createTestTask(t, NewTaskRepo(db, nil))
	now := time.Now().UTC().Truncate(time.Second)
	schedule := &models.Schedule{TaskID: task.ID, RunAt: now, RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, schedule))
	next := schedule.ComputeNextRun(now)
	admitted, err := repo.ClaimCalendarOccurrence(ctx, *schedule, now, next)
	require.NoError(t, err)
	require.True(t, admitted)
	require.NoError(t, repo.ReleaseCalendarOccurrence(ctx, *schedule, now, next))
	stored, err := repo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)
	require.Equal(t, schedule.NextRun, stored.NextRun)
	require.Nil(t, stored.LastRun)
	admitted, err = repo.ClaimCalendarOccurrence(ctx, *schedule, now, next)
	require.NoError(t, err)
	require.True(t, admitted)
	editedNext := now.Add(2 * time.Hour)
	changed, err := repo.UpdateNextRunIfCurrent(ctx, schedule.ID, task.ID, next, &editedNext)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, repo.ReleaseCalendarOccurrence(ctx, *schedule, now, next))
	stored, err = repo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)
	require.True(t, editedNext.Equal(*stored.NextRun))
}

func TestCalendarAdmissionSurvivesLostWorkerAndStartsExactlyOnce(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewScheduleRepo(db)
	tasks := NewTaskRepo(db, nil)
	task := createTestTask(t, tasks)
	require.NoError(t, tasks.UpdateCategory(ctx, task.ID, models.CategoryCompleted))
	require.NoError(t, tasks.UpdateStatus(ctx, task.ID, models.StatusCompleted))
	now := time.Now().UTC().Truncate(time.Second)
	schedule := &models.Schedule{TaskID: task.ID, RunAt: now, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true, ClearContextOnStart: true}
	require.NoError(t, repo.Create(ctx, schedule))
	idle, err := tasks.GetBoardTaskForProject(ctx, task.ProjectID, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, idle.Category)
	require.False(t, idle.WorkerCapacityQueued)
	admitted, err := repo.ClaimCalendarOccurrence(ctx, *schedule, now, nil)
	require.NoError(t, err)
	require.True(t, admitted)
	waiting, err := tasks.GetBoardTaskForProject(ctx, task.ProjectID, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, waiting.Category)
	require.True(t, waiting.WorkerCapacityQueued)
	// No worker submission occurred. Fresh repositories recover durable work even
	// though the one-time schedule has no next_run left to list.
	restarted := NewScheduleRepo(db)
	due, err := restarted.ListDue(ctx, now.Add(time.Minute))
	require.NoError(t, err)
	require.Empty(t, due)
	admissions, err := NewTaskRepo(db, nil).ListReservedActiveLaneAdmissions(ctx)
	require.NoError(t, err)
	require.Len(t, admissions, 1)
	admission := admissions[0]
	require.True(t, admission.Task.StartsNewContext)
	require.Equal(t, models.StatusPending, admission.Task.Status)
	require.Equal(t, models.CategoryScheduled, admission.Task.Category)
	executions, err := NewExecutionRepo(db).ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, executions, 1)
	require.Equal(t, models.ExecQueued, executions[0].Status)
	// Ordinary active/task claims must not steal the scheduled execution.
	claimed, err := tasks.ClaimTask(ctx, task.ID)
	require.NoError(t, err)
	require.False(t, claimed)
	_, claimed, err = tasks.ClaimTaskForDispatch(ctx, task.ID)
	require.NoError(t, err)
	require.False(t, claimed)
	claim, claimed, err := tasks.ClaimReservedTaskForDispatch(ctx, task.ID, admission.ExecutionID)
	require.NoError(t, err)
	require.True(t, claimed)
	require.True(t, claim.Task.StartsNewContext)
	require.True(t, claim.Task.ScheduledRun)
	_, claimed, err = tasks.ClaimReservedTaskForDispatch(ctx, task.ID, admission.ExecutionID)
	require.NoError(t, err)
	require.False(t, claimed)
	remaining, err := restarted.ListCalendarAdmissions(ctx)
	require.NoError(t, err)
	require.Empty(t, remaining)
	executions, err = NewExecutionRepo(db).ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, executions, 1)
	require.Equal(t, models.ExecRunning, executions[0].Status)
}

func TestCalendarAdmissionCancelledBeforeRecovery(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewScheduleRepo(db)
	tasks := NewTaskRepo(db, nil)
	task := createTestTask(t, tasks)
	now := time.Now().UTC().Truncate(time.Second)
	schedule := &models.Schedule{TaskID: task.ID, RunAt: now, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, schedule))
	ok, err := repo.ClaimCalendarOccurrence(ctx, *schedule, now, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, tasks.UpdateStatus(ctx, task.ID, models.StatusCancelled))
	admissions, err := repo.ListCalendarAdmissions(ctx)
	require.NoError(t, err)
	require.Empty(t, admissions)
	executions, err := NewExecutionRepo(db).ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, executions, 1)
	require.Equal(t, models.ExecCancelled, executions[0].Status)
}

func TestCalendarAdvanceRechecksRestoredOccurrence(t *testing.T) {
	for _, mode := range []string{"skip", "pause_all"} {
		t.Run(mode, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			repo := NewScheduleRepo(db)
			task := createTestTask(t, NewTaskRepo(db, nil))
			now := time.Now().UTC().Truncate(time.Second)
			schedule := &models.Schedule{TaskID: task.ID, RunAt: now, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
			require.NoError(t, repo.Create(ctx, schedule))
			action := models.ScheduleCalendarAction{Action: mode}
			if mode == "skip" {
				action.Skips = []models.ScheduleSkip{{ScheduleID: schedule.ID, StartAt: now.Unix(), EndAt: now.Add(time.Hour).Unix()}}
			}
			undo, err := repo.ApplyCalendarAction(ctx, "default", action, now)
			require.NoError(t, err)
			suppressed, _, err := repo.SuppressedOccurrence(ctx, schedule.ID, now)
			require.NoError(t, err)
			require.True(t, suppressed)
			// Restore after the old preflight. Resume just before the due instant so it
			// does not intentionally reconcile this occurrence as overdue.
			_, err = repo.ApplyCalendarAction(ctx, "default", undo, now.Add(-time.Nanosecond))
			require.NoError(t, err)
			suppressed, err = repo.AdvanceSuppressedOccurrence(ctx, *schedule, now)
			require.NoError(t, err)
			require.False(t, suppressed)
			stored, err := repo.GetByID(ctx, schedule.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.NextRun)
			require.True(t, stored.NextRun.Equal(now))
			require.Nil(t, stored.LastRun)
		})
	}
}

func TestScheduleCalendarAllProjectsAtomicUndo(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	tasks := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(t.Context())
	_, err := db.ExecContext(ctx, `INSERT INTO projects(id,name) VALUES ('second','Second')`)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)
	var ids []string
	for _, project := range []string{"default", "second"} {
		task := &models.Task{ProjectID: project, Title: project, Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
		require.NoError(t, tasks.Create(ctx, task))
		schedule := &models.Schedule{TaskID: task.ID, RunAt: now.Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
		require.NoError(t, repo.Create(ctx, schedule))
		ids = append(ids, schedule.ID)
	}
	_, err = repo.ApplyCalendarAction(ctx, models.AllProjectsID, models.ScheduleCalendarAction{Action: "pause", ScheduleIDs: append(append([]string{}, ids...), "missing")}, now)
	require.ErrorIs(t, err, persistence.ErrScheduleCalendarSelection)
	for _, id := range ids {
		schedule, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.True(t, schedule.Enabled)
	}
	undo, err := repo.ApplyCalendarAction(ctx, models.AllProjectsID, models.ScheduleCalendarAction{Action: "pause", ScheduleIDs: ids}, now)
	require.NoError(t, err)
	require.Len(t, undo.ProjectActions, 2)
	for _, id := range ids {
		schedule, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.False(t, schedule.Enabled)
	}
	_, err = repo.ApplyCalendarAction(ctx, models.AllProjectsID, undo, now)
	require.NoError(t, err)
	for _, id := range ids {
		schedule, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.True(t, schedule.Enabled)
	}
	undo, err = repo.ApplyCalendarAction(ctx, models.AllProjectsID, models.ScheduleCalendarAction{Action: "pause_all"}, now)
	require.NoError(t, err)
	state, err := repo.CalendarState(ctx, models.AllProjectsID)
	require.NoError(t, err)
	require.True(t, state.Paused)
	_, err = repo.ApplyCalendarAction(ctx, models.AllProjectsID, undo, now)
	require.NoError(t, err)
	state, err = repo.CalendarState(ctx, models.AllProjectsID)
	require.NoError(t, err)
	require.False(t, state.Paused)
}

func TestScheduleCalendarAllProjectsUndoOmitsUnchangedProjects(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	ctx := persistence.WithServerMaintenance(t.Context())
	_, err := db.ExecContext(ctx, `INSERT INTO projects(id,name) VALUES ('second','Second')`)
	require.NoError(t, err)
	now := time.Now().UTC()
	_, err = repo.ApplyCalendarAction(ctx, "default", models.ScheduleCalendarAction{Action: "pause_all"}, now)
	require.NoError(t, err)
	undo, err := repo.ApplyCalendarAction(ctx, models.AllProjectsID, models.ScheduleCalendarAction{Action: "pause_all"}, now)
	require.NoError(t, err)
	require.NotContains(t, undo.ProjectActions, "default")
	require.Contains(t, undo.ProjectActions, "second")
	_, err = repo.ApplyCalendarAction(ctx, models.AllProjectsID, undo, now)
	require.NoError(t, err)
	state, err := repo.CalendarState(ctx, "default")
	require.NoError(t, err)
	require.True(t, state.Paused)
	state, err = repo.CalendarState(ctx, "second")
	require.NoError(t, err)
	require.False(t, state.Paused)
}

func TestScheduleCalendarMixedProjectPausesAndRestore(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	tasks := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(t.Context())
	_, err := db.ExecContext(ctx, `INSERT INTO projects(id,name) VALUES ('second','Second')`)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)
	var ids []string
	for _, project := range []string{"default", "second"} {
		task := &models.Task{ProjectID: project, Title: project, Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
		require.NoError(t, tasks.Create(ctx, task))
		schedule := &models.Schedule{TaskID: task.ID, RunAt: now.Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
		require.NoError(t, repo.Create(ctx, schedule))
		ids = append(ids, schedule.ID)
	}
	_, err = repo.ApplyCalendarAction(ctx, "default", models.ScheduleCalendarAction{Action: "pause_all"}, now)
	require.NoError(t, err)
	state, err := repo.CalendarState(ctx, models.AllProjectsID)
	require.NoError(t, err)
	require.False(t, state.Paused)
	require.Equal(t, map[string]int64{ids[0]: now.Unix()}, state.ProjectPauses)
	require.Empty(t, state.Skips)
	run := models.ScheduleSkip{ScheduleID: ids[0], StartAt: now.Add(time.Hour).Unix(), EndAt: now.Add(time.Hour).Unix() + 1}
	for _, project := range []string{"default", models.AllProjectsID} {
		_, err = repo.ApplyCalendarAction(ctx, project, models.ScheduleCalendarAction{Action: "restore", Skips: []models.ScheduleSkip{run}}, now)
		require.ErrorIs(t, err, persistence.ErrScheduleCalendarSelection)
	}
	run.ScheduleID = ids[1]
	_, err = repo.ApplyCalendarAction(ctx, models.AllProjectsID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{run}}, now)
	require.NoError(t, err)
	state, err = repo.CalendarState(ctx, models.AllProjectsID)
	require.NoError(t, err)
	require.Equal(t, []models.ScheduleSkip{run}, state.Skips)
	// Restoring a date can change just one project without failing on the other.
	run.ScheduleID = ""
	inverse, err := repo.ApplyCalendarAction(ctx, models.AllProjectsID, models.ScheduleCalendarAction{Action: "restore", Skips: []models.ScheduleSkip{run}}, now)
	require.NoError(t, err)
	require.Len(t, inverse.ProjectActions, 1)
	require.Contains(t, inverse.ProjectActions, "second")
	state, err = repo.CalendarState(ctx, models.AllProjectsID)
	require.NoError(t, err)
	require.Empty(t, state.Skips)
	require.Len(t, state.ProjectPauses, 1)
	suppressed, _, err := repo.SuppressedOccurrence(ctx, ids[1], now.Add(time.Hour))
	require.NoError(t, err)
	require.False(t, suppressed)
	for _, action := range []string{"pause_all", "resume_all"} {
		_, err = repo.ApplyCalendarAction(ctx, models.AllProjectsID, models.ScheduleCalendarAction{Action: action}, now)
		require.NoError(t, err)
		state, err = repo.CalendarState(ctx, models.AllProjectsID)
		require.NoError(t, err)
		require.Equal(t, action == "pause_all", state.Paused)
		if state.Paused {
			require.Len(t, state.ProjectPauses, 2)
		} else {
			require.Empty(t, state.ProjectPauses)
		}
	}
}

func TestScheduleCalendarClaimPersistsMonthlySpringForwardNextRun(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	tasks := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	restore := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = restore })

	task := createTestTask(t, tasks)
	anchor := time.Date(2024, time.January, 10, 2, 30, 0, 0, loc)
	feb := time.Date(2024, time.February, 10, 2, 30, 0, 0, loc)
	s := &models.Schedule{TaskID: task.ID, RunAt: anchor.UTC(), NextRun: &feb, RepeatType: models.RepeatMonthly, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, s))

	stored, err := repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	due := *stored.NextRun
	next := stored.ComputeNextRun(due)
	require.NotNil(t, next)

	claimed, err := repo.ClaimCalendarOccurrence(ctx, *stored, due, next)
	require.NoError(t, err)
	require.True(t, claimed)

	persisted, err := repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	require.NotNil(t, persisted.NextRun)
	want := time.Date(2024, time.March, 10, 3, 30, 0, 0, loc) // 03:30 EDT, not 01:30 EST
	require.True(t, persisted.NextRun.Equal(want), "next_run = %v, want %v", persisted.NextRun.In(loc), want)
}

func TestScheduleCalendarAggregateEmptyIntervalCoverage(t *testing.T) {
	for _, duration := range []time.Duration{24 * time.Hour, time.Hour} {
		t.Run(duration.String(), func(t *testing.T) {
			db := testutil.NewTestDB(t)
			repo := NewScheduleRepo(db)
			tasks := NewTaskRepo(db, nil)
			ctx := t.Context()
			_, err := db.Exec(`INSERT INTO projects(id,name) VALUES ('second','Second'),('readonly','Read only');
INSERT INTO users(id,username) VALUES('calendar-editor','calendar-editor');
INSERT INTO org_memberships VALUES('default','calendar-editor','member');
INSERT INTO project_members VALUES('default','calendar-editor','editor'),('second','calendar-editor','editor'),('readonly','calendar-editor','viewer')`)
			require.NoError(t, err)
			actor := models.WithPrincipal(ctx, models.Principal{UserID: "calendar-editor"})
			friday := time.Date(2030, 1, 11, 0, 0, 0, 0, time.UTC)
			now := friday.AddDate(0, 0, -7)
			create := func(project string, at time.Time, repeat models.RepeatType) string {
				task := &models.Task{ProjectID: project, Title: project + at.String(), Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
				require.NoError(t, tasks.Create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task))
				schedule := &models.Schedule{TaskID: task.ID, RunAt: at, RepeatType: repeat, RepeatInterval: 1, Enabled: true}
				require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), schedule))
				return schedule.ID
			}
			create("default", friday.AddDate(0, 0, -4), models.RepeatWeekly)
			interval := models.ScheduleSkip{StartAt: friday.Unix(), EndAt: friday.Add(duration).Unix()}
			_, err = repo.ApplyCalendarAction(actor, models.AllProjectsID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{interval}}, now)
			require.NoError(t, err)
			repo = NewScheduleRepo(db)
			state, err := repo.CalendarState(actor, models.AllProjectsID)
			require.NoError(t, err)
			require.Equal(t, map[string][]models.ScheduleSkip{"default": {interval}, "second": {interval}}, state.ProjectSkips)
			readonly, err := repo.CalendarState(ctx, "readonly")
			require.NoError(t, err)
			require.Empty(t, readonly.Skips)
			at := friday.Add(30 * time.Minute)
			ids := []string{create("default", at, models.RepeatOnce), create("second", at, models.RepeatOnce)}
			for _, id := range ids {
				suppressed, _, err := repo.SuppressedOccurrence(ctx, id, at)
				require.NoError(t, err)
				require.True(t, suppressed)
			}
			exception := models.ScheduleSkip{ScheduleID: ids[0], StartAt: at.Unix(), EndAt: at.Unix() + 1}
			_, err = repo.ApplyCalendarAction(actor, models.AllProjectsID, models.ScheduleCalendarAction{Action: "restore", Skips: []models.ScheduleSkip{exception}}, now)
			require.NoError(t, err)
			state, err = repo.CalendarState(actor, models.AllProjectsID)
			require.NoError(t, err)
			exception.Restored = true
			mappedBlackout := interval
			mappedBlackout.ScheduleID = ids[0]
			mappedBlackout.ProjectWide = true
			require.Contains(t, state.Skips, mappedBlackout)
			require.Contains(t, state.Skips, exception)
			require.Equal(t, []models.ScheduleSkip{interval}, state.ProjectSkips["default"])
			_, err = repo.ApplyCalendarAction(actor, models.AllProjectsID, models.ScheduleCalendarAction{Action: "restore", Skips: []models.ScheduleSkip{interval}}, now)
			require.NoError(t, err)
			state, err = repo.CalendarState(actor, models.AllProjectsID)
			require.NoError(t, err)
			require.Equal(t, map[string][]models.ScheduleSkip{"default": {}, "second": {}}, state.ProjectSkips)
			require.Empty(t, state.Skips)
			for _, id := range ids {
				suppressed, _, err := repo.SuppressedOccurrence(ctx, id, at)
				require.NoError(t, err)
				require.False(t, suppressed)
			}
			_, err = repo.ApplyCalendarAction(actor, "default", models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{interval}}, now)
			require.NoError(t, err)
			state, err = repo.CalendarState(actor, models.AllProjectsID)
			require.NoError(t, err)
			require.Equal(t, map[string][]models.ScheduleSkip{"default": {interval}, "second": {}}, state.ProjectSkips)
			for _, skip := range state.Skips {
				require.NotEqual(t, ids[1], skip.ScheduleID)
			}
		})
	}
}

func TestScheduleAdvanceUsesMoveAfterDueRead(t *testing.T) {
	for _, path := range []string{"dispatch", "skip", "automation", "running"} {
		t.Run(path, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			repo := NewScheduleRepo(db)
			tasks := NewTaskRepo(db, nil)
			due := time.Date(2036, 1, 7, 6, 0, 0, 0, time.UTC)
			noon := due.Add(6 * time.Hour)
			moved := noon.Add(2 * time.Hour)
			var schedule models.Schedule
			var project string
			if path == "automation" {
				fixture := seedAutomationLiveCountsDefinition(t, db, map[string]string{"trigger": "trigger"})
				project = fixture.ProjectID
				task := createRuntimeScheduledTask(t, ctx, tasks, project, "Drag during claim")
				schedule = createRuntimeAutomationSchedule(t, ctx, db, fixture, task.ID, fixture.Nodes["trigger"], due)
				schedule.RepeatType, schedule.RepeatInterval = models.RepeatHours, 6
				require.NoError(t, repo.Update(ctx, &schedule))
			} else {
				task := createTestTask(t, tasks)
				project = task.ProjectID
				schedule = models.Schedule{TaskID: task.ID, RunAt: due, RepeatType: models.RepeatHours, RepeatInterval: 6, Enabled: true}
				require.NoError(t, repo.Create(ctx, &schedule))
			}
			if path == "skip" {
				_, err := repo.ApplyCalendarAction(ctx, project, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{{ScheduleID: schedule.ID, StartAt: due.Unix(), EndAt: due.Add(time.Hour).Unix()}}}, due)
				require.NoError(t, err)
			}
			// Commit a drag between the scheduler's due read and its write.
			stale := schedule.ComputeNextRun(due)
			require.Equal(t, noon, *stale)
			require.NoError(t, repo.UpdateBatchForProject(ctx, project, []string{schedule.ID}, func(row *models.Schedule) error {
				return row.MoveOccurrences([]int64{noon.Unix()}, func(time.Time) time.Time { return moved }, due)
			}))
			switch path {
			case "running":
				next, err := repo.AdvanceRecurringIfCurrent(ctx, schedule, due)
				require.NoError(t, err)
				require.Equal(t, moved, *next)
			case "dispatch":
				ok, err := repo.ClaimCalendarOccurrence(ctx, schedule, due, stale)
				require.NoError(t, err)
				require.True(t, ok)
			case "skip":
				ok, err := repo.AdvanceSuppressedOccurrence(ctx, schedule, due)
				require.NoError(t, err)
				require.True(t, ok)
			case "automation":
				_, _, err := NewAutomationRepo(db).ClaimScheduledOccurrence(ctx, schedule, due, stale)
				require.NoError(t, err)
			}
			saved, err := repo.GetByID(ctx, schedule.ID)
			require.NoError(t, err)
			require.Equal(t, moved, *saved.NextRun)
			require.Equal(t, noon.Add(6*time.Hour), *saved.ComputeNextRun(moved))
		})
	}
}

func TestScheduleTimezonePreservesIndividualSkip(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	task := createTestTask(t, NewTaskRepo(db, nil))
	nine := time.Date(2040, 1, 2, 14, 0, 0, 0, time.UTC)
	now := nine.Add(-24 * time.Hour)
	s := models.Schedule{TaskID: task.ID, Timezone: "America/New_York", RunAt: nine, NextRun: &nine, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, &s))
	skip := models.ScheduleSkip{ScheduleID: s.ID, StartAt: nine.Unix(), EndAt: nine.Unix() + 1}
	blackout := models.ScheduleSkip{StartAt: now.Unix(), EndAt: now.Add(time.Hour).Unix()}
	for _, window := range []models.ScheduleSkip{skip, blackout} {
		_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{window}}, now)
		require.NoError(t, err)
	}
	updated := s.WithRecurringTimezone("America/Los_Angeles", now)
	require.NoError(t, repo.UpdateForTask(ctx, &updated, task.ID))
	saved, err := repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	pacific := nine.Add(3 * time.Hour)
	require.Equal(t, &pacific, saved.NextRun)
	for at, want := range map[time.Time]bool{nine: false, pacific: true, now: true, now.Add(3 * time.Hour): false} {
		suppressed, _, err := repo.SuppressedOccurrence(ctx, s.ID, at)
		require.NoError(t, err)
		require.Equal(t, want, suppressed, at.String())
	}
	skipped, err := repo.AdvanceSuppressedOccurrence(ctx, *saved, pacific)
	require.NoError(t, err)
	require.True(t, skipped)
	saved, err = repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	require.Equal(t, pacific.AddDate(0, 0, 1), *saved.NextRun)
}

func TestScheduleTimezoneKeepsAdjacentSkippedHours(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	task := createTestTask(t, NewTaskRepo(db, nil))
	start := time.Date(2040, 1, 2, 14, 0, 0, 0, time.UTC)
	s := models.Schedule{TaskID: task.ID, Timezone: "America/New_York", RunAt: start, NextRun: &start, RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, &s))
	now := start.Add(-time.Hour)
	for _, at := range []time.Time{start, start.Add(time.Hour)} {
		skip := models.ScheduleSkip{ScheduleID: s.ID, StartAt: at.Unix(), EndAt: at.Add(time.Hour).Unix()}
		_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{skip}}, now)
		require.NoError(t, err)
	}
	updated := s.WithRecurringTimezone("America/Chicago", now)
	require.NoError(t, repo.Update(ctx, &updated))
	for i, want := range []bool{false, true, true, false} {
		at := start.Add(time.Duration(i) * time.Hour)
		suppressed, _, err := repo.SuppressedOccurrence(ctx, s.ID, at)
		require.NoError(t, err)
		require.Equal(t, want, suppressed, at.String())
	}
}

func TestScheduleCadenceDoesNotReplayRunCompletedEarly(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	task := createTestTask(t, NewTaskRepo(db, nil))
	monday := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	friday := monday.AddDate(0, 0, 4)
	early := monday.Add(2 * time.Hour)
	s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: monday, NextRun: &monday, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, &s))
	require.NoError(t, repo.UpdateBatchForProject(ctx, task.ProjectID, []string{s.ID}, func(row *models.Schedule) error {
		return row.MoveOccurrences([]int64{friday.Unix()}, func(time.Time) time.Time { return early }, monday.Add(-time.Hour))
	}))
	for _, at := range []time.Time{monday, early} {
		current, err := repo.GetByID(ctx, s.ID)
		require.NoError(t, err)
		require.Equal(t, &at, current.NextRun)
		require.NoError(t, repo.MarkRan(ctx, s.ID, at, current.ComputeNextRun(at)))
	}
	current, err := repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	updated := current.WithCadence(models.RepeatDaily, 3, early.Add(time.Hour))
	require.NoError(t, repo.UpdateForTask(ctx, &updated, task.ID))
	saved, err := repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	tuesday := monday.AddDate(0, 0, 1)
	require.Equal(t, &tuesday, saved.NextRun)
	// Friday already ran on Monday. Resume the three-day pattern after Friday.
	following := friday.AddDate(0, 0, 3)
	require.Equal(t, &following, saved.ComputeNextRun(tuesday))
	require.Equal(t, early.Unix(), saved.OccurrenceMoves[friday.Unix()])
}

func TestScheduleDragPreservesIndividualSkip(t *testing.T) {
	for _, repeat := range []models.RepeatType{models.RepeatOnce, models.RepeatDaily, models.RepeatHours} {
		t.Run(string(repeat), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			db := testutil.NewTestDB(t)
			repo := NewScheduleRepo(db)
			task := createTestTask(t, NewTaskRepo(db, nil))
			nine := time.Date(2040, 1, 2, 9, 15, 0, 0, time.UTC)
			now := nine.Add(-time.Hour)
			eleven := nine.Add(2 * time.Hour)
			s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, NextRun: &nine, RepeatType: repeat, RepeatInterval: 1, Enabled: true}
			if repeat == models.RepeatHours {
				s.RepeatInterval = 6
			}
			require.NoError(t, repo.Create(ctx, &s))
			action := func(name string, at time.Time) {
				t.Helper()
				skip := models.ScheduleSkip{ScheduleID: s.ID, StartAt: at.Unix(), EndAt: at.Unix() + 1}
				if repeat.IsSubDaily() {
					skip.StartAt = at.Truncate(time.Hour).Unix()
					skip.EndAt = skip.StartAt + 3600
				}
				_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: name, Skips: []models.ScheduleSkip{skip}}, now)
				require.NoError(t, err)
			}
			check := func(at time.Time, want bool) {
				t.Helper()
				got, _, err := repo.SuppressedOccurrence(ctx, s.ID, at)
				require.NoError(t, err)
				require.Equal(t, want, got, at.String())
			}
			drag := func(from, to time.Time) {
				t.Helper()
				require.NoError(t, repo.UpdateBatchForProject(ctx, task.ProjectID, []string{s.ID}, func(row *models.Schedule) error {
					if repeat == models.RepeatOnce {
						row.RunAt = to
						row.NextRun = &to
						return nil
					}
					return row.MoveOccurrences([]int64{from.Unix()}, func(time.Time) time.Time { return to }, now)
				}))
			}
			action("skip", nine)
			drag(nine, eleven)
			check(eleven, true)
			check(nine, false)
			drag(eleven, nine)
			check(nine, true)
			check(eleven, false)
			action("restore", nine)
			check(nine, false)
		})
	}
}

func TestScheduleGroupDragMovesOnlyIndividualSkip(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	task := createTestTask(t, NewTaskRepo(db, nil))
	first := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	now := first.Add(-time.Hour)
	second, third := first.AddDate(0, 0, 1), first.AddDate(0, 0, 2)
	s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: first, NextRun: &first, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, &s))
	// Move the skipped run into the next run's slot. The project blackout
	// covering that next run must not follow it to the third day.
	_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{
		{ScheduleID: s.ID, StartAt: first.Unix(), EndAt: first.Unix() + 1},
		{StartAt: second.Unix(), EndAt: second.Unix() + 3600},
	}}, now)
	require.NoError(t, err)
	move := func(row *models.Schedule) error {
		return row.MoveOccurrences([]int64{first.Unix(), second.Unix()}, func(at time.Time) time.Time {
			if at.Equal(first) {
				return second
			}
			return third.Add(time.Hour)
		}, now)
	}
	require.Error(t, repo.UpdateBatchForProject(ctx, task.ProjectID, []string{s.ID, "missing"}, move))
	skipped, _, err := repo.SuppressedOccurrence(ctx, s.ID, first)
	require.NoError(t, err)
	require.True(t, skipped)
	require.NoError(t, repo.UpdateBatchForProject(ctx, task.ProjectID, []string{s.ID}, move))
	state, err := repo.CalendarState(ctx, task.ProjectID)
	require.NoError(t, err)
	require.ElementsMatch(t, []models.ScheduleSkip{
		{ScheduleID: s.ID, StartAt: second.Unix(), EndAt: second.Unix() + 1},
		{StartAt: second.Unix(), EndAt: second.Unix() + 3600},
	}, state.Skips)
}

func TestScheduleDragIntoSkippedHourAndUndo(t *testing.T) {
	for _, minutes := range []int{90, 20} {
		interval := time.Duration(minutes) * time.Minute
		t.Run(interval.String(), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			db := testutil.NewTestDB(t)
			repo := NewScheduleRepo(db)
			task := createTestTask(t, NewTaskRepo(db, nil))
			nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
			now := nine.Add(-time.Hour)
			end := nine.Add(time.Hour)
			from := nine.Add(90 * time.Minute)
			if minutes == 20 {
				from = end
			}
			to := nine.Add(30 * time.Minute)
			s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, NextRun: &nine, RepeatType: models.RepeatMinutes, RepeatInterval: minutes, Enabled: true}
			require.NoError(t, repo.Create(ctx, &s))
			skip := models.ScheduleSkip{ScheduleID: s.ID, StartAt: nine.Unix(), EndAt: end.Unix()}
			_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{skip}}, now)
			require.NoError(t, err)
			drag := func(source, target time.Time) {
				t.Helper()
				require.NoError(t, repo.UpdateBatchForProject(ctx, task.ProjectID, []string{s.ID}, func(row *models.Schedule) error {
					return row.MoveOccurrences([]int64{source.Unix()}, func(time.Time) time.Time { return target }, now)
				}))
				skipped, _, err := repo.SuppressedOccurrence(ctx, s.ID, target)
				require.NoError(t, err)
				require.False(t, skipped, target.String())
				for at := nine; at.Before(end); at = at.Add(interval) {
					skipped, _, err = repo.SuppressedOccurrence(ctx, s.ID, at)
					require.NoError(t, err)
					require.True(t, skipped, at.String())
				}
			}
			drag(from, to)
			drag(to, from)
		})
	}
}

func TestScheduleAllProjectsDragKeepsSkipsInOwningProjects(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	tasks := NewTaskRepo(db, nil)
	_, err := db.ExecContext(ctx, `INSERT INTO projects(id,name) VALUES ('second','Second')`)
	require.NoError(t, err)
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	eleven := nine.Add(2 * time.Hour)
	now := nine.Add(-time.Hour)
	var ids []string
	var skips []models.ScheduleSkip
	for _, project := range []string{"default", "second"} {
		task := createRuntimeScheduledTask(t, ctx, tasks, project, project)
		s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
		require.NoError(t, repo.Create(ctx, &s))
		ids = append(ids, s.ID)
		skips = append(skips, models.ScheduleSkip{ScheduleID: s.ID, StartAt: nine.Unix(), EndAt: nine.Unix() + 1})
	}
	_, err = repo.ApplyCalendarAction(ctx, models.AllProjectsID, models.ScheduleCalendarAction{Action: "skip", Skips: skips}, now)
	require.NoError(t, err)
	drag := func(selected []string, from, to time.Time) {
		t.Helper()
		require.NoError(t, repo.UpdateBatchForProject(ctx, models.AllProjectsID, selected, func(s *models.Schedule) error {
			return s.MoveOccurrences([]int64{from.Unix()}, func(time.Time) time.Time { return to }, now)
		}))
		for _, id := range selected {
			skipped, _, err := repo.SuppressedOccurrence(ctx, id, to)
			require.NoError(t, err)
			require.True(t, skipped)
			skipped, _, err = repo.SuppressedOccurrence(ctx, id, from)
			require.NoError(t, err)
			require.False(t, skipped)
		}
	}
	for _, selected := range [][]string{ids[:1], ids} {
		drag(selected, nine, eleven)
		drag(selected, eleven, nine)
	}
}

func TestScheduleSkippedDragIntoRestoredHour(t *testing.T) {
	for _, minutes := range []int{90, 20} {
		interval := time.Duration(minutes) * time.Minute
		t.Run(interval.String(), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			db := testutil.NewTestDB(t)
			repo := NewScheduleRepo(db)
			task := createTestTask(t, NewTaskRepo(db, nil))
			nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
			now := nine.Add(-time.Hour)
			s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatMinutes, RepeatInterval: minutes, Enabled: true}
			require.NoError(t, repo.Create(ctx, &s))
			action := func(name, id string, at time.Time) {
				t.Helper()
				skip := models.ScheduleSkip{ScheduleID: id, StartAt: at.Unix(), EndAt: at.Add(time.Hour).Unix()}
				_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: name, Skips: []models.ScheduleSkip{skip}}, now)
				require.NoError(t, err)
			}
			action("skip", "", nine)
			action("restore", s.ID, nine)
			action("skip", s.ID, nine.Add(time.Hour))
			if minutes == 90 {
				skipped, _, err := repo.SuppressedOccurrence(ctx, s.ID, nine.Add(30*time.Minute))
				require.NoError(t, err)
				require.True(t, skipped, "only the selected run should be restored")
			}
			drag := func(from, to time.Time) {
				t.Helper()
				require.NoError(t, repo.UpdateBatchForProject(ctx, task.ProjectID, []string{s.ID}, func(row *models.Schedule) error {
					return row.MoveOccurrences([]int64{from.Unix()}, func(time.Time) time.Time { return to }, now)
				}))
				for at := nine; at.Before(nine.Add(time.Hour)); at = at.Add(interval) {
					skipped, _, err := repo.SuppressedOccurrence(ctx, s.ID, at)
					require.NoError(t, err)
					require.False(t, skipped, "the restored run must stay active")
				}
				skipped, _, err := repo.SuppressedOccurrence(ctx, s.ID, to)
				require.NoError(t, err)
				require.True(t, skipped, "the moved run must stay skipped")
			}
			source := nine.Add(90 * time.Minute)
			if minutes == 20 {
				source = nine.Add(time.Hour)
			}
			nineThirty := nine.Add(30 * time.Minute)
			drag(source, nineThirty)
			drag(nineThirty, source)
			if minutes == 20 {
				// Undo must leave the whole restored hour open, including the vacated slot.
				state, err := repo.CalendarState(ctx, task.ProjectID)
				require.NoError(t, err)
				require.Contains(t, state.Skips, models.ScheduleSkip{ScheduleID: s.ID, StartAt: nine.Unix(), EndAt: nine.Add(time.Hour).Unix(), Restored: true})
			}
		})
	}
}

func TestScheduleTimezoneSkipOverridesOnlyConflictingRestore(t *testing.T) {
	for _, minutes := range []int{60, 20} {
		interval := time.Duration(minutes) * time.Minute
		t.Run(interval.String(), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			db := testutil.NewTestDB(t)
			repo := NewScheduleRepo(db)
			task := createTestTask(t, NewTaskRepo(db, nil))
			nine := time.Date(2040, 1, 2, 14, 0, 0, 0, time.UTC)
			now := nine.Add(-time.Hour)
			s := models.Schedule{TaskID: task.ID, Timezone: "America/New_York", RunAt: nine, RepeatType: models.RepeatMinutes, RepeatInterval: minutes, Enabled: true}
			require.NoError(t, repo.Create(ctx, &s))
			ten := nine.Add(time.Hour)
			blackout := models.ScheduleSkip{StartAt: ten.Unix(), EndAt: ten.Add(2 * time.Hour).Unix()}
			action := func(name string, skip models.ScheduleSkip) {
				t.Helper()
				_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: name, Skips: []models.ScheduleSkip{skip}}, now)
				require.NoError(t, err)
			}
			action("skip", blackout)
			for _, at := range []time.Time{ten, ten.Add(time.Hour)} {
				action("restore", models.ScheduleSkip{ScheduleID: s.ID, StartAt: at.Unix(), EndAt: at.Add(time.Hour).Unix()})
			}
			// An individual skip inside the first hour lands inside a restored card.
			source, end := nine, ten
			if minutes == 20 {
				source = nine.Add(interval)
				end = source.Add(time.Second)
			}
			target := source.Add(time.Hour)
			action("skip", models.ScheduleSkip{ScheduleID: s.ID, StartAt: source.Unix(), EndAt: end.Unix()})
			check := func(at time.Time, want bool) {
				t.Helper()
				skipped, _, err := repo.SuppressedOccurrence(ctx, s.ID, at)
				require.NoError(t, err)
				require.Equal(t, want, skipped, at.String())
			}
			check(source, true)
			check(target, false)
			updated := s.WithRecurringTimezone("America/Chicago", now)
			require.NoError(t, repo.UpdateForTask(ctx, &updated, task.ID))
			check(source, false)
			for at := ten; at.Before(ten.Add(2 * time.Hour)); at = at.Add(interval) {
				check(at, at.Equal(target))
			}
			state, err := repo.CalendarState(ctx, task.ProjectID)
			require.NoError(t, err)
			require.Contains(t, state.Skips, blackout)
		})
	}
}

func TestScheduleGroupedDragUndoKeepsRestoredRun(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	task := createTestTask(t, NewTaskRepo(db, nil))
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	now := nine.Add(-2 * time.Hour)
	s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatMinutes, RepeatInterval: 60, Enabled: true}
	require.NoError(t, repo.Create(ctx, &s))
	ten := nine.Add(time.Hour)
	blackout := models.ScheduleSkip{StartAt: nine.Unix(), EndAt: ten.Add(time.Hour).Unix()}
	action := func(name string, window models.ScheduleSkip) {
		t.Helper()
		_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: name, Skips: []models.ScheduleSkip{window}}, now)
		require.NoError(t, err)
	}
	action("skip", blackout)
	action("restore", models.ScheduleSkip{ScheduleID: s.ID, StartAt: nine.Unix(), EndAt: ten.Unix()})
	action("skip", models.ScheduleSkip{ScheduleID: s.ID, StartAt: ten.Unix(), EndAt: ten.Add(time.Hour).Unix()})
	check := func(first time.Time) {
		t.Helper()
		activeSkipped, _, err := repo.SuppressedOccurrence(ctx, s.ID, first)
		require.NoError(t, err)
		require.False(t, activeSkipped, first.String())
		skipped, _, err := repo.SuppressedOccurrence(ctx, s.ID, first.Add(time.Hour))
		require.NoError(t, err)
		require.True(t, skipped)
		state, err := repo.CalendarState(ctx, task.ProjectID)
		require.NoError(t, err)
		require.Contains(t, state.Skips, blackout)
	}
	drag := func(first time.Time, delta time.Duration) {
		t.Helper()
		require.NoError(t, repo.UpdateBatchForProject(ctx, task.ProjectID, []string{s.ID}, func(row *models.Schedule) error {
			return row.MoveOccurrences([]int64{first.Unix(), first.Add(time.Hour).Unix()}, func(at time.Time) time.Time { return at.Add(delta) }, now)
		}))
		check(first.Add(delta))
	}
	check(nine)
	// The skipped 10 AM run takes the restored 9 AM slot until Undo.
	drag(nine, -time.Hour)
	drag(nine.Add(-time.Hour), time.Hour)
}

func TestScheduleCadenceSkipsOnlyOriginalRuns(t *testing.T) {
	for _, tc := range []struct {
		repeat            models.RepeatType
		interval, minutes int
	}{
		{models.RepeatHours, 1, 30}, {models.RepeatMinutes, 30, 15},
	} {
		t.Run(string(tc.repeat), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			db := testutil.NewTestDB(t)
			repo := NewScheduleRepo(db)
			task := createTestTask(t, NewTaskRepo(db, nil))
			nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
			now := nine.Add(-time.Hour)
			s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, NextRun: &nine, RepeatType: tc.repeat, RepeatInterval: tc.interval, Enabled: true}
			require.NoError(t, repo.Create(ctx, &s))
			hour := models.ScheduleSkip{ScheduleID: s.ID, StartAt: nine.Unix(), EndAt: nine.Add(time.Hour).Unix()}
			_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{hour}}, now)
			require.NoError(t, err)
			updated := s.WithCadence(models.RepeatMinutes, tc.minutes, now)
			require.NoError(t, repo.UpdateForTask(ctx, &updated, task.ID))
			step := time.Duration(tc.minutes) * time.Minute
			for i := 0; i*tc.minutes <= 60; i++ {
				at := nine.Add(time.Duration(i) * step)
				skipped, until, err := repo.SuppressedOccurrence(ctx, s.ID, at)
				require.NoError(t, err)
				require.Equal(t, i%2 == 0 && i*tc.minutes < 60, skipped, at.String())
				if skipped {
					require.False(t, until.After(at.Add(step)), "dispatch must stop before the next active run")
				}
			}
			saved, err := repo.GetByID(ctx, s.ID)
			require.NoError(t, err)
			advanced, err := repo.AdvanceSuppressedOccurrence(ctx, *saved, nine)
			require.NoError(t, err)
			require.True(t, advanced)
			saved, err = repo.GetByID(ctx, s.ID)
			require.NoError(t, err)
			require.Equal(t, nine.Add(step), *saved.NextRun)
		})
	}
}

func TestScheduleOriginalSkippedRunsIncludesMovedSlots(t *testing.T) {
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	slot := func(minutes int) int64 { return nine.Add(time.Duration(minutes) * time.Minute).Unix() }
	s := models.Schedule{ID: "s", RunAt: nine, RepeatType: models.RepeatMinutes, RepeatInterval: 30, OccurrenceMoves: map[int64]int64{slot(30): slot(45)}}
	windows := []models.ScheduleSkip{{ScheduleID: s.ID, StartAt: slot(0), EndAt: slot(60)}}
	require.Equal(t, []models.ScheduleSkip{
		{ScheduleID: s.ID, StartAt: slot(0), EndAt: slot(0) + 1},
		{ScheduleID: s.ID, StartAt: slot(45), EndAt: slot(45) + 1},
	}, originalSkippedRuns(s, windows))
	s.RepeatType, s.RepeatInterval, s.OccurrenceMoves = models.RepeatSeconds, 1, nil
	require.Equal(t, windows, originalSkippedRuns(s, windows))

	// A moved slot between two regular seconds can shift independently.
	s.RepeatInterval = 2
	s.OccurrenceMoves = map[int64]int64{slot(60): slot(0) + 1}
	windows[0].EndAt = slot(0) + 3
	runs := originalSkippedRuns(s, windows)
	require.Len(t, runs, 3)
	for i, run := range runs {
		require.Equal(t, slot(0)+int64(i), run.StartAt)
		require.Equal(t, run.StartAt+1, run.EndAt)
	}
}

func TestScheduleCadenceKeepsGroupedRestore(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	task := createTestTask(t, NewTaskRepo(db, nil))
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	now := nine.Add(-time.Hour)
	s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, NextRun: &nine, RepeatType: models.RepeatMinutes, RepeatInterval: 30, Enabled: true}
	require.NoError(t, repo.Create(ctx, &s))
	hour := models.ScheduleSkip{StartAt: nine.Unix(), EndAt: nine.Add(time.Hour).Unix()}
	_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{hour}}, now)
	require.NoError(t, err)
	hour.ScheduleID = s.ID
	_, err = repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "restore", Skips: []models.ScheduleSkip{hour}}, now)
	require.NoError(t, err)
	updated := s.WithCadence(models.RepeatMinutes, 15, now)
	require.NoError(t, repo.UpdateForTask(ctx, &updated, task.ID))
	for i := 0; i <= 60; i += 15 {
		at := nine.Add(time.Duration(i) * time.Minute)
		suppressed, _, err := repo.SuppressedOccurrence(ctx, s.ID, at)
		require.NoError(t, err)
		require.False(t, suppressed, at.String())
	}
	// Changing just the start time keeps the whole hour open for this schedule only.
	other := models.Schedule{TaskID: task.ID, RunAt: nine, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, &other))
	updated.RunAt = nine.Add(5 * time.Minute)
	updated.NextRun = &updated.RunAt
	require.NoError(t, repo.UpdateForTask(ctx, &updated, task.ID))
	blocked, _, err := repo.SuppressedOccurrence(ctx, s.ID, updated.RunAt)
	require.NoError(t, err)
	require.False(t, blocked)
	blocked, _, err = repo.SuppressedOccurrence(ctx, other.ID, nine)
	require.NoError(t, err)
	require.True(t, blocked)
}

func TestScheduleTimezoneKeepsGroupedRestore(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	task := createTestTask(t, NewTaskRepo(db, nil))
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	now := nine.Add(-10 * time.Hour)
	s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, NextRun: &nine, RepeatType: models.RepeatMinutes, RepeatInterval: 40, Enabled: true}
	require.NoError(t, repo.Create(ctx, &s))
	blackout := models.ScheduleSkip{StartAt: nine.Unix(), EndAt: nine.Add(time.Hour).Unix()}
	_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{blackout}}, now)
	require.NoError(t, err)
	card := blackout
	card.ScheduleID = s.ID
	_, err = repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "restore", Skips: []models.ScheduleSkip{card}}, now)
	require.NoError(t, err)
	// The restored card contained 09:00 and 09:40 UTC. The new grid hits 09:30 UTC instead.
	updated := s.WithRecurringTimezone("Asia/Kolkata", now)
	require.NoError(t, repo.UpdateForTask(ctx, &updated, task.ID))
	saved, err := repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	next := saved.ComputeNextRun(nine)
	require.NotNil(t, next)
	require.Equal(t, nine.Add(30*time.Minute), *next)
	blocked, _, err := repo.SuppressedOccurrence(ctx, s.ID, *next)
	require.NoError(t, err)
	require.False(t, blocked)
	state, err := repo.CalendarState(ctx, task.ProjectID)
	require.NoError(t, err)
	require.Contains(t, state.Skips, blackout)
	card.Restored = true
	require.Contains(t, state.Skips, card)
}

func TestScheduleTimezoneGroupedSkipAcrossDST(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	task := createTestTask(t, NewTaskRepo(db, nil))
	start := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	now := start.Add(-time.Hour)
	s := models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: start, NextRun: &start, RepeatType: models.RepeatMinutes, RepeatInterval: 90, Enabled: true}
	require.NoError(t, repo.Create(ctx, &s))
	nine := time.Date(2040, 7, 2, 9, 0, 0, 0, time.UTC)
	ten := nine.Add(time.Hour)
	require.NoError(t, repo.UpdateBatchForProject(ctx, task.ProjectID, []string{s.ID}, func(row *models.Schedule) error {
		return row.MoveOccurrences([]int64{nine.Unix()}, func(time.Time) time.Time { return ten }, now)
	}))
	card := models.ScheduleSkip{ScheduleID: s.ID, StartAt: ten.Unix(), EndAt: ten.Add(time.Hour).Unix()}
	_, err := repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{card}}, now)
	require.NoError(t, err)
	old, err := repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	updated := old.WithRecurringTimezone("America/New_York", now)
	require.NoError(t, repo.UpdateForTask(ctx, &updated, task.ID))
	saved, err := repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	// The July move follows EDT (+4h to UTC), while the interval grid follows its January anchor (+5h).
	moved := ten.Add(4 * time.Hour)
	for i := 0; i < 3; i++ {
		at := moved.Add(time.Duration(i) * 90 * time.Minute)
		require.Equal(t, &at, saved.ComputeNextRun(at.Add(-time.Second)))
		skipped, _, err := repo.SuppressedOccurrence(ctx, s.ID, at)
		require.NoError(t, err)
		require.Equal(t, i < 2, skipped, at.String())
	}
}

func TestScheduleCalendarMutationOwnership(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	_, err := db.Exec(`INSERT INTO organizations VALUES ('second','Second');
 INSERT INTO projects(id,name) VALUES ('p2','Other');
 UPDATE project_organizations SET org_id='second' WHERE project_id='p2';
 INSERT INTO users(id,username) VALUES('editor','editor');
 INSERT INTO org_memberships VALUES('default','editor','member');
 INSERT INTO project_members VALUES('default','editor','editor')`)
	require.NoError(t, err)
	ctx := t.Context()
	local := persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID)
	other := persistence.WithMaintenanceOrg(ctx, "second")
	editor := models.WithPrincipal(ctx, models.Principal{UserID: "editor", OrgID: models.DefaultOrgID})
	now := time.Now().UTC().Truncate(time.Second)
	task := createTestTask(t, NewTaskRepo(db, nil))
	schedule := &models.Schedule{TaskID: task.ID, RunAt: now.Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(local, schedule))
	pause := models.ScheduleCalendarAction{Action: "pause", ScheduleIDs: []string{schedule.ID}}
	skip := models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{{StartAt: now.Unix(), EndAt: now.Add(2 * time.Hour).Unix()}}}
	undo, err := repo.ApplyCalendarAction(editor, "default", pause, now)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE project_members SET role='viewer' WHERE user_id='editor'`)
	require.NoError(t, err)
	for _, caller := range []context.Context{ctx, other, editor} {
		for _, a := range []models.ScheduleCalendarAction{undo, skip, {Action: "pause_all"}} {
			_, err = repo.ApplyCalendarAction(caller, "default", a, now)
			require.ErrorIs(t, err, persistence.ErrProjectDenied)
		}
	}
	_, err = repo.ApplyCalendarAction(ctx, models.AllProjectsID, skip, now)
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	_, err = repo.ApplyCalendarAction(other, models.AllProjectsID, skip, now)
	require.NoError(t, err)
	state, err := repo.CalendarState(other, "p2")
	require.NoError(t, err)
	require.Len(t, state.Skips, 1)
	state, err = repo.CalendarState(local, "default")
	require.NoError(t, err)
	require.Empty(t, state.Skips)
	require.False(t, state.Paused)
	saved, err := repo.GetByID(local, schedule.ID)
	require.NoError(t, err)
	require.False(t, saved.Enabled)
	_, err = repo.ApplyCalendarAction(local, "default", undo, now)
	require.NoError(t, err)
	saved, err = repo.GetByID(local, schedule.ID)
	require.NoError(t, err)
	require.True(t, saved.Enabled)
}

func TestScheduleUpdateProtectsPendingSkips(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	task := createTestTask(t, NewTaskRepo(db, nil))
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	_, err := db.Exec(`INSERT INTO organizations VALUES ('other','Other');
 INSERT INTO users(id,username) VALUES('viewer','viewer');
 INSERT INTO org_memberships VALUES('default','viewer','member');
 INSERT INTO project_members VALUES('default','viewer','viewer')`)
	require.NoError(t, err)
	at := time.Date(2040, 1, 2, 14, 0, 0, 0, time.UTC)
	now := at.Add(-24 * time.Hour)
	s := models.Schedule{TaskID: task.ID, Timezone: "America/New_York", RunAt: at, NextRun: &at, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, repo.Create(ctx, &s))
	skip := models.ScheduleSkip{ScheduleID: s.ID, StartAt: at.Unix(), EndAt: at.Unix() + 1}
	_, err = repo.ApplyCalendarAction(ctx, task.ProjectID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{skip}}, now)
	require.NoError(t, err)
	updated := s.WithRecurringTimezone("America/Los_Angeles", now)
	rejected := func(c context.Context) {
		t.Helper()
		updateErr := repo.Update(c, &updated)
		saved, err := repo.GetByID(ctx, s.ID)
		require.NoError(t, err)
		require.Equal(t, s.Timezone, saved.Timezone)
		suppressed, _, err := repo.SuppressedOccurrence(ctx, s.ID, at)
		require.NoError(t, err)
		require.True(t, suppressed)
		suppressed, _, err = repo.SuppressedOccurrence(ctx, s.ID, updated.RunAt)
		require.NoError(t, err)
		require.False(t, suppressed)
		require.ErrorIs(t, updateErr, persistence.ErrNotFound)
	}
	rejected(t.Context())
	rejected(persistence.WithMaintenanceOrg(t.Context(), "other"))
	rejected(models.WithPrincipal(t.Context(), models.Principal{UserID: "viewer", OrgID: models.DefaultOrgID}))
	// Simulate a zero-row update after the authorized skip adjustment.
	_, err = db.Exec(`CREATE TRIGGER ignore_schedule BEFORE UPDATE ON schedules BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	rejected(ctx)
	_, err = db.Exec(`DROP TRIGGER ignore_schedule`)
	require.NoError(t, err)
	require.NoError(t, repo.Update(ctx, &updated))
	suppressed, _, err := repo.SuppressedOccurrence(ctx, s.ID, updated.RunAt)
	require.NoError(t, err)
	require.True(t, suppressed)
}

func TestScheduleMonthlyIntervalRoundTripKeepsPendingFebruary(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	task := createTestTask(t, NewTaskRepo(db, nil))
	for _, year := range []int{2027, 2028} {
		for _, intervals := range [][]int{{1, 2}, {12, 1}} {
			t.Run(fmt.Sprint(year, intervals), func(t *testing.T) {
				now := time.Date(year, time.January, 10, 12, 0, 0, 0, time.UTC)
				feb := time.Date(year, time.March, 0, 9, 0, 0, 0, time.UTC)
				s := &models.Schedule{TaskID: task.ID, Timezone: "UTC", Enabled: true,
					RunAt:      time.Date(year-1, time.December, 31, 9, 0, 0, 0, time.UTC),
					RepeatType: models.RepeatMonthly, RepeatInterval: 2}
				s.NextRun = s.ComputeNextRun(now)
				require.NoError(t, repo.Create(ctx, s))
				for _, interval := range intervals {
					edit := *s
					edit.RepeatInterval = interval
					edit = edit.ResolveTimingEdit(*s, false, now)
					require.NoError(t, repo.UpdateForTask(ctx, &edit, task.ID))
					reloaded, err := repo.GetByID(ctx, s.ID)
					require.NoError(t, err)
					s = reloaded
					require.Equal(t, interval, s.RepeatInterval)
					require.Equal(t, &feb, s.NextRun)
					require.Equal(t, &feb, s.ComputeNextRun(now))
					if interval == 12 {
						nextFeb := time.Date(year+1, time.March, 0, 9, 0, 0, 0, time.UTC)
						require.Equal(t, &nextFeb, s.ComputeNextRun(feb))
					} else {
						after := time.Date(year, time.April, 30, 9, 0, 0, 0, time.UTC)
						if interval == 1 {
							march := time.Date(year, time.March, 31, 9, 0, 0, 0, time.UTC)
							require.Equal(t, &march, s.ComputeNextRun(feb))
							require.Equal(t, &after, s.ComputeNextRun(march))
						} else {
							require.Equal(t, &after, s.ComputeNextRun(feb))
						}
					}
					now = now.Add(time.Hour)
				}
			})
		}
	}
}
