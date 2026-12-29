-- +goose Up
-- Only the timer reference expires when a schedule is removed. The queued
-- execution and its task still own the admission and clean it up normally.
DROP TRIGGER schedule_detached;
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

-- +goose StatementBegin
CREATE TRIGGER schedule_detached AFTER DELETE ON schedules BEGIN
    UPDATE tasks SET category='backlog' WHERE id=OLD.task_id AND category='scheduled'
        AND NOT EXISTS (SELECT 1 FROM schedules WHERE task_id=OLD.task_id);
END;
-- +goose StatementEnd
