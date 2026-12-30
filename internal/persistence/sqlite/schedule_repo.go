package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type ScheduleRepo struct {
	db          *sql.DB
	broadcaster *events.Broadcaster
}

// Notify after commit so subscribers can immediately read the new schedule.
func (r *ScheduleRepo) notifyTask(ctx context.Context, taskID string) {
	if r.broadcaster == nil || taskID == "" {
		return
	}
	var project string
	if err := r.db.QueryRowContext(context.WithoutCancel(ctx), `SELECT project_id FROM tasks WHERE id=? AND category NOT IN ('chat','page_chat')`, taskID).Scan(&project); err == nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskScheduleChanged, ProjectID: project, TaskID: taskID})
	}
}

func (r *ScheduleRepo) notifySchedule(ctx context.Context, id string) {
	if r.broadcaster == nil {
		return
	}
	var project, taskID string
	if err := r.db.QueryRowContext(context.WithoutCancel(ctx), `SELECT t.project_id,t.id FROM tasks t JOIN schedules s ON s.task_id=t.id WHERE s.id=? AND t.category NOT IN ('chat','page_chat')`, id).Scan(&project, &taskID); err == nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskScheduleChanged, ProjectID: project, TaskID: taskID})
	}
}

const (
	scheduleDiscoverySelectColumns = `s.id, s.task_id, s.run_at, s.timezone, s.local_time, s.monthly_day, s.occurrence_moves, s.repeat_type, s.repeat_interval, s.enabled, s.clear_context_on_start,
			 s.next_run, s.last_run, s.created_at, s.updated_at, t.title`
	scheduleDiscoveryOrderBy = `ORDER BY (s.next_run IS NULL), s.next_run ASC, s.created_at DESC, s.id ASC`
	// Matches the runtime list_schedules page cap. Larger, filtered, empty, or
	// single-page result sets keep the existing project/task-indexed join shape
	// because selective predicates can be cheaper than scanning the global order index.
	scheduleDiscoveryOrderedScanMaxLimit = 50
)

func NewScheduleRepo(db *sql.DB) *ScheduleRepo {
	return &ScheduleRepo{db: db}
}

func normalizeScheduleTime(value time.Time) time.Time {
	return value.Round(0)
}

func normalizeScheduleNextRun(nextRun *time.Time) *time.Time {
	if nextRun == nil {
		return nil
	}
	normalized := normalizeScheduleTime(*nextRun)
	return &normalized
}

func (r *ScheduleRepo) ListByTask(ctx context.Context, taskID string) ([]models.Schedule, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, task_id, run_at, timezone, local_time, monthly_day, occurrence_moves, repeat_type, repeat_interval, enabled, clear_context_on_start, next_run, last_run, created_at, updated_at
		 FROM schedules WHERE `+scheduleAccess(ctx, false)+` AND task_id = ? ORDER BY created_at DESC`, taskID)
	if err != nil {
		return nil, fmt.Errorf("listing schedules: %w", err)
	}
	defer rows.Close()
	return r.scanRows(rows)
}

func (r *ScheduleRepo) ListDue(ctx context.Context, now time.Time) ([]models.Schedule, error) {
	now = normalizeScheduleTime(now).UTC()
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, task_id, run_at, timezone, local_time, monthly_day, occurrence_moves, repeat_type, repeat_interval, enabled, clear_context_on_start, next_run, last_run, created_at, updated_at
		 FROM schedules WHERE `+scheduleAccess(ctx, false)+` AND enabled = 1 AND next_run IS NOT NULL AND next_run <= ?
         AND NOT EXISTS (SELECT 1 FROM tasks t WHERE t.id = schedules.task_id AND (t.archived_at IS NOT NULL OR t.trashed_at IS NOT NULL))
		 ORDER BY next_run ASC`, now)
	if err != nil {
		return nil, fmt.Errorf("listing due schedules: %w", err)
	}
	defer rows.Close()
	return r.scanRows(rows)
}

