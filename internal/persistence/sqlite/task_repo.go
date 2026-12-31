package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/openvibely/openvibely/internal/channel"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	sqlitedriver "modernc.org/sqlite"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite/internal/modeldefaults"
	"github.com/openvibely/openvibely/internal/taskmention"
)

// TaskExecutionHistoryCutoff is the run admission watermark used to reject a
// stale cancellation before it can touch an in-process callback or queue.
func (r *TaskRepo) TaskExecutionHistoryCutoff(ctx context.Context, taskID string) (int64, error) {
	var cutoff int64
	if err := r.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(history_order), 0)
		FROM executions WHERE task_id = ?`, taskID).Scan(&cutoff); err != nil {
		return 0, fmt.Errorf("loading task execution cutoff: %w", err)
	}
	return cutoff, nil
}

const taskSelectColumns = `id, project_id, title, category, priority, status, prompt, agent_id, model_selection, agent_definition_id, tag, display_order, parent_task_id, chain_config, swarm_role, swarm_status, swarm_config, swarm_sequence, worktree_path, worktree_branch, auto_merge, auto_merge_on_goal_achieved, git_auto_action, git_auto_trigger, git_auto_run, git_auto_error, auto_pr_target_url, merge_target_branch, merge_status, base_branch, base_commit_sha, lineage_depth, created_via, telegram_chat_id, created_at, updated_at, completed_at, archived_at, trashed_at, restored_active`

// activeTaskAdmissionSelectColumns contains only the task fields needed by the
// scheduler to order, log, route, and enqueue active pending work. Full task
// payloads remain on the authoritative worker claim/detail path.
const activeTaskAdmissionSelectColumns = `id, project_id, title, category, priority, status, agent_id, agent_definition_id, parent_task_id, swarm_role, swarm_status`

const activeTaskAdmissionQuery = `SELECT ` + activeTaskAdmissionSelectColumns + `
		 FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL AND category = 'active' AND status = 'pending'
		 AND NOT EXISTS (SELECT 1 FROM schedule_dispatch_admissions a WHERE a.task_id = tasks.id)
           AND NOT EXISTS (SELECT 1 FROM task_computer_sessions c WHERE c.task_id = tasks.id AND c.handoff_kind <> '')
		 AND NOT EXISTS (SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id = tasks.id)
		 AND NOT EXISTS (SELECT 1 FROM executions e WHERE e.task_id = tasks.id AND e.status IN ('queued', 'running'))
		 AND NOT ` + taskThreadInputOwnsAdmissionPredicate + `
		 ORDER BY priority DESC, display_order ASC, created_at ASC`

// Only a live Goal Agent hook or a goal-originated follow-up signals automatic
// work. A saved active goal can outlive a terminal failure. Prefer an admitted
// continuation over its still-finishing after_complete hook.
const goalProgressColumn = `, COALESCE((SELECT COALESCE(
    (SELECT 'queued' FROM thread_inputs i WHERE i.task_id=g.task_id
        AND i.input_status='pending' AND i.input_mode='queued' AND i.source='system_agent'
        AND i.origin_agent='goal' AND (i.goal_id='' OR i.goal_id=g.goal_id) LIMIT 1),
    (SELECT e.status FROM executions e JOIN execution_run_identities r ON r.execution_id=e.id
        WHERE e.task_id=g.task_id AND e.status IN ('queued','running') AND r.goal_continuation=1
        AND (r.goal_id='' OR r.goal_id=g.goal_id) ORDER BY e.started_at DESC,e.rowid DESC LIMIT 1),
    CASE WHEN tasks.status='failed' AND (SELECT l.status FROM lifecycle_executions l
        WHERE l.task_id=g.task_id AND l.when_slot='after_complete' AND l.skill_key='evaluate_task_goal'
        ORDER BY l.started_at DESC,l.rowid DESC LIMIT 1)='running' THEN 'evaluating' END
    ) FROM task_goals g WHERE g.task_id=tasks.id AND g.status='active'), '') AS goal_progress`

var boardGoalProgressColumn = strings.ReplaceAll(goalProgressColumn, "tasks.", "t.")

const taskThreadRenderMetadataColumns = `id, project_id, category, status, agent_id, model_selection, agent_definition_id`

const taskDetailActionMetadataColumns = `id, status`

// chatTaskContextQuery contains only the task fields used by the external-channel
// Chat context formatter. Prompt is bounded in SQLite so the scanner can never
// materialize an entire task description for this path. The chain projection
// walks only the root and child_chain_config objects, validates the same known
// JSON field types that encoding/json accepts (including null and case-insensitive
// keys), and reconstructs only the fields the formatter reads. Null duplicate scalar
// fields are ignored during extraction because encoding/json leaves an existing scalar
// unchanged when a later duplicate value is null. Invalid JSON or
// invalid known field types become the same disabled configuration that
// ParseChainConfig returns for malformed input.
func chatTaskContextQuery(ctx context.Context) string {
	// Restrict both the recursive chain input and the final task projection.
	project := "t.project_id = ? AND (" + accessibleProjectPredicate(ctx, "t.project_id", false) + ")"
	return `WITH RECURSIVE
	chain_json AS (
		SELECT t.id AS task_id, tree.id AS node_id, tree.parent, tree.key, tree.type, tree.value
		FROM tasks t
		JOIN json_tree(CASE WHEN json_valid(t.chain_config) THEN t.chain_config ELSE 'null' END) AS tree ON TRUE
		WHERE t.archived_at IS NULL AND t.trashed_at IS NULL AND ` + project + ` AND t.category != 'chat' AND t.category != 'page_chat'
	),
	chain_nodes(task_id, node_id) AS (
		SELECT task_id, node_id
		FROM chain_json
		WHERE parent IS NULL AND type = 'object'
		UNION ALL
		SELECT child.task_id, child.node_id
		FROM chain_json child
		JOIN chain_nodes parent ON parent.task_id = child.task_id AND parent.node_id = child.parent
		WHERE lower(CAST(child.key AS TEXT)) = 'child_chain_config' AND child.type = 'object'
	),
	chain_projection AS (
		SELECT root.task_id,
			CASE WHEN root.type = 'object'
				AND NOT EXISTS (
					SELECT 1
					FROM chain_json field
					JOIN chain_nodes node ON node.task_id = field.task_id AND node.node_id = field.parent
					WHERE field.task_id = root.task_id
						AND lower(CAST(field.key AS TEXT)) IN (
							'enabled', 'trigger', 'child_agent_id', 'child_model', 'child_category',
							'child_title', 'child_prompt_prefix', 'child_task_id',
							'child_automation_node_key', 'child_chain_config'
						)
						AND (
							(lower(CAST(field.key AS TEXT)) = 'enabled' AND field.type NOT IN ('true', 'false', 'null'))
							OR (lower(CAST(field.key AS TEXT)) IN (
								'trigger', 'child_agent_id', 'child_model', 'child_category', 'child_title',
								'child_prompt_prefix', 'child_task_id', 'child_automation_node_key'
							) AND field.type NOT IN ('text', 'null'))
							OR (lower(CAST(field.key AS TEXT)) = 'child_chain_config' AND field.type NOT IN ('object', 'null'))
						)
				)
			THEN json_object(
				'enabled', json(CASE WHEN COALESCE((
					SELECT field.value
					FROM chain_json field
						WHERE field.task_id = root.task_id AND field.parent = root.node_id
							AND lower(CAST(field.key AS TEXT)) = 'enabled'
							AND field.type != 'null'
						ORDER BY field.node_id DESC LIMIT 1
				), 0) != 0 THEN 'true' ELSE 'false' END),
				'trigger', COALESCE((
					SELECT field.value
					FROM chain_json field
						WHERE field.task_id = root.task_id AND field.parent = root.node_id
							AND lower(CAST(field.key AS TEXT)) = 'trigger'
							AND field.type != 'null'
						ORDER BY field.node_id DESC LIMIT 1
				), ''),
				'child_title', COALESCE((
					SELECT field.value
					FROM chain_json field
						WHERE field.task_id = root.task_id AND field.parent = root.node_id
							AND lower(CAST(field.key AS TEXT)) = 'child_title'
							AND field.type != 'null'
						ORDER BY field.node_id DESC LIMIT 1
				), '')
			)
			ELSE '{}'
			END AS chain_config
		FROM chain_json root
		WHERE root.parent IS NULL
	)
	SELECT t.id, t.title, t.category, t.priority, t.status, substr(t.prompt, 1, 501), t.agent_id, t.tag, t.parent_task_id,
		COALESCE(chain_projection.chain_config, '{}')
	FROM tasks t
	LEFT JOIN chain_projection ON chain_projection.task_id = t.id
	WHERE t.archived_at IS NULL AND t.trashed_at IS NULL AND ` + project + ` AND t.category != 'chat' AND t.category != 'page_chat'
	ORDER BY t.display_order ASC, t.created_at ASC`
}

const worktreeCleanupTaskSelectColumns = `id, project_id, status, swarm_role, swarm_status, worktree_path, worktree_branch, auto_merge_on_goal_achieved, git_auto_action, git_auto_trigger, git_auto_run, git_auto_error, merge_target_branch, merge_status`

const swarmChildTaskSelectColumns = `id, project_id, title, category, priority, status, agent_id, model_selection, agent_definition_id, tag, display_order, parent_task_id, swarm_role, swarm_status, swarm_config, swarm_sequence, worktree_path, worktree_branch, auto_merge, auto_merge_on_goal_achieved, git_auto_action, git_auto_trigger, git_auto_run, git_auto_error, merge_target_branch, merge_status, base_branch, base_commit_sha, lineage_depth, created_via, telegram_chat_id, created_at, updated_at, completed_at,
 EXISTS(SELECT 1 FROM executions e WHERE e.task_id=tasks.id AND e.status IN ('queued','running')),
 EXISTS(SELECT 1 FROM thread_inputs i WHERE i.task_id=tasks.id AND i.scope='task_thread' AND i.input_status='pending')`

const scheduleCalendarTaskSelectColumns = `t.id, t.project_id, t.title, t.category, t.status`

func scheduleCalendarQuery(ctx context.Context, projectID string) string {
	return `SELECT ` + scheduleCalendarTaskSelectColumns + `,
		 s.id, s.task_id, s.run_at, COALESCE(s.timezone,''), COALESCE(s.local_time,''), COALESCE(s.monthly_day,0), s.occurrence_moves, s.repeat_type, s.repeat_interval, s.enabled, s.clear_context_on_start, s.next_run, s.last_run, s.created_at, s.updated_at,
		 COALESCE(automation_node.name, '')
		 FROM tasks t
		 LEFT JOIN schedules s ON t.id = s.task_id
		 LEFT JOIN automation_trigger_owners automation_owner ON automation_owner.schedule_id = s.id AND automation_owner.project_id = t.project_id
		 LEFT JOIN automation_nodes automation_node ON automation_node.id = automation_owner.node_id
			AND automation_node.version_id = automation_owner.version_id
			AND automation_node.automation_id = automation_owner.automation_id
			AND automation_node.project_id = automation_owner.project_id
		 WHERE t.archived_at IS NULL AND t.trashed_at IS NULL AND ` + analyticsProjectPredicate(ctx, "t.project_id", projectID) + ` AND (t.category = 'scheduled' OR s.id IS NOT NULL)`
}

const taskSelectColumnsWithGoal = `t.id, t.project_id, t.title, t.category, t.priority, t.status, t.prompt, t.agent_id, t.model_selection, t.agent_definition_id, t.tag, t.display_order, t.parent_task_id, t.chain_config, t.swarm_role, t.swarm_status, t.swarm_config, t.swarm_sequence, t.worktree_path, t.worktree_branch, t.auto_merge, t.auto_merge_on_goal_achieved, t.git_auto_action, t.git_auto_trigger, t.git_auto_run, t.git_auto_error, t.auto_pr_target_url, t.merge_target_branch, t.merge_status, t.base_branch, t.base_commit_sha, t.lineage_depth, t.created_via, t.telegram_chat_id,
				EXISTS(SELECT 1 FROM task_goals g WHERE g.task_id = t.id AND g.status != 'cleared') AS has_goal,
				EXISTS(SELECT 1 FROM task_goals g WHERE g.task_id = t.id AND g.status = 'achieved') AS goal_met,
				EXISTS(SELECT 1 FROM task_pull_requests pr WHERE pr.task_id = t.id AND lower(trim(pr.pr_state)) = 'open') AS has_open_pull_request,
				0 AS automation_capacity_queued,
				0 AS worker_capacity_queued, '' AS board_execution_id,
				t.created_at, t.updated_at, t.completed_at, t.archived_at, t.trashed_at, t.restored_active`

const BoardPromptPreviewCodePoints = models.BoardPromptPreviewCodePoints

// Each mention occupies at least two visible characters (@x). Read enough
// for their link markup, 128-character IDs and a final label crossing the cutoff.
const boardMentionReadLimit = BoardPromptPreviewCodePoints + (BoardPromptPreviewCodePoints/2)*(len("[](ov://task/)")+128) + 512

const workerCapacityQueuedColumn = `((t.status = 'running' OR (t.category='scheduled' AND t.status='pending' AND EXISTS(SELECT 1 FROM schedule_dispatch_admissions a WHERE a.task_id=t.id))) AND EXISTS(SELECT 1 FROM executions e WHERE e.task_id = t.id AND e.status = 'queued' AND e.is_followup = 0 AND e.dispatch_id IS NULL)
	AND NOT EXISTS(SELECT 1 FROM executions e WHERE e.task_id = t.id AND e.status = 'running')) AS worker_capacity_queued`

var taskBoardSelectColumnsWithGoal = fmt.Sprintf(`t.id, t.project_id, t.title, t.category, t.priority, t.status,
                CASE WHEN instr(substr(t.prompt, 1, %[1]d), '[') > 0 THEN substr(t.prompt, 1, %[2]d)
                     ELSE substr(t.prompt, 1, %[1]d) END, t.agent_id, t.model_selection, t.agent_definition_id, t.tag, t.display_order, t.parent_task_id, t.chain_config, t.swarm_role, t.swarm_status, t.swarm_config, t.swarm_sequence, t.worktree_path, t.worktree_branch, t.auto_merge, t.auto_merge_on_goal_achieved, t.git_auto_action, t.git_auto_trigger, t.git_auto_run, t.git_auto_error, t.auto_pr_target_url, t.merge_target_branch, t.merge_status, t.base_branch, t.base_commit_sha, t.lineage_depth, t.created_via, t.telegram_chat_id,
					EXISTS(SELECT 1 FROM task_goals g WHERE g.task_id = t.id AND g.status != 'cleared') AS has_goal,
					EXISTS(SELECT 1 FROM task_goals g WHERE g.task_id = t.id AND g.status = 'achieved') AS goal_met,
				EXISTS(SELECT 1 FROM task_pull_requests pr WHERE pr.task_id = t.id AND lower(trim(pr.pr_state)) = 'open') AS has_open_pull_request,
					EXISTS(SELECT 1 FROM automation_dispatch_outbox d
						JOIN automation_task_run_reservations r ON r.dispatch_id = d.id AND r.task_id = d.task_id
					WHERE d.task_id = t.id AND d.execution_id IS NULL AND d.status IN ('pending', 'processing', 'submitted')) AS automation_capacity_queued,
					`+workerCapacityQueuedColumn+`,
                COALESCE((SELECT e.id FROM executions e WHERE e.task_id=t.id ORDER BY e.started_at DESC,e.rowid DESC LIMIT 1),'') AS board_execution_id,
				t.created_at, t.updated_at, t.completed_at, t.archived_at, t.trashed_at, t.restored_active`, BoardPromptPreviewCodePoints, boardMentionReadLimit)

// taskReferenceSelectColumns contains only fields needed to resolve a terminal
// task reference and render its selector metadata. Detail-only payloads such as
// worktree paths, swarm configuration, merge state, and timestamps are omitted.
var taskReferenceSelectColumns = fmt.Sprintf(`t.id, t.project_id, t.title, t.category, t.priority, t.status, substr(t.prompt, 1, %d), t.agent_id, t.agent_definition_id, t.tag, t.display_order, t.parent_task_id,
				CASE WHEN json_type(CASE WHEN json_valid(t.chain_config) THEN t.chain_config ELSE '{}' END, '$.enabled') = 'true' THEN 1 ELSE 0 END AS chain_enabled,
				t.swarm_role,
				EXISTS(SELECT 1 FROM tasks child
					WHERE child.project_id = t.project_id AND child.parent_task_id = t.id
						AND child.swarm_role IN ('planner', 'worker', 'reviewer', 'merger', 'integrator')
						AND child.status IN ('running', 'pending', 'queued')) AS has_runnable_swarm_child,
				EXISTS(SELECT 1 FROM task_goals g WHERE g.task_id = t.id AND g.status != 'cleared') AS has_goal,
				EXISTS(SELECT 1 FROM automation_dispatch_outbox d
					JOIN automation_task_run_reservations r ON r.dispatch_id = d.id AND r.task_id = d.task_id
					WHERE d.task_id = t.id AND d.execution_id IS NULL AND d.status IN ('pending', 'processing', 'submitted')) AS automation_capacity_queued`, BoardPromptPreviewCodePoints)

type TaskRepo struct {
	thumbnailCleanup
	db          *sql.DB
	broadcaster *events.Broadcaster
	executions  *ExecutionRepo
}

func NewTaskRepo(db *sql.DB, broadcaster *events.Broadcaster) *TaskRepo {
	return &TaskRepo{
		db:          db,
		broadcaster: broadcaster,
	}
}

func (r *TaskRepo) ListByProject(ctx context.Context, projectID string, category string) ([]models.Task, error) {
	return r.ListByProjectWithSort(ctx, projectID, category, "")
}

// ListChatContextByProject returns the bounded, project-scoped task rows needed
// by external-channel Chat context. Chat-category tasks are excluded here just
// as BuildChatContextWithAgentDefinitions excludes them before formatting.
func (r *TaskRepo) ListChatContextByProject(ctx context.Context, projectID string) ([]persistence.ChatTaskContextRow, error) {
	rows, err := r.db.QueryContext(ctx, chatTaskContextQuery(ctx), projectID, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing chat task context: %w", err)
	}
	defer rows.Close()

	contextRows := make([]persistence.ChatTaskContextRow, 0)
	for rows.Next() {
		var row persistence.ChatTaskContextRow
		if err := rows.Scan(&row.ID, &row.Title, &row.Category, &row.Priority, &row.Status,
			&row.PromptPreview, &row.AgentID, &row.Tag, &row.ParentTaskID, &row.ChainConfig); err != nil {
			return nil, fmt.Errorf("scanning chat task context: %w", err)
		}
		contextRows = append(contextRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating chat task context: %w", err)
	}
	return contextRows, nil
}

// NormalizeProjectedActiveTerminalTasks moves all projected active terminal
// tasks in one project-scoped transaction without hydrating full task rows. The
// row_number allocation preserves the order used by the full project listing.
func (r *TaskRepo) NormalizeProjectedActiveTerminalTasks(ctx context.Context, projectID string) ([]persistence.ProjectedTaskCategoryChange, error) {
	changes := make([]persistence.ProjectedTaskCategoryChange, 0)
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		rows, err := exec.QueryContext(ctx, `WITH candidates AS (
				SELECT id, ROW_NUMBER() OVER (ORDER BY display_order ASC, created_at ASC) - 1 AS backlog_offset
				FROM tasks
				WHERE archived_at IS NULL AND trashed_at IS NULL AND restored_active=0 AND project_id = ? AND category = ? AND status IN (?, ?)
			), backlog_tail AS (
				SELECT COALESCE(MAX(display_order), -1) AS tail
				FROM tasks
				WHERE project_id = ? AND category = ?
			)
			UPDATE tasks
			SET category = ?,
				display_order = (SELECT backlog_tail.tail + candidates.backlog_offset + 1
					FROM candidates, backlog_tail WHERE candidates.id = tasks.id),
				updated_at = datetime('now'),
				completed_at = NULL
			WHERE id IN (SELECT id FROM candidates)
			RETURNING id, title`,
			projectID, models.CategoryActive, models.StatusFailed, models.StatusCancelled,
			projectID, models.CategoryBacklog, models.CategoryBacklog)
		if err != nil {
			return fmt.Errorf("updating projected terminal task categories: %w", err)
		}
		for rows.Next() {
			var change persistence.ProjectedTaskCategoryChange
			if err := rows.Scan(&change.ID, &change.Title); err != nil {
				rows.Close()
				return fmt.Errorf("scanning projected terminal task category: %w", err)
			}
			change.OldCategory = models.CategoryActive
			change.Category = models.CategoryBacklog
			changes = append(changes, change)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterating projected terminal task categories: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("closing projected terminal task categories: %w", err)
		}
		if len(changes) == 0 {
			return nil
		}

		placeholders := strings.TrimRight(strings.Repeat("?,", len(changes)), ",")
		args := make([]interface{}, 0, len(changes))
		for _, change := range changes {
			args = append(args, change.ID)
		}
		if _, err := exec.ExecContext(ctx, `UPDATE executions SET status = 'cancelled', error_message = 'Task left the reserved running lane', completed_at = datetime('now')
			WHERE task_id IN (`+placeholders+`) AND status = 'queued' AND is_followup = 0 AND dispatch_id IS NULL`, args...); err != nil {
			return fmt.Errorf("cancelling reserved projected terminal task executions: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if r.broadcaster != nil {
		for _, change := range changes {
			r.broadcaster.Publish(events.TaskEvent{
				Type:        events.TaskCategoryChanged,
				TaskID:      change.ID,
				TaskName:    change.Title,
				ProjectID:   projectID,
				Category:    string(change.Category),
				OldCategory: string(change.OldCategory),
			})
		}
	}
	return changes, nil
}

// ListBreadcrumbSelector returns a bounded compact task-title search for one project.
func (r *TaskRepo) ListBreadcrumbSelector(ctx context.Context, projectID, search, currentID string, scheduleOnly bool, limit int) ([]models.BreadcrumbSelectorItem, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	search = strings.ToLower(strings.TrimSpace(search))
	if search == "" {
		return r.listEmptyBreadcrumbSelector(ctx, projectID, currentID, scheduleOnly, limit)
	}

	return r.listSearchBreadcrumbSelector(ctx, projectID, search, currentID, scheduleOnly, limit)
}

const breadcrumbSelectorSelectColumns = `id, title, project_id, status, category, merge_status, updated_at,
				EXISTS(SELECT 1 FROM task_goals g WHERE g.task_id = tasks.id AND g.status = 'achieved') AS goal_met,
				EXISTS(SELECT 1 FROM task_pull_requests pr WHERE pr.task_id = tasks.id AND lower(trim(pr.pr_state)) = 'open') AS has_open_pull_request`

const breadcrumbSelectorCurrentQuery = `SELECT ` + breadcrumbSelectorSelectColumns + `
				FROM tasks
				WHERE project_id = ? AND id = ? AND category != 'chat' AND category != 'page_chat'
					AND (? = FALSE OR EXISTS (
						SELECT 1 FROM schedules WHERE schedules.task_id = tasks.id
					))`

const breadcrumbSelectorCurrentSearchQuery = `SELECT ` + breadcrumbSelectorSelectColumns + `
				FROM tasks
				WHERE project_id = ? AND id = ? AND category != 'chat' AND category != 'page_chat'
					AND (? = FALSE OR EXISTS (
						SELECT 1 FROM schedules WHERE schedules.task_id = tasks.id
					))
					AND (? = '' OR INSTR(LOWER(title), ?) > 0)`

const breadcrumbSelectorRunningQuery = `SELECT ` + breadcrumbSelectorSelectColumns + `
				FROM tasks INDEXED BY idx_tasks_status
				WHERE archived_at IS NULL AND trashed_at IS NULL AND project_id = ? AND category != 'chat' AND category != 'page_chat'
					AND (? = FALSE OR EXISTS (
						SELECT 1 FROM schedules WHERE schedules.task_id = tasks.id
					))
					AND id != ?
					AND status = ?
				ORDER BY updated_at DESC, id ASC
				LIMIT ?`

const breadcrumbSelectorSearchRunningQuery = `SELECT ` + breadcrumbSelectorSelectColumns + `
				FROM tasks
				WHERE archived_at IS NULL AND trashed_at IS NULL AND project_id = ? AND category != 'chat' AND category != 'page_chat'
					AND (? = FALSE OR EXISTS (
						SELECT 1 FROM schedules WHERE schedules.task_id = tasks.id
					))
					AND (? = '' OR INSTR(LOWER(title), ?) > 0)
					AND id != ?
					AND status = ?
				ORDER BY CASE WHEN LOWER(title) = ? THEN 0 WHEN LOWER(title) LIKE ? || '%' THEN 1 ELSE 2 END,
					updated_at DESC, id ASC
				LIMIT ?`

const breadcrumbSelectorSearchOtherQuery = `SELECT ` + breadcrumbSelectorSelectColumns + `
				FROM tasks
				WHERE archived_at IS NULL AND trashed_at IS NULL AND project_id = ? AND category != 'chat' AND category != 'page_chat'
					AND (? = FALSE OR EXISTS (
						SELECT 1 FROM schedules WHERE schedules.task_id = tasks.id
					))
					AND (? = '' OR INSTR(LOWER(title), ?) > 0)
					AND id != ?
					AND status != ?
				ORDER BY CASE WHEN LOWER(title) = ? THEN 0 WHEN LOWER(title) LIKE ? || '%' THEN 1 ELSE 2 END,
					updated_at DESC, id ASC
				LIMIT ?`

const breadcrumbSelectorRecencyQuery = `SELECT ` + breadcrumbSelectorSelectColumns + `
				FROM tasks
				WHERE archived_at IS NULL AND trashed_at IS NULL AND project_id = ? AND category != 'chat' AND category != 'page_chat'
					AND (? = FALSE OR EXISTS (
						SELECT 1 FROM schedules WHERE schedules.task_id = tasks.id
					))
					AND id != ?
				ORDER BY updated_at DESC, id ASC
				LIMIT ?`

func (r *TaskRepo) listSearchBreadcrumbSelector(ctx context.Context, projectID, search, currentID string, scheduleOnly bool, limit int) ([]models.BreadcrumbSelectorItem, error) {
	var current []models.BreadcrumbSelectorItem
	if currentID != "" {
		var err error
		current, err = r.listBreadcrumbSelectorRows(ctx, breadcrumbSelectorCurrentSearchQuery, 1,
			projectID, currentID, scheduleOnly, search, search)
		if err != nil {
			return nil, err
		}
	}

	currentIsRunning := len(current) > 0 && current[0].Status == models.StatusRunning
	runningLimit := limit
	if len(current) > 0 {
		runningLimit--
	}
	if runningLimit < 0 {
		runningLimit = 0
	}

	items := make([]models.BreadcrumbSelectorItem, 0, limit)
	if currentIsRunning {
		items = append(items, current[0])
	}
	if runningLimit > 0 {
		running, err := r.listBreadcrumbSelectorRows(ctx, breadcrumbSelectorSearchRunningQuery, runningLimit,
			projectID, scheduleOnly, search, search, currentID, models.StatusRunning, search, search, runningLimit)
		if err != nil {
			return nil, err
		}
		items = append(items, running...)
	}
	if len(current) > 0 && !currentIsRunning {
		items = append(items, current[0])
	}
	if len(items) >= limit {
		return items, nil
	}

	remaining := limit - len(items)
	other, err := r.listBreadcrumbSelectorRows(ctx, breadcrumbSelectorSearchOtherQuery, remaining,
		projectID, scheduleOnly, search, search, currentID, models.StatusRunning, search, search, remaining)
	if err != nil {
		return nil, err
	}
	items = append(items, other...)
	return items, nil
}

func (r *TaskRepo) listEmptyBreadcrumbSelector(ctx context.Context, projectID, currentID string, scheduleOnly bool, limit int) ([]models.BreadcrumbSelectorItem, error) {
	var current []models.BreadcrumbSelectorItem
	if currentID != "" {
		var err error
		current, err = r.listBreadcrumbSelectorRows(ctx, breadcrumbSelectorCurrentQuery, 1,
			projectID, currentID, scheduleOnly)
		if err != nil {
			return nil, err
		}
	}

	currentIsRunning := len(current) > 0 && current[0].Status == models.StatusRunning
	runningLimit := limit
	if len(current) > 0 {
		runningLimit--
	}
	if runningLimit < 0 {
		runningLimit = 0
	}

	items := make([]models.BreadcrumbSelectorItem, 0, limit)
	if currentIsRunning {
		items = append(items, current[0])
	}
	if runningLimit > 0 {
		running, err := r.listBreadcrumbSelectorRows(ctx, breadcrumbSelectorRunningQuery, runningLimit,
			projectID, scheduleOnly, currentID, models.StatusRunning, runningLimit)
		if err != nil {
			return nil, err
		}
		items = append(items, running...)
	}
	if len(current) > 0 && !currentIsRunning {
		items = append(items, current[0])
	}
	if len(items) >= limit {
		return items, nil
	}

	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		seen[item.ID] = struct{}{}
	}
	remaining := limit - len(items)
	recencyLimit := remaining + len(seen)
	if recencyLimit > 50 {
		recencyLimit = 50
	}
	rest, err := r.listBreadcrumbSelectorRows(ctx, breadcrumbSelectorRecencyQuery, recencyLimit,
		projectID, scheduleOnly, currentID, recencyLimit)
	if err != nil {
		return nil, err
	}
	for _, item := range rest {
		if _, ok := seen[item.ID]; ok {
			continue
		}
		items = append(items, item)
		if len(items) >= limit {
			break
		}
	}
	return items, nil
}

func (r *TaskRepo) listBreadcrumbSelectorRows(ctx context.Context, query string, capacity int, args ...any) ([]models.BreadcrumbSelectorItem, error) {
	// The explicit virtual workspace broadens this bounded read only.
	if aggregate := stringArg(args, 0); models.IsAggregateProject(aggregate) {
		query = strings.ReplaceAll(query, "project_id = ?", analyticsProjectPredicate(ctx, "project_id", aggregate))
	}

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing task breadcrumb selector: %w", err)
	}
	defer rows.Close()
	items := make([]models.BreadcrumbSelectorItem, 0, capacity)
	for rows.Next() {
		var item models.BreadcrumbSelectorItem
		if err := rows.Scan(&item.ID, &item.Name, &item.ProjectID, &item.Status, &item.Category, &item.MergeStatus, &item.UpdatedAt, &item.GoalMet, &item.HasOpenPullRequest); err != nil {
			return nil, fmt.Errorf("scanning task breadcrumb selector: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// HasPendingAutomationDispatch checks for an automation or calendar reservation
// that must be cancelled before stopping a pending scheduled task.
func (r *TaskRepo) HasPendingAutomationDispatch(ctx context.Context, taskID string) (bool, error) {
	var queued bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM automation_dispatch_outbox d
		JOIN automation_task_run_reservations r ON r.dispatch_id = d.id AND r.task_id = d.task_id
		WHERE d.task_id = ? AND d.execution_id IS NULL AND d.status IN ('pending', 'processing', 'submitted')
		UNION ALL SELECT 1 FROM schedule_dispatch_admissions WHERE task_id = ?
	)`, taskID, taskID).Scan(&queued)
	return queued, err
}

