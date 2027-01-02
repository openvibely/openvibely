package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type ExecutionRepo struct {
	broadcaster    *events.Broadcaster
	db             *sql.DB
	automationRepo *AutomationRepo
}

func NewExecutionRepo(db *sql.DB) *ExecutionRepo {
	return &ExecutionRepo{db: db}
}

func (r *ExecutionRepo) SetAutomationRepo(repo *AutomationRepo) {
	r.automationRepo = repo
}

const executionOutputSelect = displayOutputSQL

var executionOutputSelectAlias = strings.ReplaceAll(displayOutputSQL, "executions.id", "e.id")

const executionSelectColumns = `id, task_id, COALESCE(agent_config_id, ''), status, prompt_sent, ` + executionOutputSelect + `, reasoning_content, error_message,
		tokens_used, duration_ms, is_followup, starts_new_context, diff_output, cli_session_id, COALESCE(dispatch_id, ''), started_at, completed_at, CASE WHEN task_category = 'chat' THEN history_order ELSE rowid END, author_user_id, author_name`

// executionSelectColumnsLight omits reasoning_content and diff_output (substituting
// empty strings) so list/pagination queries don't load potentially very large blobs.
// The scan shape matches executionSelectColumns, so scanExecutionRow still works; the
// resulting Execution will have ReasoningContent == "" and DiffOutput == "".
const executionSelectColumnsLight = `id, task_id, COALESCE(agent_config_id, ''), status, prompt_sent, ` + executionOutputSelect + `, '' AS reasoning_content, error_message,
		tokens_used, duration_ms, is_followup, starts_new_context, '' AS diff_output, cli_session_id, COALESCE(dispatch_id, ''), started_at, completed_at, CASE WHEN task_category = 'chat' THEN history_order ELSE rowid END, author_user_id, author_name`

var executionSelectColumnsAlias = `e.id, e.task_id, COALESCE(e.agent_config_id, ''), e.status, e.prompt_sent, ` + executionOutputSelectAlias + `, e.reasoning_content, e.error_message,
			e.tokens_used, e.duration_ms, e.is_followup, e.starts_new_context, e.diff_output, e.cli_session_id, COALESCE(e.dispatch_id, ''), e.started_at, e.completed_at, CASE WHEN e.task_category = 'chat' THEN e.history_order ELSE e.rowid END, e.author_user_id, e.author_name`

var executionSelectColumnsAliasLight = `e.id, e.task_id, COALESCE(e.agent_config_id, ''), e.status, e.prompt_sent, ` + executionOutputSelectAlias + `, '' AS reasoning_content, e.error_message,
			e.tokens_used, e.duration_ms, e.is_followup, e.starts_new_context, '' AS diff_output, e.cli_session_id, COALESCE(e.dispatch_id, ''), e.started_at, e.completed_at, CASE WHEN e.task_category = 'chat' THEN e.history_order ELSE e.rowid END, e.author_user_id, e.author_name`

const taskExecutionCountSQL = `SELECT COUNT(*) FROM executions WHERE task_id = ?`

// taskThreadExecutionSelectColumns contains only the fields needed to render a
// runtime task-thread transcript. It deliberately omits execution metadata and
// detail-only payloads that the formatter never reads.
const taskThreadExecutionSelectColumns = `id, task_id, status, prompt_sent, ` + executionOutputSelect + `, error_message, is_followup, started_at, rowid, author_user_id, author_name`

const taskExecutionChronologicalPageSQL = `SELECT ` + taskThreadExecutionSelectColumns + ` FROM executions WHERE task_id = ? ORDER BY started_at ASC, rowid ASC LIMIT ? OFFSET ?`

const taskExecutionMetricsSQL = `SELECT
	(SELECT started_at FROM executions WHERE task_id = ? ORDER BY started_at DESC, rowid DESC LIMIT 1) AS latest_started_at,
	COALESCE((SELECT duration_ms FROM executions WHERE task_id = ? AND duration_ms > 0 ORDER BY started_at DESC, rowid DESC LIMIT 1), 0) AS latest_duration_ms`

const apiChatExecutionStatusSQL = `SELECT id, status, ` + executionOutputSelect + `, COALESCE(error_message, ''), tokens_used, duration_ms
	FROM executions WHERE id = ?`

func scanExecutionRow(scanner interface {
	Scan(dest ...interface{}) error
}) (models.Execution, error) {
	var e models.Execution
	err := scanner.Scan(&e.ID, &e.TaskID, &e.AgentConfigID, &e.Status, &e.PromptSent,
		&e.Output, &e.ReasoningContent, &e.ErrorMessage, &e.TokensUsed, &e.DurationMs, &e.IsFollowup,
		&e.StartsNewContext, &e.DiffOutput, &e.CliSessionID, &e.DispatchID, &e.StartedAt, &e.CompletedAt, &e.HistoryOrder, &e.AuthorUserID, &e.AuthorName)
	return e, err
}

func scanTaskThreadExecutionRow(scanner interface {
	Scan(dest ...interface{}) error
}) (models.Execution, error) {
	var e models.Execution
	err := scanner.Scan(&e.ID, &e.TaskID, &e.Status, &e.PromptSent, &e.Output, &e.ErrorMessage, &e.IsFollowup, &e.StartedAt, &e.HistoryOrder, &e.AuthorUserID, &e.AuthorName)
	return e, err
}

func (r *ExecutionRepo) ListByTask(ctx context.Context, taskID string) ([]models.Execution, error) {
	rows, err := r.db.QueryContext(ctx, executionReadScope(ctx)+
		`SELECT `+modelHistoryQuery(ctx, executionSelectColumnsLight, false)+` FROM executions WHERE task_id = ? ORDER BY started_at DESC`, taskID)
	if err != nil {
		return nil, fmt.Errorf("listing executions: %w", err)
	}
	defer rows.Close()

	return scanExecutionsNewestFirst(rows)
}

func (r *ExecutionRepo) GetTaskExecutionMetrics(ctx context.Context, taskID string) (models.TaskExecutionMetrics, error) {
	var metrics models.TaskExecutionMetrics
	var latestStarted sql.NullTime
	var latestDuration sql.NullInt64
	err := r.db.QueryRowContext(ctx, executionReadScope(ctx)+taskExecutionMetricsSQL, taskID, taskID).Scan(&latestStarted, &latestDuration)
	if err != nil {
		return metrics, fmt.Errorf("getting task execution metrics: %w", err)
	}
	if latestStarted.Valid {
		started := latestStarted.Time
		metrics.LatestStartedAt = &started
		metrics.MeasuredAt = time.Now().UTC()
	}
	if latestDuration.Valid {
		metrics.LatestDurationMs = latestDuration.Int64
	}
	return metrics, nil
}

func (r *ExecutionRepo) ListByTaskIDs(ctx context.Context, taskIDs []string) (map[string][]models.Execution, error) {
	if len(taskIDs) == 0 {
		return map[string][]models.Execution{}, nil
	}
	placeholders := make([]string, len(taskIDs))
	args := make([]interface{}, len(taskIDs))
	for i, id := range taskIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := r.db.QueryContext(ctx, executionReadScope(ctx)+
		`SELECT `+executionSelectColumnsLight+` FROM executions WHERE task_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY started_at DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("batch listing executions: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]models.Execution, len(taskIDs))
	for rows.Next() {
		e, err := scanExecutionRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning execution: %w", err)
		}
		result[e.TaskID] = append(result[e.TaskID], e)
	}
	return result, rows.Err()
}

func (r *ExecutionRepo) ListByProject(ctx context.Context, projectID string, limit int) ([]models.Execution, error) {
	rows, err := r.db.QueryContext(ctx, executionReadScope(ctx)+
		`SELECT `+executionSelectColumnsAliasLight+`
		 FROM executions e
		 JOIN tasks t ON t.id = e.task_id
		 WHERE t.project_id = ?
		 ORDER BY e.started_at DESC LIMIT ?`, projectID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing project executions: %w", err)
	}
	defer rows.Close()

	var execs []models.Execution
	for rows.Next() {
		e, err := scanExecutionRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning execution: %w", err)
		}
		execs = append(execs, e)
	}
	return execs, rows.Err()
}

func (r *ExecutionRepo) GetByID(ctx context.Context, id string) (*models.Execution, error) {
	columns := executionSelectColumns
	if persistence.ExecutionMetadataOnly(ctx) {
		columns = modelHistoryQuery(ctx, columns, false)
	}
	e, err := scanExecutionRow(r.db.QueryRowContext(ctx,
		`SELECT `+columns+` FROM executions WHERE id = ? AND EXISTS (SELECT 1 FROM tasks ct WHERE ct.id=executions.task_id AND `+workspaceChatPredicate(ctx, "ct.project_id", "ct.chat_owner_user_id")+`)`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting execution: %w", err)
	}
	return &e, nil
}

// IsTaskExecutionAtHistoryCutoff checks whether a rendered Stop still names
// the newest execution included in the task cancellation snapshot.
func (r *ExecutionRepo) IsTaskExecutionAtHistoryCutoff(ctx context.Context, taskID, execID string, cutoff int64) (bool, error) {
	var matches bool
	err := r.db.QueryRowContext(ctx, executionReadScope(ctx)+`SELECT EXISTS (
		SELECT 1 FROM executions
		WHERE task_id = ? AND id = ? AND history_order = ?
	)`, taskID, execID, cutoff).Scan(&matches)
	if err != nil {
		return false, fmt.Errorf("checking Stop execution ownership: %w", err)
	}
	return matches, nil
}

// GetAPIChatStatusByID returns only the execution fields needed by
// GET /api/chat/message/:id status polling. It intentionally omits prompt,
// reasoning, diff, timestamps, and other execution-detail payloads.
func (r *ExecutionRepo) GetAPIChatStatusByID(ctx context.Context, id string) (*models.Execution, error) {
	var e models.Execution
	err := r.db.QueryRowContext(ctx, executionReadScope(ctx)+apiChatExecutionStatusSQL, id).Scan(
		&e.ID, &e.Status, &e.Output, &e.ErrorMessage, &e.TokensUsed, &e.DurationMs)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting api chat execution status: %w", err)
	}
	return &e, nil
}

func (r *ExecutionRepo) GetByIDForProject(ctx context.Context, id, projectID string) (*models.Execution, error) {
	e, err := scanExecutionRow(r.db.QueryRowContext(ctx,
		`SELECT `+executionSelectColumnsAlias+`
		 FROM executions e
		 JOIN tasks t ON t.id = e.task_id
		 WHERE e.id = ? AND `+analyticsProjectPredicate(ctx, "t.project_id", projectID)+` AND `+workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id"), id, projectID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting project execution: %w", err)
	}
	return &e, nil
}

func (r *ExecutionRepo) GetLatestCompletedByTask(ctx context.Context, taskID string) (*models.Execution, error) {
	e, err := scanExecutionRow(r.db.QueryRowContext(ctx, executionReadScope(ctx)+
		`SELECT `+executionSelectColumns+` FROM executions WHERE task_id = ? AND status = ? ORDER BY completed_at DESC, started_at DESC, rowid DESC LIMIT 1`,
		taskID, models.ExecCompleted))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting latest completed execution: %w", err)
	}
	return &e, nil
}

func (r *ExecutionRepo) Create(ctx context.Context, e *models.Execution) error {
	unlockParent, err := lockSwarmParentFollowup(ctx, r.db, e.TaskID, e.IsFollowup)
	if err != nil {
		return err
	}
	defer unlockParent()
	_, identified := models.PrincipalFromContext(ctx)
	_, slack := models.SlackIngressIdentityFromContext(ctx)
	_, discord := models.DiscordIngressIdentityFromContext(ctx)
	if e.IsFollowup || !persistence.ServerMaintenance(ctx) || slack || discord || persistence.ChatAdmissionProject(ctx) != "" {
		return withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
			if err := createIdentifiedExecution(ctx, exec, e); err != nil {
				return err
			}
			// Direct page sends bypass the regular task follow-up path. Queued
			// messages already notify when the thread input is persisted.
			if identified && e.IsFollowup && strings.Contains(e.PromptSent, "](ov://user/") {
				var page bool
				if err := exec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM page_conversations WHERE task_id=? AND kind='plugin')`, e.TaskID).Scan(&page); err != nil {
					return err
				}
				if page {
					return notifyTaskMentions(ctx, r.broadcaster, exec, e.TaskID, "execution:"+e.ID, e.PromptSent)
				}
			}
			return nil
		})
	}
	return withBoundSQLiteConn(ctx, r.db, func(conn *sql.Conn) error {
		return createIdentifiedExecution(ctx, conn, e)
	})
}

