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

// Only the last display item can be a final answer. Earlier text may be
// a progress update from a turn that ended with a tool call.
const taskMailBodySQL = `COALESCE((
 SELECT CASE WHEN json_extract(base.payload,'$.type')='text' THEN ` + displayItemBodySQL + ` END
 FROM conversation_items head JOIN conversation_items base ON base.sequence=COALESCE(NULLIF(head.snapshot_sequence,0),head.sequence)
 WHERE head.execution_id=mail.result_execution_id AND head.generation=0 AND head.lane='display'
 AND head.is_current=1 AND head.operation!='remove'
 ORDER BY head.position DESC,head.item_id DESC LIMIT 1
 ),body)`

// wait_for_task only needs notifications. Model input reads a bounded batch.
func (r taskMailbox) TaskMail(ctx context.Context, task string, after int64, bodies bool) ([]persistence.TaskMail, error) {
	query := `SELECT id,sender,kind,'' FROM task_mailbox WHERE recipient=? AND id>? ORDER BY id`
	if bodies {
		query = `SELECT id,sender,kind,` + taskMailBodySQL + ` FROM task_mailbox mail WHERE recipient=? AND id>? ORDER BY id LIMIT 64`
	}
	rows, err := r.db.QueryContext(ctx, query, task, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []persistence.TaskMail
	for rows.Next() {
		var m persistence.TaskMail
		if err := rows.Scan(&m.ID, &m.Sender, &m.Kind, &m.Body); err != nil {
			return nil, err
		}
		items = append(items, m)
	}
	return items, rows.Err()
}

func (r taskMailbox) AcknowledgeTaskMail(ctx context.Context, task string, through int64) error {
	_, err := execBoundSQLite(ctx, r.db, `DELETE FROM task_mailbox WHERE recipient=? AND id<=?`, task, through)
	return err
}
