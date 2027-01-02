package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type AlertRepo struct {
	db             *sql.DB
	automationRepo *AutomationRepo
}

func NewAlertRepo(db *sql.DB) *AlertRepo { return &AlertRepo{db: db} }

func (r *AlertRepo) SetAutomationRepo(repo *AutomationRepo) { r.automationRepo = repo }

const alertPageColumn = `, CASE WHEN alerts.source='task_mention' THEN
 COALESCE((SELECT instance_id FROM page_conversations WHERE task_id=alerts.task_id AND project_id=alerts.project_id AND kind='plugin'),'') ELSE '' END`

const alertSelectColumns = `id, project_id, scope, task_id, execution_id, source_task_id, type, severity,
	title, message, body, source, metadata_json, COALESCE(idempotency_key, ''), decision_state, decided_at,
	processing_state, COALESCE(claimant, ''), claimed_at, claim_expires_at, implementation_task_id,
	processing_error, is_read, created_at, updated_at, publication_json` + alertPageColumn

const alertSummarySelectColumns = `id, project_id, scope, task_id, execution_id, source_task_id, type, severity,
	title, message, source, COALESCE(idempotency_key, ''), decision_state, decided_at,
	processing_state, COALESCE(claimant, ''), claimed_at, claim_expires_at, implementation_task_id,
	processing_error, is_read, created_at, updated_at, publication_json IS NOT NULL`

type rowScanner interface {
	Scan(dest ...any) error
}

// SQLite can return nullable DATETIME columns as text when the other
// side of a compound SELECT supplies a literal NULL.
type optionalAlertTime struct{ dest **time.Time }

func (t optionalAlertTime) Scan(value any) error {
	switch v := value.(type) {
	case nil:
		*t.dest = nil
	case time.Time:
		*t.dest = &v
	case string:
		parsed, err := parseRuntimeCardTime(v)
		if err != nil {
			return err
		}
		*t.dest = &parsed
	default:
		return fmt.Errorf("unexpected alert timestamp type %T", value)
	}
	return nil
}

func scanAlert(row rowScanner) (*models.Alert, error) {
	var a models.Alert
	var metadata string
	var publication sql.NullString
	if err := row.Scan(&a.ID, &a.ProjectID, &a.Scope, &a.TaskID, &a.ExecutionID, &a.SourceTaskID,
		&a.Type, &a.Severity, &a.Title, &a.Message, &a.Body, &a.Source, &metadata, &a.IdempotencyKey,
		&a.DecisionState, optionalAlertTime{&a.DecidedAt}, &a.ProcessingState, &a.Claimant, optionalAlertTime{&a.ClaimedAt}, optionalAlertTime{&a.ClaimExpiresAt},
		&a.ImplementationTaskID, &a.ProcessingError, &a.IsRead, &a.CreatedAt, &a.UpdatedAt, &publication, &a.PageInstanceID); err != nil {
		return nil, err
	}
	if publication.Valid {
		if err := json.Unmarshal([]byte(publication.String), &a.Publication); err != nil {
			return nil, err
		}
	}
	a.Metadata = map[string]any{}
	if metadata != "" {
		if err := json.Unmarshal([]byte(metadata), &a.Metadata); err != nil {
			return nil, fmt.Errorf("decoding alert metadata: %w", err)
		}
	}
	return &a, nil
}

func scanAlertSummary(row rowScanner) (*models.AlertSummary, error) {
	var a models.AlertSummary
	if err := row.Scan(&a.ID, &a.ProjectID, &a.Scope, &a.TaskID, &a.ExecutionID, &a.SourceTaskID,
		&a.Type, &a.Severity, &a.Title, &a.Message, &a.Source, &a.IdempotencyKey,
		&a.DecisionState, optionalAlertTime{&a.DecidedAt}, &a.ProcessingState, &a.Claimant, optionalAlertTime{&a.ClaimedAt}, optionalAlertTime{&a.ClaimExpiresAt},
		&a.ImplementationTaskID, &a.ProcessingError, &a.IsRead, &a.CreatedAt, &a.UpdatedAt, &a.IsPublication, &a.PageInstanceID); err != nil {
		return nil, err
	}
	return &a, nil
}

func normalizeAlert(a *models.Alert) error {
	if strings.TrimSpace(a.ProjectID) == "" {
		return errors.New("alert project_id is required")
	}
	if strings.TrimSpace(a.Title) == "" {
		return errors.New("alert title is required")
	}
	if a.Scope == "" {
		a.Scope = models.AlertScopeProject
	}
	if a.Severity == "" {
		a.Severity = models.SeverityInfo
	}
	if a.Type == "" {
		a.Type = models.AlertCustom
	}
	if a.Body == "" {
		a.Body = a.Message
	}
	if a.Source == "" {
		a.Source = "operational"
	}
	if a.Metadata == nil {
		a.Metadata = map[string]any{}
	}
	if a.DecisionState == "" {
		a.DecisionState = models.AlertDecisionNotRequired
	}
	if a.ProcessingState == "" {
		if a.DecisionState == models.AlertDecisionPending {
			a.ProcessingState = models.AlertProcessingUnclaimed
		} else {
			a.ProcessingState = models.AlertProcessingNotApplicable
		}
	}
	return nil
}

func (r *AlertRepo) Create(ctx context.Context, a *models.Alert) error {
	created, err := r.CreateIdempotent(ctx, a)
	if err == nil {
		*a = *created
	}
	return err
}

