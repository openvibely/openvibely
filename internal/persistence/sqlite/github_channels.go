package sqlite

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func (s *ChannelStore) GitHubCredential(ctx context.Context, id string) (persistence.GitHubCredential, error) {
	return githubCredential(ctx, s.db, id)
}

func githubCredential(ctx context.Context, q sqlExecutor, id string) (persistence.GitHubCredential, error) {
	var v persistence.GitHubCredential
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || p.UserID == "" {
		return v, persistence.ErrProjectDenied
	}
	c := &v.Connection
	err := q.QueryRowContext(ctx, `SELECT c.id,c.provider,c.owner_kind,c.owner_id,c.scope,c.account,c.config,c.display_name,c.revision,c.enabled,c.credential_ref,
 CASE WHEN k.original_pat THEN coalesce(g.pat,'') WHEN k.original_app THEN coalesce((SELECT value FROM `+settingsSource(ctx)+` WHERE key='github_app_private_key'
 AND (SELECT value FROM `+settingsSource(ctx)+` WHERE key='github_app_id')=json_extract(c.config,'$.AppID')
 AND (SELECT value FROM `+settingsSource(ctx)+` WHERE key='github_app_installation_id')=json_extract(c.config,'$.Installation')
 AND coalesce(nullif(rtrim((SELECT value FROM `+settingsSource(ctx)+` WHERE key='github_api_endpoint'),'/'),''),'https://api.github.com')=json_extract(c.config,'$.API')),'') ELSE k.secret END,
 CASE WHEN k.original_pat THEN coalesce(g.author_name,'') ELSE k.author_name END,
 CASE WHEN k.original_pat THEN coalesce(g.author_email,'') ELSE k.author_email END,
 k.app_slug,k.original_pat,k.original_app,coalesce(g.revision,0),EXISTS(SELECT 1 FROM github_channel_defaults d WHERE d.org_id=c.org_id AND d.user_id=? AND d.connection_id=c.id)
 FROM channel_connections c JOIN github_channel_credentials k ON k.connection_id=c.id
 LEFT JOIN organization_github_connections g ON g.org_id=c.org_id AND g.user_id=c.owner_id AND g.user_id=? AND coalesce(nullif(rtrim(g.api_endpoint,'/'),''),'https://api.github.com')=json_extract(c.config,'$.API')
 WHERE c.id=? AND c.provider='github' AND c.org_id=`+memberOrgSQL(ctx)+` AND (c.owner_kind='organization' OR c.owner_id=?)`, p.UserID, p.UserID, id, p.UserID).Scan(&c.ID, &c.Provider, &c.OwnerKind, &c.OwnerID, &c.Scope, &c.Account, &c.Config, &c.DisplayName, &c.Revision, &c.Enabled, &c.CredentialRef, &v.Secret, &v.AuthorName, &v.AuthorEmail, &v.AppSlug, &v.OriginalPAT, &v.OriginalApp, &v.OriginalRevision, &v.Default)
	return v, err
}

