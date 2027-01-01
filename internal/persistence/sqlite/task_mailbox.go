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
		actor, err := steeringActor(ctx)
		if err != nil {
			return err
		}
		if actor != "" {
			if err := requireTaskRunRole(ctx, tx, actor, project); err != nil {
				return err
			}
			run, err := activeSteeringExecution(ctx, tx, to)
			if err != nil {
				return err
			}
			if run != "" {
				if err := authorizeSteeringSender(ctx, tx, run, actor, project, r.steeringReplies); err != nil {
					return err
				}
			}
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO task_mailbox(recipient,sender,kind,body,actor_user_id)
 SELECT id,?,'message',?,? FROM tasks WHERE id=? AND project_id=? AND category NOT IN ('chat','page_chat')
 AND (?='' OR EXISTS(SELECT 1 FROM tasks s WHERE s.id=? AND s.project_id=?)) RETURNING id`, from, body, actor, to, project, from, from, project).Scan(&id)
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
	if bodies {
		return r.deliverMail(ctx, task, "", after)
	}
	query := `SELECT id,sender,kind,'' FROM task_mailbox WHERE recipient=? AND id>? AND (kind!='message' OR actor_user_id IS NOT NULL) ORDER BY id`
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

func (r taskMailbox) TaskMailForExecution(ctx context.Context, task, executionID string) ([]persistence.TaskMail, error) {
	if executionID == "" {
		return nil, persistence.ErrProjectDenied
	}
	return r.deliverMail(ctx, task, executionID, 0)
}

// Explicit mailbox messages can be posted while idle. Recheck them against
// the receiving turn before exposing any text, including after a restart.
// Trigger-generated status notifications are separate from user messages.
func (r taskMailbox) deliverMail(ctx context.Context, task, executionID string, after int64) ([]persistence.TaskMail, error) {
	var present bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_mailbox WHERE recipient=? AND id>? AND (kind!='message' OR actor_user_id IS NOT NULL))`, task, after).Scan(&present); err != nil || !present {
		return nil, err
	}
	var items []persistence.TaskMail
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		run, err := activeSteeringExecution(ctx, tx, task)
		if err != nil {
			return err
		}
		if executionID != "" && run != executionID {
			return persistence.ErrProjectDenied
		}
		caller, err := steeringActor(ctx)
		if err != nil {
			return err
		}
		var project string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, task).Scan(&project); err != nil {
			return err
		}
		if caller != "" {
			if err := requireTaskRunRole(ctx, tx, caller, project); err != nil {
				return err
			}
		}
		if run != "" {
			if executionID != "" {
				if err := checkExecutionGoal(ctx, tx, run, task); err != nil {
					return err
				}
			}
			if err := checkSteeringParticipants(ctx, tx, run, r.steeringReplies); err != nil {
				return err
			}
		}
		for {
			rows, err := tx.QueryContext(ctx, `SELECT id,sender,kind,`+taskMailBodySQL+`,coalesce(actor_user_id,'') FROM task_mailbox mail WHERE recipient=? AND id>? AND (kind!='message' OR actor_user_id IS NOT NULL) ORDER BY id LIMIT 64`, task, after)
			if err != nil {
				return err
			}
			type envelope struct {
				persistence.TaskMail
				actor string
			}
			var batch []envelope
			for rows.Next() {
				var m envelope
				if err := rows.Scan(&m.ID, &m.Sender, &m.Kind, &m.Body, &m.actor); err != nil {
					rows.Close()
					return err
				}
				batch = append(batch, m)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for _, m := range batch {
				if m.Kind == "message" && m.actor != "" {
					if run == "" {
						// A diagnostic read with no active turn is limited to the
						// sender and maintenance. It cannot authorize future runs.
						if caller != "" && caller != m.actor {
							return persistence.ErrProjectDenied
						}
						err = requireTaskRunRole(ctx, tx, m.actor, project)
					} else {
						err = authorizeSteeringSender(ctx, tx, run, m.actor, project, r.steeringReplies)
					}
					if errors.Is(err, persistence.ErrProjectDenied) {
						if _, err := tx.ExecContext(ctx, `DELETE FROM task_mailbox WHERE id=?`, m.ID); err != nil {
							return err
						}
						continue
					}
					if err != nil {
						return err
					}
					if run != "" {
						if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO execution_steering_participants(execution_id,user_id) VALUES(?,?)`, run, m.actor); err != nil {
							return err
						}
					}
				}
				items = append(items, m.TaskMail)
			}
			if len(batch) < 64 || len(items) > 0 {
				return nil
			}
			after = batch[len(batch)-1].ID
		}
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}
