package sqlite

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// A managed conversation belongs to its task. Its sender is not the author of
// a later instruction. Do not resolve the old account or grant here: both
// may have been revoked since the task was created.
func managedChannelTask(ctx context.Context, q sqlExecutor, taskID string) (bool, error) {
	o, err := readChannelOrigin(ctx, q, "task", taskID)
	if err != nil || o.Assignment <= 0 || o.Sender == "" || o.Principal == "" {
		return false, err
	}
	ref := managedOriginRef(o)
	if ref == "" {
		return false, nil
	}
	var managed bool
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t
		JOIN channel_origins o ON o.kind='task' AND o.resource_id=t.id AND o.project_id=t.project_id
		JOIN channel_connections c ON c.id=o.connection_id AND c.provider=t.created_via
		WHERE t.id=? AND t.project_id=? AND t.created_via=? AND c.id=? AND c.legacy=0 AND c.credential_ref IN (?, 'native:deleted'))`,
		taskID, o.Project, o.Provider, o.ConnectionID, ref).Scan(&managed)
	return managed, err
}

func managedOriginRef(o channel.Origin) string {
	switch {
	case channel.IsBot(o.Provider):
		return "channel_bots"
	case o.Provider == models.TaskOriginEmail && o.EmailVerified:
		return "channel_mailboxes"
	case o.Provider == models.TaskOriginX:
		return "x_grants"
	}
	return ""
}

// A missing execution origin alone is never evidence of a web turn. Record
// this distinction at admission, before the input can be pruned. Retries may
// inherit it only from another recorded web turn on the same task.
func manualWebInput(ctx context.Context, q sqlExecutor, in models.ThreadInput) (bool, error) {
	if !persistence.WebFollowupSource(in.Source, in.OriginAgent) || in.ConnectionID != "" || in.Scope != models.ThreadInputScopeTask || in.TaskID == "" {
		return false, nil
	}
	if _, bound := persistence.FollowupOrigin(ctx); bound {
		return false, nil
	}
	if _, ok := models.SlackIngressIdentityFromContext(ctx); ok {
		return false, nil
	}
	if _, ok := models.DiscordIngressIdentityFromContext(ctx); ok {
		return false, nil
	}
	if _, ok := models.TelegramIngressIdentityFromContext(ctx); ok {
		return false, nil
	}
	if in.RetrySourceExecutionID != "" {
		web, err := savedWebFollowup(ctx, q, in.TaskID, in.RetrySourceExecutionID)
		if err != nil || !web {
			return false, err
		}
	}
	return managedChannelTask(ctx, q, in.TaskID)
}

func recordManualWebFollowup(ctx context.Context, q sqlExecutor, in models.ThreadInput, executionID string) error {
	web, err := manualWebInput(ctx, q, in)
	if err != nil || !web {
		return err
	}
	_, err = q.ExecContext(ctx, `UPDATE execution_run_identities SET manual_web_followup=1
		WHERE execution_id=? AND goal_continuation=0 AND EXISTS(SELECT 1 FROM executions e
		WHERE e.id=execution_id AND e.task_id=? AND e.is_followup=1 AND e.author_user_id=execution_run_identities.user_id)
		AND NOT EXISTS(SELECT 1 FROM channel_origins WHERE kind='execution' AND resource_id=execution_id)`, executionID, in.TaskID)
	return err
}

func savedWebFollowup(ctx context.Context, q sqlExecutor, taskID, executionID string) (bool, error) {
	var web bool
	err := q.QueryRowContext(ctx, `SELECT r.manual_web_followup=1 AND e.is_followup=1 AND r.goal_continuation=0
		AND NOT EXISTS(SELECT 1 FROM channel_origins WHERE kind='execution' AND resource_id=e.id)
		FROM executions e JOIN execution_run_identities r ON r.execution_id=e.id WHERE e.task_id=? AND e.id=?`, taskID, executionID).Scan(&web)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return web, err
}
