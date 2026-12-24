package pages

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// localKey returns the expected occurrence map key for a UTC time after local conversion.
func localKey(t time.Time) string {
	local := t.Local()
	return fmt.Sprintf("%s-%02d", local.Format("2006-01-02"), local.Hour())
}

func TestScheduleUserGuideDocumentsGitActions(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "schedule-user-guide.md"))
	if err != nil {
		t.Fatalf("read schedule user guide: %v", err)
	}
	guide := string(body)
	for _, want := range []string{
		"Auto-merge", "Create PR", "Successful completion", "Goal achieved",
	} {
		if !strings.Contains(guide, want) {
			t.Fatalf("schedule user guide does not document %q", want)
		}
	}
}

func TestScheduleContent_EnabledCardsUseGrabCursorForDrag(t *testing.T) {
	runAt := time.Now().Local().Truncate(time.Hour)
	tasks := []persistence.TaskWithSchedule{
		{
			Task: models.Task{ID: "task-1", ProjectID: "p1", Title: "Drag schedule"},
			Schedule: &models.Schedule{
				ID:             "sched-1",
				TaskID:         "task-1",
				RunAt:          runAt,
				NextRun:        &runAt,
				RepeatType:     models.RepeatOnce,
				RepeatInterval: 1,
				Enabled:        true,
			},
		},
	}

	var buf bytes.Buffer
	if err := ScheduleContent(&models.Project{ID: "p1"}, tasks, 0, nil, nil).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render schedule content: %v", err)
	}
	body := buf.String()
	for _, want := range []string{
		"cursor-grab",
		"active:cursor-grabbing",
		"drag-cursor-surface",
		`onpointerdown="handleSchedulePointerDown(event)"`,
		`onclick="handleScheduleSelect(event)"`,
		"function handleScheduleSelect(event)",
		"selectedScheduleCards.has(card)",
		"function handleSchedulePointerMove(event)",
		"state.motions.forEach(function(motion) { window.movePointerCard(motion, deltaX, deltaY); })",
		"window.beginPointerCardMotion(selected)",
		"function refreshSchedulePointerDropZone(clientX, clientY)",
		"window.handlePointerAutoScroll(event, timeline, null, function()",
		"refreshSchedulePointerDropZone(event.clientX, event.clientY)",
		"schedulePointerDropZoneAt(event.clientX, event.clientY) || state.dropZone",
		"if (window.stopPointerAutoScroll) window.stopPointerAutoScroll()",
		"document.body.classList.add('drag-cursor-active')",
		"resetSchedulePointerDrag()",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected enabled schedule card to contain %q, got %s", want, body)
		}
	}
	for _, forbidden := range []string{"cursor-move", `draggable="true"`, `ondragstart=`, "drag-card-preview", "drag-cursor-indicator"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("schedule card should not contain %q, got %s", forbidden, body)
		}
	}
}

func TestScheduleContent_RightClickContextMenuContract(t *testing.T) {
	now := time.Now().Local()
	runAt := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())
	pausedRunAt := runAt.Add(time.Hour)
	tasks := []persistence.TaskWithSchedule{
		{
			Task: models.Task{ID: "task-menu-enabled", ProjectID: "p1", Title: "Enabled menu schedule"},
			Schedule: &models.Schedule{
				ID:             "sched-menu-enabled",
				TaskID:         "task-menu-enabled",
				RunAt:          runAt,
				NextRun:        &runAt,
				RepeatType:     models.RepeatOnce,
				RepeatInterval: 1,
				Enabled:        true,
			},
		},
		{
			Task: models.Task{ID: "task-menu-paused", ProjectID: "p1", Title: "Paused menu schedule"},
			Schedule: &models.Schedule{
				ID:             "sched-menu-paused",
				TaskID:         "task-menu-paused",
				RunAt:          pausedRunAt,
				NextRun:        &pausedRunAt,
				RepeatType:     models.RepeatOnce,
				RepeatInterval: 1,
				Enabled:        false,
			},
		},
	}

	var buf bytes.Buffer
	if err := ScheduleContent(&models.Project{ID: "p1"}, tasks, 0, nil, nil).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render schedule content: %v", err)
	}
	body := buf.String()
	for _, want := range []string{
		`data-schedule-card`,
		`tabindex="0"`,
		`oncontextmenu="openScheduleContextMenu(event)"`,
		`data-schedule-title="Enabled menu schedule"`,
		`data-schedule-enabled="true"`,
		`data-schedule-enabled="false"`,
		`id="schedule-context-menu" class="ov-menu fixed z-[100] hidden w-52 max-w-[calc(100vw-2rem)]"`,
		`<ul class="ov-menu-actions menu">`,
		`role="menu"`,
		`data-calendar-action="pause"`,
		`data-calendar-action="skip"`,
		`data-schedule-context-action="run"`,
		`data-schedule-context-action="edit"`,
		`data-schedule-context-action="delete"`,
		`function schedulePageMutationURL(path)`,
		`params.set('from', 'schedule')`,
		`window._scheduleContextMenuAbort`,
		`document.addEventListener('keydown'`,
		`window.ovMenuController.create`,
		`contextController.open(event)`,
		`document.body.addEventListener('htmx:beforeSwap'`,
		`/schedule/calendar-action?project_id=`,
		`/run'), {target: '#schedule-content'`,
		`tab=schedules&from=schedule`,
		`deleteSchedulePending`,
		`modal.__openVibelyDestructiveTrigger = null`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected schedule context menu contract to contain %q, got %s", want, body)
		}
	}
}

