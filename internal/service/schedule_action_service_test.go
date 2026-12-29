package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/scheduletest"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestScheduleActionServiceCreateRejectsMalformedInputsWithoutPersistence(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Schedule validation"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Target", Prompt: "prompt", Category: models.CategoryBacklog, Status: models.StatusCompleted, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	svc := NewScheduleActionService(taskRepo, scheduleRepo)

	tests := []struct {
		name string
		req  ScheduleTaskRequest
	}{
		{name: "past date", req: ScheduleTaskRequest{TaskID: task.ID, Time: "09:00", Date: "yesterday", Timezone: "America/New_York"}},
		{name: "invalid date", req: ScheduleTaskRequest{TaskID: task.ID, Time: "09:00", Date: "2026-02-30"}},
		{name: "trailing time text", req: ScheduleTaskRequest{TaskID: task.ID, Time: "09:30junk", Repeat: "daily"}},
		{name: "time with seconds", req: ScheduleTaskRequest{TaskID: task.ID, Time: "09:30:45", Repeat: "daily"}},
		{name: "unsupported repeat", req: ScheduleTaskRequest{TaskID: task.ID, Time: "09:30", Repeat: "yearly"}},
		{name: "unknown weekly day", req: ScheduleTaskRequest{TaskID: task.ID, Time: "09:30", Repeat: "weekly", Days: []string{"monday"}}},
		{name: "mixed valid and unknown weekly days", req: ScheduleTaskRequest{TaskID: task.ID, Time: "09:30", Repeat: "weekly", Days: []string{"mon", "funday"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.Create(ctx, project.ID, tt.req)
			require.Error(t, err)
			schedules, listErr := scheduleRepo.ListByTask(ctx, task.ID)
			require.NoError(t, listErr)
			require.Empty(t, schedules)
			storedTask, getErr := taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, getErr)
			require.Equal(t, models.CategoryBacklog, storedTask.Category)
			require.Equal(t, models.StatusCompleted, storedTask.Status)
		})
	}
}

func TestScheduleActionServiceCreateClearsCancellationRequestForScheduledRun(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	workerSvc := newTestWorkerService(t)
	project := &models.Project{Name: "Schedule clears cancellation marker"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Stopped target", Prompt: "prompt", Category: models.CategoryBacklog, Status: models.StatusCancelled, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	workerSvc.MarkCancellationRequested(task.ID)
	require.True(t, workerSvc.IsCancellationRequested(task.ID))
	svc := NewScheduleActionService(taskRepo, scheduleRepo, workerSvc)

	_, err := svc.Create(ctx, project.ID, ScheduleTaskRequest{TaskID: task.ID, Time: "09:30", Repeat: "daily"})
	require.NoError(t, err)
	require.False(t, workerSvc.IsCancellationRequested(task.ID), "schedule activation should clear stale cancellation marker")
	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, updated.Category)
	require.Equal(t, models.StatusPending, updated.Status)
}

func TestScheduleActionServiceCreateOneTimeResetsCompletedAlreadyScheduledTask(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Runtime one-time completed scheduled task"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Completed scheduled target", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusCompleted, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	svc := NewScheduleActionService(taskRepo, scheduleRepo)

	result, err := svc.Create(ctx, project.ID, ScheduleTaskRequest{TaskID: task.ID, Time: "09:30", Repeat: "once"})
	require.NoError(t, err)
	require.NotNil(t, result.Schedule)
	require.Equal(t, models.RepeatOnce, result.Schedule.RepeatType)
	require.NotNil(t, result.Schedule.NextRun)
	require.Equal(t, models.CategoryScheduled, result.Task.Category)
	require.Equal(t, models.StatusPending, result.Task.Status)

	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, updated.Category)
	require.Equal(t, models.StatusPending, updated.Status)
	schedules, err := scheduleRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, schedules, 1)
}

func TestScheduleActionServiceCreateDoesNotResetRunningAlreadyScheduledTask(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Runtime running scheduled task"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Running scheduled target", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusRunning, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	svc := NewScheduleActionService(taskRepo, scheduleRepo)

	result, err := svc.Create(ctx, project.ID, ScheduleTaskRequest{TaskID: task.ID, Time: "09:30", Repeat: "once"})
	require.NoError(t, err)
	require.NotNil(t, result.Schedule)
	require.Equal(t, models.StatusRunning, result.Task.Status)

	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, updated.Category)
	require.Equal(t, models.StatusRunning, updated.Status)
}

func TestScheduleActionServiceCreateRecurringPreservesTerminalAlreadyScheduledTask(t *testing.T) {
	for _, status := range []models.TaskStatus{models.StatusCompleted, models.StatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			env := teststores.New(t)
			ctx := testOrgContext(t)
			projectRepo := env.Projects
			taskRepo := env.Tasks
			scheduleRepo := env.Schedules
			project := &models.Project{Name: "Runtime recurring scheduled task"}
			require.NoError(t, projectRepo.Create(ctx, project))
			task := &models.Task{ProjectID: project.ID, Title: "Terminal scheduled target", Prompt: "prompt", Category: models.CategoryScheduled, Status: status, Priority: 2}
			require.NoError(t, taskRepo.Create(ctx, task))
			svc := NewScheduleActionService(taskRepo, scheduleRepo)

			result, err := svc.Create(ctx, project.ID, ScheduleTaskRequest{TaskID: task.ID, Time: "09:30", Repeat: "daily"})
			require.NoError(t, err)
			require.NotNil(t, result.Schedule)
			require.Equal(t, models.RepeatDaily, result.Schedule.RepeatType)
			require.Equal(t, status, result.Task.Status)

			updated, err := taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.CategoryScheduled, updated.Category)
			require.Equal(t, status, updated.Status)
		})
	}
}

func TestScheduleActionServiceModifyRejectsMalformedInputsWithoutMutation(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Schedule validation"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Target", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	runAt := time.Date(2030, time.January, 7, 8, 15, 0, 0, time.Local).UTC()
	schedule := &models.Schedule{TaskID: task.ID, RunAt: runAt, RepeatType: models.RepeatWeekly, RepeatInterval: 2, Enabled: true}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	svc := NewScheduleActionService(taskRepo, scheduleRepo)

	tests := []struct {
		name string
		req  ModifyScheduleRequest
	}{
		{name: "trailing time text", req: ModifyScheduleRequest{ScheduleID: schedule.ID, Time: "09:30junk"}},
		{name: "time with seconds", req: ModifyScheduleRequest{ScheduleID: schedule.ID, Time: "09:30:45"}},
		{name: "unsupported repeat", req: ModifyScheduleRequest{ScheduleID: schedule.ID, Repeat: "yearly"}},
		{name: "unknown weekly day", req: ModifyScheduleRequest{ScheduleID: schedule.ID, Days: []string{"monday"}}},
		{name: "mixed valid and unknown weekly days", req: ModifyScheduleRequest{ScheduleID: schedule.ID, Days: []string{"fri", "funday"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.Modify(ctx, project.ID, tt.req)
			require.Error(t, err)
			stored, getErr := scheduleRepo.GetByID(ctx, schedule.ID)
			require.NoError(t, getErr)
			require.Equal(t, runAt, stored.RunAt)
			require.Equal(t, models.RepeatWeekly, stored.RepeatType)
			require.Equal(t, 2, stored.RepeatInterval)
		})
	}
}

func TestScheduleActionServiceCreateRejectsMultipleWeeklyDaysWithoutPersistence(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Schedule multi-day validation"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Target", Prompt: "prompt", Category: models.CategoryBacklog, Status: models.StatusCompleted, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	svc := NewScheduleActionService(taskRepo, scheduleRepo)

	_, err := svc.Create(ctx, project.ID, ScheduleTaskRequest{TaskID: task.ID, Time: "09:30", Repeat: "weekly", Days: []string{"mon", "wed", "fri"}})
	require.Error(t, err)
	var actionErr *ScheduleActionError
	require.ErrorAs(t, err, &actionErr)
	require.Equal(t, ScheduleActionDaysError, actionErr.Kind)
	require.Contains(t, err.Error(), "one weekly day")

	schedules, listErr := scheduleRepo.ListByTask(ctx, task.ID)
	require.NoError(t, listErr)
	require.Empty(t, schedules)
	storedTask, getErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, getErr)
	require.Equal(t, models.CategoryBacklog, storedTask.Category)
	require.Equal(t, models.StatusCompleted, storedTask.Status)
}