func (s *ChannelStore) SaveGitHubCredential(ctx context.Context, v persistence.GitHubCredential) error {
	c := v.Connection
	p, _ := models.PrincipalFromContext(ctx)
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if err := authorizeChannelOwner(ctx, q, c.OwnerKind, c.OwnerID, ""); err != nil {
			return err
		}
		if c.Revision == 0 {
			if err := channelChange(q.ExecContext(ctx, `INSERT INTO channel_connections(org_id,id,provider,owner_kind,owner_id,scope,account,config,display_name,enabled,credential_ref) VALUES(`+memberOrgSQL(ctx)+`,?,'github',?,?,?,?,?,?,?,'native:named')`, c.ID, c.OwnerKind, c.OwnerID, c.Scope, c.Account, c.Config, c.DisplayName, c.Enabled)); err != nil {
				return err
			}
		} else {
			if err := channelChange(q.ExecContext(ctx, `UPDATE channel_connections SET display_name=?,config=?,enabled=?,revision=revision+1 WHERE org_id=`+memberOrgSQL(ctx)+` AND id=? AND revision=? AND account=? AND scope=? AND owner_kind=? AND owner_id=? AND credential_ref='native:named'`, c.DisplayName, c.Config, c.Enabled, c.ID, c.Revision, c.Account, c.Scope, c.OwnerKind, c.OwnerID)); err != nil {
				return err
			}
		}
		if err := syncOriginalGitHub(ctx, q, &v); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO github_channel_credentials(connection_id,secret,author_name,author_email,app_slug) VALUES(?,?,?,?,?) ON CONFLICT(connection_id) DO UPDATE SET secret=excluded.secret,author_name=excluded.author_name,author_email=excluded.author_email,app_slug=excluded.app_slug`, c.ID, v.Secret, v.AuthorName, v.AuthorEmail, v.AppSlug); err != nil {
			return err
		}
		if !c.Enabled {
			if _, err := q.ExecContext(ctx, `DELETE FROM github_channel_defaults WHERE connection_id=?`, c.ID); err != nil {
				return err
			}
		} else if !v.KeepDefault && v.Default {
			if _, err := q.ExecContext(ctx, `INSERT INTO github_channel_defaults VALUES(`+memberOrgSQL(ctx)+`,?,?) ON CONFLICT(org_id,user_id) DO UPDATE SET connection_id=excluded.connection_id`, p.UserID, c.ID); err != nil {
				return err
			}
		} else if !v.KeepDefault {
			if _, err := q.ExecContext(ctx, `DELETE FROM github_channel_defaults WHERE user_id=? AND connection_id=?`, p.UserID, c.ID); err != nil {
				return err
			}
		}
		return projectAudit(ctx, q, "", p.UserID, "github.channel.updated", c.ID, `{}`)
	})
}

func syncOriginalGitHub(ctx context.Context, q sqlExecutor, v *persistence.GitHubCredential) error {
	c := v.Connection
	p, _ := models.PrincipalFromContext(ctx)
	if v.OriginalApp {
		var matches bool
		if err := q.QueryRowContext(ctx, `SELECT (SELECT value FROM `+settingsSource(ctx)+` WHERE key='github_app_id')=json_extract(?,'$.AppID') AND (SELECT value FROM `+settingsSource(ctx)+` WHERE key='github_app_installation_id')=json_extract(?,'$.Installation') AND coalesce(nullif(rtrim((SELECT value FROM `+settingsSource(ctx)+` WHERE key='github_api_endpoint'),'/'),''),'https://api.github.com')=json_extract(?,'$.API')`, c.Config, c.Config, c.Config).Scan(&matches); err != nil || !matches {
			return channel.ErrConflict
		}
		if _, err := q.ExecContext(ctx, settingsUpsert(ctx), "github_app_private_key", v.Secret); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, settingsUpsert(ctx), "github_app_slug", v.AppSlug); err != nil {
			return err
		}
		v.Secret = ""
	}
	if v.OriginalPAT {
		if err := channelChange(q.ExecContext(ctx, `UPDATE organization_github_connections SET pat=?,author_name=?,author_email=?,login=json_extract(?,'$.Login'),revision=revision+1 WHERE org_id=`+memberOrgSQL(ctx)+` AND user_id=? AND revision=?`, v.Secret, v.AuthorName, v.AuthorEmail, c.Config, p.UserID, v.OriginalRevision)); err != nil {
			return err
		}
		v.Secret = ""
	}
	return nil
}

func (s *ChannelStore) SelectedGitHub(ctx context.Context, project string) (string, error) {
	return s.selectedGitHub(ctx, project, true)
}

// GitHubSelectionForReplacement compares the edit form with the active selection.
// Inactive assignments still block implicit credentials during normal operations.
func (s *ChannelStore) GitHubSelectionForReplacement(ctx context.Context, project string) (string, error) {
	return s.selectedGitHub(ctx, project, false)
}

func (s *ChannelStore) selectedGitHub(ctx context.Context, project string, includeInactive bool) (string, error) {
	if project == "" {
		return "", nil
	}
	var id string
	var allowed bool
	// Find the pin even when the caller has lost membership. Hiding it would
	// accidentally re-enable the user's old singleton credential.
	err := s.db.QueryRowContext(ctx, `SELECT c.id,coalesce(c.org_id=`+memberOrgSQL(ctx)+`,0) AND a.active AND a.is_default AND `+accessibleProjectPredicate(ctx, "a.project_id", false)+`
 FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
 WHERE a.project_id=? AND c.provider='github' AND c.credential_ref IN ('native:named','native:deleted')
 AND (a.active OR (? AND (a.is_default OR EXISTS (SELECT 1 FROM projects p WHERE p.id=a.project_id AND p.repo_url<>''))))
 ORDER BY a.active DESC,a.is_default DESC LIMIT 1`, project, includeInactive).Scan(&id, &allowed)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err == nil && !allowed {
		return "", channel.ErrUnavailable
	}
	return id, err
}

// PrivateGitHubOwner returns the OV username for a hidden personal selection.
// A hidden organization App has no username and gets a generic label.
func (s *ChannelStore) PrivateGitHubOwner(ctx context.Context, project, id string) (string, error) {
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || requireProjectMutation(ctx, s.db, project, false) != nil {
		return "", persistence.ErrProjectDenied
	}
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT coalesce(u.username,'') FROM channel_assignments a
 JOIN channel_connections c ON c.id=a.connection_id
 JOIN org_memberships m ON m.org_id=c.org_id AND m.user_id=?
 LEFT JOIN users u ON c.owner_kind='user' AND u.id=c.owner_id
 WHERE a.project_id=? AND a.active AND a.is_default AND c.id=? AND c.org_id=`+memberOrgSQL(ctx)+`
 AND c.provider='github' AND c.credential_ref='native:named' AND (
   (c.owner_kind='user' AND c.owner_id<>m.user_id) OR
   (c.owner_kind='organization' AND m.role NOT IN ('admin','owner'))
 )`, p.UserID, project, id).Scan(&name)
	return name, err
}

