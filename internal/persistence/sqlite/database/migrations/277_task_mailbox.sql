-- +goose Up
-- Mail is model input only. It must never satisfy a thread queue admission query.
CREATE TABLE task_mailbox (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 recipient TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 sender TEXT NOT NULL,
 kind TEXT NOT NULL,
 body TEXT NOT NULL DEFAULT ''
);
CREATE INDEX task_mailbox_recipient ON task_mailbox(recipient,id);
-- +goose StatementBegin
CREATE TRIGGER shared_worker_notification AFTER UPDATE OF status ON tasks
WHEN NEW.swarm_role='worker' AND NEW.swarm_status='dynamic'
 AND NEW.status IN ('completed','failed','cancelled') AND OLD.status<>NEW.status
BEGIN
 INSERT INTO task_mailbox(recipient,sender,kind)
 SELECT id,NEW.id,NEW.status FROM tasks WHERE id=NEW.parent_task_id
 AND project_id=NEW.project_id AND swarm_status='dynamic' AND swarm_role='swarm_parent';
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER shared_worker_notification;
DROP TABLE task_mailbox;