func TestScheduleActionServiceModifyRejectsMultipleWeeklyDaysWithoutMutation(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Schedule multi-day validation"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Target", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	runAt := time.Date(2030, time.January, 7, 8, 15, 0, 0, time.Local).UTC()
	schedule := &models.Schedule{TaskID: task.ID, RunAt: runAt, RepeatType: models.RepeatWeekly, RepeatInterval: 2, Enabled: true, ClearContextOnStart: false}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	svc := NewScheduleActionService(taskRepo, scheduleRepo)

	_, err := svc.Modify(ctx, project.ID, ModifyScheduleRequest{ScheduleID: schedule.ID, Days: []string{"mon", "wed", "fri"}})
	require.Error(t, err)
	var actionErr *ScheduleActionError
	require.ErrorAs(t, err, &actionErr)
	require.Equal(t, ScheduleActionDaysError, actionErr.Kind)
	require.Contains(t, err.Error(), "one weekly day")

	stored, getErr := scheduleRepo.GetByID(ctx, schedule.ID)
	require.NoError(t, getErr)
	require.Equal(t, runAt, stored.RunAt)
	require.Equal(t, models.RepeatWeekly, stored.RepeatType)
	require.Equal(t, 2, stored.RepeatInterval)
	require.False(t, stored.ClearContextOnStart)
}

func TestScheduleActionServiceAcceptsTimeBoundariesAndSupportedWeekdays(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Schedule validation"}
	require.NoError(t, projectRepo.Create(ctx, project))
	svc := NewScheduleActionService(taskRepo, scheduleRepo)

	for i, tt := range []struct {
		time    string
		day     string
		weekday time.Weekday
	}{
		{time: "00:00", day: "sun", weekday: time.Sunday},
		{time: "23:59", day: "mon", weekday: time.Monday},
		{time: "12:30", day: "tue", weekday: time.Tuesday},
		{time: "12:30", day: "wed", weekday: time.Wednesday},
		{time: "12:30", day: "thu", weekday: time.Thursday},
		{time: "12:30", day: "fri", weekday: time.Friday},
		{time: "12:30", day: "sat", weekday: time.Saturday},
	} {
		task := &models.Task{ProjectID: project.ID, Title: tt.day, Prompt: "prompt", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: i + 1}
		require.NoError(t, taskRepo.Create(ctx, task))
		result, err := svc.Create(ctx, project.ID, ScheduleTaskRequest{TaskID: task.ID, Time: tt.time, Repeat: "weekly", Days: []string{tt.day}})
		require.NoError(t, err)
		require.Equal(t, tt.weekday, result.Schedule.RunAt.Local().Weekday())
		require.Equal(t, tt.time, result.Schedule.RunAt.Local().Format("15:04"))
	}
}

func TestScheduleActionServiceCreateAbsoluteAppliesBrowserFormDefaultsAndLifecycle(t *testing.T) {
	env := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	workerSvc := newTestWorkerService(t)
	project := &models.Project{Name: "Absolute create lifecycle"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Completed scheduled target", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusCompleted, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	workerSvc.MarkCancellationRequested(task.ID)
	clearContext := false
	runAt := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	svc := NewScheduleActionService(taskRepo, scheduleRepo, workerSvc)

	result, err := svc.CreateAbsoluteForTask(ctx, CreateAbsoluteScheduleForTaskRequest{
		TaskID:              task.ID,
		RunAt:               runAt,
		RepeatType:          models.RepeatOnce,
		RepeatInterval:      0,
		ClearContextOnStart: &clearContext,
	})
	require.NoError(t, err)
	require.Empty(t, result.Warnings)
	require.NotNil(t, result.Schedule)
	require.Equal(t, models.RepeatOnce, result.Schedule.RepeatType)
	require.Equal(t, 1, result.Schedule.RepeatInterval)
	require.True(t, result.Schedule.Enabled)
	require.False(t, result.Schedule.ClearContextOnStart)
	require.NotNil(t, result.Schedule.NextRun)
	require.True(t, result.Schedule.NextRun.Equal(runAt), "next_run=%v run_at=%v", result.Schedule.NextRun, runAt)
	require.False(t, workerSvc.IsCancellationRequested(task.ID))

	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, updated.Category)
	require.Equal(t, models.StatusPending, updated.Status)
}

func TestScheduleActionServiceModifyAbsoluteAppliesBrowserNextRunAndLifecycle(t *testing.T) {
	env := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	workerSvc := newTestWorkerService(t)
	project := &models.Project{Name: "Absolute update lifecycle"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Cancelled scheduled target", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusCancelled, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	oldRunAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	schedule := &models.Schedule{TaskID: task.ID, RunAt: oldRunAt, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true, ClearContextOnStart: false}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	workerSvc.MarkCancellationRequested(task.ID)
	newRunAt := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	clearContext := true
	svc := NewScheduleActionService(taskRepo, scheduleRepo, workerSvc)

	result, err := svc.ModifyAbsolute(ctx, ModifyAbsoluteScheduleRequest{
		ScheduleID:          schedule.ID,
		RunAt:               newRunAt,
		RepeatType:          models.RepeatHours,
		RepeatInterval:      2,
		ClearContextOnStart: &clearContext,
	})
	require.NoError(t, err)
	require.Empty(t, result.Warnings)
	require.False(t, workerSvc.IsCancellationRequested(task.ID))

	storedSchedule, err := scheduleRepo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)
	require.Equal(t, models.RepeatHours, storedSchedule.RepeatType)
	require.Equal(t, 2, storedSchedule.RepeatInterval)
	require.True(t, storedSchedule.ClearContextOnStart)
	require.True(t, storedSchedule.RunAt.Equal(newRunAt), "run_at=%v want=%v", storedSchedule.RunAt, newRunAt)
	require.NotNil(t, storedSchedule.NextRun)
	require.True(t, storedSchedule.NextRun.Equal(newRunAt), "next_run=%v want=%v", storedSchedule.NextRun, newRunAt)
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, updatedTask.Status)
}

func TestScheduleActionServiceModifyRuntimeTimingAppliesLifecycleButDisableDoesNot(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	workerSvc := newTestWorkerService(t)
	project := &models.Project{Name: "Runtime modify lifecycle"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Runtime cancelled scheduled target", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusCancelled, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	schedule := &models.Schedule{TaskID: task.ID, RunAt: time.Now().UTC().Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	workerSvc.MarkCancellationRequested(task.ID)
	svc := NewScheduleActionService(taskRepo, scheduleRepo, workerSvc)
	disabled := false

	_, err := svc.Modify(ctx, project.ID, ModifyScheduleRequest{ScheduleID: schedule.ID, Enabled: &disabled})
	require.NoError(t, err)
	require.True(t, workerSvc.IsCancellationRequested(task.ID), "pure disable should not reactivate a terminal scheduled task")
	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCancelled, updated.Status)

	_, err = svc.Modify(ctx, project.ID, ModifyScheduleRequest{ScheduleID: schedule.ID, Time: "10:15"})
	require.NoError(t, err)
	require.False(t, workerSvc.IsCancellationRequested(task.ID), "timing updates should clear stale cancellation markers")
	updated, err = taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, updated.Status)
}

