package sqlite

import (
	"context"
	"database/sql"
	"reflect"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func (s *ChannelStore) SetEmailAuthOff(v bool) { s.emailAuthOff = v }

// ProjectMailboxes reads assigned mailboxes without granting access to the
// permissions editor, sender lists or delegated identities.
func (s *ChannelStore) ProjectMailboxes(ctx context.Context, project string) ([]persistence.ProjectMailbox, error) {
	p, _ := models.PrincipalFromContext(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT c.id,c.scope,c.account,c.display_name,c.enabled,m.sealed,
  coalesce(nullif(json_extract(own.value,'$."inbound.sender".mode'),''),
           json_extract(r.rules,'$.""."inbound.sender".mode'),'off')
 FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
 JOIN project_organizations o ON o.project_id=a.project_id AND o.org_id=c.org_id
 LEFT JOIN channel_mailboxes m ON m.connection_id=c.id
 LEFT JOIN channel_permissions r ON r.project_id=a.project_id AND r.provider='email'
 LEFT JOIN json_each(r.rules) own ON own.key=c.id
 WHERE `+analyticsProjectPredicate(ctx, "a.project_id", project)+` AND a.active=1
 AND c.provider='email' AND c.legacy=0 AND c.credential_ref='channel_mailboxes'
 AND (c.owner_kind='organization' OR (c.owner_kind='user' AND c.owner_id=?)) ORDER BY c.id`, project, p.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []persistence.ProjectMailbox
	for rows.Next() {
		var mailbox persistence.ProjectMailbox
		if err := rows.Scan(&mailbox.ID, &mailbox.Scope, &mailbox.Account, &mailbox.DisplayName, &mailbox.Enabled, &mailbox.Sealed, &mailbox.SenderMode); err != nil {
			return nil, err
		}
		// All Projects can include the same mailbox with different sender policies.
		if n := len(out); n > 0 && out[n-1].ID == mailbox.ID {
			out[n-1].SenderMode = "unknown"
			continue
		}
		out = append(out, mailbox)
	}
	return out, rows.Err()
}

// CheckNativeOwner runs before a credential test. SaveNative repeats the
// check under the write lock to cover concurrent role changes.
func (s *ChannelStore) CheckNativeOwner(ctx context.Context, project string, c channel.Connection) error {
	return authorizeChannelOwner(ctx, s.db, c.OwnerKind, c.OwnerID, project)
}

// SaveNative commits the credential reference, runtime fence and project grant together.
func (s *ChannelStore) SaveNative(ctx context.Context, project string, c channel.Connection, a channel.Assignment, sealed []byte, disconnect bool) error {
	return s.SaveMailbox(ctx, project, c, a, sealed, disconnect, "")
}

// A changed IMAP endpoint must fence the old lease and cursor in the
// same transaction as the new encrypted settings, even on a port-only edit.
func (s *ChannelStore) SaveMailbox(ctx context.Context, project string, c channel.Connection, a channel.Assignment, sealed []byte, disconnect bool, resetScope string) error {
	return s.saveMailbox(ctx, project, c, a, sealed, disconnect, resetScope, nil, nil)
}

func (s *ChannelStore) saveMailbox(ctx context.Context, project string, c channel.Connection, a channel.Assignment, sealed []byte, disconnect bool, resetScope string, originalBotName *string, afterAssign func(sqlExecutor) error) error {
	previousScope := c.Scope
	if resetScope != "" {
		if c.Provider != "email" || c.Revision == 0 || c.CredentialRef != "channel_mailboxes" {
			return channel.ErrUnavailable
		}
		previousScope = resetScope
	}
	if c.ID == "" || strings.HasPrefix(c.ID, "legacy:") || c.Provider != "email" && c.Provider != "github" && !channel.IsBot(c.Provider) || a.Default && !a.Active {
		return channel.ErrUnavailable
	}
	return s.withReviewTx(ctx, func(q sqlExecutor, files *staleFiles) error {
		if err := authorizeChannelOwner(ctx, q, c.OwnerKind, c.OwnerID, project); err != nil {
			return err
		}
		if originalBotName != nil && c.Revision != 0 {
			if err := mergeBotName(ctx, q, &c, *originalBotName); err != nil {
				return err
			}
		}
		if c.Revision == 0 {
			if err := channelChange(q.ExecContext(ctx, `INSERT INTO channel_connections(org_id,id,provider,scope,account,owner_kind,owner_id,credential_ref,config,display_name,enabled,bot_username) VALUES(`+memberOrgSQL(ctx)+`,?,?,?,?,?,?,?,?,?,?,?)`, c.ID, c.Provider, c.Scope, c.Account, c.OwnerKind, c.OwnerID, c.CredentialRef, c.Config, c.DisplayName, c.Enabled, c.BotUsername)); err != nil {
				return err
			}
		} else {
			if err := channelChange(q.ExecContext(ctx, `UPDATE channel_connections SET scope=?,config=?,display_name=?,bot_username=?,enabled=?,revision=revision+1 WHERE id=? AND revision=? AND provider=? AND scope=? AND account=? AND owner_kind=? AND owner_id=? AND credential_ref=? AND org_id=`+memberOrgSQL(ctx)+` AND legacy=0`, c.Scope, c.Config, c.DisplayName, c.BotUsername, c.Enabled, c.ID, c.Revision, c.Provider, previousScope, c.Account, c.OwnerKind, c.OwnerID, c.CredentialRef)); err != nil {
				return err
			}
			if channel.IsBot(c.Provider) {
				if _, err := q.ExecContext(ctx, `UPDATE channel_verified_members SET revision=revision+1 WHERE connection_id=? AND revision=?`, c.ID, c.Revision); err != nil {
					return err
				}
			}
			if _, err := q.ExecContext(ctx, `UPDATE channel_runtime SET lease='',expires=0 WHERE connection_id=?`, c.ID); err != nil {
				return err
			}
		}
		if c.Provider == "email" || channel.IsBot(c.Provider) {
			if resetScope != "" {
				if _, err := q.ExecContext(ctx, `UPDATE channel_runtime SET checkpoint='',pagination='' WHERE connection_id=?`, c.ID); err != nil {
					return err
				}
			}
			if len(sealed) == 0 && c.Enabled {
				return channel.ErrUnavailable
			}
			if _, err := q.ExecContext(ctx, `INSERT INTO channel_mailboxes VALUES(?,?) ON CONFLICT(connection_id) DO UPDATE SET sealed=excluded.sealed`, c.ID, sealed); err != nil {
				return err
			}
		}
		if !a.Active && a.Revision == 0 {
			// Never assigned is distinct from revoked. Reject stale forms if a grant appeared.
			var exists bool
			if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_assignments WHERE project_id=? AND connection_id=?)`, project, c.ID).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return channel.ErrConflict
			}
		} else if err := assignChannel(ctx, q, files, project, c.ID, a.Active, a.Default, a.Revision); err != nil {
			return err
		}
		if afterAssign != nil {
			return afterAssign(q)
		}
		if disconnect {
			_, err := q.ExecContext(ctx, `UPDATE channel_assignments SET active=0,is_default=0,revision=revision+1,grant_revision=revision+1 WHERE connection_id=? AND active=1`, c.ID)
			return err
		}
		return nil
	})
}

