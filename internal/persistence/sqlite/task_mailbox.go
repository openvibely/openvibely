package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/persistence"
)

type taskMailbox struct{ *TaskRepo }

func (r *TaskRepo) TaskMailbox() persistence.TaskMailbox { return taskMailbox{r} }

func (r taskMailbox) TaskEvents() *events.Broadcaster { return r.broadcaster }

func (r taskMailbox) PostTaskMail(ctx context.Context, project, to, from, body string) (int64, error) {
	var id int64
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := authorizeSlackTaskMutation(ctx, tx, to); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `INSERT INTO task_mailbox(recipient,sender,kind,body)
 SELECT id,?,'message',? FROM tasks WHERE id=? AND project_id=? AND category NOT IN ('chat','page_chat')
 AND (?='' OR EXISTS(SELECT 1 FROM tasks s WHERE s.id=? AND s.project_id=?)) RETURNING id`, from, body, to, project, from, from, project).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("task unavailable in current project")
		}
		return err
	})
	if err == nil && r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{Type: events.TaskProjectionChanged, TaskID: to, ProjectID: project})
	}
	return id, err
}

// Peek without reading bodies for wait_for_task. A model boundary consumes the
// ordered batch atomically, leaving any later arrivals for the next request.
func (r taskMailbox) TaskMail(ctx context.Context, task string, consume bool) ([]persistence.TaskMail, error) {
	var items []persistence.TaskMail
	read := func(tx sqlExecutor) error {
		query := `SELECT id,sender,kind,'' FROM task_mailbox WHERE recipient=? ORDER BY id`
		if consume {
			query = `SELECT id,sender,kind,body FROM task_mailbox WHERE recipient=? ORDER BY id LIMIT 64`
		}
		rows, err := tx.QueryContext(ctx, query, task)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m persistence.TaskMail
			if err := rows.Scan(&m.ID, &m.Sender, &m.Kind, &m.Body); err != nil {
				return err
			}
			items = append(items, m)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if consume && len(items) > 0 {
			_, err = tx.ExecContext(ctx, `DELETE FROM task_mailbox WHERE recipient=? AND id<=?`, task, items[len(items)-1].ID)
		}
		return err
	}
	if !consume {
		err := read(r.db)
		return items, err
	}
	var pending bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_mailbox WHERE recipient=?)`, task).Scan(&pending); err != nil || !pending {
		return nil, err
	}
	err := withImmediateTx(ctx, r.db, read)
	return items, err
}
