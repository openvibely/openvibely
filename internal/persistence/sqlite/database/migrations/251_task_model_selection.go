package migrations

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/internal/modeldefaults"
	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddNamedMigrationContext("251_task_model_selection.go", upTaskModelSelection251, downTaskModelSelection251)
}

func upTaskModelSelection251(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
-- Older unassigned rows have no record of whether Auto was explicitly chosen.
ALTER TABLE tasks ADD COLUMN model_selection TEXT NOT NULL DEFAULT 'default'
    CHECK (model_selection IN ('default', 'auto', 'explicit'));
UPDATE tasks SET model_selection = 'explicit' WHERE agent_id IS NOT NULL;

-- Older writers (including automations and foreign key actions) only set agent_id.
-- Keep them consistent without changing Auto when unrelated task fields are saved.
CREATE TRIGGER task_model_selection_insert AFTER INSERT ON tasks
WHEN NEW.agent_id IS NOT NULL AND NEW.model_selection <> 'explicit'
BEGIN
    UPDATE tasks SET model_selection = 'explicit' WHERE id = NEW.id;
END;
CREATE TRIGGER task_model_selection_update AFTER UPDATE OF agent_id ON tasks
WHEN (NEW.agent_id IS NOT NULL) <> (NEW.model_selection = 'explicit')
BEGIN
    UPDATE tasks SET model_selection = CASE WHEN NEW.agent_id IS NULL THEN 'default' ELSE 'explicit' END WHERE id = NEW.id;
END;`); err != nil {
		return err
	}

	// Resolve defaults once per project. The update trigger marks pinned rows explicit.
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

func downTaskModelSelection251(ctx context.Context, tx *sql.Tx) error {
	// Pinned IDs remain valid assignments on the previous schema.
	_, err := tx.ExecContext(ctx, `
DROP TRIGGER task_model_selection_update;
DROP TRIGGER task_model_selection_insert;
ALTER TABLE tasks DROP COLUMN model_selection;`)
	return err
}