func TestScheduleActionServiceModifyRepeatOnceTimeChangeKeepsScheduleRunnable(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Repeat once pause regression"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{
		ProjectID: project.ID,
		Title:     "One-time scheduled task",
		Prompt:    "run once",
		Category:  models.CategoryScheduled,
		Status:    models.StatusPending,
		Priority:  2,
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	runAt := time.Date(2030, time.January, 10, 9, 0, 0, 0, time.Local).UTC()
	schedule := &models.Schedule{
		TaskID:         task.ID,
		RunAt:          runAt,
		RepeatType:     models.RepeatOnce,
		RepeatInterval: 1,
		Enabled:        true,
	}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))

	result, err := NewScheduleActionService(taskRepo, scheduleRepo).Modify(ctx, project.ID, ModifyScheduleRequest{
		ScheduleID: schedule.ID,
		Time:       "10:00",
	})
	require.NoError(t, err)
	require.NotNil(t, result.Schedule)
	require.NotNil(t, result.Schedule.NextRun, "a one-time timing edit must keep the schedule due-able")
	require.Equal(t, result.Schedule.RunAt, *result.Schedule.NextRun)

	stored, err := scheduleRepo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.NextRun)
	require.Equal(t, stored.RunAt, *stored.NextRun)
}

func TestScheduleActionServiceModifyRepeatOnceEnableRequiresTimeAndCombinedEditRestoresNextRun(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Repeat once modify resume"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Fired one-time task", Prompt: "retry once", Category: models.CategoryScheduled, Status: models.StatusCompleted, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	schedule := &models.Schedule{TaskID: task.ID, RunAt: time.Date(2030, time.January, 10, 9, 0, 0, 0, time.UTC), RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	require.NoError(t, env.Fixtures.SetScheduleRunTimes(ctx, schedule.ID, time.Now(), nil))
	_, err := scheduleRepo.SetEnabledForTask(ctx, schedule.ID, task.ID, false)
	require.NoError(t, err)
	svc := NewScheduleActionService(taskRepo, scheduleRepo)
	enabled := true

	_, err = svc.Modify(ctx, project.ID, ModifyScheduleRequest{ScheduleID: schedule.ID, Enabled: &enabled})
	require.Error(t, err)
	var actionErr *ScheduleActionError
	require.ErrorAs(t, err, &actionErr)
	require.Equal(t, ScheduleActionTimeError, actionErr.Kind)
	unchanged, err := scheduleRepo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)
	require.False(t, unchanged.Enabled)
	require.Nil(t, unchanged.NextRun)
	unchangedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCompleted, unchangedTask.Status)

	result, err := svc.Modify(ctx, project.ID, ModifyScheduleRequest{ScheduleID: schedule.ID, Time: "10:00", Enabled: &enabled})
	require.NoError(t, err)
	require.NotNil(t, result.Schedule.NextRun)
	require.True(t, result.Schedule.NextRun.Equal(result.Schedule.RunAt))
	updated, err := scheduleRepo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)
	require.True(t, updated.Enabled)
	require.NotNil(t, updated.NextRun)
	require.True(t, updated.NextRun.Equal(updated.RunAt))
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, updatedTask.Status)
}

func TestScheduleActionServiceTogglePreservesTimingForRepeatingAndOneTimeSchedules(t *testing.T) {
	for _, repeatType := range []models.RepeatType{models.RepeatDaily, models.RepeatOnce} {
		t.Run(string(repeatType), func(t *testing.T) {
			env := teststores.New(t)
			ctx := testOrgContext(t)
			projectRepo := env.Projects
			taskRepo := env.Tasks
			scheduleRepo := env.Schedules
			project := &models.Project{Name: "Toggle timing preservation"}
			require.NoError(t, projectRepo.Create(ctx, project))
			task := &models.Task{
				ProjectID: project.ID,
				Title:     string(repeatType) + " task",
				Prompt:    "scheduled prompt",
				Category:  models.CategoryScheduled,
				Status:    models.StatusPending,
				Priority:  2,
			}
			require.NoError(t, taskRepo.Create(ctx, task))
			runAt := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
			schedule := &models.Schedule{
				TaskID: task.ID, RunAt: runAt, RepeatType: repeatType,
				RepeatInterval: 1, Enabled: true, ClearContextOnStart: true,
			}
			require.NoError(t, scheduleRepo.Create(ctx, schedule))
			original, err := scheduleRepo.GetByID(ctx, schedule.ID)
			require.NoError(t, err)
			require.NotNil(t, original.NextRun)

			svc := NewScheduleActionService(taskRepo, scheduleRepo)
			paused, err := svc.Toggle(ctx, project.ID, schedule.ID)
			require.NoError(t, err)
			require.False(t, paused.Schedule.Enabled)
			require.NotNil(t, paused.Schedule.NextRun)
			require.True(t, paused.Schedule.NextRun.Equal(*original.NextRun))
			pausedTask, err := taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.StatusPending, pausedTask.Status)

			resumed, err := svc.Toggle(ctx, project.ID, schedule.ID)
			require.NoError(t, err)
			require.True(t, resumed.Schedule.Enabled)
			require.NotNil(t, resumed.Schedule.NextRun)
			require.True(t, resumed.Schedule.NextRun.Equal(*original.NextRun))
			stored, err := scheduleRepo.GetByID(ctx, schedule.ID)
			require.NoError(t, err)
			require.True(t, stored.RunAt.Equal(original.RunAt))
			require.True(t, stored.NextRun.Equal(*original.NextRun))
		})
	}
}

func TestScheduleActionServiceToggleResumesDueOneTimeScheduleWithoutChangingTaskState(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Due one-time toggle"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Due once", Prompt: "run", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	due := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	schedule := &models.Schedule{TaskID: task.ID, RunAt: due, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: false}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	original, err := scheduleRepo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)

	result, err := NewScheduleActionService(taskRepo, scheduleRepo).Toggle(ctx, project.ID, schedule.ID)
	require.NoError(t, err)
	require.True(t, result.Schedule.Enabled)
	require.NotNil(t, result.Schedule.NextRun)
	require.True(t, result.Schedule.NextRun.Equal(*original.NextRun))
	dueSchedules, err := scheduleRepo.ListDue(ctx, time.Now())
	require.NoError(t, err)
	require.Len(t, dueSchedules, 1)
	require.Equal(t, schedule.ID, dueSchedules[0].ID)
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, updatedTask.Status)
}

func TestScheduleActionServiceToggleFiredOneTimeRequiresNewTimeWithoutMutation(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Fired one-time toggle"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Fired once", Prompt: "already ran", Category: models.CategoryScheduled, Status: models.StatusCompleted, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	schedule := &models.Schedule{TaskID: task.ID, RunAt: time.Now().UTC().Add(-time.Hour), RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	require.NoError(t, env.Fixtures.SetScheduleRunTimes(ctx, schedule.ID, time.Now(), nil))
	_, err := scheduleRepo.SetEnabledForTask(ctx, schedule.ID, task.ID, false)
	require.NoError(t, err)

	_, err = NewScheduleActionService(taskRepo, scheduleRepo).Toggle(ctx, project.ID, schedule.ID)
	require.Error(t, err)
	var actionErr *ScheduleActionError
	require.ErrorAs(t, err, &actionErr)
	require.Equal(t, ScheduleActionTimeError, actionErr.Kind)
	stored, err := scheduleRepo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)
	require.False(t, stored.Enabled)
	require.Nil(t, stored.NextRun)
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCompleted, updatedTask.Status)
}

