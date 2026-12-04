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

-- +goose Down
DROP INDEX idx_agent_configs_provider_connection;
ALTER TABLE agent_configs DROP COLUMN discovered_model_json;
ALTER TABLE agent_configs DROP COLUMN discovery_visible;
ALTER TABLE agent_configs DROP COLUMN provider_connection_id;
DROP TABLE provider_connections;
