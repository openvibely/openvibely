package sqlite

import (
	"context"
	"errors"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Until other organizations are publicly accessible, only default members
// can sign in with a password. Auth-off uses only the bootstrap
// account, which may have no password and cannot delegate while auth is off.
const usableLocalAccount = `u.disabled=0 AND u.password_hash<>'' AND EXISTS
 (SELECT 1 FROM org_memberships WHERE org_id='` + models.DefaultOrgID + `' AND user_id=u.id)`

func (r *OrganizationRepo) InitializeServerAdmin(ctx context.Context, authOff bool) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO server_admin_bootstrap(id) VALUES(1)`)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		// An upgraded installation may have transferred ownership and removed
		// or disabled the original account. Never reinstate its membership.
		res, err = tx.ExecContext(ctx, `UPDATE users SET is_server_admin=1 WHERE id=(
			SELECT u.id FROM users u JOIN org_memberships m ON m.user_id=u.id AND m.org_id=?
			WHERE u.disabled=0 AND (u.id=? OR m.role='owner') AND (u.password_hash<>'' OR ?)
			ORDER BY (u.id=?) DESC,u.created_at,u.id LIMIT 1)`, models.DefaultOrgID, models.BootstrapUserID, authOff, models.BootstrapUserID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errors.New("no active bootstrap account or local owner available for server administration")
		}
		return nil
	})
}

// Called under BEGIN IMMEDIATE for both membership removal and demotion.
func protectLastServerAdmin(ctx context.Context, tx sqlExecutor, id string) error {
	var last bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND is_server_admin=1)
		AND NOT EXISTS(SELECT 1 FROM users u WHERE u.id<>? AND u.is_server_admin=1 AND `+usableLocalAccount+`)`, id, id).Scan(&last)
	if err != nil {
		return err
	}
	if last {
		return persistence.ErrLastServerAdmin
	}
	return nil
}

func (r *OrganizationRepo) SetServerAdmin(ctx context.Context, actor, id string, enabled bool) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if p, ok := models.PrincipalFromContext(ctx); ok && p.UserID != actor {
			return persistence.ErrOrgDenied
		}
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN org_memberships m ON m.user_id=u.id WHERE m.org_id=? AND u.id=? AND u.is_server_admin=1 AND `+usableLocalAccount+`)`, activeOrg(ctx), actor).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return persistence.ErrOrgDenied
		}
		if !enabled {
			if err := protectLastServerAdmin(ctx, tx, id); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE users AS u SET is_server_admin=? WHERE u.id=? AND (NOT ? OR (`+usableLocalAccount+`))`, enabled, id, enabled)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return persistence.ErrNotFound
		}
		return nil
	})
}

// Expose only the account information needed for delegation, including
// inactive admins so their grants can be revoked after membership removal.
func (r *OrganizationRepo) ServerAccounts(ctx context.Context, actor string) ([]models.ServerAccount, error) {
	if p, ok := models.PrincipalFromContext(ctx); ok && p.UserID != actor {
		return nil, persistence.ErrOrgDenied
	}
	rows, err := r.db.QueryContext(ctx, `SELECT u.id,u.username,u.is_server_admin,`+usableLocalAccount+`
		FROM users u WHERE (u.is_server_admin=1 OR (`+usableLocalAccount+`)) AND EXISTS
		(SELECT 1 FROM users a JOIN org_memberships m ON m.user_id=a.id WHERE m.org_id=? AND a.id=? AND a.disabled=0 AND a.is_server_admin=1)
		ORDER BY u.is_server_admin DESC,u.username`, activeOrg(ctx), actor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var accounts []models.ServerAccount
	for rows.Next() {
		var a models.ServerAccount
		if err := rows.Scan(&a.UserID, &a.Username, &a.IsServerAdmin, &a.Usable); err != nil {
			return nil, err
		}
		accounts = append(accounts, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return nil, persistence.ErrOrgDenied
	}
	return accounts, nil
}