func (r *TaskRepo) ListAutomationReusableTasks(ctx context.Context, projectID string, limit int) ([]models.Task, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := r.db.QueryContext(ctx, `SELECT id, project_id, title, category, status
		FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL AND project_id = ? AND category IN ('backlog','scheduled','active') AND `+accessibleProjectPredicate(ctx, "project_id", true)+`
		ORDER BY title ASC, id ASC LIMIT ?`, projectID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing reusable automation tasks: %w", err)
	}
	defer rows.Close()
	var tasks []models.Task
	for rows.Next() {
		var task models.Task
		if err := rows.Scan(&task.ID, &task.ProjectID, &task.Title, &task.Category, &task.Status); err != nil {
			return nil, fmt.Errorf("scanning reusable automation task: %w", err)
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (r *TaskRepo) ListByProjectWithSort(ctx context.Context, projectID string, category string, sortBy string) ([]models.Task, error) {
	return r.ListByProjectWithCategorySorts(ctx, projectID, category, sortBy, "")
}

func (r *TaskRepo) ListByProjectWithCategorySorts(ctx context.Context, projectID string, category string, backlogSort string, completedSort string) ([]models.Task, error) {
	return r.readTaskRows(ctx, false, projectID, category, backlogSort, completedSort, "")
}

var boardReads atomic.Uint64

// ListBoardByProjectWithCategorySorts returns the complete task metadata needed by
// Kanban cards while projecting Prompt to a bounded Unicode-safe preview.
func (r *TaskRepo) ListBoardByProjectWithCategorySorts(ctx context.Context, projectID string, category string, backlogSort string, completedSort string) ([]models.Task, error) {
	revision := boardReads.Add(1)
	tasks, err := r.readTaskRows(ctx, true, projectID, category, backlogSort, completedSort, "")
	for i := range tasks {
		tasks[i].BoardRevision = revision
	}
	return tasks, err
}

// ListTaskReferences returns the complete compact task reference catalog for one
// project in board order. The query only selects fields needed for matching and
// selector badges; board/detail payloads are intentionally not hydrated.
func (r *TaskRepo) ListTaskReferences(ctx context.Context, projectID string) ([]persistence.TaskReference, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, fmt.Errorf("listing task references: project id is required")
	}

	rows, err := r.db.QueryContext(ctx, `SELECT t.restored_active, `+taskReferenceSelectColumns+`
		FROM tasks t
		WHERE t.archived_at IS NULL AND t.trashed_at IS NULL AND `+analyticsProjectPredicate(ctx, "t.project_id", projectID)+` AND t.category NOT IN ('chat','page_chat')
		ORDER BY t.display_order ASC, t.created_at ASC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing task references: %w", err)
	}
	defer rows.Close()

	references := make([]persistence.TaskReference, 0)
	for rows.Next() {
		var reference persistence.TaskReference
		if err := rows.Scan(
			&reference.RestoredActive, &reference.ID, &reference.ProjectID, &reference.Title, &reference.Category,
			&reference.Priority, &reference.Status, &reference.Prompt, &reference.AgentID,
			&reference.AgentDefinitionID, &reference.Tag, &reference.DisplayOrder,
			&reference.ParentTaskID, &reference.ChainEnabled, &reference.SwarmRole,
			&reference.HasRunnableSwarmChild, &reference.HasGoal, &reference.AutomationCapacityQueued,
		); err != nil {
			return nil, fmt.Errorf("scanning task reference: %w", err)
		}
		references = append(references, reference)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing task references: %w", err)
	}
	return references, nil
}

// GetBoardTaskForProject uses the same limited columns and visibility as the
// board. A missing task also covers removal from this project.
func (r *TaskRepo) GetBoardTaskForProject(ctx context.Context, projectID, taskID string) (*models.Task, error) {
	if taskID == "" || projectID == "" || models.IsAggregateProject(projectID) {
		return nil, fmt.Errorf("board read requires a task and its owning project")
	}
	revision := boardReads.Add(1)
	rows, err := r.readTaskRows(ctx, true, projectID, "", "", "", taskID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	rows[0].BoardRevision = revision
	return &rows[0], nil
}

func (r *TaskRepo) readTaskRows(ctx context.Context, board bool, projectID, category, backlogSort, completedSort, taskID string) ([]models.Task, error) {
	// Read the assigned model's controls in the same snapshot as the task.
	// Non-board lists don't need the model joins.
	base := `SELECT ` + taskSelectColumnsWithGoal + boardGoalProgressColumn + viewerPinColumn(ctx, "t.id") + `, '', '' FROM tasks t`
	if board {
		base = `SELECT ` + taskBoardSelectColumnsWithGoal + boardGoalProgressColumn + viewerPinColumn(ctx, "t.id") + `,
			COALESCE(own.effort,inherited.effort,''), COALESCE(own.service_tier,inherited.service_tier,'')
			FROM tasks t LEFT JOIN projects p ON p.id=t.project_id
			LEFT JOIN agent_configs a ON a.id=CASE WHEN t.model_selection='default' THEN
				COALESCE(p.default_agent_config_id,(SELECT id FROM agent_configs ORDER BY is_default DESC,name,id LIMIT 1)) ELSE t.agent_id END` + taskOverrideJoins
	}
	query := base + ` WHERE t.project_id = ?`
	args := []any{projectID}
	if models.IsAggregateProject(projectID) && category != string(models.CategoryChat) {
		query = base + ` WHERE t.category NOT IN ('chat','page_chat') AND ` + aggregateProjectPredicate(ctx, "t.project_id", projectID, false)
		args = nil
	}
	if category != "" {
		query += ` AND t.category = ?`
		args = append(args, category)
	}

	if (board && taskID == "") || !persistence.TaskInventory(ctx) {
		query += ` AND t.trashed_at IS NULL`
		if !board || !persistence.SidebarTasks(ctx) {
			query += ` AND t.archived_at IS NULL`
		}
	}
	query += " AND " + workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id")
	if taskID != "" {
		query += " AND t.id=? AND t.category NOT IN ('chat','page_chat') AND " + accessibleProjectPredicate(ctx, "t.project_id", false)
		args = append(args, taskID)
	}
	// Fetch in stable default order and apply category-specific sorts in memory.
	query += ` ORDER BY t.display_order ASC, t.created_at ASC`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing tasks: %w", err)
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		var t models.Task
		if err := rows.Scan(&t.ID, &t.ProjectID, &t.Title, &t.Category,
			&t.Priority, &t.Status, &t.Prompt, &t.AgentID, &t.ModelSelection, &t.AgentDefinitionID, &t.Tag, &t.DisplayOrder, &t.ParentTaskID, &t.ChainConfig, &t.SwarmRole, &t.SwarmStatus, &t.SwarmConfig, &t.SwarmSequence, &t.WorktreePath, &t.WorktreeBranch, &t.AutoMerge, &t.AutoMergeOnGoalAchieved, &t.GitAutoAction, &t.GitAutoTrigger, &t.GitAutoRun, &t.GitAutoError, &t.AutoPRTargetURL, &t.MergeTargetBranch, &t.MergeStatus, &t.BaseBranch, &t.BaseCommitSHA, &t.LineageDepth, &t.CreatedVia, &t.TelegramChatID, &t.HasGoal, &t.GoalMet, &t.HasOpenPullRequest, &t.AutomationCapacityQueued, &t.WorkerCapacityQueued, &t.BoardExecutionID, &t.CreatedAt, &t.UpdatedAt, &t.CompletedAt, &t.ArchivedAt, &t.TrashedAt, &t.RestoredActive, &t.GoalProgress, &t.Pinned, &t.BoardModelEffort, &t.BoardModelTier); err != nil {
			return nil, fmt.Errorf("scanning task: %w", err)
		}
		if board && strings.Contains(t.Prompt, "[") {
			preview := taskmention.Readable(t.Prompt)
			t.BoardPromptFormatted = preview != t.Prompt
			if len(preview) > BoardPromptPreviewCodePoints {
				runes := []rune(preview)
				preview = string(runes[:min(len(runes), BoardPromptPreviewCodePoints)])
			}
			t.Prompt = preview
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	models.SortTasksWithCategorySorts(tasks, category, backlogSort, completedSort)
	return tasks, nil
}

func (r *TaskRepo) GetByID(ctx context.Context, id string) (*models.Task, error) {
	return r.getOne(ctx,
		`SELECT `+viewerTaskColumns(ctx)+`
			 FROM tasks WHERE id = ? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"), id)
}

// GetByIDForProject returns a task only when it belongs to the requested project.
func (r *TaskRepo) GetByIDForProject(ctx context.Context, projectID, id string) (*models.Task, error) {
	return r.getOne(ctx,
		`SELECT `+viewerTaskColumns(ctx)+`
			 FROM tasks WHERE project_id = ? AND id = ? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"), projectID, id)
}

// MissingFromProject confirms absence only within an existing project. Peer
// reads authorize projectID, since a deleted task cannot itself be authorized.
func (r *TaskRepo) MissingFromProject(ctx context.Context, projectID, candidateID string) (bool, error) {
	if projectID == "" || models.IsAggregateProject(projectID) || candidateID == "" {
		return false, nil
	}
	var missing bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM projects p WHERE p.id = ? AND NOT EXISTS (
			SELECT 1 FROM tasks WHERE project_id = p.id AND id = ? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")+`))`, projectID, candidateID).Scan(&missing)
	return missing, err
}

// GetThreadRenderMetadata returns the compact task fields needed by recurring
// task-thread polling. The returned Task is intentionally incomplete and must
// not be used for full detail/edit rendering or full-record persistence.
func (r *TaskRepo) GetThreadRenderMetadata(ctx context.Context, id string) (*models.Task, error) {
	var t models.Task
	err := r.db.QueryRowContext(ctx,
		`SELECT `+taskThreadRenderMetadataColumns+goalProgressColumn+`
			 FROM tasks WHERE id = ? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"), id).
		Scan(&t.ID, &t.ProjectID, &t.Category, &t.Status, &t.AgentID, &t.ModelSelection, &t.AgentDefinitionID, &t.GoalProgress)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting task thread render metadata: %w", err)
	}
	return &t, nil
}

// GetDetailActionMetadata returns the compact, read-only task state needed to
// render Task Detail action buttons. Full task hydration remains on GetByID.
func (r *TaskRepo) GetDetailActionMetadata(ctx context.Context, id string) (*models.TaskDetailActionMetadata, error) {
	var metadata models.TaskDetailActionMetadata
	err := r.db.QueryRowContext(ctx,
		`SELECT `+taskDetailActionMetadataColumns+`
			 FROM tasks WHERE id = ? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"), id).
		Scan(&metadata.ID, &metadata.Status)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting task detail action metadata: %w", err)
	}
	return &metadata, nil
}

// FilterNonChatTaskIDs returns the referenced task IDs that exist and are not
// internal Chat tasks. The result is a set so callers can preserve their own
// marker ordering, including duplicate markers, without hydrating full tasks.
func (r *TaskRepo) FilterNonChatTaskIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return map[string]bool{}, nil
	}
	placeholders := make([]string, 0, len(ids))
	args := make([]any, 0, len(ids)+1)
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	if len(placeholders) == 0 {
		return map[string]bool{}, nil
	}
	args = append(args, models.CategoryChat)
	rows, err := r.db.QueryContext(ctx,
		`SELECT id FROM tasks WHERE id IN (`+strings.Join(placeholders, ",")+`) AND category != ? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"), args...)
	if err != nil {
		return nil, fmt.Errorf("filtering non-chat task ids: %w", err)
	}
	defer rows.Close()

	allowed := make(map[string]bool, len(placeholders))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning non-chat task id: %w", err)
		}
		allowed[id] = true
	}
	return allowed, rows.Err()
}

func (r *TaskRepo) GetByProjectAndTitle(ctx context.Context, projectID, title string) (*models.Task, error) {
	return r.getOne(ctx,
		`SELECT `+viewerTaskColumns(ctx)+`
		 FROM tasks WHERE project_id = ? AND title = ? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")+` LIMIT 1`, projectID, title)
}

func taskScanFields(t *models.Task) []any {
	return []any{&t.ID, &t.ProjectID, &t.Title, &t.Category,
		&t.Priority, &t.Status, &t.Prompt, &t.AgentID, &t.ModelSelection,
		&t.AgentDefinitionID, &t.Tag, &t.DisplayOrder, &t.ParentTaskID, &t.ChainConfig,
		&t.SwarmRole, &t.SwarmStatus, &t.SwarmConfig, &t.SwarmSequence, &t.WorktreePath, &t.WorktreeBranch,
		&t.AutoMerge, &t.AutoMergeOnGoalAchieved, &t.GitAutoAction, &t.GitAutoTrigger, &t.GitAutoRun, &t.GitAutoError, &t.AutoPRTargetURL,
		&t.MergeTargetBranch, &t.MergeStatus, &t.BaseBranch, &t.BaseCommitSHA, &t.LineageDepth,
		&t.CreatedVia, &t.TelegramChatID, &t.CreatedAt, &t.UpdatedAt, &t.CompletedAt, &t.ArchivedAt, &t.TrashedAt, &t.RestoredActive}
}

func viewerTaskFields(t *models.Task) []any {
	return append(taskScanFields(t), &t.Pinned, &t.GoalProgress)
}

func viewerTaskColumns(ctx context.Context) string {
	return taskSelectColumns + viewerPinColumn(ctx, "tasks.id") + goalProgressColumn
}

func (r *TaskRepo) getOne(ctx context.Context, query string, args ...any) (*models.Task, error) {
	var t models.Task
	err := r.db.QueryRowContext(ctx, query, args...).Scan(viewerTaskFields(&t)...)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting task: %w", err)
	}
	return &t, nil
}

func getTaskWithExecutor(ctx context.Context, exec sqlExecutor, query string, args ...any) (*models.Task, error) {
	var t models.Task
	err := exec.QueryRowContext(ctx, query, args...).
		Scan(taskScanFields(&t)...)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting task: %w", err)
	}
	return &t, nil
}

func defaultJSON(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "{}"
	}
	return raw
}

func (r *TaskRepo) Create(ctx context.Context, t *models.Task) error {
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		return r.createWithExecutor(ctx, exec, t)
	})
	if err == nil {
		r.publishFirstPlannerParent(ctx)
		if t.SharedWorker() {
			r.invalidateBoard(ctx, *t.ParentTaskID)
		}
		r.invalidateBoard(ctx, t.ID)
	}
	return err
}

// CreateInTx persists a task using the caller's store transaction.
func (r *TaskRepo) CreateInTx(ctx context.Context, tx persistence.Tx, t *models.Task) error {
	exec, err := executorFromTx(tx)
	if err != nil {
		return err
	}
	return r.createWithExecutor(ctx, exec, t)
}

func (r *TaskRepo) CreateWithGoal(ctx context.Context, t *models.Task, goal *models.TaskGoal) error {
	return r.CreateWithGoalAndCallback(ctx, t, goal, nil)
}

// CreateWithGoalAndCallback persists a task, its optional goal, and any related
// metadata callback in one transaction. The callback runs after the task ID is
// assigned and before the transaction is committed.
func (r *TaskRepo) CreateWithGoalAndCallback(ctx context.Context, t *models.Task, goal *models.TaskGoal, callback func(persistence.Tx) error) error {
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		var inheritedErr error
		ctx, inheritedErr = discordSwarmChildContext(ctx, exec, *t)
		if inheritedErr != nil {
			return inheritedErr
		}
		if err := r.createWithExecutor(ctx, exec, t); err != nil {
			return err
		}
		if goal != nil && strings.TrimSpace(goal.Objective) != "" {
			if err := createTaskGoalWithExecutor(ctx, exec, t.ID, goal); err != nil {
				return err
			}
		}
		if callback != nil {
			return callback(storeTx(exec))
		}
		return nil
	})
	if err == nil {
		r.publishFirstPlannerParent(ctx)
		if t.SharedWorker() {
			r.invalidateBoard(ctx, *t.ParentTaskID)
		}
		r.invalidateBoard(ctx, t.ID)
	}
	return err
}

func createTaskGoalWithExecutor(ctx context.Context, exec sqlExecutor, taskID string, goal *models.TaskGoal) error {
	goal.TaskID = taskID
	if goal.GoalID == "" {
		goal.GoalID = persistence.NewID()
	}
	if goal.Status == "" {
		goal.Status = models.TaskGoalStatusActive
	}
	goal.RunAsUserID = ""
	if p, ok := models.PrincipalFromContext(ctx); ok {
		goal.RunAsUserID = p.UserID
	}
	created, err := scanTaskGoal(exec.QueryRowContext(ctx, `
		INSERT INTO task_goals (task_id, goal_id, objective, status, reason, blocker_key, blocker_count, blocker_reason, blocker_last_seen_at, last_checked_at, achieved_at, run_as_user_id)
		VALUES (?, ?, ?, ?, ?, '', 0, '', NULL, NULL, NULL, ?)
		RETURNING `+taskGoalSelectColumns, goal.TaskID, goal.GoalID, goal.Objective, goal.Status, goal.Reason, goal.RunAsUserID))
	if err != nil {
		return fmt.Errorf("creating task goal: %w", err)
	}
	*goal = *created
	return auditTaskGoalIdentity(ctx, exec, goal)
}

const inboxGoalClearedReason = "Goal removed from Approved Inbox configuration"

func setTaskGoalWithExecutor(ctx context.Context, exec sqlExecutor, taskID, objective, reason string) error {
	objective = strings.TrimSpace(objective)
	var existingObjective string
	// Saving the same goal again can restore it after removal from the inbox.
	var clearedByInbox bool
	err := exec.QueryRowContext(ctx, `SELECT objective, status='cleared' AND reason=? FROM task_goals WHERE task_id = ?`, inboxGoalClearedReason, taskID).Scan(&existingObjective, &clearedByInbox)
	if err == nil && existingObjective == objective && !clearedByInbox {
		return nil
	}
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("loading task goal: %w", err)
	}
	goal := &models.TaskGoal{GoalID: persistence.NewID(), Objective: objective, Status: models.TaskGoalStatusActive, Reason: reason}
	if err == sql.ErrNoRows {
		return createTaskGoalWithExecutor(ctx, exec, taskID, goal)
	}
	if p, ok := models.PrincipalFromContext(ctx); ok {
		goal.RunAsUserID = p.UserID
	}
	updated, err := scanTaskGoal(exec.QueryRowContext(ctx, `
		UPDATE task_goals
		SET goal_id = ?, objective = ?, status = 'active', reason = ?, run_as_user_id = ?, blocker_key = '', blocker_count = 0, blocker_reason = '',
			blocker_last_seen_at = NULL, last_checked_at = NULL, achieved_at = NULL, updated_at = datetime('now')
		WHERE task_id = ?
		RETURNING `+taskGoalSelectColumns, goal.GoalID, goal.Objective, goal.Reason, goal.RunAsUserID, taskID))
	if err != nil {
		return fmt.Errorf("updating task goal: %w", err)
	}
	*goal = *updated
	return auditTaskGoalIdentity(ctx, exec, goal)
}

func (r *TaskRepo) createWithExecutor(ctx context.Context, exec sqlExecutor, t *models.Task) error {
	return r.createWithID(ctx, exec, t, "")
}

// Only a verified handoff may supply an existing task identity.
func (r *TaskRepo) createWithID(ctx context.Context, exec sqlExecutor, t *models.Task, id string) error {
	email, bound := persistence.FollowupOrigin(ctx)
	botBound := bound && channel.IsBot(email.Provider) && email.Assignment != 0 && managedBotOrigin(ctx, exec, email)
	if botBound {
		if email.Project != t.ProjectID || requireBotDelegation(ctx, exec, email) != nil {
			return persistence.ErrProjectDenied
		}
		t.CreatedVia = email.Provider
	}
	if bound && email.EmailVerified {
		if email.Project != t.ProjectID {
			return persistence.ErrProjectDenied
		}
		if err := requireEmailDelegation(ctx, exec, email); err != nil {
			return err
		}
		t.CreatedVia = models.TaskOriginEmail
	}
	if err := t.NormalizeGitSettings(); err != nil {
		return err
	}
	if err := authorizeTaskWrite(ctx, exec, t, false); err != nil {
		return err
	}
	guard, guardArgs := taskAgentGuard(ctx, t.AgentDefinitionID, t.ProjectID)
	if err := prepareFirstPlannerParent(ctx, exec, *t); err != nil {
		return err
	}
	if t.SharedWorker() {
		if err := promoteLead(ctx, exec, t); err != nil {
			return err
		}
	}
	var inheritedErr error
	ctx, inheritedErr = discordSwarmChildContext(ctx, exec, *t)
	if inheritedErr != nil {
		return inheritedErr
	}
	if err := authorizeTelegramTask(ctx, exec, *t); err != nil {
		return err
	}
	if err := authorizeDiscordTask(ctx, exec, *t); err != nil {
		return err
	}
	if identity, ok := models.SlackIngressIdentityFromContext(ctx); ok {
		if identity.ProjectID != t.ProjectID {
			return persistence.ErrProjectDenied
		}
		if err := authorizeSlackHandoff(ctx, exec, identity.EventKey); err != nil {
			return err
		}
		if t.HasGitAutomation() || t.CreatedVia == models.TaskOriginWebhook || persistence.IsAutomationTaskCreatedVia(t.CreatedVia) {
			role, err := projectRole(ctx, exec, identity.UserID, t.ProjectID)
			if err != nil {
				return err
			}
			if role != "maintainer" && role != "owner" {
				return persistence.ErrProjectDenied
			}
		}
	}

	tag, tagErr := models.NormalizeTaskTag(string(t.Tag))
	if tagErr != nil {
		return tagErr
	}
	t.Tag = tag
	// Get the max display_order for this project and category, then add 1
	var maxOrder sql.NullInt64
	err := exec.QueryRowContext(ctx,
		`SELECT MAX(display_order) FROM tasks WHERE project_id = ? AND category = ?`,
		t.ProjectID, t.Category).Scan(&maxOrder)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("getting max display_order: %w", err)
	}

	displayOrder := 0
	if maxOrder.Valid {
		displayOrder = int(maxOrder.Int64) + 1
	}

	autoMerge := 0
	if t.AutoMerge {
		autoMerge = 1
	}
	autoMergeOnGoalAchieved := 0
	if t.AutoMergeOnGoalAchieved {
		autoMergeOnGoalAchieved = 1
	}
	// Resolve once, including for scheduled tasks and non-composer callers.
	if t.AgentID == nil && t.ModelSelection != models.TaskModelAuto && t.SwarmRole == "" && t.Category != models.CategoryChat && t.Category != models.CategoryPageChat {
		t.AgentID, err = modeldefaults.ForProjectTask(ctx, exec, t.ProjectID)
		if err != nil {
			return fmt.Errorf("resolve initial task model: %w", err)
		}
	}
	if t.AgentID != nil {
		t.ModelSelection = models.TaskModelExplicit
	} else if t.ModelSelection != models.TaskModelAuto {
		t.ModelSelection = models.TaskModelDefault
	}
	query := `INSERT INTO tasks (id, project_id, title, category, priority, status, prompt, agent_id, model_selection, agent_definition_id, tag, display_order, parent_task_id, chain_config, swarm_role, swarm_status, swarm_config, swarm_sequence, worktree_path, worktree_branch, auto_merge, auto_merge_on_goal_achieved, git_auto_action, git_auto_trigger, auto_pr_target_url, merge_target_branch, merge_status, base_branch, base_commit_sha, lineage_depth, created_via, telegram_chat_id)
		SELECT COALESCE(NULLIF(?, ''), lower(hex(randomblob(16)))), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?`
	args := []any{id, t.ProjectID, t.Title, t.Category, t.Priority, t.Status, t.Prompt, t.AgentID, t.ModelSelection, t.AgentDefinitionID, t.Tag, displayOrder, t.ParentTaskID, t.ChainConfig, t.SwarmRole, t.SwarmStatus, defaultJSON(t.SwarmConfig), t.SwarmSequence, t.WorktreePath, t.WorktreeBranch, autoMerge, autoMergeOnGoalAchieved, t.GitAutoAction, t.GitAutoTrigger, t.AutoPRTargetURL, t.MergeTargetBranch, t.MergeStatus, t.BaseBranch, t.BaseCommitSHA, t.LineageDepth, t.CreatedVia, t.TelegramChatID}
	if guard != "" {
		query += ` WHERE ` + guard
		args = append(args, guardArgs...)
	}
	err = exec.QueryRowContext(ctx, query+` RETURNING id, created_at, updated_at, completed_at`, args...).
		Scan(&t.ID, &t.CreatedAt, &t.UpdatedAt, &t.CompletedAt)
	if err == sql.ErrNoRows && guard != "" {
		return persistence.ErrProjectDenied
	}
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: tasks.project_id, tasks.title") {
			return persistence.ErrDuplicateTask
		}
		return fmt.Errorf("creating task: %w", err)
	}
	if botBound || bound && email.EmailVerified {
		if err := rememberChannel(ctx, exec, "task", t.ID, email); err != nil {
			return err
		}
	}
	if t.SharedWorker() && t.WorkerEffort != "" {
		if _, err := exec.ExecContext(ctx, `INSERT INTO task_model_overrides(task_id,agent_config_id,model,effort) SELECT ?,id,model,? FROM agent_configs WHERE id=?`, t.ID, t.WorkerEffort, t.AgentID); err != nil {
			return err
		}
	} else if t.SharedWorker() {
		if _, err := exec.ExecContext(ctx, `INSERT INTO task_model_overrides(task_id,agent_config_id,model,effort) SELECT ?,agent_config_id,model,effort FROM task_model_overrides WHERE task_id=? AND agent_config_id=? AND effort IS NOT NULL`, t.ID, *t.ParentTaskID, t.AgentID); err != nil {
			return err
		}
	} else if err := inheritGitAction(ctx, exec, t); err != nil {
		return fmt.Errorf("inheriting Git action: %w", err)
	}
	t.DisplayOrder = displayOrder
	if err := stampWorkspaceChatOwner(ctx, exec, "tasks", t.ID, t.ProjectID); err != nil {
		return err
	}
	if p, ok := models.PrincipalFromContext(ctx); ok {
		_, err := exec.ExecContext(ctx, `UPDATE tasks SET author_user_id=?, author_name=? WHERE id=?`, p.UserID, messageAuthorName(ctx, exec, p), t.ID)
		if err != nil {
			return err
		}
		_, err = exec.ExecContext(ctx, `INSERT INTO task_run_identities(task_id,user_id) VALUES(?,?)`, t.ID, p.UserID)
		if err != nil {
			return err
		}
		if err := notifyTaskMentions(ctx, r.broadcaster, exec, t.ID, "task:"+t.ID, t.Prompt); err != nil {
			return err
		}
		if err := saveTelegramTaskProvenance(ctx, exec, t.ID); err != nil {
			return err
		}
		if _, ok := models.DiscordIngressIdentityFromContext(ctx); ok {
			if err := saveDiscordTaskProvenance(ctx, exec, t.ID); err != nil {
				return err
			}
			if err := projectAudit(ctx, exec, t.ProjectID, p.UserID, "discord.task_created", t.ID, `{}`); err != nil {
				return err
			}
		}
		if _, ok := models.SlackIngressIdentityFromContext(ctx); ok {
			if err := saveSlackTaskProvenance(ctx, exec, t.ID); err != nil {
				return err
			}
			return projectAudit(ctx, exec, t.ProjectID, p.UserID, "slack.task_created", t.ID, `{}`)
		}
		return nil
	}
	return nil
}

func inheritGitAction(ctx context.Context, exec sqlExecutor, t *models.Task) error {
	if t.ProjectID == models.AllProjectsID {
		return nil
	}
	// authorizeTaskWrite already checked the project for scoped callers.
	org := activeOrg(ctx)
	if persistence.ServerMaintenance(ctx) {
		if err := exec.QueryRowContext(ctx, `SELECT org_id FROM project_organizations WHERE project_id=?`, t.ProjectID).Scan(&org); err != nil {
			return err
		}
	}
	taskKey, key := persistence.TaskGitActionKey(t.ID), persistence.RememberedGitActionKey(ctx, t.ProjectID)
	if org == models.DefaultOrgID {
		_, err := exec.ExecContext(ctx, `INSERT INTO app_settings(key,value) SELECT ?,value FROM app_settings WHERE key=?`, taskKey, key)
		return err
	}
	_, err := exec.ExecContext(ctx, `INSERT INTO organization_settings(org_id,key,value)
		SELECT org_id,?,value FROM organization_settings WHERE org_id=? AND key=?`, taskKey, org, key)
	return err
}

// Resolve the project after commit rather than trusting caller-supplied project IDs.
func (r *TaskRepo) invalidateBoard(ctx context.Context, id string) {
	r.invalidateBoardProperty(ctx, id, "")
}

func (r *TaskRepo) invalidateBoardProperty(ctx context.Context, id, field string) {
	if r.broadcaster == nil {
		return
	}
	var project string
	if err := r.db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=? AND category NOT IN ('chat','page_chat')`, id).Scan(&project); err == nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskProjectionChanged, ProjectID: project, TaskID: id, PriorityChanged: field == "priority"})
	}
}

