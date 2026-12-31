package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

const providerConnectionColumns = `p.org_id,p.id,p.name,p.config_id,a.provider,a.auth_method,a.preset_slug,(a.oauth_scopes='openvibely:guest'),p.catalog_json,p.catalog_source,p.fetched_at,p.last_error,p.created_at,(p.id=COALESCE((SELECT value FROM app_settings WHERE key='builtin_openvibely_provider'),'')),CASE WHEN a.auth_method='oauth' AND a.oauth_scopes!='openvibely:guest' THEN COALESCE((SELECT TRIM(c.oauth_provider_display_name) FROM oauth_connections c WHERE c.id=a.oauth_connection_id),'') ELSE '' END,(a.auth_method='oauth' AND CASE WHEN COALESCE(a.oauth_connection_id,'')!='' THEN COALESCE((SELECT c.oauth_needs_reauth FROM oauth_connections c WHERE c.id=a.oauth_connection_id),1) ELSE a.oauth_needs_reauth END)`

func scanProviderConnection(row interface{ Scan(...any) error }) (*models.ProviderConnection, error) {
	var p models.ProviderConnection
	var raw string
	var fetched sql.NullTime
	if err := row.Scan(&p.OrgID, &p.ID, &p.Name, &p.ConfigID, &p.Provider, &p.AuthMethod, &p.PresetSlug, &p.Guest, &raw, &p.CatalogSource, &fetched, &p.LastError, &p.CreatedAt, &p.Builtin, &p.AccountIdentity, &p.NeedsReauth); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(raw), &p.Catalog); err != nil {
		return nil, fmt.Errorf("invalid saved provider catalog")
	}
	if fetched.Valid {
		p.FetchedAt = &fetched.Time
	}
	return &p, nil
}
func (r *LLMConfigRepo) ListProviderConnections(ctx context.Context) ([]models.ProviderConnection, error) {
	rows, err := r.db.QueryContext(ctx, catalogScope(ctx)+`SELECT `+providerConnectionColumns+` FROM provider_connections p JOIN agent_configs a ON a.id=p.config_id ORDER BY a.provider,p.name,p.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.ProviderConnection{}
	for rows.Next() {
		p, err := scanProviderConnection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}
func (r *LLMConfigRepo) GetProviderConnection(ctx context.Context, id string) (*models.ProviderConnection, error) {
	p, err := scanProviderConnection(r.db.QueryRowContext(ctx, catalogScope(ctx)+`SELECT `+providerConnectionColumns+` FROM provider_connections p JOIN agent_configs a ON a.id=p.config_id WHERE p.id=?`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

// CreateProviderConnection saves the credential owner and its card under one writer lock.
func (r *LLMConfigRepo) CreateProviderConnection(ctx context.Context, cfg *models.LLMConfig, name string) (*models.ProviderConnection, error) {
	if err := validateLLMConfigModel(cfg); err != nil {
		return nil, err
	}
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if err := requireCredentialActor(ctx, tx); err != nil {
		return nil, err
	}
	if err := checkProviderAccountTx(ctx, tx, cfg, ""); err != nil {
		return nil, err
	}
	if err := r.createConfigTx(ctx, tx, cfg); err != nil {
		return nil, err
	}
	p, err := attachProviderConnectionTx(ctx, tx, cfg.ID, name)
	if err != nil {
		return nil, err
	}
	// Save the exact preview and its overrides together. A failed edit must
	// leave the sign-in available for another try without creating a card.
	if draft := cfg.PendingProviderCatalog; draft != nil {
		ids := make(map[string]string)
		if err := r.saveProviderCatalogTx(ctx, tx, p.ID, draft.Catalog, "live", "", ids); err != nil {
			return nil, err
		}
		edits := make([]models.ProviderModelSettings, len(draft.Edits))
		for i, edit := range draft.Edits {
			edit.ID = ids[edit.ID]
			if edit.ID == "" {
				return nil, fmt.Errorf("unknown provider model")
			}
			edits[i] = edit
		}
		if draft.DefaultID != "" && ids[draft.DefaultID] == "" {
			return nil, fmt.Errorf("unknown default model")
		}
		if err := saveProviderModelSettingsTx(ctx, tx, p.ID, edits, ids[draft.DefaultID]); err != nil {
			return nil, err
		}
		p, err = scanProviderConnection(tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT `+providerConnectionColumns+` FROM provider_connections p JOIN agent_configs a ON a.id=p.config_id WHERE p.id=?`, p.ID))
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return p, nil
}

