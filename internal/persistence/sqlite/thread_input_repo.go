package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type ThreadInputRepo struct {
	steeringReplies        steeringReplies
	broadcaster            *events.Broadcaster
	db                     *sql.DB
	slackTaskContextRepo   *SlackTaskContextRepo
	emailTaskContextRepo   *EmailTaskContextRepo
	discordTaskContextRepo *DiscordTaskContextRepo
	xTaskContextRepo       *XTaskContextRepo
	steeringWakeupsMu      sync.Mutex
	steeringWakeups        map[string]map[chan struct{}]struct{}
}

const (
	ProviderSteeringAcceptedPending   = "accepted_pending"
	ProviderSteeringAcceptedAmbiguous = "accepted_ambiguous"
	ProviderSteeringAcceptedConfirmed = "accepted_confirmed"
)

func NewThreadInputRepo(db *sql.DB) *ThreadInputRepo {
	return &ThreadInputRepo{
		db:                     db,
		slackTaskContextRepo:   NewSlackTaskContextRepo(db),
		emailTaskContextRepo:   NewEmailTaskContextRepo(db),
		discordTaskContextRepo: NewDiscordTaskContextRepo(db),
		xTaskContextRepo:       NewXTaskContextRepo(db),
	}
}

func defaultThreadTaskJSON(raw string) string {
	if raw == "" {
		return "{}"
	}
	return raw
}

const threadInputSelectColumns = threadInputIdentityColumns + `COALESCE(run_execution_id, '')` + threadInputDetailColumns
const threadInputIdentityColumns = `id, scope, project_id, COALESCE(task_id, ''), `
const threadInputDetailColumns = `, COALESCE(agent_config_id, ''), input_mode, input_status, COALESCE(turn_id, ''), COALESCE(expected_turn_id, ''), content, COALESCE(attachment_session_id, ''), queue_position, COALESCE(chat_mode, ''), reasoning_effort, service_tier, schedule_timezone, COALESCE(source, ''), COALESCE(origin_agent, ''), COALESCE(retry_source_execution_id, ''), COALESCE(telegram_chat_id, 0), COALESCE(slack_team_id, ''), COALESCE(slack_channel_id, ''), COALESCE(slack_thread_ts, ''), COALESCE(slack_user_id, ''), COALESCE(email_from, ''), COALESCE(email_message_id, ''), COALESCE(email_references, ''), COALESCE(email_subject, ''), COALESCE(email_session_key, ''), COALESCE(discord_channel_id, ''), COALESCE(discord_thread_id, ''), COALESCE(discord_message_id, ''), COALESCE(discord_user_id, ''), channel_connection_id, COALESCE(x_account_id, ''), COALESCE(x_conversation_id, ''), COALESCE(x_reply_to_tweet_id, ''), COALESCE(x_user_id, ''), COALESCE(x_username, ''), created_at, updated_at, applied_at, author_user_id, author_name, goal_id, telegram_user_id`

func scanThreadInput(scanner interface {
	Scan(dest ...interface{}) error
}) (models.ThreadInput, error) {
	var input models.ThreadInput
	err := scanner.Scan(
		&input.ID,
		&input.Scope,
		&input.ProjectID,
		&input.TaskID,
		&input.RunExecutionID,
		&input.AgentConfigID,
		&input.InputMode,
		&input.InputStatus,
		&input.TurnID,
		&input.ExpectedTurnID,
		&input.Content,
		&input.AttachmentSessionID,
		&input.QueuePosition,
		&input.ChatMode,
		&input.ReasoningEffort, &input.ServiceTier, &input.ScheduleTimezone,
		&input.Source,
		&input.OriginAgent,
		&input.RetrySourceExecutionID,
		&input.TelegramChatID,
		&input.SlackTeamID,
		&input.SlackChannelID,
		&input.SlackThreadTS,
		&input.SlackUserID,
		&input.EmailFrom,
		&input.EmailMessageID,
		&input.EmailReferences,
		&input.EmailSubject,
		&input.EmailSessionKey,
		&input.DiscordChannelID,
		&input.DiscordThreadID,
		&input.DiscordMessageID,
		&input.DiscordUserID,
		&input.ConnectionID, &input.XAccountID,
		&input.XConversationID,
		&input.XReplyToTweetID,
		&input.XUserID,
		&input.XUsername,
		&input.CreatedAt,
		&input.UpdatedAt,
		&input.AppliedAt,
		&input.AuthorUserID, &input.AuthorName, &input.GoalID, &input.TelegramUserID,
	)
	return input, err
}

func (r *ThreadInputRepo) CreateQueued(ctx context.Context, input *models.ThreadInput) error {
	if input.TaskID != "" {
		unlock := persistence.LockTaskLifecycle(input.TaskID)
		defer unlock()
	}
	if input.InputMode == "" {
		input.InputMode = models.ThreadInputModeQueued
	}
	if input.InputStatus == "" {
		input.InputStatus = models.ThreadInputPending
	}
	return r.queueAndBind(ctx, input, nil)
}

// Retries and system continuations are not new user messages.
func submittedFollowup(input *models.ThreadInput) bool {
	return input.RetrySourceExecutionID == "" && input.Source != models.TaskOriginSystemAgent && input.OriginAgent == ""
}

func (r *ThreadInputRepo) queueFollowup(ctx context.Context, tx sqlExecutor, input *models.ThreadInput) (bool, error) {
	if err := r.createQueuedWithExecutor(ctx, tx, input); err != nil {
		return false, err
	}
	if input.Scope != models.ThreadInputScopeTask || input.InputStatus != models.ThreadInputPending || !submittedFollowup(input) {
		return false, nil
	}
	changed, err := reactivateHiddenTask(ctx, tx, input.TaskID)
	if err != nil || !changed {
		return false, err
	}
	// An accepted queued message brings the task back immediately, even
	// when another turn still owns the execution status.
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET category='active', display_order=`+activeBoardTailOrderExpression+`, updated_at=datetime('now') WHERE id=?`, input.TaskID)
	return true, err
}

func (r *ThreadInputRepo) queueAndBind(ctx context.Context, input *models.ThreadInput, bind func(sqlExecutor) error) error {
	var changed bool
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var err error
		changed, err = r.queueFollowup(ctx, tx, input)
		if err != nil || bind == nil {
			return err
		}
		return bind(tx)
	})
	if err == nil && changed {
		NewTaskRepo(r.db, r.broadcaster).visibilityChanged(ctx, input.ProjectID, input.TaskID)
	}
	return err
}

// CreateQueuedWithAutomationContext persists a normal queued input and its
// server-derived causal bindings in one transaction. The existing thread_inputs
// queue remains authoritative for admission, cancellation, and promotion.
func (r *ThreadInputRepo) CreateQueuedWithAutomationContext(ctx context.Context, input *models.ThreadInput, automationContext models.AutomationContext, bindingKey string) error {
	if input.TaskID != "" {
		unlock := persistence.LockTaskLifecycle(input.TaskID)
		defer unlock()
	}
	if automationContext.ProjectID == "" || automationContext.ProjectID != input.ProjectID || len(automationContext.Bindings) == 0 {
		return errors.New("queued automation context does not match input project")
	}
	if bindingKey == "" {
		return errors.New("automation binding key is required")
	}
	return r.queueAndBind(ctx, input, func(exec sqlExecutor) error {
		return bindAutomationThreadInputWithExecutor(ctx, exec, input.ID, automationContext, bindingKey)
	})
}

func bindAutomationThreadInputWithExecutor(ctx context.Context, exec sqlExecutor, inputID string, automationContext models.AutomationContext, bindingKey string) error {
	var inputProjectID, authorID string
	if err := exec.QueryRowContext(ctx, `SELECT project_id,COALESCE(author_user_id,'') FROM thread_inputs WHERE id = ?`, inputID).Scan(&inputProjectID, &authorID); err != nil {
		return fmt.Errorf("loading automation thread input: %w", err)
	}
	if inputProjectID != automationContext.ProjectID {
		return errors.New("automation thread input project mismatch")
	}
	if err := requireAutomationContinuationAuthor(ctx, exec, inputProjectID, authorID); err != nil {
		return err
	}
	for i, binding := range automationContext.Bindings {
		if err := requireAutomationContinuationBinding(ctx, exec, inputProjectID, binding.AutomationID, binding.VersionID, binding.InvocationID); err != nil {
			return err
		}
		key := fmt.Sprintf("%s:%d", bindingKey, i)
		if _, err := exec.ExecContext(ctx, `INSERT INTO automation_thread_input_bindings
			(thread_input_id, project_id, automation_id, version_id, node_id, invocation_id, work_item_id, binding_key)
			VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?)
			ON CONFLICT(thread_input_id, binding_key) DO NOTHING`, inputID, automationContext.ProjectID,
			binding.AutomationID, binding.VersionID, binding.NodeID, binding.InvocationID, binding.WorkItemID, key); err != nil {
			return fmt.Errorf("binding automation thread input: %w", err)
		}
	}
	return nil
}

// CreateQueuedInTx persists a queued thread input using the caller's store
// transaction.
func (r *ThreadInputRepo) CreateQueuedInTx(ctx context.Context, tx persistence.Tx, input *models.ThreadInput) error {
	exec, err := executorFromTx(tx)
	if err != nil {
		return err
	}
	return r.createQueuedWithExecutor(ctx, exec, input)
}

func authorizeQueuedDestination(ctx context.Context, db sqlExecutor, input *models.ThreadInput) error {
	var allowed bool
	var err error
	switch {
	case input.TaskID != "" || input.Scope == models.ThreadInputScopeTask:
		err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t WHERE t.id=? AND t.project_id=? AND `+
			scopedChatTaskPredicate(ctx, "t.project_id", "t.chat_owner_user_id", true)+`)`, input.TaskID, input.ProjectID).Scan(&allowed)
	case input.Scope == models.ThreadInputScopeChat:
		// A chat message can be queued before a task exists. All Projects uses
		// the sender's workspace membership instead of a real project grant.
		if input.ProjectID == models.AllProjectsID {
			return authorizeTaskWrite(ctx, db, &models.Task{ProjectID: input.ProjectID}, false)
		}
		err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects p WHERE p.id=? AND `+accessibleProjectPredicate(ctx, "p.id", true)+`)`, input.ProjectID).Scan(&allowed)
	}
	if err != nil {
		return err
	}
	if !allowed {
		return persistence.ErrProjectDenied
	}
	return nil
}

func (r *ThreadInputRepo) createQueuedWithExecutor(ctx context.Context, exec sqlExecutor, input *models.ThreadInput) error {
	// A user cannot smuggle a steering row through a queue write.
	if input.InputMode == models.ThreadInputModeSteering {
		if actor, err := steeringActor(ctx); err != nil || actor != "" {
			return persistence.ErrProjectDenied
		}
	}
	if err := authorizeQueuedDestination(ctx, exec, input); err != nil {
		return err
	}
	if input.ApprovedAlertID != "" {
		// Approving one finding starts another execution. The other findings
		// still belong to the source task and can queue behind that execution.
		result, err := exec.ExecContext(ctx, `UPDATE alerts
			SET decision_state='approved', decided_at=CURRENT_TIMESTAMP, processing_state='completed', updated_at=CURRENT_TIMESTAMP
			WHERE id=? AND project_id=? AND source_task_id=? AND (? || body)=? AND idempotency_key LIKE 'task-followup:%'
			AND decision_state='pending' AND publication_json IS NULL AND processing_state='unclaimed'
			AND `+alertAudience(ctx)+` AND EXISTS (
				SELECT 1 FROM tasks t JOIN executions e ON e.task_id=t.id
				WHERE t.id=alerts.source_task_id AND t.project_id=alerts.project_id AND e.id=alerts.execution_id
				AND t.category NOT IN ('chat','scheduled') AND t.status IN ('queued','running','completed','failed')
				AND COALESCE(t.merge_status,'') <> 'merged'
			)`, input.ApprovedAlertID, input.ProjectID, input.TaskID, models.FollowupVerification, input.Content)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errors.New("follow-up unavailable or already queued")
		}
	}
	if input.InputMode == "" {
		input.InputMode = models.ThreadInputModeQueued
	}
	if input.InputStatus == "" {
		input.InputStatus = models.ThreadInputPending
	}
	if input.BindActiveTurn {
		// Admission may have observed a different turn before this write transaction.
		activeID, err := currentActiveExecutionIDForInput(ctx, exec, input)
		if err != nil {
			return err
		}
		if activeID != "" {
			input.RunExecutionID = activeID
		} else if input.Scope == models.ThreadInputScopeTask && input.RunExecutionID != "" {
			// Keep a finished turn for idle send fallback, unless a new worker
			// is waiting. MarkRunning binds unguarded messages at admission.
			var waiting bool
			if err := exec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM executions WHERE task_id = ? AND status = 'queued')`, input.TaskID).Scan(&waiting); err != nil {
				return fmt.Errorf("checking queued execution: %w", err)
			}
			if waiting {
				input.RunExecutionID = ""
			}
		}
	}
	return r.createWithExecutor(ctx, exec, input)
}

