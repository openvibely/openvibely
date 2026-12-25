package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
)

// TestScheduleLifecycle_WeeklyCreatedInPast tests the full lifecycle of a weekly
// schedule that is created with a time that has already passed today
func TestScheduleLifecycle_WeeklyCreatedInPast(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	taskRepo := NewTaskRepo(db, nil)

	// Create a task first (required by foreign key)
	task := &models.Task{
		Title:     "Test Task",
		ProjectID: "default",
		Category:  "scheduled",
		Status:    "pending",
	}
	err := taskRepo.Create(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), task)
	if err != nil {
		t.Fatalf("failed to create task: %v", err)
	}

	// User creates a weekly schedule for "today at 2:00 PM"
	// But it's currently 5:00 PM (schedule time has passed)
	runAt := time.Date(2026, 2, 22, 14, 0, 0, 0, time.UTC) // Saturday 2:00 PM

	schedule := &models.Schedule{
		TaskID:         task.ID,
		RunAt:          runAt,
		RepeatType:     models.RepeatWeekly,
		RepeatInterval: 1,
		Enabled:        true,
	}

	// Create the schedule (like the UI would)
	err = repo.Create(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), schedule)
	if err != nil {
		t.Fatalf("failed to create schedule: %v", err)
	}

	// Check initial state
	if schedule.NextRun == nil {
		t.Fatal("NextRun should be set after creation")
	}

	t.Logf("After creation:")
	t.Logf("  RunAt:    %s", runAt.Format("2006-01-02 15:04:05"))
	t.Logf("  NextRun:  %s", schedule.NextRun.Format("2006-01-02 15:04:05"))

	// Initial NextRun should match RunAt
	if !schedule.NextRun.Equal(runAt) {
		t.Errorf("expected NextRun to equal RunAt initially, got NextRun=%v RunAt=%v", schedule.NextRun, runAt)
	}

	// Simulate scheduler processing it (it's 5:00 PM now, so it's "due")
	now := time.Date(2026, 2, 22, 17, 0, 0, 0, time.UTC) // Saturday 5:00 PM

	// Scheduler would call ComputeNextRun
	nextRun := schedule.ComputeNextRun(now)
	if nextRun == nil {
		t.Fatal("ComputeNextRun should return a value for weekly schedule")
	}

	t.Logf("After scheduler processes:")
	t.Logf("  Now:       %s", now.Format("2006-01-02 15:04:05"))
	t.Logf("  NextRun:   %s", nextRun.Format("2006-01-02 15:04:05"))

	// Expected: Next Sunday at 2:00 PM (7 days from today, preserving time-of-day)
	expectedNextRun := time.Date(2026, 3, 1, 14, 0, 0, 0, time.UTC) // Next Sunday 2:00 PM

	if !nextRun.Equal(expectedNextRun) {
		t.Errorf("expected NextRun=%v, got %v", expectedNextRun, *nextRun)
	}

	// Scheduler would mark it as ran
	err = repo.MarkRan(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), schedule.ID, now, nextRun)
	if err != nil {
		t.Fatalf("failed to mark as ran: %v", err)
	}

	// Reload from DB (like the UI would on refresh)
	reloaded, err := repo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), schedule.ID)
	if err != nil {
		t.Fatalf("failed to reload: %v", err)
	}

	t.Logf("After reload from DB:")
	t.Logf("  RunAt:    %s", reloaded.RunAt.Format("2006-01-02 15:04:05"))
	t.Logf("  NextRun:  %s", reloaded.NextRun.Format("2006-01-02 15:04:05"))
	t.Logf("  LastRun:  %s", reloaded.LastRun.Format("2006-01-02 15:04:05"))

	// UI should show Next Sunday (same day of week, 7 days later), NOT tomorrow
	if !reloaded.NextRun.Equal(expectedNextRun) {
		t.Errorf("after reload, expected NextRun=%v, got %v", expectedNextRun, *reloaded.NextRun)
	}

}

// TestScheduleLifecycle_WeeklyCreatedInFuture tests a weekly schedule created
// for a future time today (hasn't run yet)
func TestScheduleLifecycle_WeeklyCreatedInFuture(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewScheduleRepo(db)
	taskRepo := NewTaskRepo(db, nil)

	// Create a task first (required by foreign key)
	task := &models.Task{
		Title:     "Test Task",
		ProjectID: "default",
		Category:  "scheduled",
		Status:    "pending",
	}
	err := taskRepo.Create(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), task)
	if err != nil {
		t.Fatalf("failed to create task: %v", err)
	}

	// User creates a weekly schedule for "today at 8:00 PM"
	// It's currently 5:00 PM (schedule time is in the future)
	runAt := time.Date(2026, 2, 22, 20, 0, 0, 0, time.UTC) // Saturday 8:00 PM

	schedule := &models.Schedule{
		TaskID:         task.ID,
		RunAt:          runAt,
		RepeatType:     models.RepeatWeekly,
		RepeatInterval: 1,
		Enabled:        true,
	}

	err = repo.Create(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), schedule)
	if err != nil {
		t.Fatalf("failed to create schedule: %v", err)
	}

	t.Logf("After creation (time hasn't arrived yet):")
	t.Logf("  RunAt:    %s", runAt.Format("2006-01-02 15:04:05"))
	t.Logf("  NextRun:  %s", schedule.NextRun.Format("2006-01-02 15:04:05"))

	// NextRun should still be today at 8pm (hasn't run yet)
	if !schedule.NextRun.Equal(runAt) {
		t.Errorf("expected NextRun to equal RunAt, got NextRun=%v RunAt=%v", schedule.NextRun, runAt)
	}

}
