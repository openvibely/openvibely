package sqlite

import (
	"context"
	"strings"
)

// Legacy custom OAuth has no oauth_connections row. Its provider's anchor
// configuration owns the credentials; model IDs continue to identify selections.
const customOAuthOwnerSQL = `(SELECT COALESCE(p.config_id,a.id) FROM agent_configs a
 LEFT JOIN provider_connections p ON p.id=a.provider_connection_id AND p.org_id=a.org_id
 AND a.provider='openai_compatible' AND a.auth_method='oauth'
 AND COALESCE(a.oauth_connection_id,'')=''
 WHERE a.id=? AND a.org_id=agent_configs.org_id)`

func customOAuthOwnerColumns(columns string) string {
	for _, field := range []string{"oauth_access_token", "oauth_refresh_token", "oauth_expires_at", "oauth_account_id", "oauth_needs_reauth", "oauth_config_revision", "oauth_client_id", "oauth_client_secret", "oauth_authorize_url", "oauth_token_url", "oauth_scopes", "token_exchange_format", "token_refresh_format"} {
		condition := `pc.id=a.provider_connection_id AND a.provider='openai_compatible' AND a.auth_method='oauth'`
		switch field {
		case "oauth_access_token", "oauth_refresh_token", "oauth_expires_at", "oauth_account_id", "oauth_needs_reauth", "oauth_config_revision":
			// Shared accounts hydrate credentials from oauth_connections instead.
			condition += ` AND COALESCE(a.oauth_connection_id,'')=''`
		}
		// OAuth request settings always belong to the provider, including after
		// a guest upgrades to a shared account. Existing model rows may still
		// contain the empty settings cloned during guest discovery.
		projection := `COALESCE((SELECT anchor.` + field + ` FROM provider_connections pc JOIN agent_configs anchor ON anchor.id=pc.config_id WHERE ` + condition + `),a.` + field + `)`
		columns = strings.ReplaceAll(columns, "a."+field+",", projection+",")
	}
	return columns
}

func (r *LLMConfigRepo) customOAuthOwner(ctx context.Context, id string) (string, error) {
	var owner string
	err := r.db.QueryRowContext(ctx, catalogScope(ctx)+`SELECT `+customOAuthOwnerSQL+` FROM agent_configs WHERE id=?`, id, id).Scan(&owner)
	return owner, err
}
