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

func (rt RepeatType) IsCalendarRepeat() bool {
	return rt == RepeatDaily || rt == RepeatWeekly || rt == RepeatMonthly
}

// ScheduleLocalTime stores an override only if the first execution was shifted
// out of a DST gap. Otherwise RunAt already contains the requested clock time.
func ScheduleLocalTime(rt RepeatType, requested string, first time.Time) string {
	if rt.IsCalendarRepeat() && requested != first.Format("15:04") {
		return requested
	}
	return ""
}

// suppressedSlot is outside the supported calendar range. It records a slot
// excluded from the series without assigning it a replacement instant.
const suppressedSlot int64 = -1 << 63

type Schedule struct {
	LocalTime string `json:"local_time,omitempty"`
	// OccurrenceMoves maps original UTC Unix seconds to replacement instants or suppressedSlot.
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

// SkipTimezoneShift returns the offset in seconds of the skipped run. A
// fixed interval follows its grid, while a moved run has its own clock.
func (s Schedule) SkipTimezoneShift(skip ScheduleSkip, loc *time.Location, now time.Time) int64 {
	oldLoc := s.Location()
	at := time.Unix(skip.StartAt, 0)
	if s.RepeatType != RepeatOnce {
		first := s.ComputeNextRun(at.Add(-time.Nanosecond))
		if first == nil || first.Unix() >= skip.EndAt {
			return 0
		}
		at = *first
		for _, actual := range s.OccurrenceMoves {
			if actual == at.Unix() {
				return ResolveScheduleWallTime(at.In(oldLoc), loc).Unix() - at.Unix()
			}
		}
		if s.RepeatType.IsSubDaily() {
			at = *s.nextRegularRun(now)
		} else {
			// Recover the intended clock on a spring-forward date.
			day, anchor := at.In(oldLoc), s.WallAnchor()
			wall := time.Date(day.Year(), day.Month(), day.Day(), anchor.Hour(), anchor.Minute(), anchor.Second(), 0, time.UTC)
			return ResolveScheduleWallTime(wall, loc).Unix() - at.Unix()
		}
	}
	return ResolveScheduleWallTime(at.In(oldLoc), loc).Unix() - at.Unix()
}

// ResolveTimingEdit applies the proposed timing to an existing schedule. A
// displayed next run may be a move, so only an explicit start resets it.
func (s Schedule) ResolveTimingEdit(previous Schedule, startEdited bool, now time.Time) Schedule {
	if s.RepeatType == RepeatOnce {
		if !startEdited && previous.NextRun != nil {
			s.RunAt = previous.NextRun.UTC()
			if previous.Timezone != s.Timezone {
				s.RunAt = ResolveScheduleWallTime(previous.NextRun.In(previous.Location()), s.Location()).UTC()
			}
		}
		s.LocalTime, s.OccurrenceMoves = "", nil
		run := s.RunAt
		s.NextRun = &run
		return s
	}
	if startEdited || previous.NextRun == nil || (previous.RepeatType == RepeatOnce && previous.Timezone != s.Timezone) {
		return s.WithExplicitStart(previous, now)
	}
	if previous.Timezone != s.Timezone {
		previous = previous.WithRecurringTimezone(s.Timezone, now)
	}
	if previous.NextRun != nil && (previous.RepeatType != s.RepeatType || previous.RepeatInterval != s.RepeatInterval) {
		previous = previous.WithCadence(s.RepeatType, s.RepeatInterval, now)
	}
	s.RunAt, s.LocalTime = previous.RunAt, previous.LocalTime
	s.NextRun, s.OccurrenceMoves = previous.NextRun, previous.OccurrenceMoves
	return s
}

// WithRecurringTimezone changes the local start without making a moved run
// the anchor of the series. Callers supply a validated recurring schedule.
func (s Schedule) WithRecurringTimezone(zone string, now time.Time) Schedule {
	if s.RepeatType.IsCalendarRepeat() {
		return s.WithCalendarTimezone(zone, now)
	}
	// Start at the first unelapsed regular slot. Moving west must not replay
	// completed intervals, even on a schedule that runs every second.
	oldLoc := s.Location()
	first := s.nextRegularRun(now)
	if first == nil {
		return s
	}
	s.Timezone = zone
	loc := s.Location()
	s.RunAt = ResolveScheduleWallTime(first.In(oldLoc), loc).UTC()
	shift := s.RunAt.Unix() - first.Unix()
	moves := s.OccurrenceMoves
	s.OccurrenceMoves = make(map[int64]int64, len(moves))
	for original, actual := range moves {
		if original < first.Unix() && actual <= now.Unix() {
			continue
		}
		// Original slots stay on the fixed interval grid across DST. Only
		// the replacement has its own independently selected clock time.
		slot := original + shift
		if actual > now.Unix() {
			actual = ResolveScheduleWallTime(time.Unix(actual, 0).In(oldLoc), loc).Unix()
		}
		// A pending run before the new start still needs an explicit entry.
		if slot != actual || slot < s.RunAt.Unix() {
			s.OccurrenceMoves[slot] = actual
		}
	}
	s.NextRun = s.ComputeNextRun(now)
	return s
}

// WithCalendarTimezone keeps the rule and each individual move at their
// respective local clock times. Resolve each date separately across DST.
func (s Schedule) WithCalendarTimezone(zone string, now time.Time) Schedule {
	oldLoc, anchor, moves := s.Location(), s.WallAnchor(), s.OccurrenceMoves
	s.Timezone = zone
	loc := s.Location()
	s.RunAt = ResolveScheduleWallTime(anchor, loc).UTC()
	s.LocalTime = ScheduleLocalTime(s.RepeatType, anchor.Format("15:04"), s.RunAt.In(loc))
	s.OccurrenceMoves = make(map[int64]int64, len(moves))
	// Recover the rule's clock even for slots shifted out of a DST gap.
	regularSlot := func(day time.Time, zone *time.Location) time.Time {
		wall := time.Date(day.Year(), day.Month(), day.Day(), anchor.Hour(), anchor.Minute(), anchor.Second(), 0, time.UTC)
		return ResolveScheduleWallTime(wall, zone)
	}
	for original, actual := range moves {
		slot := regularSlot(time.Unix(original, 0).In(oldLoc), loc)
		if actual == suppressedSlot {
			s.OccurrenceMoves[slot.Unix()] = suppressedSlot
			continue
		}
		moved := time.Unix(actual, 0)
		if moved.After(now) {
			moved = ResolveScheduleWallTime(moved.In(oldLoc), loc)
		}
		if slot.Unix() != moved.Unix() {
			s.OccurrenceMoves[slot.Unix()] = moved.Unix()
		}
	}
	// Moving west can put an elapsed slot back in the future. Keep its old
	// instant so the calendar and subsequent drags also see it as elapsed.
	for slot := s.nextRegularRun(now); slot != nil; slot = s.nextRegularRun(*slot) {
		old := regularSlot(slot.In(loc), oldLoc)
		if old.After(now) || s.NextRun == nil || !old.Before(*s.NextRun) {
			break
		}
		if _, moved := s.OccurrenceMoves[slot.Unix()]; !moved {
			s.OccurrenceMoves[slot.Unix()] = old.Unix()
		}
	}
	s.NextRun = s.ComputeNextRun(now)
	return s
}

// WithCadence starts from the original rule, before applying calendar moves.
// Callers must supply a schedule with a pending run.
func (s Schedule) WithCadence(repeat RepeatType, interval int, now time.Time) Schedule {
	anchor := s.NextRun.UTC()
	moves := s.OccurrenceMoves
	// Without moves, the saved next run is already the exact start to keep.
	if repeat != RepeatOnce && len(moves) > 0 {
		regular := s.nextRegularRun(now)
		// An excluded slot has no occurrence to re-anchor. A real drag still
		// anchors the series at its original time, even when moved earlier.
		for regular != nil && moves[regular.Unix()] == suppressedSlot {
			regular = s.nextRegularRun(*regular)
		}
		if regular != nil {
			anchor = regular.UTC()
		}
		// A delayed run can still be pending after its original slot has
		// passed, even if another regular run will execute first.
		for original, actual := range moves {
			if actual > now.Unix() && original < anchor.Unix() {
				anchor = time.Unix(original, 0).UTC()
			}
		}
	}
	if repeat == RepeatMonthly && s.RepeatType == RepeatMonthly && ValidateScheduleRepeatInterval(interval) == nil && anchor.In(s.Location()).Day() < s.WallAnchor().Day() {
		return s.withClampedMonthlyCadence(anchor, interval, now)
	}
	s.LocalTime = ScheduleLocalTime(repeat, s.WallAnchor().Format("15:04"), anchor.In(s.Location()))
	if !s.RepeatType.IsCalendarRepeat() {
		s.LocalTime = ""
	}
	s.RunAt, s.RepeatType, s.RepeatInterval = anchor, repeat, interval
	return s.WithMatchingMoves(moves, now)
}

// A clamped date cannot encode the intended day in RunAt. Step back on
// the new cadence to a month that can, keeping the pending month in phase.
func (s Schedule) withClampedMonthlyCadence(pending time.Time, interval int, now time.Time) Schedule {
	loc, rule := s.Location(), s.WallAnchor()
	local := pending.In(loc)
	months := (local.Year()-rule.Year())*12 + int(local.Month()-rule.Month())
	best := AddMonthsClamped(rule, months)
	// The month pattern repeats within 12 steps. For annual February
	// schedules the best possible day is the 29th in a leap year.
	for step := 1; step <= 12 && best.Day() < rule.Day(); step++ {
		candidate := AddMonthsClamped(rule, months-step*interval)
		if candidate.Day() > best.Day() {
			best = candidate
		}
	}
	s.RunAt = ResolveScheduleWallTime(best, loc).UTC()
	s.LocalTime = ScheduleLocalTime(RepeatMonthly, rule.Format("15:04"), s.RunAt.In(loc))
	s.RepeatInterval = interval
	updated := s.WithMatchingMoves(s.OccurrenceMoves, now)
	// The earlier anchor supplies the day only. Exclude any new slots
	// before the pending start without moving them to the edit time.
	for slot := updated.nextRegularRun(now); slot != nil && slot.Before(pending); slot = updated.nextRegularRun(*slot) {
		if updated.OccurrenceMoves == nil {
			updated.OccurrenceMoves = make(map[int64]int64)
		}
		updated.OccurrenceMoves[slot.Unix()] = suppressedSlot
	}
	updated.NextRun = updated.ComputeNextRun(now)
	return updated
}

// WithExplicitStart restores the selected start while retaining later moves
// that still belong to the edited series.
func (s Schedule) WithExplicitStart(previous Schedule, now time.Time) Schedule {
	if previous.Timezone != s.Timezone && previous.RepeatType != RepeatOnce {
		previous = previous.WithRecurringTimezone(s.Timezone, now)
	}
	return s.withMatchingMoves(previous.OccurrenceMoves, now, true)
}

// WithMatchingMoves keeps moves whose original slots belong to the new rule.
// The caller supplies the moves in the schedule's timezone.
func (s Schedule) WithMatchingMoves(moves map[int64]int64, now time.Time) Schedule {
	return s.withMatchingMoves(moves, now, false)
}

func (s Schedule) withMatchingMoves(moves map[int64]int64, now time.Time, explicitStart bool) Schedule {
	s.OccurrenceMoves = nil
	start := s.RunAt.Unix()
	// A run completed early still suppresses its original slot if that
	// slot belongs to the new series. ComputeNextRun ignores past destinations.
	for original, actual := range moves {
		if original < start {
			continue
		}
		slot := s.nextRegularRun(time.Unix(original, -1))
		if slot != nil && slot.Unix() == original {
			if s.OccurrenceMoves == nil {
				s.OccurrenceMoves = make(map[int64]int64)
			}
			// Keep a non-nil map even if the last move is removed so an
			// unchanged rule can still persist the reset.
			if explicitStart && (actual == suppressedSlot || (actual > now.Unix() && (original == start || actual < start))) {
				continue
			}
			s.OccurrenceMoves[original] = actual
		}
	}
	// A shorter interval can introduce a run before the moved occurrence.
	if s.RepeatType != RepeatOnce {
		s.NextRun = s.ComputeNextRun(now)
	}
	return s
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
		if stamp == suppressedSlot {
			continue
		}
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
	originals := make(map[int64][]int64, len(s.OccurrenceMoves))
	for original, actual := range s.OccurrenceMoves {
		moves[original] = actual
		if actual != suppressedSlot {
			originals[actual] = append(originals[actual], original)
		}
	}
	targets := make(map[int64]bool, len(sources)) // true when restoring a slot to its original time
	for _, source := range sources {
		at := time.Unix(source, 0).UTC()
		if at.Year() > 9999 {
			return fmt.Errorf("invalid occurrence date")
		}
		if !at.After(now) {
			return fmt.Errorf("cannot move a past run")
		}
		// A cadence change can put several moved runs and a regular slot
		// on one card. All of them must leave the displayed time together.
		slots := originals[source]
		if _, moved := s.OccurrenceMoves[source]; !moved {
			if regular := s.nextRegularRun(at.Add(-time.Nanosecond)); regular != nil && regular.Unix() == source {
				slots = append(slots, source)
			}
		}
		if len(slots) == 0 {
			return fmt.Errorf("occurrence has changed")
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
		targets[dest] = false
		delete(originals, source)
		for _, original := range slots {
			// A timezone change can advance RunAt beyond a pending moved slot.
			// Only remove the exception if the series can supply the run.
			if dest == original && dest >= s.RunAt.Unix() {
				delete(moves, original)
				targets[dest] = true
			} else {
				moves[original] = dest
			}
		}
	}
	for dest, restored := range targets {
		_, occupied := originals[dest]
		_, vacated := moves[dest]
		regular := s.nextRegularRun(time.Unix(dest, -1))
		if occupied || (!restored && !vacated && regular != nil && regular.Unix() == dest) {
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

	case RepeatDaily, RepeatWeekly, RepeatMonthly:
		loc := s.Location()
		// Compute dates on a neutral clock. Resolve each one independently so
		// a skipped hour only shifts that day's execution, even on the first day.
		anchor := s.WallAnchor()
		next := s.RunAt
		for n := s.RepeatInterval; !next.After(from); n += s.RepeatInterval {
			var wall time.Time
			switch s.RepeatType {
			case RepeatDaily:
				wall = anchor.AddDate(0, 0, n)
			case RepeatWeekly:
				wall = anchor.AddDate(0, 0, 7*n)
			case RepeatMonthly:
				wall = AddMonthsClamped(anchor, n)
			}
			next = ResolveScheduleWallTime(wall, loc)
		}
		nextUTC := next.UTC()
		return &nextUTC

	default:
		return nil
	}
}

// WallAnchor returns the requested local calendar fields in a neutral UTC
// container. It is a recurrence rule, not an execution instant.
func (s Schedule) WallAnchor() time.Time {
	at := s.RunAt.In(s.Location())
	hour, minute := at.Hour(), at.Minute()
	if s.LocalTime != "" && s.RepeatType.IsCalendarRepeat() {
		if clock, err := time.Parse("15:04", s.LocalTime); err == nil {
			hour, minute = clock.Hour(), clock.Minute()
		}
	}
	return time.Date(at.Year(), at.Month(), at.Day(), hour, minute, at.Second(), at.Nanosecond(), time.UTC)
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