func TestScheduleCalendarMonthlyProjectionClampsMonthEnd(t *testing.T) {
	anchor := time.Date(2026, time.January, 31, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		current  time.Time
		next     bool
		expected time.Time
	}{
		{
			name:     "forward January 31 clamps to February 28",
			current:  anchor,
			next:     true,
			expected: time.Date(2026, time.February, 28, 10, 0, 0, 0, time.UTC),
		},
		{
			name:     "forward February 28 recovers to March 31",
			current:  time.Date(2026, time.February, 28, 10, 0, 0, 0, time.UTC),
			next:     true,
			expected: time.Date(2026, time.March, 31, 10, 0, 0, 0, time.UTC),
		},
		{
			name:     "rewind March 31 clamps to February 28",
			current:  time.Date(2026, time.March, 31, 10, 0, 0, 0, time.UTC),
			expected: time.Date(2026, time.February, 28, 10, 0, 0, 0, time.UTC),
		},
		{
			name:     "rewind February 28 recovers to January 31",
			current:  time.Date(2026, time.February, 28, 10, 0, 0, 0, time.UTC),
			expected: anchor,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got time.Time
			if tt.next {
				got = schedNextOccurrence(tt.current, anchor, models.RepeatMonthly, 1)
			} else {
				got = schedPrevOccurrence(tt.current, anchor, models.RepeatMonthly, 1)
			}
			if !got.Equal(tt.expected) {
				t.Fatalf("got %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestBuildTaskOccurrenceMap_MonthlyMonthEndProjectionAndRewind(t *testing.T) {
	anchor := time.Date(2026, time.January, 31, 10, 0, 0, 0, time.Local)
	tests := []struct {
		name        string
		nextRun     time.Time
		startOfWeek time.Time
		expected    time.Time
	}{
		{
			name:        "projects forward from clamped February to anchored March",
			nextRun:     time.Date(2026, time.February, 28, 10, 0, 0, 0, time.Local),
			startOfWeek: time.Date(2026, time.March, 29, 0, 0, 0, 0, time.Local),
			expected:    time.Date(2026, time.March, 31, 10, 0, 0, 0, time.Local),
		},
		{
			name:        "rewinds from anchored March to clamped February",
			nextRun:     time.Date(2026, time.March, 31, 10, 0, 0, 0, time.Local),
			startOfWeek: time.Date(2026, time.February, 22, 0, 0, 0, 0, time.Local),
			expected:    time.Date(2026, time.February, 28, 10, 0, 0, 0, time.Local),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runAtUTC := anchor.UTC()
			nextRunUTC := tt.nextRun.UTC()
			task := persistence.TaskWithSchedule{
				Task: models.Task{ID: "task1", ProjectID: "project1", Title: "Monthly task"},
				Schedule: &models.Schedule{
					ID:             "schedule1",
					TaskID:         "task1",
					RunAt:          runAtUTC,
					NextRun:        &nextRunUTC,
					RepeatType:     models.RepeatMonthly,
					RepeatInterval: 1,
					Enabled:        true,
				},
			}

			occurrences := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, tt.startOfWeek)
			key := fmt.Sprintf("%s-%02d", tt.expected.Format("2006-01-02"), tt.expected.Hour())
			if got := occurrences[key]; len(got) != 1 || !got[0].OccurrenceTime.Equal(tt.expected) {
				t.Fatalf("occurrences[%s] = %#v, want one occurrence at %v", key, got, tt.expected)
			}
		})
	}
}

// TestBuildTaskOccurrenceMap_UsesNextRunForRecurring verifies that for recurring tasks,
// the timeline uses NextRun as the starting point for generating occurrences.
// After rescheduling, both RunAt and NextRun are updated to the new time.
func TestBuildTaskOccurrenceMap_UsesNextRunForRecurring(t *testing.T) {
	// Setup: Create a daily recurring task that has been rescheduled
	startOfWeek := time.Date(2026, 2, 16, 0, 0, 0, 0, time.Local) // Sunday

	// After user rescheduled via drag-and-drop to Wednesday 6:31 PM local
	rescheduledTime := time.Date(2026, 2, 19, 18, 31, 0, 0, time.Local)
	rescheduledUTC := rescheduledTime.UTC()

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "task1",
			ProjectID: "project1",
			Title:     "Daily Task",
		},
		Schedule: &models.Schedule{
			ID:             "schedule1",
			TaskID:         "task1",
			RunAt:          rescheduledUTC, // DB stores UTC
			NextRun:        &rescheduledUTC,
			RepeatType:     models.RepeatDaily,
			RepeatInterval: 1,
			Enabled:        true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	// Should appear at the rescheduled local time
	key := localKey(rescheduledUTC)
	occurrences := occurrenceMap[key]

	if len(occurrences) == 0 {
		t.Errorf("Expected task occurrence at %s, but found none", key)
		for k, v := range occurrenceMap {
			t.Logf("Found occurrences at %s: %d items", k, len(v))
			for _, occ := range v {
				t.Logf("  - %s at %s", occ.Task.Task.Title, occ.OccurrenceTime.Format("2006-01-02 15:04"))
			}
		}
		return
	}

	if len(occurrences) != 1 {
		t.Errorf("Expected 1 occurrence at %s, got %d", key, len(occurrences))
	}
}

// TestBuildTaskOccurrenceMap_RecurringWithoutNextRun verifies that for new recurring schedules
// where NextRun is nil, the timeline falls back to using RunAt.
func TestBuildTaskOccurrenceMap_RecurringWithoutNextRun(t *testing.T) {
	startOfWeek := time.Date(2026, 2, 16, 0, 0, 0, 0, time.Local) // Sunday

	runAt := time.Date(2026, 2, 18, 9, 30, 0, 0, time.Local) // Tuesday, 9:30 AM local
	runAtUTC := runAt.UTC()

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "task1",
			ProjectID: "project1",
			Title:     "New Daily Task",
		},
		Schedule: &models.Schedule{
			ID:             "schedule1",
			TaskID:         "task1",
			RunAt:          runAtUTC,
			NextRun:        nil, // New schedule, not yet executed
			RepeatType:     models.RepeatDaily,
			RepeatInterval: 1,
			Enabled:        true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	key := localKey(runAtUTC)
	occurrences := occurrenceMap[key]

	if len(occurrences) == 0 {
		t.Errorf("Expected task occurrence at %s, but found none", key)
		return
	}

	if len(occurrences) != 1 {
		t.Errorf("Expected 1 occurrence, got %d", len(occurrences))
	}
}

// TestBuildTaskOccurrenceMap_OneTimeTask verifies that one-time tasks use NextRun
func TestBuildTaskOccurrenceMap_OneTimeTask(t *testing.T) {
	startOfWeek := time.Date(2026, 2, 16, 0, 0, 0, 0, time.Local)

	runAt := time.Date(2026, 2, 17, 14, 0, 0, 0, time.Local)
	runAtUTC := runAt.UTC()
	nextRun := time.Date(2026, 2, 20, 15, 0, 0, 0, time.Local)
	nextRunUTC := nextRun.UTC()

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "task1",
			ProjectID: "project1",
			Title:     "One-time Task",
		},
		Schedule: &models.Schedule{
			ID:         "schedule1",
			TaskID:     "task1",
			RunAt:      runAtUTC,
			NextRun:    &nextRunUTC,
			RepeatType: models.RepeatOnce,
			Enabled:    true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	key := localKey(nextRunUTC)
	occurrences := occurrenceMap[key]

	if len(occurrences) != 1 {
		t.Errorf("Expected 1 occurrence at NextRun time %s, got %d", key, len(occurrences))
	}
}

// TestBuildTaskOccurrenceMap_OneTimeTaskWithoutNextRun verifies that one-time tasks
// that haven't run yet (NextRun is nil) use RunAt for display
func TestBuildTaskOccurrenceMap_OneTimeTaskWithoutNextRun(t *testing.T) {
	startOfWeek := time.Date(2026, 2, 16, 0, 0, 0, 0, time.Local)

	runAt := time.Date(2026, 2, 22, 14, 0, 0, 0, time.Local)
	runAtUTC := runAt.UTC()

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "task1",
			ProjectID: "project1",
			Title:     "New One-time Task",
		},
		Schedule: &models.Schedule{
			ID:         "schedule1",
			TaskID:     "task1",
			RunAt:      runAtUTC,
			NextRun:    nil, // Not yet executed
			RepeatType: models.RepeatOnce,
			Enabled:    true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	key := localKey(runAtUTC)
	occurrences := occurrenceMap[key]

	if len(occurrences) == 0 {
		t.Errorf("Expected task occurrence at %s (RunAt time), but found none", key)
		for k, v := range occurrenceMap {
			t.Logf("Found occurrences at %s: %d items", k, len(v))
		}
		return
	}

	if len(occurrences) != 1 {
		t.Errorf("Expected 1 occurrence at RunAt time, got %d", len(occurrences))
	}
}

// TestBuildTaskOccurrenceMap_ShowsTodayAfterExecution verifies that tasks that executed
// today still show up in the timeline (user's reported issue)
func TestBuildTaskOccurrenceMap_ShowsTodayAfterExecution(t *testing.T) {
	// Week of Feb 22-28, 2026 (Sunday to Saturday)
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local)

	// Task was created to run daily at 2 PM local, starting today (Sunday)
	runAt := time.Date(2026, 2, 22, 14, 0, 0, 0, time.Local)
	runAtUTC := runAt.UTC()

	// Task executed at 2 PM today, NextRun is now set to tomorrow
	nextRun := time.Date(2026, 2, 23, 14, 0, 0, 0, time.Local)
	nextRunUTC := nextRun.UTC()

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "task1",
			ProjectID: "project1",
			Title:     "Daily Task",
		},
		Schedule: &models.Schedule{
			ID:             "schedule1",
			TaskID:         "task1",
			RunAt:          runAtUTC,
			NextRun:        &nextRunUTC,
			RepeatType:     models.RepeatDaily,
			RepeatInterval: 1,
			Enabled:        true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	// Verify all 7 days of the week are included
	for i := 0; i < 7; i++ {
		dayTime := time.Date(2026, 2, 22+i, 14, 0, 0, 0, time.Local)
		key := fmt.Sprintf("%s-%02d", dayTime.Format("2006-01-02"), dayTime.Hour())
		occurrences := occurrenceMap[key]
		if len(occurrences) != 1 {
			t.Errorf("Expected 1 occurrence on day %d (%s), got %d", i, key, len(occurrences))
		}
	}
}

// Weeks before the configured start must not contain invented occurrences.
func TestBuildTaskOccurrenceMap_PastWeek(t *testing.T) {
	// Viewing previous week (Feb 15-21)
	startOfWeek := time.Date(2026, 2, 15, 0, 0, 0, 0, time.Local) // Sunday

	// Task was created for 11 PM local, RunAt and NextRun are in the FUTURE (current week)
	runAt := time.Date(2026, 2, 23, 23, 0, 0, 0, time.Local) // Feb 23, 11 PM local
	runAtUTC := runAt.UTC()
	nextRun := time.Date(2026, 2, 24, 23, 0, 0, 0, time.Local) // Feb 24, 11 PM local
	nextRunUTC := nextRun.UTC()

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "task1",
			ProjectID: "project1",
			Title:     "Daily 11PM Task",
		},
		Schedule: &models.Schedule{
			ID:             "schedule1",
			TaskID:         "task1",
			RunAt:          runAtUTC,
			NextRun:        &nextRunUTC,
			RepeatType:     models.RepeatDaily,
			RepeatInterval: 1,
			Enabled:        true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	// Verify there are no occurrences before RunAt.
	total := 0
	for _, v := range occurrenceMap {
		total += len(v)
	}
	if total != 0 {
		t.Errorf("Expected no occurrences before RunAt, got %d", total)
	}
}

func TestBuildTaskOccurrenceMap_ThursdayStart(t *testing.T) {
	startOfWeek := time.Date(2026, 9, 27, 0, 0, 0, 0, time.Local)
	runAt := time.Date(2026, 10, 1, 3, 0, 0, 0, time.Local).UTC()
	for _, advanced := range []bool{false, true} {
		t.Run(fmt.Sprintf("advanced=%t", advanced), func(t *testing.T) {
			nextRun := runAt
			var lastRun *time.Time
			if advanced {
				nextRun = runAt.Local().AddDate(0, 0, 8).UTC()
				lastRun = &runAt
			}
			task := persistence.TaskWithSchedule{
				Task: models.Task{ID: "daily", CreatedAt: startOfWeek},
				Schedule: &models.Schedule{RunAt: runAt, NextRun: &nextRun, LastRun: lastRun,
					RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true},
			}
			got := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)
			if len(got) != 3 {
				t.Fatalf("expected only Thursday–Saturday, got %#v", got)
			}
			for day := 0; day < 7; day++ {
				at := startOfWeek.AddDate(0, 0, day).Add(3 * time.Hour)
				want := 0
				if day >= 4 {
					want = 1
				}
				if entries := got[localKey(at)]; len(entries) != want {
					t.Errorf("%s: got %d occurrences, want %d", at, len(entries), want)
				}
			}
		})
	}
}