func (r *ThreadInputRepo) CreateSteeringForActiveExecution(ctx context.Context, input *models.ThreadInput, activeExecutionID string) error {
	if input.ExpectedTurnID == "" {
		return persistence.ErrExpectedTurnEmpty
	}
	if input.ExpectedTurnID != activeExecutionID {
		return persistence.ErrActiveTurnChanged
	}
	// Both insert paths replace input with the stored row. Keep its causal
	// context until the input and bindings can commit together.
	automation := input.SteeringAutomation
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		bindAutomation := func() error {
			if automation == nil {
				return nil
			}
			return bindAutomationThreadInputWithExecutor(ctx, tx, input.ID, *automation, "causal")
		}
		actorID, err := steeringActor(ctx)
		if err != nil {
			return err
		}
		if actorID != "" {
			if err := authorizeSteeringSender(ctx, tx, activeExecutionID, actorID, input.ProjectID, r.steeringReplies); err != nil {
				return err
			}
		}
		var allowed bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM executions e WHERE e.id=? AND "+workspaceExecutionPredicate(ctx)+")", activeExecutionID).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return persistence.ErrProjectDenied
		}
		input.RunExecutionID = activeExecutionID
		// Keep the active execution binding for queue promotion, but never
		// deliver a late message to a turn already finalizing its Git changes.
		if input.Scope == models.ThreadInputScopeTask {
			var closed bool
			err := tx.QueryRowContext(ctx, `SELECT steering_closed FROM executions WHERE id=? AND task_id=? AND status='running'`, activeExecutionID, input.TaskID).Scan(&closed)
			if errors.Is(err, sql.ErrNoRows) {
				return persistence.ErrNoActiveTurn
			}
			if err != nil {
				return err
			}
			if closed {
				input.InputMode, input.InputStatus = models.ThreadInputModeQueued, models.ThreadInputPending
				input.TurnID, input.ExpectedTurnID = "", ""
				if err := r.createQueuedWithExecutor(ctx, tx, input); err != nil {
					return err
				}
				return bindAutomation()
			}
		}
		origin, err := followupChannelOrigin(ctx, tx, input, input.ProjectID, input.TaskID)
		if err != nil {
			return err
		}
		input.TurnID = activeExecutionID
		input.InputMode = models.ThreadInputModeSteering
		input.InputStatus = models.ThreadInputPending
		if input.QueuePosition == 0 {
			var next sql.NullInt64
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(queue_position), 0) + 1 FROM thread_inputs WHERE scope = ? AND project_id = ? AND COALESCE(task_id, '') = ?`, input.Scope, input.ProjectID, input.TaskID).Scan(&next); err != nil {
				return fmt.Errorf("allocating input queue position: %w", err)
			}
			if next.Valid {
				input.QueuePosition = next.Int64
			}
		}
		row := tx.QueryRowContext(ctx, `
				INSERT INTO thread_inputs (
					id, scope, project_id, task_id, run_execution_id, agent_config_id, input_mode, input_status,
					turn_id, expected_turn_id, content, attachment_session_id, queue_position, chat_mode, reasoning_effort, service_tier, schedule_timezone,
					source, origin_agent, retry_source_execution_id, telegram_chat_id, slack_team_id, slack_channel_id, slack_thread_ts, slack_user_id,
					email_from, email_message_id, email_references, email_subject, email_session_key,
					discord_channel_id, discord_thread_id, discord_message_id, discord_user_id,
					channel_connection_id, x_account_id, x_conversation_id, x_reply_to_tweet_id, x_user_id, x_username, goal_id, steering_actor_id
				)
				SELECT lower(hex(randomblob(16))), ?, ?, NULLIF(?, ''), ?, NULLIF(?, ''), ?, ?, ?, ?, ?, NULLIF(?, ''), ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
				WHERE EXISTS (					SELECT 1 FROM executions e JOIN tasks t ON t.id = e.task_id
					WHERE e.id = ? AND e.status = 'running'
					  AND (
					    (? = ? AND e.task_id = ?)
					    OR (? = ? AND t.project_id = ? AND t.category = 'chat')
					  )
				)
				RETURNING `+threadInputSelectColumns,
			input.Scope,
			input.ProjectID,
			input.TaskID,
			activeExecutionID,
			input.AgentConfigID,
			input.InputMode,
			input.InputStatus,
			activeExecutionID,
			activeExecutionID,
			input.Content,
			input.AttachmentSessionID,
			input.QueuePosition,
			input.ChatMode,
			input.ReasoningEffort, input.ServiceTier, input.ScheduleTimezone,
			input.Source,
			input.OriginAgent,
			input.RetrySourceExecutionID,
			input.TelegramChatID,
			input.SlackTeamID,
			input.SlackChannelID,
			input.SlackThreadTS,
			input.SlackUserID,
			input.EmailFrom,
			input.EmailMessageID,
			input.EmailReferences,
			input.EmailSubject,
			input.EmailSessionKey,
			input.DiscordChannelID,
			input.DiscordThreadID,
			input.DiscordMessageID,
			input.DiscordUserID,
			input.ConnectionID, input.XAccountID,
			input.XConversationID,
			input.XReplyToTweetID,
			input.XUserID,
			input.XUsername,
			input.GoalID, actorID,
			activeExecutionID, input.Scope,
			models.ThreadInputScopeTask,
			input.TaskID,
			input.Scope,
			models.ThreadInputScopeChat,
			input.ProjectID,
		)
		created, err := scanThreadInput(row)
		if err == sql.ErrNoRows {
			return persistence.ErrNoActiveTurn
		}
		if err != nil {
			return fmt.Errorf("creating steering input: %w", err)
		}
		*input = created
		if err := r.saveInputAuthor(ctx, tx, input); err != nil {
			return err
		}
		if origin.ConnectionID != "" {
			if err := rememberChannel(ctx, tx, "input", input.ID, origin); err != nil {
				return err
			}
		}
		if err := snapshotTelegramInput(ctx, tx, input); err != nil {
			return err
		}
		if err := snapshotDiscordInput(ctx, tx, input); err != nil {
			return err
		}
		if err := snapshotSlackInput(ctx, tx, input); err != nil {
			return err
		}
		// Reject stale bot grants before acknowledging steering to the caller.
		if origin.Assignment != 0 && channel.IsBot(origin.Provider) {
			if err := requireInputProvenance(ctx, tx, input.ID); err != nil {
				return err
			}
		}
		return bindAutomation()
	})
	if err == nil && input.InputMode == models.ThreadInputModeSteering {
		r.notifySteeringWakeups(activeExecutionID)
	}
	return err
}

// SubscribeSteeringWakeups returns a coalescing notification channel for new
// steering inputs targeting an active execution. The database remains the
// source of truth; notifications only avoid polling it continuously.
func (r *ThreadInputRepo) SubscribeSteeringWakeups(activeExecutionID string) (<-chan struct{}, func()) {
	activeExecutionID = strings.TrimSpace(activeExecutionID)
	if r == nil || activeExecutionID == "" {
		return nil, func() {}
	}
	wakeup := make(chan struct{}, 1)
	r.steeringWakeupsMu.Lock()
	if r.steeringWakeups == nil {
		r.steeringWakeups = make(map[string]map[chan struct{}]struct{})
	}
	listeners := r.steeringWakeups[activeExecutionID]
	if listeners == nil {
		listeners = make(map[chan struct{}]struct{})
		r.steeringWakeups[activeExecutionID] = listeners
	}
	listeners[wakeup] = struct{}{}
	r.steeringWakeupsMu.Unlock()

	// A concurrent notification can fill the slot before the query returns.
	// The caller cannot drain it until we return the channel.
	var pending int
	err := r.db.QueryRowContext(context.Background(), `
		SELECT EXISTS(
			SELECT 1
			FROM thread_inputs ti
			WHERE ti.input_mode = ?
			  AND ti.input_status = ?
			  AND ti.turn_id = ?
			  AND ti.expected_turn_id = ?
			  AND NOT EXISTS (
				SELECT 1 FROM thread_input_provider_steering ps
				WHERE ps.thread_input_id = ti.id
			  )
		)`,
		models.ThreadInputModeSteering,
		models.ThreadInputPending,
		activeExecutionID,
		activeExecutionID,
	).Scan(&pending)
	if err == nil && pending != 0 {
		signalSteeringWakeup(wakeup)
	}

	return wakeup, func() {
		r.steeringWakeupsMu.Lock()
		listeners := r.steeringWakeups[activeExecutionID]
		delete(listeners, wakeup)
		if len(listeners) == 0 {
			delete(r.steeringWakeups, activeExecutionID)
		}
		r.steeringWakeupsMu.Unlock()
	}
}

func (r *ThreadInputRepo) notifySteeringWakeups(activeExecutionID string) {
	if r == nil {
		return
	}
	r.steeringWakeupsMu.Lock()
	defer r.steeringWakeupsMu.Unlock()
	for wakeup := range r.steeringWakeups[strings.TrimSpace(activeExecutionID)] {
		signalSteeringWakeup(wakeup)
	}
}

func signalSteeringWakeup(wakeup chan<- struct{}) {
	select {
	case wakeup <- struct{}{}:
	default:
	}
}

func (r *ThreadInputRepo) createWithExecutor(ctx context.Context, exec sqlExecutor, input *models.ThreadInput) error {
	origin, err := followupChannelOrigin(ctx, exec, input, input.ProjectID, input.TaskID)
	if err != nil {
		return err
	}
	if input.RunExecutionID != "" {
		var allowed bool
		if err := exec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM executions e JOIN tasks t ON t.id=e.task_id
   WHERE e.id=? AND t.project_id=? AND (?='' OR t.id=?) AND `+scopedChatTaskPredicate(ctx, "t.project_id", "t.chat_owner_user_id", true)+`)`, input.RunExecutionID, input.ProjectID, input.TaskID, input.TaskID).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return persistence.ErrProjectDenied
		}
	}

	if input.Scope == models.ThreadInputScopeTask {
		if err := checkReviewerMerger(ctx, exec, input.TaskID); err != nil {
			return err
		}
	}
	if input.QueuePosition == 0 {
		var next sql.NullInt64
		if err := exec.QueryRowContext(ctx, `SELECT COALESCE(MAX(queue_position), 0) + 1 FROM thread_inputs WHERE scope = ? AND project_id = ? AND COALESCE(task_id, '') = ?`, input.Scope, input.ProjectID, input.TaskID).Scan(&next); err != nil {
			return fmt.Errorf("allocating input queue position: %w", err)
		}
		if next.Valid {
			input.QueuePosition = next.Int64
		}
	}
	row := exec.QueryRowContext(ctx, `
		INSERT INTO thread_inputs (
			id, scope, project_id, task_id, run_execution_id, agent_config_id, input_mode, input_status,
			turn_id, expected_turn_id, content, attachment_session_id, queue_position, chat_mode, reasoning_effort, service_tier, schedule_timezone,
			source, origin_agent, retry_source_execution_id, telegram_chat_id, slack_team_id, slack_channel_id, slack_thread_ts, slack_user_id,
			email_from, email_message_id, email_references, email_subject, email_session_key,
			discord_channel_id, discord_thread_id, discord_message_id, discord_user_id,
			channel_connection_id, x_account_id, x_conversation_id, x_reply_to_tweet_id, x_user_id, x_username, goal_id
		) VALUES (COALESCE(NULLIF(?, ''), lower(hex(randomblob(16)))), ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, NULLIF(?, ''), ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING `+threadInputSelectColumns, input.ID, input.Scope,
		input.ProjectID,
		input.TaskID,
		input.RunExecutionID,
		input.AgentConfigID,
		input.InputMode,
		input.InputStatus,
		input.TurnID,
		input.ExpectedTurnID,
		input.Content,
		input.AttachmentSessionID,
		input.QueuePosition,
		input.ChatMode,
		input.ReasoningEffort, input.ServiceTier, input.ScheduleTimezone,
		input.Source,
		input.OriginAgent,
		input.RetrySourceExecutionID,
		input.TelegramChatID,
		input.SlackTeamID,
		input.SlackChannelID,
		input.SlackThreadTS,
		input.SlackUserID,
		input.EmailFrom,
		input.EmailMessageID,
		input.EmailReferences,
		input.EmailSubject,
		input.EmailSessionKey,
		input.DiscordChannelID,
		input.DiscordThreadID,
		input.DiscordMessageID,
		input.DiscordUserID,
		input.ConnectionID, input.XAccountID,
		input.XConversationID,
		input.XReplyToTweetID,
		input.XUserID,
		input.XUsername,
		input.GoalID,
	)
	created, err := scanThreadInput(row)
	if err != nil {
		return fmt.Errorf("creating thread input: %w", err)
	}
	*input = created
	if err := r.saveInputAuthor(ctx, exec, input); err != nil {
		return err
	}
	if origin.ConnectionID != "" {
		if err := rememberChannel(ctx, exec, "input", input.ID, origin); err != nil {
			return err
		}
	}
	if err := snapshotTelegramInput(ctx, exec, input); err != nil {
		return err
	}
	if err := snapshotDiscordInput(ctx, exec, input); err != nil {
		return err
	}
	return snapshotSlackInput(ctx, exec, input)
}