func (r *AlertRepo) CreateIdempotent(ctx context.Context, a *models.Alert) (*models.Alert, error) {
	hasBody := a != nil && strings.TrimSpace(a.Body) != ""
	if err := normalizeAlert(a); err != nil {
		return nil, err
	}
	delete(a.Metadata, models.AlertManualResponseKey)
	hasAutomationContext := a.AutomationContext != nil && r.automationRepo != nil
	var automationContext models.AutomationContext
	if hasAutomationContext {
		automationContext = *a.AutomationContext
	}
	var created *models.Alert
	err := r.withImmediateAlertMutation(ctx, func(conn *sql.Conn) error {
		var allowed bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=? AND `+accessibleProjectPredicate(ctx, "id", true)+`)`, a.ProjectID).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return persistence.ErrProjectDenied
		}
		if a.IsFollowup() {
			if a.SourceTaskID == nil || a.AutomationContext != nil || a.DecisionState != models.AlertDecisionPending || strings.TrimSpace(a.Body) == "" {
				return errors.New("invalid follow-up notification")
			}
			var latest string
			err := conn.QueryRowContext(ctx, `SELECT e.id FROM executions e JOIN tasks t ON e.task_id=t.id WHERE t.id=? AND t.project_id=? AND t.category NOT IN ('chat','scheduled') AND COALESCE(t.created_via,'') NOT LIKE 'automation:%' ORDER BY e.started_at DESC,e.rowid DESC LIMIT 1`, *a.SourceTaskID, a.ProjectID).Scan(&latest)
			if err != nil || (a.ExecutionID != nil && *a.ExecutionID != latest) {
				return errors.New("follow-up requires a current task execution")
			}
			a.ExecutionID = &latest
			a.IdempotencyKey = fmt.Sprintf("%s%x", models.AlertFollowupPrefix, sha256.Sum256([]byte(latest+"\x00"+a.Body)))
		}
		if hasAutomationContext {
			effectiveContext, err := effectiveAlertCreationAutomationContext(ctx, conn, a, automationContext)
			if err != nil {
				return err
			}
			automationContext = effectiveContext
			if err := applyAlertAutomationProvenance(ctx, conn, a, automationContext); err != nil {
				return err
			}
		}
		publication, err := publicationForAlert(ctx, conn, a, automationContext)
		if err != nil {
			return err
		}
		if (publication != nil || a.ManualResponse()) && !hasBody {
			return errors.New("public message body is required")
		}
		metadata, err := json.Marshal(a.Metadata)
		if err != nil {
			return fmt.Errorf("encoding alert metadata: %w", err)
		}
		createdNew := true
		created, err = scanAlert(conn.QueryRowContext(ctx, `INSERT INTO alerts (
			project_id, scope, task_id, execution_id, source_task_id, type, severity, title, message, body,
			source, metadata_json, idempotency_key, decision_state, processing_state,publication_json)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?)
			ON CONFLICT(project_id, idempotency_key) WHERE idempotency_key IS NOT NULL AND idempotency_key <> '' DO NOTHING
			RETURNING `+alertSelectColumns,
			a.ProjectID, a.Scope, a.TaskID, a.ExecutionID, a.SourceTaskID, a.Type, a.Severity, a.Title,
			a.Message, a.Body, a.Source, string(metadata), strings.TrimSpace(a.IdempotencyKey), a.DecisionState, a.ProcessingState, publication))
		if errors.Is(err, sql.ErrNoRows) && strings.TrimSpace(a.IdempotencyKey) != "" {
			createdNew = false
			created, err = scanAlert(conn.QueryRowContext(ctx, `SELECT `+alertSelectColumns+` FROM alerts
				WHERE project_id = ? AND idempotency_key = ?`, a.ProjectID, strings.TrimSpace(a.IdempotencyKey)))
		}
		// An ignored follower alert has neither an inserted row nor a prior delivery.
		if errors.Is(err, sql.ErrNoRows) && a.TaskID != nil && (a.Source == "task_execution" || a.Source == "skill_dependency_approval" || a.Source == "task_subscription") {
			created = a
			return nil
		}
		if err != nil {
			return fmt.Errorf("creating alert: %w", err)
		}
		if hasAutomationContext {
			if !createdNew {
				for _, binding := range automationContext.Bindings {
					var exists bool
					if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM automation_artifact_mailbox_owners
							WHERE project_id = ? AND automation_id = ? AND artifact_type = 'alert' AND artifact_id = ?)`,
						a.ProjectID, binding.AutomationID, created.ID).Scan(&exists); err != nil {
						return err
					}
					if !exists {
						return fmt.Errorf("alert idempotency key is already bound outside this Automation source")
					}
				}
			}
			if err := recordAlertCreatedProjection(ctx, conn, created, automationContext); err != nil {
				return err
			}
		}
		return nil
	}, func() {
		if hasAutomationContext && created != nil {
			r.automationRepo.PublishResourceInvalidations(context.WithoutCancel(ctx), events.AutomationWorkItemUpdated, created.ProjectID, "alert", created.ID)
		}
	})
	if err != nil {
		return nil, err
	}
	*a = *created
	return created, nil
}

func (r *AlertRepo) GetByIdempotencyKey(ctx context.Context, projectID, key string) (*models.Alert, error) {
	a, err := scanAlert(r.db.QueryRowContext(ctx, personalAlertQuery(ctx, `SELECT `+alertSelectColumns+` FROM alerts WHERE project_id = ? AND idempotency_key = ?`), projectID, key))
	return alertResult(a, err)
}

func (r *AlertRepo) GetByIDForProject(ctx context.Context, projectID, id string) (*models.Alert, error) {
	a, err := scanAlert(r.db.QueryRowContext(ctx, personalAlertQuery(ctx, `SELECT `+alertSelectColumns+alertReadFrom(ctx, projectID, models.AlertListFilter{})+` AND id = ?`), projectID, id))
	if err == nil && a.Type == "channel_review" && a.DecisionState == models.AlertDecisionPending {
		err = r.loadAlertFile(ctx, a)
	}
	return alertResult(a, err)
}

