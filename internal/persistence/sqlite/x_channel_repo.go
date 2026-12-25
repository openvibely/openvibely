package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type XAuthRepo struct {
	db       *sql.DB
	channels *ChannelStore
}

func (r *XAuthRepo) ListByProject(ctx context.Context, projectID string) ([]models.XAuthorizedUser, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, project_id, x_user_id, username, added_at, application_user_id, verified_by FROM x_authorized_users WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+` ORDER BY username, x_user_id`, strings.TrimSpace(projectID))
	if err != nil {
		return nil, fmt.Errorf("list X authorized users: %w", err)
	}
	defer rows.Close()
	var users []models.XAuthorizedUser
	for rows.Next() {
		var u models.XAuthorizedUser
		if err := rows.Scan(&u.ID, &u.ProjectID, &u.XUserID, &u.Username, &u.AddedAt, &u.ApplicationUserID, &u.VerifiedBy); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

func (r *XAuthRepo) IsAuthorized(ctx context.Context, projectID, userID string) (bool, error) {
	var found int
	err := r.db.QueryRowContext(ctx, `SELECT 1 FROM x_authorized_users WHERE project_id = ? AND x_user_id = ? LIMIT 1`, strings.TrimSpace(projectID), strings.TrimSpace(userID)).Scan(&found)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func (r *XAuthRepo) ResolveApplicationUser(ctx context.Context, projectID, externalID string) (string, error) {
	var userID string
	err := r.db.QueryRowContext(ctx, `SELECT application_user_id FROM x_authorized_users WHERE project_id=? AND x_user_id=? AND verified_by<>'' AND application_user_id<>''`, projectID, externalID).Scan(&userID)
	if err == sql.ErrNoRows {
		return "", persistence.ErrProjectDenied
	}
	return userID, err
}

func (r *XAuthRepo) Create(ctx context.Context, u *models.XAuthorizedUser) error {
	if u == nil || strings.TrimSpace(u.ProjectID) == "" || strings.TrimSpace(u.XUserID) == "" {
		return fmt.Errorf("project and X user ID are required")
	}
	u.ID = persistence.NewID()
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		actor, identified := models.PrincipalFromContext(ctx)
		if identified {
			if _, err := orgActor(ctx, tx, actor.UserID); err != nil {
				return err
			}
		}
		if u.ApplicationUserID != "" {
			if !identified {
				return persistence.ErrOrgDenied
			}
			role, err := projectRole(ctx, tx, u.ApplicationUserID, u.ProjectID)
			if err != nil {
				return err
			}
			if role != "editor" && role != "maintainer" && role != "owner" {
				return persistence.ErrProjectDenied
			}
			u.VerifiedBy = actor.UserID
		} else {
			u.VerifiedBy = ""
		}
		err := tx.QueryRowContext(ctx, `INSERT INTO x_authorized_users(id,project_id,x_user_id,username,application_user_id,verified_by) VALUES(?,?,?,?,?,?) RETURNING added_at`, u.ID, strings.TrimSpace(u.ProjectID), strings.TrimSpace(u.XUserID), strings.TrimPrefix(strings.TrimSpace(u.Username), "@"), u.ApplicationUserID, u.VerifiedBy).Scan(&u.AddedAt)
		if err != nil {
			return err
		}
		if identified {
			action := "x.sender_bound"
			if u.ApplicationUserID == "" {
				action = "x.sender_allowed"
			}
			return projectAudit(ctx, tx, u.ProjectID, actor.UserID, action, u.ID, "{}")
		}
		return nil
	})
}

