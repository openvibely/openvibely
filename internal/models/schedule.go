package models

import (
	"fmt"
	"time"
	_ "time/tzdata"
)

type RepeatType string

const (
	RepeatOnce    RepeatType = "once"
	RepeatSeconds RepeatType = "seconds"
	RepeatMinutes RepeatType = "minutes"
	RepeatHours   RepeatType = "hours"
	RepeatDaily   RepeatType = "daily"
	RepeatWeekly  RepeatType = "weekly"
	RepeatMonthly RepeatType = "monthly"

	MaxScheduleRepeatInterval = 365
)

func ValidateScheduleRepeatInterval(interval int) error {
	if interval < 1 || interval > MaxScheduleRepeatInterval {
		return fmt.Errorf("repeat interval must be between 1 and %d", MaxScheduleRepeatInterval)
	}
	return nil
}

// IsSubDaily returns true if the repeat type runs more frequently than once per day.
func (rt RepeatType) IsSubDaily() bool {
	return rt == RepeatSeconds || rt == RepeatMinutes || rt == RepeatHours
}

// ScheduleLocation preserves server-local semantics for schedules created before timezone support.
func ScheduleLocation(zone string) (*time.Location, error) {
	if zone == "" {
		return time.Local, nil
	}
	if zone == "Local" {
		return nil, fmt.Errorf("use an IANA timezone")
	}
	return time.LoadLocation(zone)
}

func (s Schedule) Location() *time.Location {
	loc, err := ScheduleLocation(s.Timezone)
	if err != nil {
		return time.Local
	}
	return loc
}