func (r *TaskRepo) checkGitMerger(ctx context.Context, id string) error {
	task, err := r.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if task != nil && task.SwarmWithoutMerger() {
		return models.ErrGitRequiresMerger
	}
	return nil
}

// UpdateDetailProperty changes only the selected metadata column, never execution state.
func (r *TaskRepo) UpdateDetailProperty(ctx context.Context, id, field, value string) error {
	if (field == "git_auto_action" && value != models.GitOff) || ((field == "auto_merge" || field == "auto_merge_on_goal_achieved") && value == "true") {
		if err := r.checkGitMerger(ctx, id); err != nil {
			return err
		}
	}
	var query string
	switch field {
	case "agent_id":
		return r.UpdateAgentID(ctx, id, value)
	case "agent_definition_id":
		query = "UPDATE tasks SET agent_definition_id = NULLIF(?, ''), updated_at = datetime('now') WHERE id = ?"
	case "chain_config":
		query = "UPDATE tasks SET chain_config = ?, updated_at = datetime('now') WHERE id = ?"
	case "priority":
		query = "UPDATE tasks SET priority = ?, updated_at = datetime('now') WHERE id = ?"
	case "tag":
		query = "UPDATE tasks SET tag = ?, updated_at = datetime('now') WHERE id = ?"
	case "git_auto_action":
		query = `UPDATE tasks SET git_auto_action=?1,merge_target_branch=CASE WHEN ?1='off' AND worktree_branch='' AND worktree_path='' THEN '' ELSE merge_target_branch END,auto_merge=(?1='merge' AND git_auto_trigger='completion'),auto_merge_on_goal_achieved=(?1='merge' AND git_auto_trigger='goal_achieved'),updated_at=datetime('now') WHERE id=?2`
	case "git_auto_trigger":
		query = `UPDATE tasks SET git_auto_trigger=?1,auto_merge=(git_auto_action='merge' AND ?1='completion'),auto_merge_on_goal_achieved=(git_auto_action='merge' AND ?1='goal_achieved'),updated_at=datetime('now') WHERE id=?2`
	case "auto_pr_target":
		// Only the owning handler resolves an upstream choice to a verified URL.
		query = `UPDATE tasks SET auto_pr_target_url=NULLIF(?, 'inherit'),updated_at=datetime('now') WHERE id=?
			AND NOT (status='running' AND git_auto_run!='')`
	case "merge_target_branch":
		if err := models.ValidateGitTarget(value); err != nil {
			return err
		}
		query = `UPDATE tasks SET merge_target_branch=?,updated_at=datetime('now') WHERE id=?
			AND NOT (status='running' AND git_auto_run!='')`
	case "auto_merge":
		query = "UPDATE tasks SET auto_merge = (? = 'true'), updated_at = datetime('now') WHERE id = ?"
	case "auto_merge_on_goal_achieved":
		query = "UPDATE tasks SET auto_merge_on_goal_achieved = (? = 'true'), updated_at = datetime('now') WHERE id = ?"
	case "prompt":
		query = "UPDATE tasks SET prompt = ?, updated_at = datetime('now') WHERE id = ?"
	default:
		return fmt.Errorf("unsupported task property %q", field)
	}
	write := func(tx sqlExecutor) error {
		manage := strings.HasPrefix(field, "git_") || strings.HasPrefix(field, "auto_merge") || field == "merge_target_branch" || field == "auto_pr_target"
		if err := requireTaskEdit(ctx, tx, id, manage); err != nil {
			return err
		}
		if field == "agent_definition_id" && value != "" {
			var valid bool
			if err := tx.QueryRowContext(ctx, agentScope(ctx)+`SELECT EXISTS(SELECT 1 FROM agents a JOIN tasks t ON t.id=? WHERE a.id=? AND (a.project_id IS NULL OR a.project_id='' OR a.project_id=t.project_id))`, id, value).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return persistence.ErrProjectDenied
			}
		}
		result, err := tx.ExecContext(ctx, query, value, id)
		if err == nil && (field == "auto_pr_target" || field == "merge_target_branch") {
			if n, e := result.RowsAffected(); e != nil {
				return e
			} else if n == 0 {
				return models.ErrAutoPRTargetLocked
			}
		}
		return err
	}
	var err error
	base, guarded := persistence.TaskEditBase(ctx, id)
	if field == "prompt" && (guarded || strings.Contains(value, "](ov://user/")) {
		err = r.writeMentionedPrompt(ctx, id, value, func(tx sqlExecutor, previous string) error {
			if guarded && strings.ReplaceAll(previous, "\r\n", "\n") != strings.ReplaceAll(base, "\r\n", "\n") {
				return persistence.ErrTaskEditConflict
			}
			return write(tx)
		})
	} else {
		err = withImmediateTx(ctx, r.db, write)
	}
	if err == nil {
		r.invalidateBoardProperty(ctx, id, field)
	}
	return err
}

// Compare against the committed prompt under the same write lock as the edit.
// Reuse the original prompt's delivery key so retries cannot repeat a mention.
func (r *TaskRepo) writeMentionedPrompt(ctx context.Context, id, prompt string, write func(sqlExecutor, string) error) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var previous string
		if err := tx.QueryRowContext(ctx, "SELECT prompt FROM tasks WHERE id = ?", id).Scan(&previous); err != nil {
			return err
		}
		if err := write(tx, previous); err != nil {
			return err
		}
		return r.notifyPromptEdit(ctx, tx, id, previous, prompt)
	})
}

func (r *TaskRepo) notifyPromptEdit(ctx context.Context, tx sqlExecutor, id, previous, prompt string) error {
	if previous == prompt || !strings.Contains(prompt, "](ov://user/") {
		return nil
	}
	return notifyTaskMentions(ctx, r.broadcaster, tx, id, "task:"+id, prompt, previous)
}

// Check the snapshot under the SQLite write lock. Only write form fields so
// changes to execution state and board order survive a concurrent settings edit.
func (r *TaskRepo) saveTaskSettings(ctx context.Context, t *models.Task, base string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := authorizeTaskWrite(ctx, tx, t, true); err != nil {
			return err
		}
		current, err := getTaskWithExecutor(ctx, tx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id=?`, t.ID)
		if err != nil {
			return err
		}
		var goal models.TaskGoal
		err = tx.QueryRowContext(ctx, `SELECT objective,status FROM task_goals WHERE task_id=?`, t.ID).Scan(&goal.Objective, &goal.Status)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if current == nil || persistence.TaskSettingsFingerprint(current, &goal) != base {
			return persistence.ErrTaskEditConflict
		}
		result, err := tx.ExecContext(ctx, `UPDATE tasks SET title=?, title_explicitly_set=1, prompt=?, priority=?, tag=?,
            agent_id=?, model_selection=COALESCE(NULLIF(?,''),model_selection), agent_definition_id=?,
            auto_merge=?, auto_merge_on_goal_achieved=?, git_auto_action=?, git_auto_trigger=?,
            merge_target_branch=?, auto_pr_target_url=?, updated_at=datetime('now') WHERE id=?
            AND ((auto_pr_target_url IS ? AND merge_target_branch = ?) OR NOT (status='running' AND git_auto_run!=''))`,
			t.Title, t.Prompt, t.Priority, t.Tag, t.AgentID, t.ModelSelection, t.AgentDefinitionID,
			t.AutoMerge, t.AutoMergeOnGoalAchieved, t.GitAutoAction, t.GitAutoTrigger, t.MergeTargetBranch, t.AutoPRTargetURL, t.ID, t.AutoPRTargetURL, t.MergeTargetBranch)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: tasks.project_id, tasks.title") {
				return persistence.ErrDuplicateTask
			}
			return fmt.Errorf("updating task settings: %w", err)
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return models.ErrAutoPRTargetLocked
		}
		return r.notifyPromptEdit(ctx, tx, t.ID, current.Prompt, t.Prompt)
	})
}

func (r *TaskRepo) Update(ctx context.Context, t *models.Task) error {
	return r.updateTask(ctx, t, true, nil, false)
}

// UpdatePreservingTitle saves non-title changes without writing a stale title
// captured before background naming (or an explicit rename) completed.
func (r *TaskRepo) UpdatePreservingTitle(ctx context.Context, t *models.Task) error {
	return r.updateTask(ctx, t, false, nil, false)
}

// UpdateTaskSettings applies only the settings changed by edit_task. A concurrent
// promotion, execution transition or unrelated settings edit must survive.
func (r *TaskRepo) UpdateTaskSettings(ctx context.Context, before, task *models.Task) error {
	if before == nil || task == nil || before.ID != task.ID || before.ProjectID != task.ProjectID {
		return persistence.ErrTaskEditConflict
	}
	return r.updateTask(ctx, task, false, before, false)
}

// Keep the column list local. Only values are supplied by the task tool.
func taskSettingsUpdate(before, t *models.Task) (string, []any) {
	set := []string{"updated_at=datetime('now')"}
	var args []any
	add := func(column string, value any) {
		set = append(set, column+"=?")
		args = append(args, value)
	}
	if strings.TrimSpace(before.Title) != t.Title {
		add("title", t.Title)
		add("title_explicitly_set", true)
	}
	if strings.TrimSpace(before.Prompt) != t.Prompt {
		add("prompt", t.Prompt)
	}
	if before.Priority != t.Priority {
		add("priority", t.Priority)
	}
	if before.Tag != t.Tag {
		add("tag", t.Tag)
	}
	if before.ModelChoice() != t.ModelChoice() {
		add("agent_id", t.AgentID)
		add("model_selection", models.TaskModelExplicit)
	}
	if a, b := before.AgentDefinitionID, t.AgentDefinitionID; (a == nil) != (b == nil) || (a != nil && b != nil && *a != *b) {
		add("agent_definition_id", t.AgentDefinitionID)
	}
	if before.ChainConfig != t.ChainConfig {
		add("chain_config", t.ChainConfig)
	}
	if before.MergeTargetBranch != t.MergeTargetBranch {
		add("merge_target_branch", t.MergeTargetBranch)
	}
	// SQLite evaluates SET expressions against the original row. Reuse the bound
	// value for each changed field and the live column for the untouched one.
	action, trigger := "git_auto_action", "git_auto_trigger"
	if before.GitAutoAction != t.GitAutoAction {
		add(action, t.GitAutoAction)
		action = fmt.Sprintf("?%d", len(args))
	}
	if before.GitAutoTrigger != t.GitAutoTrigger {
		add(trigger, t.GitAutoTrigger)
		trigger = fmt.Sprintf("?%d", len(args))
	}
	if before.GitAutoAction != t.GitAutoAction || before.GitAutoTrigger != t.GitAutoTrigger || before.AutoMerge != t.AutoMerge || before.AutoMergeOnGoalAchieved != t.AutoMergeOnGoalAchieved {
		if t.AutoMerge && t.AutoMergeOnGoalAchieved {
			// Legacy edit_task requests can explicitly enable both merge flags.
			set = append(set, "auto_merge=("+action+"='merge')", "auto_merge_on_goal_achieved=("+action+"='merge')")
		} else {
			set = append(set,
				fmt.Sprintf("auto_merge=(%s='merge' AND %s='completion')", action, trigger),
				fmt.Sprintf("auto_merge_on_goal_achieved=(%s='merge' AND %s='goal_achieved')", action, trigger))
		}
	}
	return "UPDATE tasks SET " + strings.Join(set, ",") + " WHERE id=? AND project_id=?", append(args, t.ID, t.ProjectID)
}

// ActivateBlockedChild commits the handoff and any restoration together.
func (r *TaskRepo) ActivateBlockedChild(ctx context.Context, child *models.Task) error {
	if child.ParentTaskID == nil || child.Status != models.StatusPending {
		return persistence.ErrTaskEditConflict
	}
	return r.updateTask(ctx, child, true, nil, true)
}

func (r *TaskRepo) updateTask(ctx context.Context, t *models.Task, updateTitle bool, before *models.Task, chain bool) (result error) {
	// Legacy callers mutate the two booleans on a loaded task. Treat them
	// as input only when the canonical selection did not change.
	if t.GitAutoAction != "" && (t.AutoMerge != (t.GitAutoAction == models.GitMerge && t.GitAutoTrigger != models.GitGoal) || t.AutoMergeOnGoalAchieved != (t.GitAutoAction == models.GitMerge && t.GitAutoTrigger == models.GitGoal)) {
		old, err := r.GetByID(ctx, t.ID)
		if err != nil {
			return err
		}
		if old != nil && old.GitAutoAction == t.GitAutoAction && old.GitAutoTrigger == t.GitAutoTrigger && (old.AutoMerge != t.AutoMerge || old.AutoMergeOnGoalAchieved != t.AutoMergeOnGoalAchieved) {
			original := *t
			defer func() {
				if result != nil {
					*t = original
				}
			}()
			t.GitAutoAction = ""
			t.GitAutoTrigger = ""
		}
	}
	if err := t.NormalizeGitSettings(); err != nil {
		return err
	}
	var restored bool
	defer func() {
		if result == nil && chain {
			t.ArchivedAt, t.TrashedAt = nil, nil
			if restored {
				r.visibilityChanged(ctx, t.ProjectID, t.ID)
			}
		}
		if result == nil {
			r.invalidateBoard(ctx, t.ID)
		}
	}()
	apply := func(tx sqlExecutor) error {
		exec := tx.ExecContext
		if chain {
			// Don't overwrite a child already started or detached during lineage resolution.
			var hidden bool
			err := tx.QueryRowContext(ctx, `SELECT archived_at IS NOT NULL OR trashed_at IS NOT NULL
				FROM tasks WHERE id=? AND project_id=? AND parent_task_id=? AND status='blocked'`, t.ID, t.ProjectID, *t.ParentTaskID).Scan(&hidden)
			if errors.Is(err, sql.ErrNoRows) || (hidden && t.Category != models.CategoryActive) {
				return persistence.ErrTaskEditConflict
			}
			if err != nil {
				return err
			}
			if hidden {
				restored, err = reactivateHiddenTask(ctx, tx, t.ID)
				if err != nil {
					return err
				}
			}
		}
		if before != nil {
			query, args := taskSettingsUpdate(before, t)
			_, err := exec(ctx, query, args...)
			if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: tasks.project_id, tasks.title") {
				return persistence.ErrDuplicateTask
			}
			return err
		}
		autoMerge := 0
		if t.AutoMerge {
			autoMerge = 1
		}
		autoMergeOnGoalAchieved := 0
		if t.AutoMergeOnGoalAchieved {
			autoMergeOnGoalAchieved = 1
		}
		swarmConfig := defaultJSON(t.SwarmConfig)
		_, err := exec(ctx,
			`UPDATE tasks SET title = CASE WHEN ? THEN ? ELSE title END, title_explicitly_set = CASE WHEN ? THEN 1 ELSE title_explicitly_set END, category = ?, priority = ?, status = ?,
			 prompt = ?, agent_id = ?, model_selection = COALESCE(NULLIF(?,''),model_selection), agent_definition_id = ?, tag = ?, display_order = ?, parent_task_id = ?, chain_config = ?,
			 swarm_role = ?, swarm_status = ?, swarm_config = `+monotonicParentStopRevisionSQL+`, swarm_sequence = ?, auto_merge = ?, auto_merge_on_goal_achieved = ?, git_auto_action=?, git_auto_trigger=?, merge_target_branch = ?, base_branch = ?, base_commit_sha = ?, lineage_depth = ?, updated_at = datetime('now')
			 WHERE id = ?`,
			updateTitle, t.Title, updateTitle, t.Category, t.Priority, t.Status, t.Prompt, t.AgentID, t.ModelSelection, t.AgentDefinitionID, t.Tag, t.DisplayOrder, t.ParentTaskID, t.ChainConfig, t.SwarmRole, t.SwarmStatus,
			t.SwarmRole, swarmConfig, swarmConfig, swarmConfig, t.SwarmSequence, autoMerge, autoMergeOnGoalAchieved, t.GitAutoAction, t.GitAutoTrigger, t.MergeTargetBranch, t.BaseBranch, t.BaseCommitSHA, t.LineageDepth, t.ID)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: tasks.project_id, tasks.title") {
				return persistence.ErrDuplicateTask
			}
			return fmt.Errorf("updating task: %w", err)
		}
		return nil
	}
	identity, slack := models.SlackIngressIdentityFromContext(ctx)
	if !slack {
		if base, guarded := persistence.TaskEditBase(ctx, t.ID); guarded && !chain {
			return r.saveTaskSettings(ctx, t, base)
		}
		write := func(tx sqlExecutor) error {
			if err := authorizeTaskWrite(ctx, tx, t, true); err != nil {
				return err
			}
			return apply(tx)
		}
		if (before == nil || strings.TrimSpace(before.Prompt) != t.Prompt) && strings.Contains(t.Prompt, "](ov://user/") {
			return r.writeMentionedPrompt(ctx, t.ID, t.Prompt, func(tx sqlExecutor, _ string) error { return write(tx) })
		}
		return withImmediateTx(ctx, r.db, write)
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := authorizeSlackTaskMutation(ctx, tx, t.ID); err != nil {
			return err
		}
		if t.ProjectID != identity.ProjectID {
			return persistence.ErrProjectDenied
		}
		if t.HasGitAutomation() {
			role, err := projectRole(ctx, tx, identity.UserID, identity.ProjectID)
			if err != nil {
				return err
			}
			if role != "maintainer" && role != "owner" {
				return persistence.ErrProjectDenied
			}
		}
		if err := apply(tx); err != nil {
			return err
		}
		return projectAudit(ctx, tx, identity.ProjectID, identity.UserID, "slack.task_updated", t.ID, `{}`)
	})
}

const activeBoardTailOrderQuery = `SELECT COALESCE(MAX(display_order), -1) + 1
	FROM tasks
	WHERE project_id = ? AND (category = 'active' OR (category = 'scheduled' AND status = 'running'))`

const activeBoardTailOrderExpression = `(SELECT COALESCE(MAX(peer.display_order), -1) + 1
	FROM tasks peer
	WHERE peer.project_id = tasks.project_id
	  AND (peer.category = 'active' OR (peer.category = 'scheduled' AND peer.status = 'running')))`

func (r *TaskRepo) MoveTasksToActiveLane(ctx context.Context, projectID string, moves []persistence.ActiveLaneTaskMove, status models.TaskStatus) ([]persistence.ActiveLaneTaskAdmission, error) {
	if status != models.StatusPending && status != models.StatusRunning {
		return nil, fmt.Errorf("invalid active lane status: %s", status)
	}
	var admissions []persistence.ActiveLaneTaskAdmission
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		var err error
		admissions, err = moveTasksToActiveLaneTx(ctx, exec, projectID, moves, status)
		return err
	})
	if err != nil {
		return nil, err
	}
	if r.broadcaster != nil {
		for _, admission := range admissions {
			task := admission.Task
			r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskBoardUpdated, TaskID: task.ID, TaskName: task.Title, ProjectID: task.ProjectID, Category: string(task.Category), Status: string(task.Status)})
		}
	}
	return admissions, nil
}

func moveTasksToActiveLaneTx(ctx context.Context, exec sqlExecutor, projectID string, moves []persistence.ActiveLaneTaskMove, status models.TaskStatus) ([]persistence.ActiveLaneTaskAdmission, error) {
	admissions := make([]persistence.ActiveLaneTaskAdmission, 0, len(moves))
	seen := make(map[string]struct{}, len(moves))
	candidates := make([]models.Task, 0, len(moves))
	for _, move := range moves {
		if _, duplicate := seen[move.ID]; duplicate {
			return nil, fmt.Errorf("duplicate task in active lane move: %s", move.ID)
		}
		seen[move.ID] = struct{}{}
		task, err := getTaskWithExecutor(ctx, exec, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ? AND `+editableProjectPredicate(ctx, "project_id", projectID), move.ID, projectID)
		if err != nil {
			return nil, fmt.Errorf("loading active lane task %s: %w", move.ID, err)
		}
		if task == nil {
			return nil, fmt.Errorf("task not found in project: %s", move.ID)
		}
		if task.Category == models.CategoryScheduled || task.Category != move.ExpectedCategory || task.Status != move.ExpectedStatus || !matchesVisibilitySelection(ctx, task) {
			return nil, fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, move.ID)
		}
		if _, selected := persistence.TaskVisibilitySelection(ctx); selected {
			if err := authorizeSlackTaskMutation(ctx, exec, task.ID); err != nil {
				return nil, err
			}
			if err := authorizeSwarmWrite(ctx, exec, task.ID); err != nil {
				return nil, err
			}
		}
		// Recheck against the current role and task settings under the write lock.
		if actor, ok := models.PrincipalFromContext(ctx); ok {
			if err := requireTaskRunRole(ctx, exec, actor.UserID, task.ProjectID, task.CreatedVia, task.HasGitAutomation()); err != nil {
				return nil, err
			}
		}
		if task.Hidden() {
			// Only Details supplies the observed visibility. A stale board move must fail.
			restored, err := restoreActiveSelection(persistence.WithActiveLaneExpectedState(ctx, move), exec, task.ID)
			if err != nil {
				return nil, err
			}
			if !restored {
				return nil, fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, move.ID)
			}
			task.ArchivedAt, task.TrashedAt = nil, nil
		} else if task.Category == models.CategoryActive && task.Status == status {
			continue
		}
		var lifecycleOwned int
		if err := exec.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM thread_inputs i
				WHERE i.scope = 'task_thread' AND i.task_id = ? AND i.input_status = 'pending'
				UNION ALL SELECT 1 FROM executions e
				WHERE e.rowid = (SELECT latest.rowid FROM executions latest WHERE latest.task_id = ? ORDER BY latest.started_at DESC, latest.rowid DESC LIMIT 1)
				  AND e.is_followup = 1 AND e.status IN ('failed','cancelled') AND TRIM(e.prompt_sent) <> ''
				UNION ALL SELECT 1 FROM executions e
				WHERE e.task_id = ? AND e.status IN ('queued','running')
				UNION ALL SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id = ?
			)`, task.ID, task.ID, task.ID, task.ID).Scan(&lifecycleOwned); err != nil {
			return nil, fmt.Errorf("checking active lane lifecycle ownership for %s: %w", task.ID, err)
		}
		if task.LegacySwarmParent() || lifecycleOwned != 0 || task.Status == models.StatusQueued || task.Status == models.StatusRunning {
			return nil, fmt.Errorf("%w: %s", persistence.ErrActiveLaneLifecycleOwned, task.ID)
		}
		candidates = append(candidates, *task)
	}
	if len(candidates) == 0 {
		return admissions, nil
	}
	var nextOrder int
	if err := exec.QueryRowContext(ctx, activeBoardTailOrderQuery, projectID).Scan(&nextOrder); err != nil {
		return nil, fmt.Errorf("getting active tail order: %w", err)
	}
	for i := range candidates {
		if candidates[i].SharedWorker() {
			if err := checkSharedWorker(ctx, exec, candidates[i].ID, false); err != nil {
				return nil, err
			}
		}
		if models.IsAggregateProject(projectID) {
			if err := exec.QueryRowContext(ctx, activeBoardTailOrderQuery, candidates[i].ProjectID).Scan(&nextOrder); err != nil {
				return nil, err
			}
		}
		if _, err := exec.ExecContext(ctx, `UPDATE tasks
				SET category = 'active', status = ?, display_order = ?, completed_at = NULL, updated_at = datetime('now')
				WHERE id = ? AND project_id = ?`, status, nextOrder+i, candidates[i].ID, candidates[i].ProjectID); err != nil {
			return nil, fmt.Errorf("moving task %s to active lane: %w", candidates[i].ID, err)
		}
		candidates[i].Category = models.CategoryActive
		candidates[i].Status = status
		candidates[i].DisplayOrder = nextOrder + i
		candidates[i].CompletedAt = nil
		admission := persistence.ActiveLaneTaskAdmission{Task: candidates[i]}
		if status == models.StatusRunning {
			agentID := ""
			if candidates[i].AgentID != nil {
				agentID = *candidates[i].AgentID
			}
			execution := &models.Execution{TaskID: candidates[i].ID, AgentConfigID: agentID, Status: models.ExecQueued, PromptSent: candidates[i].Prompt, StartsNewContext: candidates[i].StartsNewContext}
			if err := createExecutionWithExecutor(ctx, exec, execution); err != nil {
				return nil, fmt.Errorf("reserving active lane execution for %s: %w", candidates[i].ID, err)
			}
			admission.ExecutionID = execution.ID
		}
		admissions = append(admissions, admission)
	}
	return admissions, nil
}

func updateCategoryTx(ctx context.Context, exec sqlExecutor, task *models.Task, category models.TaskCategory) error {
	id := task.ID
	if _, selected := persistence.TaskVisibilitySelection(ctx); selected {
		var exists bool
		if err := exec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schedules WHERE task_id=?)`, id).Scan(&exists); err != nil {
			return err
		}
		if exists != (category == models.CategoryScheduled) {
			return persistence.ErrTaskEditConflict
		}
	}
	if task.SharedWorker() && category == models.CategoryActive && task.Category != category && task.Status == models.StatusPending {
		if err := checkSharedWorker(ctx, exec, id, false); err != nil {
			return err
		}
	}
	if task.Category == category {
		return nil
	}

	var displayOrder int
	if category == models.CategoryActive {
		if err := exec.QueryRowContext(ctx, activeBoardTailOrderQuery, task.ProjectID).Scan(&displayOrder); err != nil {
			return fmt.Errorf("getting next display_order: %w", err)
		}
	} else if err := exec.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(display_order), -1) + 1 FROM tasks WHERE project_id = ? AND category = ?`,
		task.ProjectID, category).Scan(&displayOrder); err != nil {
		return fmt.Errorf("getting next display_order: %w", err)
	}
	if _, err := exec.ExecContext(ctx,
		`UPDATE tasks SET category = ?, display_order = ?, updated_at = datetime('now'), completed_at = CASE WHEN ? = 'completed' THEN datetime('now') ELSE NULL END WHERE id = ?`,
		category, displayOrder, string(category), id); err != nil {
		return fmt.Errorf("updating task category: %w", err)
	}
	if category != models.CategoryActive {
		if _, err := exec.ExecContext(ctx, `UPDATE executions SET status = 'cancelled', error_message = 'Task left the reserved running lane', completed_at = datetime('now')
				WHERE task_id = ? AND status = 'queued' AND is_followup = 0 AND dispatch_id IS NULL`, id); err != nil {
			return fmt.Errorf("cancelling reserved task execution: %w", err)
		}
	}
	return auditSwarmWrite(ctx, exec, id, "swarm.category_updated")
}

func (r *TaskRepo) UpdateCategory(ctx context.Context, id string, category models.TaskCategory) error {
	var task *models.Task
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		if err := requireTaskEdit(ctx, exec, id, false); err != nil {
			return err
		}
		if err := authorizeSwarmWrite(ctx, exec, id); err != nil {
			return err
		}
		var err error
		task, err = getTaskWithExecutor(ctx, exec, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("getting task before category update: %w", err)
		}
		if task == nil {
			return fmt.Errorf("task not found: %s", id)
		}
		if observed, ok := persistence.TaskVisibilitySelection(ctx); ok && (task.Hidden() || observed.Category != task.Category ||
			(category == models.CategoryCompleted && observed.Status == models.StatusCompleted && task.Status != models.StatusCompleted)) {
			return persistence.ErrTaskEditConflict
		}
		return updateCategoryTx(ctx, exec, task, category)
	})
	if err != nil {
		return err
	}

	if r.broadcaster != nil && task.Category != category {
		r.broadcaster.Publish(events.TaskEvent{
			ActorUserID: models.ActorUserID(ctx),
			Type:        events.TaskCategoryChanged,
			TaskID:      id,
			TaskName:    task.Title,
			ProjectID:   task.ProjectID,
			Category:    string(category),
			OldCategory: string(task.Category),
		})
	}
	return nil
}

// MoveCancelledToBacklogIfStillCancelled avoids moving a task out of Active
// after a follow-up has reactivated it during the user-stop transition.
func (r *TaskRepo) MoveCancelledToBacklogIfStillCancelled(ctx context.Context, id string) (bool, error) {
	var task *models.Task
	moved := false
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		var err error
		task, err = getTaskWithExecutor(ctx, exec, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("getting task before cancelled backlog move: %w", err)
		}
		if task == nil {
			return fmt.Errorf("task not found: %s", id)
		}
		if task.Status != models.StatusCancelled || task.Category == models.CategoryScheduled {
			return nil
		}
		if task.Category == models.CategoryBacklog {
			moved = true
			return nil
		}
		var displayOrder int
		if err := exec.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(display_order), -1) + 1 FROM tasks WHERE project_id = ? AND category = 'backlog'`,
			task.ProjectID).Scan(&displayOrder); err != nil {
			return fmt.Errorf("getting cancelled backlog display_order: %w", err)
		}
		if _, err := exec.ExecContext(ctx, `UPDATE tasks SET category = 'backlog', display_order = ?,
			updated_at = datetime('now'), completed_at = NULL WHERE id = ?`, displayOrder, id); err != nil {
			return fmt.Errorf("moving cancelled task to backlog: %w", err)
		}
		moved = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if moved && r.broadcaster != nil && task.Category != models.CategoryBacklog {
		r.broadcaster.Publish(events.TaskEvent{
			ActorUserID: models.ActorUserID(ctx),
			Type:        events.TaskCategoryChanged,
			TaskID:      id,
			TaskName:    task.Title,
			ProjectID:   task.ProjectID,
			Category:    string(models.CategoryBacklog),
			OldCategory: string(task.Category),
		})
	}
	return moved, nil
}