// CreateInTx persists an execution using the caller's store transaction.
func (r *ExecutionRepo) CreateInTx(ctx context.Context, tx persistence.Tx, e *models.Execution) error {
	exec, err := executorFromTx(tx)
	if err != nil {
		return err
	}
	return createIdentifiedExecution(ctx, exec, e)
}

// Ordinary and channel-created executions retain their admitting user independently
// of later task submissions. Queue promotion and schedules save their own snapshots.
func createIdentifiedExecution(ctx context.Context, exec sqlExecutor, e *models.Execution) error {
	return admitIdentifiedExecution(ctx, exec, e, false)
}

func admitIdentifiedExecution(ctx context.Context, exec sqlExecutor, e *models.Execution, manualWeb bool) error {
	actor, identified := models.PrincipalFromContext(ctx)
	if !identified {
		if _, discord := models.DiscordIngressIdentityFromContext(ctx); discord {
			return persistence.ErrProjectDenied
		}
		if _, slack := models.SlackIngressIdentityFromContext(ctx); slack {
			return persistence.ErrProjectDenied
		}
		var channelBound bool
		if err := exec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM slack_task_provenance WHERE task_id=?) OR EXISTS(SELECT 1 FROM discord_task_provenance WHERE task_id=?)`, e.TaskID, e.TaskID).Scan(&channelBound); err != nil {
			return err
		}
		if channelBound {
			return persistence.ErrProjectDenied
		}
		return createExecutionWithExecutor(ctx, exec, e)
	}
	// Restored channel permissions belong to the task, not the new message.
	authorCtx := ctx
	if !manualWeb {
		if _, captured := models.SlackIngressIdentityFromContext(ctx); !captured {
			saved, _, err := slackTaskContext(ctx, exec, e.TaskID, actor.UserID)
			if err != nil {
				return err
			}
			ctx = saved
		}
		var discordErr error
		ctx, discordErr = discordExecutionAdmissionContext(ctx, exec, e.TaskID, actor.UserID)
		if discordErr != nil {
			return discordErr
		}
	}
	projectID, err := authorizeExecutionActor(ctx, exec, e.TaskID, actor.UserID)
	if err != nil {
		return err
	}
	if err := createExecutionWithExecutor(authorCtx, exec, e); err != nil {
		return err
	}
	if _, err := exec.ExecContext(ctx, `INSERT INTO execution_run_identities(execution_id,user_id,manual_web_followup) VALUES(?,?,?)`, e.ID, actor.UserID, manualWeb); err != nil {
		return err
	}
	if err := snapshotDiscordExecution(ctx, exec, e.ID); err != nil {
		return err
	}
	if err := snapshotSlackExecution(ctx, exec, e.ID); err != nil {
		return err
	}
	return projectAudit(ctx, exec, projectID, actor.UserID, "execution.run_as", e.ID, `{}`)
}

func authorizeExecutionActor(ctx context.Context, exec sqlExecutor, taskID, userID string) (string, error) {
	if err := authorizeSlackTaskMutation(ctx, exec, taskID); err != nil {
		return "", err
	}
	var projectID string
	if err := exec.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", persistence.ErrProjectDenied
		}
		return "", err
	}
	if err := requireTaskRunRole(ctx, exec, userID, projectID); err != nil {
		return "", err
	}
	return projectID, nil
}

func createExecutionWithExecutor(ctx context.Context, exec sqlExecutor, e *models.Execution) error {
	if projectID := persistence.ChatAdmissionProject(ctx); projectID != "" {
		active, err := currentActiveExecutionIDForInput(ctx, exec, &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: projectID})
		if err != nil {
			return err
		}
		if active != "" {
			return &persistence.ChatBusyError{ActiveID: active}
		}
		// Include a queue head held for editing and the gap before promotion.
		var pending bool
		if err := exec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM thread_inputs
			WHERE project_id = ? AND scope = 'chat' AND input_mode = 'queued' AND input_status = 'pending'
			AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")+`)`, projectID).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return &persistence.ChatBusyError{}
		}
	}
	if err := requireTaskEdit(ctx, exec, e.TaskID); err != nil {
		return err
	}
	if err := requireOwnedModel(ctx, exec, &e.AgentConfigID); err != nil {
		return err
	}
	if err := resolveExecutionAuthor(ctx, exec, e); err != nil {
		return err
	}
	isFollowup := 0
	if e.IsFollowup {
		isFollowup = 1
	}
	err := exec.QueryRowContext(ctx,
		`INSERT INTO executions (id, task_id, agent_config_id, status, prompt_sent, is_followup, starts_new_context, author_user_id, author_name)
			 VALUES (COALESCE(NULLIF(?, ''), lower(hex(randomblob(16)))), ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?)
			 RETURNING id, started_at, rowid`,
		e.ID, e.TaskID, e.AgentConfigID, e.Status, e.PromptSent, isFollowup, e.StartsNewContext, e.AuthorUserID, e.AuthorName).Scan(&e.ID, &e.StartedAt, &e.HistoryOrder)
	if err != nil {
		return fmt.Errorf("creating execution: %w", err)
	}
	if e.IsFollowup {
		return bumpSwarmParentStopRevision(ctx, exec, e.TaskID)
	}
	return nil
}

// CancelQueuedOrdinaryByTaskReturningIDs reports only executions changed by this write.
func (r *ExecutionRepo) CancelQueuedOrdinaryByTaskReturningIDs(ctx context.Context, taskID, message string) ([]string, error) {
	var ids []string
	err := withImmediateTx(ctx, r.db, func(conn sqlExecutor) error {
		if err := requireTaskEdit(ctx, conn, taskID); err != nil {
			return err
		}
		rows, err := conn.QueryContext(ctx, `UPDATE executions SET status = 'cancelled', error_message = ?, completed_at = datetime('now')
   WHERE task_id = ? AND status = 'queued' AND is_followup = 0 AND dispatch_id IS NULL RETURNING id`, message, taskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("cancelling queued ordinary task execution: %w", err)
	}
	return ids, nil
}

func (r *ExecutionRepo) MarkRunning(ctx context.Context, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var taskID, userID, goalID string
		var status models.ExecutionStatus
		var goal bool
		if err := tx.QueryRowContext(ctx, `SELECT e.task_id,COALESCE(r.user_id,''),COALESCE(r.goal_id,''),COALESCE(r.goal_continuation,0),e.status FROM executions e LEFT JOIN execution_run_identities r ON r.execution_id=e.id WHERE e.id=?`, id).Scan(&taskID, &userID, &goalID, &goal, &status); err != nil {
			return err
		}
		if actor, identified := models.PrincipalFromContext(ctx); identified {
			if userID != "" && actor.UserID != userID {
				return persistence.ErrProjectDenied
			}
			if userID == "" {
				userID = actor.UserID
			}
		}
		if userID != "" {
			if _, err := authorizeExecutionActor(ctx, tx, taskID, userID); err != nil {
				return err
			}
		} else if err := requireTaskEdit(ctx, tx, taskID); err != nil {
			return err
		}
		// Validate the queued continuation's goal identity, not its status.
		// Pausing only gates the end-of-task Goal Agent hook.
		if goal && status == models.ExecQueued {
			var valid bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_goals WHERE task_id=? AND goal_id=? AND goal_id<>'' AND run_as_user_id=?)`, taskID, goalID, userID).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return persistence.ErrProjectDenied
			}
		}
		if err := requireReviewerExecution(ctx, tx, id); err != nil {
			return err
		}
		if err := requireDiscordExecution(ctx, tx, id); err != nil {
			return err
		}
		if err := requireSlackExecution(ctx, tx, id); err != nil {
			return err
		}
		if err := requireAutomationExecution(ctx, tx, id); err != nil {
			return err
		}
		if status == models.ExecQueued {
			if err := checkSwarmFollowup(ctx, tx, taskID, true); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE executions SET status=?,started_at=datetime('now'),completed_at=NULL WHERE id=? AND status IN (?,?)`, models.ExecRunning, id, models.ExecQueued, models.ExecRunning)
		if err != nil {
			return fmt.Errorf("marking execution running: %w", err)
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			return fmt.Errorf("execution is not queued/running: %s", id)
		}
		// Inputs submitted while this follow-up waited for capacity had no
		// running turn to bind to. Make the transition and its queue visible together.
		if _, err := tx.ExecContext(ctx, bindPreExecutionQueuedTaskInputsSQL, id, taskID); err != nil {
			return fmt.Errorf("binding queued follow-up inputs: %w", err)
		}
		return nil
	})
}

// CreateDirectTaskFollowupOrQueue atomically either starts a direct follow-up or
// appends it to the task's durable FIFO queue when another run owns admission.
// The task status is the ordinary-worker claim before its execution row exists;
// Automation reservations provide the equivalent prepared-run ownership signal.
func (r *ExecutionRepo) CreateDirectTaskFollowupOrQueue(ctx context.Context, e *models.Execution, input *models.ThreadInput) (bool, error) {
	if e == nil || input == nil {
		return false, fmt.Errorf("execution and queued input are required")
	}
	unlockParent, err := lockSwarmParentFollowup(ctx, r.db, e.TaskID, e.IsFollowup)
	if err != nil {
		return false, err
	}
	defer unlockParent()
	unlock := persistence.LockTaskLifecycle(e.TaskID)
	defer unlock()
	if err := persistence.CheckTaskActivation(ctx, e.TaskID); err != nil {
		return false, err
	}
	threadRepo := NewThreadInputRepo(r.db)
	threadRepo.broadcaster = r.broadcaster
	started := false
	var reactivated bool
	var projectID string
	err = withImmediateTx(ctx, r.db, func(dbexec sqlExecutor) error {
		var status models.TaskStatus
		var category models.TaskCategory
		var hidden bool
		var err error
		reactivated, err = restoreActiveSelection(ctx, dbexec, e.TaskID)
		if err != nil {
			return err
		}
		if err := dbexec.QueryRowContext(ctx, `SELECT category, status, project_id, archived_at IS NOT NULL OR trashed_at IS NOT NULL FROM tasks WHERE id = ?`, e.TaskID).Scan(&category, &status, &projectID, &hidden); err != nil {
			return fmt.Errorf("loading task for follow-up admission: %w", err)
		}
		if expected, guarded := persistence.ActiveLaneExpectedState(ctx, e.TaskID); guarded && (category != expected.ExpectedCategory || status != expected.ExpectedStatus) {
			return fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, e.TaskID)
		}
		if actor, identified := models.PrincipalFromContext(ctx); identified {
			if _, err := authorizeExecutionActor(ctx, dbexec, e.TaskID, actor.UserID); err != nil {
				return err
			}
			if input.Source == models.TaskOriginSystemAgent && input.OriginAgent == models.AgentSystemKindGoal {
				var valid bool
				if err := dbexec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_goals WHERE task_id=? AND goal_id=? AND goal_id<>'' AND run_as_user_id=?)`, e.TaskID, input.GoalID, actor.UserID).Scan(&valid); err != nil {
					return err
				}
				if !valid {
					return persistence.ErrProjectDenied
				}
			}
		}
		if hidden && (!e.IsFollowup || !submittedFollowup(input)) {
			return fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, e.TaskID)
		}
		var protected int
		if err := dbexec.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM executions WHERE task_id = ? AND status = 'running'
			UNION ALL SELECT 1 FROM automation_task_run_reservations WHERE task_id = ?
			UNION ALL SELECT 1 FROM thread_inputs
			 WHERE scope = 'task_thread' AND task_id = ? AND input_status = 'pending'
            UNION ALL SELECT 1 FROM task_computer_sessions WHERE task_id = ? AND handoff_kind <> ''
		)`, e.TaskID, e.TaskID, e.TaskID, e.TaskID).Scan(&protected); err != nil {
			return fmt.Errorf("checking task follow-up admission: %w", err)
		}
		if status == models.StatusRunning || status == models.StatusQueued || protected != 0 {
			if reactivated {
				return persistence.ErrActiveLaneTaskChanged
			}
			input.Scope = models.ThreadInputScopeTask
			input.ProjectID = projectID
			input.TaskID = e.TaskID
			input.InputMode = models.ThreadInputModeQueued
			input.InputStatus = models.ThreadInputPending
			reactivated, err = threadRepo.queueFollowup(ctx, dbexec, input)
			return err
		}
		if err := checkSwarmFollowup(ctx, dbexec, e.TaskID, false); err != nil {
			return err
		}
		if hidden {
			reactivated, err = reactivateHiddenTask(ctx, dbexec, e.TaskID)
			if err != nil {
				return err
			}
		}
		if _, err := dbexec.ExecContext(ctx, `UPDATE tasks
			SET status = 'queued', category = 'active',
				display_order = `+activeBoardTailOrderExpression+`,
				updated_at = datetime('now') WHERE id = ?`, e.TaskID); err != nil {
			return fmt.Errorf("reactivating task for direct follow-up: %w", err)
		}
		e.Status = models.ExecQueued
		origin, err := followupChannelOrigin(ctx, dbexec, input, projectID, e.TaskID)
		if err != nil {
			return err
		}
		var web bool
		if e.IsFollowup && origin.ConnectionID == "" {
			candidate := *input
			candidate.TaskID, candidate.Scope = e.TaskID, models.ThreadInputScopeTask
			web, err = manualWebInput(ctx, dbexec, candidate)
			if err != nil {
				return err
			}
		}
		if origin.Assignment != 0 && origin.Sender != "" && input.RetrySourceExecutionID != "" && isChatProvider(origin.Provider) {
			if actor, ok := models.PrincipalFromContext(ctx); !ok || actor.UserID != origin.Principal {
				return persistence.ErrProjectDenied
			}
		}
		if err := admitIdentifiedExecution(ctx, dbexec, e, web); err != nil {
			return err
		}
		if origin.ConnectionID != "" {
			if err := rememberChannel(ctx, dbexec, "execution", e.ID, origin); err != nil {
				return err
			}
		} else if input.ConnectionID != "" && !strings.HasPrefix(input.ConnectionID, "legacy:") {
			return persistence.ErrProjectDenied
		}
		if _, identified := models.PrincipalFromContext(ctx); identified && input.Source == models.TaskOriginSystemAgent && input.OriginAgent == models.AgentSystemKindGoal {
			if _, err := dbexec.ExecContext(ctx, `UPDATE execution_run_identities SET goal_id=?,goal_continuation=1 WHERE execution_id=?`, input.GoalID, e.ID); err != nil {
				return err
			}
		}
		started = true
		if input.Source != models.TaskOriginSystemAgent {
			return notifyTaskMentions(ctx, r.broadcaster, dbexec, e.TaskID, "execution:"+e.ID, input.Content)
		}
		return nil
	})
	if err == nil && reactivated {
		NewTaskRepo(r.db, r.broadcaster).visibilityChanged(ctx, projectID, e.TaskID)
	}
	if err == nil && started {
		persistence.NotifyTaskAdmitted(ctx, e.TaskID)
	}
	return started, err
}

func (r *ExecutionRepo) SetAgentConfigIfEmpty(ctx context.Context, id, agentConfigID string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireExecutionEdit(ctx, tx, id); err != nil {
			return err
		}
		// Even server maintenance must use a model owned by the execution's organization.
		if agentConfigID != "" {
			var owned bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM executions e JOIN tasks t ON t.id=e.task_id
				LEFT JOIN project_organizations p ON p.project_id=t.project_id
				JOIN agent_configs a ON a.org_id=CASE WHEN t.project_id='__all_projects__' THEN t.chat_org_id ELSE p.org_id END
				WHERE e.id=? AND a.id=?)`, id, agentConfigID).Scan(&owned)
			if err != nil {
				return err
			}
			if !owned {
				return persistence.ErrProjectDenied
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE executions SET agent_config_id = NULLIF(?, '')
			WHERE id = ? AND (agent_config_id IS NULL OR agent_config_id = '')`, agentConfigID, id)
		if err != nil {
			return fmt.Errorf("updating execution agent config: %w", err)
		}
		return nil
	})
}

func executionAccessPredicate(ctx context.Context, edit bool) string {
	return `EXISTS (SELECT 1 FROM tasks t WHERE t.id=executions.task_id AND ` +
		scopedChatTaskPredicate(ctx, "t.project_id", "t.chat_owner_user_id", edit) + `)`
}

func (r *ExecutionRepo) ReplaceReasoningReplay(ctx context.Context, id, reasoningContent string, messages []models.ExecutionReplayMessage) error {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return fmt.Errorf("starting execution replay transaction: %w", err)
	}
	defer cleanup()

	result, err := tx.ExecContext(ctx,
		`UPDATE executions SET reasoning_content = ? WHERE id = ? AND `+executionAccessPredicate(ctx, true), reasoningContent, id)
	if err != nil {
		return fmt.Errorf("updating execution reasoning content: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return persistence.ErrProjectDenied
	}
	if err := replaceExecutionReplayMessages(ctx, tx, id, messages); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing execution replay messages: %w", err)
	}
	return nil
}

func (r *ExecutionRepo) ReasoningContentByIDs(ctx context.Context, ids []string) (map[string]string, error) {
	result := make(map[string]string)
	placeholders, args := uniqueExecutionIDArgs(ids)
	if len(args) == 0 {
		return result, nil
	}

	rows, err := r.db.QueryContext(ctx,
		`SELECT id, COALESCE(reasoning_content, '') FROM executions WHERE id IN (`+strings.Join(placeholders, ",")+`) AND `+executionAccessPredicate(ctx, false), args...)
	if err != nil {
		return nil, fmt.Errorf("loading execution reasoning content: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id, reasoningContent string
		if err := rows.Scan(&id, &reasoningContent); err != nil {
			return nil, fmt.Errorf("scanning execution reasoning content: %w", err)
		}
		if reasoningContent != "" {
			result[id] = reasoningContent
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating execution reasoning content: %w", err)
	}
	return result, nil
}

func uniqueExecutionIDArgs(ids []string) ([]string, []interface{}) {
	placeholders := make([]string, 0, len(ids))
	args := make([]interface{}, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	return placeholders, args
}

func requireExecutionEdit(ctx context.Context, tx sqlExecutor, id string) error {
	var taskID string
	if err := tx.QueryRowContext(ctx, `SELECT task_id FROM executions WHERE id=?`, id).Scan(&taskID); err != nil {
		return err
	}
	return requireTaskEdit(ctx, tx, taskID)
}

func (r *ExecutionRepo) Complete(ctx context.Context, id string, status models.ExecutionStatus, output, errMsg string, tokensUsed int, durationMs int64) error {
	// An empty result preserves the already-persisted structured display items.
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireExecutionEdit(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE executions SET status = ?, error_message = ?,
			 tokens_used = ?, duration_ms = ?, completed_at = datetime('now')
			 WHERE id = ?`,
			status, errMsg, tokensUsed, durationMs, id); err != nil {
			return err
		}
		return finalizeDisplayOutput(ctx, tx, id, output)
	})
	if err != nil {
		return fmt.Errorf("completing execution: %w", err)
	}
	if status == models.ExecCancelled {
		message := strings.TrimSpace(errMsg)
		if message == "" {
			message = "execution cancelled"
		}
		if _, err := NewOpenAIAsyncToolCallRepo(r.db).CancelByExecution(ctx, id, message, time.Now().UTC()); err != nil {
			return err
		}
	}
	if err := r.syncAutomationActivitiesForExecution(ctx, id, status, errMsg); err != nil {
		applog.Infof("[execution-repo] automation activity projection deferred execution=%s: %v", id, err)
		return nil
	}
	if err := r.finalizeAutomationExecution(ctx, id, status); err != nil {
		applog.Infof("[execution-repo] automation terminal projection deferred execution=%s: %v", id, err)
	}
	return nil
}

