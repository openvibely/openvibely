package sqlite

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// BootstrapManagedGuest reserves one permanent OpenVibely connection atomically.
// Only an empty first setup receives guest access; existing accounts are reused.
func (r *LLMConfigRepo) BootstrapManagedGuest(ctx context.Context) error {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := requireCredentialActor(ctx, tx); err != nil {
		return err
	}
	// Reuse a stable existing connection without changing its credentials or models.
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT p.id FROM provider_connections p JOIN agent_configs a ON a.id=p.config_id WHERE a.preset_slug='openvibely' ORDER BY (p.id=COALESCE((SELECT value FROM app_settings WHERE key='builtin_openvibely_provider'),'')) DESC,p.created_at,p.id LIMIT 1`).Scan(&existing)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if existing != "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES('builtin_openvibely_provider',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, existing)
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	var count, initialized int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_configs`).Scan(&count); err != nil {
		return err
	}
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_settings WHERE key='managed_guest_initialized'`).Scan(&initialized); err != nil {
		return err
	}
	scopes, name, status := "", "OpenVibely", "Sign in to connect"
	if count == 0 && initialized == 0 {
		scopes, name, status = "openvibely:guest", "OpenVibely · Free guest", "Connecting to free models…"
	}
	id, providerID := persistence.NewID(), persistence.NewID()
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_configs(id,name,provider,model,auth_method,oauth_scopes,base_url,models_url,transport,preset_slug,max_tokens,provider_connection_id,discovery_visible) VALUES(?, ?, ?, 'pending-discovery', ?, ?, 'https://openvibely.ai/inference/v1','https://openvibely.ai/inference/v1/models','chat_completions','openvibely',0,?,0)`, id, name, models.ProviderOpenAICompatible, models.AuthMethodOAuth, scopes, providerID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO provider_connections(id,name,config_id,last_error) VALUES(?,'OpenVibely',?,?)`, providerID, id, status)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES('managed_guest_initialized','true') ON CONFLICT(key) DO NOTHING`)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES('builtin_openvibely_provider',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, providerID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Bind revocation to the actual bearer, not merely the provider generation. An
// older in-flight response must not revoke a replacement token or signed-in account.
func (r *LLMConfigRepo) MarkManagedGuestRevoked(ctx context.Context, id string, revision int64, token string) (bool, error) {
	result, err := execBoundSQLite(ctx, r.db, `UPDATE agent_configs SET oauth_needs_reauth=1 WHERE id=`+customOAuthOwnerSQL+` AND oauth_scopes='openvibely:guest' AND oauth_config_revision=? AND oauth_access_token=?`, id, revision, token)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