func (r *ThreadInputRepo) GetByID(ctx context.Context, id string) (*models.ThreadInput, error) {
	input, err := scanThreadInput(r.db.QueryRowContext(ctx, `SELECT `+threadInputSelectColumns+` FROM thread_inputs WHERE id = ? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id"), id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting thread input: %w", err)
	}
	return &input, nil
}

const bindPreExecutionQueuedTaskInputsSQL = `
		UPDATE thread_inputs
		SET run_execution_id = ?, updated_at = datetime('now')
		WHERE scope = 'task_thread'
		  AND task_id = ?
		  AND input_mode = 'queued'
		  AND input_status = 'pending'
		  AND COALESCE(run_execution_id, '') = ''`

func (r *ThreadInputRepo) BindPreExecutionQueuedTaskInputs(ctx context.Context, taskID, executionID string) error {
	if taskID == "" || executionID == "" {
		return nil
	}
	_, err := execBoundSQLite(ctx, r.db, bindPreExecutionQueuedTaskInputsSQL, executionID, taskID)
	if err != nil {
		return fmt.Errorf("binding pre-execution queued task inputs: %w", err)
	}
	return nil
}

func (r *ThreadInputRepo) ListPendingForTask(ctx context.Context, taskID string) ([]models.ThreadInput, error) {
	// Exclude prepared/in-flight steering rows (expected_turn_id cleared by PreparePendingTextSteering).
	// These rows have been sent to the provider but not yet committed; the SSE applied event already
	// removed them from the composer UI at prepare time. Ambiguous deliveries become visible after
	// their execution stops so the user can resolve them without risking an automatic replay.
	// Promotion retargets the stored guard immediately. Only expose it to the
	// composer once the worker wait ends. Finished turns still allow send fallback.
	const columns = threadInputIdentityColumns + `CASE WHEN input_mode = 'queued' AND EXISTS (
		SELECT 1 FROM executions e WHERE e.id = thread_inputs.run_execution_id AND e.status = 'queued'
	) THEN '' ELSE COALESCE(run_execution_id, '') END` + threadInputDetailColumns
	inputs, err := listThreadInputs(ctx, r.db, columns, `WHERE task_id = ? AND input_status = 'pending' AND NOT (
		input_mode = 'steering' AND COALESCE(expected_turn_id, '') = ''
		AND NOT (
			EXISTS (SELECT 1 FROM thread_input_provider_steering ps WHERE ps.thread_input_id = thread_inputs.id AND ps.delivery_state = 'accepted_ambiguous')
			AND NOT EXISTS (SELECT 1 FROM executions e WHERE e.id = thread_inputs.run_execution_id AND e.status = 'running')
		)
	) ORDER BY queue_position ASC, created_at ASC, rowid ASC`, taskID)
	if err != nil {
		return nil, err
	}
	return r.populatePendingInputDetails(ctx, inputs)
}

func (r *ThreadInputRepo) ListPendingForChat(ctx context.Context, projectID string) ([]models.ThreadInput, error) {
	// Exclude prepared/in-flight steering rows for the same reason as ListPendingForTask, while
	// surfacing ambiguous deliveries after their execution stops.
	inputs, err := r.list(ctx, `WHERE scope = 'chat' AND project_id = ? AND input_status = 'pending' AND NOT (
		input_mode = 'steering' AND COALESCE(expected_turn_id, '') = ''
		AND NOT (
			EXISTS (SELECT 1 FROM thread_input_provider_steering ps WHERE ps.thread_input_id = thread_inputs.id AND ps.delivery_state = 'accepted_ambiguous')
			AND NOT EXISTS (SELECT 1 FROM executions e WHERE e.id = thread_inputs.run_execution_id AND e.status = 'running')
		)
	) ORDER BY queue_position ASC, created_at ASC, rowid ASC`, projectID)
	if err != nil {
		return nil, err
	}
	return r.populatePendingInputDetails(ctx, inputs)
}

func (r *ThreadInputRepo) populatePendingInputDetails(ctx context.Context, inputs []models.ThreadInput) ([]models.ThreadInput, error) {
	viewer, _ := models.PrincipalFromContext(ctx)
	for i := range inputs {
		inputs[i].IsAuthor = viewer.UserID != "" && viewer.UserID == inputs[i].AuthorUserID
		if inputs[i].InputMode != models.ThreadInputModeSteering {
			continue
		}
		var state string
		err := r.db.QueryRowContext(ctx, `SELECT delivery_state FROM thread_input_provider_steering WHERE thread_input_id = ?`, inputs[i].ID).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("loading provider steering state: %w", err)
		}
		inputs[i].ProviderSteeringState = state
	}
	return inputs, nil
}

func (r *ThreadInputRepo) ListPendingSteering(ctx context.Context, runExecutionID, turnID string) ([]models.ThreadInput, error) {
	return r.list(ctx, `WHERE run_execution_id = ? AND turn_id = ? AND input_mode = 'steering' AND input_status = 'pending' AND edit_hold = 0 AND COALESCE(expected_turn_id, '') != ''
		AND NOT EXISTS (
			SELECT 1 FROM thread_input_provider_steering provider_steering
			WHERE provider_steering.thread_input_id = thread_inputs.id
		) ORDER BY created_at ASC, rowid ASC`, runExecutionID, turnID)
}

func (r *ThreadInputRepo) PreparePendingSteering(ctx context.Context, runExecutionID, turnID string) ([]models.ThreadInput, error) {
	return r.preparePendingSteering(ctx, runExecutionID, turnID, false)
}

func (r *ThreadInputRepo) PreparePendingTextSteering(ctx context.Context, runExecutionID, turnID string) ([]models.ThreadInput, error) {
	return r.preparePendingSteering(ctx, runExecutionID, turnID, true)
}

func (r *ThreadInputRepo) preparePendingSteering(ctx context.Context, runExecutionID, turnID string, textOnly bool) ([]models.ThreadInput, error) {
	pendingWhere := `run_execution_id = ? AND turn_id = ? AND input_mode = 'steering' AND input_status = 'pending' AND edit_hold = 0 AND COALESCE(expected_turn_id, '') != ''
		AND NOT EXISTS (
			SELECT 1 FROM thread_input_provider_steering provider_steering
			WHERE provider_steering.thread_input_id = thread_inputs.id
		)`
	if textOnly {
		pendingWhere += ` AND COALESCE(attachment_session_id, '') = ''`
	}
	var exists int
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM thread_inputs WHERE `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")+` AND `+pendingWhere+`)`, runExecutionID, turnID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("checking pending steering input: %w", err)
	}
	if exists == 0 {
		return nil, nil
	}

	var prepared []models.ThreadInput
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		where := `WHERE ` + pendingWhere + ` ORDER BY created_at ASC, rowid ASC`
		inputs, err := r.listWithExecutor(ctx, tx, where, runExecutionID, turnID)
		if err != nil {
			return err
		}
		if len(inputs) == 0 {
			return nil
		}
		for _, input := range inputs {
			{
				err := r.authorizeSteeringInput(ctx, tx, runExecutionID, input.ID)
				if err != nil && !errors.Is(err, persistence.ErrProjectDenied) {
					return err
				}
				if errors.Is(err, persistence.ErrProjectDenied) {
					if _, err := tx.ExecContext(ctx, `UPDATE thread_inputs SET input_status='cancelled',updated_at=datetime('now') WHERE id=? AND input_status='pending'`, input.ID); err != nil {
						return err
					}
					if err := projectAudit(ctx, tx, input.ProjectID, input.AuthorUserID, "steering.access_revoked", input.ID, `{}`); err != nil {
						return err
					}
					continue
				}
			}
			res, err := tx.ExecContext(ctx, `
				UPDATE thread_inputs
				SET expected_turn_id = NULL, updated_at = datetime('now')
				WHERE id = ? AND run_execution_id = ? AND turn_id = ? AND input_mode = 'steering' AND input_status = 'pending' AND edit_hold = 0 AND COALESCE(expected_turn_id, '') != ''`, input.ID, runExecutionID, turnID)
			if err != nil {
				return fmt.Errorf("preparing steering input: %w", err)
			}
			changed, _ := res.RowsAffected()
			if changed > 0 {
				input.ExpectedTurnID = ""
				prepared = append(prepared, input)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return prepared, nil
}

func (r *ThreadInputRepo) FindOldestQueuedForTask(ctx context.Context, taskID string) (*models.ThreadInput, error) {
	return r.findOldestQueued(ctx, models.ThreadInputScopeTask, "", taskID)
}

func (r *ThreadInputRepo) FindOldestQueuedForChat(ctx context.Context, projectID string) (*models.ThreadInput, error) {
	return r.findOldestQueued(ctx, models.ThreadInputScopeChat, projectID, "")
}

func listRecoverableQueuedChatProjectIDsAfterSQL(ctx context.Context) string {
	return `
	SELECT ti.project_id
	FROM thread_inputs ti
	LEFT JOIN executions guarded ON guarded.id = ti.run_execution_id
	WHERE ti.scope = 'chat' AND ` + workspaceChatPredicate(ctx, "ti.project_id", "ti.chat_owner_user_id") + `
	  AND ti.input_mode = 'queued'
	  AND ti.input_status = 'pending'
	  AND COALESCE(ti.project_id, '') != ''
	  AND ti.project_id > ?
	  AND (ti.run_execution_id IS NULL OR guarded.status IN ('completed', 'failed', 'cancelled'))
	  AND NOT EXISTS (
	    SELECT 1
	    FROM executions active
	    JOIN tasks active_task ON active_task.id = active.task_id
	    WHERE active_task.project_id = ti.project_id
	      AND active_task.category = 'chat'
 AND (ti.project_id != '__all_projects__' OR (active_task.chat_owner_user_id=ti.chat_owner_user_id AND active_task.chat_org_id=ti.chat_org_id))
	      AND active.status = 'running'
	  )
	GROUP BY ti.project_id
	ORDER BY ti.project_id
	LIMIT ?`
}

func (r *ThreadInputRepo) ListRecoverableQueuedChatProjectIDsAfter(ctx context.Context, afterProjectID string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.db.QueryContext(ctx, listRecoverableQueuedChatProjectIDsAfterSQL(ctx), afterProjectID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing recoverable queued chat project ids: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning recoverable queued chat project id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing recoverable queued chat project ids: %w", err)
	}
	return ids, nil
}

func (r *ThreadInputRepo) ListRecoverableQueuedTaskIDs(ctx context.Context, limit int) ([]string, error) {
	return r.ListRecoverableQueuedTaskIDsAfter(ctx, "", limit)
}

// ListRecoverableQueuedTaskIDsAfter returns a stable keyset page of tasks whose
// oldest pending follow-up can be promoted. Task-ID ordering is only for paging;
// promotion still claims each task's oldest queue_position in FIFO order.
func (r *ThreadInputRepo) ListRecoverableQueuedTaskIDsAfter(ctx context.Context, afterTaskID string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT ti.task_id
		FROM thread_inputs ti
		LEFT JOIN executions guarded ON guarded.id = ti.run_execution_id
		JOIN tasks t ON t.id = ti.task_id
		WHERE ti.scope = 'task_thread' AND `+workspaceChatPredicate(ctx, "ti.project_id", "ti.chat_owner_user_id")+`
		  AND ti.input_mode = 'queued'
		  AND ti.input_status = 'pending'
		  AND COALESCE(ti.task_id, '') != ''
		  AND ti.task_id > ?
		  AND t.archived_at IS NULL AND t.trashed_at IS NULL
		  AND (ti.run_execution_id IS NULL OR guarded.status IN ('completed', 'failed', 'cancelled'))
		  AND NOT EXISTS (
		    SELECT 1 FROM executions active
		    WHERE active.task_id = ti.task_id AND active.status = 'running'
		  )
		  AND NOT EXISTS (
		    SELECT 1 FROM automation_task_run_reservations reservation
		    WHERE reservation.task_id = ti.task_id
		  )
		GROUP BY ti.task_id
		ORDER BY ti.task_id
		LIMIT ?`, afterTaskID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing recoverable queued task ids: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning recoverable queued task id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing recoverable queued task ids: %w", err)
	}
	return ids, nil
}

func (r *ThreadInputRepo) findOldestQueued(ctx context.Context, scope models.ThreadInputScope, projectID, taskID string) (*models.ThreadInput, error) {
	query := `SELECT ` + threadInputSelectColumns + ` FROM thread_inputs WHERE scope = ? AND input_mode = 'queued' AND input_status = 'pending'`
	args := []interface{}{scope}
	if projectID != "" {
		query += ` AND project_id = ?`
		args = append(args, projectID)
	}
	if taskID != "" {
		query += ` AND task_id = ?`
		args = append(args, taskID)
	}
	query += " AND " + workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")
	query += ` ORDER BY queue_position ASC, created_at ASC, rowid ASC LIMIT 1`
	query = `SELECT ` + threadInputSelectColumns + ` FROM thread_inputs WHERE edit_hold = 0 AND id = (SELECT id FROM (` + query + `))`
	input, err := scanThreadInput(r.db.QueryRowContext(ctx, query, args...))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("finding queued thread input: %w", err)
	}
	return &input, nil
}

func retargetRemainingQueuedInputGuards(ctx context.Context, exec sqlExecutor, promoted models.ThreadInput, newExecutionID string) error {
	if newExecutionID == "" {
		return nil
	}
	query := `
		UPDATE thread_inputs
		SET run_execution_id = ?, updated_at = datetime('now')
		WHERE scope = ? AND input_mode = 'queued' AND input_status = 'pending'`
	args := []interface{}{newExecutionID, promoted.Scope}
	switch promoted.Scope {
	case models.ThreadInputScopeChat:
		// Steering follows the project turn. Keep each message's reply metadata intact.
		query += ` AND project_id = ? AND COALESCE(task_id, '') = ''
			AND ` + workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")
		args = append(args, promoted.ProjectID)
	case models.ThreadInputScopeTask:
		if promoted.RunExecutionID == "" {
			return nil
		}
		query += ` AND task_id = ? AND run_execution_id = ?`
		args = append(args, promoted.TaskID, promoted.RunExecutionID)
	default:
		return nil
	}
	if _, err := exec.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("retargeting queued input guards: %w", err)
	}
	return nil
}

func (r *ThreadInputRepo) list(ctx context.Context, where string, args ...interface{}) ([]models.ThreadInput, error) {
	return r.listWithExecutor(ctx, r.db, where, args...)
}

func (r *ThreadInputRepo) listWithExecutor(ctx context.Context, exec queryExecutor, where string, args ...interface{}) ([]models.ThreadInput, error) {
	return listThreadInputs(ctx, exec, threadInputSelectColumns, where, args...)
}

func listThreadInputs(ctx context.Context, exec queryExecutor, columns, where string, args ...interface{}) ([]models.ThreadInput, error) {
	predicate := workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")
	rows, err := exec.QueryContext(ctx, `SELECT `+columns+` FROM thread_inputs WHERE `+predicate+` AND `+strings.TrimPrefix(where, "WHERE "), args...)
	if err != nil {
		return nil, fmt.Errorf("listing thread inputs: %w", err)
	}
	defer rows.Close()
	var inputs []models.ThreadInput
	for rows.Next() {
		input, err := scanThreadInput(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning thread input: %w", err)
		}
		inputs = append(inputs, input)
	}
	return inputs, rows.Err()
}

// ConvertQueuedToSteering converts a queued input only when expectedTurnID is
// still the scope's current active execution and the queued row remains guarded
// by that same execution. The active-turn check and row update share one transaction.
func (r *ThreadInputRepo) ConvertQueuedToSteering(ctx context.Context, id, runExecutionID, expectedTurnID string) (*models.ThreadInput, error) {
	if expectedTurnID == "" {
		return nil, persistence.ErrExpectedTurnEmpty
	}
	var converted *models.ThreadInput
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		queued, err := scanThreadInput(tx.QueryRowContext(ctx, `SELECT `+threadInputSelectColumns+` FROM thread_inputs WHERE id = ? AND `+inputWritePredicate(ctx), id))
		if err == sql.ErrNoRows {
			return persistence.ErrProjectDenied
		}
		if err != nil {
			return fmt.Errorf("loading queued input guard: %w", err)
		}
		activeID, err := currentActiveExecutionIDForInput(ctx, tx, &queued)
		if err != nil {
			return err
		}
		if activeID == "" {
			return persistence.ErrNoActiveTurn
		}
		if activeID != runExecutionID || expectedTurnID != activeID {
			return persistence.ErrActiveTurnChanged
		}
		actorID, err := steeringActor(ctx)
		if err != nil {
			return err
		}
		if actorID != "" {
			if err := authorizeSteeringSender(ctx, tx, activeID, actorID, queued.ProjectID, r.steeringReplies); err != nil {
				return err
			}
		}
		// Conversion does not transfer authorship or lend the caller's privileges
		// to the original sender.
		if err := r.authorizeConversion(ctx, tx, activeID, queued); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
				UPDATE thread_inputs
				SET input_mode = 'steering',steering_actor_id=?, run_execution_id = ?, turn_id = ?, expected_turn_id = ?, updated_at = datetime('now')
				WHERE id = ? AND input_mode = 'queued' AND input_status = 'pending' AND edit_hold = 0 AND run_execution_id = ?
				  AND EXISTS (SELECT 1 FROM executions WHERE id = ? AND status = 'running' AND steering_closed = 0)`, actorID, runExecutionID, expectedTurnID, expectedTurnID, id, expectedTurnID, runExecutionID)
		if err != nil {
			return fmt.Errorf("converting queued input to steering: %w", err)
		}
		changed, _ := res.RowsAffected()
		if changed == 0 {
			var pendingQueued int
			if checkErr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM thread_inputs WHERE id = ? AND input_mode = 'queued' AND input_status = 'pending' AND edit_hold = 0`, id).Scan(&pendingQueued); checkErr != nil {
				return fmt.Errorf("checking queued input guard: %w", checkErr)
			}
			if pendingQueued > 0 {
				var closed bool
				runErr := tx.QueryRowContext(ctx, `SELECT steering_closed FROM executions WHERE id = ? AND status = 'running'`, runExecutionID).Scan(&closed)
				if errors.Is(runErr, sql.ErrNoRows) {
					return persistence.ErrNoActiveTurn
				}
				if runErr != nil {
					return fmt.Errorf("checking active turn guard: %w", runErr)
				}
				if closed && queued.RunExecutionID == activeID {
					converted = &queued
					return nil
				}
				return persistence.ErrActiveTurnChanged
			}
			return persistence.ErrInputNotPending
		}
		input, err := scanThreadInput(tx.QueryRowContext(ctx, `SELECT `+threadInputSelectColumns+` FROM thread_inputs WHERE id = ?`, id))
		if err != nil {
			return fmt.Errorf("loading converted queued input: %w", err)
		}
		if actor, identified := models.PrincipalFromContext(ctx); identified {
			if err := projectAudit(ctx, tx, queued.ProjectID, actor.UserID, "steering.converted", id, `{}`); err != nil {
				return err
			}
		}
		converted = &input
		return nil
	})
	if err != nil {
		return nil, err
	}
	viewer, _ := models.PrincipalFromContext(ctx)
	converted.IsAuthor = viewer.UserID != "" && viewer.UserID == converted.AuthorUserID
	if converted.InputMode == models.ThreadInputModeSteering {
		r.notifySteeringWakeups(runExecutionID)
	}
	return converted, nil
}

// The input (alias i) and destination execution must share a conversation.
const inputMatchesExecution = `EXISTS (
	SELECT 1 FROM executions e JOIN tasks t ON t.id=e.task_id
	WHERE e.id=? AND i.project_id=t.project_id
	AND (COALESCE(i.task_id,'')='' OR i.task_id=e.task_id)
	AND (i.project_id!='__all_projects__' OR
		(i.chat_owner_user_id=t.chat_owner_user_id AND i.chat_org_id=t.chat_org_id))
)`

func (r *ThreadInputRepo) MarkApplied(ctx context.Context, id, runExecutionID, turnID string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		// Verify the consumer and the destination before recording any delivery
		// evidence. An unbound queued input can also be consumed without a run.
		var allowed, hasReviewer bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM thread_inputs i WHERE i.id=? AND `+scopedChatTaskPredicate(ctx, "i.project_id", "i.chat_owner_user_id", true)+`
			AND (COALESCE(i.run_execution_id,'')='' OR i.run_execution_id=?)
			AND ((?='' AND i.input_mode='queued') OR `+inputMatchesExecution+`)
		), EXISTS(SELECT 1 FROM github_reviewer_input_provenance WHERE input_id=?)`,
			id, runExecutionID, runExecutionID, runExecutionID, id).Scan(&allowed, &hasReviewer)
		if err != nil {
			return err
		}
		if !allowed || (hasReviewer && runExecutionID == "") {
			return persistence.ErrProjectDenied
		}
		if err := recordSteeringInput(ctx, tx, runExecutionID, id); err != nil {
			return err
		}
		if err := copyDiscordConsumedInput(ctx, tx, id, runExecutionID); err != nil {
			return err
		}
		// Preserve evidence even if reviewer trust changed during provider delivery.
		if hasReviewer {
			if err := copyReviewerInput(ctx, tx, id, runExecutionID); err != nil {
				return err
			}
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE thread_inputs
			SET input_status = 'applied', run_execution_id = NULLIF(?, ''), turn_id = NULLIF(?, ''), applied_at = datetime('now'), updated_at = datetime('now')
			WHERE id = ? AND input_status = 'pending' AND edit_hold = 0`, runExecutionID, turnID, id)
		if err != nil {
			return fmt.Errorf("marking thread input applied: %w", err)
		}
		changed, _ := res.RowsAffected()
		if changed == 0 {
			var confirmed int
			if err := tx.QueryRowContext(ctx, `
					SELECT EXISTS(
						SELECT 1
						FROM thread_inputs input
						JOIN thread_input_provider_steering steering ON steering.thread_input_id = input.id
						WHERE input.id = ? AND input.input_status = 'applied' AND steering.delivery_state = ?
					)`, id, ProviderSteeringAcceptedConfirmed).Scan(&confirmed); err != nil {
				return fmt.Errorf("checking confirmed provider steering delivery: %w", err)
			}
			if confirmed != 0 {
				return nil
			}
			return persistence.ErrInputNotPending
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE thread_input_provider_steering
			SET delivery_state = ?, updated_at = datetime('now')
			WHERE thread_input_id = ?`, ProviderSteeringAcceptedConfirmed, id); err != nil {
			return fmt.Errorf("confirming provider steering delivery: %w", err)
		}
		return nil
	})
}

