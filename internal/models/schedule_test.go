package models

import (
	"math"
	"testing"
	"time"
)

func TestSchedule_ComputeNextRun_RejectsOverflowedSubDailyIntervals(t *testing.T) {
	tests := []struct {
		name       string
		repeatType RepeatType
		unit       time.Duration
	}{
		{name: "seconds", repeatType: RepeatSeconds, unit: time.Second},
		{name: "minutes", repeatType: RepeatMinutes, unit: time.Minute},
		{name: "hours", repeatType: RepeatHours, unit: time.Hour},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overflowInterval := int(int64(math.MaxInt64)/int64(tt.unit) + 1)
			schedule := &Schedule{
				RunAt:          time.Now().UTC().Add(-time.Hour),
				RepeatType:     tt.repeatType,
				RepeatInterval: overflowInterval,
			}
			result := make(chan *time.Time, 1)
			go func() { result <- schedule.ComputeNextRun(time.Now().UTC()) }()

			select {
			case next := <-result:
				if next != nil {
					t.Fatalf("expected nil for overflowed interval %d, got %v", overflowInterval, next)
				}
			case <-time.After(100 * time.Millisecond):
				t.Fatal("ComputeNextRun did not terminate for an overflowed interval")
			}
		})
	}
}

func TestSchedule_ComputeNextRun_RejectsIntervalsOutsideBound(t *testing.T) {
	for _, interval := range []int{0, -1, 366} {
		schedule := &Schedule{RunAt: time.Now().UTC(), RepeatType: RepeatDaily, RepeatInterval: interval}
		if next := schedule.ComputeNextRun(time.Now().UTC()); next != nil {
			t.Fatalf("expected nil for invalid interval %d, got %v", interval, next)
		}
	}
}

func TestScheduleRepeatIntervalBounds(t *testing.T) {
	if err := ValidateScheduleRepeatInterval(MaxScheduleRepeatInterval); err != nil {
		t.Fatalf("largest supported interval rejected: %v", err)
	}
	if err := ValidateScheduleRepeatInterval(MaxScheduleRepeatInterval + 1); err == nil {
		t.Fatal("expected first oversized interval to be rejected")
	}
	for _, repeatType := range []RepeatType{RepeatSeconds, RepeatMinutes, RepeatHours, RepeatDaily, RepeatWeekly, RepeatMonthly} {
		runAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		schedule := &Schedule{RunAt: runAt, RepeatType: repeatType, RepeatInterval: MaxScheduleRepeatInterval}
		if next := schedule.ComputeNextRun(runAt); next == nil || !next.After(runAt) {
			t.Fatalf("largest supported interval did not recur safely for %s: %v", repeatType, next)
		}
	}
}

func TestSchedule_ComputeNextRun_Once(t *testing.T) {
	s := &Schedule{RepeatType: RepeatOnce, RepeatInterval: 1}
	now := time.Now()
	next := s.ComputeNextRun(now)
	if next != nil {
		t.Error("expected nil for one-time schedule")
	}
}

func TestSchedule_ComputeNextRun_Daily(t *testing.T) {
	s := &Schedule{
		RepeatType:     RepeatDaily,
		RepeatInterval: 1,
		RunAt:          time.Date(2026, 2, 21, 10, 0, 0, 0, time.UTC),
	}
	from := time.Date(2026, 2, 21, 10, 0, 0, 0, time.UTC)
	next := s.ComputeNextRun(from)
	if next == nil {
		t.Fatal("expected next run for daily schedule")
	}
	expected := from.Add(24 * time.Hour)
	if !next.Equal(expected) {
		t.Errorf("expected %v, got %v", expected, *next)
	}
}

func TestSchedule_ComputeNextRun_DailyInterval(t *testing.T) {
	s := &Schedule{
		RepeatType:     RepeatDaily,
		RepeatInterval: 3,
		RunAt:          time.Date(2026, 2, 21, 10, 0, 0, 0, time.UTC),
	}
	from := time.Date(2026, 2, 21, 10, 0, 0, 0, time.UTC)
	next := s.ComputeNextRun(from)
	if next == nil {
		t.Fatal("expected next run")
	}
	expected := from.Add(3 * 24 * time.Hour)
	if !next.Equal(expected) {
		t.Errorf("expected %v, got %v", expected, *next)
	}
}

