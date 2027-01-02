package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type ChannelStore struct {
	emailAuthOff bool
	uploads      string
	db           *sql.DB
	broadcaster  *events.Broadcaster
}

func NewChannelStore(db *sql.DB) *ChannelStore { return &ChannelStore{db: db} }
func channelChange(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return channel.ErrConflict
	}
	return nil
}
func (s *ChannelStore) Save(ctx context.Context, c channel.Connection, expected int64) error {
	if len(channel.Capabilities(c.Provider)) == 0 || c.Legacy || strings.HasPrefix(c.ID, "legacy:") || c.Enabled && c.CredentialRef == "" {
		return channel.ErrUnavailable
	}
	if c.Config == "" {
		c.Config = "{}"
	}
	if !json.Valid([]byte(c.Config)) {
		return channel.ErrUnavailable
	}
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if err := authorizeChannelOwner(ctx, q, c.OwnerKind, c.OwnerID, ""); err != nil {
			return err
		}
		if expected == 0 {
			return channelChange(q.ExecContext(ctx, `INSERT INTO channel_connections(org_id,id,provider,scope,account,owner_kind,owner_id,credential_ref,config,display_name,enabled) VALUES(`+memberOrgSQL(ctx)+`,?,?,?,?,?,?,?,?,?,?)`, c.ID, c.Provider, c.Scope, c.Account, c.OwnerKind, c.OwnerID, c.CredentialRef, c.Config, c.DisplayName, c.Enabled))
		}
		if err := channelChange(q.ExecContext(ctx, `UPDATE channel_connections SET credential_ref=?,config=?,display_name=?,enabled=?,revision=revision+1 WHERE credential_ref<>'native:deleted' AND id=? AND revision=? AND provider=? AND scope=? AND account=? AND owner_kind=? AND owner_id=? AND org_id=`+memberOrgSQL(ctx)+` AND legacy=0`, c.CredentialRef, c.Config, c.DisplayName, c.Enabled, c.ID, expected, c.Provider, c.Scope, c.Account, c.OwnerKind, c.OwnerID)); err != nil {
			return err
		}
		// Fence the old generation in the same transaction as credential rotation.
		_, err := q.ExecContext(ctx, `UPDATE channel_runtime SET lease='',expires=0 WHERE connection_id=?`, c.ID)
		return err
	})
}

func (s *ChannelStore) Desired(ctx context.Context) ([]channel.Connection, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,provider,scope,account,owner_kind,owner_id,credential_ref,config,display_name,bot_username,enabled,revision,legacy FROM channel_connections WHERE `+channelVisibility(ctx)+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []channel.Connection
	for rows.Next() {
		var c channel.Connection
		if err := rows.Scan(&c.ID, &c.Provider, &c.Scope, &c.Account, &c.OwnerKind, &c.OwnerID, &c.CredentialRef, &c.Config, &c.DisplayName, &c.BotUsername, &c.Enabled, &c.Revision, &c.Legacy); err != nil {
			return nil, err
		}
		all = append(all, c)
	}
	return all, rows.Err()
}

// ProjectBotConnections loads health identities and sealed settings in a single project-scoped read.
func (s *ChannelStore) ProjectBotConnections(ctx context.Context, project string) ([]persistence.ProjectBotConnection, error) {
	p, _ := models.PrincipalFromContext(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT c.id,c.provider,c.enabled,c.display_name,c.bot_username,c.scope,c.account,m.sealed
		FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
		JOIN project_organizations o ON o.project_id=a.project_id AND o.org_id=c.org_id
		LEFT JOIN channel_mailboxes m ON m.connection_id=c.id
		WHERE `+analyticsProjectPredicate(ctx, "a.project_id", project)+` AND a.active=1
		AND c.legacy=0 AND c.credential_ref='channel_bots'
		AND (c.owner_kind='organization' OR (c.owner_kind='user' AND c.owner_id=?))
		AND coalesce(json_extract(nullif(c.config,''),'$.disconnected'),0)=0 ORDER BY c.display_name,c.id`, project, p.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bots []persistence.ProjectBotConnection
	for rows.Next() {
		var c persistence.ProjectBotConnection
		if err := rows.Scan(&c.ID, &c.Provider, &c.Enabled, &c.DisplayName, &c.BotUsername, &c.Scope, &c.Account, &c.Sealed); err != nil {
			return nil, err
		}
		bots = append(bots, c)
	}
	return bots, rows.Err()
}

