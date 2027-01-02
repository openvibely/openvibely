package sqlite

import (
	"context"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// ImportBot saves a verified bot and its delivery progress once. Project access,
// permissions, routes and conversation bindings start empty for a new account.
func (s *ChannelStore) ImportBot(ctx context.Context, c channel.Connection, sealed []byte, offset string) error {
	org, ok := persistence.MaintenanceOrg(ctx)
	if !ok || org != models.DefaultOrgID || !channel.IsBot(c.Provider) || c.ID != "imported-"+c.Provider || len(sealed) == 0 {
		return channel.ErrUnavailable
	}
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		var exists bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_connections WHERE id=?)`, c.ID).Scan(&exists); err != nil || exists {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO channel_connections(id,provider,owner_kind,owner_id,org_id,scope,account,display_name,bot_username,credential_ref,enabled) VALUES(?,?,'organization',?,?,?,?,?,?,'channel_bots',1)`, c.ID, c.Provider, org, org, c.Scope, c.Account, c.DisplayName, c.BotUsername); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO channel_mailboxes VALUES(?,?)`, c.ID, sealed); err != nil {
			return err
		}
		legacy := "legacy:" + c.Provider
		// A pre-upgrade receipt closes admission across all future projects.
		if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO channel_bot_events SELECT ?,event_id,x'5b5d' FROM channel_receipts WHERE connection_id=?`, c.ID, legacy); err != nil {
			return err
		}
		if c.Provider == "slack" {
			if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO channel_bot_events SELECT ?,event_key,x'5b5d' FROM slack_inbound_receipts WHERE substr(event_key,1,length(?)+1)=?||'|'`, c.ID, c.Scope, c.Scope); err != nil {
				return err
			}
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO channel_runtime(connection_id,checkpoint,pagination) SELECT ?,coalesce(nullif(checkpoint,''),?),pagination FROM channel_runtime WHERE connection_id=?`, c.ID, offset, legacy); err != nil {
			return err
		}
		_, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO channel_runtime(connection_id,checkpoint) VALUES(?,?)`, c.ID, offset)
		return err
	})
}
