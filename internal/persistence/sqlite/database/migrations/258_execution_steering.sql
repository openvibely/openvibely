-- +goose Up
ALTER TABLE executions ADD COLUMN steering_closed INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE executions DROP COLUMN steering_closed;
