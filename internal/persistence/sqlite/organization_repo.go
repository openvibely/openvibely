package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type OrganizationRepo struct{ db *sql.DB }

var _ persistence.OrganizationStore = (*OrganizationRepo)(nil)

func NewOrganizationRepo(db *sql.DB) *OrganizationRepo { return &OrganizationRepo{db: db} }

func (r *OrganizationRepo) Bootstrap(ctx context.Context, username, hash string) error {
	if username == "" || hash == "" {
		return nil
	}
	_, err := execBoundSQLite(ctx, r.db, `UPDATE users SET username=?,display_name=?,password_hash=? WHERE id=? AND password_hash=''`, username, username, hash, models.BootstrapUserID)
	return err
}

// CanDisableAuthentication checks the whole installation before startup.
// The membership primary key allows at most one row per organization and user.
func (r *OrganizationRepo) CanDisableAuthentication(ctx context.Context) (bool, error) {
	var allowed bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM organizations WHERE id=?)
 AND NOT EXISTS (
   SELECT 1 FROM organizations o
   LEFT JOIN org_memberships m ON m.org_id=o.id
   LEFT JOIN users u ON u.id=m.user_id
   WHERE u.id IS NULL OR u.id<>? OR u.disabled<>0 OR m.role<>'owner'
 )`, models.DefaultOrgID, models.BootstrapUserID).Scan(&allowed)
	return allowed, err
}

// Only trusted principals select an organization. Startup, legacy jobs and
// unauthenticated sign-in retain the original installation's organization.
func activeOrg(ctx context.Context) string {
	if p, ok := models.PrincipalFromContext(ctx); ok && p.OrgID != "" {
		return p.OrgID
	}
	if org, ok := persistence.MaintenanceOrg(ctx); ok {
		return org
	}
	return models.DefaultOrgID
}

// Keep authorization and the subsequent read on the same SQLite snapshot.
// The caller releases the snapshot with Rollback.
func (r *OrganizationRepo) beginOrgRead(ctx context.Context, admin bool) (*sql.Tx, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	// Internal callers and the public bootstrap invitation page have no principal.
	if p, ok := models.PrincipalFromContext(ctx); ok {
		if admin {
			_, err = orgAdminRole(ctx, tx, p.UserID)
		} else {
			_, err = memberRole(ctx, tx, p.UserID)
		}
		if err != nil {
			tx.Rollback()
			return nil, err
		}
	}
	return tx, nil
}

func (r *OrganizationRepo) Organization(ctx context.Context) (*models.Organization, error) {
	tx, err := r.beginOrgRead(ctx, false)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	o := &models.Organization{}
	err = tx.QueryRowContext(ctx, `SELECT id,name FROM organizations WHERE id=?`, activeOrg(ctx)).Scan(&o.ID, &o.Name)
	return o, err
}

const userColumns = `u.id,m.org_id,u.username,u.display_name,m.role,u.password_hash,u.disabled,u.is_server_admin`
const membershipJoin = ` FROM users u JOIN org_memberships m ON m.user_id=u.id `
const orgUserSelect = `SELECT ` + userColumns + membershipJoin

func scanOrgUser(row interface{ Scan(...any) error }) (*models.OrgUser, error) {
	u := &models.OrgUser{}
	err := row.Scan(&u.UserID, &u.OrgID, &u.Username, &u.DisplayName, &u.Role, &u.PasswordHash, &u.Disabled, &u.IsServerAdmin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}
func (r *OrganizationRepo) UserByID(ctx context.Context, id string) (*models.OrgUser, error) {
	return scanOrgUser(r.db.QueryRowContext(ctx, orgUserSelect+`WHERE m.org_id=? AND u.id=?`, activeOrg(ctx), id))
}
func (r *OrganizationRepo) UserByUsername(ctx context.Context, name string) (*models.Account, error) {
	// Credentials belong to the account, including when it has no memberships.
	u := &models.Account{}
	err := r.db.QueryRowContext(ctx, `SELECT id,username,display_name,password_hash,disabled,is_server_admin FROM users WHERE username=? COLLATE NOCASE`, name).Scan(&u.UserID, &u.Username, &u.DisplayName, &u.PasswordHash, &u.Disabled, &u.IsServerAdmin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}
func (r *OrganizationRepo) Members(ctx context.Context) ([]models.OrgUser, error) {
	tx, err := r.beginOrgRead(ctx, false)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, orgUserSelect+`WHERE m.org_id=? ORDER BY u.username`, activeOrg(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.OrgUser{}
	for rows.Next() {
		u, err := scanOrgUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// MemberPhotos exposes only the profile pictures of the active organization's members.
func (r *OrganizationRepo) MemberPhotos(ctx context.Context) (map[string]string, error) {
	tx, err := r.beginOrgRead(ctx, false)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT p.user_id,p.value FROM org_memberships m
 JOIN user_preferences p ON p.user_id=m.user_id WHERE m.org_id=? AND p.key=? AND p.value<>''`, activeOrg(ctx), persistence.ProfilePhotoKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	photos := make(map[string]string)
	for rows.Next() {
		var id, photo string
		if err := rows.Scan(&id, &photo); err != nil {
			return nil, err
		}
		photos[id] = photo
	}
	return photos, rows.Err()
}