func (s *ChannelStore) AssignedProjects(ctx context.Context, id string, enabledOnly bool) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.project_id FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
        WHERE a.connection_id=? AND a.active AND (NOT ? OR c.enabled)`, id, enabledOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var projects []string
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

// Assignment also returns inactive rows so an owner can restore access safely.
func (s *ChannelStore) Assignment(ctx context.Context, project, id string) (channel.Assignment, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return channel.Assignment{}, err
	}
	defer tx.Rollback()
	var a channel.Assignment
	var kind, owner string
	err = tx.QueryRowContext(ctx, `SELECT a.active, a.is_default, a.revision, c.owner_kind, c.owner_id
		FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
		WHERE c.org_id=`+memberOrgSQL(ctx)+` AND a.project_id=? AND a.connection_id=? AND c.legacy=0`, project, id).
		Scan(&a.Active, &a.Default, &a.Revision, &kind, &owner)
	if err == sql.ErrNoRows {
		return channel.Assignment{}, channel.ErrUnavailable
	}
	if err != nil {
		return channel.Assignment{}, err
	}
	if err := authorizeChannelOwner(ctx, tx, kind, owner, project); err != nil {
		return channel.Assignment{}, err
	}
	return a, nil
}

// Tombstones prevent falling back to a singleton after the last revocation.
func (s *ChannelStore) Assign(ctx context.Context, project, id string, active, def bool, expected int64) error {
	return s.withReviewTx(ctx, func(q sqlExecutor, files *staleFiles) error {
		return assignChannel(ctx, q, files, project, id, active, def, expected)
	})
}

func assignChannel(ctx context.Context, q sqlExecutor, files *staleFiles, project, id string, active, def bool, expected int64) error {
	var ownerKind, ownerID, provider string
	var enabled bool
	if err := q.QueryRowContext(ctx, `SELECT owner_kind,owner_id,provider,enabled FROM channel_connections WHERE credential_ref<>'native:deleted' AND org_id=`+memberOrgSQL(ctx)+` AND id=? AND legacy=0`, id).Scan(&ownerKind, &ownerID, &provider, &enabled); err != nil {
		return err
	}
	if err := authorizeChannelOwner(ctx, q, ownerKind, ownerID, project); err != nil {
		return err
	}
	// A paused connection can keep or lose an existing grant or default,
	// but cannot acquire either through Access or a provider-specific save.
	if !enabled && active {
		var existing bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_assignments WHERE project_id=? AND connection_id=? AND active AND (NOT ? OR is_default))`, project, id, def).Scan(&existing); err != nil {
			return err
		}
		if !existing {
			return channel.ErrConflict
		}
	}
	if active && def && (provider == "x" || provider == "email" || provider == "github" || channel.IsBot(provider)) {
		// Move the default within this transaction without revoking the previous account's grant.
		if _, err := q.ExecContext(ctx, `UPDATE channel_assignments SET is_default=0, revision=revision+1
			WHERE project_id=? AND provider=? AND active=1 AND is_default=1 AND connection_id<>?`, project, provider, id); err != nil {
			return err
		}
	}
	var webhookActor string
	if provider == "webhook" && active {
		principal, _ := models.PrincipalFromContext(ctx) // Checked by authorizeChannelOwner.
		webhookActor = principal.UserID
	}
	if expected == 0 {
		return channelChange(q.ExecContext(ctx, `INSERT INTO channel_assignments(project_id,connection_id,provider,active,is_default,webhook_actor) SELECT ?,id,provider,?,?,? FROM channel_connections WHERE org_id=`+memberOrgSQL(ctx)+` AND id=? AND legacy=0
			ON CONFLICT(project_id,connection_id) DO NOTHING`, project, active, def, webhookActor, id))
	}
	// Fence stale edits on every save, but only invalidate work when access changes.
	if err := channelChange(q.ExecContext(ctx, `UPDATE channel_assignments
			SET active=?1, is_default=?2, revision=revision+1,
			    webhook_actor=CASE WHEN active<>?1 THEN ?6 ELSE webhook_actor END,
			    grant_revision=CASE WHEN active<>?1 THEN revision+1 ELSE grant_revision END
			WHERE project_id=?3 AND connection_id=?4 AND revision=?5
			AND connection_id IN (SELECT id FROM channel_connections WHERE legacy=0)`, active, def, project, id, expected, webhookActor)); err != nil {
		return err
	}
	if !active && channel.IsBot(provider) {
		_, err := q.ExecContext(ctx, revokeInboundSQL+` AND connection_id=?`, project, id)
		return err
	}
	if !active {
		return files.recheckX(ctx, q, project, id, 0, 0)
	}
	return nil
}

func (s *ChannelStore) Bind(ctx context.Context, project, id, kind, native string) error {
	if native == "" {
		return channel.ErrUnavailable
	}
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		var ownerKind, ownerID string
		if err := q.QueryRowContext(ctx, `SELECT owner_kind,owner_id FROM channel_connections WHERE org_id=`+memberOrgSQL(ctx)+` AND id=? AND legacy=0`, id).Scan(&ownerKind, &ownerID); err != nil {
			return err
		}
		if err := authorizeChannelOwner(ctx, q, ownerKind, ownerID, project); err != nil {
			return err
		}
		return channelChange(q.ExecContext(ctx, `INSERT INTO channel_routes(project_id,connection_id,kind,native_id) SELECT project_id,connection_id,?,? FROM channel_assignments WHERE project_id=? AND connection_id=? AND active=1`, kind, native, project, id))
	})
}