func (r *ThreadInputRepo) RecordProviderSteering(ctx context.Context, runExecutionID string, inputIDs []string, steeringID, previousResponseID, responseID, deliveryState string) error {
	if len(inputIDs) == 0 || steeringID == "" {
		return nil
	}
	switch deliveryState {
	case ProviderSteeringAcceptedPending, ProviderSteeringAcceptedAmbiguous, ProviderSteeringAcceptedConfirmed:
	default:
		return fmt.Errorf("invalid provider steering delivery state %q", deliveryState)
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		for _, inputID := range inputIDs {
			res, err := tx.ExecContext(ctx, `
				INSERT INTO thread_input_provider_steering
					(thread_input_id, steering_id, previous_response_id, response_id, delivery_state)
				SELECT i.id, ?, ?, ?, ?
				FROM thread_inputs i
				WHERE i.id = ? AND i.input_mode = 'steering' AND i.input_status = 'pending'
				AND i.run_execution_id = ? AND `+inputMatchesExecution+`
				AND `+scopedChatTaskPredicate(ctx, "i.project_id", "i.chat_owner_user_id", true)+`
				ON CONFLICT(thread_input_id) DO UPDATE SET
					steering_id = excluded.steering_id,
					previous_response_id = excluded.previous_response_id,
					response_id = excluded.response_id,
					delivery_state = excluded.delivery_state,
					updated_at = datetime('now')`, steeringID, previousResponseID, responseID, deliveryState, inputID, runExecutionID, runExecutionID)
			if err != nil {
				return fmt.Errorf("recording provider steering delivery for input %s: %w", inputID, err)
			}
			changed, _ := res.RowsAffected()
			if changed == 0 {
				return fmt.Errorf("recording provider steering delivery for input %s: %w", inputID, persistence.ErrInputNotPending)
			}
			if err := recordSteeringInput(ctx, tx, runExecutionID, inputID); err != nil {
				return err
			}
			if err := copyDiscordConsumedInput(ctx, tx, inputID, ""); err != nil {
				return err
			}
			// The provider may already have accepted the instruction. Preserve its
			// reviewer evidence even after revocation so the execution watcher can
			// stop further work without hiding the provider outcome.
			if err := copyReviewerInput(ctx, tx, inputID, runExecutionID); err != nil {
				return fmt.Errorf("recording provider steering reviewer evidence: %w", err)
			}
			if deliveryState == ProviderSteeringAcceptedConfirmed {
				confirmed, confirmErr := tx.ExecContext(ctx, `
					UPDATE thread_inputs
					SET input_status = 'applied', applied_at = datetime('now'), updated_at = datetime('now')
					WHERE id = ? AND input_status = 'pending'`, inputID)
				if confirmErr != nil {
					return fmt.Errorf("applying confirmed provider steering for input %s: %w", inputID, confirmErr)
				}
				confirmedRows, _ := confirmed.RowsAffected()
				if confirmedRows == 0 {
					return fmt.Errorf("applying confirmed provider steering for input %s: %w", inputID, persistence.ErrInputNotPending)
				}
			}
		}
		return nil
	})
}

