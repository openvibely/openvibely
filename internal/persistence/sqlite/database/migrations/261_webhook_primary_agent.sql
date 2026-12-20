-- +goose Up
ALTER TABLE webhook_endpoints ADD COLUMN agent_definition_id TEXT REFERENCES agents(id) ON DELETE SET NULL;

-- Execution used the first assignment, even when positions had gaps.
UPDATE webhook_endpoints SET agent_definition_id = (
    SELECT agent_definition_id FROM webhook_endpoint_agents
    WHERE webhook_endpoint_id = webhook_endpoints.id
    ORDER BY position, rowid LIMIT 1
);
DROP TABLE webhook_endpoint_agents;

-- +goose Down
CREATE TABLE webhook_endpoint_agents (
    webhook_endpoint_id TEXT NOT NULL REFERENCES webhook_endpoints(id) ON DELETE CASCADE,
    agent_definition_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    position INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (webhook_endpoint_id, agent_definition_id)
);
CREATE INDEX idx_webhook_endpoint_agents_endpoint ON webhook_endpoint_agents(webhook_endpoint_id);
INSERT INTO webhook_endpoint_agents (webhook_endpoint_id, agent_definition_id)
SELECT id, agent_definition_id FROM webhook_endpoints WHERE agent_definition_id IS NOT NULL;
ALTER TABLE webhook_endpoints DROP COLUMN agent_definition_id;
