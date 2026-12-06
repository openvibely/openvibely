package sqlite

import (
	"context"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// BootstrapManagedGuest reserves the initial provider atomically. Concurrent
// startup or a user adding a provider cannot replace an existing configuration.
func (r *LLMConfigRepo) BootstrapManagedGuest(ctx context.Context) error {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := requireCredentialActor(ctx, tx); err != nil {
		return err
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_configs`).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return nil
	}
	// An explicit removal should not recreate the guest on the next launch.
	var removed int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_settings WHERE key='managed_guest_initialized'`).Scan(&removed); err != nil {
		return err
	}
	if removed != 0 {
		return nil
	}
	id, providerID := persistence.NewID(), persistence.NewID()
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_configs(id,name,provider,model,auth_method,oauth_scopes,base_url,models_url,transport,preset_slug,max_tokens,provider_connection_id,discovery_visible) VALUES(?, 'OpenVibely · Free guest', ?, 'pending-discovery', ?, 'openvibely:guest', 'https://openvibely.ai/inference/v1','https://openvibely.ai/inference/v1/models','chat_completions','openvibely',0,?,0)`, id, models.ProviderOpenAICompatible, models.AuthMethodOAuth, providerID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO provider_connections(id,name,config_id,last_error) VALUES(?,'OpenVibely',?,'Connecting to free models…')`, providerID, id)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES('managed_guest_initialized','true')`)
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
