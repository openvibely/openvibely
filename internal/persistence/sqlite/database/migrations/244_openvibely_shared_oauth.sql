-- +goose Up
-- +goose NO TRANSACTION

PRAGMA foreign_keys=OFF;
BEGIN IMMEDIATE;



CREATE TABLE oauth_connections_rebuild (
    id                  TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    provider            TEXT NOT NULL CHECK (provider IN ('openai', 'anthropic', 'gemini', 'openai_compatible')),
    name                TEXT NOT NULL DEFAULT '',
    oauth_access_token  TEXT NOT NULL DEFAULT '',
    oauth_refresh_token TEXT NOT NULL DEFAULT '',
    oauth_expires_at    INTEGER NOT NULL DEFAULT 0,
    oauth_account_id    TEXT NOT NULL DEFAULT '',
    oauth_needs_reauth  INTEGER NOT NULL DEFAULT 0 CHECK (oauth_needs_reauth IN (0, 1)),
    oauth_revision      INTEGER NOT NULL DEFAULT 0,
    refresh_lease_owner TEXT NOT NULL DEFAULT '',
    refresh_lease_until INTEGER NOT NULL DEFAULT 0,
    created_at          DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at          DATETIME NOT NULL DEFAULT (datetime('now')),
    oauth_provider_display_name TEXT NOT NULL DEFAULT '',
    oauth_principal_hash TEXT NOT NULL DEFAULT '',
    oauth_principal_verified INTEGER NOT NULL DEFAULT 0 CHECK (oauth_principal_verified IN (0, 1))
);
INSERT INTO oauth_connections_rebuild (id, provider, name, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id, oauth_needs_reauth, oauth_revision, refresh_lease_owner, refresh_lease_until, created_at, updated_at, oauth_provider_display_name, oauth_principal_hash, oauth_principal_verified)
SELECT id, provider, name, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id, oauth_needs_reauth, oauth_revision, refresh_lease_owner, refresh_lease_until, created_at, updated_at, oauth_provider_display_name, oauth_principal_hash, oauth_principal_verified FROM oauth_connections;
DROP TABLE oauth_connections;
ALTER TABLE oauth_connections_rebuild RENAME TO oauth_connections;
CREATE INDEX idx_oauth_connections_provider_name ON oauth_connections(provider, name COLLATE NOCASE, id);
CREATE INDEX idx_oauth_connections_provider_verified_principal
ON oauth_connections(provider, oauth_principal_hash, id)
WHERE oauth_principal_verified = 1 AND oauth_principal_hash != '';


-- Preserve each existing sign-in as its own credential owner. Account identity
-- alone is not proof that rotating tokens can be consolidated.
INSERT INTO oauth_connections (id, provider, name, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id, oauth_needs_reauth, oauth_revision)
SELECT lower(hex(randomblob(16))), provider, 'OpenVibely: ' || id, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id, oauth_needs_reauth, oauth_config_revision
FROM agent_configs WHERE provider = 'openai_compatible' AND preset_slug = 'openvibely' AND base_url = 'https://openvibely.ai/inference/v1' AND auth_method = 'oauth' AND COALESCE(oauth_connection_id, '') = '';
UPDATE agent_configs SET oauth_connection_id = (SELECT id FROM oauth_connections WHERE provider = 'openai_compatible' AND name = 'OpenVibely: ' || agent_configs.id)
WHERE provider = 'openai_compatible' AND preset_slug = 'openvibely' AND base_url = 'https://openvibely.ai/inference/v1' AND auth_method = 'oauth' AND COALESCE(oauth_connection_id, '') = '';
UPDATE oauth_connections SET name = (SELECT name FROM agent_configs WHERE oauth_connection_id = oauth_connections.id LIMIT 1) WHERE provider = 'openai_compatible';
UPDATE agent_configs SET oauth_access_token = '', oauth_refresh_token = '', oauth_expires_at = 0, oauth_account_id = '', oauth_needs_reauth = 0 WHERE provider = 'openai_compatible' AND oauth_connection_id IS NOT NULL;
COMMIT;
PRAGMA foreign_keys=ON;

-- +goose Down
-- Keep the expanded provider constraint so rollback does not rebuild a table
-- referenced by existing credentials; rehydrate legacy model ownership.
UPDATE agent_configs SET
 oauth_access_token = (SELECT oauth_access_token FROM oauth_connections WHERE id = agent_configs.oauth_connection_id),
 oauth_refresh_token = (SELECT oauth_refresh_token FROM oauth_connections WHERE id = agent_configs.oauth_connection_id),
 oauth_expires_at = (SELECT oauth_expires_at FROM oauth_connections WHERE id = agent_configs.oauth_connection_id),
 oauth_account_id = (SELECT oauth_account_id FROM oauth_connections WHERE id = agent_configs.oauth_connection_id),
 oauth_needs_reauth = (SELECT oauth_needs_reauth FROM oauth_connections WHERE id = agent_configs.oauth_connection_id),
 oauth_config_revision = (SELECT oauth_revision FROM oauth_connections WHERE id = agent_configs.oauth_connection_id),
 oauth_connection_id = NULL
WHERE provider = 'openai_compatible' AND oauth_connection_id IS NOT NULL;
DELETE FROM oauth_connections WHERE provider = 'openai_compatible';
