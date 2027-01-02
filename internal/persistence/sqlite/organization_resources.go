package sqlite

import (
	"context"
	"database/sql"
	"encoding/hex"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Use the same literal encoding as the aggregate predicates. This keeps bind
// positions stable across compact projections and compound queries.
func textLiteral(value string) string {
	return "CAST(X'" + hex.EncodeToString([]byte(value)) + "' AS TEXT)"
}

// Server-wide inventory access alone does not identify an organization.
func hasOrganizationScope(ctx context.Context) bool {
	if p, ok := models.PrincipalFromContext(ctx); ok {
		return p.UserID != "" && p.OrgID != ""
	}
	org, ok := persistence.MaintenanceOrg(ctx)
	return ok && org != ""
}

// Inventory access is read-only. Credential refreshes also use this predicate
// because they can run independently of an interactive admin request.
func catalogWriteOrgSQL(ctx context.Context) string {
	if !hasOrganizationScope(ctx) {
		return "NULL"
	}
	return memberOrgSQL(ctx)
}

// Resolve membership inside the statement so a revoked principal matches no
// rows. A scalar subquery with no result also fails NOT NULL on inserts.
func memberOrgSQL(ctx context.Context) string {
	org := textLiteral(activeOrg(ctx))
	p, ok := models.PrincipalFromContext(ctx)
	if !ok {
		return org
	}
	return `(SELECT m.org_id FROM org_memberships m JOIN users u ON u.id=m.user_id AND u.disabled=0 WHERE m.org_id=` + org + ` AND m.user_id=` + textLiteral(p.UserID) + `)`
}

func readOrgSQL(ctx context.Context) string {
	if _, ok := models.PrincipalFromContext(ctx); !ok {
		if org, scoped := persistence.MaintenanceOrg(ctx); !scoped || org == "" {
			return "NULL"
		}
	}
	return memberOrgSQL(ctx)
}

func catalogScope(ctx context.Context) string {
	if persistence.ServerMaintenance(ctx) {
		return ""
	}
	org := readOrgSQL(ctx)
	return `WITH agent_configs AS (SELECT * FROM main.agent_configs WHERE org_id=` + org + `),
 oauth_connections AS (SELECT * FROM main.oauth_connections WHERE org_id=` + org + `),
 provider_connections AS (SELECT * FROM main.provider_connections WHERE org_id=` + org + ` AND config_id IN (SELECT id FROM agent_configs)) `
}
func agentScope(ctx context.Context) string {
	if persistence.ServerMaintenance(ctx) {
		return ""
	}
	return `WITH agents AS (SELECT * FROM main.agents WHERE org_id=` + readOrgSQL(ctx) + ` AND (project_id IS NULL OR project_id='' OR (` + accessibleProjectPredicate(ctx, "project_id", false) + `))) `
}
func requireOwnedModel(ctx context.Context, tx sqlExecutor, id *string) error {
	if id == nil || *id == "" {
		return nil
	}
	var foreign bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_configs WHERE id=? AND org_id IS NOT `+memberOrgSQL(ctx)+`)`, *id).Scan(&foreign); err != nil {
		return err
	}
	if foreign {
		return persistence.ErrProjectDenied
	}
	return nil
}

// Foreign keys with SET NULL would otherwise mutate a different organization's
// records. Reject inconsistent legacy graphs before changing any references.
func checkModelDeletion(ctx context.Context, tx sqlExecutor, id string) error {
	var invalid bool
	err := tx.QueryRowContext(ctx, `WITH owned_tasks AS (
 SELECT t.id FROM tasks t LEFT JOIN project_organizations p ON p.project_id=t.project_id
 WHERE CASE WHEN t.project_id='__all_projects__' THEN t.chat_org_id ELSE p.org_id END = ?1)
 SELECT EXISTS(SELECT 1 FROM agent_configs WHERE id=?2 AND org_id<>?1
 UNION ALL SELECT 1 FROM agents WHERE model=?2 AND org_id<>?1
 UNION ALL SELECT 1 FROM tasks WHERE agent_id=?2 AND id NOT IN (SELECT id FROM owned_tasks)
 UNION ALL SELECT 1 FROM executions WHERE agent_config_id=?2 AND task_id NOT IN (SELECT id FROM owned_tasks)
 UNION ALL SELECT 1 FROM projects WHERE default_agent_config_id=?2 AND id NOT IN (SELECT project_id FROM project_organizations WHERE org_id=?1)
 UNION ALL SELECT 1 FROM provider_connections WHERE config_id=?2 AND org_id<>?1)`, activeOrg(ctx), id).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid {
		return persistence.ErrProjectDenied
	}
	return nil
}

// taskAgentGuard restricts a task's agent to its organization and project.
func taskAgentGuard(ctx context.Context, agentID *string, projectID string) (string, []any) {
	if agentID == nil || *agentID == "" || persistence.ServerMaintenance(ctx) {
		return "", nil
	}
	return `EXISTS (` + agentScope(ctx) + `SELECT 1 FROM agents WHERE id=? AND (project_id IS NULL OR project_id='' OR project_id=?))`, []any{*agentID, projectID}
}

func authorizeTaskWrite(ctx context.Context, db sqlExecutor, t *models.Task, existing bool) error {
	if persistence.ServerMaintenance(ctx) {
		return nil
	}
	p, identified := models.PrincipalFromContext(ctx)
	if !identified {
		org, scoped := persistence.MaintenanceOrg(ctx)
		if !scoped || org == "" {
			return persistence.ErrProjectDenied
		}
		if !existing && t.ProjectID != models.AllProjectsID {
			if err := requireProjectOrg(ctx, db, t.ProjectID, org); err != nil {
				return err
			}
		}
	}
	if existing {
		var found bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND project_id=? AND `+taskWriteOwner(ctx)+`)`, t.ID, t.ProjectID).Scan(&found); err != nil {
			return err
		}
		if !found {
			return persistence.ErrProjectDenied
		}
	}
	if identified {
		role, err := projectRole(ctx, db, p.UserID, t.ProjectID)
		if err != nil {
			return err
		}
		if !canEditProject(role) || (!existing && t.CreatedVia == models.TaskOriginWebhook && role == "editor") {
			return persistence.ErrProjectDenied
		}
	}
	if err := requireOwnedModel(ctx, db, t.AgentID); err != nil {
		return err
	}
	// New tasks enforce the same guard in INSERT ... SELECT.
	if existing {
		guard, args := taskAgentGuard(ctx, t.AgentDefinitionID, t.ProjectID)
		if guard != "" {
			var valid bool
			if err := db.QueryRowContext(ctx, `SELECT `+guard, args...).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return persistence.ErrProjectDenied
			}
		}
	}
	if t.ParentTaskID != nil && *t.ParentTaskID != "" {
		var valid bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND project_id=? AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")+`)`, *t.ParentTaskID, t.ProjectID).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return persistence.ErrProjectDenied
		}
	}
	return nil
}

