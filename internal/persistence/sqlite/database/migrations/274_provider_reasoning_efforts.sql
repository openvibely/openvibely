-- +goose Up
-- Each model's catalog defines the allowed efforts. Replace only the constrained
-- column and suspend the timestamp trigger while copying existing values.
DROP TRIGGER update_agent_configs_timestamp;
ALTER TABLE agent_configs ADD COLUMN catalog_effort TEXT NOT NULL DEFAULT '';
UPDATE agent_configs SET catalog_effort = reasoning_effort WHERE reasoning_effort != '';
ALTER TABLE agent_configs DROP COLUMN reasoning_effort;
ALTER TABLE agent_configs RENAME COLUMN catalog_effort TO reasoning_effort;

-- +goose StatementBegin
CREATE TRIGGER update_agent_configs_timestamp AFTER UPDATE ON agent_configs
FOR EACH ROW BEGIN
    UPDATE agent_configs SET updated_at = datetime('now') WHERE id = OLD.id;
END;
-- +goose StatementEnd

-- +goose Down
-- Fall back to the model default for levels the previous schema cannot store.
DROP TRIGGER update_agent_configs_timestamp;
ALTER TABLE agent_configs ADD COLUMN legacy_effort TEXT NOT NULL DEFAULT ''
    CHECK (legacy_effort IN ('', 'low', 'medium', 'high', 'xhigh', 'max'));
UPDATE agent_configs SET legacy_effort = reasoning_effort
    WHERE reasoning_effort IN ('low', 'medium', 'high', 'xhigh', 'max');
ALTER TABLE agent_configs DROP COLUMN reasoning_effort;
ALTER TABLE agent_configs RENAME COLUMN legacy_effort TO reasoning_effort;

-- +goose StatementBegin
CREATE TRIGGER update_agent_configs_timestamp AFTER UPDATE ON agent_configs
FOR EACH ROW BEGIN
    UPDATE agent_configs SET updated_at = datetime('now') WHERE id = OLD.id;
END;
-- +goose StatementEnd