// A provider steering ID can cover several inputs. Validate every matching
// input inside the cleanup transaction, allowing already-removed IDs on retry.
func requireSteeringCleanup(ctx context.Context, tx sqlExecutor, runExecutionID string, ids []string, providerIDs bool) error {
	if err := requireExecutionEdit(ctx, tx, runExecutionID); err != nil {
		return err
	}
	match := `i.id = ?`
	if providerIDs {
		match = `i.id IN (SELECT thread_input_id FROM thread_input_provider_steering WHERE steering_id = ?)`
	}
	for _, id := range ids {
		var mismatch bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM thread_inputs i WHERE `+match+`
			AND (i.run_execution_id IS NOT ? OR NOT `+inputMatchesExecution+`))`, id, runExecutionID, runExecutionID).Scan(&mismatch); err != nil {
			return err
		}
		if mismatch {
			return persistence.ErrProjectDenied
		}
	}
	return nil
}

func (r *ThreadInputRepo) MarkProviderSteeringAmbiguous(ctx context.Context, runExecutionID string, steeringIDs []string) error {
	if len(steeringIDs) == 0 {
		return nil
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireSteeringCleanup(ctx, tx, runExecutionID, steeringIDs, true); err != nil {
			return err
		}
		for _, steeringID := range steeringIDs {
			if _, err := tx.ExecContext(ctx, `
				UPDATE thread_input_provider_steering
				SET delivery_state = ?, updated_at = datetime('now')
				WHERE steering_id = ? AND delivery_state = ?`, ProviderSteeringAcceptedAmbiguous, steeringID, ProviderSteeringAcceptedPending); err != nil {
				return fmt.Errorf("marking provider steering %s ambiguous: %w", steeringID, err)
			}
		}
		return nil
	})
}

func (r *ThreadInputRepo) ClearProviderSteering(ctx context.Context, runExecutionID string, steeringIDs []string) error {
	if len(steeringIDs) == 0 {
		return nil
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireSteeringCleanup(ctx, tx, runExecutionID, steeringIDs, true); err != nil {
			return err
		}
		for _, steeringID := range steeringIDs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM thread_input_provider_steering WHERE steering_id = ?`, steeringID); err != nil {
				return fmt.Errorf("clearing provider steering %s: %w", steeringID, err)
			}
		}
		return nil
	})
}

func (r *ThreadInputRepo) RestorePreparedSteering(ctx context.Context, ids []string, runExecutionID, expectedTurnID string) error {
	if len(ids) == 0 {
		return nil
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireSteeringCleanup(ctx, tx, runExecutionID, ids, false); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `
				UPDATE thread_inputs
				SET expected_turn_id = NULLIF(?, ''), updated_at = datetime('now')
				WHERE id = ? AND input_mode = 'steering' AND input_status = 'pending' AND run_execution_id = ?`, expectedTurnID, id, runExecutionID); err != nil {
				return fmt.Errorf("restoring prepared steering input: %w", err)
			}
		}
		return nil
	})
}

