package sqlite

import (
	"context"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// SetConnectionAlert is only called locally by the connection manager. Discard
// delayed callbacks for replaced credentials. X rotates grants independently
// of the connection revision, so use the committed OAuth problem for X.
func (r *AlertRepo) SetConnectionAlert(ctx context.Context, c channel.Connection, source, title, message string, failed bool) (bool, error) {
	// OAuth refresh can also run in an interactive request for this organization.
	if !persistence.ServerMaintenance(ctx) && (!hasOrganizationScope(ctx) || activeOrg(ctx) != c.OwnerID) {
		return false, persistence.ErrProjectDenied
	}
	current := `SELECT id FROM channel_connections WHERE id=? AND org_id=? AND owner_kind='organization' AND provider=? AND enabled AND credential_ref<>'native:deleted'`
	args := []any{c.ID, c.OwnerID, c.Provider}
	if c.Provider == "x" {
		current += ` AND EXISTS(SELECT 1 FROM x_grants WHERE connection=channel_connections.id AND (problem='reauthorize')=?)`
		args = append(args, failed)
	} else {
		current += ` AND revision=?`
		args = append(args, c.Revision)
	}
	query := `DELETE FROM organization_alerts WHERE connection_id IN (` + current + `)`
	if failed {
		query = `INSERT INTO organization_alerts(connection_id,source,title,message) SELECT id,?,?,? FROM (` + current + `) WHERE true ON CONFLICT(connection_id) DO NOTHING`
		args = append([]any{source, title, message}, args...)
	}
	result, err := r.db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}

// Resolve both organization membership and project grants from current rows.
// EXISTS prevents duplicate alerts when several projects use the same account.
func organizationAlertAudience(ctx context.Context, project string) string {
	user := notificationUser(ctx)
	if user == "" {
		return "0"
	}
	projects := aggregateProjectPredicate(ctx, "ca.project_id", project, false)
	if !models.IsAggregateProject(project) {
		projects += ` AND ca.project_id=` + textLiteral(project)
	}
	return `EXISTS(SELECT 1 FROM channel_connections c JOIN org_memberships om ON om.org_id=c.org_id
 JOIN users u ON u.id=om.user_id AND u.disabled=0
 WHERE c.id=oa.connection_id AND c.org_id=` + textLiteral(activeOrg(ctx)) + ` AND om.user_id=` + user + `
 AND (om.role IN ('owner','admin') OR EXISTS(SELECT 1 FROM channel_assignments ca
 WHERE ca.connection_id=c.id AND ca.active AND ` + projects + `)))`
}

// Combine before filtering, sorting and pagination. Project mutations and
// automation inboxes continue to operate solely on the project alerts table.
func alertReadFrom(ctx context.Context, project string, filter models.AlertListFilter) string {
	from := ` FROM alerts WHERE ` + analyticsProjectPredicate(ctx, "project_id", project)
	user := notificationUser(ctx)
	if user == "" || filter.ImplementationInboxOnly || len(filter.AutomationInboxBindings) > 0 {
		return from
	}
	return ` FROM (SELECT id,project_id,scope,task_id,execution_id,source_task_id,type,severity,title,message,body,source,
 metadata_json,idempotency_key,decision_state,decided_at,processing_state,claimant,claimed_at,claim_expires_at,
 implementation_task_id,processing_error,is_read,created_at,updated_at,publication_json,implementation_task_was_linked` + from + `
 UNION ALL SELECT oa.id,'','organization',NULL,NULL,NULL,'custom','warning',oa.title,oa.message,oa.message,oa.source,
 '{}',oa.source||':'||oa.connection_id,'not_required',NULL,'not_applicable',NULL,NULL,NULL,NULL,'',
 EXISTS(SELECT 1 FROM organization_alert_reads rd WHERE rd.alert_id=oa.id AND rd.user_id=` + user + `),
 oa.created_at,oa.created_at,NULL,0 FROM organization_alerts oa WHERE ` + organizationAlertAudience(ctx, project) + `) AS alerts WHERE 1=1`
}
