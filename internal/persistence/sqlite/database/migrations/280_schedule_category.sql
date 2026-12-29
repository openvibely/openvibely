-- +goose Up
-- Repair only the underlying lane. Never advance an occurrence or enqueue work.
UPDATE tasks SET category='scheduled'
WHERE category IN ('active','backlog','completed') AND id IN (SELECT task_id FROM schedules);

-- Schedules are also written directly by automation publication and imports.
-- +goose StatementBegin
CREATE TRIGGER schedule_attached AFTER INSERT ON schedules BEGIN
    UPDATE tasks SET category='scheduled' WHERE id=NEW.task_id AND category IN ('active','backlog','completed');
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER schedule_detached AFTER DELETE ON schedules BEGIN
    UPDATE tasks SET category='backlog' WHERE id=OLD.task_id AND category='scheduled'
        AND NOT EXISTS (SELECT 1 FROM schedules WHERE task_id=OLD.task_id);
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

-- +goose Down
DROP TRIGGER schedule_preserve_category;
DROP TRIGGER schedule_detached;
DROP TRIGGER schedule_attached;
