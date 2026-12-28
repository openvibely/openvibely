-- +goose Up
-- Mail is model input only. It must never satisfy a thread queue admission query.
CREATE TABLE task_mailbox (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 recipient TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 sender TEXT NOT NULL,
 kind TEXT NOT NULL,
 result_execution_id TEXT REFERENCES executions(id) ON DELETE SET NULL,
 body TEXT NOT NULL DEFAULT ''
);
CREATE INDEX task_mailbox_recipient ON task_mailbox(recipient,id);
-- +goose StatementBegin
CREATE TRIGGER shared_worker_notification AFTER UPDATE OF status ON tasks
WHEN NEW.swarm_role='worker' AND NEW.swarm_status='dynamic'
 AND NEW.status IN ('completed','failed','cancelled') AND OLD.status<>NEW.status
BEGIN
 -- Pin the result before another assignment can start. Follow-ups finish
 -- writing the transcript later in this same transaction.
 INSERT INTO task_mailbox(recipient,sender,kind,result_execution_id)
 SELECT id,NEW.id,NEW.status,CASE WHEN NEW.status='completed' THEN (
   SELECT CASE WHEN status='completed' THEN id END FROM executions
   WHERE task_id=NEW.id AND status<>'queued' ORDER BY history_order DESC LIMIT 1
 ) END FROM tasks WHERE id=NEW.parent_task_id
 AND project_id=NEW.project_id AND swarm_status='dynamic' AND swarm_role='swarm_parent';
END;
-- +goose StatementEnd

-- Record the outcome in the same transaction as the worker status. Completion
-- callbacks can arrive late or in either order, including after a restart.
-- +goose StatementBegin
CREATE TRIGGER shared_worker_batch_failure AFTER UPDATE OF status ON tasks
WHEN NEW.swarm_status='dynamic' AND NEW.swarm_role='worker'
 AND NEW.status IN ('failed','cancelled') AND OLD.status<>NEW.status
BEGIN
 UPDATE tasks SET swarm_config=json_set(COALESCE(NULLIF(swarm_config,''),'{}'),'$.worker_batch_failed',json('true'))
 WHERE id=NEW.parent_task_id AND project_id=NEW.project_id AND swarm_status='dynamic' AND swarm_role='swarm_parent';
END;
-- +goose StatementEnd

-- Clear only when the first participant starts after the workers went idle.
-- +goose StatementBegin
CREATE TRIGGER shared_worker_batch_start AFTER UPDATE OF status,category ON tasks
WHEN NEW.swarm_status='dynamic' AND NEW.swarm_role IN ('worker','swarm_parent')
 AND (NEW.status IN ('running','queued') OR (NEW.status='pending' AND NEW.category='active'))
 AND NOT (OLD.status IN ('running','queued') OR (OLD.status='pending' AND OLD.category='active'))
BEGIN
 UPDATE tasks SET swarm_config=json_remove(swarm_config,'$.worker_batch_failed')
 WHERE id=CASE WHEN NEW.swarm_role='worker' THEN NEW.parent_task_id ELSE NEW.id END
 AND project_id=NEW.project_id AND swarm_status='dynamic' AND swarm_role='swarm_parent'
 AND json_extract(NULLIF(swarm_config,''),'$.worker_batch_failed')=1
 AND NOT EXISTS (SELECT 1 FROM tasks w WHERE w.parent_task_id=tasks.id AND w.id<>NEW.id
   AND w.swarm_role='worker' AND w.swarm_status='dynamic'
   AND (w.status IN ('running','queued') OR (w.status='pending' AND w.category='active')));
END;
-- +goose StatementEnd

-- A new worker can be inserted already active, without a status transition.
-- +goose StatementBegin
CREATE TRIGGER shared_worker_batch_insert AFTER INSERT ON tasks
WHEN NEW.swarm_status='dynamic' AND NEW.swarm_role='worker'
 AND (NEW.status IN ('running','queued') OR (NEW.status='pending' AND NEW.category='active'))
BEGIN
 UPDATE tasks SET swarm_config=json_remove(swarm_config,'$.worker_batch_failed')
 WHERE id=NEW.parent_task_id AND project_id=NEW.project_id AND swarm_status='dynamic' AND swarm_role='swarm_parent'
 AND json_extract(NULLIF(swarm_config,''),'$.worker_batch_failed')=1
 AND NOT EXISTS (SELECT 1 FROM tasks w WHERE w.parent_task_id=tasks.id AND w.id<>NEW.id
   AND w.swarm_role='worker' AND w.swarm_status='dynamic'
   AND (w.status IN ('running','queued') OR (w.status='pending' AND w.category='active')));
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER shared_worker_batch_insert;
DROP TRIGGER shared_worker_batch_start;
DROP TRIGGER shared_worker_batch_failure;
DROP TRIGGER shared_worker_notification;
DROP TABLE task_mailbox;