func TestSchedule_ComputeNextRun_Weekly(t *testing.T) {
	s := &Schedule{
		RepeatType:     RepeatWeekly,
		RepeatInterval: 1,
		RunAt:          time.Date(2026, 2, 21, 10, 0, 0, 0, time.UTC),
	}
	from := time.Date(2026, 2, 21, 10, 0, 0, 0, time.UTC)
	next := s.ComputeNextRun(from)
	if next == nil {
		t.Fatal("expected next run for weekly schedule")
	}
	expected := from.Add(7 * 24 * time.Hour)
	if !next.Equal(expected) {
		t.Errorf("expected %v, got %v", expected, *next)
	}
}

func TestSchedule_ComputeNextRun_Monthly(t *testing.T) {
	s := &Schedule{
		RepeatType:     RepeatMonthly,
		RepeatInterval: 1,
		RunAt:          time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC),
	}
	from := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	next := s.ComputeNextRun(from)
	if next == nil {
		t.Fatal("expected next run for monthly schedule")
	}
	expected := time.Date(2026, 2, 15, 10, 0, 0, 0, time.UTC)
	if !next.Equal(expected) {
		t.Errorf("expected %v, got %v", expected, *next)
	}
}

// TestSchedule_ComputeNextRun_MonthlyMonthEnd verifies that monthly schedules
// anchored to a late-month date emit exactly one occurrence per interval without
// skipping short months, clamp to the last day of months that lack the anchor
// day, and recover the original anchor day in later months that contain it.
func TestSchedule_ComputeNextRun_MonthlyMonthEnd(t *testing.T) {
	// ComputeNextRun preserves local wall-clock time across DST transitions.
	// Pin the local zone to UTC so month-end assertions are deterministic
	// regardless of the host machine's timezone.
	restore := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = restore })

	tests := []struct {
		name     string
		runAt    time.Time
		interval int
		from     time.Time
		expected time.Time
	}{
		// January 31 across a non-leap February (2026) clamps to Feb 28.
		{
			name:     "jan31 to feb28 non-leap",
			runAt:    time.Date(2026, 1, 31, 10, 0, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2026, 1, 31, 10, 0, 0, 0, time.UTC),
			expected: time.Date(2026, 2, 28, 10, 0, 0, 0, time.UTC),
		},
		// January 31 recovers to March 31 (anchor day exists in March).
		{
			name:     "jan31 recovers to mar31",
			runAt:    time.Date(2026, 1, 31, 10, 0, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2026, 2, 28, 10, 0, 0, 0, time.UTC),
			expected: time.Date(2026, 3, 31, 10, 0, 0, 0, time.UTC),
		},
		// January 30 clamps to Feb 28 in a non-leap year.
		{
			name:     "jan30 to feb28 non-leap",
			runAt:    time.Date(2026, 1, 30, 9, 30, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2026, 1, 30, 9, 30, 0, 0, time.UTC),
			expected: time.Date(2026, 2, 28, 9, 30, 0, 0, time.UTC),
		},
		// January 30 recovers to March 30 after clamping in a non-leap February.
		{
			name:     "jan30 recovers to mar30 non-leap",
			runAt:    time.Date(2026, 1, 30, 9, 30, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2026, 2, 28, 9, 30, 0, 0, time.UTC),
			expected: time.Date(2026, 3, 30, 9, 30, 0, 0, time.UTC),
		},
		// January 29 clamps to Feb 28 in a non-leap year.
		{
			name:     "jan29 to feb28 non-leap",
			runAt:    time.Date(2026, 1, 29, 8, 0, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2026, 1, 29, 8, 0, 0, 0, time.UTC),
			expected: time.Date(2026, 2, 28, 8, 0, 0, 0, time.UTC),
		},
		// January 29 recovers to March 29 after clamping in a non-leap February.
		{
			name:     "jan29 recovers to mar29 non-leap",
			runAt:    time.Date(2026, 1, 29, 8, 0, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2026, 2, 28, 8, 0, 0, 0, time.UTC),
			expected: time.Date(2026, 3, 29, 8, 0, 0, 0, time.UTC),
		},
		// January 29 lands exactly on Feb 29 in a leap year (2028).
		{
			name:     "jan29 to feb29 leap",
			runAt:    time.Date(2028, 1, 29, 8, 0, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2028, 1, 29, 8, 0, 0, 0, time.UTC),
			expected: time.Date(2028, 2, 29, 8, 0, 0, 0, time.UTC),
		},
		// January 29 retains its anchor through leap February and into March.
		{
			name:     "jan29 leap recovers to mar29",
			runAt:    time.Date(2028, 1, 29, 8, 0, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2028, 2, 29, 8, 0, 0, 0, time.UTC),
			expected: time.Date(2028, 3, 29, 8, 0, 0, 0, time.UTC),
		},
		// January 30 clamps to Feb 29 in a leap year.
		{
			name:     "jan30 to feb29 leap",
			runAt:    time.Date(2028, 1, 30, 8, 0, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2028, 1, 30, 8, 0, 0, 0, time.UTC),
			expected: time.Date(2028, 2, 29, 8, 0, 0, 0, time.UTC),
		},
		// January 30 recovers to March 30 after clamping in a leap February.
		{
			name:     "jan30 leap recovers to mar30",
			runAt:    time.Date(2028, 1, 30, 8, 0, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2028, 2, 29, 8, 0, 0, 0, time.UTC),
			expected: time.Date(2028, 3, 30, 8, 0, 0, 0, time.UTC),
		},
		// January 31 clamps to Feb 29 in a leap year, then recovers in March.
		{
			name:     "jan31 to feb29 leap",
			runAt:    time.Date(2028, 1, 31, 8, 0, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2028, 1, 31, 8, 0, 0, 0, time.UTC),
			expected: time.Date(2028, 2, 29, 8, 0, 0, 0, time.UTC),
		},
		{
			name:     "jan31 leap recovers to mar31",
			runAt:    time.Date(2028, 1, 31, 8, 0, 0, 0, time.UTC),
			interval: 1,
			from:     time.Date(2028, 2, 29, 8, 0, 0, 0, time.UTC),
			expected: time.Date(2028, 3, 31, 8, 0, 0, 0, time.UTC),
		},
		// Interval greater than one: Jan 31 every 2 months -> Mar 31 (skips
		// clamping since March contains the anchor day).
		{
			name:     "jan31 interval2 to mar31",
			runAt:    time.Date(2026, 1, 31, 10, 0, 0, 0, time.UTC),
			interval: 2,
			from:     time.Date(2026, 1, 31, 10, 0, 0, 0, time.UTC),
			expected: time.Date(2026, 3, 31, 10, 0, 0, 0, time.UTC),
		},
		// Interval greater than one that lands on a short month: Dec 31 every 2
		// months -> Feb 28 (non-leap 2027).
		{
			name:     "dec31 interval2 to feb28",
			runAt:    time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC),
			interval: 2,
			from:     time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC),
			expected: time.Date(2027, 2, 28, 10, 0, 0, 0, time.UTC),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Schedule{
				RepeatType:     RepeatMonthly,
				RepeatInterval: tt.interval,
				RunAt:          tt.runAt,
			}
			next := s.ComputeNextRun(tt.from)
			if next == nil {
				t.Fatal("expected next run for monthly schedule")
			}
			if !next.Equal(tt.expected) {
				t.Errorf("expected %v, got %v", tt.expected, *next)
			}
			if !next.After(tt.from) {
				t.Errorf("next run %v should be after from %v", *next, tt.from)
			}
		})
	}
}