func (s *ChannelStore) Resolve(ctx context.Context, project, provider, id string) (channel.Origin, error) {
	return resolveChannel(ctx, s.db, project, provider, id)
}

func isChatProvider(provider string) bool {
	return channel.IsBot(provider) || provider == "email" || provider == "x"
}

func resolveChannel(ctx context.Context, q sqlExecutor, project, provider, id string) (channel.Origin, error) {
	o := channel.Origin{Project: project, Provider: provider}
	var org string
	if err := q.QueryRowContext(ctx, `SELECT org_id FROM project_organizations WHERE project_id=? AND `+accessibleProjectPredicate(ctx, "project_id", false), project).Scan(&org); err != nil {
		if err != sql.ErrNoRows && isChatProvider(provider) {
			return channel.Origin{}, err
		}
		return channel.Origin{}, channel.ErrUnavailable
	}
	var enabled, active, def bool
	var count int
	// Keep disabled and revoked rows in the result so an empty eligible set
	// cannot fall through to the legacy sender. Select an assigned default
	// before checking availability. Pausing it must not switch identities.
	err := q.QueryRowContext(ctx, `SELECT c.id,c.account,c.scope,c.revision,a.grant_revision,c.enabled,a.active,a.is_default,
		count(*) FILTER (WHERE a.active=1 AND c.enabled=1) OVER ()
		FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
		WHERE c.org_id=`+textLiteral(org)+` AND a.project_id=? AND a.provider=? AND c.legacy=0 AND (?='' OR c.id=?)
		ORDER BY a.active DESC, a.is_default DESC, c.enabled DESC LIMIT 1`, project, provider, id, id).Scan(&o.ConnectionID, &o.Account, &o.Scope, &o.Revision, &o.Assignment, &enabled, &active, &def, &count)
	if err == nil {
		if !enabled || !active || count > 1 && !def {
			return channel.Origin{}, channel.ErrUnavailable
		}
		return o, nil
	}
	if err != sql.ErrNoRows {
		return channel.Origin{}, err
	}
	if org != models.DefaultOrgID {
		return channel.Origin{}, channel.ErrUnavailable
	}
	if id == "" {
		return o, nil
	} // unconverted project/provider
	if id != "legacy:"+provider {
		return channel.Origin{}, channel.ErrUnavailable
	}
	err = q.QueryRowContext(ctx, `SELECT id,account,scope,revision FROM channel_connections WHERE id=? AND legacy=1 AND account<>'' AND NOT EXISTS(SELECT 1 FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id WHERE a.project_id=? AND a.provider=? AND c.legacy=0) AND account=(SELECT value FROM app_settings WHERE key=CASE WHEN provider='x' THEN 'x_account_id' ELSE provider||'_bot_user_id' END) AND (provider<>'slack' OR scope=(SELECT value FROM app_settings WHERE key='slack_team_id'))`, id, project, provider).Scan(&o.ConnectionID, &o.Account, &o.Scope, &o.Revision)
	if err != nil {
		return channel.Origin{}, channel.ErrUnavailable
	}
	return o, nil
}

// ResolveWebhook uses the authenticated endpoint ID, independent of project defaults.
// Only projects without any managed webhook assignments retain legacy admission.
func (s *ChannelStore) ResolveWebhook(ctx context.Context, project, endpoint string) (channel.Origin, error) {
	o := channel.Origin{Project: project, Provider: "webhook", Account: endpoint}
	var matches int
	err := s.db.QueryRowContext(ctx, `WITH endpoints AS (
   SELECT c.id,c.scope,c.revision,a.grant_revision,
          (c.account=? AND c.enabled=1 AND a.active=1) AS matched
   FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
   WHERE a.project_id=? AND a.provider='webhook' AND c.legacy=0
 ) SELECT id,scope,revision,grant_revision,sum(matched) OVER ()
   FROM endpoints ORDER BY matched DESC LIMIT 1`, endpoint, project).Scan(&o.ConnectionID, &o.Scope, &o.Revision, &o.Assignment, &matches)
	if err == sql.ErrNoRows {
		return o, nil
	}
	if err != nil {
		return channel.Origin{}, err
	}
	if matches != 1 {
		return channel.Origin{}, channel.ErrUnavailable
	}
	return o, nil
}

