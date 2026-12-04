-- +goose Up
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
-- +goose Down
DROP TRIGGER provider_discovery_oauth_revision;
DROP TRIGGER provider_discovery_config_revision;
ALTER TABLE provider_connections DROP COLUMN discovery_revision;
