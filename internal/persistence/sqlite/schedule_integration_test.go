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

	err = repo.Create(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), schedule)
	if err != nil {
		t.Fatalf("failed to create schedule: %v", err)
	}

	if schedule.NextRun == nil {
		t.Fatal("NextRun should be set after creation")
	}

	if !schedule.NextRun.Equal(runAt) {
		t.Errorf("expected NextRun to equal RunAt initially, got NextRun=%v RunAt=%v", schedule.NextRun, runAt)
	}

	// Simulate scheduler processing it (it's 5:00 PM now, so it's "due")
	now := time.Date(2026, 2, 22, 17, 0, 0, 0, time.UTC) // Saturday 5:00 PM

	nextRun := schedule.ComputeNextRun(now)
	if nextRun == nil {
		t.Fatal("ComputeNextRun should return a value for weekly schedule")
	}

	// Expected: Next Sunday at 2:00 PM (7 days from today, preserving time-of-day)
	expectedNextRun := time.Date(2026, 3, 1, 14, 0, 0, 0, time.UTC) // Next Sunday 2:00 PM

	if !nextRun.Equal(expectedNextRun) {
		t.Errorf("expected NextRun=%v, got %v", expectedNextRun, *nextRun)
	}

	err = repo.MarkRan(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), schedule.ID, now, nextRun)
	if err != nil {
		t.Fatalf("failed to mark as ran: %v", err)
	}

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
