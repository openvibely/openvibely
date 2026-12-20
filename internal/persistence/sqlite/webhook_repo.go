package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// WebhookRepo manages webhook endpoint CRUD and agent assignments.
type WebhookRepo struct {
	db *sql.DB
}

func NewWebhookRepo(db *sql.DB) *WebhookRepo {
	return &WebhookRepo{db: db}
}

// GenerateToken creates a cryptographically random URL-safe token.
func GenerateToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// GenerateSecret creates a random secret for webhook signing.
func GenerateSecret() (string, error) {
	return GenerateToken(32)
}

func scanWebhookEndpoint(row interface{ Scan(dest ...any) error }) (*models.WebhookEndpoint, error) {
	var w models.WebhookEndpoint
	var enabled int
	var defaults string
	err := row.Scan(&w.ID, &w.ProjectID, &w.Name, &enabled, &w.PathToken, &w.Secret,
		&w.SystemInstructions, &w.TitleTemplate, &w.PromptTemplate, &w.DefaultPriority,
		&w.CreatedAt, &w.UpdatedAt, &w.RunAsUserID, &w.GitAutoAction, &w.MergeTargetBranch, &defaults)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(defaults), &w.TaskDefaults); err != nil {
		return nil, fmt.Errorf("read webhook task defaults: %w", err)
	}
	w.Enabled = enabled != 0
	return &w, nil
}

const webhookColumns = `id, project_id, name, enabled, path_token, secret, system_instructions, title_template, prompt_template, default_priority, created_at, updated_at, run_as_user_id, git_auto_action, merge_target_branch, task_defaults`
const webhookCardColumns = `id, project_id, name, enabled, path_token, default_priority, created_at, updated_at`

func (r *WebhookRepo) Create(ctx context.Context, w *models.WebhookEndpoint) error {
	if w.PathToken == "" {
		tok, err := GenerateToken(16)
		if err != nil {
			return fmt.Errorf("generating path token: %w", err)
		}
		w.PathToken = tok
	}
	if w.Secret == "" {
		sec, err := GenerateSecret()
		if err != nil {
			return fmt.Errorf("generating secret: %w", err)
		}
		w.Secret = sec
	}
	if w.GitAutoAction == "" {
		w.GitAutoAction = models.GitOff
	}
	defaults, err := json.Marshal(w.TaskDefaults)
	if err != nil {
		return err
	}
	enabled := 0
	if w.Enabled {
		enabled = 1
	}
	w.RunAsUserID = ""
	if principal, ok := models.PrincipalFromContext(ctx); ok {
		w.RunAsUserID = principal.UserID
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if w.RunAsUserID != "" {
			role, err := projectRole(ctx, tx, w.RunAsUserID, w.ProjectID)
			if err != nil {
				return err
			}
			if role != "maintainer" && role != "owner" {
				return persistence.ErrProjectDenied
			}
		}
		err := tx.QueryRowContext(ctx,
			`INSERT INTO webhook_endpoints (project_id, name, enabled, path_token, secret, system_instructions, title_template, prompt_template, default_priority, run_as_user_id, git_auto_action, merge_target_branch, task_defaults)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 RETURNING id, created_at, updated_at`,
			w.ProjectID, w.Name, enabled, w.PathToken, w.Secret,
			w.SystemInstructions, w.TitleTemplate, w.PromptTemplate, w.DefaultPriority, w.RunAsUserID, w.GitAutoAction, w.MergeTargetBranch, string(defaults),
		).Scan(&w.ID, &w.CreatedAt, &w.UpdatedAt)
		if err != nil {
			return fmt.Errorf("creating webhook endpoint: %w", err)
		}
		if w.RunAsUserID != "" {
			return projectAudit(ctx, tx, w.ProjectID, w.RunAsUserID, "webhook.run_as", w.ID, `{}`)
		}
		return nil
	})
}

