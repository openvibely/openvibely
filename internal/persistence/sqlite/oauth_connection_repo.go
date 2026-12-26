package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	geminiclient "github.com/openvibely/openvibely/pkg/gemini_client"
)

func scanOAuthConnection(row interface{ Scan(...any) error }, connection *models.OAuthConnection) error {
	return row.Scan(
		&connection.ID, &connection.Provider, &connection.Name,
		&connection.AccessToken, &connection.RefreshToken, &connection.ExpiresAt,
		&connection.AccountID, &connection.ProviderDisplayName, &connection.PrincipalHash,
		&connection.PrincipalVerified,
		&connection.NeedsReauth, &connection.Revision,
		&connection.CreatedAt, &connection.UpdatedAt, &connection.LinkedModels, &connection.AccountType,
	)
}

const oauthConnectionColumns = `c.id, c.provider, c.name,
		c.oauth_access_token, c.oauth_refresh_token, c.oauth_expires_at,
			c.oauth_account_id, c.oauth_provider_display_name, c.oauth_principal_hash, c.oauth_principal_verified,
		c.oauth_needs_reauth, c.oauth_revision,
	c.created_at, c.updated_at,
	(SELECT COUNT(*) FROM agent_configs linked WHERE linked.oauth_connection_id = c.id), c.oauth_account_type`

// oauthConnectionAccountLabelSQL resolves the user-facing account identity.
// The stored connection name may be the model name for connections migrated
// from the former one-credential-per-model representation, so it is only a
// fallback for providers without a built-in generic label.
const oauthConnectionAccountLabelSQL = `COALESCE(
			NULLIF(TRIM(c.oauth_provider_display_name), ''),
			CASE c.provider
				WHEN 'anthropic' THEN 'Anthropic account'
				WHEN 'openai' THEN 'OpenAI account'
				WHEN 'gemini' THEN 'Google account'
				ELSE c.name
			END
		)`

const oauthConnectionSummaryColumns = `c.id, c.provider, ` + oauthConnectionAccountLabelSQL + `,
			CASE WHEN c.oauth_access_token != '' THEN 'present' ELSE '' END, '', c.oauth_expires_at,
				'', '', '', 0, c.oauth_needs_reauth, 0,
		c.created_at, c.updated_at,
		(SELECT COUNT(*) FROM agent_configs linked WHERE linked.oauth_connection_id = c.id), c.oauth_account_type`

func (r *LLMConfigRepo) GetOAuthConnectionByID(ctx context.Context, id string) (*models.OAuthConnection, error) {
	var connection models.OAuthConnection
	err := scanOAuthConnection(r.db.QueryRowContext(ctx, catalogScope(ctx)+`SELECT `+oauthConnectionColumns+` FROM oauth_connections c WHERE c.id = ?`, id), &connection)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting OAuth connection: %w", err)
	}
	return &connection, nil
}

func (r *LLMConfigRepo) ListOAuthConnections(ctx context.Context, provider models.LLMProvider) ([]models.OAuthConnection, error) {
	query := `SELECT ` + oauthConnectionSummaryColumns + ` FROM oauth_connections c`
	var args []any
	if provider != "" {
		query += ` WHERE c.provider = ?`
		args = append(args, provider)
	}
	query += ` ORDER BY c.provider, c.name COLLATE NOCASE, c.id`
	rows, err := r.db.QueryContext(ctx, catalogScope(ctx)+query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing OAuth connections: %w", err)
	}
	defer rows.Close()
	var connections []models.OAuthConnection
	for rows.Next() {
		var connection models.OAuthConnection
		if err := scanOAuthConnection(rows, &connection); err != nil {
			return nil, fmt.Errorf("scanning OAuth connection: %w", err)
		}
		connections = append(connections, connection)
	}
	return connections, rows.Err()
}