func checkProviderAccountTx(ctx context.Context, tx *manualTx, cfg *models.LLMConfig, cardID string) error {
	draft := cfg.PendingOAuthConnection
	if draft == nil || (draft.ID == "" && draft.PrincipalHash == "") {
		return nil
	}
	var conflict persistence.ProviderAccountConflict
	err := tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT p.name, c.oauth_needs_reauth FROM provider_connections p
		JOIN agent_configs a ON a.id=p.config_id
		JOIN oauth_connections c ON c.id=a.oauth_connection_id
		WHERE p.id!=? AND a.provider=? AND a.preset_slug=? AND a.auth_method='oauth' AND a.oauth_scopes!='openvibely:guest'
		AND (c.id=? OR (c.oauth_principal_verified=1 AND c.oauth_principal_hash!='' AND c.oauth_principal_hash=?)) LIMIT 1`, cardID, cfg.Provider, cfg.PresetSlug, draft.ID, draft.PrincipalHash).Scan(&conflict.CardName, &conflict.NeedsReauth)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return &conflict
}

func attachProviderConnectionTx(ctx context.Context, tx *manualTx, configID, name string) (*models.ProviderConnection, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 160 {
		return nil, fmt.Errorf("provider name must contain 1–160 characters")
	}
	var existing, oauth string
	if err := tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT COALESCE(oauth_connection_id,'') FROM agent_configs WHERE id=?`, configID).Scan(&oauth); err != nil {
		return nil, err
	}
	if oauth != "" {
		err := tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT provider_connection_id FROM agent_configs WHERE oauth_connection_id=? AND provider_connection_id!='' LIMIT 1`, oauth).Scan(&existing)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
	}
	if existing == "" {
		existing = persistence.NewID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO provider_connections(org_id,id,name,config_id) VALUES(`+catalogWriteOrgSQL(ctx)+`,?,?,?)`, existing, name, configID); err != nil {
			return nil, err
		}
		// Validate under the same write lock as insertion; conflicts roll back the new row.
		if err := validateProviderRename(ctx, tx, existing, name); err != nil {
			return nil, err
		}
		if oauth != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE oauth_connections SET name=? WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id=?`, name, oauth); err != nil {
				return nil, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agent_configs SET provider_connection_id=?, is_default=CASE WHEN model='pending-discovery' THEN 0 ELSE is_default END, discovery_visible=CASE WHEN model='pending-discovery' THEN 0 ELSE discovery_visible END WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id=?`, existing, configID); err != nil {
		return nil, err
	}
	return scanProviderConnection(tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT `+providerConnectionColumns+` FROM provider_connections p JOIN agent_configs a ON a.id=p.config_id WHERE p.id=?`, existing))
}
func (r *LLMConfigRepo) SetProviderDiscoveryError(ctx context.Context, id, message string) error {
	// Caller supplies a bounded, credential-free diagnostic, never an HTTP body.
	if len(message) > 512 {
		message = message[:512]
	}
	_, err := authorizedCredentialWrite(ctx, r.db, func(tx sqlExecutor) (bool, error) {
		result, err := tx.ExecContext(ctx, `UPDATE provider_connections SET last_error=? WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id=?`, message, id)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		return count > 0, err
	})
	return err
}

// Diagnostics belong to the same credential generation as the request.
func (r *LLMConfigRepo) SetProviderDiscoveryErrorIfCurrent(ctx context.Context, id, message, fingerprint string) error {
	if len(message) > 512 {
		message = message[:512]
	}
	_, err := authorizedCredentialWrite(ctx, r.db, func(tx sqlExecutor) (bool, error) {
		var current models.LLMConfig
		err := scanLLMConfig(tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT `+llmConfigColumns+` FROM agent_configs a LEFT JOIN oauth_connections c ON c.id=a.oauth_connection_id AND c.provider=a.provider AND a.auth_method=? WHERE a.id=(SELECT config_id FROM provider_connections WHERE id=?)`, models.AuthMethodOAuth, id), &current)
		if err != nil {
			return false, err
		}
		if fingerprint == "" || current.DiscoveryFingerprint() != fingerprint {
			return false, persistence.ErrProviderDiscoveryStale
		}
		_, err = tx.ExecContext(ctx, `UPDATE provider_connections SET last_error=? WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id=?`, message, id)
		return err == nil, err
	})
	return err
}

// validateProviderRename keeps connection names distinct within a provider/preset.
func validateProviderRename(ctx context.Context, tx sqlExecutor, id, name string) error {
	rows, err := tx.QueryContext(ctx, catalogScope(ctx)+`SELECT p.name FROM provider_connections p
 JOIN agent_configs a ON a.id=p.config_id
 JOIN provider_connections current ON current.id=?
 JOIN agent_configs owner ON owner.id=current.config_id
 WHERE p.id!=current.id AND a.provider=owner.provider
 AND (a.provider!=? OR COALESCE(a.preset_slug,'')=COALESCE(owner.preset_slug,''))`, id, models.ProviderOpenAICompatible)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var existing string
		if err := rows.Scan(&existing); err != nil {
			return err
		}
		if strings.EqualFold(strings.TrimSpace(existing), name) {
			return persistence.ErrProviderNameConflict
		}
	}
	return rows.Err()
}