func memberRole(ctx context.Context, tx sqlExecutor, id string) (string, error) {
	return membershipRole(ctx, tx, activeOrg(ctx), id)
}

func membershipRole(ctx context.Context, tx sqlExecutor, org, id string) (string, error) {
	var role string
	err := tx.QueryRowContext(ctx, `SELECT m.role FROM org_memberships m JOIN users u ON u.id=m.user_id WHERE m.org_id=? AND u.id=? AND u.disabled=0`, org, id).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", persistence.ErrOrgDenied
	}
	if err != nil {
		return "", err
	}
	return role, nil
}
func orgActor(ctx context.Context, tx sqlExecutor, id string) (string, error) {
	if p, ok := models.PrincipalFromContext(ctx); ok && p.UserID != id {
		return "", persistence.ErrOrgDenied
	}
	return orgAdminRole(ctx, tx, id)
}

// An invitation issuer or channel installer may differ from the request actor.
func orgAdminRole(ctx context.Context, tx sqlExecutor, id string) (string, error) {
	role, err := memberRole(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if role != "owner" && role != "admin" {
		return "", persistence.ErrOrgDenied
	}
	return role, nil
}
func (r *OrganizationRepo) RenameOrganization(ctx context.Context, actor, name string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if _, err := orgActor(ctx, tx, actor); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE organizations SET name=? WHERE id=?`, name, activeOrg(ctx))
		return err
	})
}

// Compare only edited fields so independent changes can be saved together.
func (r *OrganizationRepo) SaveOrganizationSettings(ctx context.Context, actor, orgID, originalName, name string, roles map[string]persistence.OrgRoleEdit) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		actorRole, err := orgActor(ctx, tx, actor)
		if err != nil {
			return err
		}
		if orgID != activeOrg(ctx) || (len(roles) > 0 && actorRole != "owner") {
			return persistence.ErrOrgDenied
		}
		if name != originalName {
			result, err := tx.ExecContext(ctx, `UPDATE organizations SET name=? WHERE id=? AND name=?`, name, orgID, originalName)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return persistence.ErrOrgConflict
			}
		}
		// Promote first so a change of ownership never leaves the org without an owner.
		for _, promote := range []bool{true, false} {
			for id, edit := range roles {
				if (edit.After == "owner") != promote {
					continue
				}
				if edit.Before == "" {
					return persistence.ErrOrgConflict
				}
				if err := changeOrgMember(ctx, tx, actor, actorRole, id, edit.Before, edit.After, false); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Use the same membership order for a fresh login and a session whose
// selected organization is being removed.
func preferredMembership(ctx context.Context, tx sqlExecutor, userID, exclude string) (string, error) {
	var org string
	err := tx.QueryRowContext(ctx, `SELECT m.org_id FROM org_memberships m
 LEFT JOIN user_preferences p ON p.user_id=m.user_id AND p.key='account.last_org'
 WHERE m.user_id=? AND m.org_id<>? ORDER BY (m.org_id=p.value) DESC,(m.org_id='default') DESC,m.org_id LIMIT 1`, userID, exclude).Scan(&org)
	return org, err
}

func (r *OrganizationRepo) ChangeMember(ctx context.Context, actor, id, role string, remove bool) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		actorRole, err := orgActor(ctx, tx, actor)
		if err != nil {
			return err
		}
		return changeOrgMember(ctx, tx, actor, actorRole, id, "", role, remove)
	})
}
func changeOrgMember(ctx context.Context, tx sqlExecutor, actor, actorRole, id, expected, role string, remove bool) error {
	if !remove && role != "owner" && role != "admin" && role != "member" {
		return persistence.ErrOrgDenied
	}
	var err error
	var old string
	if err := tx.QueryRowContext(ctx, `SELECT role FROM org_memberships WHERE org_id=? AND user_id=?`, activeOrg(ctx), id).Scan(&old); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if expected != "" {
				return persistence.ErrOrgConflict
			}
			return persistence.ErrNotFound
		}
		return err
	}
	if expected != "" && old != expected {
		return persistence.ErrOrgConflict
	}
	if actorRole != "owner" && (old != "member" || (!remove && role != "member")) {
		return persistence.ErrOrgDenied
	}
	if old == "owner" && (remove || role != "owner") {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM org_memberships m JOIN users u ON m.user_id=u.id WHERE m.org_id=? AND m.role='owner' AND u.disabled=0 AND u.id<>?`, activeOrg(ctx), id).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			return persistence.ErrLastOwner
		}
	}
	if remove {
		fallback, lookupErr := preferredMembership(ctx, tx, id, activeOrg(ctx))
		if errors.Is(lookupErr, sql.ErrNoRows) {
			if err := protectLastServerAdmin(ctx, tx, id); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id=?`, id)
		} else if lookupErr != nil {
			return lookupErr
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE user_sessions SET org_id=? WHERE user_id=? AND org_id=?`, fallback, id, activeOrg(ctx))
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM org_memberships WHERE org_id=? AND user_id=?`, activeOrg(ctx), id)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE org_memberships SET role=? WHERE org_id=? AND user_id=?`, role, activeOrg(ctx), id)
	}
	if err != nil {
		return err
	}
	if remove || (old != "member" && role == "member") {
		if err := revokeOrgInbound(ctx, tx, id); err != nil {
			return err
		}
	}
	// Outstanding invitations must not survive removal/demotion of their issuer.
	if remove || (old == "owner" && role == "admin") || (old != "member" && role == "member") {
		if _, err = tx.ExecContext(ctx, `UPDATE org_invitations SET revoked=1 WHERE org_id=? AND created_by=? AND used=0 AND (? OR role='admin')`, activeOrg(ctx), id, remove || role == "member"); err != nil {
			return err
		}
	}
	if remove {
		// Do not restore old project grants if this user later rejoins the org.
		if _, err = tx.ExecContext(ctx, `INSERT INTO project_audit_events(project_id,actor_user_id,action,target_id,details)
				SELECT pm.project_id,?,'project.member.removed_with_org',pm.user_id,json_object('before',pm.role,'after','')
				FROM project_members pm JOIN project_organizations po ON po.project_id=pm.project_id
				WHERE pm.user_id=? AND po.org_id=?`, actor, id, activeOrg(ctx)); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM project_members WHERE user_id=? AND project_id IN (SELECT project_id FROM project_organizations WHERE org_id=?)`, id, activeOrg(ctx)); err != nil {
			return err
		}
	}
	return err
}
func (r *OrganizationRepo) CreateInvitation(ctx context.Context, actor, id, hash, role string, expires int64) error {
	if role != "admin" && role != "member" {
		return persistence.ErrOrgDenied
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		actorRole, err := orgActor(ctx, tx, actor)
		if err != nil {
			return err
		}
		if role == "admin" && actorRole != "owner" {
			return persistence.ErrOrgDenied
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO org_invitations(id,org_id,token_hash,role,created_by,expires_at) VALUES(?,?,?,?,?,?)`, id, activeOrg(ctx), hash, role, actor, expires)
		return err
	})
}
func (r *OrganizationRepo) Invitations(ctx context.Context) ([]models.OrgInvitation, error) {
	tx, err := r.beginOrgRead(ctx, true)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id,role,expires_at,created_by,used,revoked FROM org_invitations WHERE org_id=? ORDER BY expires_at DESC LIMIT 200`, activeOrg(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.OrgInvitation{}
	for rows.Next() {
		var i models.OrgInvitation
		if err := rows.Scan(&i.ID, &i.Role, &i.ExpiresAt, &i.CreatedBy, &i.Used, &i.Revoked); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}
func (r *OrganizationRepo) RevokeInvitation(ctx context.Context, actor, id string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		role, err := orgActor(ctx, tx, actor)
		if err != nil {
			return err
		}
		// Acceptance and revocation share the same write lock. Never mark a used link revoked.
		var used bool
		err = tx.QueryRowContext(ctx, `UPDATE org_invitations SET revoked=CASE WHEN used=0 THEN 1 ELSE revoked END
            WHERE id=? AND org_id=? AND (?='owner' OR created_by=?) RETURNING used`, id, activeOrg(ctx), role, actor).Scan(&used)
		if errors.Is(err, sql.ErrNoRows) {
			return persistence.ErrNotFound
		}
		if used {
			return persistence.ErrInvitationAccepted
		}
		return err
	})
}
func (r *OrganizationRepo) AcceptInvitation(ctx context.Context, hash string, now int64, newUser models.Account, existingID, sessionHash string) (*models.OrgUser, error) {
	var target string
	id := existingID
	if id == "" {
		id = newUser.UserID
	}
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var role, issuer string
		err := tx.QueryRowContext(ctx, `SELECT role,created_by,org_id FROM org_invitations WHERE token_hash=? AND used=0 AND revoked=0 AND expires_at>?`, hash, now).Scan(&role, &issuer, &target)
		if errors.Is(err, sql.ErrNoRows) {
			return persistence.ErrInvitationInvalid
		}
		if err != nil {
			return err
		}
		issuerRole, err := membershipRole(ctx, tx, target, issuer)
		if err != nil || (issuerRole != "admin" && issuerRole != "owner") {
			return persistence.ErrInvitationInvalid
		}
		if role == "admin" && issuerRole != "owner" {
			return persistence.ErrInvitationInvalid
		}
		if existingID == "" {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE username=? COLLATE NOCASE`, newUser.Username).Scan(&exists); err != nil {
				return err
			}
			if exists != 0 {
				return persistence.ErrAccountExists
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,username,display_name,password_hash) VALUES(?,?,?,?)`, id, newUser.Username, newUser.DisplayName, newUser.PasswordHash); err != nil {
				return err
			}
		} else {
			p, signedIn := models.PrincipalFromContext(ctx)
			if signedIn && p.UserID != id {
				return persistence.ErrOrgDenied
			}
			var valid bool
			if sessionHash != "" {
				// Recheck under the write lock so a revoked session cannot rejoin.
				if !signedIn || p.OrgID == "" {
					return persistence.ErrOrgDenied
				}
				err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM user_sessions s
 JOIN org_memberships m ON m.user_id=s.user_id AND m.org_id=COALESCE(NULLIF(?,''),s.org_id)
 JOIN users u ON u.id=s.user_id AND u.disabled=0
 WHERE s.token_hash=? AND s.user_id=? AND m.org_id=? AND s.expires_at>?)`, persistence.TabOrganization(ctx), sessionHash, id, p.OrgID, time.Now().Unix()).Scan(&valid)
			} else {
				err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND disabled=0 AND password_hash<>'' AND password_hash=?)`, id, newUser.PasswordHash).Scan(&valid)
			}
			if err != nil {
				return err
			}
			if !valid {
				return persistence.ErrOrgDenied
			}
		}
		// Joining twice must never change an existing member's role.
		if _, err := tx.ExecContext(ctx, `INSERT INTO org_memberships(org_id,user_id,role) VALUES(?,?,?) ON CONFLICT(org_id,user_id) DO NOTHING`, target, id, role); err != nil {
			return err
		}
		if sessionHash != "" {
			if err := moveSession(ctx, tx, sessionHash, target); err != nil {
				return err
			}
		} else if err := setPreferences(ctx, tx, id, map[string]string{"account.last_org": target}); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE org_invitations SET used=1 WHERE token_hash=? AND org_id=?`, hash, target)
		return err
	})
	if err != nil {
		return nil, err
	}
	joined, err := scanOrgUser(r.db.QueryRowContext(ctx, orgUserSelect+`WHERE m.org_id=? AND u.id=?`, target, id))
	if err == nil && joined == nil {
		return nil, persistence.ErrOrgDenied
	}
	return joined, err
}
func (r *OrganizationRepo) CreateSession(ctx context.Context, hash, id string, expires int64, verifiedHash *string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		// Password login can start in any remaining membership. Internal and
		// hosted sessions always bind to the explicitly trusted scope.
		org := activeOrg(ctx)
		_, scoped := models.PrincipalFromContext(ctx)
		_, maintenance := persistence.MaintenanceOrg(ctx)
		if verifiedHash != nil && !scoped && !maintenance {
			var err error
			org, err = preferredMembership(ctx, tx, id, "")
			if errors.Is(err, sql.ErrNoRows) {
				return persistence.ErrOrgDenied
			}
			if err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO user_sessions(token_hash,user_id,expires_at,org_id) SELECT ?,u.id,?,m.org_id FROM users u JOIN org_memberships m ON m.user_id=u.id WHERE u.id=? AND u.disabled=0 AND m.org_id=? AND (? IS NULL OR u.password_hash=?)`, hash, expires, id, org, verifiedHash, verifiedHash)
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
		_, err = tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE expires_at<=?`, time.Now().Unix())
		return err
	})
}
func (r *OrganizationRepo) SessionUser(ctx context.Context, hash string, now int64) (*models.OrgUser, error) {
	query := `SELECT s.expires_at,` + userColumns + membershipJoin + `JOIN user_sessions s ON s.user_id=u.id AND m.org_id=COALESCE(NULLIF(?,''),s.org_id) WHERE s.token_hash=? AND s.expires_at>? AND u.disabled=0`
	u := &models.OrgUser{}
	err := r.db.QueryRowContext(ctx, query, persistence.TabOrganization(ctx), hash, now).Scan(&u.SessionExpiresAt, &u.UserID, &u.OrgID, &u.Username, &u.DisplayName, &u.Role, &u.PasswordHash, &u.Disabled, &u.IsServerAdmin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}
func (r *OrganizationRepo) ExtendSession(ctx context.Context, hash string, now, expires int64) error {
	_, err := execBoundSQLite(ctx, r.db, `UPDATE user_sessions SET expires_at=? WHERE token_hash=? AND expires_at>? AND expires_at<?`, expires, hash, now, expires)
	return err
}
func (r *OrganizationRepo) RevokeSession(ctx context.Context, hash string) error {
	_, err := execBoundSQLite(ctx, r.db, `DELETE FROM user_sessions WHERE token_hash=?`, hash)
	return err
}
func (r *OrganizationRepo) BindHostedOwner(ctx context.Context, subject, email string) (*models.OrgUser, error) {
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var existing string
		err := tx.QueryRowContext(ctx, `SELECT subject FROM user_identities WHERE provider='hosted_sso' AND user_id=?`, models.BootstrapUserID).Scan(&existing)
		firstBinding := errors.Is(err, sql.ErrNoRows)
		if err == nil {
			if existing != subject {
				return persistence.ErrOrgDenied
			}
		} else {
			if !firstBinding {
				return err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO user_identities(provider,subject,user_id) VALUES('hosted_sso',?,?)`, subject, models.BootstrapUserID); err != nil {
				return err
			}
		}
		// Follow verified email changes unless the user chose a display name.
		_, err = tx.ExecContext(ctx, `UPDATE users SET username=?, display_name=CASE
			WHEN display_name=username OR (? AND username='local' AND display_name='Owner') THEN ?
			ELSE display_name END WHERE id=?`, email, firstBinding, email, models.BootstrapUserID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return r.UserByID(ctx, models.BootstrapUserID)
}
func (r *OrganizationRepo) Preferences(ctx context.Context, id string, keys []string) (map[string]string, error) {
	out := map[string]string{}
	if len(keys) == 0 {
		return out, nil
	}
	if !ownsPreferences(ctx, id) {
		return nil, persistence.ErrOrgDenied
	}
	mapped := map[string]string{}
	args := []any{id}
	for _, key := range keys {
		if strings.HasPrefix(key, "workspace:") {
			return nil, persistence.ErrOrgDenied
		}
		stored := preferenceKey(ctx, key)
		mapped[stored] = key
		args = append(args, stored)
	}
	rows, err := r.db.QueryContext(ctx, `SELECT key,value FROM user_preferences WHERE `+memberOrgSQL(ctx)+` IS NOT NULL AND user_id=? AND key IN (`+strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out[mapped[key]] = value
	}
	return out, rows.Err()
}
func (r *OrganizationRepo) SetPreferences(ctx context.Context, id string, values map[string]string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := checkPreferenceUser(ctx, tx, id, values); err != nil {
			return err
		}
		return setPreferences(ctx, tx, id, values)
	})
}

func setPreferences(ctx context.Context, tx sqlExecutor, id string, values map[string]string) error {
	for key, value := range values {
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_preferences(user_id,key,value) VALUES(?,?,?) ON CONFLICT(user_id,key) DO UPDATE SET value=excluded.value`, id, preferenceKey(ctx, key), value); err != nil {
			return err
		}
	}
	return nil
}

func (r *OrganizationRepo) ComparePreferences(ctx context.Context, userID string, expected, values, guards map[string]string) (bool, error) {
	updated := false
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := checkPreferenceUser(ctx, tx, userID, expected, values, guards); err != nil {
			return err
		}
		for _, group := range []map[string]string{expected, guards} {
			for key, want := range group {
				var got string
				err := tx.QueryRowContext(ctx, `SELECT value FROM user_preferences WHERE user_id=? AND key=?`, userID, preferenceKey(ctx, key)).Scan(&got)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if got != want {
					return nil
				}
			}
		}
		for key, value := range values {
			if _, err := tx.ExecContext(ctx, `INSERT INTO user_preferences(user_id,key,value) VALUES(?,?,?) ON CONFLICT(user_id,key) DO UPDATE SET value=excluded.value`, userID, preferenceKey(ctx, key), value); err != nil {
				return err
			}
		}
		updated = true
		return nil
	})
	return updated, err
}

