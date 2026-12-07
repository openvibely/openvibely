package sqlite

import (
	"context"
	"database/sql"
	"fmt"
)

// Explicit removal follows the same reference cleanup as model deletion. Active
// work and mixtures must be reassigned first; a refresh never calls this method.
func (r *LLMConfigRepo) DeleteProviderConnection(ctx context.Context, id string) error {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return err
	}
	defer cleanup()
	if err = requireCredentialActor(ctx, tx); err != nil {
		return err
	}
	var builtin bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM app_settings WHERE key='builtin_openvibely_provider' AND value=?)`, id).Scan(&builtin); err != nil {
		return err
	}
	if builtin {
		return fmt.Errorf("the built-in OpenVibely provider cannot be removed")
	}
	var oauth sql.NullString
	if err = tx.QueryRowContext(ctx, `SELECT a.oauth_connection_id FROM provider_connections p JOIN agent_configs a ON a.id=p.config_id WHERE p.id=?`, id).Scan(&oauth); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM agent_configs WHERE provider_connection_id=?`, id)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var modelID string
		if err = rows.Scan(&modelID); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, modelID)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return fmt.Errorf("provider connection not found")
	}
	for _, modelID := range ids {
		var active int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE agent_id=? AND status IN ('running','queued')`, modelID).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return fmt.Errorf("wait for this provider's running tasks to finish")
		}
		var mixtures int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_configs WHERE provider='mixture' AND mixture_config_json LIKE ?`, "%"+modelID+"%").Scan(&mixtures); err != nil {
			return err
		}
		if mixtures > 0 {
			return fmt.Errorf("reassign mixtures using this provider before removing it")
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM provider_connections WHERE id=?`, id); err != nil {
		return err
	}
	for _, modelID := range ids {
		if err = r.deleteWithTx(ctx, tx, modelID); err != nil {
			return err
		}
	}
	if oauth.Valid && oauth.String != "" {
		if _, err = tx.ExecContext(ctx, `DELETE FROM oauth_connections WHERE id=? AND NOT EXISTS(SELECT 1 FROM agent_configs WHERE oauth_connection_id=?)`, oauth.String, oauth.String); err != nil {
			return err
		}
	}
	if err = r.ensureDefaultModelTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}
