package sqlite

import (
	"context"
	"fmt"

	"github.com/openvibely/openvibely/internal/persistence"
)

// UpdateAgentDefinition stores the effective task mode selected by lifecycle
// routing. Passing nil clears the selected agent definition.
func (r *TaskRepo) UpdateAgentDefinition(ctx context.Context, taskID string, agentDefinitionID *string) error {
	if taskID == "" {
		return fmt.Errorf("updating task agent definition: missing task id")
	}
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireTaskEdit(ctx, tx, taskID, false); err != nil {
			return err
		}
		if agentDefinitionID != nil && *agentDefinitionID != "" {
			var valid bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents a JOIN tasks t ON t.id=? LEFT JOIN project_organizations po ON po.project_id=t.project_id
  WHERE a.id=? AND a.org_id=CASE WHEN t.project_id='__all_projects__' THEN t.chat_org_id ELSE po.org_id END
  AND (a.project_id IS NULL OR a.project_id='' OR a.project_id=t.project_id))`, taskID, *agentDefinitionID).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return persistence.ErrProjectDenied
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET agent_definition_id = ?, updated_at = datetime('now') WHERE id = ?`, agentDefinitionID, taskID)
		return err
	})
	if err != nil {
		return fmt.Errorf("updating task agent definition: %w", err)
	}
	return nil
}
