-- +goose Up
-- Keep the original reviewed payload and policy immutable. These revisions
-- advance only when the pending action still requires the same approval.
ALTER TABLE channel_reviews ADD COLUMN x_connection_revision INTEGER;
ALTER TABLE channel_reviews ADD COLUMN x_policy_revision INTEGER;

-- +goose Down
ALTER TABLE channel_reviews DROP COLUMN x_policy_revision;
ALTER TABLE channel_reviews DROP COLUMN x_connection_revision;