func TestScheduleActionServiceToggleClearsCancellationMarkerForAlreadyPendingTask(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	workerSvc := newTestWorkerService(t)
	project := &models.Project{Name: "Pending resume marker"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{
		ProjectID: project.ID, Title: "Pending scheduled task", Prompt: "run again",
		Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2,
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	schedule := &models.Schedule{
		TaskID: task.ID, RunAt: time.Now().UTC().Add(time.Hour),
		RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: false,
	}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	workerSvc.MarkCancellationRequested(task.ID)

	result, err := NewScheduleActionService(taskRepo, scheduleRepo, workerSvc).Toggle(ctx, project.ID, schedule.ID)
	require.NoError(t, err)
	require.NotNil(t, result.Schedule)
	require.True(t, result.Schedule.Enabled)
	require.False(t, workerSvc.IsCancellationRequested(task.ID), "successful resume must clear stale cancellation marker even when task is already pending")

	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, updatedTask.Status)
}

func TestScheduleActionServiceToggleSkipsLifecycleWhenPauseWinsAfterEnable(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	workerSvc := newTestWorkerService(t)
	project := &models.Project{Name: "Resume pause interleaving"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{
		ProjectID: project.ID, Title: "Paused cancelled task", Prompt: "retry later",
		Category: models.CategoryScheduled, Status: models.StatusCancelled, Priority: 2,
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	schedule := &models.Schedule{
		TaskID: task.ID, RunAt: time.Now().UTC().Add(time.Hour),
		RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: false,
	}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	workerSvc.MarkCancellationRequested(task.ID)

	err := env.Fixtures.PauseScheduleAfterEnable(ctx, schedule.ID)
	require.NoError(t, err)

	result, err := NewScheduleActionService(taskRepo, scheduleRepo, workerSvc).Toggle(ctx, project.ID, schedule.ID)
	require.NoError(t, err)
	require.NotNil(t, result.Schedule)
	storedSchedule, err := scheduleRepo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)
	require.False(t, storedSchedule.Enabled)
	storedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCancelled, storedTask.Status)
	require.True(t, workerSvc.IsCancellationRequested(task.ID))
}

func TestScheduleActionServiceResumeLifecycleSkipsTaskResetAfterPauseWins(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	workerSvc := newTestWorkerService(t)
	project := &models.Project{Name: "Resume pause ordering"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{
		ProjectID: project.ID, Title: "Paused terminal task", Prompt: "retry later",
		Category: models.CategoryScheduled, Status: models.StatusCancelled, Priority: 2,
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	schedule := &models.Schedule{
		TaskID: task.ID, RunAt: time.Now().UTC().Add(time.Hour),
		RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: false,
	}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	workerSvc.MarkCancellationRequested(task.ID)

	result := &ScheduleActionResult{Task: task, Schedule: schedule}
	svc := NewScheduleActionService(taskRepo, scheduleRepo, workerSvc)
	svc.applyScheduleTaskLifecycle(ctx, result, scheduleTaskLifecycleOptions{
		ResetTerminal:          true,
		RequireEnabledSchedule: true,
	})

	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCancelled, updatedTask.Status)
	require.True(t, workerSvc.IsCancellationRequested(task.ID))
	require.Empty(t, result.Warnings)
}
func TestScheduleActionServiceToggleResetsTerminalTaskOnlyWhenResumingRunnableSchedule(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	workerSvc := newTestWorkerService(t)
	project := &models.Project{Name: "Toggle lifecycle"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Cancelled scheduled task", Prompt: "retry", Category: models.CategoryScheduled, Status: models.StatusCancelled, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	schedule := &models.Schedule{TaskID: task.ID, RunAt: time.Now().UTC().Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	workerSvc.MarkCancellationRequested(task.ID)
	svc := NewScheduleActionService(taskRepo, scheduleRepo, workerSvc)

	_, err := svc.Toggle(ctx, project.ID, schedule.ID)
	require.NoError(t, err)
	pausedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCancelled, pausedTask.Status)
	require.True(t, workerSvc.IsCancellationRequested(task.ID))

	_, err = svc.Toggle(ctx, project.ID, schedule.ID)
	require.NoError(t, err)
	resumedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, resumedTask.Status)
	require.False(t, workerSvc.IsCancellationRequested(task.ID))
}

func TestScheduleActionServiceModifyLiteralTitle(t *testing.T) {
	for _, tt := range []struct {
		query, nonliteral string
	}{
		{"QA_plan", "QA plan"},
		{"100% rollout", "100 day rollout"},
	} {
		t.Run(tt.query, func(t *testing.T) {
			env := teststores.New(t)
			ctx := testOrgContext(t)
			taskRepo := env.Tasks
			scheduleRepo := env.Schedules
			tasks := []models.Task{
				{ProjectID: "default", Title: "Release " + tt.query + " today", Prompt: "test", Category: models.CategoryScheduled, Status: models.StatusPending},
				{ProjectID: "default", Title: tt.nonliteral, Prompt: "test", Category: models.CategoryScheduled, Status: models.StatusPending},
			}
			schedules := make([]models.Schedule, len(tasks))
			for i := range tasks {
				require.NoError(t, taskRepo.Create(ctx, &tasks[i]))
				schedules[i] = models.Schedule{
					TaskID: tasks[i].ID, RunAt: time.Date(2030, time.January, 7, 8, 15, 0, 0, time.UTC),
					RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true,
				}
				require.NoError(t, scheduleRepo.Create(ctx, &schedules[i]))
			}

			disabled := false
			result, err := NewScheduleActionService(taskRepo, scheduleRepo).Modify(ctx, "default", ModifyScheduleRequest{
				Title: tt.query, Enabled: &disabled,
			})
			require.NoError(t, err)
			require.Equal(t, tasks[0].ID, result.Task.ID)
			require.Equal(t, schedules[0].ID, result.Schedule.ID)
			for i := range schedules {
				stored, err := scheduleRepo.GetByID(ctx, schedules[i].ID)
				require.NoError(t, err)
				require.Equal(t, i != 0, stored.Enabled, "only the literal title's schedule should be disabled")
			}
		})
	}
}

func TestScheduleRecurrenceEditDoesNotReplayPastAnchor(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projects := env.Projects
	tasks := env.Tasks
	schedules := env.Schedules
	project := &models.Project{Name: "Recurrence"}
	require.NoError(t, projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Scheduled", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, tasks.Create(ctx, task))
	anchor := time.Now().AddDate(0, 0, -8).Truncate(time.Minute)
	schedule := &models.Schedule{TaskID: task.ID, RunAt: anchor, RepeatType: models.RepeatWeekly, RepeatInterval: 1, Enabled: true}
	require.NoError(t, schedules.Create(ctx, schedule))
	svc := NewScheduleActionService(tasks, schedules, newTestWorkerService(t))
	for _, repeat := range []models.RepeatType{models.RepeatWeekly, models.RepeatDaily} {
		result, err := svc.ModifyAbsolute(ctx, ModifyAbsoluteScheduleRequest{ScheduleID: schedule.ID, RunAt: anchor, RepeatType: repeat, RepeatInterval: 2})
		require.NoError(t, err)
		require.NotNil(t, result.Schedule.NextRun)
		require.True(t, result.Schedule.NextRun.After(time.Now()))
		require.True(t, result.Schedule.RunAt.Equal(anchor))
	}
}

func TestConversationScheduleActions(t *testing.T) {
	for _, repeat := range []models.RepeatType{models.RepeatOnce, models.RepeatDaily} {
		for _, action := range []string{"browser create", "runtime create", "browser edit", "runtime edit", "browser resume", "runtime resume"} {
			t.Run(string(repeat)+"/"+action, func(t *testing.T) {
				ctx := testOrgContext(t)
				env := teststores.New(t)
				tasks := env.Tasks
				schedules := env.Schedules
				svc := NewScheduleActionService(tasks, schedules)
				task := &models.Task{ProjectID: "default", Title: "Conversation", Prompt: "test", Category: models.CategoryChat, Status: models.StatusCompleted}
				require.NoError(t, tasks.Create(ctx, task))
				runAt := time.Now().AddDate(0, 0, 1).UTC()
				legacy := &models.Schedule{TaskID: task.ID, RunAt: runAt, RepeatType: repeat, RepeatInterval: 1, Enabled: true}
				if action != "browser create" && action != "runtime create" {
					legacy.Enabled = action != "browser resume" && action != "runtime resume"
					require.NoError(t, schedules.Create(ctx, legacy))
				}
				var result *ScheduleActionResult
				var err error
				switch action {
				case "browser create":
					result, err = svc.CreateAbsoluteForTask(ctx, CreateAbsoluteScheduleForTaskRequest{TaskID: task.ID, RunAt: runAt, RepeatType: repeat, RepeatInterval: 1})
				case "runtime create":
					result, err = svc.Create(ctx, "default", ScheduleTaskRequest{TaskID: task.ID, Time: "09:30", Repeat: string(repeat)})
				case "browser edit":
					result, err = svc.ModifyAbsolute(ctx, ModifyAbsoluteScheduleRequest{ScheduleID: legacy.ID, RunAt: runAt.Add(time.Hour), RepeatType: repeat, RepeatInterval: 1})
				case "runtime edit":
					result, err = svc.Modify(ctx, "default", ModifyScheduleRequest{ScheduleID: legacy.ID, Time: "10:30"})
				case "browser resume":
					result, err = svc.Toggle(ctx, "default", legacy.ID)
				case "runtime resume":
					enabled := true
					result, err = svc.Modify(ctx, "default", ModifyScheduleRequest{ScheduleID: legacy.ID, Enabled: &enabled})
				}
				require.NoError(t, err)
				require.Empty(t, result.Warnings)
				require.True(t, result.Schedule.Enabled)
				require.NotNil(t, result.Schedule.NextRun)
				stored, err := tasks.GetByID(ctx, task.ID)
				require.NoError(t, err)
				require.Equal(t, models.CategoryScheduled, stored.Category)
				require.Equal(t, models.StatusPending, stored.Status)
			})
		}
	}
}

func TestScheduleActionServiceModifyAbsoluteOneTimeValidation(t *testing.T) {
	for _, test := range []struct {
		name      string
		repeat    models.RepeatType
		unchanged bool
		wantError bool
	}{
		{name: "changed past time", repeat: models.RepeatOnce, wantError: true},
		{name: "recurring converted to past once", repeat: models.RepeatDaily, unchanged: true, wantError: true},
		{name: "historical anchor with interval edit", repeat: models.RepeatOnce, unchanged: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := teststores.New(t)
			ctx := testOrgContext(t)
			taskRepo := env.Tasks
			scheduleRepo := env.Schedules
			project := &models.Project{Name: "Absolute validation"}
			require.NoError(t, env.Projects.Create(ctx, project))
			task := &models.Task{ProjectID: project.ID, Title: "Target", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
			require.NoError(t, taskRepo.Create(ctx, task))
			anchor := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
			schedule := &models.Schedule{TaskID: task.ID, RunAt: anchor, RepeatType: test.repeat, RepeatInterval: 1, Enabled: true, ClearContextOnStart: true}
			require.NoError(t, scheduleRepo.Create(ctx, schedule))
			runAt := anchor.Add(time.Hour)
			if test.unchanged {
				runAt = anchor
			}
			clearContext := false
			result, err := NewScheduleActionService(taskRepo, scheduleRepo).ModifyAbsolute(ctx, ModifyAbsoluteScheduleRequest{
				ScheduleID: schedule.ID, RunAt: runAt, RepeatType: models.RepeatOnce, RepeatInterval: 2, ClearContextOnStart: &clearContext,
			})
			if test.wantError {
				var actionErr *ScheduleActionError
				require.ErrorAs(t, err, &actionErr)
				require.Equal(t, ScheduleActionTimeError, actionErr.Kind)
				require.True(t, result.Schedule.RunAt.Equal(anchor))
			} else {
				require.NoError(t, err)
			}
			stored, err := scheduleRepo.GetByID(ctx, schedule.ID)
			require.NoError(t, err)
			require.True(t, stored.RunAt.Equal(anchor))
			require.NotNil(t, stored.NextRun)
			require.True(t, stored.NextRun.Equal(*schedule.NextRun))
			require.True(t, stored.Enabled)
			if test.wantError {
				require.Equal(t, test.repeat, stored.RepeatType)
				require.Equal(t, 1, stored.RepeatInterval)
				require.True(t, stored.ClearContextOnStart)
			} else {
				require.Equal(t, 2, stored.RepeatInterval)
				require.False(t, stored.ClearContextOnStart)
			}
			storedTask, err := taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.StatusPending, storedTask.Status)
		})
	}
}

func TestScheduleActionFirstRun(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	now := time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC).In(loc) // Monday 3 PM
	for _, tc := range []struct {
		name, date, weekday string
		repeat              models.RepeatType
		hour, interval      int
		want                string
	}{
		{"past time only", "", "", models.RepeatOnce, 9, 1, "2026-12-22 09:00"},
		{"later today", "", "", models.RepeatOnce, 17, 1, "2026-12-21 17:00"},
		{"at current minute", "", "", models.RepeatOnce, 15, 1, "2026-12-22 15:00"},
		{"daily", "", "", models.RepeatDaily, 9, 1, "2026-12-22 09:00"},
		{"same weekday", "", "mon", models.RepeatWeekly, 9, 1, "2026-12-28 09:00"},
		{"later weekday", "", "fri", models.RepeatWeekly, 9, 1, "2026-12-25 09:00"},
		{"interval on boundary", "", "", models.RepeatHours, 9, 6, "2026-12-21 21:00"},
		{"relative date", "tomorrow", "", models.RepeatOnce, 17, 1, "2026-12-22 17:00"},
		{"explicit date", "2027-01-02", "", models.RepeatOnce, 9, 1, "2027-01-02 09:00"},
		{"past today", "today", "", models.RepeatOnce, 9, 1, ""},
		{"explicit past recurring", "2026-12-20", "", models.RepeatDaily, 9, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := ScheduleTaskRequest{Timezone: loc.String(), Date: tc.date}
			if tc.weekday != "" {
				req.Days = []string{tc.weekday}
			}
			got, err := scheduleActionRunAt(now, tc.hour, 0, tc.repeat, tc.interval, req)
			if tc.want == "" {
				require.ErrorContains(t, err, "Run at must be in the future")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got.In(loc).Format("2006-01-02 15:04"))
		})
	}
	spring := time.Date(2027, 3, 13, 18, 0, 0, 0, loc)
	got, err := scheduleActionRunAt(spring, 2, 30, models.RepeatOnce, 1, ScheduleTaskRequest{Timezone: loc.String()})
	require.NoError(t, err)
	require.Equal(t, "2027-03-14 03:30", got.In(loc).Format("2006-01-02 15:04"))
}