// BotConnection matches the authenticated singleton gateway to its installation.
// Keep disabled rows visible to prevent fallback to an unrelated active project.
func (s *ChannelStore) BotConnection(ctx context.Context, provider, scope, account string) (channel.Connection, error) {
	var c channel.Connection
	var matches int
	err := s.db.QueryRowContext(ctx, `SELECT id,provider,scope,account,revision,enabled,count(*) OVER(PARTITION BY enabled)
 FROM channel_connections WHERE provider IN ('slack','discord','telegram') AND provider=? AND account=? AND account<>''
 AND (scope=? OR (provider='discord' AND scope='discord')) AND legacy=0
 AND owner_kind='organization' AND owner_id=org_id AND org_id=? AND `+channelVisibility(ctx)+`
 ORDER BY enabled DESC LIMIT 1`, provider, account, scope, models.DefaultOrgID).Scan(&c.ID, &c.Provider, &c.Scope, &c.Account, &c.Revision, &c.Enabled, &matches)
	if err == sql.ErrNoRows {
		return channel.Connection{}, nil
	}
	if err == nil && matches > 1 && c.Enabled {
		return channel.Connection{}, channel.ErrConflict
	}
	return c, err
}

// InboundAssignments snapshots grants, not authorization. Verify each sender
// and project independently and recheck its grant inside Accept.
func (s *ChannelStore) InboundAssignments(ctx context.Context, id, conversation string) ([]channel.Origin, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.project_id,c.provider,c.account,c.scope,c.revision,a.grant_revision
 FROM channel_connections c JOIN channel_assignments a ON c.id=a.connection_id
 JOIN project_organizations p ON p.project_id=a.project_id AND p.org_id=c.org_id
 WHERE c.id=? AND c.id IN (SELECT id FROM channel_connections WHERE `+channelVisibility(ctx)+`) AND c.enabled=1 AND c.legacy=0 AND a.active=1 AND c.provider IN ('email','x','slack','discord','telegram')
 ORDER BY a.project_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var origins []channel.Origin
	for rows.Next() {
		o := channel.Origin{ConnectionID: id, Conversation: conversation}
		if err := rows.Scan(&o.Project, &o.Provider, &o.Account, &o.Scope, &o.Revision, &o.Assignment); err != nil {
			return nil, err
		}
		origins = append(origins, o)
	}
	return origins, rows.Err()
}