// TestBuildTaskOccurrenceMap_FutureWeek verifies that daily tasks show on all 7 days
// when viewing a future week, with consistent local time-of-day.
func TestBuildTaskOccurrenceMap_FutureWeek(t *testing.T) {
	// Viewing a future week (Mar 15-21, well past any DST change)
	startOfWeek := time.Date(2026, 3, 15, 0, 0, 0, 0, time.Local) // Sunday

	// Task scheduled for 11 PM local
	runAt := time.Date(2026, 2, 23, 23, 0, 0, 0, time.Local)
	runAtUTC := runAt.UTC()
	nextRun := time.Date(2026, 2, 24, 23, 0, 0, 0, time.Local)
	nextRunUTC := nextRun.UTC()

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "task1",
			ProjectID: "project1",
			Title:     "Daily 11PM Task",
		},
		Schedule: &models.Schedule{
			ID:             "schedule1",
			TaskID:         "task1",
			RunAt:          runAtUTC,
			NextRun:        &nextRunUTC,
			RepeatType:     models.RepeatDaily,
			RepeatInterval: 1,
			Enabled:        true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	// Verify all 7 days show at 11 PM local (consistent time regardless of DST)
	for i := 0; i < 7; i++ {
		dayTime := time.Date(2026, 3, 15+i, 23, 0, 0, 0, time.Local)
		key := fmt.Sprintf("%s-%02d", dayTime.Format("2006-01-02"), dayTime.Hour())
		occurrences := occurrenceMap[key]
		if len(occurrences) != 1 {
			t.Errorf("Day %d (%s): expected 1 occurrence at 11 PM local, got %d", i, key, len(occurrences))
		}
	}

	total := 0
	for _, v := range occurrenceMap {
		total += len(v)
	}
	if total != 7 {
		t.Errorf("Expected 7 total occurrences for the week, got %d", total)
	}
}

// TestBuildTaskOccurrenceMap_SortedByTimeWithinHour verifies that tasks within the same
// hour slot are sorted by their actual occurrence time. For example, a task at 11:00 PM
// should appear before a task at 11:30 PM in the same hour slot.
func TestBuildTaskOccurrenceMap_SortedByTimeWithinHour(t *testing.T) {
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local) // Sunday

	// Task "one" at 11:30 PM local
	runAt1 := time.Date(2026, 2, 23, 23, 30, 0, 0, time.Local)
	runAt1UTC := runAt1.UTC()
	nextRun1UTC := runAt1UTC

	// Task "dail" at 11:00 PM local (earlier, but listed second in the input slice)
	runAt2 := time.Date(2026, 2, 23, 23, 0, 0, 0, time.Local)
	runAt2UTC := runAt2.UTC()
	nextRun2UTC := runAt2UTC

	tasks := []persistence.TaskWithSchedule{
		{
			Task: models.Task{
				ID:        "task1",
				ProjectID: "project1",
				Title:     "one",
			},
			Schedule: &models.Schedule{
				ID:         "schedule1",
				TaskID:     "task1",
				RunAt:      runAt1UTC,
				NextRun:    &nextRun1UTC,
				RepeatType: models.RepeatOnce,
				Enabled:    true,
			},
		},
		{
			Task: models.Task{
				ID:        "task2",
				ProjectID: "project1",
				Title:     "dail",
			},
			Schedule: &models.Schedule{
				ID:             "schedule2",
				TaskID:         "task2",
				RunAt:          runAt2UTC,
				NextRun:        &nextRun2UTC,
				RepeatType:     models.RepeatDaily,
				RepeatInterval: 1,
				Enabled:        true,
			},
		},
	}

	occurrenceMap := buildTaskOccurrenceMap(tasks, startOfWeek)

	// Both tasks should be in the 11 PM slot on Feb 23
	dayTime := time.Date(2026, 2, 23, 23, 0, 0, 0, time.Local)
	key := fmt.Sprintf("%s-%02d", dayTime.Format("2006-01-02"), dayTime.Hour())
	occurrences := occurrenceMap[key]

	if len(occurrences) < 2 {
		t.Fatalf("Expected at least 2 occurrences at %s, got %d", key, len(occurrences))
	}

	// "dail" (11:00 PM) should come before "one" (11:30 PM)
	if occurrences[0].Task.Task.Title != "dail" {
		t.Errorf("Expected first task to be 'dail' (11:00 PM), got '%s' at %s",
			occurrences[0].Task.Task.Title, occurrences[0].OccurrenceTime.Format("3:04 PM"))
	}
	if occurrences[1].Task.Task.Title != "one" {
		t.Errorf("Expected second task to be 'one' (11:30 PM), got '%s' at %s",
			occurrences[1].Task.Task.Title, occurrences[1].OccurrenceTime.Format("3:04 PM"))
	}

	// Verify times are actually ordered
	if !occurrences[0].OccurrenceTime.Before(occurrences[1].OccurrenceTime) {
		t.Errorf("Tasks not sorted by time: %s should be before %s",
			occurrences[0].OccurrenceTime.Format("3:04 PM"),
			occurrences[1].OccurrenceTime.Format("3:04 PM"))
	}
}

// TestBuildTaskOccurrenceMap_WeeklyPastWeek verifies that weekly tasks show correctly
// when viewing a past week.
func TestBuildTaskOccurrenceMap_WeeklyPastWeek(t *testing.T) {
	// Viewing the week of Feb 8-14
	startOfWeek := time.Date(2026, 2, 8, 0, 0, 0, 0, time.Local)

	// Weekly task started before this week; NextRun has advanced beyond it.
	runAt := time.Date(2026, 2, 4, 15, 0, 0, 0, time.Local)
	runAtUTC := runAt.UTC()
	nextRunUTC := time.Date(2026, 2, 25, 15, 0, 0, 0, time.Local).UTC()

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "task1",
			ProjectID: "project1",
			Title:     "Weekly Wednesday Task",
		},
		Schedule: &models.Schedule{
			ID:             "schedule1",
			TaskID:         "task1",
			RunAt:          runAtUTC,
			NextRun:        &nextRunUTC,
			RepeatType:     models.RepeatWeekly,
			RepeatInterval: 1,
			Enabled:        true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	// Should show on Wednesday Feb 11 at 3 PM local
	wedTime := time.Date(2026, 2, 11, 15, 0, 0, 0, time.Local)
	key := fmt.Sprintf("%s-%02d", wedTime.Format("2006-01-02"), wedTime.Hour())
	occurrences := occurrenceMap[key]

	if len(occurrences) != 1 {
		t.Errorf("Expected 1 occurrence on Wednesday at 3 PM (%s), got %d", key, len(occurrences))
		for k, v := range occurrenceMap {
			t.Logf("Found: %s (%d items)", k, len(v))
		}
	}

	// Should be exactly 1 occurrence for the whole week (weekly task)
	total := 0
	for _, v := range occurrenceMap {
		total += len(v)
	}
	if total != 1 {
		t.Errorf("Expected 1 total occurrence for weekly task, got %d", total)
	}
}

