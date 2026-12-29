package sqlite

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// RemoveNativeChannels commits the local selection together. Preserve disabled
// identities and revoked grants so old work cannot fall back to a singleton,
// and startup cannot import a deleted legacy installation a second time.
func (s *ChannelStore) RemoveNativeChannels(ctx context.Context, project string, accounts []channel.Connection, resets map[string]string, webhooks []string, discord bool, disconnects ...persistence.XDisconnect) error {
	actor, ok := models.PrincipalFromContext(ctx)
	if !ok || !hasOrganizationScope(ctx) || len(accounts)+len(disconnects) == 0 || models.IsSharedProjectID(project) {
		return persistence.ErrProjectDenied
	}
	// Only named GitHub accounts can be managed without a project. Verify each
	// stored provider and credential type under the same lock as the deletion.
	if project == "" && (len(disconnects) != 0 || len(resets) != 0 || len(webhooks) != 0 || discord) {
		return persistence.ErrProjectDenied
	}
	return s.withReviewTx(ctx, func(q sqlExecutor, files *staleFiles) error {
		if project == models.AllProjectsID {
			if _, err := orgActor(ctx, q, actor.UserID); err != nil {
				return err
			}
		}
		for _, c := range accounts {
			if err := removeNativeAccount(ctx, q, project, c); err != nil {
				return err
			}
			if err := projectAudit(ctx, q, project, actor.UserID, "channel.removed", c.ID, `{}`); err != nil {
				return err
			}
		}
		for _, d := range disconnects {
			if models.IsAggregateProject(d.Project) || (project != models.AllProjectsID && project != d.Project) {
				return persistence.ErrProjectDenied
			}
			if _, err := xAdmin(ctx, q, d.Project, d.Connection); err != nil {
				return err
			}
			var version int64
			if err := q.QueryRowContext(ctx, `SELECT version FROM x_grants WHERE connection=?`, d.Connection).Scan(&version); err != nil || version != d.Version {
				return channel.ErrConflict
			}
			if err := switchX(ctx, q, files, d.Connection, d.Revision, "disconnect"); err != nil {
				return err
			}
			if err := projectAudit(ctx, q, d.Project, actor.UserID, "channel.removed", d.Connection, `{}`); err != nil {
				return err
			}
		}
		return removeChannelsTx(ctx, q, project, resets, webhooks, discord)
	})
}

func removeNativeAccount(ctx context.Context, q sqlExecutor, project string, c channel.Connection) error {
	if err := q.QueryRowContext(ctx, `SELECT provider,owner_kind,owner_id,credential_ref FROM channel_connections WHERE org_id=`+memberOrgSQL(ctx)+` AND id=? AND revision=? AND legacy=0 AND credential_ref<>'native:deleted'`, c.ID, c.Revision).Scan(&c.Provider, &c.OwnerKind, &c.OwnerID, &c.CredentialRef); err != nil {
		if err != sql.ErrNoRows {
			return err
		}
		return channel.ErrConflict
	}
	if project == "" && (c.Provider != "github" || c.CredentialRef != "native:named") {
		return persistence.ErrProjectDenied
	}
	// All Projects is a collection. Check the actual connection owner in the active organization.
	if project == models.AllProjectsID {
		project = ""
	}
	if err := authorizeChannelOwner(ctx, q, c.OwnerKind, c.OwnerID, project); err != nil {
		return err
	}
	switch {
	case c.Provider == "github" && c.CredentialRef == "native:named":
		v, err := githubCredential(ctx, q, c.ID)
		if err != nil {
			return err
		}
		v.Secret, v.AppSlug = "", ""
		if v.OriginalPAT && v.OriginalRevision == 0 {
			// Legacy disconnect cleared the Enterprise endpoint. Only detach an
			// already empty credential, never overwrite a different server's token.
			var disconnected bool
			if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM organization_github_connections WHERE org_id=`+memberOrgSQL(ctx)+` AND user_id=? AND pat='' AND api_endpoint='')`, c.OwnerID).Scan(&disconnected); err != nil {
				return err
			}
			if !disconnected {
				return channel.ErrConflict
			}
		} else if err := syncOriginalGitHub(ctx, q, &v); err != nil {
			return err
		}
		if v.OriginalApp {
			// The installation and endpoint were checked under this write lock.
			// Preserve App mode so unpinned projects cannot silently switch to PATs.
			var inferred bool
			if err := q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM `+settingsSource(ctx)+` WHERE key='github_auth_mode' AND trim(value)<>'')`).Scan(&inferred); err != nil {
				return err
			}
			if inferred {
				if _, err := q.ExecContext(ctx, settingsUpsert(ctx), "github_auth_mode", "app"); err != nil {
					return err
				}
			}
			for _, key := range []string{"github_app_id", "github_app_installation_id", "github_app_account_login", "github_app_account_type", "github_app_connected_at"} {
				if _, err := q.ExecContext(ctx, settingsUpsert(ctx), key, ""); err != nil {
					return err
				}
			}
		}
		if _, err := q.ExecContext(ctx, `DELETE FROM github_channel_defaults WHERE connection_id=?`, c.ID); err != nil {
			return err
		}
		if err := channelChange(q.ExecContext(ctx, `DELETE FROM github_channel_credentials WHERE connection_id=?`, c.ID)); err != nil {
			return err
		}
	case c.Provider == "github" && (c.CredentialRef == "native:personal" || c.CredentialRef == "native:app"):
		// These assignments reference a separate, independently managed credential.
	case c.Provider == "email" && c.CredentialRef == "channel_mailboxes", channel.IsBot(c.Provider) && c.CredentialRef == "channel_bots":
		if _, err := q.ExecContext(ctx, `DELETE FROM channel_mailboxes WHERE connection_id=?`, c.ID); err != nil {
			return err
		}
	default:
		return channel.ErrUnavailable
	}
	if _, err := q.ExecContext(ctx, `UPDATE channel_runtime SET lease='',expires=0 WHERE connection_id=?`, c.ID); err != nil {
		return err
	}
	// Retain the inactive GitHub selection until replacement. Clearing it here
	// would make deletion indistinguishable from choosing None on a local checkout.
	keepSelection := c.Provider == "github" && c.CredentialRef == "native:named"
	if _, err := q.ExecContext(ctx, `UPDATE channel_assignments SET active=0,is_default=(is_default AND ?),revision=revision+1,grant_revision=revision+1 WHERE connection_id=? AND active`, keepSelection, c.ID); err != nil {
		return err
	}
	if channel.IsBot(c.Provider) {
		// Deleted bots no longer have a queue UI. Dismiss even permanent failures
		// across all assigned projects, retaining event IDs for deduplication.
		if _, err := q.ExecContext(ctx, `UPDATE channel_inbound_events
			SET status='dismissed',payload=NULL,retryable=0,claim='',lease='',updated=unixepoch(),version=version+1
			WHERE connection_id=? AND status IN ('pending','processing','failed')`, c.ID); err != nil {
			return err
		}
	}
	return channelChange(q.ExecContext(ctx, `UPDATE channel_connections SET enabled=0,revision=revision+1,credential_ref='native:deleted',config='{}',display_name='' WHERE id=? AND revision=?`, c.ID, c.Revision))
}