func (r *WebhookRepo) GetByID(ctx context.Context, id string) (*models.WebhookEndpoint, error) {
	w, err := scanWebhookEndpoint(r.db.QueryRowContext(ctx,
		`SELECT `+webhookColumns+` FROM webhook_endpoints WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting webhook endpoint: %w", err)
	}
	return w, nil
}

func (r *WebhookRepo) GetByIDForProject(ctx context.Context, id, projectID string) (*models.WebhookEndpoint, error) {
	w, err := scanWebhookEndpoint(r.db.QueryRowContext(ctx,
		`SELECT `+webhookColumns+` FROM webhook_endpoints WHERE id = ? AND project_id = ?`, id, projectID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting webhook endpoint for project: %w", err)
	}
	return w, nil
}

func (r *WebhookRepo) GetByPathToken(ctx context.Context, pathToken string) (*models.WebhookEndpoint, error) {
	w, err := scanWebhookEndpoint(r.db.QueryRowContext(ctx,
		`SELECT `+webhookColumns+` FROM webhook_endpoints WHERE path_token = ?`, pathToken))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting webhook endpoint by path token: %w", err)
	}
	return w, nil
}

func (r *WebhookRepo) ListByProject(ctx context.Context, projectID string) ([]models.WebhookEndpoint, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+webhookColumns+` FROM webhook_endpoints WHERE project_id = ? ORDER BY name ASC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing webhook endpoints: %w", err)
	}
	defer rows.Close()

	var endpoints []models.WebhookEndpoint
	for rows.Next() {
		w, err := scanWebhookEndpoint(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning webhook endpoint: %w", err)
		}
		endpoints = append(endpoints, *w)
	}
	return endpoints, rows.Err()
}

func (r *WebhookRepo) ListCardsByProject(ctx context.Context, projectID string) ([]models.WebhookEndpoint, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+webhookCardColumns+` FROM webhook_endpoints WHERE project_id = ? ORDER BY name COLLATE NOCASE ASC, name ASC, id ASC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing webhook endpoint cards: %w", err)
	}
	defer rows.Close()

	var endpoints []models.WebhookEndpoint
	for rows.Next() {
		var w models.WebhookEndpoint
		var enabled int
		if err := rows.Scan(&w.ID, &w.ProjectID, &w.Name, &enabled, &w.PathToken, &w.DefaultPriority, &w.CreatedAt, &w.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scanning webhook endpoint card: %w", err)
		}
		w.Enabled = enabled != 0
		endpoints = append(endpoints, w)
	}
	return endpoints, rows.Err()
}

func (r *WebhookRepo) ListCardsByProjectPage(ctx context.Context, projectID string, limit, offset int, search string) ([]models.WebhookEndpoint, error) {
	return r.ListCardsByProjectPageFiltered(ctx, projectID, limit, offset, persistence.WebhookCardFilter{Search: search})
}

func (r *WebhookRepo) ListCardsByProjectPageFiltered(ctx context.Context, projectID string, limit, offset int, filter persistence.WebhookCardFilter) ([]models.WebhookEndpoint, error) {
	limit, offset = normalizeCardPageArgs(limit, offset)
	query := `SELECT ` + webhookCardColumns + ` FROM webhook_endpoints WHERE ` + analyticsProjectPredicate(ctx, "project_id", projectID)
	args := []any{projectID}
	if search := strings.TrimSpace(filter.Search); search != "" {
		query += ` AND INSTR(LOWER('webhook ' || COALESCE(name, '')), ?) > 0`
		args = append(args, strings.ToLower(search))
	}
	if filter.Enabled != nil {
		query += ` AND enabled = ?`
		args = append(args, *filter.Enabled)
	}
	if filter.Sort == "name_desc" {
		query += ` ORDER BY name COLLATE NOCASE DESC, name DESC, id DESC`
	} else {
		query += ` ORDER BY name COLLATE NOCASE ASC, name ASC, id ASC`
	}
	query += ` LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	query, args, cursorErr := cardCursorQuery(ctx, "webhooks", "", query, args)
	if cursorErr != nil {
		return nil, cursorErr
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing webhook endpoint card page: %w", err)
	}
	defer rows.Close()

	endpoints := make([]models.WebhookEndpoint, 0, limit)
	for rows.Next() {
		var w models.WebhookEndpoint
		var enabled int
		if err := rows.Scan(&w.ID, &w.ProjectID, &w.Name, &enabled, &w.PathToken, &w.DefaultPriority, &w.CreatedAt, &w.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scanning webhook endpoint card page: %w", err)
		}
		w.Enabled = enabled != 0
		endpoints = append(endpoints, w)
	}
	return endpoints, rows.Err()
}

func (r *WebhookRepo) Update(ctx context.Context, w *models.WebhookEndpoint) error {
	if w.GitAutoAction == "" {
		w.GitAutoAction = models.GitOff
	}
	defaults, err := json.Marshal(w.TaskDefaults)
	if err != nil {
		return err
	}
	enabled := 0
	if w.Enabled {
		enabled = 1
	}
	_, err = execBoundSQLite(ctx, r.db,
		`UPDATE webhook_endpoints SET name = ?, enabled = ?, system_instructions = ?,
		 title_template = ?, prompt_template = ?, default_priority = ?, git_auto_action = ?, merge_target_branch = ?, task_defaults = ?,
		 updated_at = datetime('now')
		 WHERE id = ?`,
		w.Name, enabled, w.SystemInstructions,
		w.TitleTemplate, w.PromptTemplate, w.DefaultPriority, w.GitAutoAction, w.MergeTargetBranch, string(defaults), w.ID)
	if err != nil {
		return fmt.Errorf("updating webhook endpoint: %w", err)
	}
	return nil
}

func (r *WebhookRepo) DeleteBulk(ctx context.Context, projectID string, ids []string) error {
	if len(ids) == 0 {
		return fmt.Errorf("at least one webhook is required")
	}
	conn, finish, err := beginImmediateConn(ctx, r.db)
	if err != nil {
		return err
	}
	defer finish()
	placeholders := strings.TrimRight(strings.Repeat("?,", len(ids)), ",")
	args := []any{projectID}
	for _, id := range ids {
		args = append(args, id)
	}
	var count int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM webhook_endpoints WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND id IN (`+placeholders+`)`, args...).Scan(&count); err != nil {
		return err
	}
	if count != len(ids) {
		return persistence.ErrWebhookNotFound
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM webhook_endpoints WHERE `+editableProjectPredicate(ctx, "project_id", projectID)+` AND id IN (`+placeholders+`)`, args...); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `COMMIT`)
	return err
}

