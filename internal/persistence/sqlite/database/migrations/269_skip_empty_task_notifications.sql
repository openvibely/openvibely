-- +goose Up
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

-- +goose Down
DROP TRIGGER skip_empty_task_notifications;