// MailboxAssigned checks the whole installation, not just the project being edited.
func (s *ChannelStore) MailboxAssigned(ctx context.Context, c channel.Connection) (bool, error) {
	var assigned bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
        SELECT 1 FROM channel_connections c JOIN channel_assignments a ON a.connection_id=c.id
        WHERE c.id=? AND c.revision=? AND c.provider IN ('email','slack','discord','telegram') AND c.enabled=1 AND a.active=1
    )`, c.ID, c.Revision).Scan(&assigned)
	return assigned, err
}

func (s *ChannelStore) Mailbox(ctx context.Context, c channel.Connection) ([]byte, error) {
	var sealed []byte
	err := s.db.QueryRowContext(ctx, `SELECT sealed FROM channel_mailboxes JOIN channel_connections ON connection_id=id WHERE id=? AND revision=? AND `+channelVisibility(ctx), c.ID, c.Revision).Scan(&sealed)
	if err == sql.ErrNoRows {
		return nil, persistence.ErrProjectDenied
	}
	return sealed, err
}

// EmailActor is a header-only preflight. The signed message and current
// delegation are checked again at handoff. Lookup errors remain retryable.
func (s *ChannelStore) EmailActor(ctx context.Context, o channel.Origin, sender string) (models.Principal, error) {
	if s.emailAuthOff || o.Provider != "email" || !channel.ValidAddress(sender) {
		return models.Principal{}, channel.ErrUnavailable
	}
	d, _, err := readRules(ctx, s.db, o.Project, "email")
	if err != nil {
		return models.Principal{}, err
	}
	actor := d.EmailActor(o.ConnectionID, sender)
	if actor == "" {
		return models.Principal{}, channel.ErrEmailSenderDenied
	}
	role, err := projectRole(ctx, s.db, actor, o.Project)
	if err != nil {
		return models.Principal{}, err
	}
	if role != "owner" && role != "maintainer" && role != "editor" {
		return models.Principal{}, channel.ErrEmailSenderDenied
	}
	u, err := NewOrganizationRepo(s.db).UserByID(ctx, actor)
	if err != nil {
		return models.Principal{}, err
	}
	if u == nil || u.Disabled {
		return models.Principal{}, channel.ErrEmailSenderDenied
	}
	return u.Principal, nil
}

// ResolveGitHub considers only this actor's grants on the resolved server.
// A tombstone or a grant on another server still prevents singleton fallback.
func (s *ChannelStore) ResolveGitHub(ctx context.Context, project, host, id string) (channel.Origin, string, error) {
	p, _ := models.PrincipalFromContext(ctx)
	pin, err := s.SelectedGitHub(ctx, project)
	if err != nil || pin != "" && id != "" && pin != id {
		return channel.Origin{}, "", channel.ErrUnavailable
	}
	if pin != "" {
		id = pin
	}
	var selected, config string
	var count int
	var def, eligible bool
	err = s.db.QueryRowContext(ctx, `WITH candidates AS (
 SELECT c.id,c.config,a.is_default,(a.active AND c.enabled AND c.scope=? AND (c.owner_kind='organization' OR c.owner_id=?) AND (?='' OR c.id=?)) AS eligible
 FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
 WHERE a.project_id=? AND c.provider='github' AND c.legacy=0 AND c.credential_ref LIKE 'native:%')
 SELECT id,config,is_default,eligible,sum(eligible) OVER () FROM candidates ORDER BY eligible DESC,is_default DESC LIMIT 1`, host, p.UserID, id, id, project).Scan(&selected, &config, &def, &eligible, &count)
	if err == sql.ErrNoRows {
		o, err := s.Resolve(ctx, project, "github", id)
		return o, "", err
	}
	if err != nil || !eligible || count > 1 && !def {
		return channel.Origin{}, "", channel.ErrUnavailable
	}
	o, err := s.Resolve(ctx, project, "github", selected)
	if err != nil || o.Scope != host {
		return channel.Origin{}, "", channel.ErrUnavailable
	}
	return o, config, nil
}
func (s *ChannelStore) GitHubCurrent(ctx context.Context, a channel.Action) error {
	rev, decision := checkChannelAction(ctx, s.db, a)
	if id := persistence.ChannelReview(ctx); id != "" {
		reviewed := persistence.ReviewedAction{Action: a}
		if d := persistence.IssueDispatch(ctx); d != nil {
			reviewed.Issue = &d.ReviewedIssue
		}
		if decision != channel.ErrReview || !matchesChannelReview(ctx, s.db, id, "unknown", reviewed, rev) {
			return channel.ErrUnavailable
		}
		return nil
	}
	return decision
}

// CheckWebhook revalidates the authenticated snapshot in the task write transaction.
func (s *ChannelStore) CheckWebhook(ctx context.Context, tx persistence.Tx, endpoint *models.WebhookEndpoint) error {
	q, err := executorFromTx(tx)
	if err != nil {
		return err
	}
	current, err := scanWebhookEndpoint(q.QueryRowContext(ctx, `SELECT `+webhookColumns+` FROM webhook_endpoints WHERE id=?`, endpoint.ID))
	if err == nil && endpoint.RouteRevision != 0 {
		current, err = routedEndpoint(ctx, q, current, endpoint.ProjectID)
	}
	if err != nil || !current.Enabled || !reflect.DeepEqual(current, endpoint) {
		return channel.ErrUnavailable
	}
	o, err := resolveChannel(ctx, q, current.ProjectID, "webhook", "legacy:webhook:"+current.ID)
	if err != nil {
		return err
	}
	p, _ := models.PrincipalFromContext(ctx)
	o.Principal = p.UserID
	o.Sender = current.ID
	_, err = checkChannelAction(ctx, q, channel.Action{Origin: o, Operation: "ingest", Kind: "endpoint", Target: current.ID})
	return err
}