func TestScheduleActionModifySpringForward(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	project := &models.Project{Name: "Spring forward"}
	require.NoError(t, env.Projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Target", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, task))
	svc := NewScheduleActionService(env.Tasks, env.Schedules)
	const zone = "America/New_York"
	loc, err := time.LoadLocation(zone)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, originalZone, newTime, newZone string
		hour                                 int
	}{
		{"time", zone, "02:30", "", 1},
		{"timezone", "UTC", "", zone, 2},
		{"both", "UTC", "02:30", zone, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schedule := &models.Schedule{TaskID: task.ID, Timezone: tc.originalZone, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
			schedule.RunAt = time.Date(2036, 3, 9, tc.hour, 30, 0, 0, schedule.Location()).UTC()
			require.NoError(t, env.Schedules.Create(ctx, schedule))
			_, err := svc.Modify(ctx, project.ID, ModifyScheduleRequest{ScheduleID: schedule.ID, Time: tc.newTime, Timezone: tc.newZone})
			require.NoError(t, err)
			stored, err := env.Schedules.GetByID(ctx, schedule.ID)
			require.NoError(t, err)
			want := time.Date(2036, 3, 9, 3, 30, 0, 0, loc).UTC()
			require.Equal(t, want, stored.RunAt)
			require.NotNil(t, stored.NextRun)
			require.Equal(t, want, *stored.NextRun)
		})
	}
}

func TestNextScheduleActionWeekdayRespectsStartDate(t *testing.T) {
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	start := time.Date(2027, 1, 8, 9, 0, 0, 0, time.UTC)
	require.Equal(t, start, nextScheduleActionWeekday(now, start, time.Friday, 9, 0, nil))
	require.Equal(t, start.AddDate(0, 0, 3), nextScheduleActionWeekday(now, start, time.Monday, 9, 0, nil))
	require.Equal(t, start.AddDate(0, 0, 7), nextScheduleActionWeekday(start.AddDate(0, 0, 2), start, time.Friday, 9, 0, nil))
}

