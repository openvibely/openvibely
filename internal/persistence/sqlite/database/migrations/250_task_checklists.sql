-- +goose Up
CREATE TABLE task_checklists (
 task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 items TEXT NOT NULL CHECK(json_valid(items)),
 selected_item_id TEXT NOT NULL,
 collapsed INTEGER NOT NULL,
 revision INTEGER NOT NULL,
 mutation_id TEXT NOT NULL,
 updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- +goose Down
DROP TABLE task_checklists;
