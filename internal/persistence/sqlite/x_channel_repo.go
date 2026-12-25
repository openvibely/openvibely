package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type XAuthRepo struct {
	db       *sql.DB
	channels *ChannelStore
}

func NewXAuthRepo(db *sql.DB) *XAuthRepo { return &XAuthRepo{db: db, channels: NewChannelStore(db)} }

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

const xAuthorizedProjectQuery = `SELECT p.id
	FROM x_authorized_users AS au
	JOIN projects AS p ON p.id = au.project_id
	WHERE au.x_user_id = ?
	ORDER BY p.is_default DESC, p.name ASC
	LIMIT 1`

// FirstAuthorizedProject returns the first project that authorizes userID in
// the same order used by the project selector fallback.
func (r *XAuthRepo) FirstAuthorizedProject(ctx context.Context, userID string) (string, error) {
	var projectID string
	err := r.db.QueryRowContext(ctx, xAuthorizedProjectQuery, strings.TrimSpace(userID)).Scan(&projectID)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find first X authorized project: %w", err)
	}
	return projectID, nil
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

var ErrXReceiptLeaseLost = fmt.Errorf("X receipt lease is no longer owned")

type XInboundReceiptRepo struct{ db *sql.DB }

func NewXInboundReceiptRepo(db *sql.DB) *XInboundReceiptRepo { return &XInboundReceiptRepo{db: db} }
func (r *XInboundReceiptRepo) Claim(ctx context.Context, tweetID, projectID string, now time.Time, lease time.Duration) (persistence.XReceiptClaim, error) {
	var status string
	var leaseExpiresAt sql.NullTime
	err := r.db.QueryRowContext(ctx, `SELECT status, lease_expires_at FROM x_inbound_receipts WHERE tweet_id = ?`, tweetID).Scan(&status, &leaseExpiresAt)
	if err != nil && err != sql.ErrNoRows {
		return persistence.XReceiptClaim{}, fmt.Errorf("load X receipt before claim: %w", err)
	}
	if err == nil {
		if status == "completed" {
			return persistence.XReceiptClaim{Result: persistence.XReceiptCompleted}, nil
		}
		if leaseExpiresAt.Valid && leaseExpiresAt.Time.After(now) {
			return persistence.XReceiptClaim{Result: persistence.XReceiptActive}, nil
		}
	}
	token := persistence.NewID()
	row := queryRowBoundSQLite(ctx, r.db, `INSERT INTO x_inbound_receipts(tweet_id, project_id, status, lease_expires_at, lease_token) VALUES(?, ?, 'processing', ?, ?)
		ON CONFLICT(tweet_id) DO UPDATE SET project_id=excluded.project_id, status='processing', lease_expires_at=excluded.lease_expires_at, lease_token=excluded.lease_token, updated_at=datetime('now')
		WHERE x_inbound_receipts.status='processing' AND x_inbound_receipts.lease_expires_at <= ? RETURNING tweet_id`, tweetID, projectID, now.Add(lease).UTC(), token, now.UTC())
	var id string
	err = row.Scan(&id)
	if err == sql.ErrNoRows {
		// A concurrent claimant or completer won after the advisory read.
		err = r.db.QueryRowContext(ctx, `SELECT status FROM x_inbound_receipts WHERE tweet_id = ?`, tweetID).Scan(&status)
		if err != nil {
			return persistence.XReceiptClaim{}, fmt.Errorf("reload X receipt after claim conflict: %w", err)
		}
		if status == "completed" {
			return persistence.XReceiptClaim{Result: persistence.XReceiptCompleted}, nil
		}
		return persistence.XReceiptClaim{Result: persistence.XReceiptActive}, nil
	}
	if err != nil {
		return persistence.XReceiptClaim{}, fmt.Errorf("claim X receipt: %w", err)
	}
	return persistence.XReceiptClaim{Result: persistence.XReceiptClaimed, Token: token}, nil
}

// CompleteWithHandoff commits durable ingress work and receipt completion in one
// immediate transaction. The lease token prevents an expired claimant from
// completing or releasing a receipt reclaimed by a newer worker.
func (r *XInboundReceiptRepo) CompleteWithHandoff(ctx context.Context, tweetID, token string, taskID *string, persist func(persistence.Tx) error) (alreadyHandedOff bool, err error) {
	err = withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var status, currentToken, projectID string
		if err := tx.QueryRowContext(ctx, `SELECT status, lease_token, project_id FROM x_inbound_receipts WHERE tweet_id = ?`, tweetID).Scan(&status, &currentToken, &projectID); err != nil {
			return fmt.Errorf("load X receipt for handoff: %w", err)
		}
		actor, identified := models.PrincipalFromContext(ctx)
		if identified {
			installerID := actor.UserID
			identity, mapped := models.XIngressIdentityFromContext(ctx)
			if mapped {
				if identity.ProjectID != projectID || identity.UserID != actor.UserID {
					return persistence.ErrProjectDenied
				}
				var boundUser string
				if err := tx.QueryRowContext(ctx, `SELECT application_user_id FROM x_authorized_users WHERE project_id=? AND x_user_id=? AND verified_by<>''`, projectID, identity.ExternalUserID).Scan(&boundUser); err != nil {
					return persistence.ErrProjectDenied
				}
				if boundUser == "" || boundUser != actor.UserID {
					return persistence.ErrProjectDenied
				}
				installerID = identity.InstallerUserID
			}
			if _, err := orgAdminRole(ctx, tx, installerID); err != nil {
				return err
			}
			var saved string
			err := tx.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key='x_run_as_user_id'`).Scan(&saved)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if saved == "" {
				saved = models.BootstrapUserID
			}
			if saved != installerID {
				return persistence.ErrOrgDenied
			}
			role, err := projectRole(ctx, tx, actor.UserID, projectID)
			if err != nil {
				return err
			}
			if role != "editor" && role != "maintainer" && role != "owner" {
				return persistence.ErrProjectDenied
			}
		}
		if status == "completed" {
			alreadyHandedOff = true
			return nil
		}
		if token == "" || currentToken != token {
			return ErrXReceiptLeaseLost
		}
		if persist != nil {
			if err := persist(storeTx(tx)); err != nil {
				return err
			}
		}
		resolvedTaskID := ""
		if taskID != nil {
			resolvedTaskID = *taskID
		}
		res, err := tx.ExecContext(ctx, `UPDATE x_inbound_receipts SET status='completed', lease_expires_at=NULL, lease_token='', task_id=NULLIF(?, ''), updated_at=datetime('now') WHERE tweet_id=? AND status='processing' AND lease_token=?`, resolvedTaskID, tweetID, token)
		if err != nil {
			return err
		}
		changed, _ := res.RowsAffected()
		if changed != 1 {
			return ErrXReceiptLeaseLost
		}
		if identified {
			return projectAudit(ctx, tx, projectID, actor.UserID, "x.message_handed_off", tweetID, "{}")
		}
		return nil
	})
	return alreadyHandedOff, err
}

func (r *XInboundReceiptRepo) Release(ctx context.Context, tweetID, token string) error {
	_, err := execBoundSQLite(ctx, r.db, `DELETE FROM x_inbound_receipts WHERE tweet_id=? AND status='processing' AND lease_token=?`, tweetID, token)
	return err
}