func TestNextScheduleActionWeekdayPendingMove(t *testing.T) {
	nine := time.Date(2040, 1, 6, 9, 0, 0, 0, time.UTC)
	moves := map[int64]int64{nine.Unix(): nine.Add(2 * time.Hour).Unix()}
	require.Equal(t, nine, nextScheduleActionWeekday(nine.Add(time.Hour), nine, nine.Weekday(), 9, 0, moves))
	require.Equal(t, nine.AddDate(0, 0, 7), nextScheduleActionWeekday(nine.Add(3*time.Hour), nine, nine.Weekday(), 9, 0, moves))
}

func TestNextScheduleActionWeekdaySpringForward(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	sunday := time.Date(2036, 3, 9, 3, 0, 0, 0, loc)
	for _, now := range []time.Time{sunday.AddDate(0, 0, -1), sunday} {
		require.Equal(t, sunday.Add(30*time.Minute), nextScheduleActionWeekday(now, sunday.AddDate(0, 0, -7), time.Sunday, 2, 30, nil))
	}
	require.Equal(t, time.Date(2036, 3, 16, 2, 30, 0, 0, loc), nextScheduleActionWeekday(sunday.Add(time.Hour), sunday, time.Sunday, 2, 30, nil))
}

func TestScheduleActionFirstRunInDSTGap(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	project := &models.Project{Name: "Recurring gap"}
	require.NoError(t, env.Projects.Create(ctx, project))
	svc := NewScheduleActionService(env.Tasks, env.Schedules)
	for repeat, want := range map[string]string{"daily": "2036-03-10 02:30", "weekly": "2036-03-16 02:30", "monthly": "2036-04-09 02:30", "hours": "2036-03-09 04:30", "once": ""} {
		t.Run(repeat, func(t *testing.T) {
			task := &models.Task{ProjectID: project.ID, Title: repeat, Prompt: "test", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
			require.NoError(t, env.Tasks.Create(ctx, task))
			result, err := svc.Create(ctx, project.ID, ScheduleTaskRequest{TaskID: task.ID, Date: "2036-03-09", Time: "02:30", Timezone: "America/New_York", Repeat: repeat})
			require.NoError(t, err)
			saved, err := env.Schedules.GetByID(ctx, result.Schedule.ID)
			require.NoError(t, err)
			require.Equal(t, "2036-03-09 03:30", saved.NextRun.In(saved.Location()).Format("2006-01-02 15:04"))
			if saved.RepeatType.IsCalendarRepeat() {
				require.Equal(t, "02:30", saved.LocalTime)
				require.Contains(t, result.CreationMessage(nil), "at 02:30")
			} else {
				require.Empty(t, saved.LocalTime)
			}
			next := saved.ComputeNextRun(*saved.NextRun)
			if want == "" {
				require.Nil(t, next)
				return
			}
			require.Equal(t, want, next.In(saved.Location()).Format("2006-01-02 15:04"))
		})
	}
}

func TestScheduleActionModifyNamedWeekdayPreservesMatchingMoves(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	project := &models.Project{Name: "Chat recurrence"}
	require.NoError(t, env.Projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Review", Prompt: "Review changes", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, task))
	svc := NewScheduleActionService(env.Tasks, env.Schedules)
	now := time.Now().UTC()
	nine := time.Date(now.Year(), now.Month(), now.Day()+15, 9, 0, 0, 0, time.UTC)
	days := []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}
	for _, tc := range []struct {
		name   string
		offset int
		zone   string
	}{
		{"same weekday", 0, "UTC"},
		{"different weekday", 1, "UTC"},
		{"different timezone", 1, "America/Los_Angeles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
			require.NoError(t, env.Schedules.Create(ctx, s))
			require.NoError(t, env.Schedules.UpdateBatchForProject(ctx, project.ID, []string{s.ID}, func(row *models.Schedule) error {
				return row.MoveOccurrences([]int64{nine.Unix(), nine.AddDate(0, 0, 1).Unix()}, func(at time.Time) time.Time { return at.Add(2 * time.Hour) }, now)
			}))
			day := nine.AddDate(0, 0, tc.offset)
			_, err := svc.Modify(ctx, project.ID, ModifyScheduleRequest{ScheduleID: s.ID, Repeat: "weekly", Timezone: tc.zone, Days: []string{days[day.Weekday()]}})
			require.NoError(t, err)
			saved, err := env.Schedules.GetByID(ctx, s.ID)
			require.NoError(t, err)
			loc, err := time.LoadLocation(tc.zone)
			require.NoError(t, err)
			anchor := time.Date(day.Year(), day.Month(), day.Day(), 9, 0, 0, 0, loc)
			moved := anchor.Add(2 * time.Hour).UTC()
			following := anchor.AddDate(0, 0, 7).UTC()
			require.Equal(t, map[int64]int64{anchor.Unix(): moved.Unix()}, saved.OccurrenceMoves)
			require.Equal(t, &moved, saved.NextRun)
			require.Equal(t, &following, saved.ComputeNextRun(moved))
		})
	}
}

func TestScheduleActionModifyNamedWeekdayAfterOriginalSlot(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	project := &models.Project{Name: "Pending move"}
	require.NoError(t, env.Projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Review", Prompt: "Review changes", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, task))
	svc := NewScheduleActionService(env.Tasks, env.Schedules)
	now := time.Now().UTC()
	original := time.Date(now.Year(), now.Month(), now.Day()-1, 9, 0, 0, 0, time.UTC)
	moved := original.Add(50 * time.Hour)
	row := &models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: original, RepeatType: models.RepeatWeekly, RepeatInterval: 1, Enabled: true}
	require.NoError(t, env.Schedules.Create(ctx, row))
	require.NoError(t, env.Schedules.UpdateBatchForProject(ctx, project.ID, []string{row.ID}, func(s *models.Schedule) error {
		return s.MoveOccurrences([]int64{original.Unix()}, func(time.Time) time.Time { return moved }, original.Add(-time.Hour))
	}))
	day := []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}[original.Weekday()]
	_, err := svc.Modify(ctx, project.ID, ModifyScheduleRequest{ScheduleID: row.ID, Repeat: "weekly", Days: []string{day}})
	require.NoError(t, err)
	saved, err := env.Schedules.GetByID(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, &moved, saved.NextRun)
	following := original.AddDate(0, 0, 7)
	require.Equal(t, &following, saved.ComputeNextRun(moved))
}