func (r *WebhookRepo) DeleteForProject(ctx context.Context, projectID, id string) error {
	result, err := execBoundSQLite(ctx, r.db, `DELETE FROM webhook_endpoints WHERE project_id = ? AND id = ?`, projectID, id)
	if err != nil {
		return fmt.Errorf("deleting webhook endpoint: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking deleted webhook endpoint: %w", err)
	}
	if affected == 0 {
		return persistence.ErrWebhookNotFound
	}
	return nil
}

func (r *WebhookRepo) Delete(ctx context.Context, id string) error {
	result, err := execBoundSQLite(ctx, r.db, `DELETE FROM webhook_endpoints WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("deleting webhook endpoint: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking deleted webhook endpoint: %w", err)
	}
	if affected == 0 {
		return persistence.ErrWebhookNotFound
	}
	return nil
}

// RotateSecret generates a new secret for an endpoint and returns it.
func (r *WebhookRepo) RotateSecret(ctx context.Context, id string) (string, error) {
	newSecret, err := GenerateSecret()
	if err != nil {
		return "", fmt.Errorf("generating new secret: %w", err)
	}
	result, err := execBoundSQLite(ctx, r.db,
		`UPDATE webhook_endpoints SET secret = ?, updated_at = datetime('now') WHERE id = ?`,
		newSecret, id)
	if err != nil {
		return "", fmt.Errorf("rotating webhook secret: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("checking rotated webhook endpoint: %w", err)
	}
	if affected == 0 {
		return "", persistence.ErrWebhookNotFound
	}
	return newSecret, nil
}

// --- Webhook endpoint agent assignments ---

func (r *WebhookRepo) SetEndpointAgents(ctx context.Context, endpointID string, agentIDs []string) error {
	return r.replaceOrderedAgentAssignments(ctx, endpointID, agentIDs,
		`DELETE FROM webhook_endpoint_agents WHERE webhook_endpoint_id = ?`,
		`INSERT INTO webhook_endpoint_agents (webhook_endpoint_id, agent_definition_id, position) VALUES (?, ?, ?)`,
		"clearing endpoint agents", "inserting endpoint agent")
}

func (r *WebhookRepo) GetEndpointAgents(ctx context.Context, endpointID string) ([]models.WebhookEndpointAgent, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT webhook_endpoint_id, agent_definition_id, position FROM webhook_endpoint_agents
		 WHERE webhook_endpoint_id = ? ORDER BY position ASC`, endpointID)
	if err != nil {
		return nil, fmt.Errorf("listing endpoint agents: %w", err)
	}
	defer rows.Close()

	var agents []models.WebhookEndpointAgent
	for rows.Next() {
		var a models.WebhookEndpointAgent
		if err := rows.Scan(&a.WebhookEndpointID, &a.AgentDefinitionID, &a.Position); err != nil {
			return nil, fmt.Errorf("scanning endpoint agent: %w", err)
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

// --- Task agent assignments (future multi-agent) ---

func (r *WebhookRepo) SetTaskAgentAssignments(ctx context.Context, taskID string, agentIDs []string) error {
	return r.replaceOrderedAgentAssignments(ctx, taskID, agentIDs,
		`DELETE FROM task_agent_assignments WHERE task_id = ?`,
		`INSERT INTO task_agent_assignments (task_id, agent_definition_id, position) VALUES (?, ?, ?)`,
		"clearing task agent assignments", "inserting task agent assignment")
}

// SetTaskAgentAssignmentsInTx replaces a task's assignments using the caller's
// store transaction, so they commit atomically with the task that owns them.
func (r *WebhookRepo) SetTaskAgentAssignmentsInTx(ctx context.Context, tx persistence.Tx, taskID string, agentIDs []string) error {
	exec, err := executorFromTx(tx)
	if err != nil {
		return err
	}
	return replaceOrderedAgentAssignmentsWithExecutor(ctx, exec, taskID, agentIDs,
		`DELETE FROM task_agent_assignments WHERE task_id = ?`,
		`INSERT INTO task_agent_assignments (task_id, agent_definition_id, position) VALUES (?, ?, ?)`,
		"clearing task agent assignments", "inserting task agent assignment")
}

// replaceOrderedAgentAssignments atomically replaces one owner's assignments using
// the fixed SQL and diagnostic context supplied by the typed setters.
func (r *WebhookRepo) replaceOrderedAgentAssignments(ctx context.Context, ownerID string, agentIDs []string,
	deleteSQL, insertSQL, clearError, insertError string,
) error {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer cleanup()

	if err := replaceOrderedAgentAssignmentsWithExecutor(ctx, tx, ownerID, agentIDs, deleteSQL, insertSQL, clearError, insertError); err != nil {
		return err
	}
	return tx.Commit()
}

func replaceOrderedAgentAssignmentsWithExecutor(ctx context.Context, exec sqlExecutor, ownerID string, agentIDs []string,
	deleteSQL, insertSQL, clearError, insertError string,
) error {
	if _, err := exec.ExecContext(ctx, deleteSQL, ownerID); err != nil {
		return fmt.Errorf("%s: %w", clearError, err)
	}
	for i, agentID := range agentIDs {
		if _, err := exec.ExecContext(ctx, insertSQL, ownerID, agentID, i); err != nil {
			return fmt.Errorf("%s: %w", insertError, err)
		}
	}
	return nil
}

func (r *WebhookRepo) GetTaskAgentAssignments(ctx context.Context, taskID string) ([]models.TaskAgentAssignment, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT task_id, agent_definition_id, position FROM task_agent_assignments
		 WHERE task_id = ? ORDER BY position ASC`, taskID)
	if err != nil {
		return nil, fmt.Errorf("listing task agent assignments: %w", err)
	}
	defer rows.Close()

	var assignments []models.TaskAgentAssignment
	for rows.Next() {
		var a models.TaskAgentAssignment
		if err := rows.Scan(&a.TaskID, &a.AgentDefinitionID, &a.Position); err != nil {
			return nil, fmt.Errorf("scanning task agent assignment: %w", err)
		}
		assignments = append(assignments, a)
	}
	return assignments, rows.Err()
}
