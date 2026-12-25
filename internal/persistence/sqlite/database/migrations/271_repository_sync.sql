-- +goose Up
ALTER TABLE projects ADD COLUMN repository_sync TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(repository_sync));

-- +goose Down
ALTER TABLE projects DROP COLUMN repository_sync;