func (s *ChannelStore) Inbound(ctx context.Context, id, conversation, route string) (channel.Origin, error) {
	return inboundChannel(ctx, s.db, id, conversation, route)
}
func inboundChannel(ctx context.Context, q sqlExecutor, id, conversation, route string) (channel.Origin, error) {
	var project, provider string
	err := q.QueryRowContext(ctx, `SELECT provider,coalesce((SELECT project_id FROM channel_routes WHERE connection_id=c.id AND kind='conversation' AND native_id=?),(SELECT project_id FROM channel_routes WHERE connection_id=c.id AND kind='route' AND native_id=?),(SELECT min(project_id) FROM channel_assignments WHERE connection_id=c.id AND active=1 HAVING count(*)=1),'') FROM channel_connections c WHERE id=? AND enabled=1 AND legacy=0`, conversation, route, id).Scan(&provider, &project)
	if err != nil || project == "" {
		return channel.Origin{}, channel.ErrUnavailable
	}
	o, err := resolveChannel(ctx, q, project, provider, id)
	o.Conversation = conversation
	return o, err
}
func (s *ChannelStore) Acquire(ctx context.Context, c channel.Connection, lease string) error {
	if lease == "" {
		return channel.ErrConflict
	}
	return channelChange(execBoundSQLite(ctx, s.db, `INSERT INTO channel_runtime(connection_id,lease,expires) SELECT id,?,unixepoch()+30 FROM channel_connections WHERE id=? AND enabled=1 AND revision=? AND legacy=0 AND scope=? AND account=? AND provider=? ON CONFLICT(connection_id) DO UPDATE SET lease=excluded.lease,expires=excluded.expires WHERE expires<=unixepoch()`, lease, c.ID, c.Revision, c.Scope, c.Account, c.Provider))
}
func (s *ChannelStore) Renew(ctx context.Context, c channel.Connection, lease string) error {
	return channelChange(execBoundSQLite(ctx, s.db, `UPDATE channel_runtime SET expires=unixepoch()+30 WHERE connection_id=? AND lease=? AND expires>unixepoch() AND EXISTS(SELECT 1 FROM channel_connections WHERE id=? AND revision=? AND enabled=1)`, c.ID, lease, c.ID, c.Revision))
}
func (s *ChannelStore) Release(ctx context.Context, id, lease string) error {
	return channelChange(execBoundSQLite(ctx, s.db, `UPDATE channel_runtime SET lease='',expires=0 WHERE connection_id=? AND lease=?`, id, lease))
}
func (s *ChannelStore) Checkpoint(ctx context.Context, id string) (string, string, error) {
	var cursor, page string
	err := s.db.QueryRowContext(ctx, `SELECT checkpoint,pagination FROM channel_runtime WHERE connection_id=? AND connection_id IN (SELECT id FROM channel_connections WHERE `+channelVisibility(ctx)+`)`, id).Scan(&cursor, &page)
	return cursor, page, err
}
func (s *ChannelStore) Origin(ctx context.Context, kind, id string) (channel.Origin, error) {
	return readChannelOrigin(ctx, s.db, kind, id)
}
func readChannelOrigin(ctx context.Context, q sqlExecutor, kind, id string) (channel.Origin, error) {
	var o channel.Origin
	var b []byte
	err := q.QueryRowContext(ctx, `SELECT origin FROM channel_origins WHERE `+accessibleProjectPredicate(ctx, "project_id", false)+` AND kind=? AND resource_id=?`, kind, id).Scan(&b)
	if err == sql.ErrNoRows {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	err = json.Unmarshal(b, &o)
	return o, err
}
func (s *ChannelStore) Remember(ctx context.Context, tx persistence.Tx, kind, id string, o channel.Origin) error {
	q, err := executorFromTx(tx)
	if err != nil {
		return err
	}
	return rememberChannel(ctx, q, kind, id, o)
}
func rememberChannel(ctx context.Context, q sqlExecutor, kind, id string, o channel.Origin) error {
	if kind == "" || id == "" || o.Project == "" || o.ConnectionID == "" {
		return channel.ErrUnavailable
	}
	data, err := json.Marshal(o)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO channel_origins(kind,resource_id,project_id,connection_id,origin) VALUES(?,?,?,?,?)`, kind, id, o.Project, o.ConnectionID, string(data))
	return err
}

// Accept performs no network I/O. The adapter writes work using the supplied
// transaction so redelivery cannot duplicate the effect after a crash.
func (s *ChannelStore) Accept(ctx context.Context, e channel.Event, work func(persistence.Tx) (string, error)) (bool, error) {
	accepted := false
	err := withImmediateTx(ctx, s.db, func(q sqlExecutor) error { return s.acceptEvent(ctx, q, e, work, &accepted) })
	return accepted && err == nil, err
}
func (s *ChannelStore) acceptEvent(ctx context.Context, q sqlExecutor, e channel.Event, work func(persistence.Tx) (string, error), accepted *bool) error {
	o := e.Origin
	if o.Provider == "email" && !s.emailAuthOff {
		actor, _ := models.PrincipalFromContext(ctx)
		if !o.EmailVerified || o.Principal != actor.UserID {
			return channel.ErrUnavailable
		}
	}
	if e.Lease == "" || e.ID == "" || e.Kind == "" || o.Sender == "" || o.Principal == "" || work == nil {
		return channel.ErrUnavailable
	}

	current, err := resolveChannel(ctx, q, o.Project, o.Provider, o.ConnectionID)
	if err != nil || o.Assignment == 0 || !current.Matches(o) {
		return channel.ErrConflict
	}
	if e.WorkKind == "skip" {
		rule, _, err := readRoute(ctx, q, o)
		if err != nil || rule.Destination != "off" {
			return channel.ErrConflict
		}
	}
	// Recheck inside the receipt transaction if a policy has been saved since
	// the adapter verified the event. Legacy projects have no policy document.
	var configured bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_permissions WHERE project_id=? AND provider=?)`, o.Project, o.Provider).Scan(&configured); err != nil {
		return err
	}
	if configured || o.Provider == "email" {
		if _, err := checkChannelAction(ctx, q, channel.Action{Origin: o, Operation: "ingest", Kind: e.TargetKind, Target: o.AdmissionTarget}); err != nil {
			return err
		}
	}
	res, err := q.ExecContext(ctx, `INSERT INTO channel_receipts(connection_id,kind,event_id,project_id,work_id) VALUES(?,?,?,?,'') ON CONFLICT DO NOTHING`, o.ConnectionID, e.Kind, e.ID, o.Project)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if o.Provider == "x" && e.Kind == "mention" {
		if err := channelChange(q.ExecContext(ctx, xAdvanceCheckpoint, e.Checkpoint, o.ConnectionID, e.Lease, o.Revision, e.Pagination)); err != nil {
			return err
		}
	} else if channel.IsBot(o.Provider) {
		if err := channelChange(q.ExecContext(ctx, `UPDATE channel_runtime SET pagination=pagination WHERE connection_id=? AND lease=? AND expires>unixepoch()`, o.ConnectionID, e.Lease)); err != nil {
			return err
		}
	} else if err := channelChange(q.ExecContext(ctx, `UPDATE channel_runtime SET checkpoint=?,pagination=? WHERE connection_id=? AND lease=? AND expires>unixepoch()`, e.Checkpoint, e.Pagination, o.ConnectionID, e.Lease)); err != nil {
		return err
	}
	if o.Provider != "email" && o.Conversation != "" {
		if _, err := q.ExecContext(ctx, `INSERT INTO channel_routes(connection_id,kind,native_id,project_id) VALUES(?,'conversation',?,?) ON CONFLICT DO NOTHING`, o.ConnectionID, o.Conversation, o.Project); err != nil {
			return err
		}
	}
	// Fence stale claims before invoking the work callback. A callback error
	// rolls this state change back together with the provisional receipt.
	if e.Claim != "" {
		if err := channelChange(q.ExecContext(ctx, `UPDATE channel_inbound_events SET status='accepted',payload=NULL,reason='',claim='',lease='',updated=unixepoch(),version=version+1 WHERE connection_id=? AND event_id=? AND project_id=? AND status='processing' AND claim=? AND lease=?`, o.ConnectionID, e.ID, o.Project, e.Claim, e.Lease)); err != nil {
			return err
		}
	}
	id, err := work(storeTx(q))
	if err != nil {
		return err
	}
	if e.WorkKind == "input" {
		if err := channelChange(q.ExecContext(ctx, `UPDATE thread_inputs SET channel_connection_id=? WHERE id=? AND project_id=? AND channel_connection_id IN ('',?)`, o.ConnectionID, id, o.Project, o.ConnectionID)); err != nil {
			return err
		}
	}
	if e.WorkKind != "skip" {
		if err := rememberChannel(ctx, q, e.WorkKind, id, o); err != nil {
			return err
		}
	}
	*accepted = true
	return channelChange(q.ExecContext(ctx, `UPDATE channel_receipts SET work_id=? WHERE connection_id=? AND kind=? AND event_id=? AND project_id=?`, id, o.ConnectionID, e.Kind, e.ID, o.Project))
}

