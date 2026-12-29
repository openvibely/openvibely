-- +goose Up
ALTER TABLE tasks ADD COLUMN archived_at DATETIME;
ALTER TABLE tasks ADD COLUMN trashed_at DATETIME;
-- A restored cancelled or failed task keeps its Active lane until its
-- next status/category transition, including transitions outside TaskRepo.
ALTER TABLE tasks ADD COLUMN restored_active INTEGER NOT NULL DEFAULT 0;
-- +goose StatementBegin
CREATE TRIGGER clear_restored_active AFTER UPDATE OF category,status ON tasks
WHEN NEW.restored_active=1 AND (NEW.category<>OLD.category OR NEW.status<>OLD.status)
BEGIN
    UPDATE tasks SET restored_active=0 WHERE id=NEW.id;
END;
-- +goose StatementEnd
CREATE INDEX tasks_archive ON tasks(project_id, archived_at DESC) WHERE archived_at IS NOT NULL AND trashed_at IS NULL;
CREATE INDEX tasks_trash ON tasks(trashed_at) WHERE trashed_at IS NOT NULL;
CREATE TABLE task_pins (
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    PRIMARY KEY (task_id, user_id)
);

-- +goose Down
DROP TRIGGER clear_restored_active;
ALTER TABLE tasks DROP COLUMN restored_active;
DROP TABLE task_pins;
DROP INDEX tasks_trash;
DROP INDEX tasks_archive;
ALTER TABLE tasks DROP COLUMN trashed_at;
ALTER TABLE tasks DROP COLUMN archived_at;