func (r *XAuthRepo) Delete(ctx context.Context, projectID, id string) error {
	return r.channels.withReviewTx(ctx, func(tx sqlExecutor, files *staleFiles) error {
		actor, identified := models.PrincipalFromContext(ctx)
		if identified {
			if _, err := orgActor(ctx, tx, actor.UserID); err != nil {
				return err
			}
		}
		var sender string
		err := tx.QueryRowContext(ctx, `DELETE FROM x_authorized_users WHERE id=? AND project_id=? RETURNING x_user_id`, strings.TrimSpace(id), strings.TrimSpace(projectID)).Scan(&sender)
		if err == sql.ErrNoRows {
			return persistence.ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM channel_verified_members
			WHERE project_id=? AND field='inbound.sender' AND native_id=?
			AND connection_id IN (SELECT id FROM channel_connections WHERE provider='x')`, strings.TrimSpace(projectID), sender); err != nil {
			return err
		}
		if err := files.recheckX(ctx, tx, strings.TrimSpace(projectID), "", 0, 0); err != nil {
			return err
		}
		if identified {
			return projectAudit(ctx, tx, projectID, actor.UserID, "x.sender_removed", id, "{}")
		}
		return nil
	})
}

func (r *XAuthRepo) CountByProject(ctx context.Context, projectID string) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM x_authorized_users WHERE project_id = ?`, strings.TrimSpace(projectID)).Scan(&n)
	return n, err
}

type XUserProjectRepo struct{ db *sql.DB }

func NewXUserProjectRepo(db *sql.DB) *XUserProjectRepo { return &XUserProjectRepo{db: db} }
func (r *XUserProjectRepo) SetUserProject(ctx context.Context, userID, projectID string) error {
	return upsertUserProject(ctx, r.db, "x_user_projects", "x_user_id", strings.TrimSpace(userID), strings.TrimSpace(projectID), "X user project")
}
func (r *XUserProjectRepo) GetUserProject(ctx context.Context, userID string) (string, error) {
	return getUserProject(ctx, r.db, "x_user_projects", "x_user_id", strings.TrimSpace(userID), "X user project")
}

type XTaskContextRepo struct{ db *sql.DB }

func NewXTaskContextRepo(db *sql.DB) *XTaskContextRepo { return &XTaskContextRepo{db: db} }

var xTaskContextLifecycle = taskContextLifecycle[models.XTaskContext]{
	table: "x_task_context", errLabel: "X task context",
	metadataColumns: []string{"project_id", "connection_id", "account_id", "conversation_id", "reply_to_tweet_id", "x_user_id", "username"},
	selectColumns:   "task_id, project_id, connection_id, account_id, conversation_id, reply_to_tweet_id, x_user_id, username, created_at, updated_at",
	values: func(v models.XTaskContext) (string, []any) {
		return v.TaskID, []any{v.ProjectID, v.ConnectionID, v.AccountID, v.ConversationID, v.ReplyToTweetID, v.XUserID, v.Username}
	},
	scan: func(row taskContextScanner) (models.XTaskContext, error) {
		var v models.XTaskContext
		err := row.Scan(&v.TaskID, &v.ProjectID, &v.ConnectionID, &v.AccountID, &v.ConversationID, &v.ReplyToTweetID, &v.XUserID, &v.Username, &v.CreatedAt, &v.UpdatedAt)
		return v, err
	},
}

func (r *XTaskContextRepo) Upsert(ctx context.Context, v *models.XTaskContext) error {
	if v == nil {
		return fmt.Errorf("X task context is nil")
	}
	return withBoundSQLiteConn(ctx, r.db, func(conn *sql.Conn) error { return r.upsertWithExecutor(ctx, conn, v) })
}

// UpsertInTx persists task context using the caller's store transaction.
func (r *XTaskContextRepo) UpsertInTx(ctx context.Context, tx persistence.Tx, v *models.XTaskContext) error {
	exec, err := executorFromTx(tx)
	if err != nil {
		return err
	}
	return r.upsertWithExecutor(ctx, exec, v)
}

func (r *XTaskContextRepo) upsertWithExecutor(ctx context.Context, exec sqlExecutor, v *models.XTaskContext) error {
	if v == nil {
		return fmt.Errorf("X task context is nil")
	}
	return xTaskContextLifecycle.Upsert(ctx, exec, *v)
}
func (r *XTaskContextRepo) GetByTaskID(ctx context.Context, taskID string) (*models.XTaskContext, error) {
	return xTaskContextLifecycle.GetByTaskID(ctx, r.db, taskID)
}
