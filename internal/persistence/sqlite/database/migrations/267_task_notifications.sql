-- +goose Up
CREATE TABLE task_subscriptions (
 task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 PRIMARY KEY(task_id,user_id)
);
ALTER TABLE alerts ADD COLUMN personal INTEGER NOT NULL DEFAULT 0;
CREATE TABLE alert_recipients (
 alert_id TEXT NOT NULL REFERENCES alerts(id) ON DELETE CASCADE,
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 PRIMARY KEY(alert_id,user_id)
);
CREATE INDEX alert_recipients_user ON alert_recipients(user_id,alert_id);
CREATE TABLE alert_reads (
 alert_id TEXT NOT NULL REFERENCES alerts(id) ON DELETE CASCADE,
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 PRIMARY KEY(alert_id,user_id)
);
-- Preserve historical read state for existing users only. New alerts have independent read receipts.
INSERT INTO alert_reads SELECT a.id,u.id FROM alerts a CROSS JOIN users u WHERE a.is_read=1;
CREATE VIEW task_notification_access AS
 SELECT t.id task_id,t.project_id,t.title,u.id user_id,u.username
 FROM tasks t JOIN project_organizations po ON po.project_id=t.project_id
 JOIN org_memberships om ON om.org_id=po.org_id
 JOIN users u ON u.id=om.user_id AND u.disabled=0
 LEFT JOIN project_members pm ON pm.project_id=t.project_id AND pm.user_id=u.id
 WHERE t.category NOT IN ('chat','page_chat') AND (om.role IN ('owner','admin') OR po.owner_user_id=u.id OR pm.role IN ('viewer','editor','maintainer'));

-- Only subscribe the recorded author. A run-as identity can change on follow-up.
INSERT OR IGNORE INTO task_subscriptions(task_id,user_id)
SELECT t.id, t.author_user_id FROM tasks t JOIN task_notification_access a
 ON a.task_id=t.id AND a.user_id=t.author_user_id;

-- The task store stamps the author once, within the creation transaction.
-- +goose StatementBegin
CREATE TRIGGER task_follow_creator AFTER UPDATE OF author_user_id ON tasks
WHEN OLD.author_user_id='' AND NEW.author_user_id<>''
BEGIN
 INSERT OR IGNORE INTO task_subscriptions(task_id,user_id)
 SELECT task_id,user_id FROM task_notification_access
 WHERE task_id=NEW.id AND user_id=NEW.author_user_id;
END;
-- +goose StatementEnd

-- Covers both the execution/question triggers and alerts written by the service.
-- +goose StatementBegin
CREATE TRIGGER skip_empty_task_notifications BEFORE INSERT ON alerts
WHEN NEW.task_id IS NOT NULL AND NEW.source IN ('task_subscription','task_execution','skill_dependency_approval')
 AND NOT EXISTS (
  SELECT 1 FROM task_subscriptions s JOIN task_notification_access a
   ON a.task_id=s.task_id AND a.user_id=s.user_id WHERE s.task_id=NEW.task_id
 )
BEGIN
 SELECT RAISE(IGNORE);
END;
-- +goose StatementEnd

-- Keep receipt creation in the same transaction as the event. No dropped notifications
-- between persisting an execution/question and publishing its live UI update.
-- +goose StatementBegin
CREATE TRIGGER task_alert_recipients AFTER INSERT ON alerts
WHEN NEW.task_id IS NOT NULL AND NEW.source IN ('task_subscription','task_execution','skill_dependency_approval')
BEGIN
 UPDATE alerts SET personal=1 WHERE id=NEW.id;
 INSERT INTO alert_recipients SELECT NEW.id,s.user_id FROM task_subscriptions s
 JOIN task_notification_access a ON a.task_id=s.task_id AND a.user_id=s.user_id WHERE s.task_id=NEW.task_id;
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER task_execution_notification AFTER UPDATE OF status ON executions
WHEN NEW.status IN ('completed','failed') AND OLD.status<>NEW.status
BEGIN
 INSERT OR IGNORE INTO alerts(id,project_id,task_id,execution_id,type,severity,title,message,source,idempotency_key,personal)
 SELECT lower(hex(randomblob(16))),t.project_id,t.id,NEW.id,
 CASE NEW.status WHEN 'failed' THEN 'task_failed' ELSE 'custom' END,
 CASE NEW.status WHEN 'failed' THEN 'error' ELSE 'info' END,
 CASE NEW.status WHEN 'failed' THEN 'Task failed: ' ELSE 'Task completed: ' END || t.title,
 CASE NEW.status WHEN 'failed' THEN NEW.error_message ELSE '' END,
 'task_subscription','task-event:' || NEW.status || ':' || NEW.id,1
 FROM tasks t WHERE t.id=NEW.task_id AND t.category NOT IN ('chat','page_chat');
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER task_question_notification AFTER INSERT ON chat_input_requests
WHEN NEW.status='pending'
BEGIN
 INSERT INTO alerts(id,project_id,task_id,execution_id,type,severity,title,message,source,idempotency_key,personal)
 SELECT lower(hex(randomblob(16))),t.project_id,t.id,e.id,'task_needs_followup','info',
 'Input needed: ' || t.title,'Open the task to answer the request.','task_subscription','task-question:' || NEW.id,1
 FROM executions e JOIN tasks t ON t.id=e.task_id WHERE e.id=NEW.execution_id AND t.category NOT IN ('chat','page_chat');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER task_question_notification;
DROP TRIGGER task_execution_notification;
DROP TRIGGER task_alert_recipients;
DROP TRIGGER skip_empty_task_notifications;
DROP TRIGGER task_follow_creator;
DELETE FROM alerts WHERE personal=1;
DROP VIEW task_notification_access;
DROP TABLE alert_reads;
DROP TABLE alert_recipients;
ALTER TABLE alerts DROP COLUMN personal;
DROP TABLE task_subscriptions;
