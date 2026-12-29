package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/openvibely/openvibely/internal/repokey"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type syncScanner struct{ target *models.RepositorySync }

func (s syncScanner) Scan(src any) error {
	var text sql.NullString
	if err := text.Scan(src); err != nil {
		return err
	}
	return json.Unmarshal([]byte(text.String), s.target)
}

func syncJSON(p *models.Project) string {
	data, _ := json.Marshal(p.RepositorySync)
	return string(data)
}

type ProjectRepo struct {
	db         *sql.DB
	identities *repokey.Cache
}

const projectWorkerCapacityProjectsQuery = `SELECT id, name, max_workers
	FROM projects WHERE id != '__all_projects__' ORDER BY is_default DESC, name ASC`

func NewProjectRepo(db *sql.DB) *ProjectRepo {
	return &ProjectRepo{db: db, identities: repokey.NewCache()}
}

func (r *ProjectRepo) List(ctx context.Context) ([]models.Project, error) {
	rows, err := r.db.QueryContext(ctx,
		projectReadScope(ctx)+`SELECT id, name, description, repo_path, repo_url, auto_pr_target_url, is_default, default_agent_config_id, max_workers, skill_memory_permissions, repository_sync, created_at, updated_at
			 FROM projects WHERE id != '__all_projects__' ORDER BY is_default DESC, name ASC`)
	if err != nil {
		return nil, fmt.Errorf("listing projects: %w", err)
	}
	defer rows.Close()

	var projects []models.Project
	for rows.Next() {
		var p models.Project
		if err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.RepoPath, &p.RepoURL, &p.AutoPRTargetURL, &p.IsDefault, &p.DefaultAgentConfigID, &p.MaxWorkers, projectPermissionScanner{&p}, syncScanner{&p.RepositorySync}, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scanning project: %w", err)
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

const projectAPIProjectsQuery = `SELECT id, name, repo_path, repo_url, created_at
	FROM projects WHERE id != '__all_projects__' ORDER BY is_default DESC, name ASC`

// ListAPIProjects returns the compact project projection required by
// GET /api/projects. Keep this separate from List because management, detail,
// repository configuration, and runtime callers need the complete project row.
func (r *ProjectRepo) ListAPIProjects(ctx context.Context) ([]models.ProjectAPIItem, error) {
	rows, err := r.db.QueryContext(ctx, projectReadScope(ctx)+projectAPIProjectsQuery)
	if err != nil {
		return nil, fmt.Errorf("listing API projects: %w", err)
	}
	defer rows.Close()

	var projects []models.ProjectAPIItem
	for rows.Next() {
		var p models.ProjectAPIItem
		var repoURL string
		if err := rows.Scan(&p.ID, &p.Name, &p.RepoPath, &repoURL, &p.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning API project: %w", err)
		}
		p.RepoKey, p.RepoPending = r.identities.State(p.ID, repoURL, p.RepoPath, repokey.LookupAllowed(ctx))
		projects = append(projects, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Scoped or permission-filtered results cannot identify deleted projects.
	return projects, nil
}

// ListWorkerCapacityProjects returns the project identity, display name, and
// configured worker limit used exclusively by Workers capacity rows. Ordering
// remains default-first and then name-ascending, matching List.
func (r *ProjectRepo) ListWorkerCapacityProjects(ctx context.Context) ([]models.ProjectWorkerCapacity, error) {
	rows, err := r.db.QueryContext(ctx, projectReadScope(ctx)+projectWorkerCapacityProjectsQuery)
	if err != nil {
		return nil, fmt.Errorf("listing project worker capacities: %w", err)
	}
	defer rows.Close()

	var projects []models.ProjectWorkerCapacity
	for rows.Next() {
		var p models.ProjectWorkerCapacity
		if err := rows.Scan(&p.ID, &p.Name, &p.MaxWorkers); err != nil {
			return nil, fmt.Errorf("scanning project worker capacity: %w", err)
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

const projectRepoRootsQuery = `SELECT id, repo_path FROM projects WHERE id != '__all_projects__'`
const projectRepoValidationProjectsQuery = `SELECT id, name, repo_path, repo_url FROM projects WHERE id != '__all_projects__'`

// ListRepoValidationProjects returns the compact unordered project projection
// needed by startup repository-path validation. Keep this separate from List:
// validation does not need display ordering or project settings and metadata.
func (r *ProjectRepo) ListRepoValidationProjects(ctx context.Context) ([]persistence.ProjectRepoValidationProject, error) {
	rows, err := r.db.QueryContext(ctx, projectReadScope(ctx)+projectRepoValidationProjectsQuery)
	if err != nil {
		return nil, fmt.Errorf("listing project repository validation rows: %w", err)
	}
	defer rows.Close()

	projects := make([]persistence.ProjectRepoValidationProject, 0, 64)
	for rows.Next() {
		var p persistence.ProjectRepoValidationProject
		if err := rows.Scan(&p.ID, &p.Name, &p.RepoPath, &p.RepoURL); err != nil {
			return nil, fmt.Errorf("scanning project repository validation row: %w", err)
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

// ForEachRepoRoot scans the compact unordered repository-root projection and
// invokes visit once per project without materializing a full result slice.
func (r *ProjectRepo) ForEachRepoRoot(ctx context.Context, visit func(persistence.ProjectRepoRoot)) error {
	rows, err := r.db.QueryContext(ctx, projectReadScope(ctx)+projectRepoRootsQuery)
	if err != nil {
		return fmt.Errorf("listing project repository roots: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var p persistence.ProjectRepoRoot
		if err := rows.Scan(&p.ID, &p.RepoPath); err != nil {
			return fmt.Errorf("scanning project repository root: %w", err)
		}
		visit(p)
	}
	return rows.Err()
}

// ListRepoRoots returns only project identity and repository roots for
// work-directory attribution. The result is intentionally unordered.
func (r *ProjectRepo) ListRepoRoots(ctx context.Context) ([]persistence.ProjectRepoRoot, error) {
	projects := make([]persistence.ProjectRepoRoot, 0, 64)
	if err := r.ForEachRepoRoot(ctx, func(project persistence.ProjectRepoRoot) {
		projects = append(projects, project)
	}); err != nil {
		return nil, err
	}
	return projects, nil
}

// ListSelectorOptions returns a compact projection for the shared sidebar
// project selector and current-project fallback. It selects only id, name, and
// is_default — the fields the shared app shell renders and the fallback path
// reads — and deliberately omits description, repo_path, repo_url,
// default_agent_config_id, max_workers, created_at, and updated_at so ordinary
// full-page navigation does not copy unbounded project text it never displays.
//
// Ordering matches List (default project first, then name ascending) with an
// explicit id tie-breaker so equal project names are deterministic. The
// idx_projects_selector_order covering index lets SQLite satisfy this order
// without a temp B-tree sort or table lookup.
const projectSelectorOptionsQuery = `SELECT id, name, is_default
			 FROM projects WHERE id != '__all_projects__' ORDER BY is_default DESC, name ASC, id ASC`

func (r *ProjectRepo) ListSelectorOptions(ctx context.Context) ([]models.Project, error) {
	rows, err := r.db.QueryContext(ctx, projectReadScope(ctx)+projectSelectorOptionsQuery)
	if err != nil {
		return nil, fmt.Errorf("listing project selector options: %w", err)
	}
	defer rows.Close()

	var projects []models.Project
	for rows.Next() {
		var p models.Project
		if err := rows.Scan(&p.ID, &p.Name, &p.IsDefault); err != nil {
			return nil, fmt.Errorf("scanning project selector option: %w", err)
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

const projectIdentityByIDQuery = `SELECT id, name FROM projects WHERE id = ?`

// GetIdentityByID returns only the project identity required by channel
// current-project responses. Full project callers should continue using
// GetByID so their metadata and settings remain available.
func (r *ProjectRepo) GetIdentityByID(ctx context.Context, id string) (*models.ProjectIdentity, error) {
	var project models.ProjectIdentity
	err := r.db.QueryRowContext(ctx, projectReadScope(ctx)+projectIdentityByIDQuery, id).Scan(&project.ID, &project.Name)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting project identity: %w", err)
	}
	return &project, nil
}

func (r *ProjectRepo) GetByID(ctx context.Context, id string) (*models.Project, error) {
	var p models.Project
	scope := projectReadScope(ctx)
	// All projects is a virtual chat container. Its backing row must never
	// supply another organization's repository, model or permissions.
	if id == models.AllProjectsID && scope != "" {
		var allowed bool
		if err := r.db.QueryRowContext(ctx, `SELECT `+readOrgSQL(ctx)+` IS NOT NULL`).Scan(&allowed); err != nil || !allowed {
			return nil, err
		}
		return &models.Project{ID: id, Name: "All projects"}, nil
	}
	err := r.db.QueryRowContext(ctx,
		scope+`SELECT id, name, description, repo_path, repo_url, auto_pr_target_url, is_default, default_agent_config_id, max_workers, skill_memory_permissions, repository_sync, created_at, updated_at
			 FROM projects WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.Description, &p.RepoPath, &p.RepoURL, &p.AutoPRTargetURL, &p.IsDefault, &p.DefaultAgentConfigID, &p.MaxWorkers, projectPermissionScanner{&p}, syncScanner{&p.RepositorySync}, &p.CreatedAt, &p.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting project: %w", err)
	}
	return &p, nil
}

// GetManagedPermissions reads current grants without loading unrelated project
// text, paths, defaults, or timestamps. Missing projects remain denied.
func (r *ProjectRepo) GetManagedPermissions(ctx context.Context, id string) (models.SkillMemoryPermissions, error) {
	var p models.Project
	err := r.db.QueryRowContext(ctx, projectReadScope(ctx)+`SELECT skill_memory_permissions FROM projects WHERE id = ?`, id).
		Scan(projectPermissionScanner{&p})
	if err == sql.ErrNoRows {
		return models.SkillMemoryPermissions{}, nil
	}
	if err != nil {
		return models.SkillMemoryPermissions{}, fmt.Errorf("getting project permissions: %w", err)
	}
	return p.ManagedPermissions(), nil
}

// GetDefaultAgentConfigID returns only the project default model ID used by hot
// task-thread render paths. Full project detail reads should continue using GetByID.
func (r *ProjectRepo) GetDefaultAgentConfigID(ctx context.Context, id string) (*string, error) {
	var defaultAgentConfigID *string
	err := r.db.QueryRowContext(ctx,
		projectReadScope(ctx)+`SELECT default_agent_config_id FROM projects WHERE id = ?`, id).
		Scan(&defaultAgentConfigID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting project default model id: %w", err)
	}
	return defaultAgentConfigID, nil
}

func (r *ProjectRepo) Create(ctx context.Context, p *models.Project) error {
	if !hasOrganizationScope(ctx) {
		return persistence.ErrOrgDenied
	}
	if p.SkillMemoryPermissions == nil {
		permissions := models.NewProjectPermissions()
		p.SkillMemoryPermissions = &permissions
	}
	if err := models.ValidateProjectWorkerLimit(p.MaxWorkers, 0); err != nil {
		return err
	}
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireOwnedModel(ctx, tx, p.DefaultAgentConfigID); err != nil {
			return err
		}
		principal, identified := models.PrincipalFromContext(ctx)
		orgID, ownerID := activeOrg(ctx), principal.UserID
		if !identified {
			// Maintenance has no individual creator. Choose a stable, active organization owner.
			err := tx.QueryRowContext(ctx, `SELECT m.user_id FROM org_memberships m JOIN users u ON u.id=m.user_id
 WHERE m.org_id=? AND m.role='owner' AND u.disabled=0 ORDER BY m.user_id LIMIT 1`, orgID).Scan(&ownerID)
			if err == sql.ErrNoRows {
				return persistence.ErrOrgDenied
			}
			if err != nil {
				return err
			}
		} else if p.MaxWorkers != nil {
			if err := requireProjectWorkerAdmin(ctx, tx, principal.UserID); err != nil {
				return err
			}
		}
		err := tx.QueryRowContext(ctx,
			`INSERT INTO projects (id, name, description, repo_path, repo_url, auto_pr_target_url, default_agent_config_id, max_workers, repository_sync, skill_memory_permissions)
			 VALUES (lower(hex(randomblob(16))), ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(?, '{"read_skills":true,"write_skills":false,"read_memories":true,"write_memories":true}'))
			 RETURNING id, repo_path, repo_url, created_at, updated_at`,
			p.Name, p.Description, p.RepoPath, p.RepoURL, p.AutoPRTargetURL, p.DefaultAgentConfigID, p.MaxWorkers, syncJSON(p), projectPermissionJSON(p)).
			Scan(&p.ID, &p.RepoPath, &p.RepoURL, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE project_organizations SET owner_user_id=?,org_id=? WHERE project_id=? AND EXISTS (SELECT 1 FROM org_memberships m JOIN users u ON u.id=m.user_id WHERE m.user_id=? AND m.org_id=? AND u.disabled=0)`, ownerID, orgID, p.ID, ownerID, orgID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return persistence.ErrOrgDenied
		}
		return saveProjectGitHub(ctx, tx, p.ID)
	})
	if err == nil {
		r.identities.Updated(p.ID, p.RepoURL, p.RepoPath)
	}
	return err
}

func (r *ProjectRepo) Update(ctx context.Context, p *models.Project) error {
	return r.update(ctx, p, true)
}

func (r *ProjectRepo) UpdateSettings(ctx context.Context, p *models.Project) error {
	return r.update(ctx, p, false)
}

func (r *ProjectRepo) update(ctx context.Context, p *models.Project, includeLimit bool) error {
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireProjectMutation(ctx, tx, p.ID, false); err != nil {
			return err
		}
		if err := requireOwnedModel(ctx, tx, p.DefaultAgentConfigID); err != nil {
			return err
		}
		if includeLimit {
			if err := writeProjectWorkerLimit(ctx, tx, p.ID, p.MaxWorkers); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE projects SET name = ?, description = ?, repo_path = ?, repo_url = ?, auto_pr_target_url = ?, default_agent_config_id = ?, repository_sync = ?, skill_memory_permissions = COALESCE(?, skill_memory_permissions), updated_at = datetime('now')
			 WHERE id = ?`,
			p.Name, p.Description, p.RepoPath, p.RepoURL, p.AutoPRTargetURL, p.DefaultAgentConfigID, syncJSON(p), projectPermissionJSON(p), p.ID)
		if err != nil {
			return fmt.Errorf("updating project: %w", err)
		}
		if err := saveProjectGitHub(ctx, tx, p.ID); err != nil {
			return err
		}
		if principal, ok := models.PrincipalFromContext(ctx); ok {
			return projectAudit(ctx, tx, p.ID, principal.UserID, "project.settings", p.ID, "")
		}
		return nil
	})
	if err == nil {
		r.identities.Updated(p.ID, p.RepoURL, p.RepoPath)
	}
	return err
}

func (r *ProjectRepo) UpdateWorkerLimit(ctx context.Context, id string, limit *int) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireProjectMutation(ctx, tx, id, false); err != nil {
			return err
		}
		return writeProjectWorkerLimit(ctx, tx, id, limit)
	})
}

func requireProjectWorkerAdmin(ctx context.Context, tx sqlExecutor, userID string) error {
	var admin bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND disabled=0 AND is_server_admin=1)`, userID).Scan(&admin); err != nil {
		return err
	}
	if !admin {
		return persistence.ErrProjectDenied
	}
	return nil
}

func writeProjectWorkerLimit(ctx context.Context, tx sqlExecutor, id string, limit *int) error {
	if err := models.ValidateProjectWorkerLimit(limit, 0); err != nil {
		return err
	}
	var previous *int
	if err := tx.QueryRowContext(ctx, `SELECT max_workers FROM projects WHERE id = ?`, id).Scan(&previous); err != nil {
		return err
	}
	// The API preserves explicit zero even though it inherits the same capacity as NULL.
	if (previous == nil) == (limit == nil) && models.ProjectWorkerLimitsEqual(previous, limit) {
		return nil
	}
	principal, identified := models.PrincipalFromContext(ctx)
	if identified {
		if err := requireProjectWorkerAdmin(ctx, tx, principal.UserID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET max_workers=?, updated_at=datetime('now') WHERE id=?`, limit, id); err != nil {
		return err
	}
	if !identified {
		return nil
	}
	details, err := json.Marshal(struct {
		Before *int `json:"before"`
		After  *int `json:"after"`
	}{previous, limit})
	if err != nil {
		return err
	}
	return projectAudit(ctx, tx, id, principal.UserID, "project.worker_limit", id, string(details))
}

func (r *ProjectRepo) Delete(ctx context.Context, id string) error {
	_, _, err := r.DeleteWithCleanupManifest(ctx, id, nil)
	return err
}

// DeleteWithCleanupManifest removes a project and all project-owned relational
// state in one transaction while preserving the filesystem cleanup information
// that database cascades would otherwise discard.
func (r *ProjectRepo) DeleteWithCleanupManifest(ctx context.Context, id string, beforeDelete func(persistence.TaskDeletionManifest) error) (manifest persistence.TaskDeletionManifest, deleted bool, err error) {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return manifest, false, fmt.Errorf("beginning project deletion: %w", err)
	}
	defer cleanup()

	if err := requireProjectMutation(ctx, tx, id, true); err != nil {
		return manifest, false, err
	}
	auditDetails := ""
	if principal, ok := models.PrincipalFromContext(ctx); ok {
		override, err := orgAdminOverride(ctx, tx, principal.UserID, id)
		if err != nil {
			return manifest, false, err
		}
		if override {
			auditDetails = `{"org_admin_override":true}`
		}
	}

	var isDefault bool
	if err = tx.QueryRowContext(ctx, `SELECT is_default FROM projects WHERE id = ?`, id).Scan(&isDefault); err != nil {
		if err == sql.ErrNoRows {
			return manifest, false, fmt.Errorf("project not found or is the default project")
		}
		return manifest, false, fmt.Errorf("checking project for deletion: %w", err)
	}
	if isDefault {
		return manifest, false, fmt.Errorf("project not found or is the default project")
	}

	readStrings := func(query string, destination *[]string, args ...any) error {
		rows, queryErr := tx.QueryContext(ctx, query, args...)
		if queryErr != nil {
			return queryErr
		}
		defer rows.Close()
		for rows.Next() {
			var value string
			if scanErr := rows.Scan(&value); scanErr != nil {
				return scanErr
			}
			*destination = append(*destination, value)
		}
		return rows.Err()
	}
	if err = readStrings(`SELECT id FROM tasks WHERE project_id = ? ORDER BY created_at, id`, &manifest.TaskIDs, id); err != nil {
		return manifest, false, fmt.Errorf("listing project tasks for deletion: %w", err)
	}
	worktreeRows, queryErr := tx.QueryContext(ctx, `
		SELECT t.id, t.worktree_path, t.worktree_branch,
		       t.worktree_branch <> '' AND NOT EXISTS (
		           SELECT 1 FROM tasks other
		           WHERE other.project_id <> t.project_id
		             AND other.worktree_branch = t.worktree_branch
		       )
		FROM tasks t
		WHERE t.project_id = ? AND t.worktree_path <> ''
		ORDER BY t.created_at, t.id`, id)
	if queryErr != nil {
		return manifest, false, fmt.Errorf("listing project task worktrees for deletion: %w", queryErr)
	}
	for worktreeRows.Next() {
		var worktree persistence.TaskWorktreeCleanup
		if scanErr := worktreeRows.Scan(&worktree.TaskID, &worktree.WorktreePath, &worktree.WorktreeBranch, &worktree.DeleteBranch); scanErr != nil {
			_ = worktreeRows.Close()
			return manifest, false, fmt.Errorf("scanning project task worktree for deletion: %w", scanErr)
		}
		manifest.TaskWorktrees = append(manifest.TaskWorktrees, worktree)
	}
	if rowsErr := worktreeRows.Err(); rowsErr != nil {
		_ = worktreeRows.Close()
		return manifest, false, fmt.Errorf("listing project task worktrees for deletion: %w", rowsErr)
	}
	if closeErr := worktreeRows.Close(); closeErr != nil {
		return manifest, false, fmt.Errorf("closing project task worktrees for deletion: %w", closeErr)
	}
	if err = readStrings(`
		SELECT DISTINCT ta.file_path
		FROM task_attachments ta
		JOIN tasks t ON t.id = ta.task_id
		WHERE t.project_id = ?
		  AND NOT EXISTS (
			SELECT 1 FROM task_attachments other
			JOIN tasks other_task ON other_task.id = other.task_id
			WHERE other.file_path = ta.file_path AND other_task.project_id <> t.project_id
		  )`, &manifest.TaskAttachmentPaths, id); err != nil {
		return manifest, false, fmt.Errorf("listing project task attachments for deletion: %w", err)
	}
	if err = readStrings(`
		SELECT DISTINCT ca.file_path
		FROM chat_attachments ca
		JOIN executions e ON e.id = ca.execution_id
		JOIN tasks t ON t.id = e.task_id
		WHERE t.project_id = ?
		  AND NOT EXISTS (
			SELECT 1 FROM chat_attachments other
			JOIN executions other_execution ON other_execution.id = other.execution_id
			JOIN tasks other_task ON other_task.id = other_execution.task_id
			WHERE other.file_path = ca.file_path AND other_task.project_id <> t.project_id
		  )`, &manifest.ExecutionAttachmentPaths, id); err != nil {
		return manifest, false, fmt.Errorf("listing project execution attachments for deletion: %w", err)
	}
	if err = readStrings(`SELECT f.file_path FROM generated_files f WHERE f.project_id=?`, &manifest.GeneratedPreviewSources, id); err != nil {
		return manifest, false, fmt.Errorf("listing generated previews: %w", err)
	}
	if err = readStrings(`
		SELECT DISTINCT attachment_session_id
		FROM thread_inputs owned
		WHERE owned.project_id = ?
		  AND owned.attachment_session_id IS NOT NULL AND owned.attachment_session_id <> ''
		  AND NOT EXISTS (
			SELECT 1 FROM thread_inputs other
			WHERE other.attachment_session_id = owned.attachment_session_id
			  AND other.project_id <> owned.project_id
		  )`, &manifest.PendingUploadSessionIDs, id); err != nil {
		return manifest, false, fmt.Errorf("listing project pending upload sessions for deletion: %w", err)
	}
	for _, sessionID := range manifest.PendingUploadSessionIDs {
		if !isTaskDeletionUploadSessionID(sessionID) {
			return manifest, false, fmt.Errorf("invalid pending attachment session for project deletion: %q", sessionID)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO retired_attachment_sessions(session_id) VALUES (?)`, sessionID); err != nil {
			return manifest, false, fmt.Errorf("retiring pending attachment session for project deletion: %w", err)
		}
	}
	if beforeDelete != nil {
		if err = beforeDelete(manifest); err != nil {
			return manifest, false, err
		}
	}

	// Mutation history stores project ownership as a historical scalar rather than
	// a foreign key, so it must participate explicitly in project deletion.
	if _, err = tx.ExecContext(ctx, `DELETE FROM agent_config_mutations WHERE project_id = ?`, id); err != nil {
		return manifest, false, fmt.Errorf("deleting project agent mutation history: %w", err)
	}

	// Project-scoped Agents use SET NULL so task deletion can preserve global
	// profiles. A project deletion owns these profiles and must remove them.
	if _, err = tx.ExecContext(ctx, `DELETE FROM agents WHERE project_id = ?`, id); err != nil {
		return manifest, false, fmt.Errorf("deleting project agents: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = ? AND is_default = 0`, id)
	if err != nil {
		return manifest, false, fmt.Errorf("deleting project: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return manifest, false, fmt.Errorf("checking rows affected: %w", err)
	}
	if rows == 0 {
		return manifest, false, fmt.Errorf("project not found or is the default project")
	}
	if principal, ok := models.PrincipalFromContext(ctx); ok {
		if err = projectAudit(ctx, tx, id, principal.UserID, "project.deleted", id, auditDetails); err != nil {
			return manifest, false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return manifest, false, fmt.Errorf("committing project deletion: %w", err)
	}
	if len(manifest.TaskIDs) > 0 {
		requestDeletionCleanup(r.db)
	}
	r.identities.Removed(id)
	return manifest, true, nil
}

type projectPermissionScanner struct{ project *models.Project }

func (s projectPermissionScanner) Scan(value any) error {
	var data []byte
	switch v := value.(type) {
	case string:
		data = []byte(v)
	case []byte:
		data = v
	case nil:
		return nil
	default:
		return fmt.Errorf("invalid managed permissions")
	}
	var permissions models.SkillMemoryPermissions
	if err := json.Unmarshal(data, &permissions); err != nil {
		return err
	}
	s.project.SkillMemoryPermissions = &permissions
	return nil
}
func projectPermissionJSON(p *models.Project) any {
	if p.SkillMemoryPermissions == nil {
		return nil
	}
	data, _ := json.Marshal(p.SkillMemoryPermissions)
	return string(data)
}

// SubscribeRepositoryChanges reports changes without exposing any project data.
func (r *ProjectRepo) SubscribeRepositoryChanges() (<-chan struct{}, func()) {
	return r.identities.Subscribe()
}

func (r *ProjectRepo) ProjectWorkerLimit(ctx context.Context, id string) (int, error) {
	var limit int
	err := r.db.QueryRowContext(ctx, projectReadScope(ctx)+`SELECT COALESCE(max_workers,0) FROM projects WHERE id=?`, id).Scan(&limit)
	return limit, err
}

func (r *ProjectRepo) WorktreeRepositories(ctx context.Context) (map[string][]string, error) {
	if !persistence.ServerMaintenance(ctx) {
		return nil, persistence.ErrOrgDenied
	}
	rows, err := r.db.QueryContext(ctx, `SELECT o.org_id,p.repo_path FROM project_organizations o JOIN projects p ON p.id=o.project_id WHERE p.id<>?`, models.AllProjectsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	repos := map[string][]string{}
	for rows.Next() {
		var org, path string
		if err := rows.Scan(&org, &path); err != nil {
			return nil, err
		}
		repos[org] = append(repos[org], path)
	}
	return repos, rows.Err()
}
