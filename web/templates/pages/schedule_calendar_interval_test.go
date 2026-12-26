package pages

import (
	"fmt"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

func TestScheduleCardIntervalRepeatedHour(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	first := time.Date(2026, 11, 1, 5, 50, 0, 0, time.UTC).In(loc)
	second := first.Add(time.Hour)
	task := persistence.TaskWithSchedule{Schedule: &models.Schedule{ID: "hourly", RepeatType: models.RepeatHours, RepeatInterval: 1}}
	a := scheduleCardInterval(TaskOccurrence{Task: task, OccurrenceTime: first})
	b := scheduleCardInterval(TaskOccurrence{Task: task, OccurrenceTime: second})
	require.Equal(t, a, b)
	require.Equal(t, int64(7200), a.EndAt-a.StartAt)
	require.Less(t, second.Unix(), a.EndAt)
	normal := scheduleCardInterval(TaskOccurrence{Task: task, OccurrenceTime: first.AddDate(0, 0, 1)})
	require.Equal(t, int64(3600), normal.EndAt-normal.StartAt)
}

func TestScheduleHourIntervalDST(t *testing.T) {
	for _, tc := range []struct {
		zone      string
		year      int
		month     time.Month
		day, hour int
		seconds   int64
	}{
		{"America/New_York", 2026, time.March, 8, 2, 0},
		{"America/New_York", 2026, time.November, 1, 1, 7200},
		{"America/New_York", 2026, time.November, 1, 23, 3600},
		{"Australia/Lord_Howe", 2026, time.April, 5, 1, 5400},
		{"Australia/Lord_Howe", 2026, time.October, 4, 2, 1800},
	} {
		t.Run(fmt.Sprintf("%s/%d/%d", tc.zone, tc.month, tc.hour), func(t *testing.T) {
			loc, err := time.LoadLocation(tc.zone)
			require.NoError(t, err)
			day := time.Date(tc.year, tc.month, tc.day, 0, 0, 0, 0, loc)
			run := scheduleHourInterval(day, tc.hour)
			require.Equal(t, tc.seconds, run.EndAt-run.StartAt)
			if tc.seconds == 0 {
				require.Zero(t, run.StartAt)
				return
			}
			require.Equal(t, tc.hour, time.Unix(run.StartAt, 0).In(loc).Hour())
			require.Equal(t, tc.hour, time.Unix(run.EndAt-1, 0).In(loc).Hour())
			require.GreaterOrEqual(t, run.StartAt, day.Unix())
			require.LessOrEqual(t, run.EndAt, day.AddDate(0, 0, 1).Unix())
		})
	}
}

func TestScheduleCardRunCount(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	first := time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC).In(zone)
	start := first.AddDate(0, 0, -1)
	s := &models.Schedule{RunAt: start, RepeatType: models.RepeatMinutes, RepeatInterval: 5}
	count := func(at time.Time) int64 {
		card := TaskOccurrence{Task: persistence.TaskWithSchedule{Schedule: s}, OccurrenceTime: at}
		return scheduleCardRunCount(card, scheduleCardInterval(card))
	}
	require.EqualValues(t, 12, count(start))
	require.EqualValues(t, 24, count(first))
	s.RunAt = start.Add(55 * time.Minute)
	require.EqualValues(t, 1, count(s.RunAt))
	s.RepeatType = models.RepeatHours
	s.RepeatInterval = 1
	require.EqualValues(t, 2, count(first))
	require.EqualValues(t, 1, count(first.Add(2*time.Hour)))
	s.OccurrenceMoves = map[int64]int64{first.Add(55 * time.Minute).Unix(): first.Add(130 * time.Minute).Unix()}
	require.EqualValues(t, 1, count(first))
	require.EqualValues(t, 2, count(first.Add(130*time.Minute)))
	s.OccurrenceMoves = nil
	s.RepeatInterval = 6
	require.EqualValues(t, 1, count(s.RunAt))
	s.RepeatType = models.RepeatSeconds
	s.RepeatInterval = 1
	require.EqualValues(t, 3600, count(start.Add(time.Hour)))
}