// TestBuildTaskOccurrenceMap_ProductionData simulates the exact production database data
// to verify that the occurrence map matches what we'd expect to see in the UI.
func TestBuildTaskOccurrenceMap_ProductionData(t *testing.T) {
	// Keep the production-shaped UTC fixtures deterministic across CI runners.
	originalLocation := time.Local
	est, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load production schedule timezone: %v", err)
	}
	time.Local = est
	t.Cleanup(func() { time.Local = originalLocation })

	// Week of Feb 22-28, 2026 (system timezone is EST = UTC-5)
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local)

	// DB data converted to time.Time (stored as UTC in DB)
	// 1. "dail" - daily/1, run_at=2026-02-27 04:01:00 UTC, next_run=2026-02-27 04:01:00 UTC
	dailRunAt := time.Date(2026, 2, 27, 4, 1, 0, 0, time.UTC)
	dailNextRun := time.Date(2026, 2, 27, 4, 1, 0, 0, time.UTC)

	// 2. "week" - weekly/1, run_at=2026-02-23 17:00:00 UTC, next_run=2026-03-02 17:00:00 UTC
	weekRunAt := time.Date(2026, 2, 23, 17, 0, 0, 0, time.UTC)
	weekNextRun := time.Date(2026, 3, 2, 17, 0, 0, 0, time.UTC)

	// 3. "one" - once/1, run_at=2026-02-24 04:30:00 UTC, next_run=nil (already ran)
	oneRunAt := time.Date(2026, 2, 24, 4, 30, 0, 0, time.UTC)

	// 4. "Run Tests" - hours/1, run_at=2026-02-27 02:05:00 UTC, next_run=2026-02-27 02:05:00 UTC
	rtRunAt := time.Date(2026, 2, 27, 2, 5, 0, 0, time.UTC)
	rtNextRun := time.Date(2026, 2, 27, 2, 5, 0, 0, time.UTC)

	// 5. "Interval" - daily/2, run_at=2026-02-26 02:26:00 UTC, next_run=2026-02-28 02:26:00 UTC
	intRunAt := time.Date(2026, 2, 26, 2, 26, 0, 0, time.UTC)
	intNextRun := time.Date(2026, 2, 28, 2, 26, 0, 0, time.UTC)

	tasks := []persistence.TaskWithSchedule{
		{
			Task:     models.Task{ID: "t1", ProjectID: "p1", Title: "dail"},
			Schedule: &models.Schedule{ID: "s1", TaskID: "t1", RunAt: dailRunAt, NextRun: &dailNextRun, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true},
		},
		{
			Task:     models.Task{ID: "t2", ProjectID: "p1", Title: "week"},
			Schedule: &models.Schedule{ID: "s2", TaskID: "t2", RunAt: weekRunAt, NextRun: &weekNextRun, RepeatType: models.RepeatWeekly, RepeatInterval: 1, Enabled: true},
		},
		{
			Task:     models.Task{ID: "t3", ProjectID: "p1", Title: "one"},
			Schedule: &models.Schedule{ID: "s3", TaskID: "t3", RunAt: oneRunAt, NextRun: nil, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true},
		},
		{
			Task:     models.Task{ID: "t4", ProjectID: "p1", Title: "Run Tests"},
			Schedule: &models.Schedule{ID: "s4", TaskID: "t4", RunAt: rtRunAt, NextRun: &rtNextRun, RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true},
		},
		{
			Task:     models.Task{ID: "t5", ProjectID: "p1", Title: "Interval"},
			Schedule: &models.Schedule{ID: "s5", TaskID: "t5", RunAt: intRunAt, NextRun: &intNextRun, RepeatType: models.RepeatDaily, RepeatInterval: 2, Enabled: true},
		},
	}

	occurrenceMap := buildTaskOccurrenceMap(tasks, startOfWeek)

	// Log all generated keys for debugging
	t.Log("=== All occurrence map entries ===")
	for _, day := range []int{22, 23, 24, 25, 26, 27, 28} {
		for hour := 0; hour < 24; hour++ {
			key := fmt.Sprintf("2026-02-%02d-%02d", day, hour)
			if occs, ok := occurrenceMap[key]; ok {
				for _, occ := range occs {
					dayTime := time.Date(2026, 2, day, 0, 0, 0, 0, time.Local)
					t.Logf("  %s %s hour=%d: %s at %s",
						dayTime.Weekday().String()[:3],
						key, hour,
						occ.Task.Task.Title,
						occ.OccurrenceTime.Format("3:04 PM"))
				}
			}
		}
	}

	// Expected for local time (EST = UTC-5):
	// "dail" run_at=Feb 27 04:01 UTC = Feb 26 11:01 PM EST → Thu–Sat at 11 PM
	// "week" next_run=Mar 2 17:00 UTC = Mar 2 12:00 PM EST → rewind to Feb 23 12 PM (Mon)
	// "one" run_at=Feb 24 04:30 UTC = Feb 23 11:30 PM EST → Mon at 11 PM
	// "Run Tests" next_run=Feb 27 02:05 UTC = Feb 26 9:05 PM EST → sub-daily from Thu 9 PM
	// "Interval" next_run=Feb 28 02:26 UTC = Feb 27 9:26 PM EST → Wed/Fri at 9 PM

	// Check "week" is on the correct day
	weekLocalTime := weekNextRun.Local() // Mar 2 local
	// Rewind by 7 days should give Feb 23 local
	weekExpectedLocal := weekLocalTime.AddDate(0, 0, -7)
	weekKey := fmt.Sprintf("%s-%02d", weekExpectedLocal.Format("2006-01-02"), weekExpectedLocal.Hour())
	if occs := occurrenceMap[weekKey]; len(occs) == 0 {
		t.Errorf("WEEK: expected occurrence at %s, but found none", weekKey)
	} else {
		found := false
		for _, occ := range occs {
			if occ.Task.Task.Title == "week" {
				found = true
				t.Logf("WEEK: found at %s (%s)", weekKey, occ.OccurrenceTime.Format("Mon Jan 2 3:04 PM"))
			}
		}
		if !found {
			t.Errorf("WEEK: key %s exists but doesn't contain 'week' task", weekKey)
		}
	}

	// Check "dail" has 3 occurrences (from Thursday onward at 11 PM)
	dailLocal := dailRunAt.Local()
	dailCount := 0
	for day := 22; day <= 28; day++ {
		dayTime := time.Date(2026, 2, day, dailLocal.Hour(), 0, 0, 0, time.Local)
		key := fmt.Sprintf("%s-%02d", dayTime.Format("2006-01-02"), dayTime.Hour())
		for _, occ := range occurrenceMap[key] {
			if occ.Task.Task.Title == "dail" {
				dailCount++
			}
		}
	}
	if dailCount != 3 {
		t.Errorf("DAIL: expected 3 daily occurrences, got %d", dailCount)
	}

	// Check "one" appears once at its RunAt time
	oneLocal := oneRunAt.Local()
	oneKey := fmt.Sprintf("%s-%02d", oneLocal.Format("2006-01-02"), oneLocal.Hour())
	oneFound := false
	for _, occ := range occurrenceMap[oneKey] {
		if occ.Task.Task.Title == "one" {
			oneFound = true
		}
	}
	if !oneFound {
		t.Errorf("ONE: expected occurrence at %s, but not found", oneKey)
	}

	// Check "Run Tests" has entries on Fri and Sat (sub-daily from Thu 9 PM)
	rtLocal := rtNextRun.Local()
	t.Logf("Run Tests refTime local: %s", rtLocal.Format("Mon Jan 2 3:04 PM"))
	rtFriCount := 0
	rtSatCount := 0
	rtThuCount := 0
	for hour := 0; hour < 24; hour++ {
		// Thu Feb 26
		thuKey := fmt.Sprintf("2026-02-26-%02d", hour)
		for _, occ := range occurrenceMap[thuKey] {
			if occ.Task.Task.Title == "Run Tests" {
				rtThuCount++
			}
		}
		// Fri Feb 27
		friKey := fmt.Sprintf("2026-02-27-%02d", hour)
		for _, occ := range occurrenceMap[friKey] {
			if occ.Task.Task.Title == "Run Tests" {
				rtFriCount++
			}
		}
		// Sat Feb 28
		satKey := fmt.Sprintf("2026-02-28-%02d", hour)
		for _, occ := range occurrenceMap[satKey] {
			if occ.Task.Task.Title == "Run Tests" {
				rtSatCount++
			}
		}
	}
	t.Logf("Run Tests: Thu=%d, Fri=%d, Sat=%d entries", rtThuCount, rtFriCount, rtSatCount)

	// Check "Interval" has 2 occurrences (every 2 days from Wednesday)
	intCount := 0
	for day := 22; day <= 28; day++ {
		for hour := 0; hour < 24; hour++ {
			key := fmt.Sprintf("2026-02-%02d-%02d", day, hour)
			for _, occ := range occurrenceMap[key] {
				if occ.Task.Task.Title == "Interval" {
					intCount++
					dayTime := time.Date(2026, 2, day, 0, 0, 0, 0, time.Local)
					t.Logf("INTERVAL: found on %s hour=%d", dayTime.Weekday().String()[:3], hour)
				}
			}
		}
	}
	if intCount != 2 {
		t.Errorf("INTERVAL: expected 2 occurrences (every 2 days), got %d", intCount)
	}
}