// OAuthConnectionSnapshots retains only fingerprints, never a second copy of tokens.
func (r *LLMConfigRepo) OAuthConnectionSnapshots(ctx context.Context, provider models.LLMProvider) (map[string]models.OAuthCredentialSnapshot, error) {
	rows, err := r.db.QueryContext(ctx, catalogScope(ctx)+`SELECT id, oauth_revision, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id FROM oauth_connections WHERE provider = ?`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	snapshots := make(map[string]models.OAuthCredentialSnapshot)
	for rows.Next() {
		id, snapshot, err := scanOAuthCredentialSnapshot(rows)
		if err != nil {
			return nil, err
		}
		snapshots[id] = snapshot
	}
	return snapshots, rows.Err()
}

func scanOAuthCredentialSnapshot(row interface{ Scan(...any) error }) (string, models.OAuthCredentialSnapshot, error) {
	var id, access, refresh, account string
	var expiry int64
	var snapshot models.OAuthCredentialSnapshot
	if err := row.Scan(&id, &snapshot.Revision, &access, &refresh, &expiry, &account); err != nil {
		return "", snapshot, err
	}
	// JSON encoding keeps field boundaries unambiguous, including empty values.
	encoded, err := json.Marshal([]any{access, refresh, expiry, account})
	if err != nil {
		return "", snapshot, err
	}
	snapshot.Fingerprint = sha256.Sum256(encoded)
	return id, snapshot, nil
}

func validateOAuthConnectionLinkTx(ctx context.Context, tx sqlExecutor, connectionID string, provider models.LLMProvider) error {
	if strings.TrimSpace(connectionID) == "" {
		return nil
	}
	var storedProvider models.LLMProvider
	if err := tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT provider FROM oauth_connections WHERE id = ?`, connectionID).Scan(&storedProvider); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("OAuth connection not found")
		}
		return fmt.Errorf("validating OAuth connection: %w", err)
	}
	if storedProvider != provider {
		return fmt.Errorf("OAuth connection provider does not match model provider")
	}
	return nil
}

func createPrivateOAuthConnectionTx(ctx context.Context, tx sqlExecutor, cfg *models.LLMConfig) error {
	if !cfg.SupportsSharedOAuth() {
		return nil
	}
	return tx.QueryRowContext(ctx, `
		INSERT INTO oauth_connections (org_id,
			provider, name, oauth_access_token, oauth_refresh_token, oauth_expires_at,
			oauth_account_id, oauth_needs_reauth, oauth_revision, oauth_account_type
		) VALUES (`+catalogWriteOrgSQL(ctx)+`,?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`, cfg.Provider, cfg.Name, cfg.OAuthAccessToken, cfg.OAuthRefreshToken,
		cfg.OAuthExpiresAt, cfg.OAuthAccountID, cfg.OAuthNeedsReauth, cfg.OAuthConfigRevision, oauthAccountType(cfg.Provider, cfg.OAuthRefreshToken),
	).Scan(&cfg.OAuthConnectionID)
}

func (r *LLMConfigRepo) LinkOAuthConnection(ctx context.Context, modelID, connectionID string) error {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return err
	}
	defer cleanup()
	var provider models.LLMProvider
	var auth models.AuthMethod
	var preset, baseURL string
	if err := tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT provider, auth_method, preset_slug, base_url FROM agent_configs WHERE id = ?`, modelID).Scan(&provider, &auth, &preset, &baseURL); err != nil {
		return fmt.Errorf("loading model for OAuth link: %w", err)
	}
	if auth != models.AuthMethodOAuth || !(models.LLMConfig{Provider: provider, PresetSlug: preset, BaseURL: baseURL}).SupportsSharedOAuth() {
		return fmt.Errorf("only supported built-in OAuth models can link an OAuth connection")
	}
	if err := validateOAuthConnectionLinkTx(ctx, tx, connectionID, provider); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE agent_configs
		SET oauth_connection_id = ?, oauth_access_token = '', oauth_refresh_token = '',
			oauth_expires_at = 0, oauth_account_id = '', oauth_needs_reauth = 0,
			updated_at = datetime('now')
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ?`, connectionID, modelID); err != nil {
		return fmt.Errorf("linking OAuth connection: %w", err)
	}
	return tx.Commit()
}

// ReplaceLinkedOAuthConnectionWithProfileIfRevision atomically replaces one
// connection generation and adopts other connections only when the provider has
// supplied the same strong user/account principal.
func (r *LLMConfigRepo) ReplaceLinkedOAuthConnectionWithProfileIfRevision(ctx context.Context, modelID, connectionID string, expectedRevision int64, provider models.LLMProvider, accessToken, refreshToken string, expiresAt int64, accountID, displayName, principalHash string) (bool, error) {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return false, err
	}
	defer cleanup()

	if err := requireCredentialActor(ctx, tx); err != nil {
		return false, err
	}

	updated, err := replaceLinkedOAuthConnectionTx(ctx, tx, modelID, connectionID, expectedRevision, provider, accessToken, refreshToken, expiresAt, accountID, displayName, principalHash)
	if err != nil || !updated {
		return updated, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func replaceLinkedOAuthConnectionTx(ctx context.Context, tx *manualTx, modelID, connectionID string, expectedRevision int64, provider models.LLMProvider, accessToken, refreshToken string, expiresAt int64, accountID, displayName, principalHash string) (bool, error) {
	displayName = strings.TrimSpace(displayName)
	principalHash = strings.TrimSpace(principalHash)
	result, err := tx.ExecContext(ctx, `
		UPDATE oauth_connections
			SET oauth_account_type = ?, oauth_access_token = ?, oauth_refresh_token = ?, oauth_expires_at = ?, oauth_account_id = ?,
				oauth_provider_display_name = ?, oauth_principal_hash = ?, oauth_principal_verified = CASE WHEN ? != '' THEN 1 ELSE 0 END,
			oauth_needs_reauth = 0, oauth_revision = oauth_revision + 1, updated_at = datetime('now')
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ? AND provider = ? AND oauth_revision = ?
		  AND EXISTS (
			SELECT 1 FROM agent_configs
			WHERE org_id=oauth_connections.org_id AND id = ? AND provider = ? AND auth_method = ? AND oauth_connection_id = oauth_connections.id
		  )`, oauthAccountType(provider, refreshToken), accessToken, refreshToken, expiresAt, accountID, displayName, principalHash,
		principalHash, connectionID, provider, expectedRevision, modelID, provider, models.AuthMethodOAuth)
	if err != nil {
		return false, fmt.Errorf("conditionally replacing linked OAuth connection: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil || changed != 1 {
		return false, err
	}

	if principalHash != "" {
		if err := adoptVerifiedOAuthPrincipalTx(ctx, tx, connectionID, provider, principalHash); err != nil {
			return false, err
		}
	}
	return true, nil
}

// UpdateLinkedOAuthConnectionProfileIfRevision persists current provider profile
// metadata and performs the same verified-principal adoption without rotating the
// connection generation.
func (r *LLMConfigRepo) UpdateLinkedOAuthConnectionProfileIfRevision(ctx context.Context, modelID, connectionID string, expectedRevision int64, provider models.LLMProvider, accountID, displayName, principalHash string) (bool, error) {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return false, err
	}
	defer cleanup()

	displayName = strings.TrimSpace(displayName)
	principalHash = strings.TrimSpace(principalHash)
	result, err := tx.ExecContext(ctx, `
		UPDATE oauth_connections
			SET oauth_account_id = ?, oauth_provider_display_name = ?, oauth_principal_hash = ?,
				oauth_principal_verified = CASE WHEN ? != '' THEN 1 ELSE 0 END, updated_at = datetime('now')
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ? AND provider = ? AND oauth_revision = ?
		  AND EXISTS (
			SELECT 1 FROM agent_configs
			WHERE org_id=oauth_connections.org_id AND id = ? AND provider = ? AND auth_method = ? AND oauth_connection_id = oauth_connections.id
			  )`, accountID, displayName, principalHash, principalHash, connectionID, provider, expectedRevision,
		modelID, provider, models.AuthMethodOAuth)
	if err != nil {
		return false, fmt.Errorf("conditionally updating linked OAuth connection profile: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil || changed != 1 {
		return false, err
	}
	if principalHash != "" {
		if err := adoptVerifiedOAuthPrincipalTx(ctx, tx, connectionID, provider, principalHash); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func adoptVerifiedOAuthPrincipalTx(ctx context.Context, tx *manualTx, canonicalID string, provider models.LLMProvider, principalHash string) error {
	rows, err := tx.QueryContext(ctx, catalogScope(ctx)+`
		SELECT id
		FROM oauth_connections
			WHERE provider = ? AND oauth_principal_hash = ? AND oauth_principal_verified = 1 AND id != ?
		ORDER BY id`, provider, principalHash, canonicalID)
	if err != nil {
		return fmt.Errorf("listing verified OAuth principal connections: %w", err)
	}
	type sourceConnection struct {
		id string
	}
	var sources []sourceConnection
	for rows.Next() {
		var source sourceConnection
		if err := rows.Scan(&source.id); err != nil {
			rows.Close()
			return fmt.Errorf("scanning verified OAuth principal connection: %w", err)
		}
		sources = append(sources, source)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, source := range sources {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_configs SET oauth_connection_id = ?, updated_at = datetime('now')
			WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND provider = ? AND auth_method = ? AND oauth_connection_id = ?`, canonicalID, provider, models.AuthMethodOAuth, source.id); err != nil {
			return fmt.Errorf("moving verified OAuth principal models: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_connections WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ? AND provider = ?`, source.id, provider); err != nil {
			return fmt.Errorf("deleting adopted OAuth principal connection: %w", err)
		}
	}
	return nil
}