// GetByIDAdmin permits trusted internal diagnostics without a principal. Identified
// callers (including remote reads) remain subject to the notification audience.
func (r *AlertRepo) GetByIDAdmin(ctx context.Context, id string) (*models.Alert, error) {
	a, err := scanAlert(r.db.QueryRowContext(ctx, personalAlertQuery(ctx, `SELECT `+alertSelectColumns+` FROM alerts WHERE id = ?`), id))
	return alertResult(a, err)
}

func alertResult(a *models.Alert, err error) (*models.Alert, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return nil, persistence.ErrAlertNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("getting alert: %w", err)
	}
	return a, nil
}

func (r *AlertRepo) ListByProject(ctx context.Context, projectID string, limit int) ([]models.Alert, error) {
	return r.ListFiltered(ctx, projectID, models.AlertListFilter{Limit: limit})
}

func (r *AlertRepo) ListSummariesByProject(ctx context.Context, projectID string, limit int) ([]models.AlertSummary, error) {
	return r.ListFilteredSummaries(ctx, projectID, models.AlertListFilter{Limit: limit})
}

func (r *AlertRepo) NativeInboxBindings(ctx context.Context, automationContext models.AutomationContext) ([]models.AutomationBinding, error) {
	bindings := make([]models.AutomationBinding, 0, len(automationContext.Bindings))
	for _, binding := range automationContext.Bindings {
		var role string
		err := r.db.QueryRowContext(ctx, `SELECT n.role FROM automation_nodes n
			JOIN automations a ON a.project_id = n.project_id AND a.id = n.automation_id
				AND a.published_version_id = n.version_id AND a.lifecycle_state = 'active'
			WHERE n.project_id = ? AND n.automation_id = ? AND n.version_id = ? AND n.id = ?`,
			automationContext.ProjectID, binding.AutomationID, binding.VersionID, binding.NodeID).Scan(&role)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if role == "native_inbox" {
			bindings = append(bindings, binding)
		}
	}
	return bindings, nil
}

