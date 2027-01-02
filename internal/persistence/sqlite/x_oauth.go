package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func xAdmin(ctx context.Context, q sqlExecutor, project, id string) (string, error) {
	org := activeOrg(ctx)
	if project == models.AllProjectsID {
		if err := authorizeChannelOwner(ctx, q, "organization", org, ""); err != nil {
			return "", err
		}
		if id != "" {
			var valid bool
			if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_connections WHERE id=? AND provider='x' AND owner_kind='organization' AND owner_id=? AND org_id=? AND credential_ref='x_grants' AND NOT legacy)`, id, org, org).Scan(&valid); err != nil || !valid {
				return "", channel.ErrUnavailable
			}
		}
		return org, nil
	}
	if project == "" || authorizeChannelOwner(ctx, q, "organization", org, project) != nil {
		return "", persistence.ErrProjectDenied
	}
	if id != "" {
		var valid bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id WHERE a.project_id=? AND a.active AND c.id=? AND c.provider='x' AND c.owner_kind='organization' AND c.owner_id=? AND NOT c.legacy)`, project, id, org).Scan(&valid); err != nil || !valid {
			return "", channel.ErrUnavailable
		}
	}
	return org, nil
}
func (s *ChannelStore) XAdmin(ctx context.Context, project, id string) (string, error) {
	return xAdmin(ctx, s.db, project, id)
}

// XKeyProbe includes disabled and disconnected accounts. App credentials
// survive disconnect even after the user token has been removed.
func (s *ChannelStore) XKeyProbe(ctx context.Context) (*persistence.XGrant, error) {
	var g persistence.XGrant
	err := s.db.QueryRowContext(ctx, `SELECT a.owner,a.client,a.sealed,coalesce(g.connection,''),coalesce(c.account,''),g.sealed
 FROM x_apps a LEFT JOIN x_grants g ON g.client=a.client LEFT JOIN channel_connections c ON c.id=g.connection
 ORDER BY length(g.sealed)>0 DESC LIMIT 1`).Scan(&g.C.OwnerID, &g.C.Scope, &g.App, &g.C.ID, &g.C.Account, &g.Token)
	if err == sql.ErrNoRows {
		// Fail closed even if a partially restored database lost its app rows.
		var orphan bool
		if err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM x_grants UNION ALL SELECT 1 FROM x_mention_inbox)`).Scan(&orphan); err != nil {
			return nil, err
		}
		if orphan {
			return nil, channel.ErrUnavailable
		}
		return nil, nil
	}
	return &g, err
}

func (s *ChannelStore) XApp(ctx context.Context, org, id string) ([]byte, int64, error) {
	var b []byte
	var cap int64
	err := s.db.QueryRowContext(ctx, `SELECT sealed,cap FROM x_apps WHERE owner=? AND client=?`, org, id).Scan(&b, &cap)
	if err == sql.ErrNoRows {
		return nil, 0, nil
	}
	return b, cap, err
}

// Update only the shared cap. Existing reservations still count in the rolling window.
func (s *ChannelStore) XSetAppCap(ctx context.Context, project string, g persistence.XGrant, cap int64) error {
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		c := g.C
		org, err := xAdmin(ctx, q, project, c.ID)
		if err != nil {
			return err
		}
		return setXAppCap(ctx, q, org, g, cap)
	})
}

func setXAppCap(ctx context.Context, q sqlExecutor, org string, g persistence.XGrant, cap int64) error {
	c := g.C
	if cap < 1 || cap > 1e12 {
		return channel.ErrInvalidPolicy
	}
	return channelChange(q.ExecContext(ctx, `UPDATE x_apps SET cap=? WHERE client=? AND owner=? AND sealed=? AND cap=?
 AND EXISTS(SELECT 1 FROM channel_connections c JOIN x_grants g ON g.connection=c.id
 WHERE c.id=? AND c.revision=? AND g.client=x_apps.client AND length(g.sealed)>0)
 AND NOT EXISTS(SELECT 1 FROM x_grants g WHERE g.client=x_apps.client AND length(g.sealed)>0 AND g.estimate>?)`, cap, c.Scope, org, g.App, g.AppCap, c.ID, c.Revision, cap))
}

// Compare the shared ciphertext as well as the selected connection revision.
// Another admin may have rotated this app through a different account.
func (s *ChannelStore) XRotateApp(ctx context.Context, project string, g persistence.XGrant, sealed []byte) error {
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		c := g.C
		org, err := xAdmin(ctx, q, project, c.ID)
		if err != nil {
			return err
		}
		if org != c.OwnerID || len(sealed) == 0 {
			return channel.ErrUnavailable
		}
		if err := channelChange(q.ExecContext(ctx, `UPDATE x_apps SET sealed=? WHERE client=? AND owner=? AND sealed=? AND cap=?
 AND EXISTS(SELECT 1 FROM channel_connections c JOIN x_grants g ON g.connection=c.id
 WHERE c.id=? AND c.revision=? AND c.scope=x_apps.client AND g.client=x_apps.client)`, sealed, c.Scope, org, g.App, g.AppCap, c.ID, c.Revision)); err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, `UPDATE x_grants SET problem='' WHERE client=? AND problem=?`, c.Scope, persistence.XCleanupRejected)
		return err
	})
}

// XProjectStatus loads the grant fields needed for connection health without
// retrieving app credentials or tokens. Management still requires XAdmin.
func (s *ChannelStore) XProjectStatus(ctx context.Context, project string) ([]persistence.XGrant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT c.id,c.scope,c.account,c.display_name,c.enabled,c.revision,c.config,
 g.problem,a.cap,g.cap,g.estimate,
 coalesce((SELECT sum(amount) FROM x_cost WHERE connection=c.id AND at>unixepoch()-86400),0),
 coalesce((SELECT sum(amount) FROM x_cost WHERE client=a.client AND at>unixepoch()-86400),0)
 FROM channel_assignments p JOIN channel_connections c ON c.id=p.connection_id
 JOIN project_organizations o ON o.project_id=p.project_id AND o.org_id=c.org_id
 JOIN x_grants g ON g.connection=c.id AND g.client=c.scope
 JOIN x_apps a ON a.client=g.client AND a.owner=c.owner_id
 WHERE `+analyticsProjectPredicate(ctx, "p.project_id", project)+` AND p.active=1
 AND c.provider='x' AND c.legacy=0 AND c.credential_ref='x_grants' AND c.owner_kind='organization'
 AND c.owner_id=o.org_id AND length(g.sealed)>0 AND g.problem<>'disconnected' ORDER BY c.id`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var grants []persistence.XGrant
	for rows.Next() {
		var g persistence.XGrant
		c := &g.C
		if err := rows.Scan(&c.ID, &c.Scope, &c.Account, &c.DisplayName, &c.Enabled, &c.Revision, &c.Config, &g.Problem, &g.AppCap, &g.Cap, &g.Estimate, &g.Used, &g.AppUsed); err != nil {
			return nil, err
		}
		grants = append(grants, g)
	}
	return grants, rows.Err()
}

