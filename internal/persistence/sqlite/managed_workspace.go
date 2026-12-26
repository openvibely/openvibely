package sqlite

import "context"

// Credential metadata follows the connection, not individual selected models.
// Token matching serializes this write against disconnect and account replacement.
func (r *LLMConfigRepo) SaveManagedWorkspace(ctx context.Context, configID, connectionID, token, state string) error {
	if connectionID != "" {
		_, err := execBoundSQLite(ctx, r.db, `UPDATE agent_configs SET custom_auth_state_json=? WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND oauth_connection_id=? AND preset_slug='openvibely' AND (provider_connection_id='' OR id IN (SELECT config_id FROM provider_connections)) AND EXISTS(SELECT 1 FROM oauth_connections o WHERE o.id=? AND o.oauth_access_token=? AND o.oauth_needs_reauth=0)`, state, connectionID, connectionID, token)
		return err
	}
	_, err := execBoundSQLite(ctx, r.db, `UPDATE agent_configs SET custom_auth_state_json=? WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id=`+customOAuthOwnerSQL+` AND preset_slug='openvibely' AND oauth_access_token=? AND oauth_needs_reauth=0`, state, configID, token)
	return err
}
