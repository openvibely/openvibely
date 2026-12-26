package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/pkg/attachmentcontext"
)

type ChatAttachmentRepo struct {
	db *sql.DB
}

func NewChatAttachmentRepo(db *sql.DB) *ChatAttachmentRepo {
	return &ChatAttachmentRepo{db: db}
}

func (r *ChatAttachmentRepo) Create(ctx context.Context, att *models.ChatAttachment) error {
	var projectID string
	err := withBoundSQLiteConn(ctx, r.db, func(conn *sql.Conn) error {
		var err error
		projectID, err = createChatAttachmentWithExecutor(ctx, conn, att)
		return err
	})
	if err == nil {
		attachmentcontext.Invalidate(attachmentcontext.ChatProjectKey(projectID))
	}
	return err
}

// CreateInTx persists a chat attachment using the caller's store transaction.
// The caller must invalidate ChatProjectKey after committing the transaction.
func (r *ChatAttachmentRepo) CreateInTx(ctx context.Context, tx persistence.Tx, att *models.ChatAttachment) error {
	exec, err := executorFromTx(tx)
	if err != nil {
		return err
	}
	_, err = createChatAttachmentWithExecutor(ctx, exec, att)
	return err
}

func createChatAttachmentWithExecutor(ctx context.Context, exec sqlExecutor, att *models.ChatAttachment) (string, error) {
	var projectID string
	query := `
			INSERT INTO chat_attachments (execution_id, file_name, file_path, media_type, file_size, project_id)
			SELECT ?, ?, ?, ?, ?, t.project_id FROM executions e JOIN tasks t ON t.id = e.task_id WHERE e.id = ? AND ` + scopedChatTaskPredicate(ctx, "t.project_id", "t.chat_owner_user_id", true) + `
			RETURNING id, created_at, project_id
		`
	err := exec.QueryRowContext(ctx, query, att.ExecutionID,
		att.FileName,
		att.FilePath,
		att.MediaType,
		att.FileSize,
		att.ExecutionID,
	).Scan(&att.ID, &att.CreatedAt, &projectID)
	if err != nil {
		return "", fmt.Errorf("creating chat attachment: %w", err)
	}
	return projectID, nil
}

// All Projects shares a project ID. Resolve the chat owner through the
// execution for every attachment, including history loaded for a provider.
func chatAttachmentAccess(ctx context.Context, edit bool) string {
	return `EXISTS (SELECT 1 FROM executions e JOIN tasks t ON t.id=e.task_id
 WHERE e.id=chat_attachments.execution_id AND ` + scopedChatTaskPredicate(ctx, "t.project_id", "t.chat_owner_user_id", edit) + `)`
}

func (r *ChatAttachmentRepo) GetByID(ctx context.Context, id string) (*models.ChatAttachment, error) {
	query := `
			SELECT id, execution_id, file_name, file_path, media_type, file_size, created_at
			FROM chat_attachments
			WHERE id = ? AND ` + chatAttachmentAccess(ctx, false) + `
		`
	return r.scanAttachment(ctx, query, id)
}

func (r *ChatAttachmentRepo) GetByIDForProject(ctx context.Context, id, projectID string) (*models.ChatAttachment, error) {
	query := `
			SELECT ca.id, ca.execution_id, ca.file_name, ca.file_path, ca.media_type, ca.file_size, ca.created_at
			FROM chat_attachments ca
			JOIN executions e ON e.id = ca.execution_id
			JOIN tasks t ON t.id = e.task_id
			WHERE ca.id = ? AND t.project_id = ?
		`
	query += " AND " + workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id")
	return r.scanAttachment(ctx, query, id, projectID)
}