func (r *ThreadInputRepo) RequeuePendingSteering(ctx context.Context, ids []string, runExecutionID string) ([]models.ThreadInput, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var requeued []models.ThreadInput
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireExecutionEdit(ctx, tx, runExecutionID); err != nil {
			return err
		}
		for _, id := range ids {
			if revoked, err := r.cancelRevokedSteering(ctx, tx, runExecutionID, id); err != nil {
				return err
			} else if revoked {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
					UPDATE thread_inputs
					SET input_mode = 'queued', turn_id = NULL, expected_turn_id = NULL, updated_at = datetime('now')
					WHERE id = ? AND input_mode = 'steering' AND input_status = 'pending' AND run_execution_id = ?
					  AND NOT EXISTS (
						SELECT 1 FROM thread_input_provider_steering provider_steering
						WHERE provider_steering.thread_input_id = thread_inputs.id
					  )`, id, runExecutionID); err != nil {
				return fmt.Errorf("requeueing steering input: %w", err)
			}
			input, err := scanThreadInput(tx.QueryRowContext(ctx, `SELECT `+threadInputSelectColumns+` FROM thread_inputs WHERE `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")+` AND id = ? AND input_mode = 'queued' AND input_status = 'pending' AND run_execution_id = ?`, id, runExecutionID))
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return fmt.Errorf("loading requeued steering input: %w", err)
			}
			requeued = append(requeued, input)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return requeued, nil
}

// CloseWorkerSteering queues undelivered input atomically with closing the
// model turn. The execution stays running until Git finalization finishes.
func (r *ThreadInputRepo) CloseWorkerSteering(ctx context.Context, runExecutionID string) ([]models.ThreadInput, error) {
	if runExecutionID == "" {
		return nil, nil
	}
	var requeued []models.ThreadInput
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireExecutionEdit(ctx, tx, runExecutionID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE executions SET steering_closed=1 WHERE id=? AND status='running'`, runExecutionID); err != nil {
			return err
		}
		inputs, err := r.listWithExecutor(ctx, tx, `WHERE input_mode = 'steering' AND input_status = 'pending' AND run_execution_id = ?
			AND NOT EXISTS (
				SELECT 1 FROM thread_input_provider_steering provider_steering
				WHERE provider_steering.thread_input_id = thread_inputs.id
			)
			ORDER BY queue_position ASC, created_at ASC, rowid ASC`, runExecutionID)
		if err != nil {
			return err
		}
		for _, input := range inputs {
			if revoked, err := r.cancelRevokedSteering(ctx, tx, runExecutionID, input.ID); err != nil {
				return err
			} else if revoked {
				continue
			}
			res, err := tx.ExecContext(ctx, `
				UPDATE thread_inputs
				SET input_mode = 'queued', turn_id = NULL, expected_turn_id = NULL, updated_at = datetime('now')
				WHERE id = ? AND input_mode = 'steering' AND input_status = 'pending' AND run_execution_id = ?`, input.ID, runExecutionID)
			if err != nil {
				return fmt.Errorf("requeueing steering input for execution: %w", err)
			}
			changed, _ := res.RowsAffected()
			if changed > 0 {
				input.InputMode = models.ThreadInputModeQueued
				input.TurnID = ""
				input.ExpectedTurnID = ""
				requeued = append(requeued, input)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("requeueing steering inputs for execution: %w", err)
	}
	return requeued, nil
}

func (r *ThreadInputRepo) ClaimQueuedForTaskExecution(ctx context.Context, inputID string, exec *models.Execution) error {
	return r.claimQueuedForTaskExecution(ctx, inputID, exec, nil, false, nil, false)
}

// ClaimQueuedForTaskExecutionWithModel checks the task selection and reads its
// current effort in the same transaction that claims the input. The agent must
// contain the saved model default, without a task effort override applied yet.
func (r *ThreadInputRepo) ClaimQueuedForTaskExecutionWithModel(ctx context.Context, inputID string, exec *models.Execution, expectedAgentID *string, agent *models.LLMConfig) error {
	if agent == nil || exec == nil || agent.ID != exec.AgentConfigID {
		return fmt.Errorf("matching execution model is required")
	}
	return r.claimQueuedForTaskExecution(ctx, inputID, exec, expectedAgentID, true, agent, false)
}

// Check inside the claim transaction. Even a newer turn that has already
// finished makes the original click stale.
func checkQueueClaimGuard(ctx context.Context, tx sqlExecutor, input models.ThreadInput) error {
	guard, guarded := persistence.QueueClaimGuardFor(ctx, input.ID)
	if !guarded {
		return nil
	}
	if input.InputStatus != models.ThreadInputPending || input.InputMode != models.ThreadInputModeQueued {
		return persistence.ErrInputNotPending
	}
	expected := guard.ExpectedTurnID
	if expected != "" && input.RunExecutionID != expected {
		return persistence.ErrActiveTurnChanged
	}
	query := `SELECT e.id, e.status FROM executions e WHERE e.task_id = ? ORDER BY e.started_at DESC, e.rowid DESC LIMIT 1`
	args := []any{input.TaskID}
	if input.Scope == models.ThreadInputScopeChat {
		query = scopeWorkspaceExecutions(ctx, `SELECT e.id, e.status FROM executions e WHERE e.task_project_id = ? AND e.task_category = 'chat' ORDER BY e.started_at DESC, e.history_order DESC LIMIT 1`)
		args = []any{input.ProjectID}
		active, err := currentActiveExecutionIDForInput(ctx, tx, &input)
		if err != nil {
			return err
		}
		if active != "" {
			return persistence.ErrActiveTurnChanged
		}
	}
	if expected == "" {
		return nil
	}
	var latest string
	var status models.ExecutionStatus
	err := tx.QueryRowContext(ctx, query, args...).Scan(&latest, &status)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if latest != expected || status == models.ExecRunning || status == models.ExecQueued {
		return persistence.ErrActiveTurnChanged
	}
	return nil
}

func (r *ThreadInputRepo) claimQueuedForTaskExecution(ctx context.Context, inputID string, destination *models.Execution, expectedAgentID *string, checkModel bool, agent *models.LLMConfig, pageChat bool) error {
	if destination == nil {
		return fmt.Errorf("execution is required")
	}
	// Keep the saved prompt and author private until the entire claim commits.
	exec := *destination
	unlockParent, err := lockSwarmParentFollowup(ctx, r.db, exec.TaskID, exec.IsFollowup)
	if err != nil {
		return err
	}
	defer unlockParent()
	unlock := persistence.LockTaskLifecycle(exec.TaskID)
	defer unlock()
	if err := persistence.CheckTaskActivation(ctx, exec.TaskID); err != nil {
		return err
	}

	var claimedEffort string
	var claimedTier string
	var restored bool
	err = withImmediateTx(ctx, r.db, func(dbexec sqlExecutor) error {
		promoted, err := scanThreadInput(dbexec.QueryRowContext(ctx, `SELECT `+threadInputSelectColumns+`
            FROM thread_inputs i
            WHERE i.id = ? AND i.scope = 'task_thread' AND i.task_id = ?
              AND i.input_mode = 'queued' AND i.input_status = 'pending'
              AND `+scopedChatTaskPredicate(ctx, "i.project_id", "i.chat_owner_user_id", true)+`
              AND EXISTS (
                  SELECT 1 FROM tasks t WHERE t.id = i.task_id AND t.project_id = i.project_id
                    AND (t.project_id != '__all_projects__' OR
                        (t.chat_owner_user_id = i.chat_owner_user_id AND t.chat_org_id = i.chat_org_id))
              )`, inputID, exec.TaskID))
		if err == sql.ErrNoRows {
			if _, guarded := persistence.ActiveLaneExpectedState(ctx, exec.TaskID); guarded {
				return fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, exec.TaskID)
			}
			return persistence.ErrInputNotPending
		}
		if err != nil {
			return fmt.Errorf("loading queued input before claim: %w", err)
		}
		if err := checkQueueClaimGuard(ctx, dbexec, promoted); err != nil {
			return err
		}
		exec.PromptSent = promoted.Content
		var surfaceOK int
		if checkModel {
			var currentAgentID sql.NullString
			if err := dbexec.QueryRowContext(ctx, `SELECT agent_id FROM tasks WHERE id = ?`, exec.TaskID).Scan(&currentAgentID); err != nil {
				return fmt.Errorf("checking task model before queued claim: %w", err)
			}
			if (currentAgentID.Valid != (expectedAgentID != nil)) ||
				(currentAgentID.Valid && currentAgentID.String != *expectedAgentID) {
				return persistence.ErrTaskModelChanged
			}
			claimedEffort, claimedTier, err = modelOverrides(ctx, dbexec, exec.TaskID, *agent)
			if err != nil {
				return fmt.Errorf("reading task model overrides before queued claim: %w", err)
			}
		}
		var activeCount int
		if err := dbexec.QueryRowContext(ctx, `SELECT COUNT(*) FROM executions WHERE task_id = ? AND status = 'running'`, exec.TaskID).Scan(&activeCount); err != nil {
			return fmt.Errorf("checking active task execution before queued claim: %w", err)
		}
		if activeCount > 0 {
			if _, guarded := persistence.ActiveLaneExpectedState(ctx, exec.TaskID); guarded {
				return fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, exec.TaskID)
			}
			return persistence.ErrActiveTurnChanged
		}
		restored, err = restoreActiveSelection(ctx, dbexec, exec.TaskID)
		if err != nil {
			return err
		}
		var taskAdmissionPredicate = `status NOT IN ('running', 'queued') AND category != 'page_chat'`
		if pageChat {
			taskAdmissionPredicate = `status NOT IN ('running', 'queued') AND category = 'page_chat'`
		}
		args := []any{exec.TaskID}
		if expected, guarded := persistence.ActiveLaneExpectedState(ctx, exec.TaskID); guarded {
			taskAdmissionPredicate = `category = ? AND status = ? AND category != 'page_chat'`
			args = append(args, expected.ExpectedCategory, expected.ExpectedStatus)
		}
		if err := dbexec.QueryRowContext(ctx, `
			SELECT 1
			FROM tasks
			WHERE id = ? AND archived_at IS NULL AND trashed_at IS NULL AND `+taskAdmissionPredicate+`
			  AND NOT EXISTS (SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id = tasks.id)
              AND NOT EXISTS (SELECT 1 FROM task_computer_sessions c WHERE c.task_id = tasks.id AND c.handoff_kind <> '')`, args...).Scan(&surfaceOK); err != nil {
			if err == sql.ErrNoRows {
				if _, guarded := persistence.ActiveLaneExpectedState(ctx, exec.TaskID); guarded {
					return fmt.Errorf("%w: %s", persistence.ErrActiveLaneTaskChanged, exec.TaskID)
				}
				return persistence.ErrInputNotPending
			}
			return fmt.Errorf("checking task admission before queued claim: %w", err)
		}
		if err := checkSwarmFollowup(ctx, dbexec, exec.TaskID, false); err != nil {
			return err
		}
		res, err := dbexec.ExecContext(ctx, `
			UPDATE thread_inputs
			SET expected_turn_id = id, updated_at = datetime('now')
			WHERE id = ? AND scope = 'task_thread' AND task_id = ? AND input_mode = 'queued' AND input_status = 'pending' AND edit_hold = 0`, inputID, exec.TaskID)
		if err != nil {
			return fmt.Errorf("claiming queued input: %w", err)
		}
		changed, _ := res.RowsAffected()
		if changed == 0 {
			return persistence.ErrInputNotPending
		}
		if _, err := dbexec.ExecContext(ctx, `
			UPDATE tasks
			SET status = CASE WHEN category='page_chat' THEN 'running' ELSE 'queued' END, category = CASE WHEN category='page_chat' THEN category ELSE 'active' END,
				display_order = `+activeBoardTailOrderExpression+`,
				updated_at = datetime('now')
			WHERE id = ?`, exec.TaskID); err != nil {
			return fmt.Errorf("reactivating task for queued input: %w", err)
		}
		isFollowup := 0
		if exec.IsFollowup {
			isFollowup = 1
		}
		exec.Status = models.ExecQueued
		if pageChat {
			exec.Status = models.ExecRunning
		}
		exec.AuthorUserID, exec.AuthorName = promoted.AuthorUserID, promoted.AuthorName
		if err := dbexec.QueryRowContext(ctx, `
					INSERT INTO executions (id, task_id, agent_config_id, status, prompt_sent, is_followup, author_user_id, author_name)
					VALUES (lower(hex(randomblob(16))), ?, ?, ?, ?, ?, ?, ?)
					RETURNING id, started_at`, exec.TaskID, exec.AgentConfigID, exec.Status, exec.PromptSent, isFollowup, promoted.AuthorUserID, promoted.AuthorName).Scan(&exec.ID, &exec.StartedAt); err != nil {
			return fmt.Errorf("creating promoted task execution: %w", err)
		}
		if err := snapshotPromotedInputIdentity(ctx, dbexec, promoted, exec.ID); err != nil {
			return err
		}
		if exec.IsFollowup {
			if err := bumpSwarmParentStopRevision(ctx, dbexec, exec.TaskID); err != nil {
				return err
			}
		}
		bindingRows, err := dbexec.QueryContext(ctx, `SELECT automation_id, version_id, node_id,
				COALESCE(invocation_id, ''), COALESCE(work_item_id, ''), binding_key
				FROM automation_thread_input_bindings WHERE thread_input_id = ? AND project_id = ?
				ORDER BY binding_key, id`, inputID, promoted.ProjectID)
		if err != nil {
			return fmt.Errorf("loading automation input bindings: %w", err)
		}
		for bindingRows.Next() {
			var automationID, versionID, nodeID, invocationID, workItemID, bindingKey string
			if err := bindingRows.Scan(&automationID, &versionID, &nodeID, &invocationID, &workItemID, &bindingKey); err != nil {
				_ = bindingRows.Close()
				return err
			}
			if err := requireAutomationContinuationAuthor(ctx, dbexec, promoted.ProjectID, promoted.AuthorUserID); err != nil {
				_ = bindingRows.Close()
				return err
			}
			if err := requireAutomationContinuationBinding(ctx, dbexec, promoted.ProjectID, automationID, versionID, invocationID); err != nil {
				_ = bindingRows.Close()
				return err
			}
			activityKey := "thread-input:" + inputID + ":" + bindingKey + ":execute"
			var activityID string
			if err := dbexec.QueryRowContext(ctx, `INSERT INTO automation_activities
					(project_id, automation_id, version_id, node_id, invocation_id, work_item_id, activity_key, activity_type, status)
					VALUES (?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, 'thread_input_execution', 'running')
					ON CONFLICT(automation_id, version_id, activity_key) DO UPDATE SET status = 'running'
					RETURNING id`, promoted.ProjectID, automationID, versionID, nodeID, invocationID, workItemID, activityKey).Scan(&activityID); err != nil {
				_ = bindingRows.Close()
				return fmt.Errorf("upserting automation input activity: %w", err)
			}
			for _, resource := range []struct{ kind, id string }{{"task", exec.TaskID}, {"execution", exec.ID}} {
				if _, err := dbexec.ExecContext(ctx, `INSERT INTO automation_activity_resources
							(activity_id, resource_type, resource_id, relation) VALUES (?, ?, ?, 'subject')
							ON CONFLICT(activity_id, resource_type, resource_id, relation) DO NOTHING`, activityID, resource.kind, resource.id); err != nil {
					_ = bindingRows.Close()
					return err
				}
			}
			if err := syncAutomationLiveActivityState(ctx, dbexec, activityID); err != nil {
				_ = bindingRows.Close()
				return err
			}
		}
		if err := bindingRows.Close(); err != nil {
			return err
		}
		res, err = dbexec.ExecContext(ctx, `				UPDATE thread_inputs
				SET input_status = 'applied', run_execution_id = ?, turn_id = ?, expected_turn_id = NULL, applied_at = datetime('now'), updated_at = datetime('now')
				WHERE id = ? AND scope = 'task_thread' AND task_id = ? AND input_mode = 'queued' AND input_status = 'pending' AND edit_hold = 0 AND expected_turn_id = id`, exec.ID, exec.ID, inputID, exec.TaskID)
		if err != nil {
			return fmt.Errorf("applying queued input claim: %w", err)
		}
		changed, _ = res.RowsAffected()
		if changed == 0 {
			return persistence.ErrInputNotPending
		}
		// Page turns start running here, without the worker's MarkRunning step.
		if pageChat {
			if _, err := dbexec.ExecContext(ctx, bindPreExecutionQueuedTaskInputsSQL, exec.ID, exec.TaskID); err != nil {
				return fmt.Errorf("binding queued page inputs: %w", err)
			}
		}
		return retargetRemainingQueuedInputGuards(ctx, dbexec, promoted, exec.ID)
	})
	if err == nil && claimedTier != "" {
		agent.ServiceTier = claimedTier
	}
	if err == nil && claimedEffort != "" {
		agent.ReasoningEffort = claimedEffort
	}
	if err == nil {
		*destination = exec
		if restored {
			selected, _ := persistence.TaskVisibilitySelection(ctx)
			NewTaskRepo(r.db, r.broadcaster).visibilityChanged(ctx, selected.ProjectID, exec.TaskID)
		}
		persistence.NotifyTaskAdmitted(ctx, exec.TaskID)
	}
	return err
}
func (r *ThreadInputRepo) ClaimQueuedForChatExecution(ctx context.Context, inputID string, taskOut *models.Task, execOut *models.Execution, slackContext *models.SlackTaskContext, emailContext *models.EmailTaskContext, discordContext *models.DiscordTaskContext) error {
	if taskOut == nil || execOut == nil {
		return fmt.Errorf("task and execution are required")
	}
	if taskOut.Category != models.CategoryChat {
		return persistence.ErrInputNotPending
	}
	// Publish the prompt and generated IDs only after the claim commits.
	task, exec := *taskOut, *execOut
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		promoted, err := scanThreadInput(tx.QueryRowContext(ctx, `SELECT `+threadInputSelectColumns+`
            FROM thread_inputs i
            WHERE i.id = ? AND i.scope = 'chat' AND i.project_id = ?
              AND i.input_mode = 'queued' AND i.input_status = 'pending' AND i.edit_hold = 0
              AND `+scopedChatTaskPredicate(ctx, "i.project_id", "i.chat_owner_user_id", true), inputID, task.ProjectID))
		if err == sql.ErrNoRows {
			return persistence.ErrInputNotPending
		}
		if err != nil {
			return fmt.Errorf("loading queued chat input before claim: %w", err)
		}
		if err := checkQueueClaimGuard(ctx, tx, promoted); err != nil {
			return err
		}
		exec.PromptSent = promoted.Content
		task.Prompt = promoted.Content
		var maxOrder sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(display_order) FROM tasks WHERE project_id = ? AND category = ?`, task.ProjectID, task.Category).Scan(&maxOrder); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("getting max display_order: %w", err)
		}
		displayOrder := 0
		if maxOrder.Valid {
			displayOrder = int(maxOrder.Int64) + 1
		}
		if err := task.NormalizeGitSettings(); err != nil {
			return err
		}
		autoMerge := 0
		if task.AutoMerge {
			autoMerge = 1
		}
		autoMergeOnGoalAchieved := 0
		if task.AutoMergeOnGoalAchieved {
			autoMergeOnGoalAchieved = 1
		}
		if err := tx.QueryRowContext(ctx, `
				INSERT INTO tasks (id, project_id, title, category, priority, status, prompt, agent_id, agent_definition_id, tag, display_order, parent_task_id, chain_config, swarm_role, swarm_status, swarm_config, swarm_sequence, worktree_path, worktree_branch, auto_merge, auto_merge_on_goal_achieved, git_auto_action, git_auto_trigger, merge_target_branch, merge_status, base_branch, base_commit_sha, lineage_depth, created_via, telegram_chat_id)
					VALUES (lower(hex(randomblob(16))), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)			RETURNING id, created_at, updated_at`, task.ProjectID, task.Title, task.Category, task.Priority, task.Status, task.Prompt, task.AgentID, task.AgentDefinitionID, task.Tag, displayOrder, task.ParentTaskID, task.ChainConfig, task.SwarmRole, task.SwarmStatus, defaultThreadTaskJSON(task.SwarmConfig), task.SwarmSequence, task.WorktreePath, task.WorktreeBranch, autoMerge, autoMergeOnGoalAchieved, task.GitAutoAction, task.GitAutoTrigger, task.MergeTargetBranch, task.MergeStatus, task.BaseBranch, task.BaseCommitSHA, task.LineageDepth, task.CreatedVia, task.TelegramChatID).Scan(&task.ID, &task.CreatedAt, &task.UpdatedAt); err != nil {
			return fmt.Errorf("creating queued chat task: %w", err)
		}
		task.DisplayOrder = displayOrder
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET (chat_owner_user_id,chat_org_id)=(SELECT chat_owner_user_id,chat_org_id FROM thread_inputs WHERE id=?) WHERE id=?`, inputID, task.ID); err != nil {
			return err
		}

		if slackContext != nil {
			slackContext.TaskID = task.ID
			if err := r.slackTaskContextRepo.upsertWithExecutor(ctx, tx, slackContext); err != nil {
				return fmt.Errorf("creating queued slack context: %w", err)
			}
		}
		if emailContext != nil {
			emailContext.TaskID = task.ID
			if err := r.emailTaskContextRepo.upsertWithExecutor(ctx, tx, emailContext); err != nil {
				return fmt.Errorf("creating queued email context: %w", err)
			}
		}

		if discordContext != nil {
			discordContext.TaskID = task.ID
			if err := r.discordTaskContextRepo.upsertWithExecutor(ctx, tx, discordContext); err != nil {
				return fmt.Errorf("creating queued discord context: %w", err)
			}
		}
		if promoted.Source == models.TaskOriginX {
			if err := r.xTaskContextRepo.upsertWithExecutor(ctx, tx, &models.XTaskContext{TaskID: task.ID, ProjectID: promoted.ProjectID, ConnectionID: promoted.ConnectionID, AccountID: promoted.XAccountID, ConversationID: promoted.XConversationID, ReplyToTweetID: promoted.XReplyToTweetID, XUserID: promoted.XUserID, Username: promoted.XUsername}); err != nil {
				return fmt.Errorf("creating queued X context: %w", err)
			}
		}

		isFollowup := 0
		if exec.IsFollowup {
			isFollowup = 1
		}
		exec.TaskID = task.ID
		exec.AuthorUserID, exec.AuthorName = promoted.AuthorUserID, promoted.AuthorName
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO executions (id, task_id, agent_config_id, status, prompt_sent, is_followup, author_user_id, author_name)
			VALUES (lower(hex(randomblob(16))), ?, ?, ?, ?, ?, ?, ?)
			RETURNING id, started_at`, exec.TaskID, exec.AgentConfigID, exec.Status, exec.PromptSent, isFollowup, promoted.AuthorUserID, promoted.AuthorName).Scan(&exec.ID, &exec.StartedAt); err != nil {
			return fmt.Errorf("creating queued chat execution: %w", err)
		}
		if err := snapshotPromotedInputIdentity(ctx, tx, promoted, exec.ID); err != nil {
			return err
		}
		if err := copyChannelOrigin(ctx, tx, "execution", exec.ID, "task", task.ID); err != nil {
			return err
		}

		res, err := tx.ExecContext(ctx, `
				UPDATE thread_inputs
				SET input_status = 'applied', run_execution_id = ?, turn_id = ?, applied_at = datetime('now'), updated_at = datetime('now')
				WHERE id = ? AND scope = 'chat' AND project_id = ? AND input_mode = 'queued' AND input_status = 'pending' AND edit_hold = 0`, exec.ID, exec.ID, inputID, task.ProjectID)
		if err != nil {
			return fmt.Errorf("claiming queued chat input: %w", err)
		}
		changed, _ := res.RowsAffected()
		if changed == 0 {
			return persistence.ErrInputNotPending
		}
		return retargetRemainingQueuedInputGuards(ctx, tx, promoted, exec.ID)
	})
	if err == nil {
		*taskOut, *execOut = task, exec
	}
	return err
}

func (r *ThreadInputRepo) EditPending(ctx context.Context, id, content string, tokens ...string) (*models.ThreadInput, error) {
	token := ""
	if len(tokens) > 0 {
		token = tokens[0]
	}
	var updated models.ThreadInput
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var previous, author string
		if err := tx.QueryRowContext(ctx, `SELECT content,author_user_id FROM thread_inputs WHERE id=? AND `+inputWritePredicate(ctx), id).Scan(&previous, &author); err != nil {
			return err
		}
		// Never let an edit impersonate the sender on conversion or promotion.
		if actor, err := steeringActor(ctx); err != nil || actor != "" && actor != author {
			return persistence.ErrProjectDenied
		}
		var err error
		updated, err = scanThreadInput(tx.QueryRowContext(ctx, `
		UPDATE thread_inputs
		SET content = ?, edit_hold = 0, edit_hold_until = NULL, edit_hold_token = '', updated_at = datetime('now')
		WHERE id = ? AND input_status = 'pending' AND ((? = '' AND edit_hold_token = '') OR (edit_hold = 1 AND edit_hold_token = ? AND edit_hold_until > datetime('now')))
			  AND COALESCE(expected_turn_id, '') != id
 AND NOT EXISTS (SELECT 1 FROM thread_input_provider_steering ps WHERE ps.thread_input_id = thread_inputs.id)
 AND NOT (
			    input_mode = 'steering'
			    AND COALESCE(expected_turn_id, '') = ''
			    AND COALESCE(run_execution_id, '') != ''
			    AND EXISTS (SELECT 1 FROM executions WHERE id = thread_inputs.run_execution_id AND status = 'running')
			  )
		RETURNING `+threadInputSelectColumns, content, id, token, token))
		if err != nil {
			return err
		}
		if updated.Source == models.TaskOriginSystemAgent {
			return nil
		}
		return notifyTaskMentions(ctx, r.broadcaster, tx, updated.TaskID, "input:"+updated.ID, content, previous)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, persistence.ErrInputNotPending
	}
	if err != nil {
		return nil, fmt.Errorf("editing thread input: %w", err)
	}
	r.notifySteeringWakeups(updated.RunExecutionID)
	return &updated, nil
}

func (r *ThreadInputRepo) CancelPending(ctx context.Context, id string) (*models.ThreadInput, error) {
	cancelled, err := scanThreadInput(queryRowBoundSQLite(ctx, r.db, `
		UPDATE thread_inputs
		SET input_status = 'cancelled', updated_at = datetime('now')
		WHERE `+inputWritePredicate(ctx)+` AND id = ? AND input_status = 'pending'
			  AND NOT (
			    input_mode = 'steering'
			    AND COALESCE(expected_turn_id, '') = ''
			    AND COALESCE(run_execution_id, '') != ''
			    AND EXISTS (SELECT 1 FROM executions WHERE id = thread_inputs.run_execution_id AND status = 'running')
			  )
		RETURNING `+threadInputSelectColumns, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, persistence.ErrInputNotPending
	}
	if err != nil {
		return nil, fmt.Errorf("cancelling thread input: %w", err)
	}
	return &cancelled, nil
}

func (r *ThreadInputRepo) CancelPendingForTask(ctx context.Context, taskID string) error {
	_, err := execBoundSQLite(ctx, r.db, `
		UPDATE thread_inputs
		SET input_status = 'cancelled', updated_at = datetime('now')
		WHERE `+inputWritePredicate(ctx)+` AND task_id = ? AND input_status = 'pending'
			  AND NOT (
			    input_mode = 'steering'
			    AND COALESCE(expected_turn_id, '') = ''
			    AND COALESCE(run_execution_id, '') != ''
			    AND EXISTS (SELECT 1 FROM executions WHERE id = thread_inputs.run_execution_id AND status = 'running')
			  )`, taskID)
	if err != nil {
		return fmt.Errorf("cancelling task thread inputs: %w", err)
	}
	return nil
}

func (r *ThreadInputRepo) IsAttachmentSessionRetired(ctx context.Context, sessionID string) (bool, error) {
	var retired int
	err := r.db.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM retired_attachment_sessions
			WHERE session_id = ?
		)`, sessionID).Scan(&retired)
	if err != nil {
		return false, fmt.Errorf("checking attachment session retirement: %w", err)
	}
	return retired != 0, nil
}

