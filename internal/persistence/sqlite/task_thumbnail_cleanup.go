package sqlite

import (
	"context"
	"encoding/json"

	"github.com/openvibely/openvibely/pkg/filecontent"
)

// These stores remove tasks outside TaskService. The owning server supplies
// its local decoder cancellation hook before accepting requests.
type thumbnailCleanup struct{ cancel func(...string) }

func (c *thumbnailCleanup) SetThumbnailCanceler(cancel func(...string)) { c.cancel = cancel }

type deletedTaskPreviews struct {
	ids   []string
	paths []string
}

const captureTaskPreviewPathsSQL = `WITH removed AS (SELECT value AS id FROM json_each(?)),
 removed_executions AS (SELECT id FROM executions WHERE task_id IN removed)
 SELECT file_path FROM task_attachments WHERE task_id IN removed
 UNION SELECT file_path FROM chat_attachments WHERE execution_id IN removed_executions
 UNION SELECT file_path FROM generated_files WHERE execution_id IN removed_executions`

// Capture paths before the foreign-key cascades run in the same transaction.
func (p *deletedTaskPreviews) capture(ctx context.Context, tx sqlExecutor, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	p.paths, err = queryPreviewStrings(ctx, tx, captureTaskPreviewPathsSQL, string(encoded))
	return err
}

const unreferencedPreviewPathsSQL = `
 SELECT candidate.value FROM json_each(?) AS candidate
 WHERE NOT EXISTS (SELECT 1 FROM task_attachments WHERE file_path = candidate.value)
   AND NOT EXISTS (SELECT 1 FROM chat_attachments WHERE file_path = candidate.value)
   AND NOT EXISTS (SELECT 1 FROM generated_files WHERE file_path = candidate.value)`

// Check references after the delete, including tasks retained by an automation.
func (p *deletedTaskPreviews) keepUnreferenced(ctx context.Context, tx sqlExecutor) error {
	if len(p.paths) == 0 || len(p.ids) == 0 {
		return nil
	}
	paths, err := json.Marshal(p.paths)
	if err != nil {
		return err
	}
	p.paths, err = queryPreviewStrings(ctx, tx, unreferencedPreviewPathsSQL, string(paths))
	return err
}

func (p *deletedTaskPreviews) deleteTasks(ctx context.Context, tx sqlExecutor, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := p.capture(ctx, tx, ids); err != nil {
		return err
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	p.ids, err = queryPreviewStrings(ctx, tx, `DELETE FROM tasks WHERE id IN (SELECT value FROM json_each(?)) RETURNING id`, string(encoded))
	if err != nil {
		return err
	}
	return p.keepUnreferenced(ctx, tx)
}

func queryPreviewStrings(ctx context.Context, tx sqlExecutor, query string, arg string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// Run only after commit and after releasing the SQLite writer.
func (c *thumbnailCleanup) afterCommit(p deletedTaskPreviews) {
	if len(p.ids) == 0 {
		return
	}
	if c.cancel != nil {
		c.cancel(p.ids...)
	}
	for _, path := range p.paths {
		filecontent.RemoveVideoThumbnail(path)
	}
}