func (s *ChannelStore) XLoad(ctx context.Context, id string) (g persistence.XGrant, err error) {
	c := &g.C
	c.ID = id
	c.Provider = "x"
	c.OwnerKind = "organization"
	err = s.db.QueryRowContext(ctx, `SELECT c.owner_id,c.scope,c.account,c.display_name,c.config,c.enabled,c.revision,a.sealed,g.sealed,g.version,a.cap,g.cap,g.estimate,g.problem,g.subscription,g.last_gap,
 coalesce((SELECT sum(amount) FROM x_cost WHERE connection=c.id AND at>unixepoch()-86400),0) AS account_usage,coalesce((SELECT sum(amount) FROM x_cost WHERE client=a.client AND at>unixepoch()-86400),0) AS app_usage
 FROM channel_connections c JOIN x_grants g ON g.connection=c.id JOIN x_apps a ON a.client=g.client AND a.owner=c.owner_id WHERE c.id=? AND c.provider='x' AND a.client=c.scope`, id).Scan(&c.OwnerID, &c.Scope, &c.Account, &c.DisplayName, &c.Config, &c.Enabled, &c.Revision, &g.App, &g.Token, &g.Version, &g.AppCap, &g.Cap, &g.Estimate, &g.Problem, &g.Subscription, &g.LastGap, &g.Used, &g.AppUsed)
	return
}
func applyXProjectSettings(ctx context.Context, q sqlExecutor, files *staleFiles, project, id string, settings *persistence.XSettings) error {
	if project == models.AllProjectsID && (len(settings.Assignments) > 0 || len(settings.AddAuthors) > 0 || len(settings.RemoveAuthors) > 0) {
		return channel.ErrInvalidPolicy
	}
	seen := map[string]bool{}
	for _, a := range settings.Assignments {
		if seen[a.Project] || a.Project == "" || (!a.Active && (a.Project == project || a.Default || a.Revision == 0)) || (a.Project != project && a.Default) {
			return channel.ErrInvalidPolicy
		}
		seen[a.Project] = true
		if err := assignChannel(ctx, q, files, a.Project, id, a.Active, a.Default, a.Revision); err != nil {
			return err
		}
	}
	// Remove first so a sender can be rebound without carrying over verification.
	for _, rowID := range settings.RemoveAuthors {
		if err := deleteXAuthor(ctx, q, files, project, rowID); err != nil {
			if err == persistence.ErrNotFound {
				return channel.ErrConflict
			}
			return err
		}
	}
	for _, a := range settings.AddAuthors {
		if _, err := strconv.ParseUint(a.XUserID, 10, 64); err != nil || a.ApplicationUserID == "" {
			return channel.ErrInvalidPolicy
		}
		u := &models.XAuthorizedUser{ProjectID: project, XUserID: a.XUserID, Username: a.Username, ApplicationUserID: a.ApplicationUserID}
		if err := createXAuthor(ctx, q, u); err != nil {
			return err
		}
	}
	return nil
}

