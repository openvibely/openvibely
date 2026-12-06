-- +goose Up
CREATE TABLE provider_connections (
 id TEXT PRIMARY KEY,
 name TEXT NOT NULL,
 config_id TEXT NOT NULL REFERENCES agent_configs(id) ON DELETE RESTRICT,
 catalog_json TEXT NOT NULL DEFAULT '[]',
 catalog_source TEXT NOT NULL DEFAULT 'bundled',
 fetched_at DATETIME,
 last_error TEXT NOT NULL DEFAULT '',
 created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
ALTER TABLE agent_configs ADD COLUMN provider_connection_id TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_configs ADD COLUMN discovery_visible INTEGER NOT NULL DEFAULT 1;
ALTER TABLE agent_configs ADD COLUMN discovered_model_json TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_agent_configs_provider_connection ON agent_configs(provider_connection_id);

-- Shared OAuth identities are already verified by the existing connection store.
-- API-key configs only coalesce when credentials AND endpoint settings match.
-- Anonymous local endpoints likewise group by their full endpoint configuration.
INSERT INTO provider_connections (id,name,config_id)
 SELECT 'provider-' || MIN(a.id),
 COALESCE(NULLIF(MAX(c.name),''), MIN(a.name)), MIN(a.id)
 FROM agent_configs a LEFT JOIN oauth_connections c ON c.id = a.oauth_connection_id
 WHERE a.provider NOT IN ('mixture','test')
 GROUP BY a.provider, a.auth_method,
 CASE WHEN COALESCE(a.oauth_connection_id,'') != '' THEN a.oauth_connection_id
      WHEN a.auth_method = 'oauth' THEN a.id ELSE '' END,
 a.api_key, a.ollama_base_url, a.base_url, a.models_url, a.preset_slug,
 a.auth_header_name, a.auth_header_value_prefix, a.extra_headers_json,
 a.oauth_client_id, a.oauth_authorize_url, a.oauth_token_url, a.custom_auth_config_json;

UPDATE agent_configs AS a SET provider_connection_id = COALESCE((
 SELECT p.id FROM provider_connections p JOIN agent_configs seed ON seed.id=p.config_id
 WHERE seed.provider=a.provider AND seed.auth_method=a.auth_method
 AND CASE WHEN COALESCE(a.oauth_connection_id,'') != '' THEN seed.oauth_connection_id=a.oauth_connection_id
          WHEN a.auth_method='oauth' THEN seed.id=a.id ELSE 1 END
 AND seed.api_key=a.api_key AND seed.ollama_base_url=a.ollama_base_url
 AND seed.base_url=a.base_url AND seed.models_url=a.models_url AND seed.preset_slug=a.preset_slug
 AND seed.auth_header_name=a.auth_header_name AND seed.auth_header_value_prefix=a.auth_header_value_prefix
 AND seed.extra_headers_json=a.extra_headers_json AND seed.oauth_client_id=a.oauth_client_id
 AND seed.oauth_authorize_url=a.oauth_authorize_url AND seed.oauth_token_url=a.oauth_token_url
 AND seed.custom_auth_config_json=a.custom_auth_config_json
 LIMIT 1), '');

-- Keep each connection's existing selections as its initial offline catalog.
UPDATE provider_connections AS p SET catalog_source='saved', catalog_json=(
 SELECT json_group_array(json_object('id',model,'name',model,'visible',json('true')))
 FROM (SELECT DISTINCT model FROM agent_configs WHERE provider_connection_id=p.id)
);

ALTER TABLE provider_connections ADD COLUMN discovery_revision INTEGER NOT NULL DEFAULT 0;
-- +goose StatementBegin
CREATE TRIGGER provider_discovery_config_revision AFTER UPDATE OF provider,auth_method,api_key,oauth_connection_id,oauth_access_token,oauth_refresh_token,oauth_account_id,oauth_needs_reauth,oauth_config_revision,base_url,models_url,ollama_base_url,preset_slug,transport,auth_header_name,auth_header_value_prefix,extra_headers_json,custom_auth_config_json,custom_auth_state_json,oauth_client_id,oauth_client_secret,oauth_authorize_url,oauth_token_url,oauth_scopes ON agent_configs
BEGIN
 UPDATE provider_connections SET discovery_revision=discovery_revision+1 WHERE config_id=NEW.id;
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER provider_discovery_oauth_revision AFTER UPDATE ON oauth_connections
BEGIN
 UPDATE provider_connections SET discovery_revision=discovery_revision+1 WHERE config_id IN (SELECT id FROM agent_configs WHERE oauth_connection_id=NEW.id);
END;
-- +goose StatementEnd

-- The provider anchor owns legacy custom OAuth credentials. Keep every model ID
-- and reference, but discard stale credential copies on discovered siblings.
UPDATE agent_configs SET oauth_access_token='',oauth_refresh_token='',oauth_expires_at=0,
 oauth_account_id='',oauth_needs_reauth=0,oauth_config_revision=0,
 oauth_client_secret='',custom_auth_state_json=''
WHERE provider='openai_compatible' AND auth_method='oauth' AND COALESCE(oauth_connection_id,'')=''
 AND EXISTS(SELECT 1 FROM provider_connections p WHERE p.id=agent_configs.provider_connection_id AND p.config_id!=agent_configs.id);

DELETE FROM oauth_refresh_leases WHERE config_id IN (
 SELECT a.id FROM agent_configs a JOIN provider_connections p ON p.id=a.provider_connection_id
 WHERE a.id!=p.config_id AND a.provider='openai_compatible' AND a.auth_method='oauth' AND COALESCE(a.oauth_connection_id,'')=''
);

-- +goose Down
-- Older code reads per-model credentials; restore them from the current owner.
UPDATE agent_configs AS a SET
 (oauth_access_token,oauth_refresh_token,oauth_expires_at,oauth_account_id,oauth_needs_reauth,oauth_config_revision,oauth_client_secret,custom_auth_state_json)=
 (SELECT anchor.oauth_access_token,anchor.oauth_refresh_token,anchor.oauth_expires_at,anchor.oauth_account_id,anchor.oauth_needs_reauth,anchor.oauth_config_revision,anchor.oauth_client_secret,anchor.custom_auth_state_json
 FROM provider_connections p JOIN agent_configs anchor ON anchor.id=p.config_id WHERE p.id=a.provider_connection_id)
WHERE a.provider='openai_compatible' AND a.auth_method='oauth' AND COALESCE(a.oauth_connection_id,'')=''
 AND EXISTS(SELECT 1 FROM provider_connections p WHERE p.id=a.provider_connection_id AND p.config_id!=a.id);

DROP TRIGGER provider_discovery_oauth_revision;
DROP TRIGGER provider_discovery_config_revision;
ALTER TABLE provider_connections DROP COLUMN discovery_revision;

DROP INDEX idx_agent_configs_provider_connection;
ALTER TABLE agent_configs DROP COLUMN discovered_model_json;
ALTER TABLE agent_configs DROP COLUMN discovery_visible;
ALTER TABLE agent_configs DROP COLUMN provider_connection_id;
DROP TABLE provider_connections;