func (r *AlertRepo) AlertOwnedByAutomation(ctx context.Context, projectID, alertID string, bindings []models.AutomationBinding) (bool, error) {
	for _, binding := range bindings {
		automationID := strings.TrimSpace(binding.AutomationID)
		if automationID == "" {
			continue
		}
		var owned bool
		if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(
					SELECT 1
					FROM automation_artifact_mailbox_owners owner
					WHERE owner.project_id = ? AND owner.automation_id = ?
						AND owner.artifact_type = 'alert' AND owner.artifact_id = ?
				)`, projectID, automationID, alertID).Scan(&owned); err != nil {
			return false, err
		}
		if owned {
			return true, nil
		}
	}
	return false, nil
}

func (r *AlertRepo) RebindAlertToAutomationInbox(ctx context.Context, projectID, alertID string, bindings []models.AutomationBinding) error {
	return r.withImmediateAlertMutation(ctx, func(conn *sql.Conn) error {
		return rebindAlertAutomationProjection(ctx, conn, projectID, alertID, bindings)
	}, nil)
}

func (r *AlertRepo) ListFiltered(ctx context.Context, projectID string, filter models.AlertListFilter) ([]models.Alert, error) {
	filter = normalizeAlertListFilter(filter)
	query, args := buildAlertListQuery(ctx, alertSelectColumns, projectID, filter)
	rows, err := r.db.QueryContext(ctx, personalAlertQuery(ctx, query), args...)
	if err != nil {
		return nil, fmt.Errorf("listing alerts: %w", err)
	}
	defer rows.Close()
	alerts := []models.Alert{}
	for rows.Next() {
		a, err := scanAlert(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning alert: %w", err)
		}
		alerts = append(alerts, *a)
	}
	return alerts, rows.Err()
}

func (r *AlertRepo) ListFilteredSummaries(ctx context.Context, projectID string, filter models.AlertListFilter) ([]models.AlertSummary, error) {
	filter = normalizeAlertListFilter(filter)
	query, args := buildAlertSummaryListQuery(ctx, projectID, filter)
	query, args, cursorErr := cardCursorQuery(ctx, "alerts", "alerts", query, args)
	if cursorErr != nil {
		return nil, cursorErr
	}
	rows, err := r.db.QueryContext(ctx, personalAlertQuery(ctx, query), args...)
	if err != nil {
		return nil, fmt.Errorf("listing alert summaries: %w", err)
	}
	defer rows.Close()
	summaries := []models.AlertSummary{}
	for rows.Next() {
		a, err := scanAlertSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning alert summary: %w", err)
		}
		summaries = append(summaries, *a)
	}
	return summaries, rows.Err()
}

func normalizeAlertListFilter(filter models.AlertListFilter) models.AlertListFilter {
	if filter.Limit <= 0 {
		filter.Limit = 50
	}
	if filter.Limit > 100 {
		filter.Limit = 100
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	return filter
}

func buildAlertListQuery(ctx context.Context, columns, projectID string, filter models.AlertListFilter) (string, []any) {
	query := `SELECT ` + columns + alertReadFrom(ctx, projectID, filter)
	args := []any{projectID}
	query, args = appendAlertListPredicates(query, args, filter, "alerts")
	if len(filter.AutomationInboxBindings) > 0 {
		query += ` AND (`
		for i, binding := range filter.AutomationInboxBindings {
			if i > 0 {
				query += ` OR `
			}
			query += `EXISTS (
								SELECT 1
								FROM automation_artifact_mailbox_owners owner
								WHERE owner.project_id = alerts.project_id AND owner.automation_id = ?
									AND owner.artifact_type = 'alert' AND owner.artifact_id = alerts.id)`
			args = append(args, binding.AutomationID)
		}
		query += `)`
	}
	query += alertListOrderBy(filter, "alerts")
	query += ` LIMIT ? OFFSET ?`
	args = append(args, filter.Limit, filter.Offset)
	return query, args
}

func buildAlertSummaryListQuery(ctx context.Context, projectID string, filter models.AlertListFilter) (string, []any) {
	if len(filter.AutomationInboxBindings) == 0 {
		return buildAlertListQuery(ctx, alertSummarySelectColumns+alertPageColumn, projectID, filter)
	}
	return buildAutomationOwnedAlertSummaryListQuery(projectID, filter)
}

func buildAutomationOwnedAlertSummaryListQuery(projectID string, filter models.AlertListFilter) (string, []any) {
	automationIDs := make([]string, 0, len(filter.AutomationInboxBindings))
	seen := make(map[string]bool, len(filter.AutomationInboxBindings))
	for _, binding := range filter.AutomationInboxBindings {
		automationID := strings.TrimSpace(binding.AutomationID)
		if automationID == "" || seen[automationID] {
			continue
		}
		seen[automationID] = true
		automationIDs = append(automationIDs, automationID)
	}
	if len(automationIDs) == 0 {
		return `SELECT ` + alertSummarySelectColumns + `, '' FROM alerts WHERE 0 LIMIT ? OFFSET ?`, []any{filter.Limit, filter.Offset}
	}

	placeholders := strings.TrimRight(strings.Repeat("?,", len(automationIDs)), ",")
	query := `WITH owned_alerts AS MATERIALIZED (
		SELECT DISTINCT owner.artifact_id AS alert_id
		FROM automation_artifact_mailbox_owners owner
		WHERE owner.project_id = ? AND owner.artifact_type = 'alert' AND owner.automation_id IN (` + placeholders + `)
	)
	SELECT ` + qualifyAlertSelectColumns(alertSummarySelectColumns, "alerts") + `, ''
	FROM owned_alerts
	CROSS JOIN alerts ON alerts.project_id = ? AND alerts.id = owned_alerts.alert_id
	WHERE 1 = 1`
	args := make([]any, 0, len(automationIDs)+4)
	args = append(args, projectID)
	for _, automationID := range automationIDs {
		args = append(args, automationID)
	}
	args = append(args, projectID)
	query, args = appendAlertListPredicates(query, args, filter, "alerts")
	query += alertListOrderBy(filter, "alerts")
	query += ` LIMIT ? OFFSET ?`
	args = append(args, filter.Limit, filter.Offset)
	return query, args
}

func qualifyAlertSelectColumns(columns, alias string) string {
	parts := splitSQLSelectColumns(columns)
	for i, part := range parts {
		trimmed := strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToUpper(trimmed), "COALESCE(") {
			parts[i] = strings.Replace(trimmed, "COALESCE(", "COALESCE("+alias+".", 1)
			continue
		}
		parts[i] = alias + "." + trimmed
	}
	return strings.Join(parts, ", ")
}

func splitSQLSelectColumns(columns string) []string {
	parts := []string{}
	start := 0
	depth := 0
	for i, r := range columns {
		switch r {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, columns[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, columns[start:])
	return parts
}

func appendAlertListPredicates(query string, args []any, filter models.AlertListFilter, alias string) (string, []any) {
	column := func(name string) string {
		if alias == "" {
			return name
		}
		return alias + "." + name
	}
	if filter.ImplementationInboxOnly {
		query += ` AND ` + column("publication_json") + ` IS NULL`
	}
	if filter.DecisionState != "" {
		query += ` AND ` + column("decision_state") + ` = ?`
		args = append(args, filter.DecisionState)
	}
	if filter.ProcessingState != "" {
		query += ` AND ` + column("processing_state") + ` = ?`
		args = append(args, filter.ProcessingState)
	}
	if filter.Type != "" {
		query += ` AND ` + column("type") + ` = ?`
		args = append(args, filter.Type)
	}
	if filter.Severity != "" {
		query += ` AND ` + column("severity") + ` = ?`
		args = append(args, filter.Severity)
	}
	if strings.TrimSpace(filter.Source) != "" {
		query += ` AND ` + column("source") + ` = ?`
		args = append(args, strings.TrimSpace(filter.Source))
	}
	if filter.Read != nil {
		query += ` AND ` + column("is_read") + ` = ?`
		args = append(args, *filter.Read)
	}
	if filter.ImplementationTaskLinked != nil {
		query += ` AND ` + column("implementation_task_was_linked") + ` = ?`
		args = append(args, *filter.ImplementationTaskLinked)
	}
	if strings.TrimSpace(filter.Search) != "" {
		createdAt := column("created_at")
		query += ` AND INSTR(LOWER(
					COALESCE(` + column("title") + `, '') || ' ' || COALESCE(` + column("message") + `, '') || ' ' ||
					COALESCE(` + column("severity") + `, '') || ' ' || COALESCE(` + column("decision_state") + `, '') || ' ' ||
					COALESCE(` + column("processing_state") + `, '') || ' ' || COALESCE(` + column("source") + `, '') || ' ' ||
					COALESCE(
					CASE strftime('%m', ` + createdAt + `, 'localtime')
						WHEN '01' THEN 'Jan' WHEN '02' THEN 'Feb' WHEN '03' THEN 'Mar'
						WHEN '04' THEN 'Apr' WHEN '05' THEN 'May' WHEN '06' THEN 'Jun'
						WHEN '07' THEN 'Jul' WHEN '08' THEN 'Aug' WHEN '09' THEN 'Sep'
						WHEN '10' THEN 'Oct' WHEN '11' THEN 'Nov' WHEN '12' THEN 'Dec'
					END || ' ' ||
					CAST(CAST(strftime('%d', ` + createdAt + `, 'localtime') AS INTEGER) AS TEXT) || ', ' ||
					strftime('%Y', ` + createdAt + `, 'localtime') || ' ' ||
					CAST(((CAST(strftime('%H', ` + createdAt + `, 'localtime') AS INTEGER) + 11) % 12) + 1 AS TEXT) || ':' ||
					strftime('%M', ` + createdAt + `, 'localtime') || ' ' ||
					CASE WHEN CAST(strftime('%H', ` + createdAt + `, 'localtime') AS INTEGER) < 12 THEN 'AM' ELSE 'PM' END,
					''
				)
			), ?) > 0`
		args = append(args, strings.ToLower(strings.TrimSpace(filter.Search)))
	}
	return query, args
}

func alertListOrderBy(filter models.AlertListFilter, alias string) string {
	column := func(name string) string {
		if alias == "" {
			return name
		}
		return alias + "." + name
	}
	switch filter.Sort {
	case "oldest":
		return ` ORDER BY ` + column("created_at") + ` ASC, ` + column("id") + ` ASC`
	case "severity":
		return ` ORDER BY CASE ` + column("severity") + ` WHEN 'error' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END ASC, ` + column("created_at") + ` DESC, ` + column("id") + ` DESC`
	case "unread_first":
		return ` ORDER BY ` + column("is_read") + ` ASC, ` + column("created_at") + ` DESC, ` + column("id") + ` DESC`
	default:
		return ` ORDER BY ` + column("created_at") + ` DESC, ` + column("id") + ` DESC`
	}
}

func (r *AlertRepo) CountPending(ctx context.Context, projectID string) (int, error) {
	var count int
	if err := r.db.QueryRowContext(ctx, personalAlertQuery(ctx, `SELECT COUNT(*) FROM alerts WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+` AND decision_state = 'pending'`), projectID).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting pending alerts: %w", err)
	}
	return count, nil
}