// TestSchedule_ComputeNextRun_MonthlyFullSequence walks the corrected monthly
// sequence for a Jan 31 anchor across a non-leap year, proving no target month
// is skipped and the anchor day is preserved whenever the month contains it.
func TestSchedule_ComputeNextRun_MonthlyFullSequence(t *testing.T) {
	restore := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = restore })

	s := &Schedule{
		RepeatType:     RepeatMonthly,
		RepeatInterval: 1,
		RunAt:          time.Date(2026, 1, 31, 10, 0, 0, 0, time.UTC),
	}

	// Expected occurrences, one per calendar month, from Jan 31 2026 onward.
	expected := []time.Time{
		time.Date(2026, 2, 28, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 31, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 4, 30, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 5, 31, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 30, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC),
	}

	from := s.RunAt
	for i, want := range expected {
		next := s.ComputeNextRun(from)
		if next == nil {
			t.Fatalf("step %d: expected next run, got nil", i)
		}
		if !next.Equal(want) {
			t.Fatalf("step %d: expected %v, got %v", i, want, *next)
		}
		from = *next
	}
}

func TestSchedule_ComputeNextRun_Seconds(t *testing.T) {
	s := &Schedule{
		RepeatType:     RepeatSeconds,
		RepeatInterval: 10,
		RunAt:          time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC),
	}
	from := time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC)
	next := s.ComputeNextRun(from)
	if next == nil {
		t.Fatal("expected next run for seconds schedule")
	}
	expected := from.Add(10 * time.Second)
	if !next.Equal(expected) {
		t.Errorf("expected %v, got %v", expected, *next)
	}
}