func TestCalendarDragAfterTimezoneChangeDoesNotReplayToday(t *testing.T) {
	// At 10 AM in New York, today's 9 AM run is complete. It's 7 AM in LA.
	today := time.Date(2040, 1, 2, 14, 0, 0, 0, time.UTC)
	now := today.Add(time.Hour)
	tomorrow := today.AddDate(0, 0, 1)
	moved := tomorrow.Add(2 * time.Hour)
	s := models.Schedule{Timezone: "America/New_York", RepeatType: models.RepeatDaily, RepeatInterval: 1, RunAt: today, LastRun: &today, NextRun: &moved, OccurrenceMoves: map[int64]int64{tomorrow.Unix(): moved.Unix()}}
	s = s.WithCalendarTimezone("America/Los_Angeles", now)
	loc := s.Location()
	noon := time.Date(2040, 1, 3, 12, 0, 0, 0, loc)
	require.NoError(t, s.MoveOccurrences([]int64{s.NextRun.Unix()}, func(time.Time) time.Time { return noon }, now))
	require.Equal(t, noon.UTC(), *s.NextRun)
	require.Equal(t, time.Date(2040, 1, 4, 9, 0, 0, 0, loc).UTC(), *s.ComputeNextRun(noon))
	cards := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{{Schedule: &s}}, time.Date(2040, 1, 1, 0, 0, 0, 0, loc))
	require.Empty(t, cards["2040-01-02-09"])
	require.Len(t, cards["2040-01-03-12"], 1)
	require.Len(t, cards["2040-01-04-09"], 1)
}

func TestScheduleCardRunCountAfterHourlyChange(t *testing.T) {
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	eleven := nine.Add(2 * time.Hour)
	s := models.Schedule{Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatDaily, RepeatInterval: 1, NextRun: &eleven, OccurrenceMoves: map[int64]int64{nine.Unix(): eleven.Unix()}}
	s = s.WithCadence(models.RepeatHours, 1, nine.Add(-time.Hour))
	card := TaskOccurrence{Task: persistence.TaskWithSchedule{Schedule: &s}, OccurrenceTime: eleven}
	window := scheduleCardInterval(card)
	require.EqualValues(t, 1, scheduleCardRunCount(card, window))
	// The moved and regular slots form a single draggable execution.
	later := eleven.Add(15 * time.Minute)
	require.NoError(t, s.MoveOccurrences([]int64{eleven.Unix()}, func(time.Time) time.Time { return later }, nine.Add(-time.Hour)))
	require.Equal(t, later, *s.ComputeNextRun(eleven.Add(-time.Minute)))
	require.EqualValues(t, 1, scheduleCardRunCount(card, window))
}

func TestScheduleCalendarDragOverlappingRuns(t *testing.T) {
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	now := nine.Add(-time.Hour)
	eleven := nine.Add(2 * time.Hour)
	noon := eleven.Add(time.Hour)
	one := noon.Add(time.Hour)
	s := models.Schedule{Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatDaily, RepeatInterval: 1, NextRun: &nine}
	drag := func(from, to time.Time) error {
		return s.MoveOccurrences([]int64{from.Unix()}, func(time.Time) time.Time { return to }, now)
	}
	require.NoError(t, drag(nine, eleven))
	s = s.WithCadence(models.RepeatHours, 2, now)
	require.Error(t, drag(eleven, one))
	require.Equal(t, eleven, *s.NextRun)
	for _, dest := range []time.Time{noon, nine.Add(time.Hour), eleven, noon} {
		require.NoError(t, drag(*s.NextRun, dest))
		require.Equal(t, dest, *s.NextRun)
		require.Equal(t, one, *s.ComputeNextRun(dest))
		card := TaskOccurrence{Task: persistence.TaskWithSchedule{Schedule: &s}, OccurrenceTime: dest}
		require.EqualValues(t, 1, scheduleCardRunCount(card, scheduleCardInterval(card)))
		if dest != eleven {
			card.OccurrenceTime = eleven
			require.Zero(t, scheduleCardRunCount(card, scheduleCardInterval(card)))
		}
	}

	// Both 9 and 11 now point to noon. The weekly rule uses the earlier slot.
	weekly := s.WithCadence(models.RepeatWeekly, 1, now)
	require.Equal(t, nine, weekly.RunAt)
	require.Equal(t, &noon, weekly.NextRun)
	require.Equal(t, nine.AddDate(0, 0, 7), *weekly.ComputeNextRun(noon))
}