func (r *AlertRepo) CountUnread(ctx context.Context, projectID string) (int, error) {
	var count int
	// Keep the sidebar count independent of message bodies and publication data.
	query := `SELECT COUNT(*) FROM alerts WHERE ` + analyticsProjectPredicate(ctx, "project_id", projectID) + ` AND is_read = 0`
	if user := notificationUser(ctx); user != "" {
		query = `SELECT (` + query + `)+(SELECT COUNT(*) FROM organization_alerts oa WHERE ` + organizationAlertAudience(ctx, projectID) + `
        AND NOT EXISTS(SELECT 1 FROM organization_alert_reads rd WHERE rd.alert_id=oa.id AND rd.user_id=` + user + `))`
	}
	if err := r.db.QueryRowContext(ctx, personalAlertQuery(ctx, query), projectID).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting unread alerts: %w", err)
	}
	return count, nil
}

func requireAffected(result sql.Result) error {
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return persistence.ErrAlertNotFound
	}
	return nil
}

func (r *AlertRepo) withImmediateAlertMutation(ctx context.Context, mutate func(*sql.Conn) error, afterCommit func()) error {
	conn, finishImmediate, err := beginImmediateConn(ctx, r.db)
	if err != nil {
		return err
	}
	finished := false
	defer func() {
		if !finished {
			finishImmediate()
		}
	}()
	if err := mutate(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	finishImmediate()
	finished = true
	if afterCommit != nil {
		afterCommit()
	}
	return nil
}

func (r *AlertRepo) MarkRead(ctx context.Context, projectID, id string) error {
	if notificationUser(ctx) != "" {
		return r.markPersonalAlertsRead(ctx, projectID, []string{id}, false)
	}
	result, err := execBoundSQLite(ctx, r.db, `UPDATE alerts SET is_read = 1, updated_at = CURRENT_TIMESTAMP WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND id = ?`, projectID, id)
	if err != nil {
		return fmt.Errorf("marking alert read: %w", err)
	}
	return requireAffected(result)
}

// withSelectedAlertMutation validates the complete editable selection and mutates it
// on the same locked connection. Duplicate IDs intentionally fail the exact-count check.
func (r *AlertRepo) withSelectedAlertMutation(ctx context.Context, projectID string, ids []string, mutate func(*sql.Conn, string, []any) error) error {
	if len(ids) == 0 {
		return fmt.Errorf("at least one alert is required")
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids)+1)
	args = append(args, projectID)
	for _, id := range ids {
		args = append(args, id)
	}
	return r.withImmediateAlertMutation(ctx, func(conn *sql.Conn) error {
		predicate := editableProjectPredicate(ctx, "project_id", projectID) + ` AND ` + alertAudience(ctx) + ` AND id IN (` + placeholders + `)`
		var count int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM alerts WHERE `+predicate, args...).Scan(&count); err != nil {
			return err
		}
		if count != len(ids) {
			return persistence.ErrAlertNotFound
		}
		return mutate(conn, predicate, args)
	}, nil)
}

func (r *AlertRepo) MarkReadBulk(ctx context.Context, projectID string, ids []string) error {
	if notificationUser(ctx) != "" {
		return r.markPersonalAlertsRead(ctx, projectID, ids, false)
	}
	return r.withSelectedAlertMutation(ctx, projectID, ids, func(conn *sql.Conn, predicate string, args []any) error {
		_, err := conn.ExecContext(ctx, `UPDATE alerts SET is_read = 1, updated_at = CURRENT_TIMESTAMP WHERE `+predicate, args...)
		if err != nil {
			return fmt.Errorf("marking alerts read: %w", err)
		}
		return nil
	})
}

func (r *AlertRepo) MarkAllRead(ctx context.Context, projectID string) error {
	if notificationUser(ctx) != "" {
		return r.markPersonalAlertsRead(ctx, projectID, nil, true)
	}
	_, err := execBoundSQLite(ctx, r.db, `UPDATE alerts SET is_read = 1, updated_at = CURRENT_TIMESTAMP WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND is_read = 0`, projectID)
	if err != nil {
		return fmt.Errorf("marking all alerts read: %w", err)
	}
	return nil
}

// Keep the receipt until the router returns or the inbox reconciles an expired attempt.
const deletableAlert = ` AND (publication_json IS NULL OR processing_state <> 'claimed')`

func (r *AlertRepo) Delete(ctx context.Context, projectID, id string) error {
	return r.deleteAlerts(ctx, projectID, []string{id}, true)
}

func (r *AlertRepo) DeleteBulk(ctx context.Context, projectID string, ids []string) error {
	if len(ids) == 0 {
		return errors.New("at least one alert is required")
	}
	return r.deleteAlerts(ctx, projectID, ids, false)
}

func (r *AlertRepo) DeleteAll(ctx context.Context, projectID string) error {
	return r.deleteAlerts(ctx, projectID, nil, false)
}

// DeleteAll passes nil. Selected deletes validate the entire selection first.
func (r *AlertRepo) deleteAlerts(ctx context.Context, projectID string, ids []string, requireOne bool) error {
	var cancellations []persistence.AutomationProjectionEvent
	remove := func(conn *sql.Conn, predicate string, args []any) error {
		predicate += deletableAlert
		var err error
		cancellations, err = cancelDeletedPublications(ctx, conn, predicate, args)
		if err != nil {
			return fmt.Errorf("cancelling publication work: %w", err)
		}
		var personalRemoved int64
		if user := notificationUser(ctx); user != "" {
			result, err := conn.ExecContext(ctx, `DELETE FROM alert_recipients WHERE user_id=`+user+` AND alert_id IN (SELECT id FROM alerts WHERE personal=1 AND `+predicate+`)`, args...)
			if err != nil {
				return err
			}
			personalRemoved, _ = result.RowsAffected()
			predicate += ` AND personal=0`
		}
		result, err := conn.ExecContext(ctx, `DELETE FROM alerts WHERE `+predicate, args...)
		if err != nil {
			return fmt.Errorf("deleting alerts: %w", err)
		}
		if requireOne && personalRemoved == 0 {
			return requireAffected(result)
		}
		return nil
	}
	var err error
	if ids == nil {
		err = r.withImmediateAlertMutation(ctx, func(conn *sql.Conn) error {
			return remove(conn, editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx), []any{projectID})
		}, nil)
	} else {
		err = r.withSelectedAlertMutation(ctx, projectID, ids, remove)
	}
	if err != nil {
		return err
	}
	for _, event := range cancellations {
		r.automationRepo.PublishInvalidation(events.AutomationTransitionCreated, event.Context.ProjectID, event.Binding)
	}
	return nil
}

func (r *AlertRepo) SetDecision(ctx context.Context, projectID, id string, state models.AlertDecisionState) error {
	if state != models.AlertDecisionApproved && state != models.AlertDecisionRejected && state != models.AlertDecisionDismissed {
		return fmt.Errorf("invalid alert decision state %q", state)
	}
	return r.withImmediateAlertMutation(ctx, func(conn *sql.Conn) error {
		var review bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_reviews WHERE alert_id=?)`, id).Scan(&review); err != nil {
			return err
		}
		if review {
			return persistence.ErrAlertNotFound
		}
		if state == models.AlertDecisionDismissed {
			result, err := conn.ExecContext(ctx, `UPDATE alerts SET decision_state='dismissed', is_read=1, decided_at=CURRENT_TIMESTAMP, updated_at=CURRENT_TIMESTAMP
                WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND id=? AND publication_json IS NULL AND processing_state='not_applicable'
                AND decision_state IN ('not_required','dismissed') AND json_extract(metadata_json, '$.openvibely_manual_response')=1`, projectID, id)
			if err != nil {
				return err
			}
			if count, err := result.RowsAffected(); err != nil || count > 0 {
				if err == nil && notificationUser(ctx) != "" {
					_, err = conn.ExecContext(ctx, `INSERT OR IGNORE INTO alert_reads(alert_id,user_id) VALUES(?,`+notificationUser(ctx)+`)`, id)
				}
				return err
			}
		}
		result, err := conn.ExecContext(ctx, `UPDATE alerts
			SET decision_state = ?, decided_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
			WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND publication_json IS NULL AND id = ? AND decision_state = 'pending' AND (? <> 'approved' OR COALESCE(idempotency_key,'') NOT LIKE 'task-followup:%')`, state, projectID, id, state)
		if err != nil {
			return fmt.Errorf("setting alert decision: %w", err)
		}
		changed, _ := result.RowsAffected()
		if changed == 0 {
			var current models.AlertDecisionState
			if err := conn.QueryRowContext(ctx, `SELECT decision_state FROM alerts WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND publication_json IS NULL AND id = ?`, projectID, id).Scan(&current); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return persistence.ErrAlertNotFound
				}
				return err
			}
			if current != state {
				return fmt.Errorf("alert decision is %s, not pending", current)
			}
		}
		if r.automationRepo != nil {
			if err := recordAlertDecisionProjection(ctx, conn, projectID, id, state); err != nil {
				return err
			}
		}
		return nil
	}, func() {
		if r.automationRepo != nil {
			r.automationRepo.PublishResourceInvalidations(context.WithoutCancel(ctx), events.AutomationTransitionCreated, projectID, "alert", id)
		}
	})
}