func (r *ThreadInputRepo) RetireAttachmentSessionIfUnowned(ctx context.Context, sessionID string) (retired bool, err error) {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return false, fmt.Errorf("beginning attachment session retirement: %w", err)
	}
	defer cleanup()

	var referenced int
	if err = tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM thread_inputs
			WHERE attachment_session_id = ?
			  AND attachment_session_id IS NOT NULL
			  AND attachment_session_id <> ''
		)`, sessionID).Scan(&referenced); err != nil {
		return false, fmt.Errorf("checking attachment session ownership before retirement: %w", err)
	}
	if referenced != 0 {
		if err = tx.Commit(); err != nil {
			return false, fmt.Errorf("committing owned attachment session check: %w", err)
		}
		return false, nil
	}
	if _, err = tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO retired_attachment_sessions(session_id) VALUES (?)`, sessionID); err != nil {
		return false, fmt.Errorf("retiring unowned attachment session: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return false, fmt.Errorf("committing attachment session retirement: %w", err)
	}
	return true, nil
}

func (r *ThreadInputRepo) CancelPendingForChat(ctx context.Context, projectID string) error {
	_, err := execBoundSQLite(ctx, r.db, `
		UPDATE thread_inputs
		SET input_status = 'cancelled', updated_at = datetime('now')
		WHERE `+inputWritePredicate(ctx)+` AND scope = 'chat' AND project_id = ? AND input_status = 'pending'
			  AND NOT (
			    input_mode = 'steering'
			    AND COALESCE(expected_turn_id, '') = ''
			    AND COALESCE(run_execution_id, '') != ''
			    AND EXISTS (SELECT 1 FROM executions WHERE id = thread_inputs.run_execution_id AND status = 'running')
			  )`, projectID)
	if err != nil {
		return fmt.Errorf("cancelling chat inputs: %w", err)
	}
	return nil
}

