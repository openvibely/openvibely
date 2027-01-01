package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type RunIdentityRepo struct{ db *sql.DB }

func NewRunIdentityRepo(db *sql.DB) *RunIdentityRepo { return &RunIdentityRepo{db: db} }

var _ persistence.RunIdentityStore = (*RunIdentityRepo)(nil)

func (r *RunIdentityRepo) TaskUser(ctx context.Context, taskID string) (string, error) {
	var userID string
	err := r.db.QueryRowContext(ctx, `SELECT user_id FROM task_run_identities WHERE task_id=?`, taskID).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err := validateTelegramTaskSnapshot(ctx, r.db, taskID, userID); err != nil {
		return "", err
	}
	if err := requireDiscordTaskProvenance(ctx, r.db, taskID, userID); err != nil {
		return "", err
	}
	if _, _, err := slackTaskContext(ctx, r.db, taskID, userID); err != nil {
		return "", err
	}
	return userID, nil
}

func requireTaskRunRole(ctx context.Context, tx sqlExecutor, userID, projectID string) error {
	role, err := projectRole(ctx, tx, userID, projectID)
	if err != nil {
		return err
	}
	if !canEditProject(role) {
		return persistence.ErrProjectDenied
	}
	return nil
}

func (r *RunIdentityRepo) BindTask(ctx context.Context, taskID string) error {
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || p.UserID == "" {
		return persistence.ErrProjectDenied
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := validateTelegramTaskSnapshot(ctx, tx, taskID, p.UserID); err != nil {
			return err
		}
		if err := requireDiscordTaskProvenance(ctx, tx, taskID, p.UserID); err != nil {
			return err
		}
		if err := authorizeSlackTaskMutation(ctx, tx, taskID); err != nil {
			return err
		}
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return persistence.ErrProjectDenied
			}
			return err
		}
		if err := requireTaskRunRole(ctx, tx, p.UserID, projectID); err != nil {
			return err
		}
		return saveTaskRunIdentity(ctx, tx, projectID, taskID, p.UserID)
	})
}

