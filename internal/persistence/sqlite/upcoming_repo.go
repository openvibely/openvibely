package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/models"
)

type UpcomingRepo struct {
	db *sql.DB
}

func NewUpcomingRepo(db *sql.DB) *UpcomingRepo {
	return &UpcomingRepo{db: db}
}

// UpcomingTaskRow is an intermediate struct for scanning joined task+agent+schedule data
type UpcomingTaskRow struct {
	// Task fields
	TaskID       string
	ProjectID    string
	Title        string
	Category     string
	Priority     int
	Status       string
	Prompt       string // Bounded to upcomingTaskPromptPreviewLen chars; only used for a truncated UI preview.
	AgentID      *string
	Tag          string
	DisplayOrder int
	CreatedAt    time.Time
	UpdatedAt    time.Time
	// Agent name
	AgentName *string
	// Schedule fields (nullable)
	ScheduleID      *string
	RunAt           *time.Time
	Timezone        string
	RepeatType      *string
	RepeatInterval  *int
	ScheduleEnabled *bool
	NextRun         *time.Time
	LastRun         *time.Time
}

// upcomingTaskPromptPreviewLen bounds the prompt text selected by Pulse
// dashboard list queries. web/templates/pages/upcoming.templ only ever
// renders a 200-char truncated preview (truncatePrompt(bt.Task.Prompt, 200)),
// so selecting/scanning the full prompt column for every row wastes time and
// memory. SUBSTR(t.prompt, 1, N) always returns at most N characters, so
// truncatePrompt on this preview matches truncating the full prompt.
const upcomingTaskPromptPreviewLen = 200

// upcomingBlockedTasksLimit bounds the blocked dependency rows shared by the
// browser Pulse page and the compact view_pulse runtime response. TaskSummary
// still reports the aggregate blocked count when more rows exist than can be
// rendered in either projection.
const upcomingBlockedTasksLimit = 200

// upcomingTaskListColumns is the shared task and agent projection used by all
// Pulse task-list queries. The prompt is deliberately bounded because these
// rows only populate the dashboard preview.
const upcomingTaskListColumns = `t.id, t.project_id, t.title, t.category, t.priority, t.status, SUBSTR(t.prompt, 1, ?),
	t.agent_id, t.tag, t.display_order, t.created_at, t.updated_at,
	ac.name AS agent_name`

const upcomingTaskListWithoutScheduleColumns = `NULL, NULL, '', NULL, NULL, NULL, NULL, NULL`

const upcomingTaskListScheduleColumns = `s.id, s.run_at, COALESCE(s.timezone,''), s.repeat_type, s.repeat_interval, s.enabled, s.next_run, s.last_run`

const upcomingRunningTasksQuery = `SELECT ` + upcomingTaskListColumns + `,
	` + upcomingTaskListWithoutScheduleColumns + `
 FROM tasks t
 LEFT JOIN agent_configs ac ON ac.id = t.agent_id
 WHERE t.project_id = ? AND t.archived_at IS NULL AND t.trashed_at IS NULL AND t.status = 'running' AND t.category NOT IN ('chat','page_chat')
 ORDER BY t.updated_at DESC`

const upcomingWaitingActiveTasksQuery = `SELECT ` + upcomingTaskListColumns + `,
	` + upcomingTaskListWithoutScheduleColumns + `
 FROM tasks t
 LEFT JOIN agent_configs ac ON ac.id = t.agent_id
 WHERE t.project_id = ? AND t.archived_at IS NULL AND t.trashed_at IS NULL AND t.category = 'active' AND t.status IN ('pending', 'queued')
 ORDER BY t.priority DESC, t.display_order ASC`

const upcomingBlockedTasksQuery = `SELECT ` + upcomingTaskListColumns + `,
	` + upcomingTaskListWithoutScheduleColumns + `
 FROM tasks t
 LEFT JOIN agent_configs ac ON ac.id = t.agent_id
 WHERE t.project_id = ? AND t.archived_at IS NULL AND t.trashed_at IS NULL AND t.category NOT IN ('chat','page_chat') AND t.status = 'blocked'
 ORDER BY t.priority DESC, t.display_order ASC, t.updated_at ASC, t.id ASC
 LIMIT ?`

const upcomingScheduledTasksQuery = `SELECT ` + upcomingTaskListColumns + `,
	` + upcomingTaskListScheduleColumns + `
 FROM tasks t
 JOIN schedules s ON s.task_id = t.id
 LEFT JOIN agent_configs ac ON ac.id = t.agent_id
 WHERE t.project_id = ? AND t.archived_at IS NULL AND t.trashed_at IS NULL AND s.enabled = 1 AND s.next_run IS NOT NULL AND s.next_run <= ?
 ORDER BY s.next_run ASC`