// Management-only saves must not rotate credentials or restart an unchanged grant.
func (s *ChannelStore) XSaveSettings(ctx context.Context, project string, g persistence.XGrant) error {
	return s.withReviewTx(ctx, func(q sqlExecutor, files *staleFiles) error {
		c := g.C
		org, err := xAdmin(ctx, q, project, c.ID)
		if err != nil {
			return err
		}
		var rev int64
		if err := q.QueryRowContext(ctx, `SELECT c.revision FROM channel_connections c JOIN x_grants g ON g.connection=c.id WHERE c.id=? AND length(g.sealed)>0`, c.ID).Scan(&rev); err != nil || rev != c.Revision || g.Settings == nil {
			return channel.ErrConflict
		}
		if g.PendingAppCap != 0 {
			if err := setXAppCap(ctx, q, org, g, g.PendingAppCap); err != nil {
				return err
			}
		}
		if err := applyXProjectSettings(ctx, q, files, project, c.ID, g.Settings); err != nil {
			return err
		}
		if enabled := g.Settings.Enabled; enabled != nil && *enabled != c.Enabled {
			op := "disable"
			if *enabled {
				op = "enable"
			}
			return switchX(ctx, q, files, c.ID, c.Revision, op)
		}
		return nil
	})
}

func (s *ChannelStore) XCommit(ctx context.Context, project string, g persistence.XGrant, def, migrate bool) error {
	return s.withReviewTx(ctx, func(q sqlExecutor, files *staleFiles) error {
		c := g.C
		id := ""
		if c.Revision != 0 {
			id = c.ID
		}
		org, err := xAdmin(ctx, q, project, id)
		if err != nil || org != c.OwnerID {
			return channel.ErrUnavailable
		}
		if _, err = q.ExecContext(ctx, `INSERT INTO x_apps(client,owner,sealed,cap) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, c.Scope, org, g.App, g.AppCap); err != nil {
			return err
		}
		var valid bool
		if err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM x_apps WHERE client=? AND owner=? AND sealed=? AND cap=?)`, c.Scope, org, g.App, g.AppCap).Scan(&valid); err != nil || !valid {
			return channel.ErrConflict
		}
		if id == "" {
			if err = channelChange(q.ExecContext(ctx, `INSERT INTO channel_connections(org_id,id,provider,scope,account,owner_kind,owner_id,credential_ref,config,display_name,enabled) VALUES(?,?,'x',?,?,'organization',?,'x_grants',?,?,1)`, org, c.ID, c.Scope, c.Account, org, c.Config, c.DisplayName)); err != nil {
				return err
			}
			if project != models.AllProjectsID {
				if err = assignChannel(ctx, q, files, project, c.ID, true, def, 0); err != nil {
					return err
				}
			} else if def || migrate {
				return channel.ErrInvalidPolicy
			}
			if migrate {
				// Never retire a shared legacy listener from one project.
				var shared bool
				if err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM x_authorized_users WHERE project_id<>?1)`, project).Scan(&shared); err != nil || shared {
					return channel.ErrConflict
				}
				if org != "default" {
					return channel.ErrUnavailable
				}
				if err = channelChange(q.ExecContext(ctx, `INSERT INTO channel_runtime(connection_id,checkpoint) SELECT ?,coalesce((SELECT value FROM app_settings WHERE key='x_mentions_since_id'),'') FROM app_settings WHERE key='x_account_id' AND value=?`, c.ID, c.Account)); err != nil {
					return err
				}
				if _, err = q.ExecContext(ctx, `INSERT OR IGNORE INTO channel_receipts SELECT ?1,'mention',r.tweet_id,r.project_id,r.task_id FROM x_inbound_receipts r JOIN x_task_context t ON t.task_id=r.task_id WHERE t.account_id=?2 AND r.project_id=?3 AND r.status='completed' AND r.tweet_id=t.reply_to_tweet_id`, c.ID, c.Account, project); err != nil {
					return err
				}
			}
		} else {
			var enabled *bool
			if g.Settings != nil {
				if err := applyXProjectSettings(ctx, q, files, project, id, g.Settings); err != nil {
					return err
				}
				enabled = g.Settings.Enabled
			}
			// Reconnect a cleared grant, but preserve an explicit pause on a saved account.
			if err = channelChange(q.ExecContext(ctx, `UPDATE channel_connections SET revision=revision+1,
 enabled=COALESCE(?,enabled OR EXISTS(SELECT 1 FROM x_grants WHERE connection=channel_connections.id AND length(sealed)=0)),
 display_name=?,config=? WHERE id=? AND revision=? AND scope=? AND account=?`, enabled, c.DisplayName, c.Config, id, c.Revision, c.Scope, c.Account)); err != nil {
				return err
			}
			if _, err = q.ExecContext(ctx, `UPDATE channel_runtime SET lease='',expires=0 WHERE connection_id=?`, id); err != nil {
				return err
			}
			if err = preserveXVerification(ctx, q, id, c.Revision); err != nil {
				return err
			}
			if err = files.recheckX(ctx, q, "", id, c.Revision, 0); err != nil {
				return err
			}
		}
		if err := channelChange(q.ExecContext(ctx, `INSERT INTO x_grants(connection,client,sealed,cap,estimate) VALUES(?,?,?,?,?) ON CONFLICT(connection) DO UPDATE SET sealed=excluded.sealed,version=version+1,cap=excluded.cap,estimate=excluded.estimate,problem=''`, c.ID, c.Scope, g.Token, g.Cap, g.Estimate)); err != nil {
			return err
		}
		if g.PendingAppCap != 0 {
			// Validate all estimates against the updated grant in this transaction.
			g.C.Revision++
			return setXAppCap(ctx, q, org, g, g.PendingAppCap)
		}
		return nil
	})
}

// Pausing or reauthorizing the same app and account preserves verified identities.
// Dispatch still checks the current allowlist, consent and approval.
func preserveXVerification(ctx context.Context, q sqlExecutor, id string, rev int64) error {
	_, err := q.ExecContext(ctx, `UPDATE channel_verified_members AS v SET revision=revision+1
 WHERE connection_id=? AND revision=?
 AND EXISTS (SELECT 1 FROM channel_assignments a WHERE a.project_id=v.project_id
   AND a.connection_id=v.connection_id AND a.active AND a.grant_revision=v.grant_revision)
 AND (field IN ('outbound.account','outbound.user','outbound.public')
   OR (field='inbound.account' AND native_id=(SELECT account FROM channel_connections WHERE id=v.connection_id))
   OR (field='inbound.sender' AND EXISTS (SELECT 1 FROM x_authorized_users u
     WHERE u.project_id=v.project_id AND u.x_user_id=v.native_id AND u.application_user_id=v.run_as AND u.verified_by<>'')))`, id, rev)
	return err
}

// A disconnect affects every assigned project. Track the assignment set separately
// from the runtime revision so project edits don't restart the listener.
func xAssignmentSetRevision(ctx context.Context, q sqlExecutor, id string) (string, error) {
	var assignments string
	if err := q.QueryRowContext(ctx, `SELECT json_group_array(json_array(project_id,active,revision) ORDER BY project_id)
 FROM channel_assignments WHERE connection_id=?`, id).Scan(&assignments); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(assignments))), nil
}

func (s *ChannelStore) XAssignmentSetRevision(ctx context.Context, id string) (string, error) {
	return xAssignmentSetRevision(ctx, s.db, id)
}

func (s *ChannelStore) XDisconnect(ctx context.Context, d persistence.XDisconnect) error {
	return s.withReviewTx(ctx, func(q sqlExecutor, files *staleFiles) error {
		return disconnectX(ctx, q, files, d)
	})
}

func disconnectX(ctx context.Context, q sqlExecutor, files *staleFiles, d persistence.XDisconnect) error {
	if _, err := xAdmin(ctx, q, d.Project, d.Connection); err != nil {
		return err
	}
	assignments, err := xAssignmentSetRevision(ctx, q, d.Connection)
	if err != nil {
		return err
	}
	if assignments != d.AssignmentSetRevision {
		return channel.ErrConflict
	}
	var version int64
	if err := q.QueryRowContext(ctx, `SELECT version FROM x_grants WHERE connection=?`, d.Connection).Scan(&version); err != nil || version != d.Version {
		return channel.ErrConflict
	}
	return switchX(ctx, q, files, d.Connection, d.Revision, "disconnect")
}

func (s *ChannelStore) XSwitch(ctx context.Context, project, id string, rev int64, op string) error {
	return s.withReviewTx(ctx, func(q sqlExecutor, files *staleFiles) error {
		if _, err := xAdmin(ctx, q, project, id); err != nil {
			return err
		}
		return switchX(ctx, q, files, id, rev, op)
	})
}

func switchX(ctx context.Context, q sqlExecutor, files *staleFiles, id string, rev int64, op string) error {
	// Repeating enable must not invalidate pending reviews or the listener lease.
	if op == "enable" {
		var active bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_connections c
				JOIN x_grants g ON g.connection=c.id WHERE c.id=? AND c.revision=? AND c.enabled AND length(g.sealed)>0)`, id, rev).Scan(&active); err != nil {
			return err
		}
		if active {
			return nil
		}
	}
	if err := channelChange(q.ExecContext(ctx, `UPDATE channel_connections SET enabled=?,revision=revision+1 WHERE id=? AND revision=? AND EXISTS(SELECT 1 FROM x_grants WHERE connection=? AND length(sealed)>0)`, op == "enable", id, rev, id)); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `UPDATE channel_runtime SET lease='',expires=0 WHERE connection_id=?`, id); err != nil {
		return err
	}
	if op == "disable" || op == "disconnect" {
		if err := files.recheckX(ctx, q, "", id, 0, 0); err != nil {
			return err
		}
	}
	if op == "enable" || op == "disable" {
		if _, err := q.ExecContext(ctx, `UPDATE x_grants SET problem='' WHERE connection=? AND problem=?`, id, persistence.XCleanupRejected); err != nil {
			return err
		}
		return preserveXVerification(ctx, q, id, rev)
	}
	if op == "disconnect" {
		if _, err := q.ExecContext(ctx, `UPDATE channel_assignments SET is_default=0,grant_revision=revision+1,revision=revision+1 WHERE connection_id=?`, id); err != nil {
			return err
		}
		return channelChange(q.ExecContext(ctx, `UPDATE x_grants SET sealed=x'',version=version+1,problem='disconnected' WHERE connection=?`, id))
	}
	return nil
}
func (s *ChannelStore) XRotate(ctx context.Context, g persistence.XGrant, b []byte) error {
	return channelChange(execBoundSQLite(ctx, s.db, `UPDATE x_grants SET sealed=?,version=version+1 WHERE connection=? AND version=? AND EXISTS(SELECT 1 FROM channel_connections WHERE id=? AND enabled=? AND revision=? AND (enabled OR (x_grants.subscription<>'' AND length(x_grants.sealed)>0)))`, b, g.C.ID, g.Version, g.C.ID, g.C.Enabled, g.C.Revision))
}
func (s *ChannelStore) XReserve(ctx context.Context, g persistence.XGrant, cost int64) error {
	if cost <= 0 || cost > g.Cap || cost > g.AppCap {
		return channel.ErrUnavailable
	}
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if _, err := q.ExecContext(ctx, `DELETE FROM x_cost WHERE at<=unixepoch()-86400`); err != nil {
			return err
		}
		return channelChange(q.ExecContext(ctx, `INSERT INTO x_cost(client,connection,amount) SELECT ?1,?2,?3 WHERE
 coalesce((SELECT sum(amount) FROM x_cost WHERE client=?1),0)<=?4-?3 AND coalesce((SELECT sum(amount) FROM x_cost WHERE connection=?2),0)<=?5-?3 AND NOT EXISTS(SELECT 1 FROM x_apps WHERE client=?1 AND (owner<>?6 OR cap<>?4)) AND (?7=0 OR EXISTS(SELECT 1 FROM channel_connections WHERE id=?2 AND enabled AND revision=?7))`, g.C.Scope, g.C.ID, cost, g.AppCap, g.Cap, g.C.OwnerID, g.C.Revision))
	})
}
func (s *ChannelStore) XLimit(ctx context.Context, client, account, endpoint string, until int64) error {
	return channelChange(execBoundSQLite(ctx, s.db, `INSERT INTO x_rate_limits(client,account,endpoint,until) VALUES(?,?,?,?)
 ON CONFLICT(client,account,endpoint) DO UPDATE SET until=max(until,excluded.until)`, client, account, endpoint, until))
}

