package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func (r *OrganizationRepo) Memberships(ctx context.Context) ([]models.OrganizationMembership, error) {
	p, ok := models.PrincipalFromContext(ctx)
	if !ok {
		return nil, persistence.ErrOrgDenied
	}
	tx, err := r.beginOrgRead(ctx, false)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT o.id,o.name,m.role FROM org_memberships m JOIN organizations o ON o.id=m.org_id WHERE m.user_id=? ORDER BY (o.id=?) DESC,o.name COLLATE NOCASE,o.id`, p.UserID, p.OrgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.OrganizationMembership
	for rows.Next() {
		var m models.OrganizationMembership
		if err := rows.Scan(&m.ID, &m.Name, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (r *OrganizationRepo) InvitationOrganization(ctx context.Context, hash string, now int64) (*models.Organization, error) {
	var org models.Organization
	err := r.db.QueryRowContext(ctx, `SELECT o.id,o.name FROM org_invitations i JOIN organizations o ON o.id=i.org_id WHERE i.token_hash=? AND i.used=0 AND i.revoked=0 AND i.expires_at>?`, hash, now).Scan(&org.ID, &org.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, persistence.ErrInvitationInvalid
	}
	return &org, err
}

func (r *OrganizationRepo) SelectOrganization(ctx context.Context, hash, id, createName string) error {
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || id == "" {
		return persistence.ErrOrgDenied
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if createName != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO organizations(id,name) VALUES(?,?)`, id, createName); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO org_memberships(org_id,user_id,role) VALUES(?,?,'owner')`, id, p.UserID); err != nil {
				return err
			}
		}
		return moveSession(ctx, tx, hash, id)
	})
}

// Compare the source session under the same write lock as creation or joining.
// URL-scoped tabs can select independently of the last visited organization.
// Legacy clients still have to match the session's previous selection.
func moveSession(ctx context.Context, tx sqlExecutor, hash, target string) error {
	p, ok := models.PrincipalFromContext(ctx)
	if !ok {
		return persistence.ErrOrgDenied
	}
	if _, err := memberRole(ctx, tx, p.UserID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE user_sessions SET org_id=? WHERE token_hash=? AND user_id=? AND COALESCE(NULLIF(?,''),org_id)=? AND expires_at>?
 AND EXISTS(SELECT 1 FROM org_memberships WHERE user_id=? AND org_id=?)`, target, hash, p.UserID, persistence.TabOrganization(ctx), p.OrgID, time.Now().Unix(), p.UserID, target)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return persistence.ErrOrgDenied
	}
	return setPreferences(ctx, tx, p.UserID, map[string]string{"account.last_org": target})
}
