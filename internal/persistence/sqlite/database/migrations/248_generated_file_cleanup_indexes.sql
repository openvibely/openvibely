-- +goose Up
-- Cleanup collects files by execution before deletion, then checks surviving paths.
CREATE INDEX idx_generated_files_execution_id ON generated_files(execution_id);
CREATE INDEX idx_generated_files_file_path ON generated_files(file_path);

-- +goose Down
DROP INDEX idx_generated_files_file_path;
DROP INDEX idx_generated_files_execution_id;