func (r *TaskRepo) RestoreBoardState(ctx context.Context, task models.Task) error {
	_, err := execBoundSQLite(ctx, r.db,
		`UPDATE tasks SET category = ?, status = ?, display_order = ?, completed_at = ?, updated_at = datetime('now') WHERE id = ?`,
		task.Category, task.Status, task.DisplayOrder, task.CompletedAt, task.ID)
	if err != nil {
		return fmt.Errorf("restoring task board state: %w", err)
	}
	if r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{
			ActorUserID: models.ActorUserID(ctx),
			Type:        events.TaskBoardUpdated,
			TaskID:      task.ID,
			TaskName:    task.Title,
			ProjectID:   task.ProjectID,
			Category:    string(task.Category),
			Status:      string(task.Status),
		})
	}
	return nil
}

func (r *TaskRepo) UpdateStatus(ctx context.Context, id string, status models.TaskStatus) error {
	return r.updateStatus(ctx, id, status, "")
}

// FailWebhookStartup records a failed first admission, including the planner if
// it was saved before submission failed. Never overwrite a concurrent run.
func (r *TaskRepo) FailWebhookStartup(ctx context.Context, taskID, message string) (bool, error) {
	var changed bool
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		result, err := tx.ExecContext(ctx, `UPDATE tasks SET status='failed', updated_at=datetime('now'),
			swarm_status=CASE WHEN swarm_role='swarm_parent' THEN 'failed' ELSE swarm_status END
			WHERE id=? AND created_via=? AND parent_task_id IS NULL
			AND ((status='pending' AND category='active') OR (status='blocked' AND swarm_role='swarm_parent'))
			AND NOT EXISTS (SELECT 1 FROM executions WHERE task_id=tasks.id)
			AND NOT EXISTS (SELECT 1 FROM tasks c WHERE c.parent_task_id=tasks.id
			  AND (c.swarm_role!='planner' OR c.status!='pending' OR EXISTS (SELECT 1 FROM executions WHERE task_id=c.id)))`, taskID, models.TaskOriginWebhook)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		changed = true
		if _, err = tx.ExecContext(ctx, `UPDATE tasks SET status='failed', swarm_status='failed', updated_at=datetime('now')
			WHERE parent_task_id=? AND swarm_role='planner' AND status='pending'`, taskID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO executions(id,task_id,status,prompt_sent,error_message,completed_at)
			SELECT lower(hex(randomblob(16))),id,'failed',prompt,?,datetime('now') FROM tasks
			WHERE id=? OR (parent_task_id=? AND swarm_role='planner')`, message, taskID, taskID)
		return err
	})
	if err == nil && changed {
		r.invalidateBoard(ctx, taskID)
	}
	return changed && err == nil, err
}

// BeginGitAction checkpoints successful model output before any external mutation.
// A late goal may claim a completed task only for its own pending execution.
func (r *TaskRepo) BeginGitAction(ctx context.Context, id, executionID, output string, tokens int, duration int64, deferred bool) error {
	var event events.TaskEvent
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := authorizeSwarmWrite(ctx, tx, id); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `UPDATE tasks SET status='running',git_auto_error='',updated_at=datetime('now')
   WHERE id=? AND ((?=0 AND status IN ('running','queued') AND git_auto_run IN ('',?)) OR (?=1 AND status='completed' AND git_auto_run=?))
   AND EXISTS (SELECT 1 FROM executions WHERE id=? AND task_id=tasks.id AND status IN ('running','completed'))
   RETURNING project_id,title,category`, id, deferred, executionID, deferred, executionID, executionID).Scan(&event.ProjectID, &event.TaskName, &event.Category)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task is no longer eligible for Git finalization")
		}
		if err != nil {
			return err
		}
		// The status trigger invalidates older pending goals on every new run.
		if _, err = tx.ExecContext(ctx, `UPDATE tasks SET git_auto_run=? WHERE id=?`, executionID, id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE executions SET tokens_used=?,duration_ms=? WHERE id=? AND status='running'`, tokens, duration, executionID); err != nil {
			return err
		}
		if output != "" {
			return finalizeDisplayOutput(ctx, tx, executionID, output)
		}
		return nil
	})
	if err == nil {
		r.invalidateBoard(ctx, id)
		if deferred && r.broadcaster != nil {
			event.Type, event.TaskID = events.TaskStatusChanged, id
			event.OldStatus, event.Status = string(models.StatusCompleted), string(models.StatusRunning)
			r.broadcaster.Publish(event)
		}
	}
	return err
}

func (r *TaskRepo) CompleteManagedGitRun(ctx context.Context, id, executionID string) error {
	return r.updateStatus(ctx, id, models.StatusCompleted, executionID)
}