func (r *AlertRepo) ClaimApproved(ctx context.Context, projectID, id, claimant string, lease time.Duration) (*models.Alert, error) {
	claimant = strings.TrimSpace(claimant)
	if claimant == "" {
		return nil, errors.New("claimant is required")
	}
	if lease <= 0 || lease > 24*time.Hour {
		lease = 30 * time.Minute
	}
	now := time.Now().UTC()
	expires := now.Add(lease)
	var a *models.Alert
	err := r.withImmediateAlertMutation(ctx, func(conn *sql.Conn) error {
		var err error
		a, err = scanAlert(conn.QueryRowContext(ctx, `UPDATE alerts SET
			processing_state = 'claimed', claimant = ?, claimed_at = ?, claim_expires_at = ?, processing_error = '', updated_at = CURRENT_TIMESTAMP
			WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND publication_json IS NULL AND id = ? AND decision_state = 'approved' AND implementation_task_id IS NULL
			AND (processing_state IN ('unclaimed', 'failed') OR (processing_state = 'claimed' AND claim_expires_at <= ?))
			RETURNING `+alertSelectColumns, claimant, now, expires, projectID, id, now))
		if errors.Is(err, sql.ErrNoRows) {
			a, err = scanAlert(conn.QueryRowContext(ctx, `SELECT `+alertSelectColumns+` FROM alerts WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND publication_json IS NULL AND id = ?`, projectID, id))
			if err == nil && (a.ProcessingState != models.AlertProcessingClaimed || a.Claimant != claimant) {
				return fmt.Errorf("alert is not claimable")
			}
		}
		if errors.Is(err, sql.ErrNoRows) {
			return persistence.ErrAlertNotFound
		}
		if err != nil {
			return fmt.Errorf("claiming alert: %w", err)
		}
		if r.automationRepo != nil {
			if err := recordAlertClaimProjection(ctx, conn, projectID, id, claimant); err != nil {
				return err
			}
		}
		return nil
	}, func() {
		if r.automationRepo != nil {
			r.automationRepo.PublishResourceInvalidations(context.WithoutCancel(ctx), events.AutomationWorkItemUpdated, projectID, "alert", id)
		}
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (r *AlertRepo) ReleaseClaim(ctx context.Context, projectID, id, claimant string) error {
	return r.withImmediateAlertMutation(ctx, func(conn *sql.Conn) error {
		result, err := conn.ExecContext(ctx, `UPDATE alerts SET processing_state = 'unclaimed', claimant = NULL,
			claimed_at = NULL, claim_expires_at = NULL, processing_error = '', updated_at = CURRENT_TIMESTAMP
			WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND publication_json IS NULL AND id = ? AND processing_state = 'claimed' AND claimant = ? AND implementation_task_id IS NULL
			AND claim_expires_at > ?`, projectID, id, claimant, time.Now().UTC())
		if err != nil {
			return fmt.Errorf("releasing alert claim: %w", err)
		}
		if err := requireAffected(result); err != nil {
			return err
		}
		if r.automationRepo != nil {
			if err := recordAlertClaimReleasedProjection(ctx, conn, projectID, id, claimant); err != nil {
				return err
			}
		}
		return nil
	}, func() {
		if r.automationRepo != nil {
			r.automationRepo.PublishResourceInvalidations(context.WithoutCancel(ctx), events.AutomationWorkItemUpdated, projectID, "alert", id)
		}
	})
}

func (r *AlertRepo) LinkImplementationTask(ctx context.Context, projectID, id, claimant, taskID string) error {
	return r.withImmediateAlertMutation(ctx, func(conn *sql.Conn) error {
		result, err := conn.ExecContext(ctx, `UPDATE alerts SET implementation_task_id = ?, implementation_task_was_linked = 1,
			processing_state = 'implementation_task_linked', claim_expires_at = NULL, updated_at = CURRENT_TIMESTAMP
			WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND publication_json IS NULL AND id = ? AND processing_state = 'claimed' AND claimant = ?
			AND claim_expires_at > ? AND EXISTS (SELECT 1 FROM tasks WHERE id = ? AND project_id = ?)`,
			taskID, projectID, id, claimant, time.Now().UTC(), taskID, projectID)
		if err != nil {
			return fmt.Errorf("linking implementation task: %w", err)
		}
		if changed, _ := result.RowsAffected(); changed == 0 {
			var linked sql.NullString
			if err := conn.QueryRowContext(ctx, `SELECT implementation_task_id FROM alerts WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND publication_json IS NULL AND id = ?`, projectID, id).Scan(&linked); err != nil {
				return persistence.ErrAlertNotFound
			}
			if !linked.Valid || linked.String != taskID {
				return persistence.ErrAlertNotFound
			}
		}
		if r.automationRepo != nil {
			if err := recordAlertImplementationProjection(ctx, conn, projectID, id, taskID); err != nil {
				return err
			}
		}
		return nil
	}, func() {
		if r.automationRepo != nil {
			r.automationRepo.PublishResourceInvalidations(context.WithoutCancel(ctx), events.AutomationResourceLinked, projectID, "alert", id)
		}
	})
}

func (r *AlertRepo) CreateImplementationTask(ctx context.Context, projectID, alertID, claimant string, input models.AlertImplementationTaskInput) (*models.Task, error) {
	if strings.TrimSpace(input.Title) == "" || strings.TrimSpace(input.Prompt) == "" {
		return nil, errors.New("implementation task title and prompt are required")
	}
	if input.Priority < 1 || input.Priority > 4 {
		input.Priority = 2
	}
	var taskID string
	err := r.withImmediateAlertMutation(ctx, func(conn *sql.Conn) error {
		var linked sql.NullString
		var state models.AlertProcessingState
		var storedClaimant string
		var activeClaim bool
		if err := conn.QueryRowContext(ctx, `SELECT implementation_task_id, processing_state, COALESCE(claimant, ''),
			COALESCE(claim_expires_at > ?, 0)
			FROM alerts WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND publication_json IS NULL AND id = ?`, time.Now().UTC(), projectID, alertID).Scan(&linked, &state, &storedClaimant, &activeClaim); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return persistence.ErrAlertNotFound
			}
			return err
		}
		if linked.Valid {
			taskID = linked.String
			if r.automationRepo != nil {
				if err := recordAlertImplementationProjection(ctx, conn, projectID, alertID, taskID); err != nil {
					return err
				}
			}
			return nil
		}
		if state != models.AlertProcessingClaimed || storedClaimant != claimant {
			return errors.New("alert is not claimed by this caller")
		}
		if !activeClaim {
			return errors.New("alert claim has expired")
		}
		var displayOrder int
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(display_order), -1) + 1 FROM tasks WHERE project_id = ? AND category = 'backlog'`, projectID).Scan(&displayOrder); err != nil {
			return err
		}
		agentID := strings.TrimSpace(input.AgentID)
		var agentIDValue any
		if agentID != "" {
			var owned bool
			if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_configs a JOIN project_organizations p ON p.org_id=a.org_id WHERE p.project_id=? AND a.id=?)`, projectID, agentID).Scan(&owned); err != nil {
				return err
			}
			if !owned {
				return persistence.ErrProjectDenied
			}
			agentIDValue = agentID
		}
		if err := conn.QueryRowContext(ctx, `INSERT INTO tasks
				(project_id, title, category, priority, status, prompt, tag, agent_id, display_order, created_via)
				VALUES (?, ?, 'backlog', ?, 'pending', ?, ?, ?, ?, ?)
				RETURNING id`, projectID, strings.TrimSpace(input.Title), input.Priority, input.Prompt, input.Tag, agentIDValue, displayOrder, models.TaskOriginSystemAgent).Scan(&taskID); err != nil {
			return fmt.Errorf("creating implementation task: %w", err)
		}
		if goal := strings.TrimSpace(input.Goal); goal != "" {
			if err := createTaskGoalWithExecutor(ctx, conn, taskID, &models.TaskGoal{GoalID: persistence.NewID(), Objective: goal, Status: models.TaskGoalStatusActive, Reason: "set at task creation"}); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE alerts SET implementation_task_id = ?, implementation_task_was_linked = 1,
				processing_state = 'implementation_task_linked', claim_expires_at = NULL, updated_at = CURRENT_TIMESTAMP WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND publication_json IS NULL AND id = ?`, taskID, projectID, alertID); err != nil {
			return err
		}
		if r.automationRepo != nil {
			if err := recordAlertImplementationProjection(ctx, conn, projectID, alertID, taskID); err != nil {
				return err
			}
		}
		return nil
	}, func() {
		if r.automationRepo != nil {
			r.automationRepo.PublishResourceInvalidations(context.WithoutCancel(ctx), events.AutomationResourceLinked, projectID, "alert", alertID)
		}
	})
	if err != nil {
		return nil, err
	}
	return NewTaskRepo(r.db, nil).GetByID(ctx, taskID)
}

func (r *AlertRepo) MarkProcessing(ctx context.Context, projectID, id, claimant string, state models.AlertProcessingState, message string) error {
	if state != models.AlertProcessingCompleted && state != models.AlertProcessingFailed {
		return fmt.Errorf("invalid terminal processing state %q", state)
	}
	return r.withImmediateAlertMutation(ctx, func(conn *sql.Conn) error {
		result, err := conn.ExecContext(ctx, `UPDATE alerts SET processing_state = ?, processing_error = ?,
			claim_expires_at = NULL, updated_at = CURRENT_TIMESTAMP
			WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND `+alertAudience(ctx)+` AND publication_json IS NULL AND id = ? AND claimant = ? AND processing_state IN ('claimed', 'implementation_task_linked', 'failed')
			AND (? <> 'completed' OR implementation_task_was_linked = 1)
			AND (processing_state <> 'claimed' OR claim_expires_at > ?)`,
			state, strings.TrimSpace(message), projectID, id, claimant, state, time.Now().UTC())
		if err != nil {
			return fmt.Errorf("marking alert processing: %w", err)
		}
		if err := requireAffected(result); err != nil {
			return err
		}
		if r.automationRepo != nil {
			if err := recordAlertProcessingProjection(ctx, conn, projectID, id, state, message); err != nil {
				return err
			}
		}
		return nil
	}, func() {
		if r.automationRepo != nil {
			r.automationRepo.PublishResourceInvalidations(context.WithoutCancel(ctx), events.AutomationTransitionCreated, projectID, "alert", id)
		}
	})
}

func (r *AlertRepo) ListOwnerProjectIDs(ctx context.Context, projectID string, ids []string) ([]string, error) {
	query := `SELECT DISTINCT project_id FROM alerts WHERE ` + analyticsProjectPredicate(ctx, "project_id", projectID)
	args := []any{projectID}
	if len(ids) > 0 {
		query += ` AND id IN (` + strings.TrimRight(strings.Repeat("?,", len(ids)), ",") + `)`
		for _, id := range ids {
			args = append(args, id)
		}
	}
	rows, err := r.db.QueryContext(ctx, personalAlertQuery(ctx, query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owners := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		owners = append(owners, id)
	}
	return owners, rows.Err()
}