func (r *ExecutionRepo) finalizeAutomationExecution(ctx context.Context, executionID string, status models.ExecutionStatus) error {
	if r.automationRepo == nil {
		return nil
	}
	var projectID string
	if err := r.db.QueryRowContext(ctx, `SELECT t.project_id FROM executions e JOIN tasks t ON t.id = e.task_id WHERE e.id = ?`, executionID).Scan(&projectID); err != nil {
		return fmt.Errorf("loading automation execution project: %w", err)
	}
	if err := r.automationRepo.FinalizeExecutionProjection(ctx, projectID, executionID, status); err != nil {
		return fmt.Errorf("finalizing automation execution projection: %w", err)
	}
	return nil
}

func (r *ExecutionRepo) syncAutomationActivitiesForExecution(ctx context.Context, executionID string, status models.ExecutionStatus, message string) error {
	activityStatus := models.AutomationActivityCompleted
	if status == models.ExecFailed {
		activityStatus = models.AutomationActivityFailed
	} else if status == models.ExecCancelled {
		activityStatus = models.AutomationActivityCancelled
	} else if status == models.ExecRunning {
		activityStatus = models.AutomationActivityRunning
	}
	return withBoundSQLiteConn(ctx, r.db, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `UPDATE automation_activities SET status = ?,
			completed_at = CASE WHEN ? IN ('completed','failed','cancelled') THEN CURRENT_TIMESTAMP ELSE NULL END,
			error_message = ? WHERE activity_type IN ('task_execution','thread_input_execution')
			AND id IN (SELECT activity_id FROM automation_activity_resources
			WHERE resource_type = 'execution' AND resource_id = ?) RETURNING id`, activityStatus, activityStatus, strings.TrimSpace(message), executionID)
		if err != nil {
			return fmt.Errorf("updating automation execution activities: %w", err)
		}
		if err := syncAutomationLiveActivityStateRows(ctx, conn, rows); err != nil {
			return fmt.Errorf("syncing automation execution activity state: %w", err)
		}
		return nil
	})
}

