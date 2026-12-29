package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func (r *ScheduleRepo) CalendarState(ctx context.Context, projectID string) (models.ScheduleCalendarState, error) {
	state := models.ScheduleCalendarState{Skips: []models.ScheduleSkip{}}
	if models.IsAggregateProject(projectID) {
		rows, err := r.db.QueryContext(ctx, `SELECT p.id,k.start_at,k.end_at FROM projects p
 LEFT JOIN schedule_skips k ON k.project_id=p.id AND k.schedule_id='' AND k.restored=0
 WHERE p.id != ? AND `+aggregateProjectPredicate(ctx, "p.id", projectID, true)+` ORDER BY p.id,k.start_at`, models.AllProjectsID)
		if err != nil {
			return state, err
		}
		state.ProjectSkips = map[string][]models.ScheduleSkip{}
		for rows.Next() {
			var id string
			var start, end sql.NullInt64
			if err := rows.Scan(&id, &start, &end); err != nil {
				rows.Close()
				return state, err
			}
			if _, ok := state.ProjectSkips[id]; !ok {
				state.ProjectSkips[id] = []models.ScheduleSkip{}
			}
			if start.Valid && end.Valid {
				state.ProjectSkips[id] = append(state.ProjectSkips[id], models.ScheduleSkip{StartAt: start.Int64, EndAt: end.Int64})
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return state, err
		}
		if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schedule_project_pauses WHERE `+aggregateProjectPredicate(ctx, "project_id", projectID, false)+`) AND NOT EXISTS(SELECT 1 FROM projects p WHERE p.id != ? AND `+aggregateProjectPredicate(ctx, "p.id", projectID, false)+` AND NOT EXISTS(SELECT 1 FROM schedule_project_pauses paused WHERE paused.project_id=p.id))`, projectID).Scan(&state.Paused); err != nil {
			return state, err
		}
		rows, err = r.db.QueryContext(ctx, `SELECT s.id,k.start_at,k.end_at,k.restored,0,k.schedule_id='' FROM schedule_skips k JOIN tasks t ON t.project_id=k.project_id JOIN schedules s ON s.task_id=t.id WHERE (k.schedule_id='' OR k.schedule_id=s.id) AND `+aggregateProjectPredicate(ctx, "t.project_id", projectID, false)+`
 UNION ALL SELECT s.id,p.started_at,253402300799,0,1,0 FROM schedule_project_pauses p JOIN tasks t ON t.project_id=p.project_id JOIN schedules s ON s.task_id=t.id WHERE `+aggregateProjectPredicate(ctx, "t.project_id", projectID, false))
		if err != nil {
			return state, err
		}
		defer rows.Close()
		for rows.Next() {
			var skip models.ScheduleSkip
			var projectPaused bool
			if err := rows.Scan(&skip.ScheduleID, &skip.StartAt, &skip.EndAt, &skip.Restored, &projectPaused, &skip.ProjectWide); err != nil {
				return state, err
			}
			if projectPaused {
				if state.ProjectPauses == nil {
					state.ProjectPauses = map[string]int64{}
				}
				state.ProjectPauses[skip.ScheduleID] = skip.StartAt
			} else {
				state.Skips = append(state.Skips, skip)
			}
		}
		return state, rows.Err()
	}
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schedule_project_pauses WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+`)`, projectID).Scan(&state.Paused); err != nil {
		return state, err
	}
	rows, err := r.db.QueryContext(ctx, `SELECT schedule_id, start_at, end_at, restored FROM schedule_skips WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+` ORDER BY start_at`, projectID)
	if err != nil {
		return state, err
	}
	defer rows.Close()
	for rows.Next() {
		var skip models.ScheduleSkip
		if err := rows.Scan(&skip.ScheduleID, &skip.StartAt, &skip.EndAt, &skip.Restored); err != nil {
			return state, err
		}
		state.Skips = append(state.Skips, skip)
	}
	return state, rows.Err()
}

// ApplyCalendarAction validates the entire selection before changing anything and
// returns an inverse containing only rows actually changed by this action.
func (r *ScheduleRepo) ApplyCalendarAction(ctx context.Context, projectID string, action models.ScheduleCalendarAction, now time.Time) (models.ScheduleCalendarAction, error) {
	var inverse models.ScheduleCalendarAction
	if _, identified := models.PrincipalFromContext(ctx); !identified && !persistence.ServerMaintenance(ctx) {
		if org, scoped := persistence.MaintenanceOrg(ctx); !scoped || org == "" {
			return inverse, persistence.ErrProjectDenied
		}
	}
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		var err error
		if models.IsAggregateProject(projectID) {
			inverse, err = applyAllProjectsCalendarAction(ctx, exec, projectID, action, now)
		} else {
			inverse, err = applyCalendarAction(ctx, exec, projectID, action, now)
		}
		// Check the combined result so a date restore can span projects with
		// and without skips while a wholly unchanged restore is rejected.
		if err == nil && action.Action == "restore" && len(inverse.Changes) == 0 && len(inverse.ProjectActions) == 0 {
			return fmt.Errorf("%w: no skipped runs to restore", persistence.ErrScheduleCalendarSelection)
		}
		return err
	})
	if err == nil && r.broadcaster != nil {
		// Only pause/resume changes the enabled state shown in task details.
		for _, id := range inverse.ScheduleIDs {
			r.notifySchedule(ctx, id)
		}
		for _, group := range inverse.ProjectActions {
			for _, id := range group.ScheduleIDs {
				r.notifySchedule(ctx, id)
			}
		}
	}
	return inverse, err
}