func currentActiveExecutionIDForInput(ctx context.Context, exec sqlExecutor, input *models.ThreadInput) (string, error) {
	if input == nil {
		return "", nil
	}
	var query string
	var args []interface{}
	switch input.Scope {
	case models.ThreadInputScopeTask:
		if input.TaskID == "" {
			return "", nil
		}
		query = `SELECT e.id
			FROM executions e
			JOIN tasks t ON t.id = e.task_id
			WHERE e.task_id = ? AND e.status = 'running'
			  AND t.category IN ('active', 'scheduled', 'page_chat') AND t.status IN ('queued', 'running')
			ORDER BY e.started_at DESC, e.rowid DESC LIMIT 1`
		args = []interface{}{input.TaskID}
	case models.ThreadInputScopeChat:
		if input.ProjectID == "" {
			return "", nil
		}
		query = `SELECT e.id
			FROM executions e
			WHERE e.task_project_id = ? AND e.task_category = 'chat' AND e.status = 'running'
			ORDER BY e.started_at DESC, e.history_order DESC LIMIT 1`
		query = scopeWorkspaceExecutions(ctx, query)
		args = []interface{}{input.ProjectID}
	default:
		return "", nil
	}
	var activeID string
	if err := exec.QueryRowContext(ctx, query, args...).Scan(&activeID); err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", fmt.Errorf("checking current active execution: %w", err)
	}
	return activeID, nil
}

// Check the author in the write itself. Only a missed update needs a read to
// distinguish another user's message from a stale editor or a consumed row.
func (r *ThreadInputRepo) editHoldConflict(ctx context.Context, id, actor string) error {
	var author string
	err := r.db.QueryRowContext(ctx, `SELECT author_user_id FROM thread_inputs WHERE id = ? AND `+inputWritePredicate(ctx), id).Scan(&author)
	if errors.Is(err, sql.ErrNoRows) {
		return persistence.ErrInputNotPending
	}
	if err != nil {
		return err
	}
	if actor != "" && actor != author {
		return persistence.ErrProjectDenied
	}
	return persistence.ErrInputNotPending
}

func (r *ThreadInputRepo) SetEditHold(ctx context.Context, id string, hold bool, tokens ...string) (*models.ThreadInput, error) {
	token := ""
	if len(tokens) > 0 {
		token = tokens[0]
	}
	actor, err := steeringActor(ctx)
	if err != nil {
		return nil, err
	}
	updated, err := scanThreadInput(queryRowBoundSQLite(ctx, r.db, `
		UPDATE thread_inputs
		SET edit_hold = ?, edit_hold_until = CASE WHEN ? THEN datetime('now', '+120 seconds') ELSE NULL END, edit_hold_token = CASE WHEN ? THEN ? ELSE '' END, updated_at = datetime('now')
		WHERE `+inputWritePredicate(ctx)+` AND id = ? AND (? = '' OR author_user_id = ?) AND input_status = 'pending' AND ((? AND (edit_hold = 0 OR edit_hold_until <= datetime('now') OR edit_hold_until IS NULL)) OR (NOT ? AND edit_hold = 1 AND edit_hold_token = ?))
			  AND COALESCE(expected_turn_id, '') != id
 AND NOT EXISTS (SELECT 1 FROM thread_input_provider_steering ps WHERE ps.thread_input_id = thread_inputs.id)
 AND NOT (
			    input_mode = 'steering'
			    AND COALESCE(expected_turn_id, '') = ''
			    AND COALESCE(run_execution_id, '') != ''
			    AND EXISTS (SELECT 1 FROM executions WHERE id = thread_inputs.run_execution_id AND status = 'running')
			  )
		RETURNING `+threadInputSelectColumns, hold, hold, hold, token, id, actor, actor, hold, hold, token))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, r.editHoldConflict(ctx, id, actor)
	}
	if err != nil {
		return nil, fmt.Errorf("editing thread input: %w", err)
	}
	if !hold {
		r.notifySteeringWakeups(updated.RunExecutionID)
	}
	return &updated, nil
}

// RenewEditHold cannot resurrect an expired or released editor.
func (r *ThreadInputRepo) RenewEditHold(ctx context.Context, id string, tokens ...string) error {
	token := ""
	if len(tokens) > 0 {
		token = tokens[0]
	}
	actor, err := steeringActor(ctx)
	if err != nil {
		return err
	}
	res, err := execBoundSQLite(ctx, r.db, `UPDATE thread_inputs SET edit_hold_until = datetime('now', '+120 seconds') WHERE `+inputWritePredicate(ctx)+` AND id = ? AND (? = '' OR author_user_id = ?) AND input_status = 'pending' AND edit_hold = 1 AND edit_hold_until > datetime('now') AND edit_hold_token = ?`, id, actor, actor, token)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return r.editHoldConflict(ctx, id, actor)
	}
	return nil
}

// ReleaseExpiredEditHolds runs independently of the editor and queue consumers.
func (r *ThreadInputRepo) ReleaseExpiredEditHolds(ctx context.Context) ([]models.ThreadInput, error) {
	var inputs []models.ThreadInput
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var err error
		inputs, err = r.listWithExecutor(ctx, tx, `WHERE edit_hold = 1 AND (edit_hold_until IS NULL OR edit_hold_until <= datetime('now'))`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE thread_inputs SET edit_hold = 0, edit_hold_until = NULL, edit_hold_token = '' WHERE `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")+` AND edit_hold = 1 AND (edit_hold_until IS NULL OR edit_hold_until <= datetime('now'))`)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, input := range inputs {
		r.notifySteeringWakeups(input.RunExecutionID)
	}
	return inputs, nil
}

// ListAppliedSteeringByExecution returns accepted user steering for transcript recovery.
// Its ordering describes steering delivery, not positions within assistant output.
func (r *ThreadInputRepo) ListAppliedSteeringByExecution(ctx context.Context, executionID string) ([]models.ThreadInput, error) {
	return r.list(ctx, `WHERE run_execution_id = ? AND input_mode = 'steering' AND input_status = 'applied' ORDER BY applied_at ASC, created_at ASC, rowid ASC`, executionID)
}

// Snapshot the queue's immutable identity in the same transaction as its execution.
func snapshotPromotedInputIdentity(ctx context.Context, tx sqlExecutor, input models.ThreadInput, executionID string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO channel_origins(kind,resource_id,project_id,connection_id,origin) SELECT 'execution',?,project_id,connection_id,origin FROM channel_origins WHERE kind='input' AND resource_id=? AND project_id=?`, executionID, input.ID, input.ProjectID); err != nil {
		return err
	}
	if err := requireInputProvenance(ctx, tx, input.ID); err != nil {
		return err
	}
	if err := copyReviewerInput(ctx, tx, input.ID, executionID); err != nil {
		return err
	}
	if err := promoteSlackInput(ctx, tx, input, executionID); err != nil {
		return err
	}
	goal := input.Source == models.TaskOriginSystemAgent && input.OriginAgent == models.AgentSystemKindGoal
	if _, err := tx.ExecContext(ctx, `INSERT INTO execution_run_identities(execution_id,user_id,goal_id,goal_continuation) VALUES(?,?,?,?)`, executionID, input.AuthorUserID, input.GoalID, goal); err != nil {
		return err
	}
	if err := promoteTelegramInput(ctx, tx, input, executionID); err != nil {
		return err
	}
	if err := promoteDiscordInput(ctx, tx, input, executionID); err != nil {
		return err
	}
	if err := recordManualWebFollowup(ctx, tx, input, executionID); err != nil {
		return err
	}
	return projectAudit(ctx, tx, input.ProjectID, input.AuthorUserID, "execution.run_as", executionID, `{}`)
}

// ClaimQueuedForPageExecution shares atomic queue claiming while keeping the page
// off the task board and bypassing coding-task worker dispatch.
func (r *ThreadInputRepo) ClaimQueuedForPageExecution(ctx context.Context, inputID string, exec *models.Execution) error {
	return r.claimQueuedForTaskExecution(ctx, inputID, exec, nil, false, nil, true)
}