// TaskExecutionHistoryCutoff snapshots execution admission before a cancellation
// begins. A follow-up inserted afterward has a greater history_order and must
// not be included in the cancellation's later execution sweep.
func (r *ExecutionRepo) TaskExecutionHistoryCutoff(ctx context.Context, taskID string) (int64, error) {
	var cutoff int64
	if err := r.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(history_order), 0)
		FROM executions WHERE task_id = ?`, taskID).Scan(&cutoff); err != nil {
		return 0, fmt.Errorf("loading task execution cancellation cutoff: %w", err)
	}
	return cutoff, nil
}

func (r *ExecutionRepo) CancelActiveByTaskThroughHistoryOrderReturningIDs(ctx context.Context, taskID string, cutoff int64) ([]string, error) {
	var ids []string
	err := withImmediateTx(ctx, r.db, func(conn sqlExecutor) error {
		if err := requireTaskEdit(ctx, conn, taskID); err != nil {
			return err
		}
		rows, err := conn.QueryContext(ctx,
			`UPDATE executions
				 SET status = ?, error_message = 'cancelled', completed_at = datetime('now')
				 WHERE task_id = ? AND history_order <= ? AND status IN (?, ?)
				 RETURNING id`,
			models.ExecCancelled, taskID, cutoff, models.ExecRunning, models.ExecQueued)
		if err != nil {
			return fmt.Errorf("cancelling active task executions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return fmt.Errorf("scanning cancelled active execution id: %w", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("scanning cancelled active execution ids: %w", err)
		}
		for _, id := range ids {
			if err := cancelOpenAIAsyncToolCallsForExecution(ctx, conn, id, "cancelled"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// SuccessCompletionReadiness closes steering atomically with the last input
// check. The execution remains running while its changes are committed and published.
func (r *ExecutionRepo) SuccessCompletionReadiness(ctx context.Context, id string) (persistence.CompleteSuccessOutcome, error) {
	var closed bool
	err := queryRowBoundSQLite(ctx, r.db, `UPDATE executions SET steering_closed = NOT EXISTS (
		SELECT 1 FROM thread_inputs
		WHERE run_execution_id = executions.id AND turn_id = executions.id
		  AND input_mode = 'steering' AND input_status = 'pending'
	) WHERE id = ? AND status = 'running' AND `+executionAccessPredicate(ctx, true)+` RETURNING steering_closed`, id).Scan(&closed)
	if errors.Is(err, sql.ErrNoRows) {
		return persistence.CompleteSuccessAlreadyTerminal, nil
	}
	if err != nil {
		return "", fmt.Errorf("closing execution steering: %w", err)
	}
	if !closed {
		return persistence.CompleteSuccessPendingSteering, nil
	}
	return persistence.CompleteSuccessCompleted, nil
}

func (r *ExecutionRepo) completeSuccessIfNoPendingSteering(ctx context.Context, id, output string, tokensUsed int, durationMs int64, finalizeTask func(sqlExecutor) error) (persistence.CompleteSuccessOutcome, error) {
	// Preserve streamed items when no complete provider output was supplied.
	var changed int64
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireExecutionEdit(ctx, tx, id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		result, err := tx.ExecContext(ctx,
			`UPDATE executions SET status = ?, error_message = '',
			 tokens_used = ?, duration_ms = ?, completed_at = datetime('now')
			 WHERE id = ?
			   AND status = 'running'
			   AND NOT EXISTS (
			       SELECT 1 FROM thread_inputs
			       WHERE run_execution_id = executions.id
			         AND turn_id = executions.id
			         AND input_mode = 'steering'
			         AND input_status = 'pending'
			   )`,
			models.ExecCompleted, tokensUsed, durationMs, id)
		if err != nil {
			return err
		}
		changed, err = result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		if finalizeTask != nil {
			if err := finalizeTask(tx); err != nil {
				return err
			}
		}
		return finalizeDisplayOutput(ctx, tx, id, output)
	})
	if err != nil {
		return "", fmt.Errorf("completing execution: %w", err)
	}
	if changed > 0 {
		if err := r.syncAutomationActivitiesForExecution(ctx, id, models.ExecCompleted, ""); err != nil {
			applog.Infof("[execution-repo] automation steering activity projection deferred execution=%s: %v", id, err)
		} else if err := r.finalizeAutomationExecution(ctx, id, models.ExecCompleted); err != nil {
			applog.Infof("[execution-repo] automation steering terminal projection deferred execution=%s: %v", id, err)
		}
		return persistence.CompleteSuccessCompleted, nil
	}

	var status models.ExecutionStatus
	if err := r.db.QueryRowContext(ctx, `SELECT status FROM executions WHERE id = ?`, id).Scan(&status); err != nil {
		if err == sql.ErrNoRows {
			return persistence.CompleteSuccessAlreadyTerminal, nil
		}
		return "", fmt.Errorf("checking execution completion state: %w", err)
	}
	if status != models.ExecRunning {
		return persistence.CompleteSuccessAlreadyTerminal, nil
	}
	return persistence.CompleteSuccessPendingSteering, nil
}

func (r *ExecutionRepo) RecoverPreRestartRunningTaskExecutions(ctx context.Context) (int64, error) {
	var recovered int64
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		// Installation answers can claim a direct continuation before its runner
		// starts. Treat both queued claims and running continuations as interrupted,
		// including Chat, without re-delivering the saved answer. Only executions
		// still active and explicitly linked to a question are selected.
		const interruptedInstallation = `e.status IN ('queued','running') AND e.dispatch_id IS NULL
            AND EXISTS (SELECT 1 FROM chat_input_requests q
                WHERE q.status='resolved' AND json_extract(q.questions_json,'$.kind')='skill_installation'
                  AND json_extract(q.questions_json,'$.installation.continuation_execution_id')=e.id)
            AND NOT EXISTS (SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id=e.task_id)`
		// Preserve undelivered steering before terminalizing these executions;
		// ordinary steering recovery below only selects running executions.
		if _, err := exec.ExecContext(ctx, `UPDATE thread_inputs
            SET input_mode='queued', turn_id=NULL, expected_turn_id=NULL, updated_at=datetime('now')
            WHERE input_status='pending' AND input_mode='steering'
              AND run_execution_id IN (SELECT e.id FROM executions e WHERE `+interruptedInstallation+`)`); err != nil {
			return fmt.Errorf("requeueing interrupted installation steering inputs: %w", err)
		}
		if _, err := exec.ExecContext(ctx, `UPDATE tasks
            SET status='failed', category=CASE WHEN category IN ('chat','page_chat') THEN category ELSE 'backlog' END,
                updated_at=datetime('now')
            WHERE status!='cancelled' AND id IN (SELECT e.task_id FROM executions e WHERE `+interruptedInstallation+`)`); err != nil {
			return fmt.Errorf("recovering interrupted installation tasks: %w", err)
		}
		interrupted, err := exec.ExecContext(ctx, `UPDATE executions AS e
            SET status=CASE WHEN (SELECT t.status FROM tasks t WHERE t.id=e.task_id)='cancelled' THEN 'cancelled' ELSE 'failed' END,
                error_message=CASE WHEN COALESCE(error_message,'')=''
                THEN 'Recovered interrupted execution after restart' ELSE error_message END,
                completed_at=datetime('now')
            WHERE `+interruptedInstallation)
		if err != nil {
			return fmt.Errorf("recovering interrupted installation executions: %w", err)
		}
		recovered, err = interrupted.RowsAffected()
		if err != nil {
			return err
		}

		// No direct or promoted task-thread runner survives a process restart.
		// Automation dispatches retain a durable dispatch identity/reservation and
		// are deliberately left to Automation reconciliation.
		if _, err := exec.ExecContext(ctx, `
			UPDATE thread_inputs
			SET input_mode = 'queued', turn_id = NULL, expected_turn_id = NULL, updated_at = datetime('now')
			WHERE input_status = 'pending'
			  AND input_mode = 'steering'
			  AND run_execution_id IN (
			      SELECT e.id
			      FROM executions e
			      JOIN tasks t ON t.id = e.task_id
			      WHERE e.status = 'running'
			        AND e.dispatch_id IS NULL
			        AND t.category NOT IN ('chat','page_chat')
			        AND t.status = 'queued'
			        AND NOT EXISTS (
			          SELECT 1 FROM automation_task_run_reservations reservation
			          WHERE reservation.task_id = t.id
			        )
			  )`); err != nil {
			return fmt.Errorf("requeueing pre-restart task steering inputs: %w", err)
		}
		if _, err := exec.ExecContext(ctx, `
			UPDATE tasks
			SET status = 'failed', category = 'backlog', updated_at = datetime('now')
			WHERE status = 'queued'
			  AND category NOT IN ('chat','page_chat')
			  AND NOT EXISTS (
			    SELECT 1 FROM automation_task_run_reservations reservation
			    WHERE reservation.task_id = tasks.id
			  )
			  AND EXISTS (
			    SELECT 1 FROM executions interrupted
			    WHERE interrupted.task_id = tasks.id
			      AND interrupted.status = 'running'
			      AND interrupted.dispatch_id IS NULL
			  )`); err != nil {
			return fmt.Errorf("terminalizing pre-restart task-thread tasks: %w", err)
		}
		result, err := exec.ExecContext(ctx, `
			UPDATE executions
			SET status = 'failed',
			    error_message = CASE
			      WHEN COALESCE(error_message, '') = '' THEN 'Recovered interrupted task-thread execution after restart'
			      ELSE error_message
			    END,
			    completed_at = datetime('now')
			WHERE status = 'running'
			  AND dispatch_id IS NULL
			  AND EXISTS (
			    SELECT 1 FROM tasks t
			    WHERE t.id = executions.task_id
			      AND t.category = 'backlog'
			      AND t.status = 'failed'
			      AND NOT EXISTS (
			        SELECT 1 FROM automation_task_run_reservations reservation
			        WHERE reservation.task_id = t.id
			      )
			  )`)
		if err != nil {
			return fmt.Errorf("recovering pre-restart task-thread executions: %w", err)
		}
		count, err := result.RowsAffected()
		recovered += count
		if err != nil {
			return fmt.Errorf("counting pre-restart task-thread executions: %w", err)
		}
		return nil
	})
	return recovered, err
}

func (r *ExecutionRepo) RecoverStaleRunningTaskExecutions(ctx context.Context) (int64, error) {
	// Automation dispatch executions are recovered by AutomationReconciler from
	// their durable outbox/reservation identity. Generic recovery must not
	// terminalize them before prepared resubmission can occur.
	staleTaskPredicate := `
			t.category != 'chat'
			AND (t.status NOT IN ('queued', 'running')
			     OR t.category NOT IN ('active', 'scheduled', 'page_chat')) AND ` + scopedChatTaskPredicate(ctx, "t.project_id", "t.chat_owner_user_id", true)
	if _, err := execBoundSQLite(ctx, r.db, `
		UPDATE thread_inputs
		SET input_mode = 'queued', turn_id = NULL, expected_turn_id = NULL, updated_at = datetime('now')
		WHERE input_status = 'pending'
		  AND input_mode = 'steering'
		  AND run_execution_id IN (
		      SELECT e.id
		      FROM executions e
		      JOIN tasks t ON t.id = e.task_id
		      WHERE e.status = 'running'
		        AND e.dispatch_id IS NULL
		        AND `+staleTaskPredicate+`
		  )`); err != nil {
		return 0, fmt.Errorf("requeueing stale running task steering inputs: %w", err)
	}
	res, err := execBoundSQLite(ctx, r.db, `
		UPDATE executions
		SET status = CASE
				WHEN (SELECT t.status FROM tasks t WHERE t.id = executions.task_id) = 'cancelled' THEN 'cancelled'
				ELSE 'failed'
			END,
			error_message = CASE
				WHEN COALESCE(error_message, '') = '' THEN 'Recovered stale running execution: owning task is terminal or inactive'
				ELSE error_message
			END,
			completed_at = datetime('now')
		WHERE status = 'running'
		  AND dispatch_id IS NULL
		  AND EXISTS (
		      SELECT 1
		      FROM tasks t
		      WHERE t.id = executions.task_id
		        AND `+staleTaskPredicate+`
		  )`)
	if err != nil {
		return 0, fmt.Errorf("recovering stale running task executions: %w", err)
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("recovering stale running task executions rows affected: %w", err)
	}
	return changed, nil
}

func (r *ExecutionRepo) FindActiveTaskExecution(ctx context.Context, taskID, excludeExecID string) (*models.Execution, error) {
	return r.findActiveTaskExecution(ctx, taskID, excludeExecID, false)
}

// FindActiveTaskThreadExecution returns the running execution that owns a task
// thread. Scheduled tasks remain on the task-thread surface while they run, so
// this lookup includes both active and scheduled task categories without
// changing the generic active-task lookup used by other surfaces.
func (r *ExecutionRepo) FindActiveTaskThreadExecution(ctx context.Context, taskID, excludeExecID string) (*models.Execution, error) {
	return r.findActiveTaskExecution(ctx, taskID, excludeExecID, true)
}

func (r *ExecutionRepo) findActiveTaskExecution(ctx context.Context, taskID, excludeExecID string, includeScheduled bool) (*models.Execution, error) {
	if _, err := r.RecoverStaleRunningTaskExecutions(ctx); err != nil {
		return nil, err
	}
	categoryPredicate := "t.category = 'active'"
	if includeScheduled {
		categoryPredicate = "t.category IN ('active', 'scheduled')"
	}
	e, err := scanExecutionRow(r.db.QueryRowContext(ctx,
		`SELECT `+executionSelectColumnsAliasLight+`
			 FROM executions e
			 JOIN tasks t ON t.id = e.task_id
			 WHERE e.task_id = ? AND e.id != ? AND e.status = 'running'
			   AND `+workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id")+`
			   AND `+categoryPredicate+` AND t.status IN ('queued', 'running')
			 ORDER BY e.started_at DESC, e.rowid DESC LIMIT 1`, taskID, excludeExecID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("finding active task execution: %w", err)
	}
	return &e, nil
}

func (r *ExecutionRepo) HasActiveTaskExecution(ctx context.Context, taskID, excludeExecID string) (bool, error) {
	return r.hasActiveTaskExecution(ctx, taskID, excludeExecID, false)
}

// HasActiveTaskThreadExecution reports whether a task-thread task has a live
// execution. It mirrors FindActiveTaskThreadExecution's scheduled-task scope.
func (r *ExecutionRepo) HasActiveTaskThreadExecution(ctx context.Context, taskID, excludeExecID string) (bool, error) {
	return r.hasActiveTaskExecution(ctx, taskID, excludeExecID, true)
}

func (r *ExecutionRepo) hasActiveTaskExecution(ctx context.Context, taskID, excludeExecID string, includeScheduled bool) (bool, error) {
	if _, err := r.RecoverStaleRunningTaskExecutions(ctx); err != nil {
		return false, err
	}
	categoryPredicate := "t.category = 'active'"
	if includeScheduled {
		categoryPredicate = "t.category IN ('active', 'scheduled')"
	}
	var count int
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*)
			 FROM executions e
			 JOIN tasks t ON t.id = e.task_id
			 WHERE e.task_id = ? AND e.id != ? AND e.status = 'running'
			   AND `+workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id")+`
			   AND `+categoryPredicate+` AND t.status IN ('queued', 'running')`, taskID, excludeExecID).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("checking active task execution: %w", err)
	}
	return count > 0, nil
}

func (r *ExecutionRepo) FindLatestActiveChatExecution(ctx context.Context, projectID string) (*models.Execution, error) {
	e, err := scanExecutionRow(r.db.QueryRowContext(ctx, scopeWorkspaceExecutions(ctx, latestActiveChatExecutionSQL()), projectID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("finding active chat execution: %w", err)
	}
	return &e, nil
}

// ListChatHistory returns the latest chat executions (CategoryChat tasks) for a project,
// ordered chronologically for prompt/UI consumption.
func (r *ExecutionRepo) ListChatHistory(ctx context.Context, projectID string, limit int) ([]models.Execution, error) {
	return r.listChatHistoryPage(ctx, projectID, "", limit)
}

// SaveInTurnCompactionCheckpoint commits the summary and an explicitly empty
// continuation together. UI output and reasoning are not changed.
func (r *ExecutionRepo) SaveInTurnCompactionCheckpoint(ctx context.Context, checkpoint models.ChatCompactionCheckpoint) error {
	if checkpoint.SourceExecutionID == "" || checkpoint.Strategy != "local_summary_inflight" {
		return fmt.Errorf("in-turn compaction requires its source execution and strategy")
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var matches bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
            SELECT 1 FROM executions e JOIN tasks t ON t.id=e.task_id
            WHERE e.id=? AND `+checkpointSourceTask(ctx, checkpoint)+`)`, checkpoint.SourceExecutionID).Scan(&matches); err != nil {
			return err
		}
		if !matches {
			return persistence.ErrProjectDenied
		}
		if err := upsertChatCompactionCheckpoint(ctx, tx, checkpoint); err != nil {
			return err
		}
		return replaceExecutionReplayMessages(ctx, tx, checkpoint.SourceExecutionID, []models.ExecutionReplayMessage{{TranscriptJSON: "[]"}})
	})
}

