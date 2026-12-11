-- +goose Up
CREATE TABLE task_moves (
 task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 id TEXT NOT NULL UNIQUE,
 destination TEXT NOT NULL,
 target_task_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('preparing','moved'))
);
CREATE TABLE task_move_imports (
 transfer_id TEXT PRIMARY KEY,
 task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 ready INTEGER NOT NULL DEFAULT 0,
 followup_started INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_task_move_import_task ON task_move_imports(task_id,ready);
CREATE TABLE task_handoff_lineage (
 task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 lineage TEXT NOT NULL DEFAULT '[]'
);
-- +goose StatementBegin
CREATE TRIGGER task_move_no_update BEFORE UPDATE ON tasks
WHEN EXISTS(SELECT 1 FROM task_moves WHERE task_id=OLD.id)
BEGIN SELECT RAISE(ABORT, 'Task is moving or has moved to another server. Open its destination to continue.'); END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER task_move_no_execution BEFORE INSERT ON executions
WHEN EXISTS(SELECT 1 FROM task_moves WHERE task_id=NEW.task_id)
BEGIN SELECT RAISE(ABORT, 'Task is moving or has moved to another server. Open its destination to continue.'); END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER task_move_no_input BEFORE INSERT ON thread_inputs
WHEN EXISTS(SELECT 1 FROM task_moves WHERE task_id=NEW.task_id)
BEGIN SELECT RAISE(ABORT, 'Task is moving or has moved to another server. Open its destination to continue.'); END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER task_move_import_no_execution BEFORE INSERT ON executions
WHEN NEW.status IN ('queued','running') AND EXISTS(SELECT 1 FROM task_move_imports WHERE task_id=NEW.task_id AND ready=0)
BEGIN SELECT RAISE(ABORT, 'Task transfer is not finished. Retry the server switch.'); END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_move_import_no_input BEFORE INSERT ON thread_inputs
WHEN EXISTS(SELECT 1 FROM task_move_imports WHERE task_id=NEW.task_id AND ready=0)
BEGIN SELECT RAISE(ABORT, 'Task transfer is not finished. Retry the server switch.'); END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_move_no_delete BEFORE DELETE ON tasks
WHEN EXISTS(SELECT 1 FROM task_moves WHERE task_id=OLD.id)
 OR EXISTS(SELECT 1 FROM task_move_imports WHERE task_id=OLD.id AND ready=0)
BEGIN SELECT RAISE(ABORT, 'Task transfer is not finished. Retry the server switch.'); END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER task_move_no_delete;
DROP TRIGGER task_move_import_no_input;
DROP TRIGGER task_move_import_no_execution;
DROP TRIGGER task_move_no_input;
DROP TRIGGER task_move_no_execution;
DROP TRIGGER task_move_no_update;
DROP TABLE task_handoff_lineage;
DROP TABLE task_move_imports;
DROP TABLE task_moves;