func applyCalendarAction(ctx context.Context, exec sqlExecutor, projectID string, action models.ScheduleCalendarAction, now time.Time) (models.ScheduleCalendarAction, error) {
	inverse := models.ScheduleCalendarAction{}
	err := func() error {
		if actor, ok := models.PrincipalFromContext(ctx); ok {
			role, err := projectRole(ctx, exec, actor.UserID, projectID)
			if err != nil {
				return err
			}
			if role != "editor" && role != "maintainer" && role != "owner" {
				return persistence.ErrProjectDenied
			}
			details, err := json.Marshal(action)
			if err != nil {
				return err
			}
			if err := projectAudit(ctx, exec, projectID, actor.UserID, "schedule.calendar."+action.Action, projectID, string(details)); err != nil {
				return err
			}
		} else if err := requireProjectMutation(ctx, exec, projectID, false); err != nil {
			return err
		}

		var exists bool
		if err := exec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id = ?)`, projectID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return persistence.ErrScheduleCalendarSelection
		}
		ids := map[string]bool{}
		for _, id := range action.ScheduleIDs {
			if id == "" {
				return persistence.ErrScheduleCalendarSelection
			}
			ids[id] = true
		}
		for _, skip := range action.Skips {
			if skip.ScheduleID != "" {
				ids[skip.ScheduleID] = true
			}
		}
		for _, change := range action.Changes {
			if change.Skip.ScheduleID != "" {
				ids[change.Skip.ScheduleID] = true
			}
		}
		schedules := map[string]models.Schedule{}
		for id := range ids {
			var s models.Schedule
			err := exec.QueryRowContext(ctx, `SELECT s.id, s.run_at, s.timezone, s.local_time, s.monthly_day, s.occurrence_moves, s.repeat_type, s.repeat_interval, s.enabled, s.next_run FROM schedules s JOIN tasks t ON t.id = s.task_id WHERE s.id = ? AND t.project_id = ?`, id, projectID).Scan(&s.ID, &s.RunAt, &s.Timezone, &s.LocalTime, &s.MonthlyDay, (*occurrenceMoves)(&s.OccurrenceMoves), &s.RepeatType, &s.RepeatInterval, &s.Enabled, &s.NextRun)
			if errors.Is(err, sql.ErrNoRows) {
				return persistence.ErrScheduleCalendarSelection
			}
			if err != nil {
				return err
			}
			schedules[id] = s
		}
		switch action.Action {
		case "skip", "restore", "undo_skips":
			inverse.Action = "undo_skips"
			change := func(skip models.ScheduleSkip, present bool) error {
				changed, err := changeScheduleSkip(ctx, exec, projectID, skip, present)
				if err != nil {
					return err
				}
				if changed {
					inverse.Changes = append(inverse.Changes, models.ScheduleSkipChange{Skip: skip, Present: !present})
				}
				return nil
			}
			if action.Action == "undo_skips" {
				for i := len(action.Changes) - 1; i >= 0; i-- {
					c := action.Changes[i]
					if err := change(c.Skip, c.Present); err != nil {
						return err
					}
				}
				break
			}
			for _, requested := range action.Skips {
				rows, err := exec.QueryContext(ctx, `SELECT schedule_id,start_at,end_at,restored FROM schedule_skips WHERE project_id = ? AND start_at < ? AND end_at > ?`, projectID, requested.EndAt, requested.StartAt)
				if err != nil {
					return err
				}
				var overlapping []models.ScheduleSkip
				for rows.Next() {
					var skip models.ScheduleSkip
					if err := rows.Scan(&skip.ScheduleID, &skip.StartAt, &skip.EndAt, &skip.Restored); err != nil {
						rows.Close()
						return err
					}
					overlapping = append(overlapping, skip)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					return err
				}
				restoreProjectSkip := false
				for _, existing := range overlapping {
					if requested.ScheduleID != "" && existing.ScheduleID != requested.ScheduleID {
						if existing.ScheduleID == "" && !existing.Restored {
							restoreProjectSkip = true
						}
						continue
					}
					// A new skip only removes restore exceptions; restoring removes
					// exclusions and exceptions in the selected interval. Preserve
					// both sides of a partially intersecting day/hour exclusion.
					if action.Action == "skip" && !existing.Restored {
						continue
					}
					if err := change(existing, false); err != nil {
						return err
					}
					if existing.StartAt < requested.StartAt {
						before := existing
						before.EndAt = requested.StartAt
						if err := change(before, true); err != nil {
							return err
						}
					}
					if existing.EndAt > requested.EndAt {
						after := existing
						after.StartAt = requested.EndAt
						if err := change(after, true); err != nil {
							return err
						}
					}
				}
				if action.Action == "skip" {
					requested.Restored = false
					if err := change(requested, true); err != nil {
						return err
					}
				}
				if action.Action == "restore" && restoreProjectSkip {
					// A single subdaily run is displayed in an hour-wide card.
					// Restore only that run, leaving the blackout intact around it.
					s := schedules[requested.ScheduleID]
					if s.RepeatType.IsSubDaily() {
						first := s.ComputeNextRun(time.Unix(requested.StartAt, -1))
						if first != nil && first.Unix() < requested.EndAt {
							if next := s.ComputeNextRun(*first); next == nil || next.Unix() >= requested.EndAt {
								requested.StartAt, requested.EndAt = first.Unix(), first.Unix()+1
							}
						}
					}
					requested.Restored = true
					if err := change(requested, true); err != nil {
						return err
					}
				}
			}
		case "pause", "resume":
			enabled := action.Action == "resume"
			if enabled {
				inverse.Action = "pause"
			} else {
				inverse.Action = "resume"
			}
			for _, id := range action.ScheduleIDs {
				s := schedules[id]
				if s.Enabled == enabled {
					continue
				}
				next := s.NextRun
				if enabled && (next == nil || !next.After(now)) {
					next = s.ComputeNextRun(now)
				}
				if _, err := exec.ExecContext(ctx, `UPDATE schedules SET enabled = ?, next_run = ?, updated_at = ? WHERE id = ?`, enabled, next, now, id); err != nil {
					return err
				}
				inverse.ScheduleIDs = append(inverse.ScheduleIDs, id)
				s.Enabled = enabled
				schedules[id] = s
			}
		case "pause_all":
			result, err := exec.ExecContext(ctx, `INSERT OR IGNORE INTO schedule_project_pauses(project_id,started_at) VALUES(?,?)`, projectID, now.Unix())
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				inverse.Action = "resume_all"
			}
		case "resume_all":
			var started int64
			err := exec.QueryRowContext(ctx, `SELECT started_at FROM schedule_project_pauses WHERE project_id = ?`, projectID).Scan(&started)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			// Retain the elapsed pause as an exclusion so overdue occurrences cannot
			// catch up after a restart, even if no scheduler tick happened while paused.
			if now.Unix() > started {
				if _, err := exec.ExecContext(ctx, `INSERT OR IGNORE INTO schedule_skips(project_id,schedule_id,start_at,end_at) VALUES(?,'',?,?)`, projectID, started, now.Unix()); err != nil {
					return err
				}
			}
			// Reconcile missed starts even when no scheduler tick occurred during
			// the pause. Keep each schedule's independently enabled/paused state.
			if err := resumeSchedules(ctx, exec, "t.project_id = ?", projectID, now); err != nil {
				return err
			}
			if _, err := exec.ExecContext(ctx, `DELETE FROM schedule_project_pauses WHERE project_id = ?`, projectID); err != nil {
				return err
			}
			inverse.Action = "pause_all"
		default:
			return fmt.Errorf("%w: unknown action", persistence.ErrScheduleCalendarSelection)
		}
		return nil
	}()
	return inverse, err
}

// resumeTaskSchedules runs under the same write lock as restoration. Leave
// disabled schedules, future starts and already consumed one-offs untouched.
func resumeTaskSchedules(ctx context.Context, exec sqlExecutor, taskID string, now time.Time) error {
	return resumeSchedules(ctx, exec, "s.task_id = ?", taskID, normalizeScheduleTime(now).UTC())
}

func resumeSchedules(ctx context.Context, exec sqlExecutor, scope, id string, now time.Time) error {
	rows, err := exec.QueryContext(ctx, `SELECT s.id, s.run_at, s.timezone, s.local_time, s.monthly_day, s.occurrence_moves, s.repeat_type, s.repeat_interval, s.next_run FROM schedules s JOIN tasks t ON t.id = s.task_id WHERE `+scope+` AND s.enabled = 1 AND s.next_run IS NOT NULL AND s.next_run <= ?`, id, now)
	if err != nil {
		return err
	}
	var overdue []models.Schedule
	for rows.Next() {
		var schedule models.Schedule
		if err := rows.Scan(&schedule.ID, &schedule.RunAt, &schedule.Timezone, &schedule.LocalTime, &schedule.MonthlyDay, (*occurrenceMoves)(&schedule.OccurrenceMoves), &schedule.RepeatType, &schedule.RepeatInterval, &schedule.NextRun); err != nil {
			rows.Close()
			return err
		}
		overdue = append(overdue, schedule)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, schedule := range overdue {
		if _, err := exec.ExecContext(ctx, `UPDATE schedules SET next_run = ?, updated_at = ? WHERE id = ?`, schedule.ComputeNextRun(now), now, schedule.ID); err != nil {
			return err
		}
	}
	return nil
}

// SuppressedOccurrence is checked before either ordinary or automation dispatch.
// The returned boundary allows a skipped day/hour to advance in one scheduler tick.
func (r *ScheduleRepo) SuppressedOccurrence(ctx context.Context, scheduleID string, occurrence time.Time) (bool, time.Time, error) {
	return suppressedScheduleOccurrence(ctx, r.db, scheduleID, occurrence)
}

func suppressedScheduleOccurrence(ctx context.Context, exec sqlExecutor, scheduleID string, occurrence time.Time) (bool, time.Time, error) {
	var paused bool
	var end, restoredStart sql.NullInt64
	err := exec.QueryRowContext(ctx, `SELECT (s.enabled = 0 OR EXISTS(SELECT 1 FROM schedule_project_pauses p WHERE p.project_id = t.project_id)),
 (SELECT MAX(k.end_at) FROM schedule_skips k WHERE k.project_id = t.project_id AND k.restored = 0 AND k.start_at <= ? AND k.end_at > ?
 AND (k.schedule_id = s.id OR (k.schedule_id = '' AND NOT EXISTS (SELECT 1 FROM schedule_skips restored WHERE restored.project_id = t.project_id AND restored.schedule_id = s.id AND restored.restored = 1 AND restored.start_at <= ? AND restored.end_at > ?))))
 ,(SELECT MIN(restored.start_at) FROM schedule_skips restored WHERE restored.project_id = t.project_id AND restored.schedule_id = s.id AND restored.restored = 1 AND restored.start_at > ?)
 FROM schedules s JOIN tasks t ON t.id = s.task_id WHERE s.id = ?`, occurrence.Unix(), occurrence.Unix(), occurrence.Unix(), occurrence.Unix(), occurrence.Unix(), scheduleID).Scan(&paused, &end, &restoredStart)
	if errors.Is(err, sql.ErrNoRows) {
		return false, time.Time{}, nil
	}
	if err != nil {
		return false, time.Time{}, err
	}
	if paused {
		return true, time.Time{}, nil
	}
	// Never jump over a restored run when reconciling overdue exclusions.
	if end.Valid {
		if restoredStart.Valid && restoredStart.Int64 < end.Int64 {
			end.Int64 = restoredStart.Int64
		}
		return true, time.Unix(end.Int64, 0), nil
	}
	return false, time.Time{}, nil
}

// MoveOccurrences replaces the move map. Compare by original slot so a second
// drag, a return to the regular slot, and overlapping runs use the visible source.
func moveScheduleSkips(ctx context.Context, exec sqlExecutor, project string, before, after models.Schedule) error {
	moves := make(map[int64]int64)
	for original, dest := range after.OccurrenceMoves {
		source, ok := before.OccurrenceMoves[original]
		if !ok {
			source = original
		}
		if source != dest {
			moves[source] = dest
		}
	}
	for original, source := range before.OccurrenceMoves {
		if _, ok := after.OccurrenceMoves[original]; !ok {
			moves[source] = original
		}
	}
	// One-time and legacy calendar drags update the next run directly.
	if len(moves) == 0 && before.NextRun != nil && after.NextRun != nil && !before.NextRun.Equal(*after.NextRun) {
		moves[before.NextRun.Unix()] = after.NextRun.Unix()
	}

	// Clear both ends before transferring skips. An active run entering a
	// skipped card's hour must not inherit that card's skip. A grouped drag
	// can also use the same slot as both a source and a destination.
	slots := make(map[int64]struct{}, 2*len(moves))
	for source, dest := range moves {
		slots[source] = struct{}{}
		slots[dest] = struct{}{}
	}
	var pending []models.ScheduleSkip
	for slot := range slots {
		skipped, err := clearScheduleSkipAt(ctx, exec, project, before, slot)
		if err != nil {
			return err
		}
		dest, moved := moves[slot]
		if !moved {
			continue
		}
		// Only one-second restores follow an occurrence. Grouped Unskip
		// belongs to the hour, even when a run moves into or out of it.
		restored, err := changeScheduleSkip(ctx, exec, project, models.ScheduleSkip{
			ScheduleID: before.ID, StartAt: slot, EndAt: slot + 1, Restored: true,
		}, false)
		if err != nil {
			return err
		}
		if skipped || restored {
			pending = append(pending, models.ScheduleSkip{ScheduleID: before.ID, StartAt: dest, EndAt: dest + 1, Restored: restored && !skipped})
		}
	}
	for _, skip := range pending {
		if _, err := changeScheduleSkip(ctx, exec, project, skip, true); err != nil {
			return err
		}
	}
	return nil
}

// Clear only the overlapping range, keeping other occurrences in grouped cards.
func clearScheduleSkipAt(ctx context.Context, exec sqlExecutor, project string, before models.Schedule, start int64) (bool, error) {
	end := start + 1
	rows, err := exec.QueryContext(ctx, `DELETE FROM schedule_skips
            WHERE project_id=? AND schedule_id=? AND restored=0 AND start_at<? AND end_at>?
            RETURNING start_at,end_at`, project, before.ID, end, start)
	if err != nil {
		return false, err
	}
	windows, err := readScheduleSkipWindows(rows, before.ID)
	if err != nil {
		return false, err
	}

	// Preserve coverage for other runs in the same card.
	for _, window := range windows {
		for _, part := range []models.ScheduleSkip{
			{ScheduleID: before.ID, StartAt: window.StartAt, EndAt: start},
			{ScheduleID: before.ID, StartAt: end, EndAt: window.EndAt},
		} {
			if part.StartAt >= part.EndAt {
				continue
			}
			next := before.ComputeNextRun(time.Unix(part.StartAt, -1))
			if next != nil && next.Unix() < part.EndAt {
				if _, err := changeScheduleSkip(ctx, exec, project, part, true); err != nil {
					return false, err
				}
			}
		}
	}
	return len(windows) > 0, nil
}

func readScheduleSkipWindows(rows *sql.Rows, id string) ([]models.ScheduleSkip, error) {
	defer rows.Close()
	var skips []models.ScheduleSkip
	for rows.Next() {
		skip := models.ScheduleSkip{ScheduleID: id}
		if err := rows.Scan(&skip.StartAt, &skip.EndAt); err != nil {
			return nil, err
		}
		skips = append(skips, skip)
	}
	return skips, rows.Err()
}

// Move only pending schedule-specific skips. Project blackouts and their
// restore overrides describe absolute windows. Run before updating the row
// in the same write transaction so dispatch cannot see a half-applied edit.
func updateScheduleSkips(ctx context.Context, exec sqlExecutor, updated models.Schedule) error {
	id, zone, repeat, interval := updated.ID, updated.Timezone, updated.RepeatType, updated.RepeatInterval
	old := models.Schedule{ID: id}
	var project string
	err := exec.QueryRowContext(ctx, `SELECT t.project_id,s.timezone,s.run_at,s.local_time,s.monthly_day,s.repeat_type,s.repeat_interval,s.occurrence_moves
 FROM schedules s JOIN tasks t ON t.id=s.task_id WHERE s.id=? AND `+scheduleAccess(ctx, true), id).Scan(&project, &old.Timezone, &old.RunAt, &old.LocalTime, &old.MonthlyDay, &old.RepeatType, &old.RepeatInterval, (*occurrenceMoves)(&old.OccurrenceMoves))
	if errors.Is(err, sql.ErrNoRows) {
		return persistence.ErrNotFound
	}
	if err != nil {
		return err
	}
	// Hour-wide skip records describe the original runs. A start-only
	// edit can change those slots just as a new interval does.
	slotsChanged := old.RepeatType.IsSubDaily() && (old.RepeatType != repeat || old.RepeatInterval != interval || !old.RunAt.Equal(updated.RunAt))
	now := time.Now()
	// An explicit start can undo a drag even when the rule itself is unchanged.
	// Match the original slot in the new zone, just like WithExplicitStart.
	var returned map[int64][]int64
	if len(old.OccurrenceMoves) > 0 {
		previous := old
		if old.Timezone != zone {
			previous = old.WithRecurringTimezone(zone, now)
		}
		for slot, moved := range previous.OccurrenceMoves {
			if _, kept := updated.OccurrenceMoves[slot]; kept || moved <= now.Unix() {
				continue
			}
			// ComputeNextRun only enumerates recurring slots.
			run := &updated.RunAt
			if repeat != models.RepeatOnce {
				run = updated.ComputeNextRun(time.Unix(slot, -1))
			}
			if run != nil && run.Unix() == slot {
				if returned == nil {
					returned = make(map[int64][]int64)
				}
				returned[moved] = append(returned[moved], slot)
			}
		}
	}
	if !slotsChanged && old.Timezone == zone && len(returned) == 0 {
		return nil
	}
	loc, err := models.ScheduleLocation(zone)
	if err != nil {
		return err
	}
	// Only individual skips shift. Grouped Unskip stays open for the
	// original window, and single-run restores stay at their exact instant.
	rows, err := exec.QueryContext(ctx, `DELETE FROM schedule_skips
 WHERE project_id=? AND schedule_id=? AND restored=0 AND end_at>?
 RETURNING start_at,end_at`, project, id, now.Unix())
	if err != nil {
		return err
	}
	skips, err := readScheduleSkipWindows(rows, id)
	if err != nil {
		return err
	}
	// A moved run and a regular slot may shift differently across DST.
	if old.RepeatType.IsSubDaily() && (slotsChanged || len(old.OccurrenceMoves) > 0) {
		skips = originalSkippedRuns(old, skips)
	}
	for _, skip := range skips {
		if old.Timezone != zone {
			delta := old.SkipTimezoneShift(skip, loc, now)
			skip.StartAt += delta
			skip.EndAt += delta
		}
		if slots := returned[skip.StartAt]; len(slots) > 0 && skip.EndAt == skip.StartAt+1 {
			for _, slot := range slots {
				restoredSlot := models.ScheduleSkip{ScheduleID: id, StartAt: slot, EndAt: slot + 1}
				if _, err := changeScheduleSkip(ctx, exec, project, restoredSlot, true); err != nil {
					return err
				}
			}
			continue
		}
		if _, err := changeScheduleSkip(ctx, exec, project, skip, true); err != nil {
			return err
		}
	}
	return nil
}

// A calendar card covers a whole hour. When timing changes, keep
// only the runs that belonged to the old rule, including individual moves.
func originalSkippedRuns(old models.Schedule, windows []models.ScheduleSkip) []models.ScheduleSkip {
	var runs []models.ScheduleSkip
	moved := make(map[int64]bool, len(old.OccurrenceMoves))
	for _, actual := range old.OccurrenceMoves {
		moved[actual] = true
	}
	for _, window := range windows {
		if window.EndAt-window.StartAt == 1 {
			runs = append(runs, window)
			continue
		}
		for at := old.ComputeNextRun(time.Unix(window.StartAt, -1)); at != nil && at.Unix() < window.EndAt; at = old.ComputeNextRun(*at) {
			// Only consecutive regular slots are guaranteed to shift together.
			if n := len(runs); n > 0 && runs[n-1].EndAt == at.Unix() && !moved[at.Unix()] && !moved[at.Unix()-1] {
				runs[n-1].EndAt++
			} else {
				runs = append(runs, models.ScheduleSkip{ScheduleID: old.ID, StartAt: at.Unix(), EndAt: at.Unix() + 1})
			}
		}
	}
	return runs
}

// changeScheduleSkip is shared by user actions and their exact inverse. All
// callers run inside the same project-validated write transaction.
func changeScheduleSkip(ctx context.Context, exec sqlExecutor, projectID string, skip models.ScheduleSkip, present bool) (bool, error) {
	var result sql.Result
	var err error
	if present {
		result, err = exec.ExecContext(ctx, `INSERT OR IGNORE INTO schedule_skips(project_id,schedule_id,start_at,end_at,restored) VALUES(?,?,?,?,?)`, projectID, skip.ScheduleID, skip.StartAt, skip.EndAt, skip.Restored)
	} else {
		result, err = exec.ExecContext(ctx, `DELETE FROM schedule_skips WHERE project_id = ? AND schedule_id = ? AND start_at = ? AND end_at = ? AND restored = ?`, projectID, skip.ScheduleID, skip.StartAt, skip.EndAt, skip.Restored)
	}
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// A drag can change future runs without changing the occurrence being claimed.
// Read the recurrence under the same write lock that advances next_run.
func currentScheduleNextRun(ctx context.Context, exec sqlExecutor, schedule models.Schedule, from time.Time) (*time.Time, error) {
	var current models.Schedule
	err := exec.QueryRowContext(ctx, `SELECT run_at, timezone, local_time, monthly_day, occurrence_moves, repeat_type, repeat_interval
 FROM schedules WHERE id = ? AND task_id = ?`, schedule.ID, schedule.TaskID).Scan(
		&current.RunAt, &current.Timezone, &current.LocalTime, &current.MonthlyDay, (*occurrenceMoves)(&current.OccurrenceMoves), &current.RepeatType, &current.RepeatInterval)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // The guarded update will match no rows.
	}
	if err != nil {
		return nil, err
	}
	return current.ComputeNextRun(from), nil
}

// AdvanceRecurringIfCurrent skips missed runs on resume or while a task is running.
func (r *ScheduleRepo) AdvanceRecurringIfCurrent(ctx context.Context, schedule models.Schedule, now time.Time) (*time.Time, error) {
	var advanced *time.Time
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		next, err := currentScheduleNextRun(ctx, exec, schedule, now)
		if err != nil || next == nil {
			return err
		}
		changed, err := updateNextRunIfCurrent(ctx, exec, schedule.ID, schedule.TaskID, schedule.NextRun, next)
		if changed {
			advanced = next
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if advanced != nil {
		r.notifyTask(ctx, schedule.TaskID)
	}
	return advanced, nil
}

// Reactivate only as part of admitting a new occurrence. Check the saved
// cadence under the same lock, since it may have changed since the due scan.
func reactivateRecurringGoal(ctx context.Context, exec sqlExecutor, scheduleID, taskID string) (*models.TaskGoal, error) {
	goal, err := scanTaskGoal(exec.QueryRowContext(ctx, `UPDATE task_goals
		SET status = 'active', reason = 'reactivated for recurring run',
			blocker_key = '', blocker_count = 0, blocker_reason = '', blocker_last_seen_at = NULL,
			last_checked_at = NULL, achieved_at = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE task_id = ? AND status IN ('achieved', 'blocked')
			AND EXISTS (SELECT 1 FROM schedules s WHERE s.id = ? AND s.task_id = task_goals.task_id AND s.repeat_type <> 'once')
		RETURNING `+taskGoalSelectColumns, taskID, scheduleID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reactivating recurring task goal: %w", err)
	}
	return goal, nil
}

func publishRecurringGoal(ctx context.Context, broadcaster *events.Broadcaster, projectID string, goal *models.TaskGoal) {
	if broadcaster == nil || goal == nil {
		return
	}
	broadcaster.Publish(events.TaskEvent{
		Type: events.TaskGoalUpdated, ActorUserID: models.ActorUserID(ctx), ProjectID: projectID,
		TaskID: goal.TaskID, GoalID: goal.GoalID, GoalObjective: goal.Objective,
		Status: string(goal.Status), GoalStatus: string(goal.Status), GoalReason: goal.Reason,
	})
}

// ClaimCalendarOccurrence serializes ordinary dispatch admission with calendar
// mutations. A blackout committed before admission prevents dispatch; a run
// already admitted is not cancelled by a subsequent pause.
func (r *ScheduleRepo) ClaimCalendarOccurrence(ctx context.Context, schedule models.Schedule, now time.Time, next *time.Time) (bool, error) {
	if schedule.NextRun == nil {
		return false, nil
	}
	var reactivated *models.TaskGoal
	var goalProjectID string
	claimed := false
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		actor, _ := models.PrincipalFromContext(ctx)
		savedContext, err := slackScheduleContext(ctx, exec, schedule.ID, actor.UserID)
		if err != nil {
			return err
		}
		savedContext, err = discordScheduleContext(savedContext, exec, schedule.ID, actor.UserID)
		if err != nil {
			return err
		}
		ctx = savedContext
		runAsUserID := ""
		if p, ok := models.PrincipalFromContext(ctx); ok {
			var savedUser, projectID, createdVia string
			var mergeRequired bool
			if err := exec.QueryRowContext(ctx, `SELECT COALESCE(r.user_id,''),t.project_id,((t.auto_merge OR t.git_auto_action='create_pr') OR t.auto_merge_on_goal_achieved),t.created_via FROM schedules s JOIN tasks t ON t.id=s.task_id LEFT JOIN schedule_run_identities r ON r.schedule_id=s.id WHERE s.id=? AND s.task_id=?`, schedule.ID, schedule.TaskID).Scan(&savedUser, &projectID, &mergeRequired, &createdVia); err != nil {
				return err
			}
			mergeRequired = mergeRequired || createdVia == models.TaskOriginWebhook || persistence.IsAutomationTaskCreatedVia(createdVia)
			if (savedUser != "" && savedUser != p.UserID) || (savedUser == "" && p.UserID != models.BootstrapUserID) {
				return persistence.ErrProjectDenied
			}
			role, err := projectRole(ctx, exec, p.UserID, projectID)
			if err != nil {
				return err
			}
			if role != "owner" && role != "maintainer" && (role != "editor" || mergeRequired) {
				return persistence.ErrProjectDenied
			}
			runAsUserID = p.UserID
		}

		suppressed, _, err := suppressedScheduleOccurrence(ctx, exec, schedule.ID, *schedule.NextRun)
		if err != nil || suppressed {
			return err
		}
		next, err = currentScheduleNextRun(ctx, exec, schedule, now)
		if err != nil {
			return err
		}
		result, err := exec.ExecContext(ctx, `UPDATE schedules SET last_run = ?, next_run = ?, updated_at = datetime('now')
   WHERE id = ? AND task_id = ? AND enabled = 1 AND next_run = ? AND next_run <= ?
   AND NOT EXISTS (SELECT 1 FROM schedule_dispatch_admissions a WHERE a.task_id = schedules.task_id)
   AND NOT EXISTS (SELECT 1 FROM executions e WHERE e.task_id = schedules.task_id AND e.status IN ('running','queued'))
   AND NOT EXISTS (SELECT 1 FROM automation_task_run_reservations a WHERE a.task_id = schedules.task_id)
   AND EXISTS (SELECT 1 FROM tasks WHERE id = schedules.task_id AND archived_at IS NULL AND trashed_at IS NULL AND status NOT IN ('running','queued') AND NOT `+taskThreadInputOwnsAdmissionPredicate+`)`,
			normalizeScheduleTime(now), normalizeScheduleNextRun(next), schedule.ID, schedule.TaskID, normalizeScheduleTime(*schedule.NextRun), normalizeScheduleTime(now))
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		task, err := getTaskWithExecutor(ctx, exec, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ?`, schedule.TaskID)
		if err != nil {
			return err
		}
		if task.SharedWorker() {
			// Consume this occurrence without creating a run. Capacity is checked
			// at dispatch so a busy swarm can still queue the occurrence.
			if err := checkSharedWorker(ctx, exec, task.ID, true); errors.Is(err, errSwarmLeadCancelled) {
				return nil
			} else if err != nil {
				return err
			}
		}
		// Legacy conversation schedules enter the same runnable category atomically
		// with occurrence bookkeeping and execution reservation.
		category := task.Category
		if category != models.CategoryActive {
			category = models.CategoryScheduled
		}
		order := task.DisplayOrder
		if category != task.Category {
			if err := exec.QueryRowContext(ctx, `SELECT COALESCE(MAX(display_order), -1)+1 FROM tasks WHERE project_id = ? AND category = ?`, task.ProjectID, category).Scan(&order); err != nil {
				return err
			}
		} else if category == models.CategoryActive && task.Status != models.StatusPending {
			if err := exec.QueryRowContext(ctx, activeBoardTailOrderQuery, task.ProjectID).Scan(&order); err != nil {
				return err
			}
		}
		if _, err := exec.ExecContext(ctx, `UPDATE tasks SET status = 'pending', category = ?, display_order = ?, completed_at = NULL, updated_at = datetime('now') WHERE id = ?`, category, order, task.ID); err != nil {
			return err
		}
		var executionID *string
		if !task.LegacySwarmParent() {
			agent := ""
			if task.AgentID != nil {
				agent = *task.AgentID
			}
			execution := models.Execution{TaskID: task.ID, AgentConfigID: agent, Status: models.ExecQueued, PromptSent: task.Prompt, StartsNewContext: schedule.ClearContextOnStart}
			if err := createExecutionWithExecutor(ctx, exec, &execution); err != nil {
				return err
			}
			if err := copyChannelOrigin(ctx, exec, "schedule", schedule.ID, "execution", execution.ID); err != nil {
				return err
			}
			if err := snapshotSlackExecution(ctx, exec, execution.ID); err != nil {
				return err
			}
			if err := snapshotDiscordExecution(ctx, exec, execution.ID); err != nil {
				return err
			}
			executionID = &execution.ID
			if _, err := exec.ExecContext(ctx, `INSERT INTO execution_run_identities(execution_id,user_id) VALUES(?,?)`, execution.ID, runAsUserID); err != nil {
				return err
			}
		}
		if _, err := exec.ExecContext(ctx, `INSERT INTO schedule_dispatch_admissions(task_id,schedule_id,execution_id,starts_new_context,run_as_user_id) VALUES(?,?,?,?,?)`, task.ID, schedule.ID, executionID, schedule.ClearContextOnStart, runAsUserID); err != nil {
			return err
		}
		if runAsUserID != "" {
			if err := projectAudit(ctx, exec, task.ProjectID, runAsUserID, "schedule.dispatch", schedule.ID, `{}`); err != nil {
				return err
			}
		}
		goalProjectID = task.ProjectID
		reactivated, err = reactivateRecurringGoal(ctx, exec, schedule.ID, task.ID)
		if err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if err == nil && claimed {
		publishRecurringGoal(ctx, r.broadcaster, goalProjectID, reactivated)
	}
	return claimed && err == nil, err
}