func queueDeferredGoalGit(ctx context.Context, tx sqlExecutor, task *models.Task, executionID string) error {
	if task.GitAutoTrigger != models.GitGoal || task.GitAutoRun != "" || executionID == "" || (task.GitAutoAction != models.GitCreatePR && !task.AutoMergeOnGoalAchieved) || persistence.IsAutomationTaskCreatedVia(task.CreatedVia) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET git_auto_run=?,git_auto_error='' WHERE id=? AND status='completed'
 AND worktree_path!='' AND worktree_branch!='' AND EXISTS (SELECT 1 FROM executions WHERE id=? AND task_id=tasks.id AND status='completed')`, executionID, task.ID, executionID)
	return err
}

func (r *TaskRepo) updateStatus(ctx context.Context, id string, status models.TaskStatus, executionID string) error {
	var task *models.Task
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		if err := requireTaskEdit(ctx, exec, id, false); err != nil {
			return err
		}
		if err := authorizeSwarmWrite(ctx, exec, id); err != nil {
			return err
		}
		var err error
		task, err = getTaskWithExecutor(ctx, exec, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("getting task before status update: %w", err)
		}
		if task == nil {
			return fmt.Errorf("task not found: %s", id)
		}
		if task.SharedWorker() && !task.ReservesWorkerSlot() && (status == models.StatusRunning || status == models.StatusQueued || status == models.StatusPending) {
			if err := checkSharedWorker(ctx, exec, id, false); err != nil {
				return err
			}
		}
		if task.Status == status {
			return nil
		}

		displayOrder := task.DisplayOrder
		if (task.Category == models.CategoryActive && isActiveBoardStatus(status)) ||
			(task.Category == models.CategoryScheduled && status == models.StatusRunning) {
			if err := exec.QueryRowContext(ctx, activeBoardTailOrderQuery, task.ProjectID).Scan(&displayOrder); err != nil {
				return fmt.Errorf("getting next active display_order: %w", err)
			}
		}
		if _, err := exec.ExecContext(ctx,
			`UPDATE tasks SET status = ?, display_order = ?, updated_at = datetime('now') WHERE id = ?`,
			status, displayOrder, id); err != nil {
			return fmt.Errorf("updating task status: %w", err)
		}
		if status != models.StatusRunning {
			if _, err := exec.ExecContext(ctx, `UPDATE executions SET status = 'cancelled', error_message = 'Task left the reserved running lane', completed_at = datetime('now')
				WHERE task_id = ? AND status = 'queued' AND is_followup = 0 AND dispatch_id IS NULL`, id); err != nil {
				return fmt.Errorf("cancelling reserved task execution: %w", err)
			}
		}
		if err := queueDeferredGoalGit(ctx, exec, task, executionID); err != nil {
			return err
		}
		return auditSwarmWrite(ctx, exec, id, "swarm.status_updated")
	})
	if err != nil {
		return err
	}

	if r.broadcaster != nil && task.Status != status {
		r.broadcaster.Publish(events.TaskEvent{
			ActorUserID: models.ActorUserID(ctx),
			Type:        events.TaskStatusChanged,
			TaskID:      id,
			TaskName:    task.Title,
			ProjectID:   task.ProjectID,
			Status:      string(status),
			OldStatus:   string(task.Status),
			Category:    string(task.Category),
		})
	}
	return nil
}

// FinalizeExecutionCancellation moves a task to its cancelled board state only
// when no newer execution has already taken ownership of the task. A user can
// submit a follow-up while the cancelled execution is still unwinding; in that
// case the follow-up must retain the task state it established, even if it has
// already reached a terminal status.
func (r *TaskRepo) FinalizeExecutionCancellation(ctx context.Context, taskID, executionID string) (bool, error) {
	return r.finalizeStoppedRun(ctx, taskID, executionID, "", nil)
}

// CloseExecutionOnAccessError closes only the run at the observed admission
// stage. A delayed queue rejection must never stop an already claimed run.
func (r *TaskRepo) CloseExecutionOnAccessError(ctx context.Context, taskID, executionID string, expected models.ExecutionStatus, cause error) (bool, error) {
	if expected != models.ExecQueued && expected != models.ExecRunning {
		return false, errors.New("invalid execution admission status")
	}
	return r.finalizeStoppedRun(ctx, taskID, executionID, expected, cause)
}

func (r *TaskRepo) finalizeStoppedRun(ctx context.Context, taskID, executionID string, expectedStatus models.ExecutionStatus, cause error) (bool, error) {
	execStatus, message := persistence.AccessErrorOutcome(cause)
	taskStatus := models.StatusCancelled
	if expectedStatus != "" && execStatus == models.ExecFailed {
		taskStatus = models.StatusFailed
	}
	closed := false
	var task *models.Task
	finalized := false
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		// Legacy worker claims do not have an execution until dispatch. Only
		// touch the matching board state if no execution owns it instead.
		withoutExecution := expectedStatus != "" && executionID == ""
		if expectedStatus != "" && !withoutExecution {
			result, err := exec.ExecContext(ctx, `UPDATE executions SET status=?, completed_at=datetime('now'),
				error_message=?
				WHERE task_id=? AND id=? AND status=? AND dispatch_id IS NULL`, execStatus, message, taskID, executionID, expectedStatus)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				return err
			}
			closed = true
		}
		if !withoutExecution {
			var successor bool
			err := exec.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM executions newer WHERE newer.task_id=current.task_id AND newer.history_order>current.history_order
			) FROM executions current WHERE current.id=? AND current.task_id=?`, executionID, taskID).Scan(&successor)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("cancelled execution not found for task: %s", executionID)
			}
			if err != nil {
				return fmt.Errorf("checking cancellation execution ownership: %w", err)
			}
			if successor {
				return nil
			}
		}
		var err error
		task, err = getTaskWithExecutor(ctx, exec, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ?`, taskID)
		if err != nil {
			return fmt.Errorf("getting task before cancellation finalization: %w", err)
		}
		if task == nil {
			return fmt.Errorf("task not found: %s", taskID)
		}
		if expectedStatus != "" {
			if withoutExecution {
				actor, ok := models.PrincipalFromContext(ctx)
				if !ok || actor.UserID == "" {
					return nil
				}
				var ownsClaim bool
				if err := exec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_run_identities WHERE task_id=? AND user_id=?)`, taskID, actor.UserID).Scan(&ownsClaim); err != nil || !ownsClaim {
					return err
				}
				expected := models.StatusRunning
				if expectedStatus == models.ExecQueued {
					expected = models.StatusPending
				}
				if task.Category != models.CategoryActive || task.Status != expected {
					return nil
				}
			} else if task.Status != models.StatusRunning && task.Status != models.StatusQueued {
				return nil
			}
			var busy bool
			if err := exec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM executions WHERE task_id=? AND status IN ('queued','running'))`, taskID).Scan(&busy); err != nil || busy {
				return err
			}
		}

		category := task.Category
		displayOrder := task.DisplayOrder
		movedToBacklog := false
		if taskStatus == models.StatusCancelled && category == models.CategoryActive {
			category = models.CategoryBacklog
			movedToBacklog = true
			if err := exec.QueryRowContext(ctx,
				`SELECT COALESCE(MAX(display_order), -1) + 1 FROM tasks WHERE project_id = ? AND category = ?`,
				task.ProjectID, category).Scan(&displayOrder); err != nil {
				return fmt.Errorf("getting cancellation backlog display_order: %w", err)
			}
		}
		if _, err := exec.ExecContext(ctx, `UPDATE tasks
			SET status = ?, category = ?, display_order = ?,
				completed_at = CASE WHEN ? THEN NULL ELSE completed_at END,
				updated_at = datetime('now')
			WHERE id = ?`, taskStatus, category, displayOrder, movedToBacklog, taskID); err != nil {
			return fmt.Errorf("finalizing task cancellation: %w", err)
		}
		finalized = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if finalized && r.broadcaster != nil {
		if task.Status != taskStatus {
			r.broadcaster.Publish(events.TaskEvent{
				ActorUserID: models.ActorUserID(ctx),
				Type:        events.TaskStatusChanged,
				TaskID:      task.ID,
				TaskName:    task.Title,
				ProjectID:   task.ProjectID,
				Status:      string(taskStatus),
				OldStatus:   string(task.Status),
				Category:    string(task.Category),
			})
		}
		if taskStatus == models.StatusCancelled && task.Category == models.CategoryActive {
			r.broadcaster.Publish(events.TaskEvent{
				ActorUserID: models.ActorUserID(ctx),
				Type:        events.TaskCategoryChanged,
				TaskID:      task.ID,
				TaskName:    task.Title,
				ProjectID:   task.ProjectID,
				Category:    string(models.CategoryBacklog),
				OldCategory: string(task.Category),
			})
		}
	}
	// An older execution can be closed without changing its successor's card.
	return finalized || closed, nil
}

func isActiveBoardStatus(status models.TaskStatus) bool {
	switch status {
	case models.StatusPending, models.StatusQueued, models.StatusRunning, models.StatusBlocked:
		return true
	default:
		return false
	}
}

// SetPendingIfNotRunningOrQueued atomically sets status to pending
// unless the task is already running or queued.
// Returns true if the task row was updated.
func (r *TaskRepo) SetPendingIfNotRunningOrQueued(ctx context.Context, id string) (bool, error) {
	task, err := r.GetByID(ctx, id)
	if err != nil {
		return false, fmt.Errorf("getting task before pending update: %w", err)
	}
	if task == nil {
		return false, fmt.Errorf("task not found: %s", id)
	}

	result, err := execBoundSQLite(ctx, r.db,
		`UPDATE tasks SET
			status = 'pending',
			display_order = CASE WHEN category = 'active' AND status <> 'pending' THEN `+activeBoardTailOrderExpression+`
				ELSE display_order END,
			updated_at = datetime('now')
		 WHERE archived_at IS NULL AND trashed_at IS NULL AND id = ? AND status NOT IN ('running', 'queued')`,
		id)
	if err != nil {
		return false, fmt.Errorf("setting task pending with guard: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("pending update rows affected: %w", err)
	}

	updated := rows > 0

	if updated && r.broadcaster != nil && task.Status != models.StatusPending {
		r.broadcaster.Publish(events.TaskEvent{
			ActorUserID: models.ActorUserID(ctx),
			Type:        events.TaskStatusChanged,
			TaskID:      id,
			TaskName:    task.Title,
			ProjectID:   task.ProjectID,
			Status:      string(models.StatusPending),
			OldStatus:   string(task.Status),
			Category:    string(task.Category),
		})
	}

	return updated, nil
}

// SetPendingIfNotRunningOrQueuedForEnabledSchedule sets status to pending only
// while the task is still eligible through an enabled, runnable schedule. The
// schedule predicate is evaluated in the same UPDATE as the task mutation so a
// pause that commits first prevents linked-task reactivation.
func (r *TaskRepo) SetPendingIfNotRunningOrQueuedForEnabledSchedule(ctx context.Context, id, scheduleID string) (bool, error) {
	task, err := r.GetByID(ctx, id)
	if err != nil {
		return false, fmt.Errorf("getting task before scheduled pending update: %w", err)
	}
	if task == nil {
		return false, fmt.Errorf("task not found: %s", id)
	}

	result, err := execBoundSQLite(ctx, r.db,
		`UPDATE tasks SET
			status = 'pending',
			display_order = CASE WHEN category = 'active' AND status <> 'pending' THEN `+activeBoardTailOrderExpression+`
				ELSE display_order END,
			updated_at = datetime('now')
			 WHERE archived_at IS NULL AND trashed_at IS NULL AND id = ? AND status NOT IN ('running', 'queued')
			   AND EXISTS (
					SELECT 1 FROM schedules
					 WHERE schedules.id = ?
					   AND schedules.task_id = tasks.id
					   AND schedules.enabled = 1
					   AND (schedules.repeat_type <> ? OR schedules.next_run IS NOT NULL)
				)`,
		id, scheduleID, models.RepeatOnce)
	if err != nil {
		return false, fmt.Errorf("setting scheduled task pending with guard: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("scheduled pending update rows affected: %w", err)
	}

	updated := rows > 0
	if updated && r.broadcaster != nil && task.Status != models.StatusPending {
		r.broadcaster.Publish(events.TaskEvent{
			Type:      events.TaskStatusChanged,
			TaskID:    id,
			TaskName:  task.Title,
			ProjectID: task.ProjectID,
			Status:    string(models.StatusPending),
			OldStatus: string(task.Status),
			Category:  string(task.Category),
		})
	}
	return updated, nil
}

// Pending reviews and merges must run their role prompt before queued messages.
const taskThreadInputOwnsAdmissionPredicate = `EXISTS (
	SELECT 1 FROM thread_inputs i
	WHERE i.scope = 'task_thread' AND i.task_id = tasks.id AND i.input_status = 'pending'
	  AND EXISTS (SELECT 1 FROM executions history WHERE history.task_id = tasks.id)
	  AND NOT (tasks.status='pending' AND tasks.swarm_role IN ('reviewer','merger','integrator'))
)`

// ClaimTask atomically sets status to running only if the task is currently pending.
// Returns true if the claim succeeded, false if the task was already running/completed/failed.
func (r *TaskRepo) ClaimTask(ctx context.Context, id string) (bool, error) {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return false, fmt.Errorf("beginning task claim: %w", err)
	}
	defer cleanup()

	task, err := getTaskWithExecutor(ctx, tx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("getting task before claim: %w", err)
	}
	if task == nil {
		return false, fmt.Errorf("task not found: %s", id)
	}

	if task.Hidden() {
		return false, nil
	}
	if task.Status == models.StatusPending {
		if err := recheckSwarmDispatch(ctx, tx, task); err != nil {
			return false, err
		}
		if task.Status == models.StatusBlocked {
			if err := tx.Commit(); err != nil {
				return false, err
			}
			r.publishBlockedSwarmTask(task)
			return false, nil
		}
	}

	result, err := tx.ExecContext(ctx,
		`UPDATE tasks SET
			status = 'running',
			display_order = CASE WHEN category IN ('active', 'scheduled') THEN `+activeBoardTailOrderExpression+`
				ELSE display_order END,
			updated_at = datetime('now')
		 WHERE id = ? AND status = 'pending'
		   AND NOT EXISTS (SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id = tasks.id)
		   AND NOT EXISTS (SELECT 1 FROM schedule_dispatch_admissions a WHERE a.task_id = tasks.id)
           AND NOT EXISTS (SELECT 1 FROM task_computer_sessions c WHERE c.task_id = tasks.id AND c.handoff_kind <> '')
           AND NOT EXISTS (SELECT 1 FROM executions e WHERE e.task_id = tasks.id AND e.status = 'running')
		   AND NOT `+taskThreadInputOwnsAdmissionPredicate,
		id)
	if err != nil {
		return false, fmt.Errorf("claiming task: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claiming task rows affected: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("committing task claim: %w", err)
	}

	claimed := rows > 0

	// Publish event if the claim succeeded and broadcaster is available
	if claimed && r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{
			Type:      events.TaskStatusChanged,
			TaskID:    id,
			TaskName:  task.Title,
			ProjectID: task.ProjectID,
			Status:    string(models.StatusRunning),
			OldStatus: string(models.StatusPending),
			Category:  string(task.Category),
		})
	}

	return claimed, nil
}

// ClaimTaskForDispatch atomically validates worker admission, claims the Task,
// and loads its exact persisted behavior plus current Automation bindings. This
// prevents a concurrent Automation Save from mixing a stale queued snapshot
// with a replacement graph.
func (r *TaskRepo) ClaimTaskForDispatch(ctx context.Context, id string) (*persistence.TaskDispatchClaim, bool, error) {
	conn, finishImmediate, err := beginImmediateConn(ctx, r.db)
	if err != nil {
		return nil, false, err
	}
	defer finishImmediate()

	task, err := getTaskWithExecutor(ctx, conn, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ?`, id)
	if err != nil {
		return nil, false, fmt.Errorf("loading task for dispatch claim: %w", err)
	}
	if task == nil {
		return nil, false, fmt.Errorf("task not found: %s", id)
	}
	if task.Hidden() || task.Status != models.StatusPending || (task.Category != models.CategoryActive && task.Category != models.CategoryScheduled) {
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return nil, false, err
		}
		return &persistence.TaskDispatchClaim{Task: *task}, false, nil
	}

	if err := recheckSwarmDispatch(ctx, conn, task); err != nil {
		return nil, false, err
	}
	if task.Status == models.StatusBlocked {
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return nil, false, err
		}
		r.publishBlockedSwarmTask(task)
		return &persistence.TaskDispatchClaim{Task: *task}, false, nil
	}

	automationContext, err := contextForTaskWithExecutor(ctx, conn, task.ProjectID, task.ID)
	if err != nil {
		return nil, false, fmt.Errorf("loading task Automation context for dispatch claim: %w", err)
	}
	if persistence.IsAutomationTaskCreatedVia(task.CreatedVia) {
		automationContext.ProjectID = task.ProjectID
		automationContext.OriginTask = true
	}
	checkedBindings := map[string]bool{}
	for _, binding := range automationContext.Bindings {
		bindingKey := binding.AutomationID + "\x00" + binding.VersionID
		if checkedBindings[bindingKey] {
			continue
		}
		checkedBindings[bindingKey] = true
		var lifecycle models.AutomationLifecycleState
		err := conn.QueryRowContext(ctx, `SELECT lifecycle_state FROM automations
			WHERE project_id = ? AND id = ? AND published_version_id = ?`, task.ProjectID, binding.AutomationID, binding.VersionID).Scan(&lifecycle)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, false, fmt.Errorf("loading Automation lifecycle for dispatch claim: %w", err)
		}
		if lifecycle == models.AutomationActive {
			continue
		}
		if lifecycle == models.AutomationPaused && task.Category == models.CategoryActive {
			if _, err := conn.ExecContext(ctx, `INSERT INTO automation_paused_task_admissions
				(task_id, project_id, automation_id, version_id)
				SELECT ?, ?, ?, ? WHERE EXISTS (
					SELECT 1 FROM automation_activity_resources resource
					JOIN automation_activities activity ON activity.id = resource.activity_id
					WHERE resource.resource_type = 'task' AND resource.resource_id = ? AND resource.relation = 'child'
						AND activity.project_id = ? AND activity.automation_id = ? AND activity.version_id = ?
						AND activity.activity_type = 'create_task')
				ON CONFLICT(task_id) DO NOTHING`, task.ID, task.ProjectID, binding.AutomationID, binding.VersionID,
				task.ID, task.ProjectID, binding.AutomationID, binding.VersionID); err != nil {
				return nil, false, fmt.Errorf("preserving paused Automation task admission: %w", err)
			}
		} else if lifecycle == models.AutomationArchived {
			if _, err := conn.ExecContext(ctx, `DELETE FROM automation_paused_task_admissions WHERE task_id = ?`, task.ID); err != nil {
				return nil, false, fmt.Errorf("removing archived Automation task admission: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE tasks SET category = 'backlog', updated_at = datetime('now')
			WHERE id = ? AND project_id = ? AND status = 'pending' AND category IN ('active','scheduled')`, task.ID, task.ProjectID); err != nil {
			return nil, false, fmt.Errorf("demoting inactive Automation task before dispatch: %w", err)
		}
		task.Category = models.CategoryBacklog
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return nil, false, err
		}
		return &persistence.TaskDispatchClaim{Task: *task, AutomationContext: automationContext}, false, nil
	}
	if err := bindPublicationProducer(ctx, conn, task, &automationContext); err != nil {
		return nil, false, fmt.Errorf("loading publication task handoff: %w", err)
	}
	result, err := conn.ExecContext(ctx, `UPDATE tasks SET
		status = 'running',
		display_order = CASE WHEN category IN ('active', 'scheduled') THEN `+activeBoardTailOrderExpression+`
			ELSE display_order END,
		updated_at = datetime('now')
		WHERE id = ? AND status = 'pending' AND category IN ('active','scheduled')
		  AND NOT EXISTS (SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id = tasks.id)
		  AND NOT EXISTS (SELECT 1 FROM schedule_dispatch_admissions a WHERE a.task_id = tasks.id)
           AND NOT EXISTS (SELECT 1 FROM task_computer_sessions c WHERE c.task_id = tasks.id AND c.handoff_kind <> '')
           AND NOT EXISTS (SELECT 1 FROM executions e WHERE e.task_id = tasks.id AND e.status = 'running')
		  AND NOT `+taskThreadInputOwnsAdmissionPredicate, id)
	if err != nil {
		return nil, false, fmt.Errorf("claiming task for dispatch: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return nil, false, fmt.Errorf("dispatch claim rows affected: %w", err)
	}
	if rows != 1 {
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return nil, false, err
		}
		return &persistence.TaskDispatchClaim{Task: *task}, false, nil
	}
	if err := conn.QueryRowContext(ctx, `SELECT display_order FROM tasks WHERE id = ?`, id).Scan(&task.DisplayOrder); err != nil {
		return nil, false, fmt.Errorf("loading claimed task display order: %w", err)
	}
	task.Status = models.StatusRunning
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return nil, false, err
	}

	if r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskStatusChanged, TaskID: task.ID, TaskName: task.Title,
			ProjectID: task.ProjectID, Status: string(models.StatusRunning), OldStatus: string(models.StatusPending),
			Category: string(task.Category)})
	}
	return &persistence.TaskDispatchClaim{Task: *task, AutomationContext: automationContext}, true, nil
}

// ReserveScheduledRun uses the board's running-lane reservation for a manual
// run. Only a calendar occurrence may advance the schedule or use its identity.
func (r *TaskRepo) ReserveScheduledRun(ctx context.Context, id string) (*persistence.ActiveLaneTaskAdmission, error) {
	var admission *persistence.ActiveLaneTaskAdmission
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		task, err := getTaskWithExecutor(ctx, tx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id=?`, id)
		if err != nil {
			return err
		}
		if task == nil || task.Hidden() || task.Category != models.CategoryScheduled || task.LegacySwarmParent() || task.SharedWorker() {
			return persistence.ErrTaskEditConflict
		}
		admission, err = reserveScheduledRun(ctx, tx, task)
		return err
	})
	if err != nil {
		return nil, err
	}
	if admission != nil && r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskBoardUpdated, TaskID: id, TaskName: admission.Task.Title, ProjectID: admission.Task.ProjectID, Category: string(models.CategoryScheduled), Status: string(models.StatusRunning)})
	}
	return admission, nil
}

func reserveScheduledRun(ctx context.Context, tx sqlExecutor, task *models.Task) (*persistence.ActiveLaneTaskAdmission, error) {
	id := task.ID
	if actor, ok := models.PrincipalFromContext(ctx); ok {
		if err := requireTaskRunRole(ctx, tx, actor.UserID, task.ProjectID, task.CreatedVia, task.HasGitAutomation()); err != nil {
			return nil, err
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE tasks
			SET status = 'running', completed_at = NULL, updated_at = datetime('now'), display_order = `+activeBoardTailOrderExpression+`
			WHERE id = ? AND status NOT IN ('running','queued')
			  AND NOT EXISTS (SELECT 1 FROM executions e WHERE e.task_id = tasks.id AND e.status IN ('running','queued'))
			  AND NOT EXISTS (SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id = tasks.id)
			  AND NOT EXISTS (SELECT 1 FROM schedule_dispatch_admissions a WHERE a.task_id = tasks.id)
			  AND NOT EXISTS (SELECT 1 FROM task_computer_sessions c WHERE c.task_id = tasks.id AND c.handoff_kind <> '')
			  AND NOT `+taskThreadInputOwnsAdmissionPredicate, id)
	if err != nil {
		return nil, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return nil, err
	}
	execution := &models.Execution{TaskID: id, Status: models.ExecQueued, PromptSent: task.Prompt, StartsNewContext: task.StartsNewContext}
	if task.AgentID != nil {
		execution.AgentConfigID = *task.AgentID
	}
	if err := createIdentifiedExecution(ctx, tx, execution); err != nil {
		return nil, err
	}
	task.Status, task.CompletedAt = models.StatusRunning, nil
	return &persistence.ActiveLaneTaskAdmission{Task: *task, ExecutionID: execution.ID}, nil
}

func (r *TaskRepo) ListReservedActiveLaneAdmissions(ctx context.Context) ([]persistence.ActiveLaneTaskAdmission, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT t.id, e.id FROM tasks t JOIN executions e ON e.task_id = t.id
		WHERE t.archived_at IS NULL AND t.trashed_at IS NULL AND ((t.category IN ('active','scheduled') AND t.status = 'running') OR
        (t.category IN ('active','scheduled') AND t.status = 'pending' AND EXISTS (SELECT 1 FROM schedule_dispatch_admissions a WHERE a.task_id = t.id AND a.execution_id = e.id)))
        AND e.status = 'queued' AND e.is_followup = 0 AND e.dispatch_id IS NULL
		ORDER BY t.display_order ASC, e.started_at ASC, e.rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("listing reserved active lane admissions: %w", err)
	}
	var refs []struct{ taskID, executionID string }
	for rows.Next() {
		var ref struct{ taskID, executionID string }
		if err := rows.Scan(&ref.taskID, &ref.executionID); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	admissions := make([]persistence.ActiveLaneTaskAdmission, 0, len(refs))
	for _, ref := range refs {
		task, err := r.GetByID(ctx, ref.taskID)
		if err != nil {
			return nil, err
		}
		if task != nil {
			if err := r.db.QueryRowContext(ctx, `SELECT starts_new_context FROM executions WHERE id = ?`, ref.executionID).Scan(&task.StartsNewContext); err != nil {
				return nil, err
			}
			admissions = append(admissions, persistence.ActiveLaneTaskAdmission{Task: *task, ExecutionID: ref.executionID})
		}
	}
	return admissions, nil
}

// ClaimReservedTaskForDispatch atomically validates and starts the durable queued
// ordinary execution created by a running-lane board move or calendar occurrence.
func (r *TaskRepo) ClaimReservedTaskForDispatch(ctx context.Context, id, executionID string) (*persistence.TaskDispatchClaim, bool, error) {
	conn, finishImmediate, err := beginImmediateConn(ctx, r.db)
	if err != nil {
		return nil, false, err
	}
	defer finishImmediate()
	task, err := getTaskWithExecutor(ctx, conn, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ?`, id)
	if err != nil {
		return nil, false, fmt.Errorf("loading preclaimed task for dispatch: %w", err)
	}
	if task == nil {
		return nil, false, fmt.Errorf("task not found: %s", id)
	}
	if task.Hidden() {
		return nil, false, nil
	}
	var reserved int
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM executions e WHERE e.id = ? AND e.task_id = ? AND e.status = 'queued' AND e.is_followup = 0 AND e.dispatch_id IS NULL
	)`, executionID, id).Scan(&reserved); err != nil {
		return nil, false, fmt.Errorf("validating reserved task execution: %w", err)
	}
	var blocked int
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id = ?
		UNION ALL SELECT 1 FROM executions e WHERE e.task_id = ? AND e.id <> ? AND e.status IN ('queued','running')
	)`, id, id, executionID).Scan(&blocked); err != nil {
		return nil, false, fmt.Errorf("validating reserved task admission: %w", err)
	}
	var calendar bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schedule_dispatch_admissions WHERE task_id = ? AND execution_id = ?)`, id, executionID).Scan(&calendar); err != nil {
		return nil, false, err
	}
	validTask := task.Status == models.StatusRunning && (task.Category == models.CategoryActive || task.Category == models.CategoryScheduled)
	if calendar {
		validTask = task.Status == models.StatusPending && (task.Category == models.CategoryActive || task.Category == models.CategoryScheduled)
	}
	if !validTask || reserved == 0 || blocked != 0 {
		if reserved != 0 {
			if _, err := conn.ExecContext(ctx, `UPDATE executions SET status = 'cancelled', error_message = 'Reserved task admission was superseded', completed_at = datetime('now') WHERE id = ? AND status = 'queued'`, executionID); err != nil {
				return nil, false, err
			}
		}
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return nil, false, err
		}
		return &persistence.TaskDispatchClaim{Task: *task}, false, nil
	}
	// A regenerated draft already has an execution-specific producer. Task
	// history also includes previous notifications, which cannot authorize it.
	automationContext, err := contextForExecutionWithExecutor(ctx, conn, task.ProjectID, executionID)
	pinned := len(automationContext.Bindings) != 0
	if err == nil && !pinned {
		automationContext, err = contextForTaskWithExecutor(ctx, conn, task.ProjectID, task.ID)
	}
	if err != nil {
		return nil, false, fmt.Errorf("loading preclaimed task Automation context: %w", err)
	}
	if persistence.IsAutomationTaskCreatedVia(task.CreatedVia) {
		automationContext.ProjectID = task.ProjectID
		automationContext.OriginTask = true
	}
	checkedBindings := map[string]bool{}
	for _, binding := range automationContext.Bindings {
		bindingKey := binding.AutomationID + "\x00" + binding.VersionID
		if checkedBindings[bindingKey] {
			continue
		}
		checkedBindings[bindingKey] = true
		var lifecycle models.AutomationLifecycleState
		err := conn.QueryRowContext(ctx, `SELECT lifecycle_state FROM automations
			WHERE project_id = ? AND id = ? AND published_version_id = ?`, task.ProjectID, binding.AutomationID, binding.VersionID).Scan(&lifecycle)
		if errors.Is(err, sql.ErrNoRows) {
			if !pinned {
				continue
			}
			// A replaced definition cannot authorize this reserved execution.
			lifecycle, err = models.AutomationArchived, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("loading preclaimed Automation lifecycle: %w", err)
		}
		if lifecycle == models.AutomationActive {
			continue
		}
		if lifecycle == models.AutomationPaused {
			if _, err := conn.ExecContext(ctx, `INSERT INTO automation_paused_task_admissions
				(task_id, project_id, automation_id, version_id)
				SELECT ?, ?, ?, ? WHERE EXISTS (
					SELECT 1 FROM automation_activity_resources resource
					JOIN automation_activities activity ON activity.id = resource.activity_id
					WHERE resource.resource_type = 'task' AND resource.resource_id = ? AND resource.relation = 'child'
						AND activity.project_id = ? AND activity.automation_id = ? AND activity.version_id = ?
						AND activity.activity_type = 'create_task')
				ON CONFLICT(task_id) DO NOTHING`, task.ID, task.ProjectID, binding.AutomationID, binding.VersionID,
				task.ID, task.ProjectID, binding.AutomationID, binding.VersionID); err != nil {
				return nil, false, fmt.Errorf("preserving paused preclaimed Automation admission: %w", err)
			}
		} else if lifecycle == models.AutomationArchived {
			if _, err := conn.ExecContext(ctx, `DELETE FROM automation_paused_task_admissions WHERE task_id = ?`, task.ID); err != nil {
				return nil, false, fmt.Errorf("removing archived preclaimed Automation admission: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE executions SET status = 'cancelled', error_message = 'Automation is not active', completed_at = datetime('now') WHERE id = ? AND status = 'queued'`, executionID); err != nil {
			return nil, false, err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE tasks SET status = 'pending', category = 'backlog', updated_at = datetime('now') WHERE id = ? AND status = 'running'`, task.ID); err != nil {
			return nil, false, err
		}
		task.Status = models.StatusPending
		task.Category = models.CategoryBacklog
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return nil, false, err
		}
		return &persistence.TaskDispatchClaim{Task: *task, AutomationContext: automationContext}, false, nil
	}
	if calendar && task.SharedWorker() {
		err := checkSharedWorker(ctx, conn, id, false)
		if errors.Is(err, errSwarmLeadCancelled) {
			// The schedule withdrawal trigger cancels the queued execution and
			// removes its reservation in this transaction.
			if _, err := conn.ExecContext(ctx, `UPDATE tasks SET status='cancelled', updated_at=datetime('now') WHERE id=?`, id); err != nil {
				return nil, false, err
			}
			if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
				return nil, false, err
			}
			task.Status = models.StatusCancelled
			if r.broadcaster != nil {
				r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskBoardUpdated, TaskID: id, TaskName: task.Title, ProjectID: task.ProjectID, Category: string(task.Category), Status: string(task.Status)})
			}
			return &persistence.TaskDispatchClaim{Task: *task}, false, nil
		}
		if errors.Is(err, errSwarmWorkerLimit) {
			// The scheduler retries the same durable admission on its next pass.
			return &persistence.TaskDispatchClaim{Task: *task}, false, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
	// Board moves into Running reserve an execution without a producer.
	// Regeneration already pinned its producer and work item when queued.
	if !pinned {
		if err := bindPublicationProducer(ctx, conn, task, &automationContext); err != nil {
			return nil, false, fmt.Errorf("loading publication task handoff: %w", err)
		}
	}
	if err := conn.QueryRowContext(ctx, `SELECT starts_new_context FROM executions WHERE id = ?`, executionID).Scan(&task.StartsNewContext); err != nil {
		return nil, false, err
	}
	if calendar {
		task.ScheduledRun = true
		if _, err := conn.ExecContext(ctx, `UPDATE tasks SET status = 'running', display_order = `+activeBoardTailOrderExpression+`, updated_at = datetime('now') WHERE id = ?`, id); err != nil {
			return nil, false, err
		}
		task.Status = models.StatusRunning
	}
	if _, err := conn.ExecContext(ctx, `UPDATE executions SET status = 'running', started_at = datetime('now'),
		prompt_sent = ?, agent_config_id = ?, starts_new_context = ?
		WHERE id = ? AND task_id = ? AND status = 'queued'`,
		task.Prompt, task.AgentID, task.StartsNewContext, executionID, id); err != nil {
		return nil, false, fmt.Errorf("claiming reserved task execution: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return nil, false, err
	}
	if r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskBoardUpdated, TaskID: task.ID, TaskName: task.Title, ProjectID: task.ProjectID, Category: string(task.Category), Status: string(task.Status)})
	}
	return &persistence.TaskDispatchClaim{Task: *task, AutomationContext: automationContext}, true, nil
}

// SearchByTitle searches for non-chat tasks matching a literal title substring within a project.
// Unicode case folding is shared by filtering and relevance ranking before limiting
// results: exact match first, then prefix match, then contains. Display titles are unchanged.
func (r *TaskRepo) SearchByTitle(ctx context.Context, projectID string, titleQuery string) ([]models.Task, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+viewerTaskColumns(ctx)+`
		 FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL AND project_id = ? AND category != 'chat' AND category != 'page_chat'
		 AND `+accessibleProjectPredicate(ctx, "project_id", false)+`
         AND instr(task_title_casefold(title), task_title_casefold(?)) > 0
		 ORDER BY
		   CASE WHEN task_title_casefold(title) = task_title_casefold(?) THEN 0
		        WHEN instr(task_title_casefold(title), task_title_casefold(?)) = 1 THEN 1
		        ELSE 2 END,
		   updated_at DESC
		 LIMIT 10`,
		projectID, titleQuery, titleQuery, titleQuery)
	if err != nil {
		return nil, fmt.Errorf("searching tasks by title: %w", err)
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		var t models.Task
		if err := rows.Scan(viewerTaskFields(&t)...); err != nil {
			return nil, fmt.Errorf("scanning task: %w", err)
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// taskDiscoveryRow is the private compact projection used by list_tasks. Keep it
// aligned with the response fields in service.taskDiscoverySummary.
type taskDiscoveryRow struct {
	ID             string
	Title          string
	Category       models.TaskCategory
	Status         models.TaskStatus
	Priority       int
	UpdatedAt      time.Time
	ParentTaskID   sql.NullString
	SwarmRole      models.SwarmRole
	WorktreeBranch string
	MergeStatus    models.MergeStatus
}

const taskDiscoverySelectColumns = `id, title, category, status, priority, updated_at, parent_task_id, swarm_role, worktree_branch, merge_status`

// swarmInspectionSelectColumns is the compact projection used by Workflow and
// read-only swarm inspection. Only dynamic workers expose a bounded assignment.
// A fresh run uses the original prompt again after any earlier follow-ups.
const swarmInspectionSelectColumns = `id, project_id, title, category, priority, status, updated_at, parent_task_id, swarm_role, swarm_status, swarm_sequence, worktree_branch, merge_status,
 CASE WHEN swarm_status='dynamic' AND swarm_role='worker' THEN substr(COALESCE((
   SELECT CASE WHEN e.is_followup=1 THEN NULLIF(e.prompt_sent,'') END
   FROM executions e WHERE e.task_id=t.id ORDER BY e.rowid DESC LIMIT 1
 ),prompt),1,512) ELSE '' END, ` + swarmLimitSQL + `, ` + workerCapacityQueuedColumn

func escapeSQLLikePatternLiteral(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}

// ListTasksForDiscovery returns a bounded, deterministic page of non-chat tasks for
// a single project, plus the total number of matching rows for pagination. It never
// crosses project boundaries and always excludes internal chat rows (CategoryChat).
//
// Ordering is deterministic: when a title query is supplied, results are ranked by
// relevance (exact, then prefix, then contains) and then by updated_at DESC with a
// task id tiebreaker; without a query, results are ordered by updated_at DESC, id ASC.
func (r *TaskRepo) ListTasksForDiscovery(ctx context.Context, projectID string, filter persistence.TaskDiscoveryFilter) ([]models.Task, int, error) {
	where := `archived_at IS NULL AND trashed_at IS NULL AND project_id = ? AND category != 'chat' AND category != 'page_chat' AND ` + accessibleProjectPredicate(ctx, "project_id", false)
	args := []any{projectID}

	query := strings.TrimSpace(filter.Query)
	if query != "" {
		queryPattern := escapeSQLLikePatternLiteral(query)
		where += ` AND title LIKE ? ESCAPE '\'`
		args = append(args, "%"+queryPattern+"%")
	}
	if cat := strings.TrimSpace(filter.Category); cat != "" {
		where += ` AND category = ?`
		args = append(args, cat)
	}
	if status := strings.TrimSpace(filter.Status); status != "" {
		where += ` AND status = ?`
		args = append(args, status)
	}
	switch mergeStatus := strings.TrimSpace(filter.MergeStatus); mergeStatus {
	case "":
	case "unmerged":
		where += ` AND worktree_branch != '' AND merge_status != 'merged'`
	default:
		where += ` AND merge_status = ?`
		args = append(args, mergeStatus)
	}

	var total int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting tasks for discovery: %w", err)
	}

	orderClause := ` ORDER BY updated_at DESC, id ASC`
	selectArgs := append([]any{}, args...)
	if query != "" {
		prefixPattern := escapeSQLLikePatternLiteral(query) + "%"
		orderClause = ` ORDER BY
				   CASE WHEN LOWER(title) = LOWER(?) THEN 0
				        WHEN LOWER(title) LIKE LOWER(?) ESCAPE '\' THEN 1
				        ELSE 2 END,
				   updated_at DESC, id ASC`
		selectArgs = append(selectArgs, query, prefixPattern)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 20
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	selectArgs = append(selectArgs, limit, offset)

	rows, err := r.db.QueryContext(ctx,
		`SELECT `+taskDiscoverySelectColumns+`
		 FROM tasks WHERE `+where+orderClause+`
		 LIMIT ? OFFSET ?`,
		selectArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing tasks for discovery: %w", err)
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		var row taskDiscoveryRow
		if err := rows.Scan(&row.ID, &row.Title, &row.Category, &row.Status, &row.Priority, &row.UpdatedAt, &row.ParentTaskID, &row.SwarmRole, &row.WorktreeBranch, &row.MergeStatus); err != nil {
			return nil, 0, fmt.Errorf("scanning task discovery row: %w", err)
		}
		task := models.Task{
			ID:             row.ID,
			Title:          row.Title,
			Category:       row.Category,
			Status:         row.Status,
			Priority:       row.Priority,
			UpdatedAt:      row.UpdatedAt,
			SwarmRole:      row.SwarmRole,
			WorktreeBranch: row.WorktreeBranch,
			MergeStatus:    row.MergeStatus,
		}
		if row.ParentTaskID.Valid {
			parentTaskID := row.ParentTaskID.String
			task.ParentTaskID = &parentTaskID
		}
		tasks = append(tasks, task)
	}
	return tasks, total, rows.Err()
}