func (r *ScheduleRepo) ListByProject(ctx context.Context, projectID string) ([]models.Schedule, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT s.id, s.task_id, s.run_at, s.timezone, s.local_time, s.monthly_day, s.occurrence_moves, s.repeat_type, s.repeat_interval, s.enabled, s.clear_context_on_start,
		 s.next_run, s.last_run, s.created_at, s.updated_at
		 FROM schedules s
		 JOIN tasks t ON t.id = s.task_id
		 WHERE t.archived_at IS NULL AND t.trashed_at IS NULL AND `+analyticsProjectPredicate(ctx, "t.project_id", projectID)+`
		 ORDER BY s.next_run ASC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing project schedules: %w", err)
	}
	defer rows.Close()
	return r.scanRows(rows)
}

func (r *ScheduleRepo) ListByTaskIDs(ctx context.Context, taskIDs []string) (map[string][]models.Schedule, error) {
	if len(taskIDs) == 0 {
		return map[string][]models.Schedule{}, nil
	}
	placeholders := make([]byte, 0, len(taskIDs)*2-1)
	args := make([]interface{}, len(taskIDs))
	for i, id := range taskIDs {
		if i > 0 {
			placeholders = append(placeholders, ',')
		}
		placeholders = append(placeholders, '?')
		args[i] = id
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, task_id, run_at, timezone, local_time, monthly_day, occurrence_moves, repeat_type, repeat_interval, enabled, clear_context_on_start, next_run, last_run, created_at, updated_at
		 FROM schedules WHERE `+scheduleAccess(ctx, false)+` AND task_id IN (`+string(placeholders)+`) ORDER BY created_at DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("batch listing schedules: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]models.Schedule, len(taskIDs))
	for rows.Next() {
		var s models.Schedule
		if err := scanSchedule(rows, &s); err != nil {
			return nil, fmt.Errorf("scanning schedule: %w", err)
		}
		result[s.TaskID] = append(result[s.TaskID], s)
	}
	return result, rows.Err()
}

// ListSchedulesForDiscovery returns a bounded, deterministic page of schedules for
// a single project, plus the total number of matching rows for pagination. It never
// crosses project boundaries: the join on tasks.project_id enforces isolation.
//
// Ordering is deterministic: schedules with a pending next_run come first ordered by
// next_run ASC, then schedules without a next_run, all tie-broken by created_at DESC
// then id ASC.
func (r *ScheduleRepo) ListSchedulesForDiscovery(ctx context.Context, projectID string, filter persistence.ScheduleDiscoveryFilter) ([]persistence.ScheduleDiscoveryRow, int, error) {
	where := `t.archived_at IS NULL AND t.trashed_at IS NULL AND ` + analyticsProjectPredicate(ctx, "t.project_id", projectID)
	args := []any{projectID}
	hasFilters := false

	if taskID := strings.TrimSpace(filter.TaskID); taskID != "" {
		where += ` AND s.task_id = ?`
		args = append(args, taskID)
		hasFilters = true
	}
	if title := strings.TrimSpace(filter.Title); title != "" {
		titlePattern := escapeSQLLikePatternLiteral(title)
		where += ` AND t.title LIKE ? ESCAPE '\'`
		args = append(args, "%"+titlePattern+"%")
		hasFilters = true
	}
	if filter.Enabled != nil {
		where += ` AND s.enabled = ?`
		args = append(args, *filter.Enabled)
		hasFilters = true
	}

	var total int
	if err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schedules s JOIN tasks t ON t.id = s.task_id WHERE `+where, args...).
		Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting schedules for discovery: %w", err)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 20
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	if total == 0 {
		return nil, 0, nil
	}
	useOrderedScan := !hasFilters && offset == 0 && limit <= scheduleDiscoveryOrderedScanMaxLimit && total > limit

	selectArgs := append([]any{}, args...)
	selectArgs = append(selectArgs, limit)
	if !useOrderedScan {
		selectArgs = append(selectArgs, offset)
	}

	rows, err := r.db.QueryContext(ctx, scheduleDiscoverySelectSQL(where, useOrderedScan), selectArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing schedules for discovery: %w", err)
	}
	defer rows.Close()

	var out []persistence.ScheduleDiscoveryRow
	for rows.Next() {
		var row persistence.ScheduleDiscoveryRow
		if err := scanSchedule(rows, &row.Schedule, &row.TaskTitle); err != nil {
			return nil, 0, fmt.Errorf("scanning schedule for discovery: %w", err)
		}
		out = append(out, row)
	}
	return out, total, rows.Err()
}

func scheduleDiscoverySelectSQL(where string, orderedScan bool) string {
	scheduleSource := `schedules s`
	limitClause := `LIMIT ? OFFSET ?`
	if orderedScan {
		scheduleSource = `schedules s INDEXED BY idx_schedules_discovery_order`
		limitClause = `LIMIT ?`
	}
	return `SELECT ` + scheduleDiscoverySelectColumns + `
			 FROM ` + scheduleSource + ` JOIN tasks t ON t.id = s.task_id
			 WHERE ` + where + `
			 ` + scheduleDiscoveryOrderBy + `
			 ` + limitClause
}

func (r *ScheduleRepo) GetByID(ctx context.Context, id string) (*models.Schedule, error) {
	var s models.Schedule
	err := scanSchedule(r.db.QueryRowContext(ctx,
		`SELECT id, task_id, run_at, timezone, local_time, monthly_day, occurrence_moves, repeat_type, repeat_interval, enabled, clear_context_on_start, next_run, last_run, created_at, updated_at
		 FROM schedules WHERE `+scheduleAccess(ctx, false)+` AND id = ?`, id), &s)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting schedule: %w", err)
	}
	return &s, nil
}

func (r *ScheduleRepo) Create(ctx context.Context, s *models.Schedule) error {
	if err := models.ValidateScheduleRepeatInterval(s.RepeatInterval); err != nil {
		return fmt.Errorf("creating schedule: %w", err)
	}
	s.RunAt = normalizeScheduleTime(s.RunAt)
	s.NextRun = normalizeScheduleNextRun(s.NextRun)
	// Compute initial next_run
	if s.NextRun == nil {
		t := s.RunAt
		s.NextRun = &t
	}
	run, preserve := persistence.PendingRunForSchedule(ctx, s.TaskID)
	var admission *persistence.ActiveLaneTaskAdmission
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		if err := requireTaskEdit(ctx, exec, s.TaskID, false); err != nil {
			return err
		}
		if err := authorizeSlackTaskMutation(ctx, exec, s.TaskID); err != nil {
			return err
		}
		// The insert trigger replaces Active with Scheduled. Capture only an
		// existing ordinary admission, never a task waiting for its first timer.
		var pending *models.Task
		if preserve {
			var err error
			pending, err = getTaskWithExecutor(ctx, exec, `SELECT `+taskSelectColumns+` FROM tasks WHERE id=? AND category='active' AND status='pending' AND archived_at IS NULL AND trashed_at IS NULL`, s.TaskID)
			if err != nil {
				return err
			}
		}
		err := exec.QueryRowContext(ctx,
			`INSERT INTO schedules (id, task_id, run_at, timezone, local_time, monthly_day, repeat_type, repeat_interval, enabled, clear_context_on_start, next_run)
		 VALUES (lower(hex(randomblob(16))), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 RETURNING id, created_at, updated_at`,
			s.TaskID, s.RunAt, s.Timezone, s.LocalTime, s.MonthlyDay, s.RepeatType, s.RepeatInterval, s.Enabled, s.ClearContextOnStart, s.NextRun).
			Scan(&s.ID, &s.CreatedAt, &s.UpdatedAt)
		if err != nil {
			return fmt.Errorf("creating schedule: %w", err)
		}
		if pending != nil {
			pending.Category = models.CategoryScheduled
			admission, err = reserveScheduledRun(run.RunContext, exec, pending)
			if err != nil {
				return err
			}
		}
		if err := copyChannelOrigin(ctx, exec, "task", s.TaskID, "schedule", s.ID); err != nil {
			return err
		}
		if err := snapshotDiscordSchedule(ctx, exec, s.ID); err != nil {
			return err
		}
		if p, ok := models.PrincipalFromContext(ctx); ok {
			if _, err := exec.ExecContext(ctx, `INSERT INTO schedule_run_identities(schedule_id,user_id) VALUES(?,?)`, s.ID, p.UserID); err != nil {
				return err
			}
			var projectID string
			if err := exec.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, s.TaskID).Scan(&projectID); err != nil {
				return err
			}
			role, err := projectRole(ctx, exec, p.UserID, projectID)
			if err != nil {
				return err
			}
			if role != "editor" && role != "maintainer" && role != "owner" {
				return persistence.ErrProjectDenied
			}
			if err := snapshotSlackSchedule(ctx, exec, s.ID); err != nil {
				return err
			}
			return projectAudit(ctx, exec, projectID, p.UserID, "schedule.run_as", s.ID, `{}`)
		}
		return nil
	})
	if err == nil {
		if admission != nil {
			run.Submit(admission.Task, admission.ExecutionID)
		}
		r.notifyTask(ctx, s.TaskID)
	}
	return err
}

func (r *ScheduleRepo) Update(ctx context.Context, s *models.Schedule) error {
	if err := models.ValidateScheduleRepeatInterval(s.RepeatInterval); err != nil {
		return fmt.Errorf("updating schedule: %w", err)
	}
	s.RunAt = normalizeScheduleTime(s.RunAt)
	s.NextRun = normalizeScheduleNextRun(s.NextRun)
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		if err := updateScheduleSkips(ctx, exec, *s); err != nil {
			return err
		}
		result, err := exec.ExecContext(ctx, `UPDATE schedules SET run_at = ?, timezone = ?, local_time = ?, monthly_day = ?, repeat_type = ?, repeat_interval = ?,
			enabled = ?, clear_context_on_start = ?, next_run = ?, updated_at = datetime('now')
		 WHERE `+scheduleAccess(ctx, true)+` AND id = ?`,
			s.RunAt, s.Timezone, s.LocalTime, s.MonthlyDay, s.RepeatType, s.RepeatInterval, s.Enabled, s.ClearContextOnStart, s.NextRun, s.ID)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return persistence.ErrNotFound
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("updating schedule: %w", err)
	}
	r.notifySchedule(ctx, s.ID)
	return nil
}

// UpdateBatchForProject atomically reloads and updates schedules in the
// selected scope. Reloading after the immediate transaction acquires the writer lock
// prevents stale caller snapshots from overwriting scheduler or policy changes.
// Only movement-owned fields are written, preserving each schedule's enabled state.
func (r *ScheduleRepo) UpdateBatchForProject(ctx context.Context, projectID string, scheduleIDs []string, move func(*models.Schedule) error) error {
	if len(scheduleIDs) == 0 {
		return nil
	}
	changed := map[string]bool{}
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		for _, scheduleID := range scheduleIDs {
			var schedule models.Schedule
			var ownerProjectID string
			err := scanSchedule(exec.QueryRowContext(ctx,
				`SELECT s.id, s.task_id, s.run_at, s.timezone, s.local_time, s.monthly_day, s.occurrence_moves, s.repeat_type, s.repeat_interval, s.enabled,
				        s.clear_context_on_start, s.next_run, s.last_run, s.created_at, s.updated_at, t.project_id
				 FROM schedules s JOIN tasks t ON t.id = s.task_id
				 WHERE s.id = ? AND `+editableProjectPredicate(ctx, "t.project_id", projectID)+``, scheduleID, projectID), &schedule, &ownerProjectID)
			if err == sql.ErrNoRows {
				return fmt.Errorf("updating schedule %s in batch: schedule not owned by project", scheduleID)
			}
			if err != nil {
				return fmt.Errorf("loading schedule %s in batch: %w", scheduleID, err)
			}
			changed[schedule.TaskID] = true
			before := schedule
			if err := move(&schedule); err != nil {
				return fmt.Errorf("moving schedule %s in batch: %w", scheduleID, err)
			}
			if err := moveScheduleSkips(ctx, exec, ownerProjectID, before, schedule); err != nil {
				return fmt.Errorf("moving schedule skips: %w", err)
			}
			schedule.RunAt = normalizeScheduleTime(schedule.RunAt)
			schedule.NextRun = normalizeScheduleNextRun(schedule.NextRun)
			moves := "{}"
			if len(schedule.OccurrenceMoves) > 0 {
				encoded, err := json.Marshal(schedule.OccurrenceMoves)
				if err != nil {
					return err
				}
				moves = string(encoded)
			}
			result, err := exec.ExecContext(ctx,
				`UPDATE schedules SET run_at = ?, next_run = ?, occurrence_moves = ?, updated_at = datetime('now')
				 WHERE `+scheduleAccess(ctx, true)+` AND id = ? AND EXISTS (
				  SELECT 1 FROM tasks WHERE tasks.id = schedules.task_id AND `+editableProjectPredicate(ctx, "tasks.project_id", projectID)+`
				 )`, schedule.RunAt, schedule.NextRun, moves, schedule.ID, projectID)
			if err != nil {
				return fmt.Errorf("updating schedule %s in batch: %w", schedule.ID, err)
			}
			rows, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("checking schedule %s batch update: %w", schedule.ID, err)
			}
			if rows != 1 {
				return fmt.Errorf("updating schedule %s in batch: schedule changed while moving", schedule.ID)
			}
		}
		return nil
	})
	if err == nil {
		for id := range changed {
			r.notifyTask(ctx, id)
		}
	}
	return err
}

// The timing update triggers clear exceptions for the old series. Restore
// compatible moves in the same transaction as the new rule.
func restoreScheduleMoves(ctx context.Context, exec sqlExecutor, id string, start time.Time, moves map[int64]int64) error {
	if moves == nil {
		return nil
	}
	encoded, err := json.Marshal(moves)
	if err != nil {
		return err
	}
	// Selecting the original start of a moved run can leave every rule field
	// unchanged. The trigger then leaves the old map intact. Remove the start
	// exception and pending moves before the start without replacing later drags.
	_, moved := moves[start.Unix()]
	_, err = exec.ExecContext(ctx, `UPDATE schedules SET occurrence_moves = CASE
		WHEN occurrence_moves = '{}' THEN ? ELSE json_patch(occurrence_moves, (
			SELECT json_group_object(key, NULL) FROM json_each(occurrence_moves)
			WHERE key = CAST(? AS TEXT) OR (value > unixepoch() AND value < ?)
		)) END
		WHERE id = ? AND (occurrence_moves = '{}' OR (next_run = run_at AND NOT ?))`,
		string(encoded), start.Unix(), start.Unix(), id, moved)
	return err
}

// UpdateForTask updates timing and schedule-owned policy only while the row is
// still owned by the supplied task. It deliberately leaves enabled unchanged:
// stale timing snapshots must not restore a pause that won the race.
func (r *ScheduleRepo) UpdateForTask(ctx context.Context, s *models.Schedule, taskID string) error {
	err := r.withScheduleAction(ctx, s.ID, taskID, "slack.schedule_updated", func(exec sqlExecutor) error {
		if err := models.ValidateScheduleRepeatInterval(s.RepeatInterval); err != nil {
			return fmt.Errorf("updating schedule: %w", err)
		}
		s.RunAt = normalizeScheduleTime(s.RunAt)
		s.NextRun = normalizeScheduleNextRun(s.NextRun)
		if err := updateScheduleSkips(ctx, exec, *s); err != nil {
			return err
		}
		result, err := exec.ExecContext(ctx,
			`UPDATE schedules SET run_at = ?, timezone = ?, local_time = ?, monthly_day = ?, repeat_type = ?, repeat_interval = ?,
			clear_context_on_start = ?, next_run = ?, updated_at = datetime('now')
		 WHERE `+scheduleAccess(ctx, true)+` AND id = ? AND task_id = ?`,
			s.RunAt, s.Timezone, s.LocalTime, s.MonthlyDay, s.RepeatType, s.RepeatInterval, s.ClearContextOnStart, s.NextRun, s.ID, taskID)
		if err != nil {
			return fmt.Errorf("updating schedule: %w", err)
		}
		rowsAffected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("checking schedule update: %w", err)
		}
		if rowsAffected == 0 {
			return persistence.ErrNotFound
		}
		return restoreScheduleMoves(ctx, exec, s.ID, s.RunAt, s.OccurrenceMoves)
	})
	if err == nil {
		r.notifyTask(ctx, taskID)
	}
	return err
}

func (r *ScheduleRepo) UpdateClearContextOnStart(ctx context.Context, id, taskID string, clearContextOnStart bool) error {
	err := r.withScheduleAction(ctx, id, taskID, "slack.schedule_updated", func(exec sqlExecutor) error {
		_, err := exec.ExecContext(ctx,
			`UPDATE schedules SET clear_context_on_start = ?, updated_at = datetime('now') WHERE `+scheduleAccess(ctx, true)+` AND id = ? AND task_id = ?`,
			clearContextOnStart, id, taskID)
		if err != nil {
			return fmt.Errorf("updating schedule clear context on start: %w", err)
		}
		return nil
	})
	if err == nil {
		r.notifyTask(ctx, taskID)
	}
	return err
}

func (r *ScheduleRepo) MarkRan(ctx context.Context, id string, lastRun time.Time, nextRun *time.Time) error {
	lastRun = normalizeScheduleTime(lastRun)
	nextRun = normalizeScheduleNextRun(nextRun)
	_, err := execBoundSQLite(ctx, r.db,
		`UPDATE schedules SET last_run = ?, next_run = ?, updated_at = datetime('now') WHERE `+scheduleAccess(ctx, true)+` AND id = ? AND enabled = 1`,
		lastRun, nextRun, id)
	if err != nil {
		return fmt.Errorf("marking schedule ran: %w", err)
	}
	return nil
}

// UpdateNextRunIfCurrent advances an enabled schedule only if its ownership and
// next-run value are unchanged since the caller read it. This prevents a stale
// resume from overwriting a scheduler advancement or another schedule edit.
func (r *ScheduleRepo) UpdateNextRunIfCurrent(ctx context.Context, id, taskID string, expected, nextRun *time.Time) (bool, error) {
	var changed bool
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		var err error
		changed, err = updateNextRunIfCurrent(ctx, exec, id, taskID, expected, nextRun)
		return err
	})
	if changed && err == nil {
		r.notifyTask(ctx, taskID)
	}
	return changed && err == nil, err
}

func updateNextRunIfCurrent(ctx context.Context, exec sqlExecutor, id, taskID string, expected, nextRun *time.Time) (bool, error) {
	where := scheduleAccess(ctx, true) + ` AND id = ? AND task_id = ? AND enabled = 1`
	var nextRunValue *time.Time
	if nextRun != nil {
		normalized := normalizeScheduleTime(*nextRun)
		nextRunValue = &normalized
	}
	args := []interface{}{nextRunValue, id, taskID}
	if expected == nil {
		where += ` AND next_run IS NULL`
	} else {
		where += ` AND (next_run = ? OR next_run LIKE ?)`
		normalized := normalizeScheduleTime(*expected)
		legacyPrefix := expected.Round(0).Format("2006-01-02 15:04:05.999999999 -0700 MST") + "%"
		args = append(args, normalized, legacyPrefix)
	}
	result, err := exec.ExecContext(ctx,
		`UPDATE schedules SET next_run = ?, updated_at = datetime('now') WHERE `+where,
		args...)
	if err != nil {
		return false, fmt.Errorf("updating schedule next run: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("checking schedule next-run update: %w", err)
	}
	return rowsAffected > 0, nil
}

func (r *ScheduleRepo) Delete(ctx context.Context, id string) error {
	var taskID string
	err := r.withScheduleAction(ctx, id, "", "slack.schedule_deleted", func(exec sqlExecutor) error {
		err := exec.QueryRowContext(ctx, `DELETE FROM schedules WHERE `+scheduleAccess(ctx, true)+` AND id = ? RETURNING task_id`, id).Scan(&taskID)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return fmt.Errorf("deleting schedule: %w", err)
		}
		return nil
	})
	if err == nil {
		r.notifyTask(ctx, taskID)
	}
	return err
}

func (r *ScheduleRepo) ToggleEnabled(ctx context.Context, id string, enabled bool) error {
	_, err := execBoundSQLite(ctx, r.db,
		`UPDATE schedules SET enabled = ?, updated_at = datetime('now') WHERE `+scheduleAccess(ctx, true)+` AND id = ?`,
		enabled, id)
	if err != nil {
		return fmt.Errorf("toggling schedule: %w", err)
	}
	r.notifySchedule(ctx, id)
	return nil
}

// SetEnabledForTask changes only the enabled flag and returns the exact row
// changed. Re-enabling a fired one-time schedule is rejected by the predicate
// instead of persisting an enabled schedule with no due occurrence.
func (r *ScheduleRepo) SetEnabledForTask(ctx context.Context, id, taskID string, enabled bool) (*models.Schedule, error) {
	where := `id = ? AND task_id = ?`
	args := []interface{}{enabled, id, taskID}
	if enabled {
		where += ` AND (repeat_type <> ? OR next_run IS NOT NULL)`
		args = append(args, models.RepeatOnce)
	}
	var s models.Schedule
	err := r.withScheduleAction(ctx, id, taskID, "slack.schedule_enabled", func(exec sqlExecutor) error {
		return scanSchedule(exec.QueryRowContext(ctx,
			`UPDATE schedules SET enabled = ?, updated_at = datetime('now') WHERE `+where+`
		 RETURNING id, task_id, run_at, timezone, local_time, monthly_day, occurrence_moves, repeat_type, repeat_interval, enabled, clear_context_on_start,
		           next_run, last_run, created_at, updated_at`,
			args...), &s)
	})
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("setting schedule enabled: %w", err)
	}
	r.notifyTask(ctx, taskID)
	return &s, nil
}

// ToggleEnabledForTask flips the enabled flag atomically while retaining the
// schedule's timing fields. The task ownership predicate prevents a stale or
// foreign schedule ID from changing another task's schedule.
func (r *ScheduleRepo) ToggleEnabledForTask(ctx context.Context, id, taskID string) (*models.Schedule, error) {
	var s models.Schedule
	err := scanSchedule(queryRowBoundSQLite(ctx, r.db,
		`UPDATE schedules
		 SET enabled = CASE WHEN enabled = 1 THEN 0 ELSE 1 END, updated_at = datetime('now')
		 WHERE id = ? AND task_id = ? AND `+scheduleAccess(ctx, true)+`
		   AND (enabled = 1 OR repeat_type <> ? OR next_run IS NOT NULL)
		 RETURNING id, task_id, run_at, timezone, local_time, monthly_day, occurrence_moves, repeat_type, repeat_interval, enabled, clear_context_on_start,
		           next_run, last_run, created_at, updated_at`,
		id, taskID, models.RepeatOnce), &s)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("toggling schedule enabled: %w", err)
	}
	r.notifyTask(ctx, taskID)
	return &s, nil
}

func (r *ScheduleRepo) DeleteOrphan(ctx context.Context, id, taskID string) error {
	_, err := execBoundSQLite(ctx, r.db,
		`DELETE FROM schedules
		 WHERE id = ? AND task_id = ? AND NOT EXISTS (SELECT 1 FROM tasks WHERE tasks.id = schedules.task_id)`,
		id, taskID)
	if err != nil {
		return fmt.Errorf("deleting orphan schedule: %w", err)
	}
	return nil
}

func (r *ScheduleRepo) scanRows(rows *sql.Rows) ([]models.Schedule, error) {
	var schedules []models.Schedule
	for rows.Next() {
		var s models.Schedule
		if err := scanSchedule(rows, &s); err != nil {
			return nil, fmt.Errorf("scanning schedule: %w", err)
		}
		schedules = append(schedules, s)
	}
	return schedules, rows.Err()
}

// scanSchedule decodes a full schedule projection, optionally followed by joined fields.
func scanSchedule(row rowScanner, s *models.Schedule, trailing ...any) error {
	destinations := []any{
		&s.ID, &s.TaskID, &s.RunAt, &s.Timezone, &s.LocalTime, &s.MonthlyDay, (*occurrenceMoves)(&s.OccurrenceMoves), &s.RepeatType, &s.RepeatInterval,
		&s.Enabled, &s.ClearContextOnStart, &s.NextRun, &s.LastRun, &s.CreatedAt, &s.UpdatedAt,
	}
	return row.Scan(append(destinations, trailing...)...)
}

func scheduleAccess(ctx context.Context, edit bool) string {
	if persistence.ServerMaintenance(ctx) {
		return "1=1"
	}
	return `task_id IN (SELECT id FROM tasks WHERE ` + accessibleProjectPredicate(ctx, "project_id", edit) + `)`
}

type occurrenceMoves map[int64]int64

func (m *occurrenceMoves) Scan(src any) error {
	*m = nil
	if src == nil || src == "{}" {
		return nil
	}
	text, ok := src.(string)
	if !ok {
		return fmt.Errorf("invalid schedule moves type %T", src)
	}
	return json.Unmarshal([]byte(text), m)
}