// TestBuildTaskOccurrenceMap_SubDailyWithLastRun verifies that a sub-daily schedule
// that has been active (LastRun is set) shows entries from RunAt, including
// eligible hours before NextRun but excluding days before the schedule started.
func TestBuildTaskOccurrenceMap_SubDailyWithLastRun(t *testing.T) {
	// Week of Feb 22-28, 2026
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local)

	// Hourly schedule that has been running — RunAt is when it was originally created,
	// NextRun is somewhere mid-week, LastRun is set (schedule has been active)
	runAt := time.Date(2026, 2, 24, 10, 0, 0, 0, time.UTC)   // Originally created Tue
	nextRun := time.Date(2026, 2, 26, 15, 0, 0, 0, time.UTC) // NextRun is Thu afternoon
	lastRun := time.Date(2026, 2, 26, 14, 0, 0, 0, time.UTC) // Last ran Thu 2 PM

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "hourly1",
			ProjectID: "project1",
			Title:     "Hourly Active Task",
		},
		Schedule: &models.Schedule{
			ID:             "s1",
			TaskID:         "hourly1",
			RunAt:          runAt,
			NextRun:        &nextRun,
			LastRun:        &lastRun,
			RepeatType:     models.RepeatHours,
			RepeatInterval: 1,
			Enabled:        true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	// LastRun must not create occurrences before the Tuesday start.
	sunCount := 0
	monCount := 0
	thuCount := 0
	satCount := 0

	for hour := 0; hour < 24; hour++ {
		sunKey := fmt.Sprintf("2026-02-22-%02d", hour)
		monKey := fmt.Sprintf("2026-02-23-%02d", hour)
		thuKey := fmt.Sprintf("2026-02-26-%02d", hour)
		satKey := fmt.Sprintf("2026-02-28-%02d", hour)

		for _, occ := range occurrenceMap[sunKey] {
			if occ.Task.Task.Title == "Hourly Active Task" {
				sunCount++
			}
		}
		for _, occ := range occurrenceMap[monKey] {
			if occ.Task.Task.Title == "Hourly Active Task" {
				monCount++
			}
		}
		for _, occ := range occurrenceMap[thuKey] {
			if occ.Task.Task.Title == "Hourly Active Task" {
				thuCount++
			}
		}
		for _, occ := range occurrenceMap[satKey] {
			if occ.Task.Task.Title == "Hourly Active Task" {
				satCount++
			}
		}
	}

	if sunCount != 0 {
		t.Errorf("Sun: expected no entries before RunAt, got %d", sunCount)
	}
	if monCount != 0 {
		t.Errorf("Mon: expected no entries before RunAt, got %d", monCount)
	}
	if thuCount != 24 {
		t.Errorf("Thu: expected 24 hourly entries, got %d", thuCount)
	}
	if satCount != 24 {
		t.Errorf("Sat: expected 24 hourly entries, got %d", satCount)
	}
}

// TestBuildTaskOccurrenceMap_SubDailyWithoutLastRun verifies that a NEW sub-daily schedule
// (no LastRun) shows entries starting from RunAt, not from the beginning of the week.
func TestBuildTaskOccurrenceMap_SubDailyWithoutLastRun(t *testing.T) {
	// Week of Feb 22-28, 2026
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local)

	// New hourly schedule created on Thu — no LastRun yet
	runAt := time.Date(2026, 2, 26, 21, 5, 0, 0, time.Local) // Thu 9:05 PM local
	runAtUTC := runAt.UTC()
	nextRun := runAtUTC

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "hourly2",
			ProjectID: "project1",
			Title:     "New Hourly Task",
		},
		Schedule: &models.Schedule{
			ID:             "s2",
			TaskID:         "hourly2",
			RunAt:          runAtUTC,
			NextRun:        &nextRun,
			LastRun:        nil, // Never ran yet
			RepeatType:     models.RepeatHours,
			RepeatInterval: 1,
			Enabled:        true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	// Without LastRun, entries should start from RunAt (Thu 9 PM), not from start of week
	sunCount := 0
	wedCount := 0
	thuCount := 0
	friCount := 0

	for hour := 0; hour < 24; hour++ {
		sunKey := fmt.Sprintf("2026-02-22-%02d", hour)
		wedKey := fmt.Sprintf("2026-02-25-%02d", hour)
		thuKey := fmt.Sprintf("2026-02-26-%02d", hour)
		friKey := fmt.Sprintf("2026-02-27-%02d", hour)

		for _, occ := range occurrenceMap[sunKey] {
			if occ.Task.Task.Title == "New Hourly Task" {
				sunCount++
			}
		}
		for _, occ := range occurrenceMap[wedKey] {
			if occ.Task.Task.Title == "New Hourly Task" {
				wedCount++
			}
		}
		for _, occ := range occurrenceMap[thuKey] {
			if occ.Task.Task.Title == "New Hourly Task" {
				thuCount++
			}
		}
		for _, occ := range occurrenceMap[friKey] {
			if occ.Task.Task.Title == "New Hourly Task" {
				friCount++
			}
		}
	}

	// Sun-Wed should have NO entries (before RunAt)
	if sunCount != 0 {
		t.Errorf("Sun: expected 0 entries before RunAt, got %d", sunCount)
	}
	if wedCount != 0 {
		t.Errorf("Wed: expected 0 entries before RunAt, got %d", wedCount)
	}

	// Thu should have entries only from 9 PM onwards (hours 21, 22, 23 = 3 entries)
	if thuCount != 3 {
		t.Errorf("Thu: expected 3 entries (9-11 PM), got %d", thuCount)
	}

	// Fri should have all 24 hours
	if friCount != 24 {
		t.Errorf("Fri: expected 24 entries, got %d", friCount)
	}
}

// TestBuildTaskOccurrenceMap_SubDailyEveryTwoHours verifies that a task scheduled
// every 2 hours only shows cards at the correct 2-hour intervals, not every hour.
// This was a bug where "every 2 hours" tasks appeared in every hour slot.
func TestBuildTaskOccurrenceMap_SubDailyEveryTwoHours(t *testing.T) {
	// Week of Feb 22-28, 2026
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local)

	// Task runs every 2 hours, starting at 9 AM local. Schedule has been active.
	runAt := time.Date(2026, 2, 23, 9, 0, 0, 0, time.Local)
	runAtUTC := runAt.UTC()
	nextRun := time.Date(2026, 2, 26, 11, 0, 0, 0, time.Local)
	nextRunUTC := nextRun.UTC()
	lastRun := time.Date(2026, 2, 26, 9, 0, 0, 0, time.Local)
	lastRunUTC := lastRun.UTC()

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "every2h",
			ProjectID: "project1",
			Title:     "Every 2 Hours Task",
		},
		Schedule: &models.Schedule{
			ID:             "s1",
			TaskID:         "every2h",
			RunAt:          runAtUTC,
			NextRun:        &nextRunUTC,
			LastRun:        &lastRunUTC,
			RepeatType:     models.RepeatHours,
			RepeatInterval: 2,
			Enabled:        true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	// Sunday precedes RunAt, even though LastRun is set.
	sunCount := 0
	for hour := 0; hour < 24; hour++ {
		sunKey := fmt.Sprintf("2026-02-22-%02d", hour)
		for _, occ := range occurrenceMap[sunKey] {
			if occ.Task.Task.Title == "Every 2 Hours Task" {
				sunCount++
			}
		}
	}

	if sunCount != 0 {
		t.Errorf("Sun: expected no entries before RunAt, got %d", sunCount)
	}

	// Also check another day
	wedCount := 0
	for hour := 0; hour < 24; hour++ {
		wedKey := fmt.Sprintf("2026-02-25-%02d", hour)
		for _, occ := range occurrenceMap[wedKey] {
			if occ.Task.Task.Title == "Every 2 Hours Task" {
				wedCount++
			}
		}
	}

	if wedCount != 12 {
		t.Errorf("Wed: expected 12 entries (every 2 hours), got %d", wedCount)
	}

	// Monday has 8 entries from 9 AM; Tuesday–Saturday each have 12.
	totalCount := 0
	for _, occs := range occurrenceMap {
		for _, occ := range occs {
			if occ.Task.Task.Title == "Every 2 Hours Task" {
				totalCount++
			}
		}
	}
	if totalCount != 68 {
		t.Errorf("Total: expected 68 entries from RunAt onward, got %d", totalCount)
	}
}