// ListChatHistoryBefore returns the latest chat executions older than beforeExecID,
// ordered chronologically for prepending into a visible transcript window.
func (r *ExecutionRepo) ListChatHistoryBefore(ctx context.Context, projectID, beforeExecID string, limit int) ([]models.Execution, error) {
	return r.listChatHistoryPage(ctx, projectID, beforeExecID, limit)
}

// ListChatModelHistoryBefore pages model history within the current chat's
// project (and email session, when present). Unlike the UI window it can stop
// exactly at a checkpoint, without reading covered payloads or metadata.
func (r *ExecutionRepo) ListChatModelHistoryBefore(ctx context.Context, projectID, currentExecID, afterExecID, beforeExecID string, limit int) ([]models.Execution, error) {
	if limit <= 0 {
		return []models.Execution{}, nil
	}
	query := `SELECT ` + executionSelectColumnsAliasLight + ` FROM executions e
 WHERE e.task_project_id = ? AND e.task_category = 'chat'
 AND (NOT EXISTS (SELECT 1 FROM email_task_context ec JOIN executions current ON current.task_id = ec.task_id WHERE current.id = ?)
 OR EXISTS (SELECT 1 FROM email_task_context ec JOIN email_task_context current_ec ON current_ec.email_session_key = ec.email_session_key JOIN executions current ON current.task_id = current_ec.task_id WHERE ec.task_id = e.task_id AND current.id = ?))`
	query += " AND " + workspaceExecutionPredicate(ctx)
	args := []any{projectID, currentExecID, currentExecID}
	// Paginated model replay can run after the original request context is gone.
	query += ` AND (NOT EXISTS (SELECT 1 FROM channel_origins WHERE kind='execution' AND resource_id=?) OR EXISTS (
 SELECT 1 FROM channel_origins current JOIN channel_origins prior USING(project_id,connection_id)
 WHERE current.kind='execution' AND current.resource_id=? AND prior.kind='execution' AND prior.resource_id=e.id))`
	args = append(args, currentExecID, currentExecID)
	if beforeExecID != "" {
		query += ` AND (e.started_at < (SELECT started_at FROM executions WHERE id = ?) OR (e.started_at = (SELECT started_at FROM executions WHERE id = ?) AND e.history_order < (SELECT history_order FROM executions WHERE id = ?)))`
		args = append(args, beforeExecID, beforeExecID, beforeExecID)
	}
	if afterExecID != "" {
		query += ` AND (e.started_at > (SELECT started_at FROM executions WHERE id = ?) OR (e.started_at = (SELECT started_at FROM executions WHERE id = ?) AND e.history_order >= (SELECT history_order FROM executions WHERE id = ?)))`
		args = append(args, afterExecID, afterExecID, afterExecID)
	}
	query += ` ORDER BY e.started_at DESC, e.history_order DESC LIMIT ?`
	args = append(args, limit)
	rows, err := r.db.QueryContext(ctx, modelHistoryQuery(ctx, query, true), args...)
	if err != nil {
		return nil, fmt.Errorf("listing chat model history: %w", err)
	}
	defer rows.Close()
	return scanExecutionsNewestFirstAsChronological(rows)
}

func (r *ExecutionRepo) ListEmailChatHistory(ctx context.Context, projectID, sessionKey string, limit int) ([]models.Execution, error) {
	if limit <= 0 {
		return []models.Execution{}, nil
	}
	rows, err := r.db.QueryContext(ctx, executionReadScope(ctx)+`SELECT `+modelHistoryQuery(ctx, executionSelectColumnsAliasLight, true)+`
		 FROM executions e
		 JOIN tasks t ON t.id = e.task_id
		 JOIN email_task_context etc ON etc.task_id = t.id
		 WHERE t.project_id = ? AND t.category = 'chat' AND etc.email_session_key = ?
		 ORDER BY e.started_at DESC, e.rowid DESC LIMIT ?`, projectID, sessionKey, limit)
	if err != nil {
		return nil, fmt.Errorf("listing email chat history: %w", err)
	}
	defer rows.Close()
	return scanExecutionsNewestFirstAsChronological(rows)
}

func (r *ExecutionRepo) listChatHistoryPage(ctx context.Context, projectID, beforeExecID string, limit int) ([]models.Execution, error) {
	if limit <= 0 {
		return []models.Execution{}, nil
	}
	query, args := chatHistoryPageSQL(projectID, beforeExecID, limit)
	if id := persistence.ChannelHistory(ctx); id != "" {
		i := strings.LastIndex(query, "ORDER BY")
		query = query[:i] + ` AND EXISTS (SELECT 1 FROM channel_origins o WHERE o.kind='execution' AND o.resource_id=e.id AND o.project_id=e.task_project_id AND o.connection_id=?) ` + query[i:]
		args = append(args[:len(args)-1], id, limit)
	}
	query = scopeWorkspaceExecutions(ctx, query)

	rows, err := r.db.QueryContext(ctx, modelHistoryQuery(ctx, query, true), args...)
	if err != nil {
		return nil, fmt.Errorf("listing chat history: %w", err)
	}
	defer rows.Close()

	return scanExecutionsNewestFirstAsChronological(rows)
}

func latestActiveChatExecutionSQL() string {
	return `SELECT ` + executionSelectColumnsAliasLight + `
		 FROM executions e
		 WHERE e.task_project_id = ? AND e.task_category = 'chat' AND e.status = 'running'
		 ORDER BY e.started_at DESC, e.history_order DESC LIMIT 1`
}

func chatHistoryPageSQL(projectID, beforeExecID string, limit int) (string, []interface{}) {
	query := `SELECT ` + executionSelectColumnsAliasLight + `
		 FROM executions e
		 WHERE e.task_project_id = ? AND e.task_category = 'chat'`
	args := []interface{}{projectID}
	if beforeExecID != "" {
		query += ` AND (e.started_at < (SELECT started_at FROM executions WHERE id = ?)
			OR (e.started_at = (SELECT started_at FROM executions WHERE id = ?) AND e.history_order < (SELECT history_order FROM executions WHERE id = ?)))`
		args = append(args, beforeExecID, beforeExecID, beforeExecID)
	}
	query += ` ORDER BY e.started_at DESC, e.history_order DESC LIMIT ?`
	args = append(args, limit)
	return query, args
}

