-- +goose Up
-- Keep receipts across multiple handoffs of the same task (including round trips).
ALTER TABLE task_move_imports RENAME TO old_task_move_imports;
CREATE TABLE task_move_imports (
 transfer_id TEXT PRIMARY KEY,
 task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 ready INTEGER NOT NULL DEFAULT 0
);
INSERT INTO task_move_imports SELECT * FROM old_task_move_imports;
DROP TABLE old_task_move_imports;
CREATE INDEX idx_task_move_import_task ON task_move_imports(task_id,ready);
CREATE TABLE task_handoff_lineage (
 task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 lineage TEXT NOT NULL DEFAULT '[]'
);
DROP TRIGGER task_move_import_no_execution;
DROP TRIGGER task_move_import_no_input;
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

-- +goose Down
DROP TABLE task_handoff_lineage;
-- Receipts are deliberately retained; old binaries can read them.