// ReleaseCalendarOccurrence restores a failed planner admission only if no
// intervening scheduler or user edit has changed its occurrence state.
func (r *ScheduleRepo) ReleaseCalendarOccurrence(ctx context.Context, schedule models.Schedule, admittedAt time.Time, next *time.Time) error {
	return withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		result, err := exec.ExecContext(ctx, `UPDATE schedules SET last_run = ?, next_run = ?, updated_at = datetime('now') WHERE id = ? AND task_id = ? AND last_run = ? AND next_run IS ? AND EXISTS (SELECT 1 FROM schedule_dispatch_admissions a WHERE a.schedule_id = schedules.id)`, schedule.LastRun, schedule.NextRun, schedule.ID, schedule.TaskID, normalizeScheduleTime(admittedAt), normalizeScheduleNextRun(next))
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		_, err = exec.ExecContext(ctx, `DELETE FROM schedule_dispatch_admissions WHERE schedule_id = ?`, schedule.ID)
		return err
	})
}

// AdvanceSuppressedOccurrence rechecks the current blackout and advances under
// the same write lock as Unskip/Resume. A stale preflight cannot consume a run.
func (r *ScheduleRepo) AdvanceSuppressedOccurrence(ctx context.Context, schedule models.Schedule, now time.Time) (bool, error) {
	if schedule.NextRun == nil {
		return false, nil
	}
	suppressed := false
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		var until time.Time
		var err error
		suppressed, until, err = suppressedScheduleOccurrence(ctx, exec, schedule.ID, *schedule.NextRun)
		if err != nil || !suppressed {
			return err
		}
		from := now
		if !until.IsZero() && !until.After(now) {
			from = until.Add(-time.Nanosecond)
		}
		next, err := currentScheduleNextRun(ctx, exec, schedule, from)
		if err != nil {
			return err
		}
		_, err = exec.ExecContext(ctx, `UPDATE schedules SET next_run = ?, updated_at = datetime('now') WHERE id = ? AND task_id = ? AND enabled = 1 AND next_run = ?`, normalizeScheduleNextRun(next), schedule.ID, schedule.TaskID, normalizeScheduleTime(*schedule.NextRun))
		return err
	})
	return suppressed, err
}