// GetTaskForSwarmInspection loads one non-chat task by ID or exact title using a
// compact projection scoped to the supplied project. Exactly one selector must be
// supplied by callers.
func (r *TaskRepo) GetTaskForSwarmInspection(ctx context.Context, projectID, taskID, title string) (*models.Task, error) {
	projectID = strings.TrimSpace(projectID)
	taskID = strings.TrimSpace(taskID)
	title = strings.TrimSpace(title)
	if projectID == "" {
		return nil, fmt.Errorf("getting swarm inspection task: project id is required")
	}
	where := `archived_at IS NULL AND trashed_at IS NULL AND project_id = ? AND category != 'chat' AND category != 'page_chat' AND ` + workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id")
	args := []any{projectID}
	if taskID != "" {
		where += ` AND id = ?`
		args = append(args, taskID)
	} else if title != "" {
		where += ` AND title = ?`
		args = append(args, title)
	} else {
		return nil, fmt.Errorf("getting swarm inspection task: task id or title is required")
	}
	return r.getOneSwarmInspectionTask(ctx, `SELECT `+swarmInspectionSelectColumns+` FROM tasks t WHERE `+where+` LIMIT 1`, args...)
}

// ListSwarmChildrenForInspection returns compact, ordered child summaries for a
// swarm parent with bounded dynamic assignments and no execution or config payloads.
func (r *TaskRepo) ListSwarmChildrenForInspection(ctx context.Context, projectID, parentTaskID string) ([]models.Task, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+swarmInspectionSelectColumns+`
		 FROM tasks t
		 WHERE project_id = ? AND parent_task_id = ? AND category != 'chat' AND category != 'page_chat'
		   AND swarm_role IN ('planner','worker','reviewer','merger','integrator')
		   AND `+taskChildReadPredicate(ctx, "t")+`
		 ORDER BY swarm_sequence ASC,
		 CASE swarm_role WHEN 'planner' THEN 0 WHEN 'worker' THEN 1 WHEN 'reviewer' THEN 2 WHEN 'merger' THEN 3 WHEN 'integrator' THEN 3 ELSE 9 END,
		 created_at ASC, id ASC`, strings.TrimSpace(projectID), strings.TrimSpace(parentTaskID))
	if err != nil {
		return nil, fmt.Errorf("listing swarm children for inspection: %w", err)
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		task, err := scanSwarmInspectionTask(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scanning swarm inspection child: %w", err)
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (r *TaskRepo) getOneSwarmInspectionTask(ctx context.Context, query string, args ...any) (*models.Task, error) {
	t, err := scanSwarmInspectionTask(r.db.QueryRowContext(ctx, query, args...).Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting swarm inspection task: %w", err)
	}
	return &t, nil
}

func scanSwarmInspectionTask(scan func(dest ...any) error) (models.Task, error) {
	var t models.Task
	var parentTaskID sql.NullString
	err := scan(&t.ID, &t.ProjectID, &t.Title, &t.Category, &t.Priority, &t.Status, &t.UpdatedAt, &parentTaskID, &t.SwarmRole, &t.SwarmStatus, &t.SwarmSequence, &t.WorktreeBranch, &t.MergeStatus, &t.Prompt, &t.SwarmLimit, &t.WorkerCapacityQueued)
	if parentTaskID.Valid {
		value := parentTaskID.String
		t.ParentTaskID = &value
	}
	return t, err
}

func (r *TaskRepo) DeleteWithCleanupManifest(ctx context.Context, id string, beforeDelete func(persistence.TaskDeletionManifest) error) (persistence.TaskDeletionManifest, bool, error) {
	return r.deleteWithCleanupManifest(ctx, id, "", "", nil, beforeDelete)
}

func (r *TaskRepo) DeleteWithCleanupManifestIfCategory(ctx context.Context, id, projectID string, category models.TaskCategory, beforeDelete func(persistence.TaskDeletionManifest) error) (persistence.TaskDeletionManifest, bool, error) {
	return r.deleteWithCleanupManifest(ctx, id, projectID, string(category), nil, beforeDelete)
}

func (r *TaskRepo) DeleteWithCleanupManifestIfObserved(ctx context.Context, task *models.Task, beforeDelete func(persistence.TaskDeletionManifest) error) (persistence.TaskDeletionManifest, bool, error) {
	return r.deleteWithCleanupManifest(ctx, task.ID, task.ProjectID, string(task.Category), nil, beforeDelete, task)
}

func (r *TaskRepo) deleteWithCleanupManifest(ctx context.Context, id, projectID, category string, trashCutoff *time.Time, beforeDelete func(persistence.TaskDeletionManifest) error, observed ...*models.Task) (manifest persistence.TaskDeletionManifest, deleted bool, err error) {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return manifest, false, fmt.Errorf("beginning task deletion: %w", err)
	}
	defer cleanup()

	if trashCutoff != nil {
		// Fence cleanup and cancellation against a concurrent restore or re-trash.
		var trashedAt time.Time
		err = tx.QueryRowContext(ctx, `SELECT trashed_at FROM tasks WHERE id=? AND project_id=? AND trashed_at IS NOT NULL AND `+accessibleProjectPredicate(ctx, "project_id", true), id, projectID).Scan(&trashedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return manifest, false, nil
		}
		if err != nil {
			return manifest, false, err
		}
		if selected, ok := persistence.TaskVisibilitySelection(ctx); ok && (selected.ID != id || selected.TrashedAt == nil || !selected.TrashedAt.Equal(trashedAt)) {
			return manifest, false, nil
		}
		if !trashCutoff.IsZero() && trashedAt.After(*trashCutoff) {
			return manifest, false, nil
		}
		projectID = "" // Already checked above. Deletion has no category condition.
	}
	var notifications []events.TaskEvent
	manifest, deleted, err = r.deleteTaskTx(ctx, tx, id, projectID, category, trashCutoff != nil, beforeDelete, &notifications, observed...)
	if err != nil || !deleted {
		return manifest, false, err
	}
	if err = tx.Commit(); err != nil {
		return manifest, false, fmt.Errorf("committing task deletion: %w", err)
	}
	requestDeletionCleanup(r.db)
	if r.broadcaster != nil {
		for _, event := range notifications {
			r.broadcaster.Publish(event)
		}
	}
	return manifest, true, nil
}

func releaseSelectedTransfer(ctx context.Context, tx sqlExecutor, id, transferID, state string) error {
	var release string
	switch state {
	case "preparing":
		release = `DELETE FROM task_moves WHERE task_id=? AND id=? AND state='preparing' AND target_task_id=''`
	case "receiving":
		release = `DELETE FROM task_move_imports WHERE task_id=? AND transfer_id=? AND ready=0`
	default:
		return persistence.ErrTaskMoveChanged
	}
	result, releaseErr := tx.ExecContext(ctx, release, id, transferID)
	if releaseErr != nil {
		return releaseErr
	}
	n, releaseErr := result.RowsAffected()
	if releaseErr != nil {
		return releaseErr
	}
	if n != 1 {
		return persistence.ErrTaskMoveChanged
	}
	return nil
}

func (r *TaskRepo) deleteTaskTx(ctx context.Context, tx sqlExecutor, id, projectID, category string, detachChildren bool, beforeDelete func(persistence.TaskDeletionManifest) error, notifications *[]events.TaskEvent, observed ...*models.Task) (manifest persistence.TaskDeletionManifest, deleted bool, err error) {
	if err = requireTaskEdit(ctx, tx, id, false); err != nil {
		return manifest, false, err
	}
	// Release the matching transfer lock inside the deletion transaction so any
	// failure (including cleanup validation) restores the retryable transfer.
	transferID, state, explicit := persistence.TaskDeletionTransfer(ctx, id)
	if !detachChildren && explicit && projectID == "" && category == "" && transferID != "" {
		if err = releaseSelectedTransfer(ctx, tx, id, transferID, state); err != nil {
			return manifest, false, err
		}
	}
	where := `id = ? AND id NOT IN (SELECT task_id FROM task_moves) AND id NOT IN (SELECT task_id FROM task_move_imports WHERE ready=0)`
	args := []any{id}
	if projectID != "" || category != "" {
		where += ` AND project_id = ? AND category = ?`
		args = append(args, projectID, category)
	}
	// Check the selected lifecycle state under the same write transaction that
	// captures cleanup and deletes the row, before any runtime cancellation.
	// Only check the observed status here. This immediate transaction may
	// itself cancel a shared worker before removing it.
	checkWhere, checkArgs := where, args
	if len(observed) > 0 && observed[0] != nil {
		checkWhere += ` AND status = ?`
		checkArgs = append(checkArgs, observed[0].Status)
	}
	var exists int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE `+checkWhere, checkArgs...).Scan(&exists); err != nil {
		return manifest, false, fmt.Errorf("checking task for deletion: %w", err)
	}
	if exists == 0 {
		if explicit {
			return manifest, false, persistence.ErrTaskMoveChanged
		}
		return manifest, false, nil
	}

	if err = authorizeSlackTaskMutation(ctx, tx, id); err != nil {
		return manifest, false, err
	}

	var deletedProjectID, deletedTitle string
	var dynamicLead bool
	if err = tx.QueryRowContext(ctx, `SELECT project_id, title, swarm_role='swarm_parent' AND swarm_status='dynamic' FROM tasks WHERE id = ?`, id).Scan(&deletedProjectID, &deletedTitle, &dynamicLead); err != nil {
		return manifest, false, fmt.Errorf("reading deleted task event metadata: %w", err)
	}

	readPaths := func(query string, destination *[]string, queryArgs ...any) error {
		rows, queryErr := tx.QueryContext(ctx, query, queryArgs...)
		if queryErr != nil {
			return queryErr
		}
		defer rows.Close()
		for rows.Next() {
			var value string
			if scanErr := rows.Scan(&value); scanErr != nil {
				return scanErr
			}
			*destination = append(*destination, value)
		}
		return rows.Err()
	}
	// A trash purge owns only the selected row. Let ON DELETE SET NULL
	// detach children without cancelling them or including them in cleanup.
	if detachChildren {
		var active bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks w
    WHERE w.parent_task_id=? AND w.swarm_role='worker' AND w.swarm_status='dynamic'
    AND (w.status IN ('running','queued') OR (w.status='pending' AND w.category='active')
      OR EXISTS(SELECT 1 FROM executions e WHERE e.task_id=w.id AND e.status IN ('running','queued'))))`, id).Scan(&active)
		if err != nil || active {
			return manifest, false, err
		}
	} else if err = readPaths(`
		SELECT id
		FROM tasks
		WHERE parent_task_id = ?
		  AND swarm_role IN ('planner','worker','reviewer','merger','integrator')
		  AND EXISTS (
			SELECT 1 FROM tasks parent
			WHERE parent.id = ? AND parent.swarm_role = 'swarm_parent'
		  )
		ORDER BY swarm_sequence, created_at, id`, &manifest.SwarmChildTaskIDs, id, id); err != nil {
		return manifest, false, fmt.Errorf("listing swarm children for task deletion: %w", err)
	}
	if _, slack := models.SlackIngressIdentityFromContext(ctx); slack {
		for _, childID := range manifest.SwarmChildTaskIDs {
			if err = authorizeSlackTaskMutation(ctx, tx, childID); err != nil {
				return manifest, false, err
			}
		}
		if err = auditSlackTaskDeletion(ctx, tx, id); err != nil {
			return manifest, false, err
		}
	}
	// Delete shared workers first so the last owner of a shared attachment
	// collects it. Legacy swarm children and ordinary chains keep their history.
	manifest.TaskIDs = []string{id}
	if dynamicLead && !detachChildren {
		var workers []string
		if err = readPaths(`SELECT id FROM tasks WHERE parent_task_id=? AND project_id=? AND swarm_role='worker' AND swarm_status='dynamic'`, &workers, id, deletedProjectID); err != nil {
			return manifest, false, err
		}
		for _, workerID := range workers {
			worker, removed, workerErr := r.deleteTaskTx(ctx, tx, workerID, "", "", false, nil, notifications)
			if workerErr != nil {
				return manifest, false, workerErr
			}
			if !removed {
				return manifest, false, persistence.ErrTaskMoveChanged
			}
			manifest.TaskIDs = append(manifest.TaskIDs, workerID)
			manifest.TaskAttachmentPaths = append(manifest.TaskAttachmentPaths, worker.TaskAttachmentPaths...)
			manifest.ExecutionAttachmentPaths = append(manifest.ExecutionAttachmentPaths, worker.ExecutionAttachmentPaths...)
			manifest.GeneratedPreviewSources = append(manifest.GeneratedPreviewSources, worker.GeneratedPreviewSources...)
			manifest.PendingUploadSessionIDs = append(manifest.PendingUploadSessionIDs, worker.PendingUploadSessionIDs...)
		}
	}
	retired := len(manifest.PendingUploadSessionIDs)
	if err = readPaths(`
		SELECT ta.file_path
		FROM task_attachments ta
		WHERE ta.task_id = ?
		  AND NOT EXISTS (
			SELECT 1 FROM task_attachments other
			WHERE other.file_path = ta.file_path AND other.task_id <> ta.task_id
		  )`, &manifest.TaskAttachmentPaths, id); err != nil {
		return manifest, false, fmt.Errorf("listing task attachment paths for deletion: %w", err)
	}
	if err = readPaths(`
		SELECT ca.file_path
		FROM chat_attachments ca
		JOIN executions e ON e.id = ca.execution_id
		WHERE e.task_id = ?
		  AND NOT EXISTS (
			SELECT 1
			FROM chat_attachments other_ca
			JOIN executions other_e ON other_e.id = other_ca.execution_id
			WHERE other_ca.file_path = ca.file_path AND other_e.task_id <> e.task_id
		  )`, &manifest.ExecutionAttachmentPaths, id); err != nil {
		return manifest, false, fmt.Errorf("listing execution attachment paths for deletion: %w", err)
	}
	if err = readPaths(`SELECT f.file_path FROM generated_files f JOIN executions e ON e.id=f.execution_id WHERE e.task_id=?`, &manifest.GeneratedPreviewSources, id); err != nil {
		return manifest, false, fmt.Errorf("listing generated previews: %w", err)
	}
	if err = readPaths(`
		WITH owned_sessions(attachment_session_id) AS (
			SELECT ti.attachment_session_id
			FROM thread_inputs ti
			WHERE ti.task_id = ?
			  AND ti.attachment_session_id IS NOT NULL AND ti.attachment_session_id <> ''
			UNION
			SELECT ti.attachment_session_id
			FROM executions owner_execution
			CROSS JOIN thread_inputs ti INDEXED BY idx_thread_inputs_steering_turn
				ON ti.run_execution_id = owner_execution.id
			WHERE owner_execution.task_id = ? AND ti.task_id IS NULL
			  AND ti.attachment_session_id IS NOT NULL AND ti.attachment_session_id <> ''
		)
		SELECT owned.attachment_session_id
		FROM owned_sessions owned
		WHERE NOT EXISTS (
			SELECT 1 FROM thread_inputs other
			WHERE other.attachment_session_id IS NOT NULL AND other.attachment_session_id <> ''
			  AND other.attachment_session_id = owned.attachment_session_id
			  AND (
				(other.task_id IS NOT NULL AND other.task_id <> ?)
				OR (
					other.task_id IS NULL
					AND NOT EXISTS (
						SELECT 1 FROM executions other_execution
						WHERE other_execution.id = other.run_execution_id AND other_execution.task_id = ?
					)
				)
			  )
		  )`, &manifest.PendingUploadSessionIDs, id, id, id, id); err != nil {
		return manifest, false, fmt.Errorf("listing pending upload sessions for deletion: %w", err)
	}
	for _, sessionID := range manifest.PendingUploadSessionIDs[retired:] {
		if !isTaskDeletionUploadSessionID(sessionID) {
			return manifest, false, fmt.Errorf("invalid pending attachment session for task deletion: %q", sessionID)
		}
	}

	// Establish the durable cleanup boundary while the deletion transaction owns
	// the database connection. The migration triggers reject any later thread
	// input that attempts to acquire one of these sessions after commit.
	for _, sessionID := range manifest.PendingUploadSessionIDs[retired:] {
		if _, err = tx.ExecContext(ctx, `INSERT INTO retired_attachment_sessions(session_id) VALUES (?)`, sessionID); err != nil {
			return manifest, false, fmt.Errorf("retiring pending attachment session for task deletion: %w", err)
		}
	}

	if beforeDelete != nil {
		if err = beforeDelete(manifest); err != nil {
			return manifest, false, err
		}
	}
	// Deleting the worker cascades to its executions and clears the mailbox
	// references. Keep the same pending rows so in-flight acknowledgements work.
	if _, err = tx.ExecContext(ctx, `UPDATE task_mailbox AS mail SET body = `+taskMailBodySQL+`
		WHERE sender = ? AND result_execution_id IS NOT NULL`, id); err != nil {
		return manifest, false, fmt.Errorf("preserving pending worker reports: %w", err)
	}
	// The worker's edits survive deletion in the lead's checkout. Fire the
	// normal cancellation triggers while the parent link still exists.
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET status='cancelled'
		WHERE id=? AND swarm_role='worker' AND swarm_status='dynamic' AND parent_task_id IS NOT NULL
		AND (status IN ('running','queued') OR (status='pending' AND category='active'))`, id); err != nil {
		return manifest, false, fmt.Errorf("cancelling shared worker before deletion: %w", err)
	}
	if len(manifest.SwarmChildTaskIDs) > 0 {
		if _, err = tx.ExecContext(ctx, `
			UPDATE tasks
			SET category = 'completed',
				status = CASE
					WHEN status IN ('pending','queued','running','blocked') THEN 'cancelled'
					ELSE status
				END,
				swarm_status = CASE
					WHEN status IN ('pending','queued','running','blocked') THEN 'cancelled'
					ELSE swarm_status
				END,
				updated_at = datetime('now')
			WHERE parent_task_id = ?
			  AND swarm_role IN ('planner','worker','reviewer','merger','integrator')`, id); err != nil {
			return manifest, false, fmt.Errorf("terminalizing swarm children for task deletion: %w", err)
		}
	}
	children, err := r.detachedChildUpdates(ctx, tx, id)
	if err != nil {
		return manifest, false, err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE `+where, args...)
	if err != nil {
		return manifest, false, fmt.Errorf("deleting task: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return manifest, false, fmt.Errorf("getting deleted task count: %w", err)
	}
	if explicit && rows != 1 {
		return manifest, false, persistence.ErrTaskMoveChanged
	}
	if rows > 0 && r.broadcaster != nil {
		*notifications = append(*notifications, events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskDeleted, TaskID: id, ProjectID: deletedProjectID, TaskName: deletedTitle})
		*notifications = append(*notifications, children...)
	}
	return manifest, rows > 0, nil
}

func isTaskDeletionUploadSessionID(sessionID string) bool {
	if len(sessionID) != 32 {
		return false
	}
	for _, ch := range sessionID {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

// Capture direct children before ON DELETE SET NULL erases the relationship.
// Publish only after commit, using each child's own project for routing.
func (r *TaskRepo) detachedChildUpdates(ctx context.Context, tx sqlExecutor, id string) ([]events.TaskEvent, error) {
	if r.broadcaster == nil {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, project_id FROM tasks WHERE parent_task_id = ? AND category NOT IN ('chat','page_chat')`, id)
	if err != nil {
		return nil, fmt.Errorf("listing children for task deletion: %w", err)
	}
	defer rows.Close()
	return scanChildUpdates(ctx, rows)
}

func scanChildUpdates(ctx context.Context, rows *sql.Rows) ([]events.TaskEvent, error) {
	var children []events.TaskEvent
	for rows.Next() {
		ev := events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskProjectionChanged}
		if err := rows.Scan(&ev.TaskID, &ev.ProjectID); err != nil {
			return nil, err
		}
		children = append(children, ev)
	}
	return children, rows.Err()
}

func (r *TaskRepo) Delete(ctx context.Context, id string) error {
	_, slack := models.SlackIngressIdentityFromContext(ctx)
	if persistence.ServerMaintenance(ctx) && !slack && r.broadcaster == nil {
		_, err := execTaskDeletion(ctx, r.db, `DELETE FROM tasks WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("deleting task: %w", err)
		}
		return nil
	}
	var children []events.TaskEvent
	var project string
	var deleted bool
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireTaskEdit(ctx, tx, id, false); err != nil {
			return err
		}
		if slack {
			if err := authorizeSlackTaskMutation(ctx, tx, id); err != nil {
				return err
			}
			if err := auditSlackTaskDeletion(ctx, tx, id); err != nil {
				return err
			}
		}
		var err error
		children, err = r.detachedChildUpdates(ctx, tx, id)
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `DELETE FROM tasks WHERE id=? RETURNING project_id`, id).Scan(&project)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("deleting task: %w", err)
		}
		deleted = true
		return nil
	})
	if err != nil || !deleted {
		return err
	}
	requestDeletionCleanup(r.db)
	if r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskProjectionChanged, ProjectID: project, TaskID: id})
		for _, child := range children {
			r.broadcaster.Publish(child)
		}
	}
	return nil
}

func taskChildReadPredicate(ctx context.Context, table string) string {
	return workspaceChatPredicate(ctx, table+".project_id", table+".chat_owner_user_id") +
		" AND " + taskResourcePredicate(ctx, table+".parent_task_id", false)
}

// FindChainChildByParent includes chained tasks that became dynamic leads.
// Their workers belong to a separate swarm and are never chain children.
func (r *TaskRepo) FindChainChildByParent(ctx context.Context, parentTaskID string) (*models.Task, error) {
	row := r.db.QueryRowContext(ctx,
		`SELECT `+viewerTaskColumns(ctx)+`
		 FROM tasks WHERE parent_task_id = ?
		   AND (swarm_role = '' OR (swarm_role = 'swarm_parent' AND swarm_status = 'dynamic'))
		   AND `+taskChildReadPredicate(ctx, "tasks")+`
		 ORDER BY created_at ASC, id ASC
		 LIMIT 1`,
		parentTaskID)

	var t models.Task
	if err := row.Scan(viewerTaskFields(&t)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("finding chain child: %w", err)
	}
	return &t, nil
}