// XHealth reads only the requested connections, without loading token material.
func (s *ChannelStore) XHealth(ctx context.Context, ids []string) (map[string]persistence.XConnectionHealth, error) {
	data, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT c.id, g.problem='reauthorize', coalesce(l.endpoint,'')
 FROM channel_connections c JOIN x_grants g ON g.connection=c.id
 LEFT JOIN x_rate_limits l ON l.client=g.client AND l.account IN ('',c.account) AND l.until>unixepoch()
 WHERE c.id IN (SELECT value FROM json_each(?)) AND c.enabled AND c.provider='x' AND length(g.sealed)>0
 AND c.org_id=`+readOrgSQL(ctx), string(data))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]persistence.XConnectionHealth)
	for rows.Next() {
		var id, endpoint string
		var reconnect bool
		if err := rows.Scan(&id, &reconnect, &endpoint); err != nil {
			return nil, err
		}
		h := out[id]
		h.Reconnect = reconnect
		if endpoint != "" {
			if h.Limited == nil {
				h.Limited = make(map[string]bool)
			}
			h.Limited[endpoint] = true
		}
		out[id] = h
	}
	return out, rows.Err()
}

// Return the later reset when both the user and app have exhausted a bucket.
func (s *ChannelStore) XLimits(ctx context.Context, client, account string) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT endpoint,max(until) FROM x_rate_limits WHERE client=? AND account IN ('',?) AND until>unixepoch() GROUP BY endpoint`, client, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	limits := make(map[string]int64)
	for rows.Next() {
		var endpoint string
		var until int64
		if err := rows.Scan(&endpoint, &until); err != nil {
			return nil, err
		}
		limits[endpoint] = until
	}
	return limits, rows.Err()
}