// The original action remains intact for permission and approval checks.
// Old jobs have no Resume field and start at the first part.
type queuedDelivery struct {
	channel.Action
	Resume *channel.DeliveryProgress `json:",omitempty"`
}

func (s *ChannelStore) Queue(ctx context.Context, id string, a channel.Action, due time.Time) error {
	if id == "" || a.Origin.Assignment == 0 || a.Origin.Principal == "" || !channel.Supports(a.Origin.Provider, a.Operation, a.Kind) {
		return channel.ErrUnavailable
	}
	if actor, ok := models.PrincipalFromContext(ctx); ok && actor.UserID != a.Origin.Principal {
		return persistence.ErrProjectDenied
	}
	role, err := persistedProjectActorRole(ctx, s.db, a.Origin.Principal, a.Origin.Project)
	if err != nil {
		return err
	}
	if role != "editor" && role != "maintainer" && role != "owner" {
		return persistence.ErrProjectDenied
	}
	job := queuedDelivery{Action: a}
	var review string
	var publication *models.Alert
	state, attempts := "queued", 0
	if a.Progress.NextPart > 0 {
		state, attempts = "retry", 1
		job.Resume = &a.Progress
		review = persistence.ChannelReview(ctx)
		publication = persistence.ChannelPublication(ctx)
		if publication != nil {
			job.Resume.PublicationID, job.Resume.PublicationClaim = publication.ID, publication.Claimant
		}
	}
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	const insert = `INSERT INTO channel_deliveries(id,project_id,connection_id,action,state,due,review_id,attempts) VALUES(?,?,?,?,?,?,?,?)`
	args := []any{id, a.Origin.Project, a.Origin.ConnectionID, string(data), state, due.Unix(), review, attempts}
	if review == "" && publication == nil {
		return channelChange(execBoundSQLite(ctx, s.db, insert, args...))
	}
	// A synchronous approved send consumed the review before its first part.
	// Return it to the queue only together with the confirmed continuation.
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if err := channelChange(q.ExecContext(ctx, insert, args...)); err != nil {
			return err
		}
		if publication != nil {
			return queuePublicationClaim(ctx, q, publication, due, a.Progress)
		}
		if err := channelChange(q.ExecContext(ctx, `UPDATE channel_reviews SET outcome='approved' WHERE alert_id=? AND outcome='unknown' AND expires>unixepoch()`, review)); err != nil {
			return err
		}
		message := a.Progress.Report("retry", true)
		_, err := q.ExecContext(ctx, `UPDATE alerts SET message=?,updated_at=CURRENT_TIMESTAMP WHERE id=?`, message, review)
		return err
	})
}