func TestSchedule_ComputeNextRun_Seconds_FarFuture(t *testing.T) {
	// Test that the fast-forward optimization works correctly for large gaps
	s := &Schedule{
		RepeatType:     RepeatSeconds,
		RepeatInterval: 5,
		RunAt:          time.Date(2026, 2, 20, 10, 0, 0, 0, time.UTC),
	}
	// 5 days later
	from := time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC)
	next := s.ComputeNextRun(from)
	if next == nil {
		t.Fatal("expected next run")
	}
	// Next should be after 'from' and within 5 seconds of it
	if !next.After(from) {
		t.Errorf("expected next run after 'from', got %v", *next)
	}
	if next.Sub(from) > 5*time.Second {
		t.Errorf("expected next run within 5s of 'from', got %v (diff=%v)", *next, next.Sub(from))
	}
}

func TestSchedule_ComputeNextRun_Minutes(t *testing.T) {
	s := &Schedule{
		RepeatType:     RepeatMinutes,
		RepeatInterval: 5,
		RunAt:          time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC),
	}
	from := time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC)
	next := s.ComputeNextRun(from)
	if next == nil {
		t.Fatal("expected next run for minutes schedule")
	}
	expected := from.Add(5 * time.Minute)
	if !next.Equal(expected) {
		t.Errorf("expected %v, got %v", expected, *next)
	}
}

func TestSchedule_ComputeNextRun_Hours(t *testing.T) {
	s := &Schedule{
		RepeatType:     RepeatHours,
		RepeatInterval: 2,
		RunAt:          time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC),
	}
	from := time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC)
	next := s.ComputeNextRun(from)
	if next == nil {
		t.Fatal("expected next run for hours schedule")
	}
	expected := from.Add(2 * time.Hour)
	if !next.Equal(expected) {
		t.Errorf("expected %v, got %v", expected, *next)
	}
}

func TestRepeatType_IsSubDaily(t *testing.T) {
	tests := []struct {
		rt       RepeatType
		expected bool
	}{
		{RepeatOnce, false},
		{RepeatSeconds, true},
		{RepeatMinutes, true},
		{RepeatHours, true},
		{RepeatDaily, false},
		{RepeatWeekly, false},
		{RepeatMonthly, false},
	}
	for _, tt := range tests {
		if got := tt.rt.IsSubDaily(); got != tt.expected {
			t.Errorf("RepeatType(%q).IsSubDaily() = %v, want %v", tt.rt, got, tt.expected)
		}
	}
}

func TestScheduleTimezoneRecurrence(t *testing.T) {
	// 9 AM New York on the day before the spring clock change.
	anchor := time.Date(2026, 3, 7, 14, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		repeat   RepeatType
		interval int
		want     string
	}{
		{RepeatDaily, 1, "2026-03-08T13:00:00Z"},
		{RepeatWeekly, 1, "2026-03-14T13:00:00Z"},
		{RepeatMonthly, 1, "2026-04-07T13:00:00Z"},
		{RepeatHours, 24, "2026-03-08T14:00:00Z"},
	} {
		s := Schedule{Timezone: "America/New_York", RunAt: anchor, RepeatType: tc.repeat, RepeatInterval: tc.interval}
		if got := s.ComputeNextRun(anchor); got == nil || got.UTC().Format(time.RFC3339) != tc.want {
			t.Errorf("%s got %v, want %s", tc.repeat, got, tc.want)
		}
	}
	if (Schedule{}).Location() != time.Local {
		t.Fatal("legacy schedules must retain server local time")
	}
}

