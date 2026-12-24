-- +goose Up
-- Explicit tool steers expire with their target execution, including on restart.
ALTER TABLE thread_inputs ADD COLUMN steering_only INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE thread_inputs DROP COLUMN steering_only;