func (r *LLMConfigRepo) RenameProviderConnection(ctx context.Context, id, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 160 {
		return fmt.Errorf("provider name must contain 1–160 characters")
	}
	_, err := authorizedCredentialWrite(ctx, r.db, func(tx sqlExecutor) (bool, error) {
		if err := validateProviderRename(ctx, tx, id, name); err != nil {
			return false, err
		}
		result, err := tx.ExecContext(ctx, `UPDATE provider_connections SET name=? WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id=?`, name, id)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE oauth_connections SET name=? WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id IN (SELECT a.oauth_connection_id FROM agent_configs a JOIN provider_connections p ON p.config_id=a.id WHERE p.id=?)`, name, id)
		return count > 0, err
	})
	return err
}

func (r *LLMConfigRepo) SaveProviderCatalog(ctx context.Context, id string, catalog []models.DiscoveredModel, source string) error {
	return r.saveProviderCatalog(ctx, id, catalog, source, "")
}
func (r *LLMConfigRepo) SaveProviderCatalogIfCurrent(ctx context.Context, id string, catalog []models.DiscoveredModel, source, fingerprint string) error {
	if fingerprint == "" {
		return persistence.ErrProviderDiscoveryStale
	}
	return r.saveProviderCatalog(ctx, id, catalog, source, fingerprint)
}
func (r *LLMConfigRepo) saveProviderCatalog(ctx context.Context, id string, catalog []models.DiscoveredModel, source, fingerprint string) error {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := requireCredentialActor(ctx, tx); err != nil {
		return err
	}
	if err := r.saveProviderCatalogTx(ctx, tx, id, catalog, source, fingerprint, nil); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *LLMConfigRepo) saveProviderCatalogTx(ctx context.Context, tx *manualTx, id string, catalog []models.DiscoveredModel, source, fingerprint string, visibleIDs map[string]string) error {
	if len(catalog) == 0 {
		return fmt.Errorf("cannot replace catalog with an empty result")
	}
	if source != "live" && source != "bundled" {
		return fmt.Errorf("invalid catalog source")
	}
	raw, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	var seed, name, previousSource string
	if err = tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT config_id,name,catalog_source FROM provider_connections WHERE id=?`, id).Scan(&seed, &name, &previousSource); err != nil {
		return err
	}
	var customOAuth bool
	if err = tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT provider='openai_compatible' AND auth_method='oauth' AND COALESCE(oauth_connection_id,'')='' FROM agent_configs WHERE id=?`, seed).Scan(&customOAuth); err != nil {
		return err
	}
	if fingerprint != "" {
		var current models.LLMConfig
		if err = scanLLMConfig(tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT `+llmConfigColumns+` FROM agent_configs a LEFT JOIN oauth_connections c ON c.id=a.oauth_connection_id AND c.provider=a.provider AND a.auth_method=? WHERE a.id=?`, models.AuthMethodOAuth, seed), &current); err != nil {
			return err
		}
		if current.DiscoveryFingerprint() != fingerprint {
			return persistence.ErrProviderDiscoveryStale
		}
	}
	// Never downgrade a successful account-specific snapshot to bundled data.
	if source == "bundled" && previousSource == "live" {
		return nil
	}
	// Clone the actual schema so legacy transport and OAuth fields remain intact.
	// Only schema-owned identifiers enter SQL, all provider data is bound below.
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(agent_configs)`)
	if err != nil {
		return err
	}
	var columns []string
	for rows.Next() {
		var n, notnull, pk int
		var col, typ string
		var def any
		if err = rows.Scan(&n, &col, &typ, &notnull, &def, &pk); err != nil {
			rows.Close()
			return err
		}
		columns = append(columns, col)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if source == "live" {
		if _, err = tx.ExecContext(ctx, `UPDATE agent_configs SET discovery_visible=0 WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND provider_connection_id=?`, id); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, m := range catalog {
		if m.ID == "" || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		retired := m.Retired()
		var modelID, previous string
		err = tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT id, CASE WHEN ? THEN discovered_model_json ELSE '' END FROM agent_configs WHERE provider_connection_id=? AND model=? ORDER BY is_default DESC,created_at,id LIMIT 1`, retired, id, m.ID).Scan(&modelID, &previous)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		// Keep one alert identity across refreshes until the catalog confirms recovery.
		// Older retired records with no ID keep their original alert key.
		m.RetirementID = ""
		if retired {
			var old models.DiscoveredModel
			if json.Unmarshal([]byte(previous), &old) == nil && old.ID == m.ID && old.Retired() {
				m.RetirementID = old.RetirementID
			} else {
				m.RetirementID = persistence.NewID()
			}
		}
		metadata, _ := json.Marshal(m)
		if err == sql.ErrNoRows {
			// Hidden/internal catalog entries are metadata only, never new selections.
			if !m.Visible {
				continue
			}
			modelID = persistence.NewID()
			label := m.Name
			if label == "" {
				label = m.ID
			}
			// Existing config names remain untouched. Generated names identify account
			// and model and are unique even when users choose identical account names.
			generatedName := label + " · " + name + " · " + m.ID + " · " + id[:8]
			overrides := map[string]any{
				"id": modelID, "name": generatedName, "model": m.ID, "is_default": false,
				"reasoning_effort": m.DefaultEffort, "service_tier": "",
				"provider_connection_id": id, "discovery_visible": true,
				"discovered_model_json": string(metadata), "model_capabilities_json": "",
				"provider_context_window": m.ContextWindow, "provider_max_output_tokens": m.MaxOutputTokens,
				"context_window": 0, "default_max_tokens": 0, "compaction_threshold": 0,
				"max_tokens": 0, "temperature": 0, "extra_body_json": "",
				"auto_start_tasks": false, "max_workers": 0, "worker_timeout": 0,
			}
			if customOAuth {
				for _, field := range []string{"oauth_access_token", "oauth_refresh_token", "oauth_account_id", "oauth_client_secret", "custom_auth_state_json"} {
					overrides[field] = ""
				}
				for _, field := range []string{"oauth_expires_at", "oauth_config_revision", "oauth_needs_reauth"} {
					overrides[field] = 0
				}
			}
			var cols, values []string
			var args []any
			for _, col := range columns {
				quoted := `"` + strings.ReplaceAll(col, `"`, `""`) + `"`
				cols = append(cols, quoted)
				if v, ok := overrides[col]; ok {
					values = append(values, "?")
					args = append(args, v)
				} else if col == "created_at" || col == "updated_at" {
					values = append(values, "CURRENT_TIMESTAMP")
				} else {
					values = append(values, quoted)
				}
			}
			args = append(args, seed)
			if _, err = tx.ExecContext(ctx, `INSERT INTO agent_configs (`+strings.Join(cols, ",")+`) SELECT `+strings.Join(values, ",")+` FROM agent_configs WHERE id=?`, args...); err != nil {
				return err
			}
		} else {
			// Preserve IDs, defaults, user overrides and retired selections. Visibility
			// affects new selections, not the ability to resolve historical references.
			if _, err = tx.ExecContext(ctx, `UPDATE agent_configs SET discovered_model_json=?,discovery_visible=(? AND id=?),provider_context_window=CASE WHEN provider='ollama' OR ?>0 THEN ? ELSE provider_context_window END,provider_max_output_tokens=CASE WHEN ?>0 THEN ? ELSE provider_max_output_tokens END WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND provider_connection_id=? AND model=?`, string(metadata), m.Visible, modelID, m.ContextWindow, m.ContextWindow, m.MaxOutputTokens, m.MaxOutputTokens, id, m.ID); err != nil {
				return err
			}
		}
		if visibleIDs != nil && m.Visible {
			visibleIDs[m.ID] = modelID
		}
	}
	// A completed guest sign-in keeps its selected model when the account can
	// use it. If discovery was delayed, repair that default on the first live
	// account catalog, without changing defaults in any other provider.
	if source == "live" && previousSource == "guest_upgrade" {
		if _, err = tx.ExecContext(ctx, `UPDATE agent_configs SET is_default=0 WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND provider_connection_id=? AND is_default=1 AND discovery_visible=0`, id); err != nil {
			return err
		}
	}
	var fetched any
	if source == "live" {
		fetched = time.Now().UTC()
	}
	if _, err = tx.ExecContext(ctx, `UPDATE provider_connections SET catalog_json=?,catalog_source=?,fetched_at=?,last_error=CASE WHEN ?='live' THEN '' ELSE last_error END WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id=?`, string(raw), source, fetched, source, id); err != nil {
		return err
	}
	// Guest defaults follow Hosted catalog order, without replacing user choices.
	var guest bool
	if err := tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT oauth_scopes='openvibely:guest' FROM agent_configs WHERE id=?`, seed).Scan(&guest); err != nil {
		return err
	}
	if guest {
		for _, m := range catalog {
			if !m.IsFree || m.SupportsTools == nil || !*m.SupportsTools {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE agent_configs SET is_default=1 WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id=(SELECT id FROM agent_configs WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND provider_connection_id=? AND model=? LIMIT 1) AND NOT EXISTS(SELECT 1 FROM agent_configs WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND is_default=1)`, id, m.ID); err != nil {
				return err
			}
			break
		}
	}
	return r.ensureDefaultModelTx(ctx, tx)
}