func TestScheduleExplicitStartFiltersOnlyPendingEarlyMoves(t *testing.T) {
	start := time.Date(2040, 1, 9, 9, 0, 0, 0, time.UTC)
	now := start.AddDate(0, 0, -7)
	next := start.AddDate(0, 0, 7)
	completed := start.AddDate(0, 0, 14)
	later := start.AddDate(0, 0, 21)
	previous := Schedule{RunAt: now, Timezone: "UTC", RepeatType: RepeatDaily, RepeatInterval: 1, OccurrenceMoves: map[int64]int64{
		next.Unix():      start.Add(-time.Minute).Unix(),
		completed.Unix(): now.Add(-time.Hour).Unix(),
		later.Unix():     later.Add(time.Hour).Unix(),
	}}
	rule := Schedule{RunAt: start, Timezone: "UTC", RepeatType: RepeatWeekly, RepeatInterval: 1}
	saved := rule.WithExplicitStart(previous, now)
	if saved.NextRun == nil || !saved.NextRun.Equal(start) {
		t.Fatalf("first run %v, want %v", saved.NextRun, start)
	}
	if got := saved.ComputeNextRun(start); got == nil || !got.Equal(next) {
		t.Fatalf("original slot not restored: %v", got)
	}
	if got := saved.ComputeNextRun(next); got == nil || !got.Equal(later.Add(time.Hour)) {
		t.Fatalf("completed run repeated or later move lost: %v", got)
	}
}

func TestScheduleWithCadenceSkipsOnlyMovedOrElapsedRuns(t *testing.T) {
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	ten, eleven := nine.Add(time.Hour), nine.Add(2*time.Hour)
	s := Schedule{RunAt: nine, Timezone: "UTC", RepeatType: RepeatDaily, RepeatInterval: 1,
		NextRun: &eleven, OccurrenceMoves: map[int64]int64{nine.Unix(): eleven.Unix()}}
	for _, tc := range []struct{ now, want time.Time }{
		{nine.Add(-time.Hour), ten},
		{nine.Add(30 * time.Minute), ten},
		{ten.Add(30 * time.Minute), eleven},
	} {
		updated := s.WithCadence(RepeatHours, 1, tc.now)
		if updated.NextRun == nil || !updated.NextRun.Equal(tc.want) {
			t.Errorf("switching to hourly at %v: next run %v, want %v", tc.now, updated.NextRun, tc.want)
		}
	}
}

func TestScheduleWithCadenceKeepsDelayedRunAfterOriginalSlot(t *testing.T) {
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	three, five := nine.Add(6*time.Hour), nine.Add(8*time.Hour)
	s := Schedule{RunAt: nine.AddDate(0, 0, -1), Timezone: "UTC", RepeatType: RepeatHours, RepeatInterval: 6,
		NextRun: &three, OccurrenceMoves: map[int64]int64{nine.Unix(): five.Unix()}}
	updated := s.WithCadence(RepeatHours, 3, nine.Add(time.Hour))
	noon := nine.Add(3 * time.Hour)
	if updated.NextRun == nil || !updated.NextRun.Equal(noon) {
		t.Fatalf("next run = %v, want noon", updated.NextRun)
	}
	if next := updated.ComputeNextRun(three); next == nil || !next.Equal(five) {
		t.Fatalf("after 3 PM = %v, want delayed 5 PM run", next)
	}
}

func TestScheduleTimezoneMoveDoesNotReplayCompletedRun(t *testing.T) {
	// Today's 9 AM already ran in New York, but it's only 7 AM in LA.
	today := time.Date(2040, 1, 2, 14, 0, 0, 0, time.UTC)
	tomorrow := today.AddDate(0, 0, 1)
	moved := tomorrow.Add(2 * time.Hour)
	s := Schedule{Timezone: "America/New_York", RepeatType: RepeatDaily, RepeatInterval: 1, RunAt: today, NextRun: &moved, OccurrenceMoves: map[int64]int64{tomorrow.Unix(): moved.Unix()}}
	updated := s.WithCalendarTimezone("America/Los_Angeles", today.Add(time.Hour))
	if updated.NextRun == nil || !updated.NextRun.Equal(moved.Add(3*time.Hour)) {
		t.Fatalf("expected tomorrow at 11 AM Pacific, got %v", updated.NextRun)
	}
}

