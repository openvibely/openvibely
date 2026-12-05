-- +goose Up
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