// CountByTask returns the number of executions belonging to a task without
// selecting any execution payload columns.
func (r *ExecutionRepo) CountByTask(ctx context.Context, taskID string) (int, error) {
	var total int
	if err := r.db.QueryRowContext(ctx, executionReadScope(ctx)+taskExecutionCountSQL, taskID).Scan(&total); err != nil {
		return 0, fmt.Errorf("counting task executions: %w", err)
	}
	return total, nil
}

// ListByTaskChronologicalPage returns one chronological execution page. The
// query applies both bounds in SQL so callers do not materialize executions
// outside the requested window.
func (r *ExecutionRepo) ListByTaskChronologicalPage(ctx context.Context, taskID string, offset, limit int) ([]models.Execution, error) {
	if limit <= 0 {
		return []models.Execution{}, nil
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := r.db.QueryContext(ctx, executionReadScope(ctx)+taskExecutionChronologicalPageSQL, taskID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("listing executions chronological page: %w", err)
	}
	defer rows.Close()

	return scanTaskThreadExecutions(rows, limit)
}

func scanTaskThreadExecutions(rows *sql.Rows, capacity int) ([]models.Execution, error) {
	if capacity > 64 {
		capacity = 64
	}
	execs := make([]models.Execution, 0, capacity)
	for rows.Next() {
		e, err := scanTaskThreadExecutionRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning task-thread execution: %w", err)
		}
		execs = append(execs, e)
	}
	return execs, rows.Err()
}

// ListByTaskChronological returns all executions for a task ordered chronologically (oldest first).
func (r *ExecutionRepo) ListByTaskChronological(ctx context.Context, taskID string) ([]models.Execution, error) {
	rows, err := r.db.QueryContext(ctx, executionReadScope(ctx)+
		`SELECT `+modelHistoryQuery(ctx, executionSelectColumnsLight, false)+` FROM executions WHERE task_id = ? ORDER BY started_at ASC, rowid ASC`, taskID)
	if err != nil {
		return nil, fmt.Errorf("listing executions chronological: %w", err)
	}
	defer rows.Close()

	return scanExecutionsChronological(rows)
}

func (r *ExecutionRepo) GetLatestFailedFollowupByTask(ctx context.Context, taskID string) (*models.Execution, error) {
	e, err := scanExecutionRow(r.db.QueryRowContext(ctx, executionReadScope(ctx)+
		`SELECT `+executionSelectColumns+`
		 FROM executions
		 WHERE task_id = ?
		 ORDER BY started_at DESC, rowid DESC
		 LIMIT 1`, taskID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting latest task execution: %w", err)
	}
	// Timeouts are finalized as cancelled, as are user interruptions. A manual
	// restart must resume that follow-up instead of replaying the original task.
	if (e.Status != models.ExecFailed && e.Status != models.ExecCancelled) || !e.IsFollowup {
		return nil, nil
	}
	return &e, nil
}

// ListByTaskChronologicalLimit returns the latest executions for a task, ordered chronologically.
func (r *ExecutionRepo) ListByTaskChronologicalLimit(ctx context.Context, taskID string, limit int) ([]models.Execution, error) {
	return r.listTaskExecutionPage(ctx, taskID, "", limit)
}

// ListByTaskChronologicalBefore returns the latest executions older than beforeExecID for a task,
// ordered chronologically for prepending into a visible transcript window.
func (r *ExecutionRepo) ListByTaskChronologicalBefore(ctx context.Context, taskID, beforeExecID string, limit int) ([]models.Execution, error) {
	return r.listTaskExecutionPage(ctx, taskID, beforeExecID, limit)
}

// ListByTaskChronologicalBetween returns a page at or after the checkpoint
// execution and before the exclusive upper bound. Covered metadata is excluded
// in SQL, rather than fetched and discarded by the caller.
func (r *ExecutionRepo) ListByTaskChronologicalBetween(ctx context.Context, taskID, fromExecID, beforeExecID string, limit int) ([]models.Execution, error) {
	if limit <= 0 || fromExecID == "" || beforeExecID == "" {
		return []models.Execution{}, nil
	}
	query, args := taskExecutionPageSQL(taskID, beforeExecID, limit)
	boundary := ` AND (started_at, rowid) >= (SELECT started_at, rowid FROM executions WHERE id = ? AND task_id = ?)`
	order := strings.LastIndex(query, " ORDER BY")
	query = query[:order] + boundary + query[order:]
	args = append(args[:len(args)-1], fromExecID, taskID, limit)
	rows, err := r.db.QueryContext(ctx, executionReadScope(ctx)+modelHistoryQuery(ctx, query, false), args...)
	if err != nil {
		return nil, fmt.Errorf("listing checkpoint execution range: %w", err)
	}
	defer rows.Close()
	return scanExecutionsNewestFirstAsChronological(rows)
}

func (r *ExecutionRepo) listTaskExecutionPage(ctx context.Context, taskID, beforeExecID string, limit int) ([]models.Execution, error) {
	if limit <= 0 {
		return []models.Execution{}, nil
	}
	query, args := taskExecutionPageSQL(taskID, beforeExecID, limit)

	rows, err := r.db.QueryContext(ctx, executionReadScope(ctx)+modelHistoryQuery(ctx, query, false), args...)
	if err != nil {
		return nil, fmt.Errorf("listing executions chronological page: %w", err)
	}
	defer rows.Close()

	return scanExecutionsNewestFirstAsChronological(rows)
}

func taskExecutionPageSQL(taskID, beforeExecID string, limit int) (string, []interface{}) {
	query := `SELECT ` + executionSelectColumnsLight + ` FROM executions WHERE task_id = ?`
	args := []interface{}{taskID}
	if beforeExecID != "" {
		query += ` AND (started_at < (SELECT started_at FROM executions WHERE id = ?)
			OR (started_at = (SELECT started_at FROM executions WHERE id = ?) AND rowid < (SELECT rowid FROM executions WHERE id = ?)))`
		args = append(args, beforeExecID, beforeExecID, beforeExecID)
	}
	query += ` ORDER BY started_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)
	return query, args
}

func scanExecutionsNewestFirst(rows *sql.Rows) ([]models.Execution, error) {
	var execs []models.Execution
	for rows.Next() {
		e, err := scanExecutionRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning execution: %w", err)
		}
		execs = append(execs, e)
	}
	return execs, rows.Err()
}

func scanExecutionsChronological(rows *sql.Rows) ([]models.Execution, error) {
	return scanExecutionsNewestFirst(rows)
}

func scanExecutionsNewestFirstAsChronological(rows *sql.Rows) ([]models.Execution, error) {
	execs, err := scanExecutionsChronological(rows)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(execs)-1; i < j; i, j = i+1, j-1 {
		execs[i], execs[j] = execs[j], execs[i]
	}
	return execs, nil
}

// UpdateDiffOutput retains one non-empty fallback per task. Empty live snapshots
// still reach the broadcaster, but must not erase the saved review fallback.
func (r *ExecutionRepo) UpdateDiffOutput(ctx context.Context, id string, diffOutput string) error {
	if diffOutput == "" {
		return nil
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireExecutionEdit(ctx, tx, id); err != nil {
			// A late snapshot can arrive after the task was deleted.
			if err == sql.ErrNoRows {
				return nil
			}
			return err
		}
		return saveLatestDiffOutput(ctx, tx, id, diffOutput)
	})
}

// InvalidateDiffOutput discards the single saved copy after a confirmed empty
// final diff. The marker prevents in-flight snapshots from reviving that copy.
// A later execution may save new changes normally.
func (r *ExecutionRepo) InvalidateDiffOutput(ctx context.Context, id string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireExecutionEdit(ctx, tx, id); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE executions SET diff_output_invalidated = 1
			WHERE id = ? AND NOT EXISTS (
				SELECT 1 FROM executions newer WHERE newer.task_id = executions.task_id
				AND (newer.started_at, newer.rowid) > (executions.started_at, executions.rowid)
			)`, id)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE executions SET diff_output = ''
			WHERE task_id = (SELECT task_id FROM executions WHERE id = ?)`, id)
		return err
	})
}

// The caller holds an immediate transaction so accepting a snapshot and clearing
// older snapshots are atomic. Ordering matches GetLatestNonEmptyDiffOutput,
// including executions that start in the same timestamp tick.
func saveLatestDiffOutput(ctx context.Context, tx sqlExecutor, id, diffOutput string) error {
	if diffOutput == "" {
		return nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE executions SET diff_output = ?
		WHERE id = ? AND diff_output_invalidated = 0 AND NOT EXISTS (
			SELECT 1 FROM executions newer
			WHERE newer.task_id = executions.task_id AND (newer.diff_output != '' OR newer.diff_output_invalidated = 1)
			AND (newer.started_at, newer.rowid) > (executions.started_at, executions.rowid)
		)`, diffOutput, id)
	if err != nil {
		return fmt.Errorf("saving latest execution diff: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE executions SET diff_output = ''
		WHERE task_id = (SELECT task_id FROM executions WHERE id = ?)
		AND diff_output != '' AND (started_at, rowid) < (
			SELECT started_at, rowid FROM executions WHERE id = ?
		)`, id, id)
	if err != nil {
		return fmt.Errorf("clearing older execution diffs: %w", err)
	}
	return nil
}

func (r *ExecutionRepo) UpsertSwarmParentResult(ctx context.Context, parentTaskID, mergerExecutionID, output, diffOutput string, durationMs int64) error {
	prompt := "Swarm merger final result from execution " + mergerExecutionID
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireTaskEdit(ctx, tx, parentTaskID); err != nil {
			return err
		}
		var id string
		err := tx.QueryRowContext(ctx, `SELECT id FROM executions WHERE task_id=? AND prompt_sent=? AND status=? ORDER BY rowid DESC LIMIT 1`, parentTaskID, prompt, models.ExecCompleted).Scan(&id)
		if err == sql.ErrNoRows {
			err = tx.QueryRowContext(ctx, `INSERT INTO executions(id,task_id,status,prompt_sent,duration_ms,completed_at) VALUES(lower(hex(randomblob(16))),?,?,?,?,datetime('now')) RETURNING id`, parentTaskID, models.ExecCompleted, prompt, durationMs).Scan(&id)
			if err != nil {
				return err
			}
			// Snapshot the parent's run identity once. The merger may run as a different user.
			_, err = tx.ExecContext(ctx, `INSERT INTO execution_run_identities(execution_id,user_id)
				SELECT ?,user_id FROM task_run_identities WHERE task_id=?`, id, parentTaskID)
		} else if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE executions SET duration_ms=?,completed_at=datetime('now') WHERE id=?`, durationMs, id)
		}
		if err != nil {
			return err
		}
		if err := saveLatestDiffOutput(ctx, tx, id, diffOutput); err != nil {
			return err
		}
		return replaceDisplayOutput(ctx, tx, id, output)
	})
}

// GetLatestNonEmptyDiffOutput returns the diff_output from the most recent execution for
// the given task that has a non-empty diff_output. Returns "" with no error when none exist.
// This avoids loading all execution rows just to find the preserved diff.
func (r *ExecutionRepo) GetLatestNonEmptyDiffOutput(ctx context.Context, taskID string) (string, error) {
	var diffOutput string
	err := r.db.QueryRowContext(ctx, executionReadScope(ctx)+
		`SELECT diff_output FROM executions WHERE task_id = ? AND diff_output != '' ORDER BY started_at DESC, rowid DESC LIMIT 1`,
		taskID).Scan(&diffOutput)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("getting latest non-empty diff output: %w", err)
	}
	return diffOutput, nil
}