func TestScheduleChatEdits(t *testing.T) {
	scheduletest.CheckEdits(t, func(t *testing.T, initial models.Schedule) (persistence.ScheduleStore, string, string, func(string, string, models.RepeatType, int)) {
		ctx := testOrgContext(t)
		env := teststores.New(t)
		task := &models.Task{ProjectID: "default", Title: "Review", Prompt: "Review", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
		require.NoError(t, env.Tasks.Create(ctx, task))
		initial.TaskID = task.ID
		require.NoError(t, env.Schedules.Create(ctx, &initial))
		svc := NewScheduleActionService(env.Tasks, env.Schedules)
		return env.Schedules, task.ProjectID, initial.ID, func(clock, zone string, repeat models.RepeatType, interval int) {
			_, err := svc.Modify(ctx, task.ProjectID, ModifyScheduleRequest{ScheduleID: initial.ID, Time: clock, Timezone: zone, Repeat: string(repeat), Interval: &interval})
			require.NoError(t, err)
		}
	})
}

func TestScheduleActionModifyAfterOccurrenceMove(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	project := &models.Project{Name: "Chat recurrence"}
	require.NoError(t, env.Projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Review", Prompt: "Review changes", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, task))
	svc := NewScheduleActionService(env.Tasks, env.Schedules)
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	eleven := nine.Add(2 * time.Hour)
	two := 2
	for _, tc := range []struct {
		name            string
		repeat          models.RepeatType
		interval        int
		edit            ModifyScheduleRequest
		next, following time.Time
	}{
		{"six to two hours explicit", models.RepeatHours, 6, ModifyScheduleRequest{Time: "09:00", Interval: &two}, nine, eleven},
		{"six hours explicit", models.RepeatHours, 6, ModifyScheduleRequest{Time: "09:00"}, nine, nine.Add(6 * time.Hour)},
		{"same rule explicit", models.RepeatDaily, 1, ModifyScheduleRequest{Time: "09:00"}, nine, nine.AddDate(0, 0, 1)},
		{"weekly explicit", models.RepeatDaily, 1, ModifyScheduleRequest{Repeat: "weekly", Time: "09:00"}, nine, nine.AddDate(0, 0, 7)},
		{"weekly explicit with timezone", models.RepeatDaily, 1, ModifyScheduleRequest{Repeat: "weekly", Time: "09:00", Timezone: "America/Los_Angeles"}, nine.Add(8 * time.Hour), nine.AddDate(0, 0, 7).Add(8 * time.Hour)},
		{"weekday explicit", models.RepeatDaily, 1, ModifyScheduleRequest{Repeat: "weekly", Days: []string{"mon"}, Time: "09:00"}, nine, nine.AddDate(0, 0, 7)},
		{"weekly and timezone", models.RepeatDaily, 1, ModifyScheduleRequest{Repeat: "weekly", Timezone: "America/Los_Angeles"}, eleven.Add(8 * time.Hour), nine.AddDate(0, 0, 7).Add(8 * time.Hour)},
		{"six hours timezone", models.RepeatHours, 6, ModifyScheduleRequest{Timezone: "America/Los_Angeles"}, eleven.Add(8 * time.Hour), nine.Add(14 * time.Hour)},
		{"timezone", models.RepeatDaily, 1, ModifyScheduleRequest{Timezone: "America/Los_Angeles"}, eleven.Add(8 * time.Hour), nine.AddDate(0, 0, 1).Add(8 * time.Hour)},
		{"weekly", models.RepeatDaily, 1, ModifyScheduleRequest{Repeat: "weekly"}, eleven, nine.AddDate(0, 0, 7)},
		{"interval only", models.RepeatDaily, 1, ModifyScheduleRequest{Interval: &two}, eleven, nine.AddDate(0, 0, 2)},
		{"hourly", models.RepeatDaily, 1, ModifyScheduleRequest{Repeat: "hours"}, nine.Add(time.Hour), eleven},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, RepeatType: tc.repeat, RepeatInterval: tc.interval, Enabled: true}
			require.NoError(t, env.Schedules.Create(ctx, s))
			require.NoError(t, env.Schedules.UpdateBatchForProject(ctx, project.ID, []string{s.ID}, func(stored *models.Schedule) error {
				return stored.MoveOccurrences([]int64{nine.Unix()}, func(time.Time) time.Time { return eleven }, time.Now())
			}))
			if tc.edit.Time != "" {
				skip := models.ScheduleSkip{ScheduleID: s.ID, StartAt: eleven.Unix(), EndAt: eleven.Unix() + 1}
				_, err := env.Schedules.ApplyCalendarAction(ctx, project.ID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{skip}}, time.Now())
				require.NoError(t, err)
			}
			tc.edit.ScheduleID = s.ID
			_, err := svc.Modify(ctx, project.ID, tc.edit)
			require.NoError(t, err)
			saved, err := env.Schedules.GetByID(ctx, s.ID)
			require.NoError(t, err)
			anchor := nine
			if tc.edit.Timezone != "" {
				anchor = nine.Add(8 * time.Hour)
			}
			require.Equal(t, anchor, saved.RunAt)
			if tc.edit.Time != "" {
				require.Empty(t, saved.OccurrenceMoves)
			} else {
				require.Equal(t, anchor.Add(2*time.Hour).Unix(), saved.OccurrenceMoves[anchor.Unix()])
			}
			require.Equal(t, &tc.next, saved.NextRun)
			require.Equal(t, &tc.following, saved.ComputeNextRun(tc.next))
			if tc.edit.Time != "" {
				skipped, err := env.Schedules.AdvanceSuppressedOccurrence(ctx, *saved, tc.next)
				require.NoError(t, err)
				require.True(t, skipped)
				saved, err = env.Schedules.GetByID(ctx, s.ID)
				require.NoError(t, err)
				require.Equal(t, &tc.following, saved.NextRun)
				skipped, err = env.Schedules.AdvanceSuppressedOccurrence(ctx, *saved, tc.following)
				require.NoError(t, err)
				require.False(t, skipped)
			}
		})
	}
	t.Run("weekly at an explicit time uses the upcoming day of an ongoing series", func(t *testing.T) {
		for _, hour := range []int{12, 22, 23} {
			t.Run(fmt.Sprintf("%02d:00", hour), func(t *testing.T) {
				now := time.Now().UTC()
				upcoming := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, time.UTC)
				if !upcoming.After(now) {
					upcoming = upcoming.AddDate(0, 0, 1)
				}
				row := &models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: upcoming.AddDate(0, 0, -10), NextRun: &upcoming, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
				require.NoError(t, env.Schedules.Create(ctx, row))
				require.NoError(t, env.Schedules.UpdateBatchForProject(ctx, project.ID, []string{row.ID}, func(stored *models.Schedule) error {
					return stored.MoveOccurrences([]int64{upcoming.Unix(), upcoming.AddDate(0, 0, 7).Unix()}, func(slot time.Time) time.Time { return slot.Add(2 * time.Hour) }, now)
				}))
				_, err := svc.Modify(ctx, project.ID, ModifyScheduleRequest{ScheduleID: row.ID, Repeat: "weekly", Time: upcoming.Format("15:04")})
				require.NoError(t, err)
				saved, err := env.Schedules.GetByID(ctx, row.ID)
				require.NoError(t, err)
				require.Equal(t, &upcoming, saved.NextRun)
				later := upcoming.AddDate(0, 0, 7).Add(2 * time.Hour)
				require.Equal(t, &later, saved.ComputeNextRun(upcoming))
			})
		}
	})
}

type dragAfterScheduleRead struct {
	persistence.ScheduleStore
	drag func()
}

func (s *dragAfterScheduleRead) GetByID(ctx context.Context, id string) (*models.Schedule, error) {
	row, err := s.ScheduleStore.GetByID(ctx, id)
	if err == nil && s.drag != nil {
		s.drag()
		s.drag = nil
	}
	return row, err
}

func TestScheduleActionServiceSettingsSavePreservesConcurrentDrag(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	project := &models.Project{Name: "Calendar"}
	require.NoError(t, env.Projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Review", Prompt: "Review", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, task))
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	eleven := nine.Add(2 * time.Hour)
	for _, tc := range []struct {
		name       string
		repeat     models.RepeatType
		beforeRead bool
	}{
		{"daily", models.RepeatDaily, false},
		{"once", models.RepeatOnce, false},
		{"once moved after handler read", models.RepeatOnce, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repeat := tc.repeat
			s := &models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, RepeatType: repeat, RepeatInterval: 1, Enabled: true, ClearContextOnStart: true}
			require.NoError(t, env.Schedules.Create(ctx, s))
			// Commit the calendar drag between the form service's read and write.
			store := &dragAfterScheduleRead{ScheduleStore: env.Schedules, drag: func() {
				require.NoError(t, env.Schedules.UpdateBatchForProject(ctx, project.ID, []string{s.ID}, func(row *models.Schedule) error {
					if repeat == models.RepeatOnce {
						row.RunAt = eleven
						row.NextRun = &eleven
						return nil
					}
					return row.MoveOccurrences([]int64{nine.Unix()}, func(time.Time) time.Time { return eleven }, time.Now())
				}))
			}}
			if tc.beforeRead {
				store.drag()
				store.drag = nil
			}
			clear := false
			_, err := NewScheduleActionService(env.Tasks, store).ModifyAbsolute(ctx, ModifyAbsoluteScheduleRequest{
				ProjectID: project.ID, ScheduleID: s.ID, Timezone: "UTC", RunAt: nine,
				RepeatType: repeat, RepeatInterval: 1, ClearContextOnStart: &clear, SettingsOnly: tc.beforeRead,
			})
			require.NoError(t, err)
			saved, err := env.Schedules.GetByID(ctx, s.ID)
			require.NoError(t, err)
			require.False(t, saved.ClearContextOnStart)
			require.Equal(t, &eleven, saved.NextRun)
			if repeat == models.RepeatDaily {
				require.Equal(t, eleven.Unix(), saved.OccurrenceMoves[nine.Unix()])
				require.Equal(t, nine, saved.RunAt)
			} else {
				require.Equal(t, eleven, saved.RunAt)
			}
		})
	}
}