func projectReadScope(ctx context.Context) string {
	if persistence.ServerMaintenance(ctx) {
		return ""
	}
	return `WITH projects AS (SELECT * FROM main.projects WHERE ` + accessibleProjectPredicate(ctx, "id", false) + `) `
}

func (r *LLMConfigRepo) OAuthOrganizations(ctx context.Context) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, catalogScope(ctx)+`SELECT DISTINCT c.org_id FROM agent_configs c JOIN organizations o ON o.id=c.org_id WHERE c.auth_method='oauth' ORDER BY c.org_id`)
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

// Authorize against the stored parent, never a submitted project hint.
func requireTaskEdit(ctx context.Context, tx sqlExecutor, id string) error {
	if persistence.ServerMaintenance(ctx) {
		return nil
	}
	p, identified := models.PrincipalFromContext(ctx)
	if !identified {
		if org, scoped := persistence.MaintenanceOrg(ctx); !scoped || org == "" {
			return persistence.ErrProjectDenied
		}
	}
	var project string
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=? AND `+taskWriteOwner(ctx), id).Scan(&project); err != nil {
		if err == sql.ErrNoRows {
			return persistence.ErrProjectDenied
		}
		return err
	}
	if !identified {
		// taskWriteOwner checked the maintenance organization.
		return nil
	}
	return requireTaskRunRole(ctx, tx, p.UserID, project)
}

func executionReadScope(ctx context.Context) string {
	if persistence.ServerMaintenance(ctx) {
		return ""
	}
	return `WITH executions AS (SELECT e.rowid,e.* FROM main.executions e WHERE ` + workspaceExecutionPredicate(ctx) + `) `
}

// RequireGitTask binds both the operation and any execution snapshot to the
// same stored task. Re-evaluate the grant on each credential resolution.
func (r *RunIdentityRepo) RequireGitTask(ctx context.Context, task, execution string) error {
	actor, ok := models.PrincipalFromContext(ctx)
	if !ok {
		return persistence.ErrProjectDenied
	}
	if execution != "" {
		// A web turn can have a different author from its channel task. Never
		// resolve a credential under the task sender for that execution.
		var mismatch bool
		if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM execution_run_identities
			WHERE execution_id=? AND manual_web_followup=1 AND user_id<>?)`, execution, actor.UserID).Scan(&mismatch); err != nil {
			return err
		}
		if mismatch {
			return persistence.ErrProjectDenied
		}
		if err := r.CheckExecutionGoal(ctx, execution, task); err != nil {
			return err
		}
	}
	if err := requireTaskEdit(ctx, r.db, task); err != nil {
		return err
	}
	_, err := authorizeExecutionActor(ctx, r.db, task, actor.UserID)
	return err
}

func inputWritePredicate(ctx context.Context) string {
	return workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id") + ` AND (project_id='__all_projects__' OR (` + accessibleProjectPredicate(ctx, "project_id", true) + `))`
}

// Resolve the tenant from a stored project for background operations.
func persistedProjectActorRole(ctx context.Context, tx sqlExecutor, user, project string) (string, error) {
	if _, identified := models.PrincipalFromContext(ctx); !identified {
		if _, scoped := persistence.MaintenanceOrg(ctx); !scoped {
			var org string
			if err := tx.QueryRowContext(ctx, `SELECT org_id FROM project_organizations WHERE project_id=?`, project).Scan(&org); err != nil {
				return "", err
			}
			ctx = persistence.WithMaintenanceOrg(ctx, org)
		}
	}
	return projectRole(ctx, tx, user, project)
}

// A shared selector can carry qualified IDs. Authorize a real task against
// its persisted project role, independently of list filters. Workspace chat
// additionally needs a matching private owner.
func taskWriteOwner(ctx context.Context) string {
	if _, ok := models.PrincipalFromContext(ctx); !ok {
		return scopedChatTaskPredicate(ctx, "project_id", "chat_owner_user_id", true)
	}
	return `(project_id!='__all_projects__' OR ` + workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id") + `)`
}
