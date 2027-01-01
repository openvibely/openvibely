package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type ProjectAccessRepo struct{ db *sql.DB }

func NewProjectAccessRepo(db *sql.DB) *ProjectAccessRepo { return &ProjectAccessRepo{db: db} }

var _ persistence.ProjectAccessStore = (*ProjectAccessRepo)(nil)

func (r *ProjectAccessRepo) Get(ctx context.Context, id string) (*models.ProjectAccess, error) {
	p := &models.ProjectAccess{}
	err := r.db.QueryRowContext(ctx, `SELECT project_id,org_id,owner_user_id,visibility,org_role FROM project_organizations WHERE project_id=? AND `+accessibleProjectPredicate(ctx, "project_id", false), id).Scan(&p.ProjectID, &p.OrgID, &p.OwnerUserID, &p.Visibility, &p.OrgRole)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// Task execution and project automations use the same contributor roles, regardless
// of task origin, Git action or whether the run was requested by a schedule.
func canEditProject(role string) bool {
	return role == "editor" || role == "maintainer" || role == "owner"
}

// projectRole resolves explicit grants only. Organization membership alone grants no access. An org
// admin or project owner has owner authority; departed/disabled users have none.
func projectRole(ctx context.Context, db sqlExecutor, userID, projectID string) (string, error) {
	// The virtual workspace is a collection scope, not a project grant. Its
	// queries and mutations authorize each real project separately.
	if models.IsAggregateProject(projectID) {
		var role string
		err := db.QueryRowContext(ctx, `SELECT CASE WHEN m.role IN ('owner','admin') THEN 'owner' ELSE 'editor' END FROM users u JOIN org_memberships m ON m.user_id=u.id WHERE u.id=? AND u.disabled=0 AND m.org_id=?`, userID, activeOrg(ctx)).Scan(&role)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return role, err
	}
	var rank int
	err := db.QueryRowContext(ctx, `SELECT MAX(
 CASE WHEN m.role IN ('owner','admin') OR p.owner_user_id=u.id THEN 4 ELSE 0 END,
 CASE pm.role WHEN 'maintainer' THEN 3 WHEN 'editor' THEN 2 WHEN 'viewer' THEN 1 ELSE 0 END)
 FROM project_organizations p JOIN org_memberships m ON m.org_id=p.org_id
 JOIN users u ON u.id=m.user_id AND u.disabled=0
 LEFT JOIN project_members pm ON pm.project_id=p.project_id AND pm.user_id=u.id
 WHERE p.project_id=? AND u.id=? AND p.org_id=?`, projectID, userID, activeOrg(ctx)).Scan(&rank)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return []string{"", "viewer", "editor", "maintainer", "owner"}[rank], nil
}

// orgAdminOverride reports whether the user acts on the project only through
// org owner/admin rank, not as its recorded owner.
func orgAdminOverride(ctx context.Context, db sqlExecutor, userID, projectID string) (bool, error) {
	var owner string
	err := db.QueryRowContext(ctx, `SELECT owner_user_id FROM project_organizations WHERE project_id=?`, projectID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && owner != userID, err
}
func (r *ProjectAccessRepo) Role(ctx context.Context, userID, projectID string) (string, error) {
	return projectRole(ctx, r.db, userID, projectID)
}
func (r *ProjectAccessRepo) Members(ctx context.Context, id string) ([]models.ProjectMember, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT pm.user_id,u.username,pm.role FROM project_members pm JOIN users u ON u.id=pm.user_id JOIN org_memberships m ON m.user_id=u.id JOIN project_organizations p ON p.project_id=pm.project_id AND p.org_id=m.org_id WHERE pm.project_id=? AND u.disabled=0 AND `+accessibleProjectPredicate(ctx, "pm.project_id", false)+` ORDER BY u.username`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.ProjectMember{}
	for rows.Next() {
		var m models.ProjectMember
		if err := rows.Scan(&m.UserID, &m.Username, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
func projectAudit(ctx context.Context, db sqlExecutor, projectID, actorID, action, target, details string) error {
	var org any
	if projectID == "" && strings.HasPrefix(action, "usage_reset.") {
		org = activeOrg(ctx)
	}
	_, err := db.ExecContext(ctx, `INSERT INTO project_audit_events(project_id,actor_user_id,action,target_id,details,org_id) VALUES(?,?,?,?,?,?)`, projectID, actorID, action, target, details, org)
	return err
}
func (r *ProjectAccessRepo) Record(ctx context.Context, projectID, actorID, action, target, details string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error { return projectAudit(ctx, tx, projectID, actorID, action, target, details) })
}
func (r *ProjectAccessRepo) Update(ctx context.Context, actor string, p models.ProjectAccess) error {
	if caller, ok := models.PrincipalFromContext(ctx); ok && caller.UserID != actor {
		return persistence.ErrProjectDenied
	}
	if (p.Visibility != "org" && p.Visibility != "private") || (p.OrgRole != "viewer" && p.OrgRole != "editor") {
		return persistence.ErrProjectDenied
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		role, err := projectRole(ctx, tx, actor, p.ProjectID)
		if err != nil {
			return err
		}
		if role != "owner" {
			return persistence.ErrProjectDenied
		}
		old := models.ProjectAccess{ProjectID: p.ProjectID}
		err = tx.QueryRowContext(ctx, `SELECT owner_user_id,org_id,visibility,org_role FROM project_organizations WHERE project_id=?`, p.ProjectID).Scan(&old.OwnerUserID, &old.OrgID, &old.Visibility, &old.OrgRole)
		if err != nil {
			return err
		}
		if p.OwnerUserID != old.OwnerUserID && role != "owner" {
			return persistence.ErrProjectDenied
		}
		var enabled int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users u JOIN org_memberships m ON m.user_id=u.id WHERE u.id=? AND u.disabled=0 AND m.org_id=?`, p.OwnerUserID, old.OrgID).Scan(&enabled); err != nil {
			return err
		}
		if enabled != 1 {
			return persistence.ErrProjectDenied
		}
		_, err = tx.ExecContext(ctx, `UPDATE project_organizations SET owner_user_id=?,visibility=?,org_role=? WHERE project_id=?`, p.OwnerUserID, p.Visibility, p.OrgRole, p.ProjectID)
		if err != nil {
			return err
		}
		if p.OwnerUserID != old.OwnerUserID {
			if err := revokeInboundIfDenied(ctx, tx, p.ProjectID, old.OwnerUserID); err != nil {
				return err
			}
		}
		p.OrgID = old.OrgID
		audit := map[string]any{"before": old, "after": p}
		if p.OwnerUserID != old.OwnerUserID && actor != old.OwnerUserID {
			audit["org_admin_override"] = true
		}
		details, _ := json.Marshal(audit)
		return projectAudit(ctx, tx, p.ProjectID, actor, "project.policy", p.ProjectID, string(details))
	})
}
func (r *ProjectAccessRepo) SetMember(ctx context.Context, actorID, projectID, userID, role string) error {
	return r.SetMembers(ctx, actorID, projectID, map[string]string{userID: role})
}