type Schedule struct {
	// OccurrenceMoves maps original UTC Unix seconds to their replacement instants.
	OccurrenceMoves     map[int64]int64 `json:"occurrence_moves,omitempty"`
	Timezone            string          `json:"timezone,omitempty"`
	ID                  string          `json:"id"`
	TaskID              string          `json:"task_id"`
	RunAt               time.Time       `json:"run_at"`
	RepeatType          RepeatType      `json:"repeat_type"`
	RepeatInterval      int             `json:"repeat_interval"`
	Enabled             bool            `json:"enabled"`
	ClearContextOnStart bool            `json:"clear_context_on_start"`
	NextRun             *time.Time      `json:"next_run"`
	LastRun             *time.Time      `json:"last_run"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
}

// ComputeNextRun merges moved occurrences with the unchanged recurrence.
func (s *Schedule) ComputeNextRun(from time.Time) *time.Time {
	next := s.nextRegularRun(from)
	if len(s.OccurrenceMoves) == 0 || next == nil {
		return next
	}
	for next != nil {
		if _, moved := s.OccurrenceMoves[next.Unix()]; !moved {
			break
		}
		next = s.nextRegularRun(*next)
	}
	for _, stamp := range s.OccurrenceMoves {
		moved := time.Unix(stamp, 0).UTC()
		if moved.After(from) && (next == nil || moved.Before(*next)) {
			next = &moved
		}
	}
	return next
}

// MoveOccurrences applies one calendar drag. Resolve the original identities before
// changing any of them so adjacent selections can move into each other's slots.
func (s *Schedule) MoveOccurrences(sources []int64, move func(time.Time) time.Time, now time.Time) error {
	if len(sources) == 0 || s.RepeatType == RepeatOnce {
		return fmt.Errorf("expected recurring occurrences")
	}
	moves := make(map[int64]int64, len(s.OccurrenceMoves)+len(sources))
	originals := make(map[int64]int64, len(s.OccurrenceMoves))
	for original, actual := range s.OccurrenceMoves {
		moves[original] = actual
		originals[actual] = original
	}
	targets := make(map[int64]int64, len(sources))
	for _, source := range sources {
		at := time.Unix(source, 0).UTC()
		if at.Year() > 9999 {
			return fmt.Errorf("invalid occurrence date")
		}
		if !at.After(now) {
			return fmt.Errorf("cannot move a past run")
		}
		original, ok := originals[source]
		if !ok {
			regular := s.nextRegularRun(at.Add(-time.Nanosecond))
			if _, moved := s.OccurrenceMoves[source]; moved || regular == nil || regular.Unix() != source {
				return fmt.Errorf("occurrence has changed")
			}
			original = source
		}
		dest := move(at).Unix()
		if time.Unix(dest, 0).UTC().Year() > 9999 {
			return fmt.Errorf("invalid destination date")
		}
		if dest <= now.Unix() {
			return fmt.Errorf("choose a future time")
		}
		if _, exists := targets[dest]; exists {
			return fmt.Errorf("two occurrences cannot run at the same time")
		}
		targets[dest] = original
		delete(originals, source)
		if dest == original {
			delete(moves, original)
		} else {
			moves[original] = dest
		}
	}
	for dest, original := range targets {
		_, occupied := originals[dest]
		_, vacated := moves[dest]
		regular := s.nextRegularRun(time.Unix(dest, -1))
		if occupied || (dest != original && !vacated && regular != nil && regular.Unix() == dest) {
			return fmt.Errorf("another occurrence already runs at that time")
		}
	}
	s.OccurrenceMoves = moves
	if s.NextRun == nil || s.NextRun.After(now) {
		s.NextRun = s.ComputeNextRun(now)
	}
	return nil
}

func (s *Schedule) nextRegularRun(from time.Time) *time.Time {
	if ValidateScheduleRepeatInterval(s.RepeatInterval) != nil {
		return nil
	}

	switch s.RepeatType {
	case RepeatOnce:
		return nil // One-time schedule has no next run

	case RepeatSeconds:
		interval := time.Duration(s.RepeatInterval) * time.Second
		next := s.RunAt
		// For very short intervals, jump close to 'from' first to avoid slow loop
		if elapsed := from.Sub(next); elapsed > 0 {
			steps := int(elapsed / interval)
			next = next.Add(time.Duration(steps) * interval)
		}
		for !next.After(from) {
			next = next.Add(interval)
		}
		return &next

	case RepeatMinutes:
		interval := time.Duration(s.RepeatInterval) * time.Minute
		next := s.RunAt
		if elapsed := from.Sub(next); elapsed > 0 {
			steps := int(elapsed / interval)
			next = next.Add(time.Duration(steps) * interval)
		}
		for !next.After(from) {
			next = next.Add(interval)
		}
		return &next

	case RepeatHours:
		interval := time.Duration(s.RepeatInterval) * time.Hour
		next := s.RunAt
		if elapsed := from.Sub(next); elapsed > 0 {
			steps := int(elapsed / interval)
			next = next.Add(time.Duration(steps) * interval)
		}
		for !next.After(from) {
			next = next.Add(interval)
		}
		return &next

	case RepeatDaily:
		// Resolve each occurrence from the original local anchor so a DST-gap
		// adjustment does not shift later occurrences.
		anchor := s.RunAt.In(s.Location())
		fromLocal := from.In(anchor.Location())
		days := 0
		next := anchor
		for !next.After(fromLocal) {
			days += s.RepeatInterval
			next = localCalendarOccurrence(anchor, days)
		}
		nextUTC := next.UTC()
		return &nextUTC

	case RepeatWeekly:
		// Resolve each occurrence from the original local anchor so a DST-gap
		// adjustment does not shift later occurrences.
		anchor := s.RunAt.In(s.Location())
		fromLocal := from.In(anchor.Location())
		days := 0
		next := anchor
		for !next.After(fromLocal) {
			days += 7 * s.RepeatInterval
			next = localCalendarOccurrence(anchor, days)
		}
		nextUTC := next.UTC()
		return &nextUTC

	case RepeatMonthly:
		// Convert to local time to preserve time-of-day across DST transitions.
		// Advance one interval at a time from the original anchor day, clamping to
		// the last day of any target month that does not contain the anchor day.
		// This emits exactly one occurrence per interval without skipping short
		// months (e.g. Jan 31 -> Feb 28 -> Mar 31) and recovers the anchor day in
		// months that contain it.
		anchor := s.RunAt.In(s.Location())
		fromLocal := from.In(anchor.Location())
		months := 0
		next := anchor
		for !next.After(fromLocal) {
			months += s.RepeatInterval
			next = AddMonthsClamped(anchor, months)
		}
		nextUTC := next.UTC()
		return &nextUTC

	default:
		return nil
	}
}

// localCalendarOccurrence returns the anchor's local wall-clock time on the
// calendar date offset by days. If that wall time is skipped by a forward
// timezone transition, it shifts the occurrence forward by the transition gap.
func localCalendarOccurrence(anchor time.Time, days int) time.Time {
	date := time.Date(anchor.Year(), anchor.Month(), anchor.Day()+days, 12, 0, 0, 0, time.UTC)
	year, month, day := date.Date()
	return localWallTimeOnDate(anchor, year, month, day)
}

func localWallTimeOnDate(anchor time.Time, year int, month time.Month, day int) time.Time {
	wall := time.Date(year, month, day, anchor.Hour(), anchor.Minute(), anchor.Second(), anchor.Nanosecond(), time.UTC)
	return ResolveScheduleWallTime(wall, anchor.Location())
}

// ResolveScheduleWallTime interprets the supplied calendar and clock fields in loc.
// A skipped wall time moves forward by the size of the daylight-saving gap.
func ResolveScheduleWallTime(wall time.Time, loc *time.Location) time.Time {
	year, month, day := wall.Date()
	occurrence := time.Date(year, month, day, wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), loc)
	if occurrence.Year() == year && occurrence.Month() == month && occurrence.Day() == day &&
		occurrence.Hour() == wall.Hour() && occurrence.Minute() == wall.Minute() &&
		occurrence.Second() == wall.Second() && occurrence.Nanosecond() == wall.Nanosecond() {
		return occurrence
	}

	// time.Date may normalize a missing wall time to either side of a DST gap.
	// When it picks the earlier side, adding the difference between the requested
	// and normalized wall times shifts by the gap while retaining the offset into it.
	requestedWall := time.Date(year, month, day, wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), time.UTC)
	actualWall := time.Date(occurrence.Year(), occurrence.Month(), occurrence.Day(),
		occurrence.Hour(), occurrence.Minute(), occurrence.Second(), occurrence.Nanosecond(), time.UTC)
	if actualWall.Before(requestedWall) {
		occurrence = occurrence.Add(requestedWall.Sub(actualWall))
	}
	return occurrence
}

// AddMonthsClamped adds months to anchor while preserving the anchor's
// day-of-month when the target month contains it, and clamping to the target
// month's final day when it does not. It preserves the anchor's time-of-day.
// Unlike time.AddDate, this never rolls a month-end date into the following
// month (e.g. Jan 31 + 1 month yields Feb 28/29, not Mar 3).
func AddMonthsClamped(anchor time.Time, months int) time.Time {
	year := anchor.Year()
	// Zero-based month index makes arithmetic across year boundaries simple.
	monthIdx := int(anchor.Month()) - 1 + months
	year += monthIdx / 12
	monthIdx %= 12
	if monthIdx < 0 {
		monthIdx += 12
		year--
	}
	targetMonth := time.Month(monthIdx + 1)

	day := anchor.Day()
	if last := lastDayOfMonth(year, targetMonth, anchor.Location()); day > last {
		day = last
	}
	// Apply the same gap-forward policy as daily and weekly occurrences so a
	// monthly time inside a spring-forward gap is not normalized backward.
	return localWallTimeOnDate(anchor, year, targetMonth, day)
}

// lastDayOfMonth returns the final calendar day of the given month, accounting
// for leap years in February.
func lastDayOfMonth(year int, month time.Month, loc *time.Location) int {
	// Day 0 of the next month normalizes to the last day of the target month.
	return time.Date(year, month+1, 0, 0, 0, 0, 0, loc).Day()
}
