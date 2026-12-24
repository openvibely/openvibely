-- +goose Up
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

-- +goose Down
-- Keep user preferences, which can no longer be distinguished from defaults.
DROP TRIGGER task_follow_creator;
