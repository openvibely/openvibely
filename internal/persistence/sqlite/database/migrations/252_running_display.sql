-- +goose Up
-- Existing executions can still be read without a backfill.
CREATE TABLE execution_display_checkpoints (
 execution_id TEXT NOT NULL REFERENCES executions(id) ON DELETE CASCADE,
 byte_offset INTEGER NOT NULL,
 hash_state BLOB NOT NULL,
 next_scan INTEGER NOT NULL,
 PRIMARY KEY(execution_id, byte_offset)
) WITHOUT ROWID;
CREATE INDEX execution_display_group_ends ON execution_display_groups(execution_id,end_bytes);

-- +goose Down
DROP INDEX execution_display_group_ends;
DROP TABLE execution_display_checkpoints;