// Analytics queries

// GetSuccessFailureRates returns success/failure rates grouped by time period
// groupBy: "day", "week", or "month"
// dateFrom/dateTo: optional date range filters (RFC3339 format)
func (r *ExecutionRepo) GetSuccessFailureRates(ctx context.Context, projectID string, groupBy string, dateFrom, dateTo string, dimensions ...string) ([]persistence.SuccessFailureRate, error) {
	var dateFormat string
	switch groupBy {
	case "day":
		dateFormat = "%Y-%m-%d"
	case "week":
		dateFormat = "%Y-W%W"
	case "month":
		dateFormat = "%Y-%m"
	default:
		dateFormat = "%Y-%m-%d"
	}

	query := `
		SELECT
			strftime(?, e.started_at, 'localtime') as period,
			COUNT(*) as total_count,
			SUM(CASE WHEN e.status = 'completed' THEN 1 ELSE 0 END) as success_count,
			SUM(CASE WHEN e.status = 'failed' THEN 1 ELSE 0 END) as failure_count,
			SUM(CASE WHEN e.status = 'cancelled' THEN 1 ELSE 0 END) as cancelled_count
		FROM executions e
		JOIN tasks t ON t.id = e.task_id
		WHERE ` + analyticsProjectPredicate(ctx, "t.project_id", projectID) + ` AND e.status IN ('completed', 'failed', 'cancelled')
	`
	args := []interface{}{dateFormat, projectID}

	if dateFrom != "" {
		query += ` AND e.started_at >= ?`
		args = append(args, dateFrom)
	}
	if dateTo != "" {
		query += ` AND e.started_at < ?`
		args = append(args, dateTo)
	}
	query, args = appendAnalyticsDimensions(query, args, "t", dimensions)

	query += ` GROUP BY period ORDER BY period ASC`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("getting success/failure rates: %w", err)
	}
	defer rows.Close()

	rates := []persistence.SuccessFailureRate{}
	for rows.Next() {
		var rate persistence.SuccessFailureRate
		if err := rows.Scan(&rate.Period, &rate.TotalCount, &rate.SuccessCount, &rate.FailureCount, &rate.CancelledCount); err != nil {
			return nil, fmt.Errorf("scanning success/failure rate: %w", err)
		}
		if rate.TotalCount > 0 {
			rate.SuccessRate = float64(rate.SuccessCount) / float64(rate.TotalCount) * 100
		}
		rates = append(rates, rate)
	}
	return rates, rows.Err()
}

// GetAvgExecutionTimeByTask returns average execution times per task.
// Optional bounds use the Analytics half-open [dateFrom,dateTo) convention.
func (r *ExecutionRepo) GetAvgExecutionTimeByTask(ctx context.Context, projectID string, limit int, bounds ...string) ([]persistence.AvgExecutionTime, error) {
	query := `SELECT
			t.id,
			t.title,
			AVG(e.duration_ms) as avg_ms,
			COUNT(*) as count,
			MIN(e.duration_ms) as min_ms,
			MAX(e.duration_ms) as max_ms
		FROM executions e
		JOIN tasks t ON t.id = e.task_id
		WHERE ` + analyticsProjectPredicate(ctx, "t.project_id", projectID) + ` AND e.status = 'completed' AND e.duration_ms > 0`
	args := []any{projectID}
	query, args = appendAnalyticsStringBounds(query, args, "e.started_at", bounds)
	if len(bounds) > 2 {
		query, args = appendAnalyticsDimensions(query, args, "t", bounds[2:])
	}
	query += ` GROUP BY t.id, t.title ORDER BY avg_ms DESC LIMIT ?`
	args = append(args, limit)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("getting avg execution time by task: %w", err)
	}
	defer rows.Close()

	times := []persistence.AvgExecutionTime{}
	for rows.Next() {
		var t persistence.AvgExecutionTime
		if err := rows.Scan(&t.ID, &t.Name, &t.AvgMs, &t.Count, &t.MinMs, &t.MaxMs); err != nil {
			return nil, fmt.Errorf("scanning avg execution time: %w", err)
		}
		times = append(times, t)
	}
	return times, rows.Err()
}

// GetAvgExecutionTimeByAgent returns average execution times per model configuration.
// Optional bounds use the Analytics half-open [dateFrom,dateTo) convention.
func (r *ExecutionRepo) GetAvgExecutionTimeByAgent(ctx context.Context, projectID string, bounds ...string) ([]persistence.AvgExecutionTime, error) {
	query := `SELECT
			ac.id,
			ac.name,
			AVG(e.duration_ms) as avg_ms,
			COUNT(*) as count,
			MIN(e.duration_ms) as min_ms,
			MAX(e.duration_ms) as max_ms
		FROM executions e
		JOIN tasks t ON t.id = e.task_id
		JOIN agent_configs ac ON ac.id = e.agent_config_id
		WHERE ` + analyticsProjectPredicate(ctx, "t.project_id", projectID) + ` AND e.status = 'completed' AND e.duration_ms > 0`
	args := []any{projectID}
	query, args = appendAnalyticsStringBounds(query, args, "e.started_at", bounds)
	if len(bounds) > 2 {
		query, args = appendAnalyticsDimensions(query, args, "t", bounds[2:])
	}
	query += ` GROUP BY ac.id, ac.name ORDER BY count DESC`
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("getting avg execution time by agent: %w", err)
	}
	defer rows.Close()

	times := []persistence.AvgExecutionTime{}
	for rows.Next() {
		var t persistence.AvgExecutionTime
		if err := rows.Scan(&t.ID, &t.Name, &t.AvgMs, &t.Count, &t.MinMs, &t.MaxMs); err != nil {
			return nil, fmt.Errorf("scanning avg execution time: %w", err)
		}
		times = append(times, t)
	}
	return times, rows.Err()
}

func appendAnalyticsDimensions(query string, args []any, taskAlias string, dimensions []string) (string, []any) {
	if len(dimensions) > 0 {
		agentID := strings.TrimSpace(dimensions[0])
		if agentID == "__unassigned__" {
			query += " AND " + taskAlias + ".agent_definition_id IS NULL"
		} else if agentID != "" {
			query += " AND " + taskAlias + ".agent_definition_id = ?"
			args = append(args, agentID)
		}
	}
	if len(dimensions) > 1 && strings.TrimSpace(dimensions[1]) != "" {
		query += ` AND EXISTS (SELECT 1 FROM automation_dispatch_outbox ado JOIN automation_invocations ai ON ai.id=ado.invocation_id WHERE ado.task_id=` + taskAlias + `.id AND ai.project_id=` + taskAlias + `.project_id AND ai.automation_id=?)`
		args = append(args, strings.TrimSpace(dimensions[1]))
	}
	return query, args
}

func appendAnalyticsStringBounds(query string, args []any, column string, bounds []string) (string, []any) {
	if len(bounds) > 0 && strings.TrimSpace(bounds[0]) != "" {
		query += " AND " + column + " >= ?"
		args = append(args, bounds[0])
	}
	if len(bounds) > 1 && strings.TrimSpace(bounds[1]) != "" {
		query += " AND " + column + " < ?"
		args = append(args, bounds[1])
	}
	return query, args
}

// GetExecutionTrendsByHour returns execution counts by hour of day
func (r *ExecutionRepo) GetExecutionTrendsByHour(ctx context.Context, projectID string, dateFrom, dateTo string, dimensions ...string) ([]persistence.ExecutionTrend, error) {
	query := `
		SELECT
			CAST(strftime('%H', e.started_at, 'localtime') as INTEGER) as hour,
			COUNT(*) as count
		FROM executions e
		JOIN tasks t ON t.id = e.task_id
		WHERE ` + analyticsProjectPredicate(ctx, "t.project_id", projectID) + `
	`
	args := []interface{}{projectID}

	if dateFrom != "" {
		query += ` AND e.started_at >= ?`
		args = append(args, dateFrom)
	}
	if dateTo != "" {
		query += ` AND e.started_at < ?`
		args = append(args, dateTo)
	}
	query, args = appendAnalyticsDimensions(query, args, "t", dimensions)

	query += ` GROUP BY hour ORDER BY hour ASC`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("getting execution trends by hour: %w", err)
	}
	defer rows.Close()

	trends := []persistence.ExecutionTrend{}
	for rows.Next() {
		var trend persistence.ExecutionTrend
		if err := rows.Scan(&trend.Hour, &trend.Count); err != nil {
			return nil, fmt.Errorf("scanning execution trend: %w", err)
		}
		trends = append(trends, trend)
	}
	return trends, rows.Err()
}

// GetAgentUsageByProject returns model-configuration usage breakdown by project.
// Optional bounds use the Analytics half-open [dateFrom,dateTo) convention.
func (r *ExecutionRepo) GetAgentUsageByProject(ctx context.Context, projectID string, bounds ...string) ([]persistence.AgentUsage, error) {
	query := `
		SELECT
			ac.id as agent_id,
			ac.name as agent_name,
			p.id as project_id,
			p.name as project_name,
			COUNT(*) as execution_count,
			SUM(CASE WHEN e.status = 'completed' THEN 1 ELSE 0 END) as success_count,
			SUM(CASE WHEN e.status = 'failed' THEN 1 ELSE 0 END) as failure_count
		FROM executions e
		JOIN tasks t ON t.id = e.task_id
		JOIN projects p ON p.id = t.project_id
		JOIN agent_configs ac ON ac.id = e.agent_config_id
		WHERE 1=1
	`
	args := []interface{}{}

	if projectID != "" {
		query += ` AND ` + analyticsProjectPredicate(ctx, "t.project_id", projectID) + ``
		args = append(args, projectID)
	}
	query, args = appendAnalyticsStringBounds(query, args, "e.started_at", bounds)
	if len(bounds) > 2 {
		query, args = appendAnalyticsDimensions(query, args, "t", bounds[2:])
	}

	query += ` GROUP BY ac.id, ac.name, p.id, p.name ORDER BY execution_count DESC`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("getting agent usage by project: %w", err)
	}
	defer rows.Close()

	usage := []persistence.AgentUsage{}
	for rows.Next() {
		var u persistence.AgentUsage
		if err := rows.Scan(&u.AgentID, &u.AgentName, &u.ProjectID, &u.ProjectName, &u.ExecutionCount, &u.SuccessCount, &u.FailureCount); err != nil {
			return nil, fmt.Errorf("scanning agent usage: %w", err)
		}
		usage = append(usage, u)
	}
	return usage, rows.Err()
}

