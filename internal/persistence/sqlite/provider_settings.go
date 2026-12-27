package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"math"
	"strings"
)

// SaveProviderSettings commits the form as a unit. Model overrides never rewrite credentials.
func (r *LLMConfigRepo) SaveProviderSettings(ctx context.Context, id, name string, anchor *models.LLMConfig, edits []models.ProviderModelSettings, defaultID, fingerprint string) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 160 {
		return fmt.Errorf("provider name must contain 1–160 characters")
	}
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return err
	}
	defer cleanup()
	if err = requireCredentialActor(ctx, tx); err != nil {
		return err
	}
	if err = validateProviderRename(ctx, tx, id, name); err != nil {
		return err
	}
	var configID string
	if err = tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT config_id FROM provider_connections WHERE id=?`, id).Scan(&configID); err != nil {
		return err
	}
	var current models.LLMConfig
	if fingerprint != "" || anchor != nil {
		if err = scanLLMConfig(tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT `+llmConfigColumns+` FROM agent_configs a LEFT JOIN oauth_connections c ON c.id=a.oauth_connection_id AND c.provider=a.provider AND a.auth_method=? WHERE a.id=?`, models.AuthMethodOAuth, configID), &current); err != nil {
			return err
		}
		if fingerprint != "" && current.DiscoveryFingerprint() != fingerprint {
			return persistence.ErrProviderDiscoveryStale
		}
	}
	if anchor != nil {
		if anchor.ID != configID {
			return fmt.Errorf("credential owner does not belong to provider")
		}
		// Credential changes must not restore model settings from a stale form read.
		// Explicit model edits and default selection are applied below in this transaction.
		anchor.Name, anchor.Model, anchor.IsDefault = current.Name, current.Model, current.IsDefault
		anchor.Temperature, anchor.MaxTokens = current.Temperature, current.MaxTokens
		anchor.ContextWindow, anchor.DefaultMaxTokens = current.ContextWindow, current.DefaultMaxTokens
		anchor.CompactionThreshold = current.CompactionThreshold
		anchor.ReasoningEffort, anchor.ServiceTier = current.ReasoningEffort, current.ServiceTier
		anchor.MaxWorkers, anchor.WorkerTimeout, anchor.AutoStartTasks = current.MaxWorkers, current.WorkerTimeout, current.AutoStartTasks
		anchor.ExtraBodyJSON, anchor.ModelCapabilitiesJSON = current.ExtraBodyJSON, current.ModelCapabilitiesJSON
		anchor.ProviderContextWindow, anchor.ProviderMaxOutputTokens = current.ProviderContextWindow, current.ProviderMaxOutputTokens
		anchor.MixtureConfigJSON = current.MixtureConfigJSON
		if err = validateLLMConfigModel(anchor); err != nil {
			return err
		}
		if err = checkProviderAccountTx(ctx, tx, anchor, id); err != nil {
			return err
		}
		if err = r.updateConfigTx(ctx, tx, anchor); err != nil {
			return err
		}
		if anchor.AuthMethod != current.AuthMethod || (current.IsManagedGuest() && !anchor.IsManagedGuest()) {
			// Switch all models in this connection, never another account sharing OAuth.
			if _, err = tx.ExecContext(ctx, `UPDATE agent_configs SET auth_method=?,oauth_connection_id=?,oauth_scopes=?,oauth_access_token='',oauth_refresh_token='',oauth_expires_at=0,oauth_account_id='',oauth_needs_reauth=0,api_key='',discovered_model_json='' WHERE org_id=`+memberOrgSQL(ctx)+` AND provider_connection_id=? AND id!=?`, anchor.AuthMethod, nullStringArg(anchor.OAuthConnectionID), anchor.OAuthScopes, id, configID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE agent_configs SET discovered_model_json='' WHERE org_id=`+memberOrgSQL(ctx)+` AND id=?`, configID); err != nil {
				return err
			}
			source := ""
			if current.IsManagedGuest() && !anchor.IsManagedGuest() {
				source = "guest_upgrade"
			}
			if _, err = tx.ExecContext(ctx, `UPDATE provider_connections SET catalog_json='[]',catalog_source=?,fetched_at=NULL,discovery_revision=discovery_revision+1 WHERE org_id=`+memberOrgSQL(ctx)+` AND id=?`, source, id); err != nil {
				return err
			}
		}
	}
	if err := saveProviderModelSettingsTx(ctx, tx, id, edits, defaultID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE provider_connections SET name=? WHERE org_id=`+memberOrgSQL(ctx)+` AND id=?`, name, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE oauth_connections SET name=? WHERE org_id=`+memberOrgSQL(ctx)+` AND id=(SELECT oauth_connection_id FROM agent_configs WHERE id=?)`, name, configID); err != nil {
		return err
	}
	return tx.Commit()
}

func saveProviderModelSettingsTx(ctx context.Context, tx *manualTx, id string, edits []models.ProviderModelSettings, defaultID string) error {
	var err error
	for _, e := range edits {
		if math.IsNaN(e.Temperature) || math.IsInf(e.Temperature, 0) || e.Temperature < 0 || e.Temperature > 2 || e.ContextWindow < 0 || e.DefaultMaxTokens < 0 || e.CompactionThreshold < 0 || e.MaxWorkers < 0 || e.WorkerTimeout < 0 || int64(e.WorkerTimeout) > models.MaxWorkerTimeoutSeconds {
			return persistence.ErrInvalidProviderModelSettings
		}
		var current models.LLMConfig
		if err = scanLLMConfig(tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT `+llmConfigColumns+` FROM agent_configs a LEFT JOIN oauth_connections c ON c.id=a.oauth_connection_id AND c.provider=a.provider AND a.auth_method=? WHERE a.id=? AND a.provider_connection_id=?`, models.AuthMethodOAuth, e.ID, id), &current); err != nil {
			return err
		}
		extra := current.ExtraBodyJSON
		if caps := current.ManagedCapabilities(); caps != nil {
			extras := map[string]any{}
			_ = json.Unmarshal([]byte(extra), &extras)
			if extras == nil {
				extras = map[string]any{}
			}
			switch e.Thinking {
			case "":
				delete(extras, "reasoning")
			case "enabled", "disabled":
				if caps.Reasoning == nil || !caps.Reasoning.CanDisable {
					return fmt.Errorf("thinking cannot be changed for this model")
				}
				extras["reasoning"] = map[string]any{"enabled": e.Thinking == "enabled"}
			default:
				return fmt.Errorf("invalid thinking setting")
			}
			if caps.Temperature != nil {
				extras["_ov_temperature_supported"] = caps.Temperature.Supported
			}
			raw, err := json.Marshal(extras)
			if err != nil {
				return err
			}
			extra = string(raw)
		}
		result, err := tx.ExecContext(ctx, `UPDATE agent_configs SET extra_body_json=?,temperature=?,context_window=?,default_max_tokens=?,compaction_threshold=?,reasoning_effort=?,service_tier=?,auto_start_tasks=?,max_workers=?,worker_timeout=?,updated_at=CURRENT_TIMESTAMP WHERE org_id=`+memberOrgSQL(ctx)+` AND id=? AND provider_connection_id=?`, extra, e.Temperature, e.ContextWindow, e.DefaultMaxTokens, e.CompactionThreshold, e.ReasoningEffort, e.ServiceTier, e.AutoStartTasks, e.MaxWorkers, e.WorkerTimeout, e.ID, id)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("model does not belong to provider")
		}
	}
	if defaultID != "" {
		var belongs bool
		if err = tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT EXISTS(SELECT 1 FROM agent_configs WHERE id=? AND provider_connection_id=?)`, defaultID, id).Scan(&belongs); err != nil {
			return err
		}
		if !belongs {
			return fmt.Errorf("default model does not belong to provider")
		}
		if _, err = tx.ExecContext(ctx, `UPDATE agent_configs SET is_default=(id=?) WHERE org_id=`+memberOrgSQL(ctx)+``, defaultID); err != nil {
			return err
		}
	}
	return nil
}
