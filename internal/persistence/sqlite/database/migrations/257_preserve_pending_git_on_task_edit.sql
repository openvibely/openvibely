-- +goose Up
-- Full task edits include status even when the task has not changed state.
DROP TRIGGER task_pr_completion;
-- +goose StatementBegin
CREATE TRIGGER task_pr_completion AFTER UPDATE OF status ON tasks
WHEN NEW.status != OLD.status
BEGIN
 UPDATE tasks SET git_auto_run='',git_auto_error=CASE WHEN NEW.status='failed' THEN NEW.git_auto_error ELSE '' END WHERE id=NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER task_pr_completion;
-- +goose StatementBegin
CREATE TRIGGER task_pr_completion AFTER UPDATE OF status ON tasks
WHEN NEW.status!='running' OR OLD.status!='running'
BEGIN
 UPDATE tasks SET git_auto_run='',git_auto_error=CASE WHEN NEW.status='failed' THEN NEW.git_auto_error ELSE '' END WHERE id=NEW.id;
END;
-- +goose StatementEnd
