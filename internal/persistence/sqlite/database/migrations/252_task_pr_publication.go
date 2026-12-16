package migrations

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddNamedMigrationContext("252_task_pr_publication.go", upTaskPRPublication, downTaskPRPublication)
}

func upTaskPRPublication(ctx context.Context, tx *sql.Tx) error {
	// Development databases may already have some or all columns from 250 and 251.
	for _, column := range []string{"published_local_head_sha", "pending_head_sha", "pending_local_head_sha"} {
		if err := addColumnIfMissing082(ctx, tx, "task_pull_requests", column, `TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

func downTaskPRPublication(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		ALTER TABLE task_pull_requests DROP COLUMN pending_local_head_sha;
		ALTER TABLE task_pull_requests DROP COLUMN pending_head_sha;
		ALTER TABLE task_pull_requests DROP COLUMN published_local_head_sha;
	`)
	return err
}