func (s *ChannelStore) XProblem(ctx context.Context, g persistence.XGrant, msg string) error {
	return channelChange(execBoundSQLite(ctx, s.db, `UPDATE x_grants SET problem=? WHERE connection=? AND version=? AND problem<>'reauthorize'
 AND EXISTS(SELECT 1 FROM channel_connections WHERE id=? AND enabled=? AND revision=? AND (enabled OR (x_grants.subscription<>'' AND length(x_grants.sealed)>0)))
 AND EXISTS(SELECT 1 FROM x_apps WHERE client=x_grants.client AND sealed=?)`, msg, g.C.ID, g.Version, g.C.ID, g.C.Enabled, g.C.Revision, g.App))
}

// Public post fingerprints are for diagnostics only. A new post has its own attempt ID.
func (s *ChannelStore) XReserveWrite(ctx context.Context, c channel.Connection, w persistence.XWrite) error {
	if w.ID == "" || w.Fingerprint == "" {
		return channel.ErrUnavailable
	}
	return s.execXWrite(ctx, w, `INSERT INTO x_effects(key,connection,fingerprint,project_id,operation,attempt)
 SELECT ?1,?2,?3,?4,?5,lower(hex(randomblob(16))) WHERE ?7 OR NOT EXISTS (
 SELECT 1 FROM x_effects e JOIN channel_connections c ON c.id=e.connection
 WHERE e.fingerprint=?3 AND c.account=?6 AND e.outcome='unknown'
 ) ON CONFLICT DO NOTHING`, w.ID, c.ID, w.Fingerprint, w.Project, w.Operation, c.Account, w.PublicPost)
}

