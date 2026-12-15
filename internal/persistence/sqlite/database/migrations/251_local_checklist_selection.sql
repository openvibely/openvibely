-- +goose Up
ALTER TABLE task_checklists DROP COLUMN selected_item_id;

-- +goose Down
ALTER TABLE task_checklists ADD COLUMN selected_item_id TEXT NOT NULL DEFAULT '';
