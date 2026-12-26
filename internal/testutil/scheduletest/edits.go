// Package scheduletest checks the same persisted calendar behavior through each schedule editor.
package scheduletest

import (
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

// Editor creates a schedule and returns a save function. An empty clock means
// the user left the displayed next run alone.
type Editor func(t *testing.T, initial models.Schedule) (repo persistence.ScheduleStore, project, id string, save func(clock, zone string, repeat models.RepeatType, interval int))

func CheckEdits(t *testing.T, open Editor) {
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	eleven := nine.Add(2 * time.Hour)
	for _, tc := range []struct {
		name            string
		initial, repeat models.RepeatType
		before, after   int
		clock, zone     string
		want            time.Time
	}{
		{"daily to weekly", models.RepeatDaily, models.RepeatWeekly, 1, 1, "09:00", "UTC", nine},
		{"same six hour interval", models.RepeatHours, models.RepeatHours, 6, 6, "09:00", "UTC", nine},
		{"shorter interval", models.RepeatHours, models.RepeatHours, 6, 3, "09:00", "UTC", nine},
		{"reset to once", models.RepeatDaily, models.RepeatOnce, 1, 1, "09:00", "UTC", nine},
		{"once without a new start", models.RepeatDaily, models.RepeatOnce, 1, 1, "", "UTC", eleven},
		{"reset to once in a new zone", models.RepeatDaily, models.RepeatOnce, 1, 1, "09:00", "America/Los_Angeles", nine.Add(8 * time.Hour)},
		{"repeat only", models.RepeatDaily, models.RepeatWeekly, 1, 1, "", "UTC", eleven},
		{"timezone and repeat", models.RepeatDaily, models.RepeatWeekly, 1, 1, "", "America/Los_Angeles", eleven.Add(8 * time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			repo, project, id, save := open(t, models.Schedule{Timezone: "UTC", RunAt: nine, RepeatType: tc.initial, RepeatInterval: tc.before, Enabled: true})
			later := nine.AddDate(0, 0, 7)
			require.NoError(t, repo.UpdateBatchForProject(ctx, project, []string{id}, func(s *models.Schedule) error {
				return s.MoveOccurrences([]int64{nine.Unix(), later.Unix()}, func(slot time.Time) time.Time { return slot.Add(2 * time.Hour) }, time.Now())
			}))
			width := time.Second
			if tc.initial.IsSubDaily() {
				width = time.Hour
			}
			skip := models.ScheduleSkip{ScheduleID: id, StartAt: eleven.Unix(), EndAt: eleven.Add(width).Unix()}
			_, err := repo.ApplyCalendarAction(ctx, project, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{skip}}, time.Now())
			require.NoError(t, err)
			save(tc.clock, tc.zone, tc.repeat, tc.after)
			saved, err := repo.GetByID(ctx, id)
			require.NoError(t, err)
			require.Equal(t, tc.repeat, saved.RepeatType)
			require.Equal(t, tc.after, saved.RepeatInterval)
			require.Equal(t, tc.zone, saved.Timezone)
			require.Equal(t, &tc.want, saved.NextRun)
			state, err := repo.CalendarState(ctx, project)
			require.NoError(t, err)
			require.Equal(t, []models.ScheduleSkip{{ScheduleID: id, StartAt: tc.want.Unix(), EndAt: tc.want.Unix() + 1}}, state.Skips)
			if tc.repeat == models.RepeatOnce {
				require.Empty(t, saved.OccurrenceMoves)
			} else {
				start := models.ResolveScheduleWallTime(nine, saved.Location()).UTC()
				require.Equal(t, start, saved.RunAt)
				if tc.clock != "" {
					require.NotContains(t, saved.OccurrenceMoves, start.Unix())
				}
				require.Equal(t, start.AddDate(0, 0, 7).Add(2*time.Hour).Unix(), saved.OccurrenceMoves[start.AddDate(0, 0, 7).Unix()])
			}
			skipped, err := repo.AdvanceSuppressedOccurrence(ctx, *saved, tc.want)
			require.NoError(t, err)
			require.True(t, skipped)
			saved, err = repo.GetByID(ctx, id)
			require.NoError(t, err)
			switch tc.repeat {
			case models.RepeatOnce:
				require.Nil(t, saved.NextRun)
			case models.RepeatHours:
				require.Equal(t, nine.Add(time.Duration(tc.after)*time.Hour), *saved.NextRun)
			case models.RepeatWeekly:
				require.Equal(t, saved.RunAt.AddDate(0, 0, 7).Add(2*time.Hour), *saved.NextRun)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		from, to int
		hours    []int
	}{
		{"early move keeps intervening runs", 15, 8, []int{8, 9, 12, 18, 21}},
		{"late move keeps intervening runs", 9, 17, []int{12, 15, 17, 18, 21}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			repo, project, id, save := open(t, models.Schedule{Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatHours, RepeatInterval: 6, Enabled: true})
			at := func(hour int) time.Time { return nine.Add(time.Duration(hour-9) * time.Hour) }
			require.NoError(t, repo.UpdateBatchForProject(ctx, project, []string{id}, func(s *models.Schedule) error {
				return s.MoveOccurrences([]int64{at(tc.from).Unix()}, func(time.Time) time.Time { return at(tc.to) }, at(7))
			}))
			save("", "UTC", models.RepeatHours, 3)
			saved, err := repo.GetByID(ctx, id)
			require.NoError(t, err)
			require.Equal(t, nine, saved.RunAt)
			for _, hour := range tc.hours {
				want := at(hour)
				require.Equal(t, &want, saved.NextRun)
				next, err := repo.AdvanceRecurringIfCurrent(ctx, *saved, want)
				require.NoError(t, err)
				saved.NextRun = next
			}
		})
	}

	t.Run("early execution stays complete", func(t *testing.T) {
		ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
		repo, project, id, save := open(t, models.Schedule{Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true})
		early := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
		original := nine.AddDate(0, 0, 7)
		require.NoError(t, repo.UpdateBatchForProject(ctx, project, []string{id}, func(s *models.Schedule) error {
			return s.MoveOccurrences([]int64{original.Unix()}, func(time.Time) time.Time { return early }, early.Add(-time.Hour))
		}))
		row, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, &early, row.NextRun)
		next, err := repo.AdvanceRecurringIfCurrent(ctx, *row, early)
		require.NoError(t, err)
		require.Equal(t, &nine, next)
		save("", "UTC", models.RepeatWeekly, 1)
		saved, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, &nine, saved.NextRun)
		following := nine.AddDate(0, 0, 14)
		require.Equal(t, &following, saved.ComputeNextRun(nine))
	})
	for _, tc := range []struct {
		name     string
		repeat   models.RepeatType
		interval int
		restore  bool
	}{
		{"hour", models.RepeatHours, 1, false},
		{"sixty minutes", models.RepeatMinutes, 60, false},
		{"grouped unskip", models.RepeatMinutes, 15, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			initial := models.Schedule{Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true}
			if tc.restore {
				initial.RepeatType, initial.RepeatInterval = models.RepeatMinutes, 30
			}
			repo, project, id, save := open(t, initial)
			window := models.ScheduleSkip{ScheduleID: id, StartAt: nine.Unix(), EndAt: nine.Add(time.Hour).Unix()}
			apply := func(action string, slot models.ScheduleSkip) {
				_, err := repo.ApplyCalendarAction(ctx, project, models.ScheduleCalendarAction{Action: action, Skips: []models.ScheduleSkip{slot}}, time.Now())
				require.NoError(t, err)
			}
			if tc.restore {
				blackout := window
				blackout.ScheduleID = ""
				apply("skip", blackout)
				apply("restore", window)
			} else {
				apply("skip", window)
			}
			save("09:15", "UTC", tc.repeat, tc.interval)
			saved, err := repo.GetByID(ctx, id)
			require.NoError(t, err)
			require.Equal(t, nine.Add(15*time.Minute), *saved.NextRun)
			skipped, err := repo.AdvanceSuppressedOccurrence(ctx, *saved, *saved.NextRun)
			require.NoError(t, err)
			require.False(t, skipped)
		})
	}
}