func (s *ChannelStore) GitHubTaskProject(ctx context.Context, task string) (string, error) {
	var project string
	err := s.db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, task).Scan(&project)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return project, err
}

// Commit the project selection with the project row. Changing the new-project
// preference never touches these grants.
func saveProjectGitHub(ctx context.Context, q sqlExecutor, project string) error {
	choice := persistence.ProjectGitHubChoice(ctx)
	if choice.Project != "" {
		var current string
		err := q.QueryRowContext(ctx, `SELECT coalesce((SELECT a.connection_id FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id WHERE a.project_id=? AND a.active AND a.is_default AND c.credential_ref='native:named'),'')`, project).Scan(&current)
		if err != nil || choice.Project != project || current != choice.Previous {
			return channel.ErrConflict
		}
	}
	if choice.ID == "" {
		if choice.Previous == "" {
			return nil
		}
		// Retain the assignment history so old approvals cannot become valid again.
		return channelChange(q.ExecContext(ctx, `UPDATE channel_assignments SET active=0,is_default=0,revision=revision+1,grant_revision=revision+1
			WHERE project_id=? AND connection_id=? AND active AND is_default AND provider='github'
			AND EXISTS (SELECT 1 FROM projects WHERE id=? AND repo_url='')`, project, choice.Previous, project))
	}
	var kind, owner string
	if err := q.QueryRowContext(ctx, `SELECT owner_kind,owner_id FROM channel_connections WHERE org_id=`+memberOrgSQL(ctx)+` AND id=? AND revision=? AND enabled AND credential_ref='native:named'`, choice.ID, choice.Revision).Scan(&kind, &owner); err != nil {
		return channel.ErrConflict
	}
	if err := authorizeChannelOwner(ctx, q, kind, owner, project); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `UPDATE channel_assignments SET active=0,is_default=0,revision=revision+1,grant_revision=revision+1
		WHERE project_id=? AND provider='github' AND (active OR is_default) AND connection_id<>?
		AND connection_id IN (SELECT id FROM channel_connections WHERE credential_ref IN ('native:named','native:deleted'))`, project, choice.ID); err != nil {
		return err
	}
	var rev int64
	var active, def bool
	err := q.QueryRowContext(ctx, `SELECT revision,active,is_default FROM channel_assignments WHERE project_id=? AND connection_id=?`, project, choice.ID).Scan(&rev, &active, &def)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if active && def {
		return nil
	}
	return assignChannel(ctx, q, &staleFiles{}, project, choice.ID, true, true, rev)
}