func TestScheduleIntervalTimezonePreservesMoves(t *testing.T) {
	// Today's 3 AM ran in New York. Switching at 4 AM must not replay it in LA.
	three := time.Date(2040, 1, 2, 8, 0, 0, 0, time.UTC)
	nine := three.Add(6 * time.Hour)
	eleven := nine.Add(2 * time.Hour)
	s := Schedule{Timezone: "America/New_York", RepeatType: RepeatHours, RepeatInterval: 6, RunAt: three, NextRun: &eleven, OccurrenceMoves: map[int64]int64{nine.Unix(): eleven.Unix()}}
	changed := s.WithRecurringTimezone("America/Los_Angeles", three.Add(time.Hour))
	next := changed.NextRun
	for _, want := range []string{"02 11:00", "02 15:00", "02 21:00", "03 03:00"} {
		if next == nil || next.In(changed.Location()).Format("02 15:04") != want {
			t.Fatalf("got %v, want Pacific day and time %s", next, want)
		}
		next = changed.ComputeNextRun(*next)
	}
}

func TestScheduleIntervalTimezoneMovesAcrossDST(t *testing.T) {
	// Six hours after midnight is 7 AM on spring-forward Sunday in New York.
	start := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	s := Schedule{Timezone: "UTC", RepeatType: RepeatHours, RepeatInterval: 6, RunAt: start, NextRun: &start, OccurrenceMoves: map[int64]int64{start.Add(6 * time.Hour).Unix(): start.Add(8 * time.Hour).Unix()}}
	changed := s.WithRecurringTimezone("America/New_York", start.Add(-time.Hour))
	next := changed.NextRun
	for _, want := range []string{"00:00", "08:00", "13:00"} {
		if next == nil || next.In(changed.Location()).Format("15:04") != want {
			t.Fatalf("got %v, want New York time %s", next, want)
		}
		next = changed.ComputeNextRun(*next)
	}
}

func TestScheduleSkipTimezoneShiftAcrossSpringForward(t *testing.T) {
	// New York's Sunday 2:30 run shifts to 3:30. UTC has no gap.
	start := time.Date(2040, 3, 10, 7, 30, 0, 0, time.UTC)
	now := start.Add(-time.Hour)
	s := Schedule{RunAt: start, Timezone: "America/New_York", RepeatType: RepeatDaily, RepeatInterval: 1}
	sunday := start.Add(24 * time.Hour)
	skip := ScheduleSkip{StartAt: sunday.Unix(), EndAt: sunday.Unix() + 1}
	if got := s.SkipTimezoneShift(skip, time.UTC, now); got != -5*3600 {
		t.Fatalf("daily skip shift = %d, want -5 hours", got)
	}
	// A six-hour schedule follows the same fixed spacing across the gap.
	s.RepeatType, s.RepeatInterval = RepeatHours, 6
	if got := s.SkipTimezoneShift(skip, time.UTC, now); got != -5*3600 {
		t.Fatalf("interval skip shift = %d, want -5 hours", got)
	}
}

func TestScheduleWithCadencePreservesMonthlyDayAfterFebruary(t *testing.T) {
	for _, tc := range []struct{ year, febDay int }{{2027, 28}, {2028, 29}} {
		start := time.Date(tc.year-1, time.December, 31, 9, 0, 0, 0, time.UTC)
		now := time.Date(tc.year, time.January, 10, 0, 0, 0, 0, time.UTC)
		s := Schedule{RunAt: start, Timezone: "UTC", RepeatType: RepeatMonthly, RepeatInterval: 2}
		s.NextRun = s.ComputeNextRun(now)
		updated := s.WithCadence(RepeatMonthly, 1, now)
		got := updated.NextRun
		for _, want := range []time.Time{
			time.Date(tc.year, time.February, tc.febDay, 9, 0, 0, 0, time.UTC),
			time.Date(tc.year, time.March, 31, 9, 0, 0, 0, time.UTC),
			time.Date(tc.year, time.April, 30, 9, 0, 0, 0, time.UTC),
		} {
			if got == nil || !got.Equal(want) {
				t.Errorf("next run = %v, want %v", got, want)
			}
			got = updated.ComputeNextRun(want)
		}
	}
}