// TestBuildTaskOccurrenceMap_SubDailyEveryThreeHoursNewSchedule verifies that a NEW
// every-3-hours task (no LastRun) shows correctly from RunAt with proper interval spacing.
func TestBuildTaskOccurrenceMap_SubDailyEveryThreeHoursNewSchedule(t *testing.T) {
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local)

	// New schedule: every 3 hours starting at 6 PM local on Thursday
	runAt := time.Date(2026, 2, 26, 18, 0, 0, 0, time.Local)
	runAtUTC := runAt.UTC()
	nextRun := runAtUTC

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "every3h",
			ProjectID: "project1",
			Title:     "Every 3 Hours Task",
		},
		Schedule: &models.Schedule{
			ID:             "s1",
			TaskID:         "every3h",
			RunAt:          runAtUTC,
			NextRun:        &nextRun,
			LastRun:        nil, // New schedule
			RepeatType:     models.RepeatHours,
			RepeatInterval: 3,
			Enabled:        true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	// Valid hours with anchor 18 and interval 3: 0, 3, 6, 9, 12, 15, 18, 21
	// Thu (Feb 26): from 18 onwards → 18, 21 = 2 entries
	thuCount := 0
	for hour := 0; hour < 24; hour++ {
		thuKey := fmt.Sprintf("2026-02-26-%02d", hour)
		for _, occ := range occurrenceMap[thuKey] {
			if occ.Task.Task.Title == "Every 3 Hours Task" {
				thuCount++
			}
		}
	}
	if thuCount != 2 {
		t.Errorf("Thu: expected 2 entries (18, 21), got %d", thuCount)
	}

	// Fri (Feb 27): full day → 0, 3, 6, 9, 12, 15, 18, 21 = 8 entries
	friCount := 0
	for hour := 0; hour < 24; hour++ {
		friKey := fmt.Sprintf("2026-02-27-%02d", hour)
		for _, occ := range occurrenceMap[friKey] {
			if occ.Task.Task.Title == "Every 3 Hours Task" {
				friCount++
			}
		}
	}
	if friCount != 8 {
		t.Errorf("Fri: expected 8 entries (every 3 hours), got %d", friCount)
	}

	// Days before Thu should have 0 entries
	wedCount := 0
	for hour := 0; hour < 24; hour++ {
		wedKey := fmt.Sprintf("2026-02-25-%02d", hour)
		for _, occ := range occurrenceMap[wedKey] {
			if occ.Task.Task.Title == "Every 3 Hours Task" {
				wedCount++
			}
		}
	}
	if wedCount != 0 {
		t.Errorf("Wed: expected 0 entries (before RunAt), got %d", wedCount)
	}
}

func TestBuildTaskOccurrenceMap_CalendarDSTGap(t *testing.T) {
	previousLocal := time.Local
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	time.Local = loc
	t.Cleanup(func() { time.Local = previousLocal })
	for _, repeat := range []models.RepeatType{models.RepeatDaily, models.RepeatWeekly} {
		for _, advanced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/advanced=%t", repeat, advanced), func(t *testing.T) {
				anchor := time.Date(2026, 3, 1, 2, 30, 0, 0, loc)
				nextRun := anchor.UTC()
				if advanced {
					nextRun = time.Date(2026, 3, 22, 2, 30, 0, 0, loc).UTC()
				}
				schedule := &models.Schedule{RunAt: anchor.UTC(), NextRun: &nextRun, RepeatType: repeat, RepeatInterval: 1, Enabled: true}
				for _, weekDay := range []int{1, 8, 15} {
					week := time.Date(2026, 3, weekDay, 0, 0, 0, 0, loc)
					got := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{{Schedule: schedule}}, week)
					count := 7
					if repeat == models.RepeatWeekly {
						count = 1
					}
					if len(got) != count {
						t.Fatalf("week %s: got %d cells, want %d", week, len(got), count)
					}
					for day := weekDay; day < weekDay+count; day++ {
						hour := 2
						if day == 8 {
							hour = 3
						}
						want := time.Date(2026, 3, day, hour, 30, 0, 0, loc)
						entries := got[localKey(want)]
						if len(entries) != 1 || !entries[0].OccurrenceTime.Equal(want) {
							t.Errorf("want %s, got %#v", want, entries)
						}
					}
				}
			})
		}
	}
}

func TestBuildTaskOccurrenceMap_SubDailyElapsedIntervals(t *testing.T) {
	originalLocation := time.Local
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	time.Local = loc
	t.Cleanup(func() { time.Local = originalLocation })
	for _, date := range []struct {
		month time.Month
		day   int
	}{{time.September, 27}, {time.March, 8}, {time.November, 1}} {
		week := time.Date(2026, date.month, date.day, 0, 0, 0, 0, loc)
		for _, timing := range []struct {
			repeat    models.RepeatType
			unit      time.Duration
			intervals []int
		}{
			{models.RepeatSeconds, time.Second, []int{1, 365}},
			{models.RepeatMinutes, time.Minute, []int{5, 90, 365}},
			{models.RepeatHours, time.Hour, []int{1, 5, 25, 365}},
		} {
			for _, n := range timing.intervals {
				t.Run(fmt.Sprintf("%s/%s/%d", week.Format("2006-01-02"), timing.repeat, n), func(t *testing.T) {
					// Start before the visible week with nonzero minutes and seconds.
					anchor := week.AddDate(0, 0, -2).Add(9*time.Hour + 17*time.Minute + 13*time.Second)
					schedule := &models.Schedule{RunAt: anchor.UTC(), RepeatType: timing.repeat, RepeatInterval: n, Enabled: true}
					got := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{{Schedule: schedule}}, week)
					// Independently enumerate real runs and retain the first in each
					// calendar cell, including midnight and DST transitions.
					want := make(map[string]time.Time)
					for run := anchor; run.Before(week.AddDate(0, 0, 7)); run = run.Add(time.Duration(n) * timing.unit) {
						if run.Before(week) {
							continue
						}
						key := localKey(run)
						if _, exists := want[key]; !exists {
							want[key] = run
						}
					}
					if len(got) != len(want) {
						t.Fatalf("got %d cells, want %d", len(got), len(want))
					}
					for key, run := range want {
						entries := got[key]
						if len(entries) != 1 || !entries[0].OccurrenceTime.Equal(run) {
							t.Errorf("%s: got %#v, want first run %s", key, entries, run)
						}
					}
				})
			}
		}
	}
}

// TestBuildTaskOccurrenceMap_ExcludesTasksWithoutSchedule verifies that tasks returned
// by ListWithSchedulesByProject with category='scheduled' but no schedule entry (Schedule == nil)
// are excluded from the occurrence map. This is critical for drag-and-drop: only tasks
// with schedule configuration should appear as draggable cards.
func TestBuildTaskOccurrenceMap_ExcludesTasksWithoutSchedule(t *testing.T) {
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local)

	// Task with schedule (should appear)
	runAt := time.Date(2026, 2, 25, 14, 0, 0, 0, time.Local)
	runAtUTC := runAt.UTC()

	// Task WITHOUT schedule (category='scheduled' but no schedule entry — should be excluded)
	tasks := []persistence.TaskWithSchedule{
		{
			Task: models.Task{
				ID:        "task-with-schedule",
				ProjectID: "project1",
				Title:     "Scheduled Task",
				Category:  models.CategoryScheduled,
			},
			Schedule: &models.Schedule{
				ID:         "schedule1",
				TaskID:     "task-with-schedule",
				RunAt:      runAtUTC,
				NextRun:    &runAtUTC,
				RepeatType: models.RepeatOnce,
				Enabled:    true,
			},
		},
		{
			Task: models.Task{
				ID:        "task-no-schedule",
				ProjectID: "project1",
				Title:     "No Schedule Task",
				Category:  models.CategoryScheduled,
			},
			Schedule: nil, // No schedule entry
		},
	}

	occurrenceMap := buildTaskOccurrenceMap(tasks, startOfWeek)

	// Only the scheduled task should appear
	totalOccurrences := 0
	for _, occs := range occurrenceMap {
		for _, occ := range occs {
			totalOccurrences++
			if occ.Task.Task.ID == "task-no-schedule" {
				t.Errorf("Task without schedule should not appear in occurrence map")
			}
		}
	}

	if totalOccurrences != 1 {
		t.Errorf("Expected exactly 1 occurrence (scheduled task only), got %d", totalOccurrences)
	}
}

// TestGetScheduleID_EdgeCases verifies the getScheduleID helper returns correct values.
func TestGetScheduleID_EdgeCases(t *testing.T) {
	// Task with schedule
	withSchedule := persistence.TaskWithSchedule{
		Task: models.Task{ID: "t1"},
		Schedule: &models.Schedule{
			ID:     "sched-123",
			TaskID: "t1",
		},
	}
	if got := getScheduleID(withSchedule); got != "sched-123" {
		t.Errorf("getScheduleID with schedule: expected 'sched-123', got '%s'", got)
	}

	// Task without schedule
	withoutSchedule := persistence.TaskWithSchedule{
		Task:     models.Task{ID: "t2"},
		Schedule: nil,
	}
	if got := getScheduleID(withoutSchedule); got != "" {
		t.Errorf("getScheduleID without schedule: expected '', got '%s'", got)
	}
}