func saveTaskRunIdentity(ctx context.Context, tx sqlExecutor, projectID, taskID, userID string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_run_identities(task_id,user_id) VALUES(?,?) ON CONFLICT(task_id) DO UPDATE SET user_id=excluded.user_id,updated_at=datetime('now')`, taskID, userID); err != nil {
		return err
	}
	if err := saveSlackTaskProvenance(ctx, tx, taskID); err != nil {
		return err
	}
	return projectAudit(ctx, tx, projectID, userID, "task.run_as", taskID, `{}`)
}

func (r *RunIdentityRepo) ScheduleUser(ctx context.Context, scheduleID string) (string, error) {
	var userID string
	err := r.db.QueryRowContext(ctx, `SELECT user_id FROM schedule_run_identities WHERE schedule_id=?`, scheduleID).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err := slackScheduleContext(ctx, r.db, scheduleID, userID); err != nil {
		return "", err
	}
	if _, err := discordScheduleContext(ctx, r.db, scheduleID, userID); err != nil {
		return "", err
	}
	return userID, nil
}
func (r *RunIdentityRepo) ExecutionUser(ctx context.Context, executionID string) (string, bool, error) {
	var userID string
	err := r.db.QueryRowContext(ctx, `SELECT user_id FROM execution_run_identities WHERE execution_id=?`, executionID).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return userID, err == nil, err
}

func (r *RunIdentityRepo) RequireChannelTaskProvenance(ctx context.Context, taskID string) error {
	var origin, userID string
	err := r.db.QueryRowContext(ctx, `SELECT t.created_via,COALESCE(d.user_id,'') FROM tasks t LEFT JOIN discord_task_provenance d ON d.task_id=t.id WHERE t.id=?`, taskID).Scan(&origin, &userID)
	if errors.Is(err, sql.ErrNoRows) {
		return persistence.ErrProjectDenied
	}
	if err != nil {
		return err
	}
	if check, ok := persistence.FollowupCheckFromContext(ctx); ok {
		managed, err := managedChannelTask(ctx, r.db, taskID)
		if err != nil {
			return err
		}
		if managed {
			if actor, ok := models.PrincipalFromContext(ctx); !ok || actor.UserID == "" {
				return persistence.ErrProjectDenied
			}
			if check.AllowWeb {
				web := check.ExecutionID == "" // preclaim, followed by transactional input authorization
				if !web {
					web, err = savedWebFollowup(ctx, r.db, taskID, check.ExecutionID)
				}
				if err != nil || web {
					return err
				}
			}
			if bound, err := r.managedFollowup(ctx, taskID, check); err != nil || bound {
				return err
			}
		}
	}
	if channel.IsBot(origin) {
		o, err := readChannelOrigin(ctx, r.db, "task", taskID)
		if err != nil {
			return err
		}
		if o.Assignment != 0 && o.Provider == origin && managedBotOrigin(ctx, r.db, o) {
			return requireBotDelegation(ctx, r.db, o)
		}
	}
	if origin == models.TaskOriginEmail {
		o, err := readChannelOrigin(ctx, r.db, "task", taskID)
		if err != nil {
			return err
		}
		return requireEmailDelegation(ctx, r.db, o)
	}
	if origin == models.TaskOriginTelegram {
		return requireTelegramTaskProvenance(ctx, r.db, taskID)
	}
	if origin != models.TaskOriginDiscord {
		return nil
	}
	actor, ok := models.PrincipalFromContext(ctx)
	if userID == "" || !ok || actor.UserID != userID {
		return persistence.ErrProjectDenied
	}
	return requireDiscordTaskProvenance(ctx, r.db, taskID, userID)
}

// Only a managed turn on this task can use its own sender. Initial runs and
// legacy messages still require the original task binding. The queue claim
// and CheckExecutionGoal revalidate live permissions before execution.
func (r *RunIdentityRepo) managedFollowup(ctx context.Context, taskID string, check persistence.FollowupCheck) (bool, error) {
	kind, id := "execution", check.ExecutionID
	if id == "" {
		kind, id = "input", check.InputID
	}
	if id == "" {
		return false, nil
	}
	o, err := readChannelOrigin(ctx, r.db, kind, id)
	if err != nil || o.ConnectionID == "" {
		return false, err
	}
	ref := managedOriginRef(o)
	if ref == "" || o.Assignment <= 0 || o.Sender == "" {
		return false, nil
	}
	actor, _ := models.PrincipalFromContext(ctx)
	if o.Principal != actor.UserID {
		return false, persistence.ErrProjectDenied
	}
	// Check the resource that supplied the origin, never a different input or run.
	var bound bool
	if kind == "execution" {
		err = r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM executions e
   JOIN execution_run_identities r ON r.execution_id=e.id JOIN tasks t ON t.id=e.task_id
   WHERE e.id=? AND e.task_id=? AND t.project_id=? AND e.is_followup=1 AND r.goal_continuation=0 AND r.user_id=?)`,
			id, taskID, o.Project, o.Principal).Scan(&bound)
	} else {
		err = r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM thread_inputs WHERE id=? AND task_id=? AND project_id=?
   AND scope='task_thread' AND input_status='pending' AND input_mode='queued' AND author_user_id=? AND channel_connection_id=?
   AND (source=? OR (source='web' AND retry_source_execution_id<>'')))`,
			id, taskID, o.Project, o.Principal, o.ConnectionID, o.Provider).Scan(&bound)
	}
	if err != nil || !bound {
		return false, err
	}
	var managed bool
	err = r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_connections WHERE id=? AND provider=? AND legacy=0 AND credential_ref=?)`, o.ConnectionID, o.Provider, ref).Scan(&managed)
	if err != nil || !managed {
		return false, err
	}
	switch o.Provider {
	case models.TaskOriginEmail:
		return true, requireEmailDelegation(ctx, r.db, o)
	case models.TaskOriginX:
		return true, requireXDelegation(ctx, r.db, o)
	default:
		return true, requireBotDelegation(ctx, r.db, o)
	}
}

func (r *RunIdentityRepo) CheckExecutionGoal(ctx context.Context, executionID, taskID string) error {
	return checkExecutionGoal(ctx, r.db, executionID, taskID)
}

