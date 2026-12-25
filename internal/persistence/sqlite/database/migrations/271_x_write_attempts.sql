-- +goose Up
-- Keep previous keys as fingerprints, including unresolved pre-upgrade writes.
ALTER TABLE x_effects ADD COLUMN fingerprint TEXT;
ALTER TABLE x_effects ADD COLUMN reply_key TEXT;
ALTER TABLE x_effects ADD COLUMN project_id TEXT;
ALTER TABLE x_effects ADD COLUMN operation TEXT;
ALTER TABLE x_effects ADD COLUMN attempt TEXT;
UPDATE x_effects SET fingerprint=key;
UPDATE x_effects SET reply_key=key WHERE key LIKE 'reply/%';
CREATE INDEX x_effects_fingerprint ON x_effects(fingerprint);
CREATE UNIQUE INDEX x_effects_reply ON x_effects(reply_key) WHERE reply_key IS NOT NULL;
-- +goose Down
DROP INDEX x_effects_reply;
DROP INDEX x_effects_fingerprint;
ALTER TABLE x_effects DROP COLUMN attempt;
ALTER TABLE x_effects DROP COLUMN operation;
ALTER TABLE x_effects DROP COLUMN project_id;
ALTER TABLE x_effects DROP COLUMN reply_key;
ALTER TABLE x_effects DROP COLUMN fingerprint;
