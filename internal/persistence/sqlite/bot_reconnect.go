package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Renames do not advance the credential revision. Compare against the live
// name under the write lock, including when credentials were just verified.
func mergeBotName(ctx context.Context, q sqlExecutor, c *channel.Connection, original string) error {
	var current string
	err := q.QueryRowContext(ctx, `SELECT display_name FROM channel_connections WHERE id=? AND revision=? AND org_id=`+memberOrgSQL(ctx), c.ID, c.Revision).Scan(&current)
	if err == sql.ErrNoRows {
		return channel.ErrConflict
	}
	if err != nil {
		return err
	}
	if c.DisplayName == original {
		c.DisplayName = current
	} else if current != original && current != c.DisplayName {
		return channel.ErrConflict
	}
	return nil
}

// SaveBotLabels leaves the credential revision, lease and verified destinations
// intact. A simultaneous project grant edit needs the normal full save instead.
func (s *ChannelStore) SaveBotLabels(ctx context.Context, project string, c channel.Connection, a channel.Assignment, previousName string, sealed []byte) (bool, error) {
	var saved bool
	err := withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if err := authorizeChannelOwner(ctx, q, c.OwnerKind, c.OwnerID, project); err != nil {
			return err
		}
		if project != "" {
			var current channel.Assignment
			err := q.QueryRowContext(ctx, `SELECT active,is_default,revision FROM channel_assignments WHERE project_id=? AND connection_id=?`, project, c.ID).Scan(&current.Active, &current.Default, &current.Revision)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if current != a {
				return nil
			}
		}
		if err := mergeBotName(ctx, q, &c, previousName); err != nil {
			return err
		}
		if err := channelChange(q.ExecContext(ctx, `UPDATE channel_connections SET display_name=?,bot_username=?
			WHERE id=? AND revision=? AND provider=? AND scope=? AND account=?
			AND owner_kind=? AND owner_id=? AND credential_ref='channel_bots' AND legacy=0 AND org_id=`+memberOrgSQL(ctx),
			c.DisplayName, c.BotUsername, c.ID, c.Revision, c.Provider, c.Scope, c.Account, c.OwnerKind, c.OwnerID)); err != nil {
			return err
		}
		if sealed != nil {
			if err := channelChange(q.ExecContext(ctx, `UPDATE channel_mailboxes SET sealed=? WHERE connection_id=?`, sealed, c.ID)); err != nil {
				return err
			}
		}
		saved = true
		return nil
	})
	return saved, err
}

// Only the current runtime may refresh a verified name without a configuration edit.
func (s *ChannelStore) RefreshBotUsername(ctx context.Context, c channel.Connection) error {
	if !persistence.ServerMaintenance(ctx) {
		return persistence.ErrProjectDenied
	}
	_, err := s.db.ExecContext(ctx, `UPDATE channel_connections SET bot_username=? WHERE id=? AND provider=? AND scope=? AND account=? AND revision=? AND credential_ref='channel_bots' AND enabled=1 AND bot_username<>?`, c.BotUsername, c.ID, c.Provider, c.Scope, c.Account, c.Revision, c.BotUsername)
	return err
}

func (s *ChannelStore) MarkBotDisconnected(ctx context.Context, c channel.Connection) error {
	if !persistence.ServerMaintenance(ctx) {
		return persistence.ErrProjectDenied
	}
	return channelChange(s.db.ExecContext(ctx, `UPDATE channel_connections SET config=json_set(config,'$.disconnected',json('true')) WHERE id=? AND revision=? AND enabled=0 AND credential_ref='channel_bots'`, c.ID, c.Revision))
}

type inheritedBotList struct{ project, field string }

// Read every assigned project's inherited lists, including dormant lists. Never
// replace an account override or use its values to validate another project.
func inheritedBotLists(ctx context.Context, q sqlExecutor, c channel.Connection, project string, active bool) (map[inheritedBotList][]channel.Member, error) {
	rows, err := q.QueryContext(ctx, `SELECT p.project_id,p.rules FROM channel_permissions p
        JOIN channel_connections c ON c.provider=p.provider AND c.id=? AND c.credential_ref='channel_bots'
        LEFT JOIN channel_assignments a ON a.connection_id=c.id AND a.project_id=p.project_id
        WHERE CASE WHEN p.project_id=? THEN ? ELSE a.active END`, c.ID, project, active)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fields := channel.Fields(c.Provider)
	lists := map[inheritedBotList][]channel.Member{}
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var d channel.Document
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			return nil, err
		}
		for key, f := range fields {
			if f.List && d[c.ID][key].Members == nil {
				lists[inheritedBotList{id, key}] = d[""][key].Members
			}
		}
	}
	return lists, rows.Err()
}

// SaveBot verifies inherited bindings outside the writer on reconnect and
// commits them with the new credential, fenced against concurrent edits.
func (s *ChannelStore) SaveBot(ctx context.Context, project string, c channel.Connection, a channel.Assignment, sealed []byte, originalName string, validate func(context.Context, string, string) error) error {
	if !channel.IsBot(c.Provider) || c.CredentialRef != "channel_bots" {
		return channel.ErrUnavailable
	}
	if validate == nil {
		return s.saveMailbox(ctx, project, c, a, sealed, false, "", &originalName, nil)
	}
	if c.Revision == 0 {
		return channel.ErrUnavailable
	}
	if err := s.CheckNativeOwner(ctx, project, c); err != nil {
		return err
	}
	lists, err := inheritedBotLists(ctx, s.db, c, project, a.Active)
	if err != nil {
		return err
	}
	var ids []string
	for list, members := range lists {
		for _, m := range members {
			if channel.UserIdentityField(c.Provider, list.field, m.ID) {
				ids = append(ids, m.ID)
			}
		}
	}
	known, err := s.knownIdentities(ctx, c.Provider, ids)
	if err != nil {
		return err
	}
	profiles := map[channel.IdentityKey]channel.IdentityProfile{}
	ctx = channel.WithVerifiedIdentities(ctx, profiles)
	valid := map[[2]string]bool{}
	for list, members := range lists {
		for _, m := range members {
			key := [2]string{list.field, m.ID}
			if _, ok := valid[key]; !ok {
				valid[key] = channel.VerifyBotMember(ctx, known, c, list.field, m.ID, validate) == nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	return s.saveMailbox(ctx, project, c, a, sealed, false, "", &originalName, func(q sqlExecutor) error {
		live, err := inheritedBotLists(ctx, q, c, project, a.Active)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(live, lists) {
			return channel.ErrConflict
		}
		for list, members := range live {
			if _, err := q.ExecContext(ctx, `DELETE FROM channel_verified_members WHERE project_id=? AND connection_id=? AND field=?`, list.project, c.ID, list.field); err != nil {
				return err
			}
			for _, m := range members {
				if !valid[[2]string{list.field, m.ID}] {
					continue
				}
				name := channel.DestinationNames(ctx)[channel.BotProof{Connection: c.ID, Field: list.field, ID: m.ID, Revision: c.Revision}]
				if err := channelChange(q.ExecContext(ctx, `INSERT INTO channel_verified_members(project_id,connection_id,field,native_id,run_as,revision,grant_revision,destination_name) SELECT project_id,connection_id,?,?,?,?,grant_revision,? FROM channel_assignments WHERE project_id=? AND connection_id=? AND active=1`, list.field, m.ID, m.RunAs, c.Revision+1, name, list.project, c.ID)); err != nil {
					return err
				}
			}
		}
		actor, _ := models.PrincipalFromContext(ctx)
		return saveChannelIdentities(ctx, q, c.Provider, actor.UserID)
	})
}