// TestBuildTaskOccurrenceMap_RepeatOnceExecuted verifies that a RepeatOnce task
// that has already executed (NextRun = nil) still appears on the calendar at its
// RunAt time and has valid schedule data for drag-and-drop.
func TestBuildTaskOccurrenceMap_RepeatOnceExecuted(t *testing.T) {
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local)

	// RepeatOnce task that has already executed — NextRun is nil
	runAt := time.Date(2026, 2, 24, 10, 0, 0, 0, time.Local)
	runAtUTC := runAt.UTC()
	lastRun := runAtUTC
	scheduleID := "sched-once-executed"

	task := persistence.TaskWithSchedule{
		Task: models.Task{
			ID:        "once-executed",
			ProjectID: "project1",
			Title:     "Executed Once Task",
		},
		Schedule: &models.Schedule{
			ID:         scheduleID,
			TaskID:     "once-executed",
			RunAt:      runAtUTC,
			NextRun:    nil, // Already executed
			LastRun:    &lastRun,
			RepeatType: models.RepeatOnce,
			Enabled:    true,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)

	// Should appear at RunAt time (falls back to RunAt when NextRun is nil)
	key := localKey(runAtUTC)
	occurrences := occurrenceMap[key]

	if len(occurrences) != 1 {
		t.Errorf("Expected 1 occurrence for executed RepeatOnce task at %s, got %d", key, len(occurrences))
		for k, v := range occurrenceMap {
			t.Logf("Found: %s (%d items)", k, len(v))
		}
		return
	}

	// Verify the occurrence has a valid schedule ID for drag-and-drop
	occ := occurrences[0]
	if getScheduleID(occ.Task) != scheduleID {
		t.Errorf("Expected schedule ID '%s', got '%s'", scheduleID, getScheduleID(occ.Task))
	}
}

// TestBuildTaskOccurrenceMap_MixedScheduleTypes verifies that a mix of RepeatOnce,
// recurring, and sub-daily tasks all have valid schedule data for drag-and-drop,
// and that tasks without schedules are excluded.
func TestBuildTaskOccurrenceMap_MixedScheduleTypes(t *testing.T) {
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local)

	onceRunAt := time.Date(2026, 2, 23, 9, 0, 0, 0, time.Local).UTC()
	dailyRunAt := time.Date(2026, 2, 22, 14, 0, 0, 0, time.Local).UTC()
	hourlyRunAt := time.Date(2026, 2, 24, 10, 0, 0, 0, time.Local).UTC()
	lastRun := hourlyRunAt

	tasks := []persistence.TaskWithSchedule{
		{
			Task:     models.Task{ID: "t-once", ProjectID: "p1", Title: "Once"},
			Schedule: &models.Schedule{ID: "s1", TaskID: "t-once", RunAt: onceRunAt, NextRun: &onceRunAt, RepeatType: models.RepeatOnce, Enabled: true},
		},
		{
			Task:     models.Task{ID: "t-daily", ProjectID: "p1", Title: "Daily"},
			Schedule: &models.Schedule{ID: "s2", TaskID: "t-daily", RunAt: dailyRunAt, NextRun: &dailyRunAt, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true},
		},
		{
			Task:     models.Task{ID: "t-hourly", ProjectID: "p1", Title: "Hourly"},
			Schedule: &models.Schedule{ID: "s3", TaskID: "t-hourly", RunAt: hourlyRunAt, NextRun: &hourlyRunAt, LastRun: &lastRun, RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true},
		},
		{
			Task:     models.Task{ID: "t-none", ProjectID: "p1", Title: "No Schedule", Category: models.CategoryScheduled},
			Schedule: nil, // No schedule - should be excluded
		},
	}

	occurrenceMap := buildTaskOccurrenceMap(tasks, startOfWeek)

	// Verify all occurrences have valid schedule data
	scheduledTasks := map[string]bool{"t-once": false, "t-daily": false, "t-hourly": false}
	for _, occs := range occurrenceMap {
		for _, occ := range occs {
			taskID := occ.Task.Task.ID
			if taskID == "t-none" {
				t.Error("Task without schedule should not appear in occurrence map")
			}
			if getScheduleID(occ.Task) == "" {
				t.Errorf("Task %s has empty schedule ID in occurrence map", taskID)
			}
			scheduledTasks[taskID] = true
		}
	}

	// Verify all scheduled tasks have at least one occurrence
	for taskID, found := range scheduledTasks {
		if !found {
			t.Errorf("Scheduled task %s not found in occurrence map", taskID)
		}
	}
}

func TestScheduleContent_RunAtFieldClickablePickerAffordance(t *testing.T) {
	currentProject := &models.Project{ID: "project-1", Name: "Project 1"}

	var buf bytes.Buffer
	err := ScheduleContent(currentProject, nil, 0, nil, nil).Render(context.Background(), &buf)
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}

	output := buf.String()
	for _, want := range []string{`data-schedule-datetime`, `data-run-at-picker`, `popover="manual"`, `aria-label="Choose date and time"`, `data-time-column="hour"`, `data-time-column="minute"`, `data-time-column="period"`, `data-today`} {
		if !strings.Contains(output, want) {
			t.Errorf("missing custom picker markup %s", want)
		}
	}
	if strings.Contains(output, "showPicker") {
		t.Fatal("schedule editor must not open a native picker")
	}
}

func TestScheduleContent_FullHeightTimelineUsesInnerFlexChain(t *testing.T) {
	currentProject := &models.Project{ID: "project-1", Name: "Project 1"}

	var buf bytes.Buffer
	if err := ScheduleContent(currentProject, nil, 0, nil, nil).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render schedule content: %v", err)
	}

	output := buf.String()
	timelineStart := strings.Index(output, `id="schedule-timeline-container"`)
	if timelineStart < 0 {
		t.Fatal("expected schedule timeline container")
	}
	timelineEnd := strings.Index(output[timelineStart:], ">")
	if timelineEnd < 0 {
		t.Fatal("expected schedule timeline opening tag")
	}
	timelineTag := output[timelineStart : timelineStart+timelineEnd]
	for _, required := range []string{"flex flex-1 flex-col", "min-h-0", "overflow-y-auto"} {
		if !strings.Contains(timelineTag, required) {
			t.Fatalf("schedule timeline must retain %q in its opening tag, got %s", required, timelineTag)
		}
	}

	wrapperStart := strings.Index(output[timelineStart:], `class="min-w-[800px]`)
	if wrapperStart < 0 {
		t.Fatal("expected schedule timeline width wrapper")
	}
	wrapperStart += timelineStart
	wrapperEnd := strings.Index(output[wrapperStart:], ">")
	if wrapperEnd < 0 {
		t.Fatal("expected schedule timeline wrapper opening tag")
	}
	wrapperTag := output[wrapperStart : wrapperStart+wrapperEnd]
	for _, required := range []string{"flex-1", "flex", "flex-col", "min-h-0"} {
		if !strings.Contains(wrapperTag, required) {
			t.Fatalf("schedule timeline wrapper must contain %q, got %s", required, wrapperTag)
		}
	}

	relativeStart := strings.Index(output[wrapperStart:], `class="relative`)
	if relativeStart < 0 {
		t.Fatal("expected schedule timeline grid body")
	}
	relativeStart += wrapperStart
	relativeEnd := strings.Index(output[relativeStart:], ">")
	if relativeEnd < 0 {
		t.Fatal("expected schedule timeline grid body opening tag")
	}
	relativeTag := output[relativeStart : relativeStart+relativeEnd]
	for _, required := range []string{"flex-1", "flex", "flex-col", "min-h-0"} {
		if !strings.Contains(relativeTag, required) {
			t.Fatalf("schedule timeline grid body must contain %q, got %s", required, relativeTag)
		}
	}

	if got, want := strings.Count(output, "flex-1 schedule-grid-row"), len(getTimeSlots()); got != want {
		t.Fatalf("schedule hour rows with flex growth = %d, want %d", got, want)
	}
}

// TestScheduleContent_ConsistentBorderStyling verifies that the schedule calendar
// grid uses explicit schedule border tokens and a deterministic dash pattern.
func TestScheduleContent_ConsistentBorderStyling(t *testing.T) {
	currentProject := &models.Project{ID: "project-1", Name: "Project 1"}

	var buf bytes.Buffer
	err := ScheduleContent(currentProject, nil, 0, nil, nil).Render(context.Background(), &buf)
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}

	output := buf.String()

	if !strings.Contains(output, `var(--ov-schedule-grid-border)`) {
		t.Fatal("expected schedule grid to use explicit --ov-schedule-grid-border token")
	}

	if !strings.Contains(output, `var(--ov-schedule-timeline-dash)`) {
		t.Fatal("expected timeline to use explicit --ov-schedule-timeline-dash token")
	}
	if strings.Contains(output, `border-top: 2px dashed`) {
		t.Fatal("timeline should not rely on browser-default dashed border rendering")
	}
	if !strings.Contains(output, `zone.style.outline = '2px solid var(--ov-schedule-drop-valid-outline`) {
		t.Fatal("valid task drop feedback must preserve main’s solid outline")
	}
}