// Due also returns expired claims so Claim can quarantine them without resending.
func (s *ChannelStore) Due(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM channel_deliveries WHERE (state IN ('queued','retry') AND (due<=unixepoch() OR
 (review_id<>'' AND NOT EXISTS(SELECT 1 FROM channel_reviews WHERE alert_id=review_id)))) OR (state='sending' AND expires<=unixepoch()) ORDER BY due,id LIMIT 64`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

const deliveryLeaseSeconds = 60

func (s *ChannelStore) Claim(ctx context.Context, id string) (channel.Action, string, error) {
	var a channel.Action
	var data []byte
	var review string
	claim := rand.Text()
	err := withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		// A pending decision becomes due at expiry solely to close the job.
		res, err := q.ExecContext(ctx, `UPDATE channel_deliveries SET state=CASE WHEN state='sending' THEN 'unknown' ELSE 'blocked' END
		 WHERE id=? AND ((state='sending' AND expires<=unixepoch()) OR
		 (review_id<>'' AND state IN ('queued','retry') AND NOT EXISTS
		 (SELECT 1 FROM channel_reviews WHERE alert_id=review_id AND (due>unixepoch() OR (outcome='approved' AND expires>unixepoch())))))`, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			return finishDeliveryAudit(ctx, q, id, channel.Result{})
		}
		err = q.QueryRowContext(ctx, `UPDATE channel_deliveries SET state='sending',attempts=attempts+1,claim=?,expires=unixepoch()+? WHERE id=? AND state IN ('queued','retry') AND due<=unixepoch() RETURNING action,review_id`, claim, deliveryLeaseSeconds, id).Scan(&data, &review)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		return syncDeliveryAudit(ctx, q, id)
	})
	if err != nil {
		return a, "", err
	}
	if len(data) == 0 {
		return a, "", channel.ErrUnavailable
	}
	var job queuedDelivery
	err = json.Unmarshal(data, &job)
	job.DeliveryReview = review
	if job.Resume != nil {
		job.Progress = *job.Resume
	}
	return job.Action, claim, err
}

// Heartbeats only maintain ownership. A send may already be in flight.
func (s *ChannelStore) RenewDelivery(ctx context.Context, id, claim string) error {
	return channelChange(execBoundSQLite(ctx, s.db, `UPDATE channel_deliveries SET expires=unixepoch()+?
		WHERE id=? AND state='sending' AND claim=? AND expires>unixepoch()`, deliveryLeaseSeconds, id, claim))
}

// RenewDeliveryForDispatch takes the SQLite writer before checking permissions.
// No assignment or membership change can commit between these reads and renewal.
func (s *ChannelStore) RenewDeliveryForDispatch(ctx context.Context, id, claim string, o channel.Origin) error {
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		live, err := resolveChannel(ctx, q, o.Project, o.Provider, o.ConnectionID)
		if err != nil && err != channel.ErrUnavailable {
			return err
		}
		if _, ok := o.WithCurrentRevision(live); err != nil || o.Assignment == 0 || !ok {
			return persistence.ErrProjectDenied
		}
		role, err := persistedProjectActorRole(ctx, q, o.Principal, o.Project)
		if err != nil {
			return err
		}
		if role != "owner" && role != "maintainer" && role != "editor" {
			return persistence.ErrProjectDenied
		}
		if live.Revision != o.Revision {
			// Do not dispatch through the runtime that loaded the old settings.
			return channel.ErrConfigChanged
		}
		return channelChange(q.ExecContext(ctx, `UPDATE channel_deliveries SET expires=unixepoch()+?
			WHERE id=? AND project_id=? AND connection_id=? AND state='sending' AND claim=? AND expires>unixepoch()`,
			deliveryLeaseSeconds, id, o.Project, o.ConnectionID, claim))
	})
}

func (s *ChannelStore) Finish(ctx context.Context, id, claim string, result channel.Result, due time.Time) error {
	state := "unknown"
	if result.OK {
		state = "sent"
	} else if (result.Blocked || result.RejectedBy != "") && result.MessageID == "" {
		state = "blocked"
	} else if result.CanRetryDelivery() {
		state = "retry"
		if due.IsZero() {
			state = "blocked"
		}
	}
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if err := channelChange(q.ExecContext(ctx, `UPDATE channel_deliveries SET
			action=CASE WHEN ?>0 THEN json_set(action,'$.Resume.NextPart',?,'$.Resume.TotalParts',?) ELSE action END,
			state=CASE WHEN attempts>=5 AND ?='retry' THEN 'blocked' ELSE ? END,due=?,claim='',expires=0 WHERE id=? AND state='sending' AND claim=? AND expires>unixepoch()`, result.NextPart, result.NextPart, result.TotalParts, state, state, due.Unix(), id, claim)); err != nil {
			return err
		}
		return finishDeliveryAudit(ctx, q, id, result)
	})
}

// Only a confirmed unsent part may reuse an approval. Preserve its original
// expiry, reviewer and payload so Authorize rechecks them on every attempt.
func finishDeliveryAudit(ctx context.Context, q sqlExecutor, id string, result channel.Result) error {
	if err := syncDeliveryAudit(ctx, q, id); err != nil {
		return err
	}
	var review, state, project, publication, claim string
	var progress channel.DeliveryProgress
	if err := q.QueryRowContext(ctx, `SELECT review_id,state,project_id,
		coalesce(json_extract(action,'$.Resume.PublicationID'),''),coalesce(json_extract(action,'$.Resume.PublicationClaim'),''),
		coalesce(json_extract(action,'$.Resume.NextPart'),0),coalesce(json_extract(action,'$.Resume.TotalParts'),0)
		FROM channel_deliveries WHERE id=?`, id).Scan(&review, &state, &project, &publication, &claim, &progress.NextPart, &progress.TotalParts); err != nil {
		return err
	}
	if review == "" && publication == "" {
		return nil
	}
	message := "Channel delivery outcome: " + state
	if rejection := result.RejectionMessage(); rejection != "" {
		message = rejection
	} else if progress.NextPart > 0 {
		report := state
		if state == "blocked" && result.CanRetryDelivery() {
			report = "exhausted"
		}
		message = progress.Report(report, result.RetryAfter > 0)
	} else if state == "retry" {
		message = "Queued for automatic retry"
	}
	if publication != "" {
		return finishQueuedPublication(ctx, q, project, publication, claim, state, message, progress)
	}
	if state == "retry" {
		state = "approved"
	}
	if _, err := q.ExecContext(ctx, `UPDATE channel_reviews SET outcome=? WHERE alert_id=? AND outcome IN ('approved','unknown','pending')`, state, review); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `UPDATE alerts SET
		message=CASE WHEN decision_state='pending' THEN 'Approval expired. Post was not sent.' ELSE ? END,
		decided_at=CASE WHEN decision_state='pending' THEN CURRENT_TIMESTAMP ELSE decided_at END,
		decision_state=CASE WHEN decision_state='pending' THEN 'dismissed' ELSE decision_state END,
		updated_at=CURRENT_TIMESTAMP WHERE id=?`, message, review)
	return err
}

// Check the database role, including disabled users, inside the mutation transaction.
func authorizeChannelOwner(ctx context.Context, q sqlExecutor, kind, owner, project string) error {
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || p.UserID == "" {
		return persistence.ErrProjectDenied
	}
	if project != "" {
		role, err := projectRole(ctx, q, p.UserID, project)
		if err != nil {
			return err
		}
		if role != "owner" && role != "maintainer" {
			return persistence.ErrProjectDenied
		}
	}
	if kind == "endpoint" && project != "" {
		var exists bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM webhook_endpoints w JOIN project_organizations p USING(project_id) WHERE w.id=? AND project_id=? AND org_id=?)`, owner, project, activeOrg(ctx)).Scan(&exists); err != nil || !exists {
			return authorizeChannelOwner(ctx, q, "organization", activeOrg(ctx), project)
		}
		return nil
	}
	var allowed bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN org_memberships m ON m.user_id=u.id
 WHERE u.id=? AND u.disabled=0 AND m.org_id=? AND (?='' OR m.org_id=(SELECT org_id FROM project_organizations WHERE project_id=?)) AND
 ((?='organization' AND m.org_id=? AND m.role IN ('admin','owner')) OR (?='user' AND u.id=?)))`, p.UserID, activeOrg(ctx), project, project, kind, owner, kind, owner).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return persistence.ErrProjectDenied
	}
	return nil
}
func copyChannelOrigin(ctx context.Context, q sqlExecutor, fromKind, fromID, toKind, toID string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO channel_origins(kind,resource_id,project_id,connection_id,origin)
 SELECT ?,?,project_id,connection_id,origin FROM channel_origins WHERE kind=? AND resource_id=?`, toKind, toID, fromKind, fromID)
	return err
}

