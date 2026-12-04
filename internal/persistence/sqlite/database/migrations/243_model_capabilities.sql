-- +goose Up
ALTER TABLE agent_configs ADD COLUMN model_capabilities_json TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE agent_configs DROP COLUMN model_capabilities_json;
