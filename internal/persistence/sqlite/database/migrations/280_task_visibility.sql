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

-- Repair only the underlying lane. Never advance an occurrence or enqueue work.
UPDATE tasks SET category='scheduled'
WHERE category IN ('active','backlog','completed') AND id IN (SELECT task_id FROM schedules);

-- Schedules are also written directly by automation publication and imports.
-- +goose StatementBegin
CREATE TRIGGER schedule_attached AFTER INSERT ON schedules BEGIN
    UPDATE tasks SET category='scheduled' WHERE id=NEW.task_id AND category IN ('active','backlog','completed');
END;
-- +goose StatementEnd
-- Internal execution and recovery writes can also assign a lane. Keep the
-- schedule as its owner without changing status, visibility or run history.
-- +goose StatementBegin
CREATE TRIGGER schedule_preserve_category AFTER UPDATE OF category ON tasks
WHEN NEW.category IN ('active','backlog','completed') AND OLD.category <> NEW.category
    AND EXISTS (SELECT 1 FROM schedules WHERE task_id=NEW.id)
BEGIN
    UPDATE tasks SET category='scheduled' WHERE id=NEW.id;
END;
-- +goose StatementEnd

-- Only the timer reference expires when a schedule is removed. The queued
-- execution and its task still own the admission and clean it up normally.
DROP TRIGGER schedule_delete_withdraw_pending;
CREATE TEMP TABLE saved_admissions AS SELECT * FROM schedule_dispatch_admissions;
DROP TABLE schedule_dispatch_admissions;
CREATE TABLE schedule_dispatch_admissions (
    task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    schedule_id TEXT UNIQUE REFERENCES schedules(id) ON DELETE SET NULL,
    execution_id TEXT UNIQUE REFERENCES executions(id) ON DELETE CASCADE,
    starts_new_context INTEGER NOT NULL DEFAULT 0 CHECK (starts_new_context IN (0, 1)),
    run_as_user_id TEXT NOT NULL DEFAULT ''
);
-- +goose StatementBegin
CREATE TRIGGER schedule_admission_deleted AFTER DELETE ON schedule_dispatch_admissions
BEGIN
    UPDATE executions SET status = 'cancelled', error_message = 'Scheduled admission withdrawn', completed_at = datetime('now')
    WHERE id = OLD.execution_id AND status = 'queued';
END;
-- +goose StatementEnd
INSERT INTO schedule_dispatch_admissions SELECT * FROM saved_admissions;
DROP TABLE saved_admissions;

-- A timer that already reserved this task owns its execution until claim or
-- Stop. Keep its identity and calendar restrictions after removing the timer.
-- Unstarted planners and reservations delegated to a child still withdraw.
-- +goose StatementBegin
CREATE TRIGGER schedule_delete_withdraw_pending BEFORE DELETE ON schedules
BEGIN
    UPDATE tasks SET status = 'cancelled', updated_at = datetime('now')
    WHERE status = 'pending' AND id IN (
        SELECT task_id FROM schedule_dispatch_admissions WHERE schedule_id = OLD.id
          AND (task_id <> OLD.task_id OR execution_id IS NULL)
    );
    DELETE FROM schedule_dispatch_admissions WHERE schedule_id = OLD.id
        AND (task_id <> OLD.task_id OR execution_id IS NULL);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER schedule_detached AFTER DELETE ON schedules BEGIN
    UPDATE tasks SET category = CASE
        WHEN archived_at IS NULL AND trashed_at IS NULL AND (
            status IN ('running','queued') OR (status='pending' AND (
                EXISTS (SELECT 1 FROM schedule_dispatch_admissions WHERE task_id=OLD.task_id)
                OR EXISTS (SELECT 1 FROM automation_task_run_reservations WHERE task_id=OLD.task_id)
            ))
        ) THEN 'active' ELSE 'backlog' END
    WHERE id=OLD.task_id AND category='scheduled'
        AND NOT EXISTS (SELECT 1 FROM schedules WHERE task_id=OLD.task_id);
END;
-- +goose StatementEnd

-- +goose Down
-- The previous schema cannot represent a queued occurrence without a timer.
UPDATE tasks SET status='cancelled', updated_at=datetime('now')
WHERE status='pending' AND id IN (SELECT task_id FROM schedule_dispatch_admissions WHERE schedule_id IS NULL);
DELETE FROM schedule_dispatch_admissions WHERE schedule_id IS NULL;
DROP TRIGGER schedule_detached;
DROP TRIGGER schedule_delete_withdraw_pending;
CREATE TEMP TABLE saved_admissions AS SELECT * FROM schedule_dispatch_admissions;
DROP TABLE schedule_dispatch_admissions;
CREATE TABLE schedule_dispatch_admissions (
    task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    schedule_id TEXT NOT NULL UNIQUE REFERENCES schedules(id) ON DELETE CASCADE,
    execution_id TEXT UNIQUE REFERENCES executions(id) ON DELETE CASCADE,
    starts_new_context INTEGER NOT NULL DEFAULT 0 CHECK (starts_new_context IN (0, 1)),
    run_as_user_id TEXT NOT NULL DEFAULT ''
);
-- +goose StatementBegin
CREATE TRIGGER schedule_admission_deleted AFTER DELETE ON schedule_dispatch_admissions
BEGIN
    UPDATE executions SET status = 'cancelled', error_message = 'Scheduled admission withdrawn', completed_at = datetime('now')
    WHERE id = OLD.execution_id AND status = 'queued';
END;
-- +goose StatementEnd
INSERT INTO schedule_dispatch_admissions SELECT * FROM saved_admissions;
DROP TABLE saved_admissions;

-- +goose StatementBegin
CREATE TRIGGER schedule_delete_withdraw_pending BEFORE DELETE ON schedules
BEGIN
    UPDATE tasks SET status = 'cancelled', updated_at = datetime('now')
    WHERE status = 'pending' AND id IN (
        SELECT task_id FROM schedule_dispatch_admissions WHERE schedule_id = OLD.id
    );
END;
-- +goose StatementEnd

DROP TRIGGER schedule_preserve_category;
DROP TRIGGER schedule_attached;

DROP TRIGGER clear_restored_active;
ALTER TABLE tasks DROP COLUMN restored_active;
DROP TABLE task_pins;
DROP INDEX tasks_trash;
DROP INDEX tasks_archive;
ALTER TABLE tasks DROP COLUMN trashed_at;
ALTER TABLE tasks DROP COLUMN archived_at;