// FindBlockedChildByParent finds a blocked child task for the given parent task ID.
// Returns nil, nil if no blocked child exists.
func (r *TaskRepo) FindBlockedChildByParent(ctx context.Context, parentTaskID string) (*models.Task, error) {
	row := r.db.QueryRowContext(ctx,
		`SELECT `+viewerTaskColumns(ctx)+`
		 FROM tasks WHERE parent_task_id = ? AND status = ? AND `+taskChildReadPredicate(ctx, "tasks")+`
		 LIMIT 1`,
		parentTaskID, models.StatusBlocked)

	var t models.Task
	if err := row.Scan(viewerTaskFields(&t)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("finding blocked child: %w", err)
	}
	return &t, nil
}

// DeleteBlockedChildrenByParent follows only unstarted chain links. A protected
// child keeps its own descendants, even when its parent is removed.
func (r *TaskRepo) DeleteBlockedChildrenByParent(ctx context.Context, parentTaskID string) error {
	const chain = `WITH RECURSIVE chain(id, project_id) AS (
     SELECT id, project_id FROM tasks WHERE id = ?1
       AND (swarm_role = '' OR (swarm_role = 'swarm_parent' AND swarm_status = 'dynamic'))
     UNION
     SELECT t.id, t.project_id FROM chain c
     JOIN tasks t ON t.parent_task_id = c.id AND t.project_id = c.project_id
     WHERE t.status = ?2 AND t.swarm_role = '' AND t.archived_at IS NULL AND t.trashed_at IS NULL
       AND NOT EXISTS (SELECT 1 FROM task_pins p WHERE p.task_id = t.id)
       AND NOT EXISTS (SELECT 1 FROM executions e WHERE e.task_id = t.id)
 ), doomed AS MATERIALIZED (SELECT id FROM chain WHERE id <> ?1) `
	var removed, detached []events.TaskEvent
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		// Capture surviving children before ON DELETE SET NULL clears their links.
		if r.broadcaster != nil {
			rows, err := tx.QueryContext(ctx, chain+`SELECT id, project_id FROM tasks
        WHERE parent_task_id IN (SELECT id FROM doomed) AND id NOT IN (SELECT id FROM doomed)
          AND category NOT IN ('chat','page_chat')`, parentTaskID, models.StatusBlocked)
			if err != nil {
				return err
			}
			detached, err = scanChildUpdates(ctx, rows)
			rows.Close()
			if err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, chain+`DELETE FROM tasks WHERE id IN (SELECT id FROM doomed)
     RETURNING id, project_id, title`, parentTaskID, models.StatusBlocked)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			ev := events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskDeleted}
			if err := rows.Scan(&ev.TaskID, &ev.ProjectID, &ev.TaskName); err != nil {
				return err
			}
			removed = append(removed, ev)
		}
		return rows.Err()
	})
	if err != nil {
		return fmt.Errorf("deleting blocked children: %w", err)
	}
	if len(removed) > 0 {
		requestDeletionCleanup(r.db)
	}
	if r.broadcaster != nil {
		for _, child := range removed {
			r.broadcaster.Publish(child)
		}
		for _, child := range detached {
			r.broadcaster.Publish(child)
		}
	}
	return nil
}

// ListSwarmChildren returns the child metadata needed for swarm orchestration and
// rendering. It intentionally omits Prompt and ChainConfig so repeated status
// checks do not materialize full child instructions or chaining payloads.
func (r *TaskRepo) ListSwarmChildren(ctx context.Context, parentTaskID string) ([]models.Task, error) {
	return listSwarmChildren(ctx, r.db, parentTaskID)
}

func listSwarmChildren(ctx context.Context, db sqlExecutor, parentTaskID string) ([]models.Task, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT `+swarmChildTaskSelectColumns+`
				 FROM tasks WHERE parent_task_id = ? AND swarm_role IN ('planner','worker','reviewer','merger','integrator')
				 AND `+taskChildReadPredicate(ctx, "tasks")+`
				 ORDER BY swarm_sequence ASC,
				 CASE swarm_role WHEN 'planner' THEN 0 WHEN 'worker' THEN 1 WHEN 'reviewer' THEN 2 WHEN 'merger' THEN 3 WHEN 'integrator' THEN 3 ELSE 9 END,
				 created_at ASC`, parentTaskID)
	if err != nil {
		return nil, fmt.Errorf("listing swarm children: %w", err)
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		t, err := scanSwarmChildTask(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scanning swarm child: %w", err)
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// FindSwarmChildByRole returns the child metadata needed for swarm role
// orchestration. Use GetByID when callers need full Prompt or ChainConfig data.
func (r *TaskRepo) FindSwarmChildByRole(ctx context.Context, parentTaskID string, role models.SwarmRole) (*models.Task, error) {
	if role == models.SwarmRoleMerger {
		return r.getOneSwarmChild(ctx,
			`SELECT `+swarmChildTaskSelectColumns+`
				 FROM tasks WHERE parent_task_id = ? AND swarm_role IN ('merger','integrator')
				 AND `+taskChildReadPredicate(ctx, "tasks")+`
				 ORDER BY swarm_sequence ASC, CASE swarm_role WHEN 'merger' THEN 0 WHEN 'integrator' THEN 1 ELSE 9 END, created_at ASC LIMIT 1`, parentTaskID)
	}
	return r.getOneSwarmChild(ctx,
		`SELECT `+swarmChildTaskSelectColumns+`
				 FROM tasks WHERE parent_task_id = ? AND swarm_role = ? AND `+taskChildReadPredicate(ctx, "tasks")+`
				 ORDER BY swarm_sequence ASC, created_at ASC LIMIT 1`, parentTaskID, role)
}

func (r *TaskRepo) getOneSwarmChild(ctx context.Context, query string, args ...any) (*models.Task, error) {
	t, err := scanSwarmChildTask(r.db.QueryRowContext(ctx, query, args...).Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting swarm child: %w", err)
	}
	return &t, nil
}

func scanSwarmChildTask(scan func(dest ...any) error) (models.Task, error) {
	var t models.Task
	err := scan(&t.ID, &t.ProjectID, &t.Title, &t.Category,
		&t.Priority, &t.Status, &t.AgentID, &t.ModelSelection, &t.AgentDefinitionID, &t.Tag, &t.DisplayOrder, &t.ParentTaskID, &t.SwarmRole, &t.SwarmStatus, &t.SwarmConfig, &t.SwarmSequence, &t.WorktreePath, &t.WorktreeBranch, &t.AutoMerge, &t.AutoMergeOnGoalAchieved, &t.GitAutoAction, &t.GitAutoTrigger, &t.GitAutoRun, &t.GitAutoError, &t.MergeTargetBranch, &t.MergeStatus, &t.BaseBranch, &t.BaseCommitSHA, &t.LineageDepth, &t.CreatedVia, &t.TelegramChatID, &t.CreatedAt, &t.UpdatedAt, &t.CompletedAt, &t.SwarmExecutionActive, &t.SwarmInputPending)
	return t, err
}

func (r *TaskRepo) UpdateSwarmFields(ctx context.Context, id string, role models.SwarmRole, status, config string, sequence int) error {
	swarmConfig := defaultJSON(config)
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := authorizeSwarmWrite(ctx, tx, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE tasks SET swarm_role = ?, swarm_status = ?, swarm_config = `+monotonicParentStopRevisionSQL+`, swarm_sequence = ?, updated_at = datetime('now') WHERE id = ?`,
			role, status, role, swarmConfig, swarmConfig, swarmConfig, sequence, id)
		if err != nil {
			return err
		}
		return auditSwarmWrite(ctx, tx, id, "swarm.fields_updated")
	})
	if err != nil {
		return fmt.Errorf("updating swarm fields: %w", err)
	}
	return nil
}

// ListActivePendingAdmissions returns the compact scheduler admission rows for
// active pending tasks. Keep these eligibility predicates in sync with the
// authoritative dispatch guards: reservations, queued/running executions, and
// pending task-thread inputs own admission and must remain excluded.
func (r *TaskRepo) ListActivePendingAdmissions(ctx context.Context) ([]persistence.ActiveTaskAdmission, error) {
	rows, err := r.db.QueryContext(ctx, activeTaskAdmissionQuery)
	if err != nil {
		return nil, fmt.Errorf("listing active pending task admissions: %w", err)
	}
	defer rows.Close()

	var admissions []persistence.ActiveTaskAdmission
	for rows.Next() {
		var admission persistence.ActiveTaskAdmission
		if err := rows.Scan(&admission.ID, &admission.ProjectID, &admission.Title,
			&admission.Category, &admission.Priority, &admission.Status, &admission.AgentID,
			&admission.AgentDefinitionID, &admission.ParentTaskID, &admission.SwarmRole, &admission.SwarmStatus); err != nil {
			return nil, fmt.Errorf("scanning active pending task admission: %w", err)
		}
		admissions = append(admissions, admission)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return admissions, nil
}

// ListStaleQueuedTasks finds active tasks with status='queued' that have been
// in that state for longer than the given duration. These may be orphaned by
// a thread follow-up goroutine that crashed or timed out without cleaning up.
func (r *TaskRepo) ListStaleQueuedTasks(ctx context.Context, staleDuration time.Duration) ([]models.Task, error) {
	cutoff := time.Now().UTC().Add(-staleDuration).Format("2006-01-02 15:04:05")
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+viewerTaskColumns(ctx)+`
		 FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL AND category = 'active' AND status = 'queued' AND updated_at < ?
		 AND NOT EXISTS (SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id = tasks.id)
		 AND NOT EXISTS (SELECT 1 FROM schedule_dispatch_admissions a WHERE a.task_id = tasks.id)
           AND NOT EXISTS (SELECT 1 FROM task_computer_sessions c WHERE c.task_id = tasks.id AND c.handoff_kind <> '')
           AND NOT EXISTS (SELECT 1 FROM executions e WHERE e.task_id = tasks.id AND e.status = 'running')
		 AND NOT EXISTS (SELECT 1 FROM thread_inputs i
		                 WHERE i.scope = 'task_thread' AND i.task_id = tasks.id AND i.input_status = 'pending')
		 ORDER BY priority DESC, display_order ASC, created_at ASC`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("listing stale queued tasks: %w", err)
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		var t models.Task
		if err := rows.Scan(viewerTaskFields(&t)...); err != nil {
			return nil, fmt.Errorf("scanning task: %w", err)
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// ReclaimStaleQueuedTask atomically returns an ownerless stale queued task to
// pending. The ownership guards close the window between stale-task listing and
// recovery so a newly admitted follow-up or reservation cannot be overwritten.
func (r *TaskRepo) ReclaimStaleQueuedTask(ctx context.Context, id string, staleDuration time.Duration) (bool, error) {
	cutoff := time.Now().UTC().Add(-staleDuration).Format("2006-01-02 15:04:05")
	result, err := execBoundSQLite(ctx, r.db, `UPDATE tasks
		SET status = 'pending', updated_at = datetime('now')
		WHERE archived_at IS NULL AND trashed_at IS NULL AND id = ? AND category = 'active' AND status = 'queued' AND updated_at < ?
		  AND NOT EXISTS (SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id = tasks.id)
		  AND NOT EXISTS (SELECT 1 FROM executions e WHERE e.task_id = tasks.id AND e.status IN ('queued', 'running'))
		  AND NOT EXISTS (SELECT 1 FROM thread_inputs i
		                  WHERE i.scope = 'task_thread' AND i.task_id = tasks.id AND i.input_status = 'pending')`, id, cutoff)
	if err != nil {
		return false, fmt.Errorf("reclaiming stale queued task: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("checking stale queued task reclaim: %w", err)
	}
	return changed == 1, nil
}

func (r *TaskRepo) ListWithSchedulesByProject(ctx context.Context, projectID string) ([]persistence.TaskWithSchedule, error) {
	rows, err := r.db.QueryContext(ctx, scheduleCalendarQuery(ctx, projectID), projectID)
	if err != nil {
		return nil, fmt.Errorf("listing tasks with schedules: %w", err)
	}
	defer rows.Close()

	var results []persistence.TaskWithSchedule
	for rows.Next() {
		var tws persistence.TaskWithSchedule
		var schedID, schedTaskID sql.NullString
		var schedTimezone, localTime string
		var monthlyDay int
		var moves occurrenceMoves
		var schedRunAt, schedCreatedAt, schedUpdatedAt sql.NullTime
		var schedRepeatType, schedRepeatInterval, schedEnabled, schedClearContext sql.NullString
		var schedNextRun, schedLastRun sql.NullTime

		if err := rows.Scan(
			&tws.Task.ID, &tws.Task.ProjectID, &tws.Task.Title, &tws.Task.Category, &tws.Task.Status,
			&schedID, &schedTaskID, &schedRunAt, &schedTimezone, &localTime, &monthlyDay, &moves, &schedRepeatType, &schedRepeatInterval, &schedEnabled, &schedClearContext, &schedNextRun, &schedLastRun, &schedCreatedAt, &schedUpdatedAt,
			&tws.AutomationScheduleName,
		); err != nil {
			return nil, fmt.Errorf("scanning task with schedule: %w", err)
		}

		if schedID.Valid {
			var enabled bool
			if schedEnabled.String == "1" || schedEnabled.String == "true" {
				enabled = true
			}
			var repeatInterval int
			if schedRepeatInterval.Valid {
				fmt.Sscanf(schedRepeatInterval.String, "%d", &repeatInterval)
			}
			tws.Schedule = &models.Schedule{
				ID:       schedID.String,
				TaskID:   schedTaskID.String,
				RunAt:    schedRunAt.Time,
				Timezone: schedTimezone, LocalTime: localTime, MonthlyDay: monthlyDay,
				OccurrenceMoves:     moves,
				RepeatType:          models.RepeatType(schedRepeatType.String),
				RepeatInterval:      repeatInterval,
				Enabled:             enabled,
				ClearContextOnStart: schedClearContext.String == "1" || schedClearContext.String == "true",
				CreatedAt:           schedCreatedAt.Time,
				UpdatedAt:           schedUpdatedAt.Time,
			}
			if schedNextRun.Valid {
				tws.Schedule.NextRun = &schedNextRun.Time
			}
			if schedLastRun.Valid {
				tws.Schedule.LastRun = &schedLastRun.Time
			}
		}

		results = append(results, tws)
	}
	return results, rows.Err()
}

// CountProjectStatus returns the active-category, queued-status, and failed-status counts for a
// project using the same card projection as the full task board. Hidden chat,
// ordinary scheduled, and swarm-child rows must not change the status shown by
// clients that previously counted rendered task cards.
func (r *TaskRepo) CountProjectStatus(ctx context.Context, projectID string) (persistence.ProjectTaskStatusCounts, error) {
	query := `
		SELECT
			COALESCE(SUM(CASE WHEN t.category = 'active'
				AND t.status NOT IN ('failed', 'cancelled')
				AND COALESCE(t.swarm_role, '') NOT IN ('planner', 'worker', 'reviewer', 'merger', 'integrator')
			THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN t.status = 'queued'
				AND COALESCE(t.swarm_role, '') NOT IN ('planner', 'worker', 'reviewer', 'merger', 'integrator')
				AND (
					t.category IN ('active', 'backlog', 'completed')
					OR (t.category = 'scheduled' AND EXISTS (
						SELECT 1
						FROM automation_dispatch_outbox d
						JOIN automation_task_run_reservations r
							ON r.dispatch_id = d.id AND r.task_id = d.task_id
						WHERE d.task_id = t.id
							AND d.execution_id IS NULL
							AND d.status IN ('pending', 'processing', 'submitted')
					))
				)
			THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN t.status = 'failed'
				AND t.category IN ('active', 'backlog', 'completed')
				AND COALESCE(t.swarm_role, '') NOT IN ('planner', 'worker', 'reviewer', 'merger', 'integrator')
			THEN 1 ELSE 0 END), 0)
		FROM tasks t
		WHERE t.archived_at IS NULL AND t.trashed_at IS NULL AND t.project_id = ? AND ` + workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id")

	var counts persistence.ProjectTaskStatusCounts
	if err := r.db.QueryRowContext(ctx, query, projectID).Scan(&counts.ActiveTasks, &counts.QueuedTasks, &counts.FailedTasks); err != nil {
		return persistence.ProjectTaskStatusCounts{}, fmt.Errorf("counting project task status: %w", err)
	}
	return counts, nil
}

func (r *TaskRepo) CountByProjectAndCategory(ctx context.Context, projectID string) (map[string]int, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT category, COUNT(*) FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL AND project_id = ? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")+` GROUP BY category`, projectID)
	if err != nil {
		return nil, fmt.Errorf("counting tasks: %w", err)
	}
	defer rows.Close()

	counts := make(map[string]int)
	for rows.Next() {
		var category string
		var count int
		if err := rows.Scan(&category, &count); err != nil {
			return nil, fmt.Errorf("scanning count: %w", err)
		}
		counts[category] = count
	}
	return counts, rows.Err()
}

// CountPendingByProject returns the number of active tasks waiting for worker
// execution for each project. This includes ordinary active pending tasks and
// active queued tasks that are blocked behind task-thread FIFO/capacity.
func (r *TaskRepo) CountPendingByProject(ctx context.Context) (map[string]int, error) {
	query := `SELECT project_id, COUNT(*) FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL AND category = 'active' AND status IN ('pending', 'queued')`
	if scope := workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"); scope != "1=1" {
		query += " AND " + scope
	}
	rows, err := r.db.QueryContext(ctx, query+` GROUP BY project_id`)
	if err != nil {
		return nil, fmt.Errorf("counting pending tasks by project: %w", err)
	}
	defer rows.Close()

	counts := make(map[string]int)
	for rows.Next() {
		var projectID string
		var count int
		if err := rows.Scan(&projectID, &count); err != nil {
			return nil, fmt.Errorf("scanning pending count: %w", err)
		}
		counts[projectID] = count
	}
	return counts, rows.Err()
}

// CountPendingForProject is CountPendingByProject for a single project.
func (r *TaskRepo) CountPendingForProject(ctx context.Context, projectID string) (int, error) {
	var count int
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL AND project_id = ? AND category = 'active' AND status IN ('pending', 'queued') AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"), projectID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting pending tasks for project: %w", err)
	}
	return count, nil
}

// ResetOrphanedRunning reclaims tasks whose process-local runner was lost.
// Tasks with durable queued follow-ups remain queue-owned (failed/backlog) until
// FIFO promotion; ownerless ordinary tasks return to pending for scheduler retry.
func (r *TaskRepo) ResetOrphanedRunning(ctx context.Context) (int, error) {
	result, err := execBoundSQLite(ctx, r.db,
		`UPDATE tasks
		 SET status = CASE
		       WHEN EXISTS (SELECT 1 FROM thread_inputs i
		                    WHERE i.scope = 'task_thread' AND i.task_id = tasks.id AND i.input_status = 'pending')
		       THEN 'failed' ELSE 'pending' END,
		     category = CASE
		       WHEN category != 'chat' AND category != 'page_chat' AND EXISTS (SELECT 1 FROM thread_inputs i
		                    WHERE i.scope = 'task_thread' AND i.task_id = tasks.id AND i.input_status = 'pending')
		       THEN 'backlog' ELSE category END,
		     updated_at = datetime('now')
		 WHERE status = 'running'
		   AND NOT EXISTS (
		     SELECT 1 FROM executions queued
		     WHERE queued.task_id = tasks.id AND queued.status = 'queued' AND queued.is_followup = 0 AND queued.dispatch_id IS NULL
		   )
		   AND NOT EXISTS (
		     SELECT 1 FROM automation_task_run_reservations r
		     JOIN automation_dispatch_outbox d ON d.id = r.dispatch_id
		     JOIN executions e ON e.dispatch_id = d.id AND e.task_id = tasks.id
		     WHERE r.task_id = tasks.id AND d.status IN ('processing','submitted') AND e.status = 'running'
		   )`)
	if err != nil {
		return 0, fmt.Errorf("resetting orphaned running tasks: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("getting rows affected: %w", err)
	}
	return int(rows), nil
}

// MoveCompletedActiveToCompleted moves tasks in one project with category='active' and status='completed'
// to category='completed'. Returns the number of tasks moved.
func (r *TaskRepo) MoveCompletedActiveToCompleted(ctx context.Context, projectID string) (int, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return 0, fmt.Errorf("moving completed active tasks to completed: project id is required")
	}
	var moved map[string][]string
	count := 0
	err := withBoundSQLiteConn(ctx, r.db, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx,
			`UPDATE tasks SET category = 'completed', updated_at = datetime('now'), completed_at = datetime('now')
 WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND archived_at IS NULL AND trashed_at IS NULL AND category = 'active' AND status = 'completed'
 RETURNING project_id, id`, projectID)
		if err != nil {
			return err
		}
		defer rows.Close()
		// Each retry must report only its own writes. Never send IDs across project boundaries.
		count, moved = 0, make(map[string][]string)
		for rows.Next() {
			var project, id string
			if err := rows.Scan(&project, &id); err != nil {
				return err
			}
			count++
			if r.broadcaster != nil {
				moved[project] = append(moved[project], id)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return 0, fmt.Errorf("moving completed active tasks to completed: %w", err)
	}
	for project, ids := range moved {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskProjectionChanged, ProjectID: project, TaskIDs: ids})
	}
	return count, nil
}

// ListByCategory returns all tasks in a specific category across all projects.
func (r *TaskRepo) ListByCategory(ctx context.Context, category models.TaskCategory) ([]models.Task, error) {
	query := `SELECT ` + viewerTaskColumns(ctx) + `
		 FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL AND category = ? AND ` + workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id") + `
		 ORDER BY display_order ASC, created_at ASC`

	rows, err := r.db.QueryContext(ctx, query, category)
	if err != nil {
		return nil, fmt.Errorf("listing tasks by category: %w", err)
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		var t models.Task
		if err := rows.Scan(viewerTaskFields(&t)...); err != nil {
			return nil, fmt.Errorf("scanning task: %w", err)
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// DeleteAllCompleted deletes all tasks in the 'completed' category.
// Returns the number of tasks deleted.
func (r *TaskRepo) DeleteAllCompleted(ctx context.Context, projectID string) (int, error) {
	result, err := execTaskDeletion(ctx, r.db,
		`DELETE FROM tasks WHERE id NOT IN (SELECT task_id FROM task_moves) AND id NOT IN (SELECT task_id FROM task_move_imports WHERE ready=0) AND category = 'completed' AND `+editableProjectPredicate(ctx, "project_id", projectID), projectID)
	if err != nil {
		return 0, fmt.Errorf("deleting completed tasks: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("getting rows affected: %w", err)
	}
	if rows > 0 && r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskProjectionChanged, ProjectID: projectID})
	}
	return int(rows), nil
}

// DeleteAllBacklog deletes all tasks in the 'backlog' category.
// Returns the number of tasks deleted.
func (r *TaskRepo) DeleteAllBacklog(ctx context.Context, projectID string) (int, error) {
	result, err := execTaskDeletion(ctx, r.db,
		`DELETE FROM tasks WHERE id NOT IN (SELECT task_id FROM task_moves) AND id NOT IN (SELECT task_id FROM task_move_imports WHERE ready=0) AND category = 'backlog' AND `+editableProjectPredicate(ctx, "project_id", projectID), projectID)
	if err != nil {
		return 0, fmt.Errorf("deleting backlog tasks: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("getting rows affected: %w", err)
	}
	if rows > 0 && r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskProjectionChanged, ProjectID: projectID})
	}
	return int(rows), nil
}

// DeleteAllChat deletes all tasks in the 'chat' category for a project.
// Executions are cascade-deleted via FK constraint.
// Returns the number of tasks deleted.
func (r *TaskRepo) DeleteAllChat(ctx context.Context, projectID string) (int, error) {
	result, err := execTaskDeletion(ctx, r.db,
		`DELETE FROM tasks WHERE category = 'chat' AND project_id = ? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"), projectID)
	if err != nil {
		return 0, fmt.Errorf("deleting chat tasks: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("getting rows affected: %w", err)
	}
	return int(rows), nil
}

// ListRunningChatTaskIDs returns IDs of chat tasks that are still running or pending
// for a project. Used to cancel active goroutines before clearing chat history.
func (r *TaskRepo) ListRunningChatTaskIDs(ctx context.Context, projectID string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id FROM tasks WHERE category = 'chat' AND project_id = ? AND status IN ('pending', 'queued', 'running') AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"), projectID)
	if err != nil {
		return nil, fmt.Errorf("listing running chat tasks: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning task id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Match the board's swarm grouping. Ordinary chained tasks also have a parent
// but remain independently executable.
const bulkBacklogTask = `archived_at IS NULL AND trashed_at IS NULL AND (parent_task_id IS NULL OR swarm_role NOT IN ('planner','worker','reviewer','merger','integrator'))`

// ActivateAllBacklog moves all eligible backlog tasks to Active in their existing
// manual board order, appending the group after the current Active tail.
func (r *TaskRepo) ActivateAllBacklog(ctx context.Context, projectID string) (int, error) {
	var activated []models.Task
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		rows, err := exec.QueryContext(ctx, `SELECT id, project_id, title, status, display_order FROM tasks
			WHERE category = 'backlog' AND `+editableProjectPredicate(ctx, "project_id", projectID)+`
			  AND `+bulkBacklogTask+` AND (status != 'blocked' OR swarm_role = 'swarm_parent')
			ORDER BY display_order ASC, created_at ASC, id ASC`, projectID)
		if err != nil {
			return fmt.Errorf("listing backlog tasks for activation: %w", err)
		}
		for rows.Next() {
			var task models.Task
			if err := rows.Scan(&task.ID, &task.ProjectID, &task.Title, &task.Status, &task.DisplayOrder); err != nil {
				rows.Close()
				return fmt.Errorf("scanning backlog task for activation: %w", err)
			}
			activated = append(activated, task)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(activated) == 0 {
			return nil
		}

		var nextOrder int
		if err := exec.QueryRowContext(ctx, activeBoardTailOrderQuery, projectID).Scan(&nextOrder); err != nil {
			return fmt.Errorf("getting active tail order: %w", err)
		}
		for i := range activated {
			if models.IsAggregateProject(projectID) {
				if err := exec.QueryRowContext(ctx, activeBoardTailOrderQuery, activated[i].ProjectID).Scan(&nextOrder); err != nil {
					return err
				}
			}
			if _, err := exec.ExecContext(ctx, `UPDATE tasks
				SET category = 'active', status = 'pending', display_order = ?, completed_at = NULL, updated_at = datetime('now')
				WHERE id = ? AND project_id = ? AND category = 'backlog'`, nextOrder+i, activated[i].ID, activated[i].ProjectID); err != nil {
				return fmt.Errorf("activating backlog task %s: %w", activated[i].ID, err)
			}
			activated[i].Category = models.CategoryActive
			activated[i].Status = models.StatusPending
			activated[i].DisplayOrder = nextOrder + i
			activated[i].CompletedAt = nil
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("activating backlog tasks: %w", err)
	}

	if r.broadcaster != nil {
		for _, task := range activated {
			r.broadcaster.Publish(events.TaskEvent{
				ActorUserID: models.ActorUserID(ctx),
				Type:        events.TaskCategoryChanged,
				TaskID:      task.ID,
				TaskName:    task.Title,
				ProjectID:   task.ProjectID,
				Category:    string(task.Category),
				Status:      string(task.Status),
			})
		}
	}
	return len(activated), nil
}

// PrepareSwarmParentForActiveLane atomically fences and transitions a
// lifecycle-owned parent before planner submission.
func (r *TaskRepo) PrepareSwarmParentForActiveLane(ctx context.Context, id string) error {
	expected, guarded := persistence.ActiveLaneExpectedState(ctx, id)
	if !guarded {
		return fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, id)
	}
	var task *models.Task
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		var err error
		task, err = getTaskWithExecutor(ctx, exec, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if task == nil || task.Category != expected.ExpectedCategory || task.Status != expected.ExpectedStatus || task.SwarmRole != models.SwarmRoleParent {
			return fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, id)
		}
		if err := authorizeSwarmWrite(ctx, exec, id); err != nil {
			return err
		}
		if _, err := restoreActiveSelection(ctx, exec, id); err != nil {
			return err
		}
		var displayOrder int
		if err := exec.QueryRowContext(ctx, activeBoardTailOrderQuery, task.ProjectID).Scan(&displayOrder); err != nil {
			return err
		}
		if _, err := exec.ExecContext(ctx, `UPDATE tasks SET category = 'active', status = 'blocked', display_order = ?, completed_at = NULL, updated_at = datetime('now') WHERE id = ?`, displayOrder, id); err != nil {
			return err
		}
		task.Category = models.CategoryActive
		task.Status = models.StatusBlocked
		task.DisplayOrder = displayOrder
		return auditSwarmWrite(ctx, exec, id, "swarm.active_lane_prepared")
	})
	if err != nil {
		return err
	}
	if r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskBoardUpdated, TaskID: task.ID, TaskName: task.Title, ProjectID: task.ProjectID, Category: string(task.Category), Status: string(task.Status)})
	}
	return nil
}