// ListRunningTasks returns tasks currently being executed for a project
func (r *UpcomingRepo) ListRunningTasks(ctx context.Context, projectID string) ([]models.UpcomingTask, error) {
	tasks, err := r.listUpcomingTasks(ctx, upcomingRunningTasksQuery, upcomingTaskPromptPreviewLen, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing running tasks: %w", err)
	}
	return tasks, nil
}

// ListWaitingActiveTasks returns active work waiting for execution in the
// existing priority/display order. It is a read-only projection of pending and
// queued tasks; task admission and queue behavior remain elsewhere.
func (r *UpcomingRepo) ListWaitingActiveTasks(ctx context.Context, projectID string) ([]models.UpcomingTask, error) {
	tasks, err := r.listUpcomingTasks(ctx, upcomingWaitingActiveTasksQuery, upcomingTaskPromptPreviewLen, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing waiting active tasks: %w", err)
	}
	return tasks, nil
}

// ListBlockedTasks returns tasks waiting for a parent or orchestration gate in
// deterministic priority/display order. It is a read-only projection and does
// not make blocked tasks runnable.
func (r *UpcomingRepo) ListBlockedTasks(ctx context.Context, projectID string) ([]models.UpcomingTask, error) {
	tasks, err := r.listUpcomingTasks(ctx, upcomingBlockedTasksQuery, upcomingTaskPromptPreviewLen, projectID, upcomingBlockedTasksLimit)
	if err != nil {
		return nil, fmt.Errorf("listing blocked tasks: %w", err)
	}
	return tasks, nil
}

// ListUpcomingScheduledTasks returns scheduled tasks with a future next_run
func (r *UpcomingRepo) ListUpcomingScheduledTasks(ctx context.Context, projectID string, until time.Time) ([]models.UpcomingTask, error) {
	tasks, err := r.listUpcomingTasks(ctx, upcomingScheduledTasksQuery, upcomingTaskPromptPreviewLen, projectID, until)
	if err != nil {
		return nil, fmt.Errorf("listing upcoming scheduled tasks: %w", err)
	}
	return tasks, nil
}