func (r *ChatAttachmentRepo) scanAttachment(ctx context.Context, query string, args ...interface{}) (*models.ChatAttachment, error) {
	var att models.ChatAttachment
	err := r.db.QueryRowContext(ctx, query, args...).Scan(
		&att.ID,
		&att.ExecutionID,
		&att.FileName,
		&att.FilePath,
		&att.MediaType,
		&att.FileSize,
		&att.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting chat attachment: %w", err)
	}
	return &att, nil
}

func (r *ChatAttachmentRepo) ListByExecution(ctx context.Context, executionID string) ([]models.ChatAttachment, error) {
	query := `
		SELECT id, execution_id, file_name, file_path, media_type, file_size, created_at
		FROM chat_attachments
		WHERE execution_id = ? AND ` + chatAttachmentAccess(ctx, false) + `
		ORDER BY created_at ASC
	`
	rows, err := r.db.QueryContext(ctx, query, executionID)
	if err != nil {
		return nil, fmt.Errorf("listing chat attachments: %w", err)
	}
	defer rows.Close()

	var attachments []models.ChatAttachment
	for rows.Next() {
		var att models.ChatAttachment
		if err := rows.Scan(
			&att.ID,
			&att.ExecutionID,
			&att.FileName,
			&att.FilePath,
			&att.MediaType,
			&att.FileSize,
			&att.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning chat attachment: %w", err)
		}
		attachments = append(attachments, att)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating chat attachments: %w", err)
	}
	return attachments, nil
}

func (r *ChatAttachmentRepo) ListByTask(ctx context.Context, taskID string) ([]models.ChatAttachment, error) {
	query := `
		SELECT id, execution_id, file_name, file_path, media_type, file_size, created_at
		FROM chat_attachments
		WHERE execution_id IN (SELECT id FROM executions WHERE task_id = ?) AND ` + chatAttachmentAccess(ctx, false) + `
		ORDER BY created_at ASC
	`
	rows, err := r.db.QueryContext(ctx, query, taskID)
	if err != nil {
		return nil, fmt.Errorf("listing chat attachments: %w", err)
	}
	defer rows.Close()

	var attachments []models.ChatAttachment
	for rows.Next() {
		var att models.ChatAttachment
		if err := rows.Scan(
			&att.ID,
			&att.ExecutionID,
			&att.FileName,
			&att.FilePath,
			&att.MediaType,
			&att.FileSize,
			&att.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning chat attachment: %w", err)
		}
		attachments = append(attachments, att)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating chat attachments: %w", err)
	}
	return attachments, nil
}

func (r *ChatAttachmentRepo) ListByProject(ctx context.Context, projectID string) ([]models.ChatAttachment, error) {
	query := `
		SELECT id, execution_id, file_name, file_path, media_type, file_size, created_at
		FROM chat_attachments
		WHERE project_id = ? AND ` + chatAttachmentAccess(ctx, false) + `
		ORDER BY created_at ASC, id ASC
	`
	rows, err := r.db.QueryContext(ctx, query, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing chat attachments: %w", err)
	}
	defer rows.Close()

	var attachments []models.ChatAttachment
	for rows.Next() {
		var att models.ChatAttachment
		if err := rows.Scan(
			&att.ID,
			&att.ExecutionID,
			&att.FileName,
			&att.FilePath,
			&att.MediaType,
			&att.FileSize,
			&att.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning chat attachment: %w", err)
		}
		attachments = append(attachments, att)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating chat attachments: %w", err)
	}
	return attachments, nil
}