func TestScheduleActionModifyRecurringToOnceWithTimezone(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	project := &models.Project{Name: "Chat conversion"}
	require.NoError(t, env.Projects.Create(ctx, project))
	svc := NewScheduleActionService(env.Tasks, env.Schedules)
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, ny).UTC()
	for _, tc := range []struct {
		name, from, to, clock string
		next, want            time.Time
	}{
		{"preserve local hour", ny.String(), "America/Los_Angeles", "", nine, nine.Add(3 * time.Hour)},
		{"explicit time on upcoming date", ny.String(), "America/Los_Angeles", "13:15", nine, nine.Add(7*time.Hour + 15*time.Minute)},
		{"date across midnight", "UTC", "Asia/Tokyo", "", nine.Add(9 * time.Hour), nine},
		{"past in destination", "UTC", "Asia/Tokyo", "", time.Now().UTC().Truncate(time.Minute).Add(time.Hour), time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := &models.Task{ProjectID: project.ID, Title: tc.name, Prompt: "Review", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
			require.NoError(t, env.Tasks.Create(ctx, task))
			anchor := tc.next.AddDate(0, 0, -7)
			s := &models.Schedule{TaskID: task.ID, Timezone: tc.from, RunAt: anchor, NextRun: &tc.next, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
			require.NoError(t, env.Schedules.Create(ctx, s))
			_, editErr := svc.Modify(ctx, project.ID, ModifyScheduleRequest{ScheduleID: s.ID, Repeat: "once", Timezone: tc.to, Time: tc.clock})
			saved, err := env.Schedules.GetByID(ctx, s.ID)
			require.NoError(t, err)
			require.NotNil(t, saved.NextRun)
			if tc.want.IsZero() {
				require.ErrorContains(t, editErr, "Run at must be in the future")
				require.Equal(t, models.RepeatDaily, saved.RepeatType)
				require.Equal(t, tc.from, saved.Timezone)
				require.Equal(t, anchor, saved.RunAt)
				require.Equal(t, tc.next, *saved.NextRun)
				return
			}
			require.NoError(t, editErr)
			require.Equal(t, models.RepeatOnce, saved.RepeatType)
			require.Equal(t, tc.to, saved.Timezone)
			require.Equal(t, tc.want, saved.RunAt)
			require.Equal(t, tc.want, *saved.NextRun)
		})
	}
}

func TestModifyScheduleClockPreservesClampedMonthlyDay(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	project := &models.Project{Name: "Monthly clock edits"}
	require.NoError(t, env.Projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Month end", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, task))
	opts := channelUtilityActionHandlerOptions{ProjectID: project.ID, TaskRepo: env.Tasks, ScheduleRepo: env.Schedules}
	// Use future dates because the runtime tool reads the system clock.
	leap := time.Now().UTC().Year() + 2
	for time.Date(leap, time.March, 0, 0, 0, 0, 0, time.UTC).Day() != 29 {
		leap++
	}
	for _, tc := range []struct{ year, febDay int }{{leap - 1, 28}, {leap, 29}} {
		t.Run(fmt.Sprint(tc.year), func(t *testing.T) {
			start := time.Date(tc.year-1, time.December, 31, 9, 0, 0, 0, time.UTC)
			s := &models.Schedule{TaskID: task.ID, Timezone: "UTC", Enabled: true, RepeatType: models.RepeatMonthly, RepeatInterval: 2, RunAt: start}
			s.NextRun = s.ComputeNextRun(start)
			require.NoError(t, env.Schedules.Create(ctx, s))
			modify := func(change string) *models.Schedule {
				t.Helper()
				input := fmt.Sprintf(`{"schedule_id":%q,%s}`, s.ID, change)
				require.Contains(t, runChannelModifySchedule(ctx, opts, []byte(input)), "Updated schedule")
				row, err := env.Schedules.GetByID(ctx, s.ID)
				require.NoError(t, err)
				return row
			}
			feb := time.Date(tc.year, time.February, tc.febDay, 9, 0, 0, 0, time.UTC)
			monthly := modify(`"interval":1`)
			require.Equal(t, &feb, monthly.NextRun)
			require.Equal(t, 31, monthly.MonthlyDay)
			saved := modify(`"time":"10:00"`)
			feb = feb.Add(time.Hour)
			march := time.Date(tc.year, time.March, 31, 10, 0, 0, 0, time.UTC)
			april := time.Date(tc.year, time.April, 30, 10, 0, 0, 0, time.UTC)
			require.Equal(t, &feb, saved.NextRun)
			require.Equal(t, &march, saved.ComputeNextRun(feb))
			require.Equal(t, &april, saved.ComputeNextRun(march))

			// A new start date intentionally replaces the 31st.
			newStart := time.Date(tc.year, time.March, 15, 10, 0, 0, 0, time.UTC)
			_, err := NewScheduleActionService(env.Tasks, env.Schedules).ModifyAbsolute(ctx, ModifyAbsoluteScheduleRequest{
				ProjectID: project.ID, ScheduleID: s.ID, ExplicitStart: true, RunAt: newStart, Timezone: "UTC", RepeatType: models.RepeatMonthly, RepeatInterval: 1,
			})
			require.NoError(t, err)
			reset, err := env.Schedules.GetByID(ctx, s.ID)
			require.NoError(t, err)
			require.Equal(t, &newStart, reset.NextRun)
			next := newStart.AddDate(0, 1, 0)
			require.Equal(t, &next, reset.ComputeNextRun(newStart))
		})
	}
}

// Model a second request deleting the schedule after the insert commits.
type deleteScheduleAfterInsert struct{ persistence.ScheduleStore }

func (r deleteScheduleAfterInsert) Create(ctx context.Context, schedule *models.Schedule) error {
	if err := r.ScheduleStore.Create(ctx, schedule); err != nil {
		return err
	}
	return r.ScheduleStore.Delete(ctx, schedule.ID)
}

func TestScheduleCreationRespectsConcurrentLastScheduleDeletion(t *testing.T) {
	for _, source := range []string{"browser", "runtime", "conversation"} {
		t.Run(source, func(t *testing.T) {
			ctx := testOrgContext(t)
			env := teststores.New(t)
			task := &models.Task{ProjectID: "default", Title: "Review", Prompt: "Review", Category: models.CategoryBacklog, Status: models.StatusCancelled}
			if source == "conversation" {
				task.Category = models.CategoryChat
			}
			require.NoError(t, env.Tasks.Create(ctx, task))
			svc := NewScheduleActionService(env.Tasks, deleteScheduleAfterInsert{env.Schedules})
			var result *ScheduleActionResult
			var err error
			if source != "runtime" {
				result, err = svc.CreateAbsoluteForTask(ctx, CreateAbsoluteScheduleForTaskRequest{ProjectID: task.ProjectID, TaskID: task.ID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1})
			} else {
				result, err = svc.Create(ctx, task.ProjectID, ScheduleTaskRequest{TaskID: task.ID, Time: "09:30", Repeat: "once", Date: "tomorrow"})
			}
			require.NoError(t, err)
			rows, err := env.Schedules.ListByTask(ctx, task.ID)
			require.NoError(t, err)
			require.Empty(t, rows)
			saved, err := env.Tasks.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, task.Category, saved.Category)
			require.Equal(t, models.StatusCancelled, saved.Status)
			require.Equal(t, saved.Category, result.Task.Category)
		})
	}
}