func (r *UpcomingRepo) listUpcomingTasks(ctx context.Context, query string, args ...any) ([]models.UpcomingTask, error) {
	query = strings.ReplaceAll(query, "t.project_id = ?", analyticsProjectPredicate(ctx, "t.project_id", stringArg(args, 1)))
	rows, err := r.db.QueryContext(ctx, catalogScope(ctx)+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return r.scanUpcomingTasks(rows)
}

// historyOutputPreviewLen is the maximum characters of output fetched for the
// Reflection/History page. The template renders at most 300 chars via
// truncatePrompt, so selecting the full output column (50–500 KB) wastes
// bandwidth and memory. SUBSTR always returns at most this many characters.
const historyOutputPreviewLen = 400

// historyErrorPreviewLen is the maximum characters of e.error_message fetched.
// The template renders at most 200 chars, so we cap at 250 to leave a margin.
const historyErrorPreviewLen = 250

// historyExecutionLimit caps results returned by ListRecentExecutions to avoid
// multi-MB reads on high-volume projects.
const historyExecutionLimit = 200

// Render a few ordered display items first. If fewer than four exist, only
// pending stream text can follow them. If four short items do not cover the
// preview, fall back to the complete projection. SQLite length and substr
// both count characters, unlike the byte offsets used for reconnects.
var historyOutputSQL = strings.ReplaceAll(`(SELECT CASE
 WHEN n < 4 THEN prefix || `+streamOutputSQL+`
 WHEN length(prefix) >= ? THEN prefix
 ELSE `+displayOutputSQL+` END
 FROM (SELECT count(*) AS n, COALESCE(group_concat(rendered, ''), '') AS prefix
 FROM (`+orderedDisplayItemsSQL+` LIMIT 4)))`, "executions.id", "e.id")

// ListRecentExecutions returns executions completed within the given time range
func (r *UpcomingRepo) ListRecentExecutions(ctx context.Context, projectID string, since time.Time) ([]models.HistoryExecution, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT e.id, e.task_id, COALESCE(e.agent_config_id, ''), e.status,
			SUBSTR(`+historyOutputSQL+`, 1, ?),
			SUBSTR(e.error_message, 1, ?),
			e.tokens_used, e.duration_ms, e.started_at, e.completed_at,
			t.title as task_title, t.project_id,
			COALESCE(ac.name, '') as agent_name
		 FROM executions e
		 JOIN tasks t ON t.id = e.task_id
		 LEFT JOIN agent_configs ac ON ac.id = e.agent_config_id
		 WHERE `+analyticsProjectPredicate(ctx, "t.project_id", projectID)+` AND t.category NOT IN ('chat','page_chat') AND e.started_at >= ?
		 ORDER BY e.started_at DESC
		 LIMIT ?`,
		historyOutputPreviewLen, historyOutputPreviewLen, historyErrorPreviewLen, projectID, since, historyExecutionLimit)
	if err != nil {
		return nil, fmt.Errorf("listing recent executions: %w", err)
	}
	defer rows.Close()

	var results []models.HistoryExecution
	for rows.Next() {
		var de models.HistoryExecution
		if err := rows.Scan(
			&de.Execution.ID, &de.Execution.TaskID, &de.Execution.AgentConfigID,
			&de.Execution.Status, &de.Execution.Output,
			&de.Execution.ErrorMessage, &de.Execution.TokensUsed, &de.Execution.DurationMs,
			&de.Execution.StartedAt, &de.Execution.CompletedAt,
			&de.TaskTitle, &de.ProjectID, &de.AgentName,
		); err != nil {
			return nil, fmt.Errorf("scanning history execution: %w", err)
		}
		results = append(results, de)
	}
	return results, rows.Err()
}

// GetHistorySummary returns aggregate metrics for executions in a time range
func (r *UpcomingRepo) GetHistorySummary(ctx context.Context, projectID string, since time.Time) (models.HistorySummary, error) {
	var s models.HistorySummary
	var avgDuration float64
	err := r.db.QueryRowContext(ctx,
		`SELECT
			COUNT(*) as total,
			COALESCE(SUM(CASE WHEN e.status = 'completed' THEN 1 ELSE 0 END), 0) as success,
			COALESCE(SUM(CASE WHEN e.status = 'failed' THEN 1 ELSE 0 END), 0) as failure,
			COALESCE(SUM(CASE WHEN e.status = 'cancelled' THEN 1 ELSE 0 END), 0) as cancelled,
			COALESCE(SUM(e.duration_ms), 0) as total_duration,
			COALESCE(AVG(CASE WHEN e.duration_ms > 0 THEN e.duration_ms END), 0) as avg_duration
		 FROM executions e
		 JOIN tasks t ON t.id = e.task_id
		 WHERE `+analyticsProjectPredicate(ctx, "t.project_id", projectID)+` AND t.category NOT IN ('chat','page_chat') AND e.started_at >= ?`,
		projectID, since).
		Scan(&s.TotalExecutions, &s.SuccessCount, &s.FailureCount, &s.CancelledCount,
			&s.TotalDurationMs, &avgDuration)
	if err != nil {
		return s, fmt.Errorf("getting history summary: %w", err)
	}
	s.AvgDurationMs = int64(avgDuration)
	return s, nil
}

// GetTaskSummary returns high-level task metrics for the Pulse dashboard
func (r *UpcomingRepo) GetTaskSummary(ctx context.Context, projectID string, now time.Time) (*models.TaskSummary, error) {
	s := &models.TaskSummary{}

	// Get counts by status (excluding chat and completed-category tasks)
	rows, err := r.db.QueryContext(ctx,
		`SELECT status, COUNT(*) FROM tasks
		 WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+` AND archived_at IS NULL AND trashed_at IS NULL AND category NOT IN ('chat','page_chat')
		 GROUP BY status`, projectID)
	if err != nil {
		return nil, fmt.Errorf("getting task status counts: %w", err)
	}
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning status count: %w", err)
		}
		switch models.TaskStatus(status) {
		case models.StatusPending:
			s.PendingCount = count
		case models.StatusQueued:
			s.QueuedCount = count
		case models.StatusRunning:
			s.RunningCount = count
		case models.StatusCompleted:
			s.CompletedCount = count
		case models.StatusFailed:
			s.FailedCount = count
		case models.StatusBlocked:
			s.BlockedCount = count
		}
	}
	rows.Close()

	// Get counts by category (excluding chat)
	rows, err = r.db.QueryContext(ctx,
		`SELECT category, COUNT(*) FROM tasks
		 WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+` AND archived_at IS NULL AND trashed_at IS NULL AND category NOT IN ('chat','page_chat')
		 GROUP BY category`, projectID)
	if err != nil {
		return nil, fmt.Errorf("getting task category counts: %w", err)
	}
	for rows.Next() {
		var category string
		var count int
		if err := rows.Scan(&category, &count); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning category count: %w", err)
		}
		switch models.TaskCategory(category) {
		case models.CategoryActive:
			s.ActiveCount = count
		case models.CategoryBacklog:
			s.BacklogCount = count
		case models.CategoryScheduled:
			s.ScheduledCount = count
		}
	}
	rows.Close()

	// Get counts by priority for non-completed tasks (active + backlog + scheduled)
	rows, err = r.db.QueryContext(ctx,
		`SELECT priority, COUNT(*) FROM tasks
		 WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+` AND archived_at IS NULL AND trashed_at IS NULL AND category IN ('active', 'backlog', 'scheduled')
		   AND status NOT IN ('completed', 'cancelled')
		 GROUP BY priority`, projectID)
	if err != nil {
		return nil, fmt.Errorf("getting task priority counts: %w", err)
	}
	for rows.Next() {
		var priority, count int
		if err := rows.Scan(&priority, &count); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning priority count: %w", err)
		}
		switch priority {
		case 4:
			s.UrgentCount = count
		case 3:
			s.HighCount = count
		case 2:
			s.NormalCount = count
		case 1:
			s.LowCount = count
		}
		s.TotalPending += count
	}
	rows.Close()

	// Get scheduled task counts: today, this week, overdue
	endOfToday := time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, 0, now.Location())
	endOfWeek := now.AddDate(0, 0, 7)

	err = r.db.QueryRowContext(ctx,
		`SELECT
			COALESCE(SUM(CASE WHEN s.next_run <= ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN s.next_run <= ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN s.next_run < ? THEN 1 ELSE 0 END), 0)
		 FROM tasks t
		 JOIN schedules s ON s.task_id = t.id
		 WHERE `+analyticsProjectPredicate(ctx, "t.project_id", projectID)+` AND t.archived_at IS NULL AND t.trashed_at IS NULL AND s.enabled = 1 AND s.next_run IS NOT NULL`,
		endOfToday, endOfWeek, now, projectID).
		Scan(&s.ScheduledToday, &s.ScheduledThisWeek, &s.OverdueCount)
	if err != nil {
		return nil, fmt.Errorf("getting schedule counts: %w", err)
	}

	return s, nil
}

