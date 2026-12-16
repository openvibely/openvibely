package migrations

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/internal/modeldefaults"
	"github.com/pressly/goose/v3"
)

func init() {
	// Pinned IDs remain valid explicit selections on the previous schema.
	goose.AddNamedMigrationContext("252_pin_task_defaults.go", pinTaskDefaults252, func(context.Context, *sql.Tx) error { return nil })
}

func pinTaskDefaults252(ctx context.Context, tx *sql.Tx) error {
	const eligible = `model_selection = 'default' AND agent_id IS NULL
		AND COALESCE(swarm_role, '') = '' AND category NOT IN ('chat', 'page_chat')`
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT project_id FROM tasks WHERE `+eligible)
	if err != nil {
		return err
	}
	defer rows.Close()
	var projects []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		projects = append(projects, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, project := range projects {
		id, err := modeldefaults.ForTask(ctx, tx, project)
		if err != nil {
			return err
		}
		if id == nil {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET agent_id = ? WHERE project_id = ? AND `+eligible, *id, project); err != nil {
			return err
		}
	}
	return nil
}