func checkExecutionGoal(ctx context.Context, tx sqlExecutor, executionID, taskID string) error {
	// Queued continuations retain their goal identity, regardless of goal status.
	// Keep checking ownership and provenance throughout the execution.
	var valid bool
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN e.task_id<>? THEN 0 WHEN e.status<>'queued' OR r.execution_id IS NULL OR r.goal_continuation=0 THEN 1 ELSE EXISTS(
 SELECT 1 FROM task_goals g WHERE g.task_id=? AND g.goal_id=r.goal_id AND g.run_as_user_id=r.user_id AND r.goal_id<>''
 ) END FROM executions e LEFT JOIN execution_run_identities r ON e.id=r.execution_id WHERE e.id=?`, taskID, taskID, executionID).Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) {
		return persistence.ErrProjectDenied
	}
	if err != nil {
		return err
	}
	if !valid {
		return persistence.ErrProjectDenied
	}
	if o, err := readChannelOrigin(ctx, tx, "execution", executionID); err != nil {
		return err
	} else if channel.IsBot(o.Provider) && o.Assignment != 0 && o.Sender != "" && managedBotOrigin(ctx, tx, o) {
		if err := requireBotDelegation(ctx, tx, o); err != nil {
			return err
		}
	} else if o.Provider == models.TaskOriginX && o.Assignment != 0 && o.Sender != "" {
		if err := requireXDelegation(ctx, tx, o); err != nil {
			return err
		}
	} else if o.EmailVerified {
		if err := requireEmailDelegation(ctx, tx, o); err != nil {
			return err
		}
	}
	if err := requireReviewerExecution(ctx, tx, executionID); err != nil {
		return err
	}
	if err := requireDiscordExecution(ctx, tx, executionID); err != nil {
		return err
	}
	if err := requireSlackExecution(ctx, tx, executionID); err != nil {
		return err
	}
	return requireAutomationExecution(ctx, tx, executionID)
}

// RunScope resolves the resource and its organization together. This is local
// recovery machinery and is deliberately absent from the remote store API.
func (r *RunIdentityRepo) RunScope(ctx context.Context, kind, id string) (string, string, error) {
	return resourceScope(ctx, r.db, kind, id)
}
func (r *ProjectAccessRepo) RunScope(ctx context.Context, kind, id string) (string, string, error) {
	return resourceScope(ctx, r.db, kind, id)
}
func resourceScope(ctx context.Context, db sqlExecutor, kind, id string) (string, string, error) {
	var query string
	switch kind {
	case "project":
		query = `SELECT project_id,org_id FROM project_organizations WHERE project_id=?`
	case "task", "input", "execution":
		table := "tasks"
		if kind == "input" {
			table = "thread_inputs"
		}
		query = `SELECT t.project_id,CASE WHEN t.project_id='__all_projects__' THEN t.chat_org_id ELSE p.org_id END FROM ` + table + ` t LEFT JOIN project_organizations p ON p.project_id=t.project_id WHERE t.id=`
		if kind == "execution" {
			query += `(SELECT task_id FROM executions WHERE id=?)`
		} else {
			query += "?"
		}
	case "schedule_task":
		// Schedule admission needs the exact task, even for two tasks in one project.
		query = `SELECT s.task_id,p.org_id FROM schedules s JOIN tasks t ON t.id=s.task_id JOIN project_organizations p ON p.project_id=t.project_id WHERE s.id=?`
	case "webhook":
		query = `SELECT w.project_id,p.org_id FROM webhook_endpoints w JOIN project_organizations p ON p.project_id=w.project_id WHERE w.id=?`
	default:
		return "", "", persistence.ErrProjectDenied
	}
	var project, org string
	err := db.QueryRowContext(ctx, query, id).Scan(&project, &org)
	if errors.Is(err, sql.ErrNoRows) || err == nil && org == "" {
		return "", "", persistence.ErrProjectDenied
	}
	return project, org, err
}

// FinishRevoked records only the terminal state of the already-admitted call.
// Never authorize a general edit, clear another reservation or run Git here.
func (r *RunIdentityRepo) FinishRevoked(ctx context.Context, task, execution string, success bool, message string) error {
	status := "failed"
	if success {
		status = "completed"
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		result, err := tx.ExecContext(ctx, `UPDATE executions SET status=?,error_message=COALESCE(NULLIF(?,''),error_message),
			completed_at=datetime('now') WHERE id=? AND task_id=? AND status='running'`, status, message, execution, task)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tasks SET status=?,category=CASE WHEN category='active' THEN 'completed' ELSE category END,updated_at=datetime('now'),completed_at=datetime('now') WHERE id=? AND status='running' AND NOT EXISTS(SELECT 1 FROM executions WHERE task_id=? AND (history_order>(SELECT history_order FROM executions WHERE id=?) OR status IN ('queued','running')))`, status, task, task, execution)
		return err
	})
}

func requireEmailDelegation(ctx context.Context, q sqlExecutor, o channel.Origin) error {
	actor, ok := models.PrincipalFromContext(ctx)
	if !ok || actor.UserID == "" || o.Provider != "email" || !o.EmailVerified || o.Assignment == 0 || o.Principal != actor.UserID || o.Sender == "" {
		return persistence.ErrProjectDenied
	}
	return requireInboundAccess(ctx, q, o, "email", o.Sender)
}