func (r *UpcomingRepo) scanUpcomingTasks(rows *sql.Rows) ([]models.UpcomingTask, error) {
	var results []models.UpcomingTask
	for rows.Next() {
		var row UpcomingTaskRow
		if err := rows.Scan(
			&row.TaskID, &row.ProjectID, &row.Title, &row.Category, &row.Priority,
			&row.Status, &row.Prompt, &row.AgentID, &row.Tag, &row.DisplayOrder,
			&row.CreatedAt, &row.UpdatedAt,
			&row.AgentName,
			&row.ScheduleID, &row.RunAt, &row.Timezone, &row.RepeatType, &row.RepeatInterval,
			&row.ScheduleEnabled, &row.NextRun, &row.LastRun,
		); err != nil {
			return nil, fmt.Errorf("scanning upcoming task: %w", err)
		}

		bt := models.UpcomingTask{
			Task: models.Task{
				ID:           row.TaskID,
				ProjectID:    row.ProjectID,
				Title:        row.Title,
				Category:     models.TaskCategory(row.Category),
				Priority:     row.Priority,
				Status:       models.TaskStatus(row.Status),
				Prompt:       row.Prompt,
				AgentID:      row.AgentID,
				Tag:          models.TaskTag(row.Tag),
				DisplayOrder: row.DisplayOrder,
				CreatedAt:    row.CreatedAt,
				UpdatedAt:    row.UpdatedAt,
			},
		}
		if row.AgentName != nil {
			bt.AgentName = *row.AgentName
		} else {
			bt.AgentName = "Default Agent"
		}
		if row.NextRun != nil {
			bt.NextRun = row.NextRun
		}
		if row.ScheduleID != nil {
			bt.Schedule = &models.Schedule{
				ID:             *row.ScheduleID,
				TaskID:         row.TaskID,
				RepeatType:     models.RepeatType(*row.RepeatType),
				RepeatInterval: *row.RepeatInterval,
				Enabled:        *row.ScheduleEnabled,
				NextRun:        row.NextRun,
				LastRun:        row.LastRun,
			}
			if row.RunAt != nil {
				bt.Schedule.RunAt = *row.RunAt
				bt.Schedule.Timezone = row.Timezone
			}
		}

		results = append(results, bt)
	}
	return results, rows.Err()
}