func TestScheduleCalendarRestoreIntervalAfterTimezoneChange(t *testing.T) {
	nine := time.Date(2040, 1, 2, 14, 0, 0, 0, time.UTC) // 9 AM New York
	eleven := nine.Add(2 * time.Hour)
	s := models.Schedule{Timezone: "America/New_York", RunAt: nine, NextRun: &nine, RepeatType: models.RepeatHours, RepeatInterval: 6}
	require.NoError(t, s.MoveOccurrences([]int64{nine.Unix()}, func(time.Time) time.Time { return eleven }, nine.Add(-time.Hour)))
	// At 10 AM in New York the original slot has passed, but the moved run is pending.
	now := nine.Add(time.Hour)
	s = s.WithRecurringTimezone("America/Los_Angeles", now)
	restored := time.Date(2040, 1, 2, 9, 0, 0, 0, s.Location()).UTC()
	require.Equal(t, restored.Add(2*time.Hour), *s.NextRun)
	require.NoError(t, s.MoveOccurrences([]int64{s.NextRun.Unix()}, func(time.Time) time.Time { return restored }, now))
	require.Equal(t, restored, *s.NextRun)
	require.Equal(t, restored.Add(6*time.Hour), *s.ComputeNextRun(restored))
	cards := buildTaskOccurrenceMap([]persistence.TaskWithSchedule{{Schedule: &s}}, time.Date(2040, 1, 1, 0, 0, 0, 0, s.Location()))
	require.Len(t, cards["2040-01-02-09"], 1)
	require.Empty(t, cards["2040-01-02-11"])
	require.Len(t, cards["2040-01-02-15"], 1)

	// The restored run must also survive a second timezone change.
	s = s.WithRecurringTimezone("America/Denver", now)
	nineDenver := time.Date(2040, 1, 2, 9, 0, 0, 0, s.Location()).UTC()
	require.Equal(t, nineDenver, *s.NextRun)
	require.Equal(t, nineDenver.Add(6*time.Hour), *s.ComputeNextRun(nineDenver))
}

func TestScheduleCardIndividualSkipInsideGroupedUnskip(t *testing.T) {
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	s := &models.Schedule{ID: "task-schedule", Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatMinutes, RepeatInterval: 15}
	card := TaskOccurrence{Task: persistence.TaskWithSchedule{Schedule: s}, OccurrenceTime: nine}
	window := scheduleCardInterval(card)
	restored := window
	restored.Restored = true
	for _, aggregate := range []bool{false, true} {
		blackout := window
		if aggregate {
			blackout.ProjectWide = true
		} else {
			blackout.ScheduleID = ""
		}
		states := []models.ScheduleCalendarState{{Skips: []models.ScheduleSkip{blackout}}}
		require.Equal(t, "full", scheduleCardSkipStatus(card, window, states))
		states[0].Skips = append(states[0].Skips, restored)
		require.Equal(t, "none", scheduleCardSkipStatus(card, window, states))
		at := nine.Add(15 * time.Minute).Unix()
		states[0].Skips = append(states[0].Skips, models.ScheduleSkip{ScheduleID: s.ID, StartAt: at, EndAt: at + 1})
		require.Equal(t, "partial", scheduleCardSkipStatus(card, window, states))
	}
}

func TestScheduleMonthlyIntervalEditCalendar(t *testing.T) {
	for _, year := range []int{2027, 2028} {
		for _, month := range []time.Month{time.January, time.February} {
			t.Run(fmt.Sprint(year, month), func(t *testing.T) {
				now := time.Date(year, month, 10, 12, 0, 0, 0, time.UTC)
				s := models.Schedule{Timezone: "UTC", Enabled: true, RepeatType: models.RepeatMonthly, RepeatInterval: 2,
					RunAt: time.Date(year-1, time.December, 31, 9, 0, 0, 0, time.UTC)}
				s.NextRun = s.ComputeNextRun(now)
				for _, interval := range []int{1, 2} {
					s = s.WithCadence(models.RepeatMonthly, interval, now)
					tasks := []persistence.TaskWithSchedule{{Schedule: &s}}
					first := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
					end := first.AddDate(0, 4, 0)
					var got []time.Time
					for week := first; week.Before(end); week = week.AddDate(0, 0, 7) {
						for _, cards := range buildTaskOccurrenceMap(tasks, week) {
							for _, card := range cards {
								if card.OccurrenceTime.Before(end) {
									got = append(got, card.OccurrenceTime)
								}
							}
						}
					}
					want := []time.Time{time.Date(year, time.March, 0, 9, 0, 0, 0, time.UTC), time.Date(year, time.April, 30, 9, 0, 0, 0, time.UTC)}
					if interval == 1 {
						want = append(want, time.Date(year, time.March, 31, 9, 0, 0, 0, time.UTC))
					}
					require.ElementsMatch(t, want, got)
					now = now.Add(time.Hour)
				}
			})
		}
	}
}