func (r *ScheduleRepo) ListCalendarAdmissions(ctx context.Context) ([]persistence.ActiveLaneTaskAdmission, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT task_id, COALESCE(execution_id,''), starts_new_context, run_as_user_id FROM schedule_dispatch_admissions a
    WHERE a.schedule_id IS NULL OR EXISTS (SELECT 1 FROM schedules s JOIN tasks t ON t.id=s.task_id WHERE s.id=a.schedule_id AND t.archived_at IS NULL AND t.trashed_at IS NULL)`)
	if err != nil {
		return nil, err
	}
	var refs []struct {
		taskID, executionID, runAsUserID string
		clear                            bool
	}
	for rows.Next() {
		var ref struct {
			taskID, executionID, runAsUserID string
			clear                            bool
		}
		if err := rows.Scan(&ref.taskID, &ref.executionID, &ref.clear, &ref.runAsUserID); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, ref)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	var result []persistence.ActiveLaneTaskAdmission
	for _, ref := range refs {
		task, err := NewTaskRepo(r.db, nil).GetByID(ctx, ref.taskID)
		if err != nil {
			return nil, err
		}
		if task != nil && !task.Hidden() {
			task.StartsNewContext = ref.clear
			result = append(result, persistence.ActiveLaneTaskAdmission{Task: *task, ExecutionID: ref.executionID, RunAsUserID: ref.runAsUserID})
		}
	}
	return result, nil
}

// AdmitScheduledCalendarOccurrence keeps task board notifications on TaskRepo
// while ScheduleRepo owns the atomic schedule/execution reservation.
func (r *TaskRepo) AdmitScheduledCalendarOccurrence(ctx context.Context, schedule models.Schedule, now time.Time, next *time.Time) (bool, error) {
	schedules := &ScheduleRepo{db: r.db, broadcaster: r.broadcaster}
	claimed, err := schedules.ClaimCalendarOccurrence(ctx, schedule, now, next)
	if err != nil || !claimed {
		return claimed, err
	}
	if r.broadcaster != nil {
		task, err := r.GetByID(ctx, schedule.TaskID)
		if err == nil && task != nil {
			r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskBoardUpdated, TaskID: task.ID, TaskName: task.Title, ProjectID: task.ProjectID, Category: string(task.Category), Status: string(task.Status)})
		}
	}
	return true, nil
}
