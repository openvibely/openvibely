-- +goose Up
-- Older unassigned rows have no record of whether Auto was explicitly chosen.
ALTER TABLE tasks ADD COLUMN model_selection TEXT NOT NULL DEFAULT 'default'
    CHECK (model_selection IN ('default', 'auto', 'explicit'));
UPDATE tasks SET model_selection = 'explicit' WHERE agent_id IS NOT NULL;

-- Older writers (including automations and foreign key actions) only set agent_id.
-- Keep them consistent without changing Auto when unrelated task fields are saved.
-- +goose StatementBegin
CREATE TRIGGER task_model_selection_insert AFTER INSERT ON tasks
WHEN NEW.agent_id IS NOT NULL AND NEW.model_selection <> 'explicit'
BEGIN
    UPDATE tasks SET model_selection = 'explicit' WHERE id = NEW.id;
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER task_model_selection_update AFTER UPDATE OF agent_id ON tasks
WHEN (NEW.agent_id IS NOT NULL) <> (NEW.model_selection = 'explicit')
BEGIN
    UPDATE tasks SET model_selection = CASE WHEN NEW.agent_id IS NULL THEN 'default' ELSE 'explicit' END WHERE id = NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER task_model_selection_update;
DROP TRIGGER task_model_selection_insert;
ALTER TABLE tasks DROP COLUMN model_selection;