// ReorderTask moves a task to a new position within its category.
// The newPosition is the target display_order (0-indexed).
// All tasks between the old and new positions will have their display_order adjusted.
func (r *TaskRepo) ReorderTask(ctx context.Context, taskID string, newPosition int, projectScope ...string) error {
	return r.reorderTaskInScope(ctx, taskID, newPosition, len(projectScope) > 0 && models.IsAggregateProject(projectScope[0]), "", false)
}

const executableBacklogTask = bulkBacklogTask + ` AND (status IN ('pending', 'failed', 'cancelled', 'completed') OR (status = 'blocked' AND swarm_role = 'swarm_parent'))`

// ListBacklogByPriority returns backlog tasks for a project, filtered by priority.
// If priority is 0, returns all backlog tasks. Otherwise returns tasks with that exact priority.
func (r *TaskRepo) ListBacklogByPriority(ctx context.Context, projectID string, priority int) ([]models.Task, error) {
	query := `SELECT ` + viewerTaskColumns(ctx) + `
		 FROM tasks WHERE category = 'backlog' AND ` + analyticsProjectPredicate(ctx, "project_id", projectID) + ` AND ` + executableBacklogTask
	args := []any{projectID}

	if priority > 0 {
		query += ` AND priority = ?`
		args = append(args, priority)
	}

	query += ` ORDER BY priority DESC, display_order ASC, created_at ASC`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing backlog tasks by priority: %w", err)
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		var t models.Task
		if err := rows.Scan(viewerTaskFields(&t)...); err != nil {
			return nil, fmt.Errorf("scanning task: %w", err)
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// CountBacklogByPriority returns a map of priority -> count for backlog tasks in a project.
func (r *TaskRepo) CountBacklogByPriority(ctx context.Context, projectID string) (map[int]int, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT priority, COUNT(*) FROM tasks
		 WHERE category = 'backlog' AND `+analyticsProjectPredicate(ctx, "project_id", projectID)+` AND `+executableBacklogTask+`
		 GROUP BY priority ORDER BY priority DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("counting backlog tasks by priority: %w", err)
	}
	defer rows.Close()

	counts := make(map[int]int)
	for rows.Next() {
		var priority, count int
		if err := rows.Scan(&priority, &count); err != nil {
			return nil, fmt.Errorf("scanning count: %w", err)
		}
		counts[priority] = count
	}
	return counts, rows.Err()
}

// Use the lowest code point in each Unicode simple-fold group as its sort key.
// The tag picker uses the same simple folding via JavaScript's /iu matching.
func taskTagFoldKey(tag string) string {
	return strings.Map(func(r rune) rune {
		lowest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < lowest {
				lowest = next
			}
		}
		return lowest
	}, tag)
}

// SQLite's built-in NOCASE collation only covers ASCII.
func init() {
	sqlitedriver.MustRegisterCollationUtf8("task_tag_nocase", func(left, right string) int {
		return strings.Compare(taskTagFoldKey(left), taskTagFoldKey(right))
	})
}

func (r *TaskRepo) ListCustomTags(ctx context.Context, projectID string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT MIN(tag) FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL AND `+analyticsProjectPredicate(ctx, "project_id", projectID)+` AND category NOT IN ('chat','page_chat') AND tag COLLATE task_tag_nocase NOT IN ('','feature','bug') GROUP BY tag COLLATE task_tag_nocase ORDER BY tag COLLATE task_tag_nocase`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tags []string
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}

// ListByTags returns tasks matching the specified tags and optional filters.
// Tags can be a single tag or multiple tags (returns tasks matching ANY of the tags).
// Optional filters: projectID (empty string = all projects), category (empty string = all categories),
// minPriority (0 = no filter), status (empty string = all statuses).
func (r *TaskRepo) ListByTags(ctx context.Context, tags []models.TaskTag, projectID string, category models.TaskCategory, minPriority int, status models.TaskStatus) ([]models.Task, error) {
	query := `SELECT ` + viewerTaskColumns(ctx) + `
		 FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL`
	args := []any{}

	// Build tag filter (IN clause) - only if tags are provided
	if len(tags) > 0 {
		tagPlaceholders := make([]string, len(tags))
		for i, tag := range tags {
			tagPlaceholders[i] = "?"
			args = append(args, tag)
		}
		query += fmt.Sprintf(` AND tag COLLATE task_tag_nocase IN (%s)`, strings.Join(tagPlaceholders, ","))
	}

	// Apply optional filters
	if projectID != "" {
		query += ` AND ` + analyticsProjectPredicate(ctx, "project_id", projectID)
		args = append(args, projectID)
	}

	if category != "" {
		query += ` AND category = ?`
		args = append(args, category)
	}

	if minPriority > 0 {
		query += ` AND priority >= ?`
		args = append(args, minPriority)
	}

	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}

	query += ` ORDER BY priority DESC, display_order ASC, created_at ASC`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing tasks by tags: %w", err)
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		var t models.Task
		if err := rows.Scan(viewerTaskFields(&t)...); err != nil {
			return nil, fmt.Errorf("scanning task: %w", err)
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// UpdateAgentID accepts the Details picker values. Empty means Auto.
func (r *TaskRepo) UpdateAgentID(ctx context.Context, id, agentID string) error {
	var value *string
	mode := models.TaskModelExplicit
	switch agentID {
	case "", models.TaskModelAuto:
		mode = models.TaskModelAuto
	case models.TaskModelDefault:
		mode = models.TaskModelDefault
	default:
		value = &agentID
	}
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireTaskEdit(ctx, tx, id, false); err != nil {
			return err
		}
		if err := requireOwnedModel(ctx, tx, value); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET agent_id = ?, model_selection = ?, updated_at = datetime('now') WHERE id = ?`,
			value, mode, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("updating task agent id: %w", err)
	}
	r.invalidateBoard(ctx, id)
	return nil
}

// Keep the stored task's edit grant and its Git metadata change in one transaction.
func (r *TaskRepo) writeGitMetadata(ctx context.Context, id, query string, args ...any) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireTaskEdit(ctx, tx, id, false); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, query, append(args, id)...)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err == nil && count == 0 {
			return persistence.ErrProjectDenied
		}
		return err
	})
}

// UpdateWorktreeInfo sets the worktree path and branch for a task.
func (r *TaskRepo) UpdateWorktreeInfo(ctx context.Context, id, worktreePath, branch string) error {
	err := r.writeGitMetadata(ctx, id,
		`UPDATE tasks SET worktree_path = ?, worktree_branch = ?, updated_at = datetime('now') WHERE id = ?`,
		worktreePath, branch)
	if err != nil {
		return fmt.Errorf("updating worktree info: %w", err)
	}
	r.invalidateBoard(ctx, id)
	return nil
}

// UpdateMergeStatus sets the merge status for a task.
func (r *TaskRepo) UpdateMergeStatus(ctx context.Context, id string, status models.MergeStatus) error {
	err := r.writeGitMetadata(ctx, id,
		`UPDATE tasks SET merge_status = ?, updated_at = datetime('now') WHERE id = ?`,
		status)
	if err != nil {
		return fmt.Errorf("updating merge status: %w", err)
	}
	r.invalidateBoard(ctx, id)
	return nil
}

// SetActiveMergeConflictOwner records the only task allowed to recover a
// no-MERGE_HEAD conflict in a project's repository.
func (r *TaskRepo) SetActiveMergeConflictOwner(ctx context.Context, projectID, taskID string) error {
	err := r.writeGitMetadata(ctx, taskID, `
		INSERT INTO project_merge_conflict_owners (project_id, task_id, created_at)
		SELECT project_id, id, CURRENT_TIMESTAMP FROM tasks WHERE project_id = ? AND id = ?
		ON CONFLICT(project_id) DO UPDATE SET task_id = excluded.task_id, created_at = CURRENT_TIMESTAMP`,
		projectID)
	if err != nil {
		return fmt.Errorf("setting active merge conflict owner: %w", err)
	}
	return nil
}

// ActiveMergeConflictOwner returns the task recorded as the active conflict
// owner for a project, or an empty string when no owner is recorded.
func (r *TaskRepo) ActiveMergeConflictOwner(ctx context.Context, projectID string) (string, error) {
	var taskID string
	err := r.db.QueryRowContext(ctx, `
		SELECT task_id FROM project_merge_conflict_owners WHERE project_id = ?`, projectID).Scan(&taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("loading active merge conflict owner: %w", err)
	}
	return taskID, nil
}

// ClearActiveMergeConflictOwner removes ownership only when it still belongs
// to taskID, so one task cannot clear a newer task's conflict record.
func (r *TaskRepo) ClearActiveMergeConflictOwner(ctx context.Context, taskID string) error {
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireTaskEdit(ctx, tx, taskID, false); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM project_merge_conflict_owners WHERE task_id = ?`, taskID)
		return err
	})
	if err != nil {
		return fmt.Errorf("clearing active merge conflict owner: %w", err)
	}
	return nil
}

// UpdateMergeTargetBranch changes only the manual merge destination. It must
// preserve independently configured automatic merge flags, including concurrent edits.
func (r *TaskRepo) UpdateMergeTargetBranch(ctx context.Context, id, targetBranch string) error {
	err := r.writeGitMetadata(ctx, id, `UPDATE tasks SET merge_target_branch = ?, updated_at = datetime('now') WHERE id = ?`, targetBranch)
	if err == nil {
		r.invalidateBoard(ctx, id)
	}
	return err
}

// UpdateAutoMerge sets the completion auto-merge flag and merge target branch.
// Callers that expose both task settings should use UpdateAutoMergeSettings.
func (r *TaskRepo) UpdateAutoMerge(ctx context.Context, id string, autoMerge bool, targetBranch string) error {
	return r.UpdateAutoMergeSettings(ctx, id, autoMerge, nil, targetBranch)
}

// UpdateAutoMergeSettings updates both independent automatic merge settings.
// A nil goal setting preserves its current value for backward-compatible callers.
func (r *TaskRepo) UpdateAutoMergeSettings(ctx context.Context, id string, autoMerge bool, autoMergeOnGoalAchieved *bool, targetBranch string) (result error) {
	if autoMerge || (autoMergeOnGoalAchieved != nil && *autoMergeOnGoalAchieved) {
		if err := r.checkGitMerger(ctx, id); err != nil {
			return err
		}
	}
	defer func() {
		if result == nil {
			r.invalidateBoard(ctx, id)
		}
	}()
	apply := func(exec func(context.Context, string, ...interface{}) (sql.Result, error)) error {
		am := 0
		if autoMerge {
			am = 1
		}
		if autoMergeOnGoalAchieved == nil {
			_, err := exec(ctx,
				`UPDATE tasks SET auto_merge = ?, merge_target_branch = ?, updated_at = datetime('now') WHERE id = ?`,
				am, targetBranch, id)
			if err != nil {
				return fmt.Errorf("updating auto merge: %w", err)
			}
			return nil
		}
		goalAM := 0
		if *autoMergeOnGoalAchieved {
			goalAM = 1
		}
		_, err := exec(ctx,
			`UPDATE tasks SET auto_merge = ?, auto_merge_on_goal_achieved = ?, merge_target_branch = ?, updated_at = datetime('now') WHERE id = ?`,
			am, goalAM, targetBranch, id)
		if err != nil {
			return fmt.Errorf("updating auto merge settings: %w", err)
		}
		return nil
	}
	identity, slack := models.SlackIngressIdentityFromContext(ctx)
	if !slack {
		return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
			if err := requireTaskEdit(ctx, tx, id, true); err != nil {
				return err
			}
			return apply(tx.ExecContext)
		})
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := authorizeSlackTaskMutation(ctx, tx, id); err != nil {
			return err
		}
		role, err := projectRole(ctx, tx, identity.UserID, identity.ProjectID)
		if err != nil {
			return err
		}
		if role != "maintainer" && role != "owner" {
			return persistence.ErrProjectDenied
		}
		if err := apply(tx.ExecContext); err != nil {
			return err
		}
		return projectAudit(ctx, tx, identity.ProjectID, identity.UserID, "slack.task_merge_settings_updated", id, `{}`)
	})
}

// ClearWorktreeInfo removes worktree path/branch from a task (after cleanup).
func (r *TaskRepo) ClearWorktreeInfo(ctx context.Context, id string) error {
	err := r.writeGitMetadata(ctx, id,
		`UPDATE tasks SET worktree_path = '', worktree_branch = '', updated_at = datetime('now') WHERE id = ?`)
	if err != nil {
		return fmt.Errorf("clearing worktree info: %w", err)
	}
	r.invalidateBoard(ctx, id)
	return nil
}

// ListWithWorktrees returns accessible tasks that have active worktrees with only
// the columns needed by periodic cleanup decisions.
func (r *TaskRepo) ListWithWorktrees(ctx context.Context) ([]models.Task, error) {
	query := `SELECT ` + worktreeCleanupTaskSelectColumns + `
		 FROM tasks WHERE archived_at IS NULL AND trashed_at IS NULL AND id NOT IN (SELECT task_id FROM task_moves) AND id NOT IN (SELECT task_id FROM task_move_imports WHERE ready=0) AND worktree_path != '' AND worktree_branch != ''
		 AND ` + accessibleProjectPredicate(ctx, "tasks.project_id", false) + `
		 ORDER BY created_at ASC`

	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("listing tasks with worktrees: %w", err)
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		var t models.Task
		if err := rows.Scan(&t.ID, &t.ProjectID, &t.Status, &t.SwarmRole, &t.SwarmStatus, &t.WorktreePath, &t.WorktreeBranch, &t.AutoMergeOnGoalAchieved, &t.GitAutoAction, &t.GitAutoTrigger, &t.GitAutoRun, &t.GitAutoError, &t.MergeTargetBranch, &t.MergeStatus); err != nil {
			return nil, fmt.Errorf("scanning task worktree cleanup row: %w", err)
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return tasks, nil
}

// UpdateLineage sets the base_branch, base_commit_sha, and lineage_depth for a task.
func (r *TaskRepo) UpdateLineage(ctx context.Context, id, baseBranch, baseCommitSHA string, lineageDepth int) error {
	_, err := execBoundSQLite(ctx, r.db,
		`UPDATE tasks SET base_branch = ?, base_commit_sha = ?, lineage_depth = ?, updated_at = datetime('now') WHERE id = ?`,
		baseBranch, baseCommitSHA, lineageDepth, id)
	if err != nil {
		return fmt.Errorf("updating lineage: %w", err)
	}
	return nil
}

// HasNonTerminalDescendants returns true if the task has any descendants (direct or transitive)
// that are not in a terminal state (completed/failed/cancelled).
func (r *TaskRepo) HasNonTerminalDescendants(ctx context.Context, parentID string) (bool, error) {
	// Recursive CTE to find all descendants
	var count int
	err := r.db.QueryRowContext(ctx,
		`WITH RECURSIVE descendants(id) AS (
			SELECT id FROM tasks WHERE parent_task_id = ? AND `+taskChildReadPredicate(ctx, "tasks")+`
			UNION ALL
			SELECT t.id FROM tasks t JOIN descendants d ON t.parent_task_id = d.id
			WHERE `+workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id")+`
		)
		SELECT COUNT(*) FROM tasks WHERE id IN (SELECT id FROM descendants) AND status NOT IN ('completed', 'failed', 'cancelled')`,
		parentID).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("checking non-terminal descendants: %w", err)
	}
	return count > 0, nil
}

// UpdateTelegramOrigin marks a task as created via Telegram and stores the chat ID
// for sending completion notifications back.
func (r *TaskRepo) UpdateTelegramOrigin(ctx context.Context, id string, chatID int64) error {
	_, err := execBoundSQLite(ctx, r.db,
		`UPDATE tasks SET created_via = 'telegram', telegram_chat_id = ?, updated_at = datetime('now') WHERE id = ?`,
		chatID, id)
	if err != nil {
		return fmt.Errorf("updating telegram origin: %w", err)
	}
	return nil
}

// UpdateSlackOrigin marks a task as created via Slack.
func (r *TaskRepo) UpdateSlackOrigin(ctx context.Context, id string) error {
	_, err := execBoundSQLite(ctx, r.db,
		`UPDATE tasks SET created_via = 'slack', updated_at = datetime('now') WHERE id = ?`,
		id)
	if err != nil {
		return fmt.Errorf("updating slack origin: %w", err)
	}
	return nil
}

// UpdateEmailOrigin marks a task as created via Email.
func (r *TaskRepo) UpdateEmailOrigin(ctx context.Context, id string) error {
	_, err := execBoundSQLite(ctx, r.db,
		`UPDATE tasks SET created_via = 'email', updated_at = datetime('now') WHERE id = ?`,
		id)
	if err != nil {
		return fmt.Errorf("updating email origin: %w", err)
	}
	return nil
}

// UpdateDiscordOrigin marks a task as created via Discord.
func (r *TaskRepo) UpdateDiscordOrigin(ctx context.Context, id string) error {
	_, err := execBoundSQLite(ctx, r.db,
		`UPDATE tasks SET created_via = 'discord', updated_at = datetime('now') WHERE id = ?`,
		id)
	if err != nil {
		return fmt.Errorf("updating discord origin: %w", err)
	}
	return nil
}

// UpdateXOrigin marks a task as created through X.
func (r *TaskRepo) UpdateXOrigin(ctx context.Context, id string) error {
	return withBoundSQLiteConn(ctx, r.db, func(conn *sql.Conn) error {
		return updateXOriginWithExecutor(ctx, conn, id)
	})
}

// UpdateXOriginInTx marks a task as created through X using the caller's
// store transaction.
func (r *TaskRepo) UpdateXOriginInTx(ctx context.Context, tx persistence.Tx, id string) error {
	exec, err := executorFromTx(tx)
	if err != nil {
		return err
	}
	return updateXOriginWithExecutor(ctx, exec, id)
}

func updateXOriginWithExecutor(ctx context.Context, exec sqlExecutor, id string) error {
	_, err := exec.ExecContext(ctx, `UPDATE tasks SET created_via = 'x', updated_at = datetime('now') WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("updating X origin: %w", err)
	}
	return nil
}

func (r *TaskRepo) CountRunningByProject(ctx context.Context, projectID string) (int, error) {
	var count int
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks WHERE project_id = ? AND status = 'running' AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"), projectID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting running tasks by project: %w", err)
	}
	return count, nil
}

func (r *TaskRepo) CountRunningTotal(ctx context.Context) (int, error) {
	var count int
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks WHERE status = 'running'`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting total running tasks: %w", err)
	}
	return count, nil
}

// SetExecutionRepo shares the execution repository whose Automation projection
// wiring must observe execution completions finalized through this repository.
func (r *TaskRepo) SetExecutionRepo(executions *ExecutionRepo) {
	r.executions = executions
}

// CompleteExecutionSuccess makes execution completion and the final board state
// visible together. Pending steering or an already terminal execution changes neither.
func (r *TaskRepo) CompleteExecutionSuccess(ctx context.Context, executionID, output string, tokensUsed int, durationMs int64) (persistence.CompleteSuccessOutcome, error) {
	executions := r.executions
	if executions == nil {
		executions = NewExecutionRepo(r.db)
	}
	var task *models.Task
	outcome, err := executions.completeSuccessIfNoPendingSteering(ctx, executionID, output, tokensUsed, durationMs, func(tx sqlExecutor) error {
		var err error
		task, err = getTaskWithExecutor(ctx, tx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = (SELECT task_id FROM executions WHERE id = ?)`, executionID)
		if err != nil {
			return err
		}
		if task == nil {
			return fmt.Errorf("task not found for execution %s", executionID)
		}
		category := task.Category
		order := task.DisplayOrder
		if category == models.CategoryActive {
			category = models.CategoryCompleted
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(display_order), -1) + 1 FROM tasks WHERE project_id = ? AND category = ?`, task.ProjectID, category).Scan(&order); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'completed', category = ?, display_order = ?, updated_at = datetime('now'), completed_at = CASE WHEN category = 'active' THEN datetime('now') ELSE completed_at END WHERE id = ?`, category, order, task.ID); err != nil {
			return err
		}
		if err := queueDeferredGoalGit(ctx, tx, task, executionID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE executions SET status = 'cancelled', error_message = 'Task left the reserved running lane', completed_at = datetime('now') WHERE task_id = ? AND status = 'queued' AND is_followup = 0 AND dispatch_id IS NULL`, task.ID)
		return err
	})
	if err != nil || outcome != persistence.CompleteSuccessCompleted {
		return outcome, err
	}
	if r.broadcaster != nil {
		category := task.Category
		if category == models.CategoryActive {
			category = models.CategoryCompleted
		}
		if task.Status != models.StatusCompleted {
			r.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, TaskID: task.ID, TaskName: task.Title, ProjectID: task.ProjectID, Status: string(models.StatusCompleted), OldStatus: string(task.Status), Category: string(category)})
		}
		if category != task.Category {
			r.broadcaster.Publish(events.TaskEvent{Type: events.TaskCategoryChanged, TaskID: task.ID, TaskName: task.Title, ProjectID: task.ProjectID, Category: string(category), OldCategory: string(task.Category)})
		}
	}
	return outcome, nil
}

// UpdateGeneratedTitle changes only the title, and only while the original
// provisional title and prompt still match. Never overwrite execution state.
func (r *TaskRepo) UpdateGeneratedTitle(ctx context.Context, id, expectedTitle, expectedPrompt, title string) (bool, error) {
	result, err := execBoundSQLite(ctx, r.db, `UPDATE tasks SET title = ?, updated_at = datetime('now') WHERE id = ? AND title = ? AND prompt = ? AND title_explicitly_set = 0 AND `+inputWritePredicate(ctx), title, id, expectedTitle, expectedPrompt)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// Save the audit before runtime cleanup, so an audit failure cannot cancel work.
// The record still commits or rolls back with the subsequent deletion.
func auditSlackTaskDeletion(ctx context.Context, tx sqlExecutor, id string) error {
	identity, _ := models.SlackIngressIdentityFromContext(ctx)
	return projectAudit(ctx, tx, identity.ProjectID, identity.UserID, "slack.task_deleted", id, `{}`)
}

// IsPageConversation treats the durable binding as authoritative. The category
// also protects a newly-created conversation before its binding is inserted.
func (r *TaskRepo) IsPageConversation(ctx context.Context, id string) (bool, error) {
	var owned bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM page_conversations WHERE task_id=?) OR EXISTS(SELECT 1 FROM tasks WHERE id=? AND category='page_chat')`, id, id).Scan(&owned)
	return owned, err
}

// FinishGitPublication cannot acknowledge another execution's pending request.
func (r *TaskRepo) FinishGitPublication(ctx context.Context, id, run, message string) error {
	_, err := execBoundSQLite(ctx, r.db, `UPDATE tasks SET git_auto_run=CASE WHEN ?1='' THEN '' ELSE git_auto_run END,git_auto_error=?1 WHERE id=?2 AND git_auto_run=?3 AND git_auto_run!=''`, message, id, run)
	if err == nil {
		r.invalidateBoard(ctx, id)
	}
	return err
}
