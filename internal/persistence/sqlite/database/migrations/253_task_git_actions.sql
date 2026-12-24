-- +goose Up
-- Snapshot the former shared choice once. Keep its original key for rollback.
INSERT OR IGNORE INTO app_settings(key, value)
SELECT 'task:' || t.id || ':changes_action', s.value
FROM tasks t JOIN app_settings s ON s.key = 'project:' || t.project_id || ':changes_action';

-- +goose StatementBegin
CREATE TRIGGER delete_task_git_action AFTER DELETE ON tasks BEGIN
 DELETE FROM app_settings WHERE key = 'task:' || OLD.id || ':changes_action';
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER delete_project_git_actions AFTER DELETE ON projects BEGIN
 DELETE FROM app_settings WHERE instr(key, 'git_action:' || OLD.id || ':') = 1;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER delete_project_git_actions;
DROP TRIGGER delete_task_git_action;
DELETE FROM app_settings WHERE key GLOB 'task:*:changes_action' OR key GLOB 'git_action:*';
