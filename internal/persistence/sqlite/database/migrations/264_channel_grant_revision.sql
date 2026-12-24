-- +goose Up
-- Existing origins record the assignment revision at admission.
ALTER TABLE channel_assignments ADD COLUMN grant_revision INTEGER NOT NULL DEFAULT 1;
UPDATE channel_assignments SET grant_revision = revision;

-- +goose Down
ALTER TABLE channel_assignments DROP COLUMN grant_revision;