// AdoptUnrefreshableOpenAIConnectionIfPrincipalMatches records freshly verified
// ownership evidence for an expired Codex connection, then links it to a healthy
// connection only when their provider-verified principals match exactly.
func (r *LLMConfigRepo) AdoptUnrefreshableOpenAIConnectionIfPrincipalMatches(ctx context.Context, modelID, sourceID string, expectedRevision int64, principalHash string) (bool, error) {
	principalHash = strings.TrimSpace(principalHash)
	if principalHash == "" {
		return false, nil
	}
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return false, err
	}
	defer cleanup()

	var sourceRevision int64
	err = tx.QueryRowContext(ctx, catalogScope(ctx)+`
		SELECT oauth_revision
		FROM oauth_connections
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ? AND provider = ? AND oauth_revision = ?
		  AND oauth_access_token != ''
		  AND (oauth_needs_reauth = 1 OR oauth_refresh_token = '' OR
		       (oauth_expires_at > 0 AND oauth_expires_at <= CAST(strftime('%s', 'now') AS INTEGER) * 1000))
		  AND EXISTS (
			SELECT 1 FROM agent_configs
			WHERE org_id=oauth_connections.org_id AND id = ? AND provider = ? AND auth_method = ? AND oauth_connection_id = oauth_connections.id
		  )`, sourceID, models.ProviderOpenAI, expectedRevision,
		modelID, models.ProviderOpenAI, models.AuthMethodOAuth).Scan(&sourceRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("loading unrefreshable OpenAI OAuth connection: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE oauth_connections
		SET oauth_principal_hash = ?, oauth_principal_verified = 1, updated_at = datetime('now')
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ? AND provider = ? AND oauth_revision = ?`, principalHash, sourceID, models.ProviderOpenAI, sourceRevision); err != nil {
		return false, fmt.Errorf("persisting verified OpenAI OAuth principal: %w", err)
	}

	type targetConnection struct {
		id string
	}
	rows, err := tx.QueryContext(ctx, catalogScope(ctx)+`
		SELECT id
		FROM oauth_connections
			WHERE provider = ? AND id != ? AND oauth_principal_hash = ? AND oauth_principal_verified = 1
		  AND oauth_needs_reauth = 0
		  AND oauth_access_token != '' AND oauth_refresh_token != ''
		  AND oauth_expires_at > CAST(strftime('%s', 'now') AS INTEGER) * 1000
		ORDER BY id`, models.ProviderOpenAI, sourceID, principalHash)
	if err != nil {
		return false, fmt.Errorf("finding matching healthy OpenAI OAuth connection: %w", err)
	}
	var targets []targetConnection
	for rows.Next() {
		var target targetConnection
		if err := rows.Scan(&target.id); err != nil {
			rows.Close()
			return false, fmt.Errorf("scanning matching healthy OpenAI OAuth connection: %w", err)
		}
		targets = append(targets, target)
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(targets) != 1 {
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return false, nil
	}
	target := targets[0]
	if _, err := tx.ExecContext(ctx, `
		UPDATE agent_configs SET oauth_connection_id = ?, updated_at = datetime('now')
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND provider = ? AND auth_method = ? AND oauth_connection_id = ?`, target.id, models.ProviderOpenAI, models.AuthMethodOAuth, sourceID); err != nil {
		return false, fmt.Errorf("moving matched OpenAI OAuth models: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_connections WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ? AND provider = ?`, sourceID, models.ProviderOpenAI); err != nil {
		return false, fmt.Errorf("deleting matched expired OpenAI OAuth connection: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (r *LLMConfigRepo) UpdateLinkedOAuthConnectionTokensIfRevision(ctx context.Context, modelID, connectionID string, expectedRevision int64, provider models.LLMProvider, accessToken, refreshToken string, expiresAt int64, accountID ...string) (bool, error) {
	identityAssignment := ""
	args := []any{accessToken, refreshToken, expiresAt}
	if len(accountID) > 0 {
		identityAssignment = ", oauth_account_id = ?"
		args = append(args, accountID[0])
	}
	args = append(args, connectionID, provider, expectedRevision, modelID, provider, models.AuthMethodOAuth)
	result, err := execBoundSQLite(ctx, r.db, `
		UPDATE oauth_connections
		SET oauth_access_token = ?, oauth_refresh_token = ?, oauth_expires_at = ?`+identityAssignment+`,
			oauth_needs_reauth = 0, updated_at = datetime('now')
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ? AND provider = ? AND oauth_revision = ?
		  AND EXISTS (
			SELECT 1 FROM agent_configs
			WHERE org_id=oauth_connections.org_id AND id = ? AND provider = ? AND auth_method = ? AND oauth_connection_id = oauth_connections.id
		  )`, args...)
	if err != nil {
		return false, fmt.Errorf("conditionally updating linked OAuth connection tokens: %w", err)
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

func (r *LLMConfigRepo) UpdateLinkedOAuthConnectionAccountIDIfRevision(ctx context.Context, modelID, connectionID string, expectedRevision int64, provider models.LLMProvider, accountID string) (bool, error) {
	result, err := execBoundSQLite(ctx, r.db, `
		UPDATE oauth_connections SET oauth_account_id = ?, updated_at = datetime('now')
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ? AND provider = ? AND oauth_revision = ?
		  AND EXISTS (
			SELECT 1 FROM agent_configs
			WHERE org_id=oauth_connections.org_id AND id = ? AND provider = ? AND auth_method = ? AND oauth_connection_id = oauth_connections.id
		  )`, accountID, connectionID, provider, expectedRevision, modelID, provider, models.AuthMethodOAuth)
	if err != nil {
		return false, fmt.Errorf("conditionally updating linked OAuth connection account identity: %w", err)
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

func (r *LLMConfigRepo) MarkLinkedOAuthConnectionNeedsReauthIfRevision(ctx context.Context, modelID, connectionID string, expectedRevision int64, provider models.LLMProvider) (bool, error) {
	result, err := execBoundSQLite(ctx, r.db, `
		UPDATE oauth_connections SET oauth_needs_reauth = 1, updated_at = datetime('now')
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ? AND provider = ? AND oauth_revision = ?
		  AND EXISTS (
			SELECT 1 FROM agent_configs
			WHERE org_id=oauth_connections.org_id AND id = ? AND provider = ? AND auth_method = ? AND oauth_connection_id = oauth_connections.id
		  )`, connectionID, provider, expectedRevision, modelID, provider, models.AuthMethodOAuth)
	if err != nil {
		return false, fmt.Errorf("marking linked OAuth connection reauthentication required: %w", err)
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// DisconnectLinkedOAuthConnection removes access while retaining the verified identity
// so signed-out provider cards can still be recognized during a later sign-in.
func (r *LLMConfigRepo) DisconnectLinkedOAuthConnection(ctx context.Context, modelID, connectionID string, expectedRevision int64, provider models.LLMProvider) (bool, error) {
	// Read the type before clearing credentials, including connections predating
	// the account-type column. The update's revision guard protects this snapshot.
	connection, err := r.GetOAuthConnectionByID(ctx, connectionID)
	if err != nil {
		return false, err
	}
	if connection == nil || connection.Revision != expectedRevision || connection.Provider != provider {
		return false, nil
	}
	accountType := oauthAccountType(provider, connection.RefreshToken)
	if accountType == "" {
		accountType = connection.AccountType
	}
	result, err := execBoundSQLite(ctx, r.db, `
		UPDATE oauth_connections
			SET oauth_account_type = ?, oauth_access_token = '', oauth_refresh_token = '', oauth_expires_at = 0,
			oauth_needs_reauth = 1,
			oauth_revision = oauth_revision + 1, updated_at = datetime('now')
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ? AND provider = ? AND oauth_revision = ?
		  AND EXISTS (
			SELECT 1 FROM agent_configs
			WHERE org_id=oauth_connections.org_id AND id = ? AND provider = ? AND auth_method = ? AND oauth_connection_id = oauth_connections.id
		  )`, accountType, connectionID, provider, expectedRevision, modelID, provider, models.AuthMethodOAuth)
	if err != nil {
		return false, fmt.Errorf("disconnecting linked OAuth connection: %w", err)
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

func (r *LLMConfigRepo) RenameOAuthConnection(ctx context.Context, connectionID, name string) error {
	connectionID = strings.TrimSpace(connectionID)
	name = strings.TrimSpace(name)
	if connectionID == "" {
		return fmt.Errorf("%w: connection is required", persistence.ErrOAuthConnectionNotFound)
	}
	if name == "" {
		return fmt.Errorf("OAuth connection name is required")
	}
	if len(name) > 200 {
		return fmt.Errorf("OAuth connection name must be at most 200 characters")
	}
	result, err := execBoundSQLite(ctx, r.db,
		`UPDATE oauth_connections SET name = ?, updated_at = datetime('now') WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ?`, name, connectionID)
	if err != nil {
		return fmt.Errorf("renaming OAuth connection: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking OAuth connection rename: %w", err)
	}
	if changed != 1 {
		return persistence.ErrOAuthConnectionNotFound
	}
	return nil
}

func (r *LLMConfigRepo) MoveModelsToOAuthConnection(ctx context.Context, modelIDs []string, connectionID string) error {
	connectionID = strings.TrimSpace(connectionID)
	if connectionID == "" {
		return fmt.Errorf("%w: connection is required", persistence.ErrOAuthConnectionInvalidMove)
	}
	seen := make(map[string]struct{}, len(modelIDs))
	ids := make([]string, 0, len(modelIDs))
	for _, id := range modelIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			return fmt.Errorf("%w: model identifiers must not be empty", persistence.ErrOAuthConnectionInvalidMove)
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return fmt.Errorf("%w: at least one model is required", persistence.ErrOAuthConnectionInvalidMove)
	}

	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return fmt.Errorf("begin move OAuth models tx: %w", err)
	}
	defer cleanup()
	var provider models.LLMProvider
	if err := tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT provider FROM oauth_connections WHERE id = ?`, connectionID).Scan(&provider); err != nil {
		if err == sql.ErrNoRows {
			return persistence.ErrOAuthConnectionNotFound
		}
		return fmt.Errorf("loading target OAuth connection: %w", err)
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	var compatible int
	if err := tx.QueryRowContext(ctx, catalogScope(ctx)+`
		SELECT COUNT(*) FROM agent_configs
		WHERE id IN (`+placeholders+`) AND provider = ? AND auth_method = ? AND (provider != 'openai_compatible' OR (preset_slug = 'openvibely' AND base_url = 'https://openvibely.ai/inference/v1'))`,
		append(args, provider, models.AuthMethodOAuth)...,
	).Scan(&compatible); err != nil {
		return fmt.Errorf("validating OAuth models for move: %w", err)
	}
	if compatible != len(ids) {
		return fmt.Errorf("%w: all selected models must exist and use %s OAuth", persistence.ErrOAuthConnectionInvalidMove, provider)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE agent_configs
		SET oauth_connection_id = ?, oauth_access_token = '', oauth_refresh_token = '',
			oauth_expires_at = 0, oauth_account_id = '', oauth_needs_reauth = 0,
			updated_at = datetime('now')
		WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id IN (`+placeholders+`)`, append([]any{connectionID}, args...)...); err != nil {
		return fmt.Errorf("moving models to OAuth connection: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit move OAuth models tx: %w", err)
	}
	return nil
}

func (r *LLMConfigRepo) DeleteOAuthConnection(ctx context.Context, connectionID string) error {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return fmt.Errorf("begin delete OAuth connection tx: %w", err)
	}
	defer cleanup()
	var linked int
	if err := tx.QueryRowContext(ctx, catalogScope(ctx)+`SELECT COUNT(*) FROM agent_configs WHERE oauth_connection_id = ?`, connectionID).Scan(&linked); err != nil {
		return fmt.Errorf("counting linked OAuth models: %w", err)
	}
	if linked != 0 {
		return fmt.Errorf("%w: %d model(s)", persistence.ErrOAuthConnectionLinked, linked)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_connections WHERE org_id=`+catalogWriteOrgSQL(ctx)+` AND id = ?`, connectionID); err != nil {
		return fmt.Errorf("deleting OAuth connection: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete OAuth connection tx: %w", err)
	}
	return nil
}

// Apply draft credentials inside the model transaction so failed or stale saves
// cannot rotate a shared account independently of the model changes.
func applyPendingModelOAuthTx(ctx context.Context, tx *manualTx, cfg *models.LLMConfig) error {
	draft := cfg.PendingOAuthConnection
	if draft == nil {
		return nil
	}
	if cfg.AuthMethod != models.AuthMethodOAuth || cfg.Provider != draft.Provider || (draft.ID != "" && draft.ID != cfg.OAuthConnectionID) {
		return fmt.Errorf("OAuth account selection changed; connect OAuth again")
	}
	// Check every account that consolidation would replace, inside the same
	// writer transaction as the save. A new draft's own revision cannot guard
	// accounts authorized or refreshed since this sign-in began.
	if principal := strings.TrimSpace(draft.PrincipalHash); principal != "" || draft.ID != "" {
		rows, err := tx.QueryContext(ctx, catalogScope(ctx)+`SELECT id, oauth_revision, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id FROM oauth_connections
   WHERE provider = ? AND (id = ? OR (oauth_principal_hash = ? AND oauth_principal_verified = 1 AND id != ?))`, cfg.Provider, draft.ID, principal, cfg.OAuthConnectionID)
		if err != nil {
			return err
		}
		stale := false
		for rows.Next() {
			id, snapshot, err := scanOAuthCredentialSnapshot(rows)
			if err != nil {
				rows.Close()
				return err
			}
			observed, exists := draft.ObservedCredentials[id]
			if !exists || observed != snapshot {
				stale = true
			}
		}
		err = rows.Err()
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if stale {
			return persistence.ErrOAuthConnectionChanged
		}
	}
	revision := draft.Revision
	if draft.ID == "" {
		revision = cfg.OAuthConfigRevision
	}
	updated, err := replaceLinkedOAuthConnectionTx(ctx, tx, cfg.ID, cfg.OAuthConnectionID, revision, cfg.Provider, draft.AccessToken, draft.RefreshToken, draft.ExpiresAt, draft.AccountID, draft.ProviderDisplayName, draft.PrincipalHash)
	if err != nil {
		return err
	}
	if !updated {
		return persistence.ErrOAuthConnectionChanged
	}
	cfg.OAuthConfigRevision = revision + 1
	return nil
}

func oauthAccountType(provider models.LLMProvider, token string) string {
	if provider != models.ProviderGemini {
		return ""
	}
	switch geminiclient.OAuthAuthMethod(token) {
	case "gcp":
		return "business"
	case "consumer":
		return "personal"
	default:
		return ""
	}
}