func (r *ChatAttachmentRepo) ListByExecutionIDs(ctx context.Context, execIDs []string) (map[string][]models.ChatAttachment, error) {
	if len(execIDs) == 0 {
		return map[string][]models.ChatAttachment{}, nil
	}
	placeholders := make([]byte, 0, len(execIDs)*2-1)
	args := make([]interface{}, len(execIDs))
	for i, id := range execIDs {
		if i > 0 {
			placeholders = append(placeholders, ',')
		}
		placeholders = append(placeholders, '?')
		args[i] = id
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, execution_id, file_name, file_path, media_type, file_size, created_at
		 FROM chat_attachments WHERE execution_id IN (`+string(placeholders)+`) AND `+chatAttachmentAccess(ctx, false)+` ORDER BY created_at ASC`, args...)
	if err != nil {
		return nil, fmt.Errorf("batch listing chat attachments: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]models.ChatAttachment, len(execIDs))
	for rows.Next() {
		var att models.ChatAttachment
		if err := rows.Scan(
			&att.ID,
			&att.ExecutionID,
			&att.FileName,
			&att.FilePath,
			&att.MediaType,
			&att.FileSize,
			&att.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning chat attachment: %w", err)
		}
		result[att.ExecutionID] = append(result[att.ExecutionID], att)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating chat attachments: %w", err)
	}
	return result, nil
}

func (r *ChatAttachmentRepo) Delete(ctx context.Context, id string) error {
	return r.deleteChatAttachment(ctx, `DELETE FROM chat_attachments WHERE id = ? AND `+chatAttachmentAccess(ctx, true)+` RETURNING project_id`, id)
}

func (r *ChatAttachmentRepo) deleteChatAttachment(ctx context.Context, query string, args ...any) error {
	var projectID sql.NullString
	err := queryRowBoundSQLite(ctx, r.db, query, args...).Scan(&projectID)
	if err == sql.ErrNoRows {
		return fmt.Errorf("chat attachment not found")
	}
	if err != nil {
		return fmt.Errorf("deleting chat attachment: %w", err)
	}
	if projectID.Valid {
		attachmentcontext.Invalidate(attachmentcontext.ChatProjectKey(projectID.String))
	}
	return nil
}

func (r *ChatAttachmentRepo) DeleteByIDForProject(ctx context.Context, id, projectID string) error {
	query := `
		DELETE FROM chat_attachments
		WHERE id = ? AND EXISTS (
			SELECT 1
			FROM executions e
			JOIN tasks t ON t.id = e.task_id
			WHERE e.id = chat_attachments.execution_id AND t.project_id = ? AND ` + scopedChatTaskPredicate(ctx, "t.project_id", "t.chat_owner_user_id", true) + `
		)
 RETURNING project_id
	`
	return r.deleteChatAttachment(ctx, query, id, projectID)
}

const selectAllChatAttachmentFilePathsSQL = `SELECT file_path FROM chat_attachments UNION ALL SELECT file_path FROM task_attachments`

// GetAllFilePaths returns all file paths currently in the database
func (r *ChatAttachmentRepo) GetAllFilePaths(ctx context.Context) ([]string, error) {
	if !persistence.ServerMaintenance(ctx) {
		return nil, persistence.ErrProjectDenied
	}
	rows, err := r.db.QueryContext(ctx, selectAllChatAttachmentFilePathsSQL)
	if err != nil {
		return nil, fmt.Errorf("querying file paths: %w", err)
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, fmt.Errorf("scanning file path: %w", err)
		}
		paths = append(paths, path)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating file paths: %w", err)
	}
	return paths, nil
}

// CleanupOrphanedFiles removes chat attachment files from disk that no longer have database records
func (r *ChatAttachmentRepo) CleanupOrphanedFiles(ctx context.Context, uploadsDir string) (int, error) {
	dbPaths, err := r.GetAllFilePaths(ctx)
	if err != nil {
		return 0, fmt.Errorf("getting file paths: %w", err)
	}

	return cleanupOrphanedAttachmentFiles(uploadsDir, dbPaths, orphanedAttachmentCleanupOptions{
		walkError: "walking chat uploads directory",
		scope: func(uploadsDir string) orphanedAttachmentCleanupScope {
			chatUploadsDir := filepath.Join(uploadsDir, "chat")
			return orphanedAttachmentCleanupScope{
				walkDir:  chatUploadsDir,
				pruneDir: chatUploadsDir,
			}
		},
	})
}