// SetMembers applies only submitted changes, atomically with their audit entries.
func (r *ProjectAccessRepo) SetMembers(ctx context.Context, actorID, projectID string, roles map[string]string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if caller, ok := models.PrincipalFromContext(ctx); ok && caller.UserID != actorID {
			return persistence.ErrProjectDenied
		}
		for userID, role := range roles {
			if role != "" && role != "viewer" && role != "editor" && role != "maintainer" {
				return persistence.ErrProjectDenied
			}
			if err := setProjectMember(ctx, tx, actorID, projectID, userID, role); err != nil {
				return err
			}
		}
		return nil
	})
}
func setProjectMember(ctx context.Context, tx sqlExecutor, actorID, projectID, userID, role string) error {
	current, err := projectRole(ctx, tx, actorID, projectID)
	if err != nil {
		return err
	}
	if current != "owner" {
		return persistence.ErrProjectDenied
	}
	var enabled int
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users u JOIN org_memberships m ON m.user_id=u.id JOIN project_organizations p ON p.org_id=m.org_id WHERE u.id=? AND u.disabled=0 AND p.project_id=?`, userID, projectID).Scan(&enabled)
	if err != nil {
		return err
	}
	if enabled != 1 {
		return persistence.ErrProjectDenied
	}
	// Capture the explicit grant in the same transaction as its replacement.
	// An empty role means no individual grant, not no effective access.
	previous := ""
	err = tx.QueryRowContext(ctx, `SELECT role FROM project_members WHERE project_id=? AND user_id=?`, projectID, userID).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if role == "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM project_members WHERE project_id=? AND user_id=?`, projectID, userID)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO project_members(project_id,user_id,role) VALUES(?,?,?) ON CONFLICT(project_id,user_id) DO UPDATE SET role=excluded.role`, projectID, userID, role)
	}
	if err != nil {
		return err
	}
	if role == "viewer" || role == "" {
		if err := revokeInboundIfDenied(ctx, tx, projectID, userID); err != nil {
			return err
		}
	}
	details, err := json.Marshal(map[string]string{"before": previous, "after": role})
	if err != nil {
		return err
	}
	return projectAudit(ctx, tx, projectID, actorID, "project.member", userID, string(details))
}

func (r *ProjectAccessRepo) Audit(ctx context.Context, id string) ([]models.ProjectAuditEvent, error) {
	predicate := accessibleProjectPredicate(ctx, "project_id", false)
	if p, ok := models.PrincipalFromContext(ctx); ok && id == "" {
		user := textLiteral(p.UserID)
		predicate = `((org_id IS NULL AND EXISTS(SELECT 1 FROM users WHERE disabled=0 AND is_server_admin=1 AND id=` + user + `)) OR
 (org_id=` + memberOrgSQL(ctx) + ` AND EXISTS(SELECT 1 FROM org_memberships m WHERE m.org_id=project_audit_events.org_id AND m.user_id=` + user + ` AND m.role IN ('owner','admin'))))`
	}
	rows, err := r.db.QueryContext(ctx, `SELECT id,project_id,actor_user_id,action,target_id,details,created_at FROM project_audit_events WHERE project_id=? AND `+predicate+` ORDER BY id DESC LIMIT 200`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.ProjectAuditEvent{}
	for rows.Next() {
		var e models.ProjectAuditEvent
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.ActorUserID, &e.Action, &e.TargetID, &e.Details, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// requireProjectMutation runs inside the mutation transaction so a revoked
// membership cannot slip between the outer service check and a database write.
func requireProjectMutation(ctx context.Context, tx sqlExecutor, projectID string, ownerOnly bool) error {
	principal, ok := models.PrincipalFromContext(ctx)
	if !ok {
		if persistence.ServerMaintenance(ctx) {
			return nil
		}
		org, scoped := persistence.MaintenanceOrg(ctx)
		if !scoped || org == "" {
			return persistence.ErrProjectDenied
		}
		return requireProjectOrg(ctx, tx, projectID, org)
	}
	role, err := projectRole(ctx, tx, principal.UserID, projectID)
	if err != nil {
		return err
	}
	if role == "owner" || (!ownerOnly && role == "maintainer") {
		return nil
	}
	return persistence.ErrProjectDenied
}

func requireProjectOrg(ctx context.Context, tx sqlExecutor, projectID, org string) error {
	var owned bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_organizations WHERE project_id=? AND org_id=?)`, projectID, org).Scan(&owned); err != nil {
		return err
	}
	if !owned {
		return persistence.ErrProjectDenied
	}
	return nil
}