// GetMostFrequentTasks returns the most frequently executed tasks. Positive
// limits bound the result; limit=0 explicitly requests the complete history.
// Results are ordered by execution count descending, then task ID ascending for
// deterministic tie handling. Optional bounds use the Analytics half-open
// [dateFrom,dateTo) convention.
func (r *ExecutionRepo) GetMostFrequentTasks(ctx context.Context, projectID string, limit int, bounds ...string) ([]persistence.TaskFrequency, error) {
	query := `SELECT
			t.id,
			t.title,
			COUNT(*) as execution_count,
			MAX(e.started_at) as last_executed_at
		FROM executions e
		JOIN tasks t ON t.id = e.task_id
		WHERE ` + analyticsProjectPredicate(ctx, "t.project_id", projectID) + ``
	args := []any{projectID}
	query, args = appendAnalyticsStringBounds(query, args, "e.started_at", bounds)
	if len(bounds) > 2 {
		query, args = appendAnalyticsDimensions(query, args, "t", bounds[2:])
	}
	query += ` GROUP BY t.id, t.title ORDER BY execution_count DESC, t.id ASC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("getting most frequent tasks: %w", err)
	}
	defer rows.Close()

	frequencies := []persistence.TaskFrequency{}
	for rows.Next() {
		var freq persistence.TaskFrequency
		if err := rows.Scan(&freq.TaskID, &freq.TaskTitle, &freq.ExecutionCount, &freq.LastExecutedAt); err != nil {
			return nil, fmt.Errorf("scanning task frequency: %w", err)
		}
		frequencies = append(frequencies, freq)
	}
	return frequencies, rows.Err()
}

type failedTaskPatternProjection struct {
	TaskID       string
	TaskTitle    string
	FailureCount int
	LastError    string
	LastFailedAt string
}

const failedTaskPatternsQuery = `
	WITH failed_executions AS (
		SELECT
			t.id AS task_id,
			t.title AS task_title,
			e.error_message AS latest_error,
			e.started_at AS latest_started_at,
			COUNT(*) OVER (PARTITION BY t.id) AS failure_count,
			ROW_NUMBER() OVER (PARTITION BY t.id ORDER BY e.started_at DESC, e.rowid DESC) AS rn
		FROM executions e
		JOIN tasks t ON t.id = e.task_id
		WHERE t.project_id = ? AND e.status = 'failed'
	)
	SELECT
		task_id,
		task_title,
		failure_count,
		COALESCE(latest_error, '') AS last_error,
		strftime('%Y-%m-%dT%H:%M:%SZ', latest_started_at) AS last_failed_at
	FROM failed_executions
	WHERE rn = 1 AND failure_count >= ?
	ORDER BY failure_count DESC, latest_started_at DESC, task_id ASC
	LIMIT ?`

func queryFailedTaskPatterns(ctx context.Context, db *sql.DB, projectID string, minFailures, limit int) ([]failedTaskPatternProjection, error) {
	if minFailures < 1 {
		minFailures = 1
	}

	query := failedTaskPatternsQuery
	if models.IsAggregateProject(projectID) {
		query = strings.Replace(query, "t.project_id = ?", analyticsProjectPredicate(ctx, "t.project_id", projectID)+" AND t.category NOT IN ('chat','page_chat')", 1)
	}
	rows, err := db.QueryContext(ctx, query, projectID, minFailures, limit)
	if err != nil {
		return nil, fmt.Errorf("getting failed task patterns: %w", err)
	}
	defer rows.Close()

	patterns := []failedTaskPatternProjection{}
	for rows.Next() {
		var pattern failedTaskPatternProjection
		if err := rows.Scan(&pattern.TaskID, &pattern.TaskTitle, &pattern.FailureCount, &pattern.LastError, &pattern.LastFailedAt); err != nil {
			return nil, fmt.Errorf("scanning failed task pattern: %w", err)
		}
		patterns = append(patterns, pattern)
	}
	return patterns, rows.Err()
}

// GetFailedTaskPatterns returns task-level failure patterns for Analytics.
func (r *ExecutionRepo) GetFailedTaskPatterns(ctx context.Context, projectID string, limit int) ([]persistence.FailedTaskPattern, error) {
	rows, err := queryFailedTaskPatterns(ctx, r.db, projectID, 1, limit)
	if err != nil {
		return nil, err
	}

	patterns := make([]persistence.FailedTaskPattern, 0, len(rows))
	for _, row := range rows {
		patterns = append(patterns, persistence.FailedTaskPattern{
			TaskID:       row.TaskID,
			TaskTitle:    row.TaskTitle,
			FailureCount: row.FailureCount,
			LastError:    row.LastError,
			LastFailedAt: row.LastFailedAt,
		})
	}
	return patterns, nil
}

// GetFailedTaskPatternsInRange is the period-aware Analytics variant. The
// unbounded shared query remains available to Insights with its existing semantics.
func (r *ExecutionRepo) GetFailedTaskPatternsInRange(ctx context.Context, projectID string, limit int, bounds ...string) ([]persistence.FailedTaskPattern, error) {
	query := `WITH failed_executions AS (
		SELECT t.id task_id,t.title task_title,e.error_message latest_error,e.started_at latest_started_at,
			COUNT(*) OVER(PARTITION BY t.id) failure_count,
			ROW_NUMBER() OVER(PARTITION BY t.id ORDER BY e.started_at DESC,e.rowid DESC) rn
		FROM executions e JOIN tasks t ON t.id=e.task_id
		WHERE ` + analyticsProjectPredicate(ctx, "t.project_id", projectID) + ` AND e.status='failed'`
	args := []any{projectID}
	query, args = appendAnalyticsStringBounds(query, args, "e.started_at", bounds)
	if len(bounds) > 2 {
		query, args = appendAnalyticsDimensions(query, args, "t", bounds[2:])
	}
	query += `) SELECT task_id,task_title,failure_count,COALESCE(latest_error,''),strftime('%Y-%m-%dT%H:%M:%SZ',latest_started_at)
		FROM failed_executions WHERE rn=1 ORDER BY failure_count DESC,latest_started_at DESC,task_id LIMIT ?`
	args = append(args, limit)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("getting period failed task patterns: %w", err)
	}
	defer rows.Close()
	patterns := []persistence.FailedTaskPattern{}
	for rows.Next() {
		var pattern persistence.FailedTaskPattern
		if err := rows.Scan(&pattern.TaskID, &pattern.TaskTitle, &pattern.FailureCount, &pattern.LastError, &pattern.LastFailedAt); err != nil {
			return nil, err
		}
		patterns = append(patterns, pattern)
	}
	return patterns, rows.Err()
}

// ListLiveExecutions is an instance-scoped discovery projection. Output is sent
// only by the authorized, offset-based execution WebSocket subscription.
func (r *ExecutionRepo) ListLiveExecutions(ctx context.Context) ([]models.LiveExecution, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT e.id, e.task_id, t.project_id, t.category, e.started_at, CASE WHEN t.category = 'chat' THEN e.history_order ELSE e.rowid END
 FROM executions e JOIN tasks t ON t.id = e.task_id
 WHERE e.status IN ('queued', 'running') AND `+workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id")+` ORDER BY e.started_at, CASE WHEN t.category = 'chat' THEN e.history_order ELSE e.rowid END`)
	if err != nil {
		return nil, fmt.Errorf("listing live executions: %w", err)
	}
	defer rows.Close()
	result := make([]models.LiveExecution, 0)
	for rows.Next() {
		var item models.LiveExecution
		if err := rows.Scan(&item.ID, &item.TaskID, &item.ProjectID, &item.Category, &item.StartedAt, &item.HistoryOrder); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

// GetDisplayExecution loads a complete public response for UI fragments without
// loading reasoning_content or diff_output. History paging remains per execution.
func (r *ExecutionRepo) GetDisplayExecution(ctx context.Context, id string) (*models.Execution, error) {
	execution, err := scanExecutionRow(r.db.QueryRowContext(ctx, `SELECT `+executionSelectColumnsLight+` FROM executions WHERE id=? AND EXISTS (SELECT 1 FROM tasks ct WHERE ct.id=executions.task_id AND `+workspaceChatPredicate(ctx, "ct.project_id", "ct.chat_owner_user_id")+`)`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &execution, nil
}

// ListTaskResponsesHistory omits display output only for completed executions
// with a nonempty native Responses checkpoint. The OpenAI adapter replaces
// their prompt/output with that checkpoint. Failed and legacy turns keep output.
func (r *ExecutionRepo) ListTaskResponsesHistory(ctx context.Context, taskID string, limit int) ([]models.Execution, error) {
	return r.listTaskNativeHistory(ctx, taskID, limit, "envelope", "responses_input")
}

// ListTaskAnthropicHistory omits display text for completed native Anthropic
// turns. The adapter uses their messages; failed, empty and foreign replay
// retain display output for recovery and provider conversion.
func (r *ExecutionRepo) ListTaskAnthropicHistory(ctx context.Context, taskID string, limit int) ([]models.Execution, error) {
	return r.listTaskNativeHistory(ctx, taskID, limit, "envelope", "messages")
}

// ListTaskGeminiHistory omits display text for completed native Gemini turns.
func (r *ExecutionRepo) ListTaskGeminiHistory(ctx context.Context, taskID string, limit int) ([]models.Execution, error) {
	return r.listTaskNativeHistory(ctx, taskID, limit, "envelope", "contents")
}

// ListTaskCompletionsHistory omits display text only for completed turns with
// nonempty native Chat Completions replay. Preserve failed and fallback history.
func (r *ExecutionRepo) ListTaskCompletionsHistory(ctx context.Context, taskID string, limit int) ([]models.Execution, error) {
	return r.listTaskNativeHistory(ctx, taskID, limit, "array", "")
}

func (r *ExecutionRepo) listTaskNativeHistory(ctx context.Context, taskID string, limit int, format, itemsKey string) ([]models.Execution, error) {
	provider := models.ProviderOpenAICompatible
	if itemsKey == "responses_input" {
		provider = models.ProviderOpenAI
	}
	if itemsKey == "messages" {
		provider = models.ProviderAnthropic
	}
	if itemsKey == "contents" {
		provider = models.ProviderGemini
	}
	return r.listTaskExecutionPage(persistence.WithModelHistory(ctx, provider), taskID, "", limit)
}

func modelHistoryQuery(ctx context.Context, query string, alias bool) string {
	if persistence.ExecutionMetadataOnly(ctx) {
		columns := executionSelectColumnsLight
		full := executionSelectColumns
		prefix := ""
		output := executionOutputSelect
		if alias {
			columns, full, prefix, output = executionSelectColumnsAliasLight, executionSelectColumnsAlias, "e.", executionOutputSelectAlias
		}
		projection := strings.Replace(full, output, "''", 1)
		selected := persistence.ExecutionPayloadFromContext(ctx)
		for field, flag := range map[string]persistence.ExecutionPayload{
			"prompt_sent": persistence.ExecutionPrompt, "reasoning_content": persistence.ExecutionReasoning,
			"error_message": persistence.ExecutionError, "cli_session_id": persistence.ExecutionSession, "diff_output": 0,
		} {
			if selected&flag == 0 {
				projection = strings.Replace(projection, prefix+field, "''", 1)
			}
		}
		// Replace the known SELECT projection, never arbitrary WHERE/ORDER BY text.
		if strings.Contains(query, full) {
			return strings.Replace(query, full, projection, 1)
		}
		return strings.Replace(query, columns, projection, 1)
	}

	format, itemsKey, ok := persistence.ModelHistoryFormat(ctx)
	if !ok {
		return query
	}
	owner, output := "executions", executionOutputSelect
	if alias {
		owner, output = "e", executionOutputSelectAlias
	}
	// Format and key are fixed constants from ModelHistoryFormat, never input SQL.
	keyPredicate := "COALESCE(json_extract(c.payload,'$.items_key'),'')='" + itemsKey + "'"
	if itemsKey == "responses_input" {
		keyPredicate = "json_extract(c.payload,'$.items_key') IN ('responses_input','responses_delta')"
	}
	projection := `CASE WHEN ` + owner + `.status='completed' AND EXISTS (
 SELECT 1 FROM conversation_items c WHERE c.execution_id=` + owner + `.id
 AND c.generation=0 AND c.is_current=1 AND c.operation='put' AND c.lane='metadata'
 AND c.item_id LIKE 'replay:%:header'
 AND json_extract(c.payload,'$.format')='` + format + `'
 AND ` + keyPredicate + `
 AND json_extract(c.payload,'$.item_count')>0
 ) THEN '' ELSE ` + output + ` END`
	return strings.Replace(query, output, projection, 1)
}