// TestBuildTaskOccurrenceMap_DisabledScheduleIncluded verifies that disabled
// schedules are included in the occurrence map (displayed as paused, not hidden).
func TestBuildTaskOccurrenceMap_DisabledScheduleIncluded(t *testing.T) {
	startOfWeek := time.Date(2026, 2, 22, 0, 0, 0, 0, time.Local) // Sunday

	runAt := time.Date(2026, 2, 25, 14, 0, 0, 0, time.Local).UTC() // Wednesday 14:00
	task := persistence.TaskWithSchedule{
		Task: models.Task{ID: "disabled-task", ProjectID: "p1", Title: "Paused Task"},
		Schedule: &models.Schedule{
			ID:             "s-disabled",
			TaskID:         "disabled-task",
			RunAt:          runAt,
			NextRun:        &runAt,
			RepeatType:     models.RepeatOnce,
			RepeatInterval: 1,
			Enabled:        false,
		},
	}

	occurrenceMap := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{task}, startOfWeek)
	key := localKey(runAt)
	if len(occurrenceMap[key]) != 1 {
		t.Errorf("disabled schedule must appear in occurrence map at %s, got %d items", key, len(occurrenceMap[key]))
	}
}

// TestScheduleContent_DisabledScheduleRenderedWithGreyedStyle renders the
// schedule page for a week containing a disabled schedule and asserts that the
// card stays visibly paused while remaining selectable and draggable.
func TestScheduleContent_DisabledScheduleRenderedWithGreyedStyle(t *testing.T) {
	// Compute a task that falls on Wednesday of the NEXT week so it is always
	// in the rendered range regardless of which day of the week the test runs.
	// Mirror getStartOfWeek(1) exactly: rewind to this week's Sunday, then add 7 days.
	// Going forward to find Sunday fails when today IS Sunday — it stops immediately
	// and targets this week, not next week.
	now := time.Now()
	startOfNextWeek := now
	for startOfNextWeek.Weekday() != time.Sunday {
		startOfNextWeek = startOfNextWeek.AddDate(0, 0, -1)
	}
	startOfNextWeek = time.Date(startOfNextWeek.Year(), startOfNextWeek.Month(), startOfNextWeek.Day(), 0, 0, 0, 0, startOfNextWeek.Location())
	startOfNextWeek = startOfNextWeek.AddDate(0, 0, 7)
	wednesday := startOfNextWeek.AddDate(0, 0, 3)
	wednesday = time.Date(wednesday.Year(), wednesday.Month(), wednesday.Day(), 14, 0, 0, 0, wednesday.Location())
	nextRunUTC := wednesday.UTC()

	disabledTask := persistence.TaskWithSchedule{
		Task: models.Task{ID: "paused-task", ProjectID: "p1", Title: "Paused Task"},
		Schedule: &models.Schedule{
			ID:             "s-paused",
			TaskID:         "paused-task",
			RunAt:          nextRunUTC,
			NextRun:        &nextRunUTC,
			RepeatType:     models.RepeatOnce,
			RepeatInterval: 1,
			Enabled:        false,
		},
	}

	currentProject := &models.Project{ID: "p1", Name: "P1"}
	var buf bytes.Buffer
	// weekOffset=1 targets next week where our Wednesday occurrence lives.
	err := ScheduleContent(currentProject, []persistence.TaskWithSchedule{disabledTask}, 1, nil, nil).Render(context.Background(), &buf)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	out := buf.String()

	if !strings.Contains(out, "opacity-50 cursor-grab") {
		t.Error("expected greyed draggable style for disabled schedule card")
	}
	if !strings.Contains(out, "paused") {
		t.Error("expected 'paused' text for disabled schedule card")
	}
	if !strings.Contains(out, `onclick="handleScheduleSelect(event)"`) || !strings.Contains(out, `onpointerdown="handleSchedulePointerDown(event)"`) {
		t.Error("expected disabled schedule card to support modifier selection and pointer drag")
	}
	if !strings.Contains(out, "line-through") {
		t.Error("expected line-through CSS class on disabled schedule card title")
	}
}

func TestScheduleContentClearContextDefaultsChecked(t *testing.T) {
	var buf bytes.Buffer
	if err := ScheduleContent(&models.Project{ID: "default", Name: "Default"}, nil, 0, nil, nil).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render: %v", err)
	}
	html := buf.String()
	if !strings.Contains(html, "Clear context on start") || !strings.Contains(html, `name="clear_context_on_start" value="true" class="checkbox" checked`) {
		t.Fatal("new scheduled task form must default clear context to checked")
	}
}

func TestScheduleContentSubDailyRepeatLabels(t *testing.T) {
	for _, tc := range []struct {
		repeatType models.RepeatType
		interval   int
		want       string
	}{
		{models.RepeatSeconds, 1, "every second · 3600 runs"},
		{models.RepeatSeconds, 30, "every 30 seconds · 120 runs"},
		{models.RepeatMinutes, 1, "every minute · 60 runs"},
		{models.RepeatMinutes, 5, "every 5 minutes · 12 runs"},
		{models.RepeatHours, 1, "every hour"},
		{models.RepeatHours, 2, "every 2 hours"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			runAt := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
			tasks := []persistence.TaskWithSchedule{{
				Task: models.Task{ID: "task-1", ProjectID: "p1", Title: "Recurring task"},
				Schedule: &models.Schedule{
					ID: "sched-1", TaskID: "task-1", RunAt: runAt, NextRun: &runAt,
					RepeatType: tc.repeatType, RepeatInterval: tc.interval, Enabled: true,
				},
			}}
			var buf bytes.Buffer
			if err := ScheduleContent(&models.Project{ID: "p1"}, tasks, 0, nil, nil).Render(WithScheduleToday(context.Background(), "2026-12-21", "UTC"), &buf); err != nil {
				t.Fatalf("render schedule content: %v", err)
			}
			if !strings.Contains(buf.String(), ">"+tc.want+"</div>") {
				t.Errorf("calendar card missing recurrence label %q", tc.want)
			}
		})
	}
}

func TestScheduleViewerTimezoneAcrossWeekBoundary(t *testing.T) {
	ctx := WithScheduleToday(context.Background(), "2026-12-26", "America/Los_Angeles")
	// Sunday in Tokyo is still Saturday in Los Angeles.
	anchor := time.Date(2026, 12, 27, 0, 15, 0, 0, time.UTC)
	for _, repeat := range []models.RepeatType{models.RepeatOnce, models.RepeatDaily, models.RepeatWeekly, models.RepeatMonthly, models.RepeatHours} {
		s := &models.Schedule{RunAt: anchor, Timezone: "Asia/Tokyo", RepeatType: repeat, RepeatInterval: 1}
		week := buildWeekData([]persistence.TaskWithSchedule{{Schedule: s}}, 0, scheduleReferenceDate(ctx))
		cards := week.TasksByDateTime["2026-12-26-16"]
		if len(cards) != 1 || !cards[0].OccurrenceTime.Equal(anchor) || scheduleCardInterval(cards[0]).StartAt > anchor.Unix() {
			t.Errorf("%s projected incorrectly: %+v", repeat, cards)
		}
	}
}

func TestCalendarDisplaysOnlyReplacementOccurrences(t *testing.T) {
	start := time.Date(2036, 1, 6, 0, 0, 0, 0, time.UTC)
	at := func(hour int) time.Time { return start.Add(time.Duration(hour) * time.Hour) }
	for _, repeat := range []models.RepeatType{models.RepeatHours, models.RepeatDaily} {
		schedule := &models.Schedule{RunAt: at(12), Timezone: "UTC", RepeatType: repeat, RepeatInterval: 1, OccurrenceMoves: map[int64]int64{at(12).Unix(): at(14).Unix(), at(36).Unix(): at(170).Unix()}}
		if repeat == models.RepeatHours {
			schedule.RepeatInterval = 6
		}
		tasks := []persistence.TaskWithSchedule{{Schedule: schedule}}
		week := buildTaskOccurrenceMap(tasks, start)
		for _, hour := range []int{12, 36} {
			if len(week[at(hour).Format("2006-01-02-15")]) != 0 {
				t.Fatalf("%s still shows original %v", repeat, at(hour))
			}
		}
		for _, hour := range []int{14, 60, 170} {
			if hour >= 168 {
				week = buildTaskOccurrenceMap(tasks, at(168))
			}
			cards := week[at(hour).Format("2006-01-02-15")]
			if len(cards) != 1 || !cards[0].OccurrenceTime.Equal(at(hour)) {
				t.Fatalf("%s missing run at %v", repeat, at(hour))
			}
		}
	}
}
