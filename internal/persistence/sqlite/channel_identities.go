package sqlite

import (
	"context"
	"encoding/json"

	"github.com/openvibely/openvibely/internal/channel"
)

// Query only requested IDs. Profile data from another project or a personal
// connection is never returned to the permissions editor.
func (s *ChannelStore) KnownChannelIdentities(ctx context.Context, project, provider string, ids []string) (map[channel.IdentityKey]bool, error) {
	known := make(map[channel.IdentityKey]bool)
	if len(ids) == 0 {
		return known, nil
	}
	accounts, denied, err := policyAccounts(ctx, s.db, project, provider)
	if err != nil {
		return nil, err
	}
	scopes := map[string]bool{}
	for _, a := range accounts {
		if a.Enabled && !denied[a.ID] {
			scopes[channel.ExternalIdentity(provider, a.Scope, "").Scope] = true
		}
	}
	matches, err := s.knownIdentities(ctx, provider, ids)
	if err != nil {
		return nil, err
	}
	for k := range matches {
		if scopes[k.Scope] {
			known[k] = true
		}
	}
	return known, nil
}

// Callers must first check authority over the project or reconnecting account.
func (s *ChannelStore) knownIdentities(ctx context.Context, provider string, ids []string) (map[channel.IdentityKey]bool, error) {
	known := map[channel.IdentityKey]bool{}
	if len(ids) == 0 {
		return known, nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT scope, external_id FROM channel_identities WHERE org_id=`+memberOrgSQL(ctx)+` AND provider=? AND external_id IN (SELECT value FROM json_each(?))`, provider, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var scope, id string
		if err := rows.Scan(&scope, &id); err != nil {
			return nil, err
		}
		known[channel.ExternalIdentity(provider, scope, id)] = true
	}
	return known, rows.Err()
}

func saveChannelIdentities(ctx context.Context, q sqlExecutor, provider string, actor string) error {
	for k, profile := range channel.VerifiedIdentities(ctx) {
		if k.Provider != provider {
			continue
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO channel_identities(org_id,provider,scope,external_id,username,display_name,verified_by)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(org_id,provider,scope,external_id) DO UPDATE SET
			username=excluded.username,display_name=excluded.display_name,verified_at=CURRENT_TIMESTAMP,verified_by=excluded.verified_by`,
			activeOrg(ctx), k.Provider, k.Scope, k.ID, profile.Username, profile.DisplayName, actor); err != nil {
			return err
		}
	}
	return nil
}