func (r *OrganizationRepo) UpdateProfile(ctx context.Context, userID, displayName string, photo *string) error {
	if !ownsPreferences(ctx, userID) {
		return persistence.ErrOrgDenied
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		result, err := tx.ExecContext(ctx, `UPDATE users SET display_name=? WHERE id=? AND disabled=0 AND EXISTS (SELECT 1 FROM org_memberships WHERE user_id=users.id AND org_id=?)`, displayName, userID, activeOrg(ctx))
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return persistence.ErrOrgDenied
		}
		if photo == nil {
			return nil
		}
		return setPreferences(ctx, tx, userID, map[string]string{persistence.ProfilePhotoKey: *photo})
	})
}

// Check both the verified password and the session again under the write lock.
func (r *OrganizationRepo) ChangePassword(ctx context.Context, userID, oldHash, newHash, sessionHash string) error {
	if p, ok := models.PrincipalFromContext(ctx); ok && p.UserID != userID {
		return persistence.ErrOrgDenied
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		result, err := tx.ExecContext(ctx, `UPDATE users SET password_hash=? WHERE id=? AND password_hash=? AND disabled=0
 AND EXISTS (SELECT 1 FROM user_sessions s JOIN org_memberships m ON m.user_id=s.user_id AND m.org_id=COALESCE(NULLIF(?,''),s.org_id) WHERE s.user_id=users.id AND m.org_id=? AND s.token_hash=? AND s.expires_at>?)`, newHash, userID, oldHash, persistence.TabOrganization(ctx), activeOrg(ctx), sessionHash, time.Now().Unix())
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return persistence.ErrOrgDenied
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id=? AND token_hash<>?`, userID, sessionHash)
		return err
	})
}

func ownsPreferences(ctx context.Context, id string) bool {
	p, ok := models.PrincipalFromContext(ctx)
	return ok && id != "" && p.UserID == id && p.OrgID != ""
}

func checkPreferenceUser(ctx context.Context, tx sqlExecutor, id string, groups ...map[string]string) error {
	if !ownsPreferences(ctx, id) {
		return persistence.ErrOrgDenied
	}
	// Only preferenceKey may select an organization's private storage namespace.
	for _, group := range groups {
		for key := range group {
			if strings.HasPrefix(key, "workspace:") {
				return persistence.ErrOrgDenied
			}
		}
	}
	_, err := memberRole(ctx, tx, id)
	return err
}

func preferenceKey(ctx context.Context, key string) string {
	switch key {
	case "ui.saved_servers", "ui.workspace_tabs", "ui.pinned_project_ids", "ui.selected_project_id", "ui.project_locations":
		if org := activeOrg(ctx); org != models.DefaultOrgID {
			return "workspace:" + org + ":" + key
		}
	}
	return key
}

// Include organizations whose last provider was removed while the desktop was offline.
func (r *OrganizationRepo) ManagedRemoteOrganizations(ctx context.Context) ([]string, error) {
	if !persistence.ServerMaintenance(ctx) {
		return nil, persistence.ErrOrgDenied
	}
	rows, err := r.db.QueryContext(ctx, `SELECT id FROM organizations ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