// Both immediate execution and queue admission use the same immutable source.
func followupChannelOrigin(ctx context.Context, q sqlExecutor, input *models.ThreadInput, project, task string) (channel.Origin, error) {
	o, bound := persistence.FollowupOrigin(ctx)
	if id := input.RetrySourceExecutionID; id != "" {
		prior, err := readChannelOrigin(ctx, q, "execution", id)
		if err != nil {
			return channel.Origin{}, err
		}
		if prior.ConnectionID != "" {
			var sourceTask string
			if err := q.QueryRowContext(ctx, `SELECT task_id FROM executions WHERE id=?`, id).Scan(&sourceTask); err != nil {
				return channel.Origin{}, err
			}
			if sourceTask != task || bound && o != prior {
				return channel.Origin{}, persistence.ErrProjectDenied
			}
			o, bound = prior, true
		}
	}
	if bound {
		if o.Project != project || o.ConnectionID == "" || input.ConnectionID != "" && input.ConnectionID != o.ConnectionID {
			return channel.Origin{}, persistence.ErrProjectDenied
		}
		input.ConnectionID = o.ConnectionID
	}
	return o, nil
}

func channelVisibility(ctx context.Context) string {
	if persistence.ServerMaintenance(ctx) {
		return "1=1"
	}
	scope := `credential_ref<>'native:deleted' AND org_id=` + readOrgSQL(ctx)
	if p, ok := models.PrincipalFromContext(ctx); ok {
		scope += ` AND (owner_kind!='user' OR owner_id=` + textLiteral(p.UserID) + `)`
	}
	return scope
}
