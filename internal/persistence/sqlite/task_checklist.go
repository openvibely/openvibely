package sqlite

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/openvibely/openvibely/internal/models"
)

func readChecklist(ctx context.Context, db sqlExecutor, id string) (models.TaskChecklist, error) {
	var state models.TaskChecklist
	var items string
	err := db.QueryRowContext(ctx, `SELECT coalesce(c.items,'[]'), coalesce(c.selected_item_id,''),
        coalesce(c.collapsed,0), coalesce(c.revision,0), coalesce(c.mutation_id,'')
        FROM tasks t LEFT JOIN task_checklists c ON c.task_id=t.id WHERE t.id=? AND `+workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id"), id).Scan(&items, &state.Selected, &state.Collapsed, &state.Revision, &state.Mutation)
	if err == nil {
		err = json.Unmarshal([]byte(items), &state.Items)
	}
	return state, err
}

func (r *TaskRepo) GetTaskChecklist(ctx context.Context, id string) (models.TaskChecklist, error) {
	return readChecklist(ctx, r.db, id)
}

func putChecklist(ctx context.Context, db sqlExecutor, id string, state models.TaskChecklist) error {
	items, err := json.Marshal(state.Items)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO task_checklists(task_id,items,selected_item_id,collapsed,revision,mutation_id) 
        VALUES(?,?,?,?,?,?) ON CONFLICT(task_id) DO UPDATE SET items=excluded.items,
        selected_item_id=excluded.selected_item_id, collapsed=excluded.collapsed,
        revision=excluded.revision, mutation_id=excluded.mutation_id, updated_at=CURRENT_TIMESTAMP`, id, string(items), state.Selected, state.Collapsed, state.Revision, state.Mutation)
	return err
}

// A replay or revision conflict returns the committed snapshot without writing.
func (r *TaskRepo) SaveTaskChecklist(ctx context.Context, id string, state models.TaskChecklist) (models.TaskChecklist, bool, error) {
	var current models.TaskChecklist
	var changed bool
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var project string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=? AND NOT EXISTS(SELECT 1 FROM task_moves WHERE task_id=tasks.id)
            AND NOT EXISTS(SELECT 1 FROM task_move_imports WHERE task_id=tasks.id AND ready=0)`, id).Scan(&project); err != nil {
			return err
		}
		if err := requireProjectMutation(ctx, tx, project, false); err != nil {
			return err
		}
		var err error
		current, err = readChecklist(ctx, tx, id)
		if err != nil || current.Revision != state.Revision || current.Mutation == state.Mutation {
			return err
		}
		// Only new references must still exist. A separately deleted task file must
		// not prevent removal of the item that referred to it.
		known := map[string]bool{}
		for _, item := range current.Items {
			for _, name := range item.Attachments {
				known[name] = true
			}
		}
		for _, item := range state.Items {
			for _, name := range item.Attachments {
				if !known[name] {
					var found bool
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_attachments WHERE task_id=? AND file_name=?)`, id, name).Scan(&found); err != nil {
						return err
					}
					if !found {
						return errors.New("checklist attachment does not belong to task")
					}
					known[name] = true
				}
			}
		}
		state.Revision++
		if err := putChecklist(ctx, tx, id, state); err != nil {
			return err
		}
		current = state
		changed = true
		return nil
	})
	return current, changed && err == nil, err
}
