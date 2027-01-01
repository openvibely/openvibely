package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// requireInputProvenance rechecks saved ingress evidence in the transaction
// consuming an instruction. External reviewer trust is independent of the
// application user who forwarded it, including for legacy anonymous inputs.
func requireInputProvenance(ctx context.Context, tx sqlExecutor, inputID string) error {
	if o, err := readChannelOrigin(ctx, tx, "input", inputID); err != nil {
		return err
	} else if channel.IsBot(o.Provider) && o.Assignment != 0 && managedBotOrigin(ctx, tx, o) {
		var valid bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM thread_inputs WHERE id=? AND project_id=? AND channel_connection_id=? AND (source=? OR retry_source_execution_id<>'') AND author_user_id=?)`, inputID, o.Project, o.ConnectionID, o.Provider, o.Principal).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return persistence.ErrProjectDenied
		}
		if err := requireBotDelegation(ctx, tx, o); err != nil {
			return err
		}
	}
	if err := requireEmailInput(ctx, tx, inputID); err != nil {
		return err
	}
	if _, _, err := telegramInputContext(ctx, tx, inputID); err != nil {
		return err
	}
	if _, _, err := discordInputContext(ctx, tx, inputID); err != nil {
		return err
	}
	if models.RequiredReviewerIdentity(ctx) {
		var missing bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM github_reviewer_input_provenance p WHERE p.input_id=? AND NOT EXISTS(SELECT 1 FROM github_reviewer_input_identities i LEFT JOIN github_authorized_actors a ON a.id=i.actor_id WHERE i.input_id=p.input_id AND (lower(a.github_login)=p.reviewer_login OR i.actor_id='@'||p.reviewer_login)))`, inputID).Scan(&missing)
		if err != nil {
			return err
		}
		if missing {
			return persistence.ErrProjectDenied
		}
	}

	if err := requireReviewerIdentities(ctx, tx, inputID, false); err != nil {
		return err
	}
	if err := requireSlackInput(ctx, tx, inputID); err != nil {
		return err
	}
	return requireGitHubSenders(ctx, tx, inputID, false)
}

// copyReviewerInput records all reviewers consumed by the execution independently
// of queue and PR retention. Call only within the consuming transaction.
func copyReviewerInput(ctx context.Context, tx sqlExecutor, inputID, executionID string) error {
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO github_reviewer_execution_identities(execution_id,project_id,actor_id,host,external_user_id,application_user_id) SELECT ?,project_id,actor_id,host,external_user_id,application_user_id FROM github_reviewer_input_identities WHERE input_id=?`, executionID, inputID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO github_reviewer_execution_provenance(execution_id,reviewer_login,host,external_user_id)
 SELECT ?,reviewer_login,host,external_user_id FROM github_reviewer_input_provenance WHERE input_id=?`, executionID, inputID)
	return err
}

func requireReviewerExecution(ctx context.Context, tx sqlExecutor, executionID string) error {
	if models.RequiredReviewerIdentity(ctx) {
		var missing bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM github_reviewer_execution_provenance p WHERE p.execution_id=? AND NOT EXISTS(SELECT 1 FROM github_reviewer_execution_identities i LEFT JOIN github_authorized_actors a ON a.id=i.actor_id WHERE i.execution_id=p.execution_id AND (lower(a.github_login)=p.reviewer_login OR i.actor_id='@'||p.reviewer_login)))`, executionID).Scan(&missing)
		if err != nil {
			return err
		}
		if missing {
			return persistence.ErrProjectDenied
		}
	}

	if err := requireReviewerIdentities(ctx, tx, executionID, true); err != nil {
		return err
	}
	return requireGitHubSenders(ctx, tx, executionID, true)
}

func requireGitHubSenders(ctx context.Context, tx sqlExecutor, id string, execution bool) error {
	query := `SELECT i.project_id,p.reviewer_login,p.host,p.external_user_id FROM github_reviewer_input_provenance p JOIN thread_inputs i ON i.id=p.input_id WHERE p.input_id=?`
	if execution {
		query = `SELECT t.project_id,p.reviewer_login,p.host,p.external_user_id FROM github_reviewer_execution_provenance p JOIN executions e ON e.id=p.execution_id JOIN tasks t ON t.id=e.task_id WHERE p.execution_id=?`
	}
	rows, err := tx.QueryContext(ctx, query, id)
	if err != nil {
		return err
	}
	var project string
	type reviewer struct {
		login, host string
		userID      sql.NullInt64
	}
	var reviewers []reviewer
	for rows.Next() {
		var r reviewer
		if err := rows.Scan(&project, &r.login, &r.host, &r.userID); err != nil {
			rows.Close()
			return err
		}
		reviewers = append(reviewers, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range reviewers {
		sender, ok, err := githubSender(ctx, tx, project, r.login)
		if err != nil {
			return err
		}
		// Pre-upgrade rows have no recorded ID. Their existing Run as checks
		// still apply. A missing ID on new feedback is stored as zero.
		if !ok || r.userID.Valid && !matchesGitHubAccount(sender, r.host, r.userID.Int64) {
			return persistence.ErrProjectDenied
		}
	}
	return nil
}

// Check both queue promotion and steering against the original delegation.
func requireEmailInput(ctx context.Context, tx sqlExecutor, id string) error {
	var raw []byte
	var author, sender string
	err := tx.QueryRowContext(ctx, `SELECT o.origin,i.author_user_id,COALESCE(i.email_from,'') FROM thread_inputs i
 LEFT JOIN channel_origins o ON o.kind='input' AND o.resource_id=i.id AND o.project_id=i.project_id AND o.connection_id=i.channel_connection_id
 WHERE i.id=? AND i.source='email' AND i.channel_connection_id<>''`, id).Scan(&raw, &author, &sender)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var o channel.Origin
	if json.Unmarshal(raw, &o) != nil || o.Provider != "email" || o.Sender != sender {
		return persistence.ErrProjectDenied
	}
	if !o.EmailVerified {
		if models.RequiredReviewerIdentity(ctx) {
			return persistence.ErrProjectDenied
		}
		return nil
	}
	if o.Principal != author {
		return persistence.ErrProjectDenied
	}
	if _, err := checkChannelAction(ctx, tx, channel.Action{Origin: o, Operation: "ingest", Kind: "email", Target: o.Sender}); err != nil {
		return persistence.ErrProjectDenied
	}
	return nil
}