// An empty outcome releases only a confirmed unsent attempt. Ambiguous
// responses must leave the reservation untouched.
func (s *ChannelStore) XFinishWrite(ctx context.Context, id string, w persistence.XWrite, outcome string) error {
	if outcome == "" {
		return s.execXWrite(ctx, w, `DELETE FROM x_effects WHERE key=? AND connection=? AND outcome='unknown'`, w.ID, id)
	}
	return s.execXWrite(ctx, w, `UPDATE x_effects SET outcome=? WHERE key=? AND connection=? AND outcome='unknown'`, outcome, w.ID, id)
}

// Commit the Alert and the write together. Keep the consumed review in its
// non-replayable 'unknown' state until FinishReview closes the whole thread.
func (s *ChannelStore) execXWrite(ctx context.Context, w persistence.XWrite, query string, args ...any) error {
	review := persistence.ChannelReview(ctx)
	if review == "" || len(w.Thread) == 0 {
		return channelChange(execBoundSQLite(ctx, s.db, query, args...))
	}
	_, message := (channel.Result{Thread: w.Thread}).ThreadReport()
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if err := channelChange(q.ExecContext(ctx, query, args...)); err != nil {
			return err
		}
		// An Alert removed during the request must not erase a confirmed receipt.
		_, err := q.ExecContext(ctx, `UPDATE alerts SET message=?,updated_at=CURRENT_TIMESTAMP
 WHERE id=? AND project_id=? AND decision_state='approved'
 AND EXISTS(SELECT 1 FROM channel_reviews WHERE alert_id=alerts.id AND outcome='unknown')`, message, review, w.Project)
		return err
	})
}

// Allow time for in-flight requests to finish. Each reservation gets a fresh
// attempt token so an old reconciliation cannot release a later retry.
const xUnconfirmedWhere = ` WHERE project_id=? AND connection=? AND outcome='unknown' AND at<=unixepoch()-900
 AND EXISTS(SELECT 1 FROM channel_connections c WHERE c.id=x_effects.connection AND c.revision=?)`

func (s *ChannelStore) XUnconfirmedWrites(ctx context.Context, project string, c channel.Connection) ([]persistence.XUnconfirmed, error) {
	if _, err := s.XAdmin(ctx, project, c.ID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT attempt,operation,fingerprint,at FROM x_effects`+xUnconfirmedWhere+` ORDER BY at LIMIT 100`, project, c.ID, c.Revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []persistence.XUnconfirmed{}
	for rows.Next() {
		var v persistence.XUnconfirmed
		if err := rows.Scan(&v.Attempt, &v.Operation, &v.Fingerprint, &v.At); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *ChannelStore) XReconcile(ctx context.Context, project string, c channel.Connection, attempt, outcome string) error {
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if _, err := xAdmin(ctx, q, project, c.ID); err != nil {
			return err
		}
		const where = xUnconfirmedWhere + ` AND attempt=?`
		if outcome == "not_sent" {
			return channelChange(q.ExecContext(ctx, `DELETE FROM x_effects`+where, project, c.ID, c.Revision, attempt))
		}
		return channelChange(q.ExecContext(ctx, `UPDATE x_effects SET outcome=?`+where, outcome, project, c.ID, c.Revision, attempt))
	})
}

func (s *ChannelStore) XCheck(ctx context.Context, a channel.Action) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rev, err := checkChannelAction(ctx, tx, a)
	if claim := persistence.ChannelPublication(ctx); claim != nil {
		if (err == nil || err == channel.ErrReview) && currentPublication(ctx, tx, a, claim) {
			return nil
		}
		return channel.ErrUnavailable
	}
	if id := persistence.ChannelReview(ctx); id != "" {
		if err != channel.ErrReview || !matchesChannelReview(ctx, tx, id, "unknown", persistence.ReviewedAction{Action: a}, rev) {
			return channel.ErrUnavailable
		}
		return nil
	}
	return err
}
func (s *ChannelStore) XListening(ctx context.Context, id string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	projects, err := tx.QueryContext(ctx, `SELECT a.project_id,c.account,c.owner_id FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id WHERE c.id=? AND c.provider='x' AND a.active`, id)
	if err != nil {
		return false, err
	}
	defer projects.Close()
	for projects.Next() {
		var project, account, org string
		if err := projects.Scan(&project, &account, &org); err != nil {
			return false, err
		}
		if on, err := xProjectListening(ctx, tx, id, project, account, org); err != nil || on {
			return on, err
		}
	}
	return false, projects.Err()
}
func xProjectListening(ctx context.Context, tx *sql.Tx, id, project, account, org string) (bool, error) {
	d, _, err := readRules(ctx, tx, project, "x")
	if err != nil {
		return false, err
	}
	fields := channel.Fields("x")
	receiver := d.Resolve(id, "inbound.account", fields["inbound.account"])
	switch receiver.Mode {
	case "all":
	case "list":
		member := channel.Member{ID: account}
		if !slices.Contains(receiver.Members, member) {
			return false, nil
		}
		if _, err := verifiedMember(ctx, tx, project, id, "inbound.account", member); err != nil {
			return false, nil
		}
	default:
		return false, nil
	}
	sender := d.Resolve(id, "inbound.sender", fields["inbound.sender"])
	if sender.Mode != "all" && (sender.Mode != "list" || sender.Count == 0) {
		return false, nil
	}
	// Even an unrestricted list requires a verified sender who can act on this
	// project. Removing an authorization leaves the configured list intact.
	rows, err := tx.QueryContext(ctx, `SELECT v.native_id,v.run_as FROM channel_verified_members v
 JOIN channel_connections c ON c.id=v.connection_id AND c.revision=v.revision
 JOIN channel_assignments a USING(project_id,connection_id,grant_revision)
 JOIN x_authorized_users u ON u.project_id=v.project_id AND u.x_user_id=v.native_id AND u.application_user_id=v.run_as
 WHERE v.project_id=? AND v.connection_id=? AND v.field='inbound.sender' AND a.active AND u.verified_by<>'' AND v.native_id<>c.account`, project, id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	ctx = models.WithPrincipal(ctx, models.Principal{OrgID: org})
	for rows.Next() {
		var m channel.Member
		if err := rows.Scan(&m.ID, &m.RunAs); err != nil {
			return false, err
		}
		if (sender.Mode == "all" || slices.Contains(sender.Members, m)) && canChannelAct(ctx, tx, project, m.RunAs, false) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *ChannelStore) XGap(ctx context.Context, c channel.Connection) error {
	return channelChange(execBoundSQLite(ctx, s.db, `UPDATE x_grants SET last_gap=unixepoch() WHERE connection=? AND EXISTS(SELECT 1 FROM channel_connections WHERE id=? AND revision=?)`, c.ID, c.ID, c.Revision))
}

// Earliest window change that might free room for another reservation.
func (s *ChannelStore) XResumeAt(ctx context.Context, g persistence.XGrant) (int64, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `WITH usage AS (
 SELECT sum(amount) AS app_used, min(at) AS app_first,
        sum(amount) FILTER (WHERE connection=?2) AS used,
        min(at) FILTER (WHERE connection=?2) AS first
 FROM x_cost WHERE client=?1 AND at>unixepoch()-86400
 ) SELECT max(CASE WHEN app_used>?3-?4 THEN app_first+86400 ELSE 0 END,
 CASE WHEN used>?5-?4 THEN first+86400 ELSE 0 END)
 FROM usage`, g.C.Scope, g.C.ID, g.AppCap, g.Estimate, g.Cap).Scan(&at)
	return at, err
}

func (s *ChannelStore) XSubscription(ctx context.Context, c channel.Connection, id string) error {
	return channelChange(execBoundSQLite(ctx, s.db, `UPDATE x_grants SET subscription=? WHERE connection=? AND EXISTS(SELECT 1 FROM channel_connections WHERE id=? AND revision=?)`, id, c.ID, c.ID, c.Revision))
}

func (s *ChannelStore) TryAcquireOAuthRefreshLease(ctx context.Context, id, owner string, now time.Time, duration time.Duration) (bool, error) {
	result, err := execBoundSQLite(ctx, s.db, `INSERT INTO channel_refresh_leases(connection,owner,expires) VALUES(?,?,?)
 ON CONFLICT(connection) DO UPDATE SET owner=excluded.owner,expires=excluded.expires WHERE expires<=?`, id, owner, now.Add(duration).UnixMilli(), now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
func (s *ChannelStore) ReleaseOAuthRefreshLease(ctx context.Context, id, owner string) error {
	_, err := execBoundSQLite(ctx, s.db, `DELETE FROM channel_refresh_leases WHERE connection=? AND owner=?`, id, owner)
	return err
}

// The subscription itself is the durable cleanup marker. Disconnect clears the
// grant, while re-enabling assigns responsibility back to the live runtime.
func (s *ChannelStore) XPendingRemovals(ctx context.Context) ([]channel.Origin, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.id,c.revision,coalesce((SELECT min(project_id) FROM channel_assignments WHERE connection_id=c.id AND active),'')
 FROM x_grants g JOIN channel_connections c ON c.id=g.connection
 WHERE NOT c.enabled AND g.subscription<>'' AND length(g.sealed)>0 AND g.problem NOT IN ('reauthorize',?)`, persistence.XCleanupRejected)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []channel.Origin
	for rows.Next() {
		var o channel.Origin
		if err := rows.Scan(&o.ConnectionID, &o.Revision, &o.Project); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}
