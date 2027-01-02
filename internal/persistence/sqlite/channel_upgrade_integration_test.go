package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func execChannelUpgradeSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
}

func channelUpgradeBot(provider string) channel.Connection {
	c := channel.Connection{ID: "imported-" + provider, Provider: provider, Scope: provider, Account: "900", OwnerKind: "organization", OwnerID: models.DefaultOrgID, CredentialRef: "channel_bots", Enabled: true, Revision: 1}
	if provider == "slack" {
		c.Scope, c.Account = "T900", "UBOT"
	}
	return c
}

func seedLegacyChannelSender(t *testing.T, db *sql.DB, provider string, selected bool) {
	t.Helper()
	var selectProject string
	switch provider {
	case "slack":
		execChannelUpgradeSQL(t, db, `INSERT INTO slack_authorized_users(id,slack_user_id,team_id,application_user_id) VALUES('a','U17','T900','local-owner');
					INSERT INTO slack_sender_identities VALUES('a','T900','local-owner','local-owner');`)
		selectProject = `INSERT INTO slack_user_projects(slack_team_id,slack_user_id,project_id) VALUES('T900','U17','default')`
	case "discord":
		execChannelUpgradeSQL(t, db, `INSERT INTO discord_authorized_users(id,discord_user_id,application_user_id) VALUES('a','17','local-owner');
					INSERT INTO discord_sender_identities VALUES('a','local-owner','local-owner');`)
		selectProject = `INSERT INTO discord_user_projects(discord_user_id,project_id) VALUES('17','default')`
	case "telegram":
		execChannelUpgradeSQL(t, db, `INSERT INTO telegram_authorized_users(telegram_user_id,application_user_id) VALUES(17,'local-owner');`)
		selectProject = `INSERT INTO telegram_user_projects(telegram_user_id,project_id) VALUES('17','default')`
	}
	if selected {
		execChannelUpgradeSQL(t, db, selectProject)
	}
}

func TestChannelUpgradeBotAccountOnly(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		for _, scenario := range []string{"single-project", "selected", "auth-off", "pending-review"} {
			t.Run(provider+"/"+scenario, func(t *testing.T) {
				db := testutil.NewTestDB(t)
				ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
				s := NewChannelStore(db)
				c := channelUpgradeBot(provider)
				seedLegacyChannelSender(t, db, provider, scenario != "single-project")
				if scenario == "auth-off" || scenario == "pending-review" {
					s.SetEmailAuthOff(scenario == "auth-off")
					execChannelUpgradeSQL(t, db, `DELETE FROM slack_sender_identities; DELETE FROM discord_sender_identities`)
					execChannelUpgradeSQL(t, db, `UPDATE `+provider+`_authorized_users SET application_user_id='',mapping_review=?`, scenario == "pending-review")
				}
				execChannelUpgradeSQL(t, db, `INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,legacy)
					VALUES('legacy:'||?1,?1,'organization','default',?2,?3,'old','settings',0,1);
					INSERT INTO channel_runtime(connection_id,checkpoint,pagination) VALUES('legacy:'||?1,'93','next');
					INSERT INTO channel_receipts VALUES('legacy:'||?1,'message','prior','default','old')`, provider, c.Scope, c.Account)
				if provider == "slack" {
					execChannelUpgradeSQL(t, db, `INSERT INTO slack_inbound_receipts(event_key) VALUES ('T900|event'),('T901|other')`)
				}
				require.NoError(t, s.ImportBot(ctx, c, []byte("fixture-sealed"), "82"))
				require.NoError(t, s.ImportBot(ctx, c, []byte("replacement"), "100"))
				sealed, err := s.Mailbox(ctx, c)
				require.NoError(t, err)
				require.Equal(t, []byte("fixture-sealed"), sealed)
				cursor, page, err := s.Checkpoint(ctx, c.ID)
				require.NoError(t, err)
				require.Equal(t, "93", cursor)
				require.Equal(t, "next", page)
				var config string
				require.NoError(t, db.QueryRow(`SELECT config FROM channel_connections WHERE id=?`, c.ID).Scan(&config))
				require.JSONEq(t, `{}`, config)
				var receipts int
				require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_bot_events WHERE connection_id=? AND origins=x'5b5d'`, c.ID).Scan(&receipts))
				if provider == "slack" {
					require.Equal(t, 2, receipts, "only this workspace's receipts are carried forward")
				} else {
					require.Equal(t, 1, receipts)
				}
				for _, table := range []string{"channel_assignments", "channel_verified_members", "channel_permissions", "channel_routes", "channel_origins"} {
					var n int
					require.NoError(t, db.QueryRow(`SELECT count(*) FROM `+table).Scan(&n))
					require.Zero(t, n, table)
				}
			})
		}
	}
}

// Configure access explicitly, as a project owner would after importing a bot.
func grantTestBotAccess(t *testing.T, s *ChannelStore, c channel.Connection) channel.Origin {
	t.Helper()
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.NoError(t, s.Assign(ctx, "default", c.ID, true, true, 0))
	o, err := s.Resolve(ctx, "default", c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal, o.Sender, o.TargetKind, o.Conversation = models.BootstrapUserID, "17", "channel", "10"
	switch c.Provider {
	case "slack":
		o.Sender, o.Conversation = "U17", "C10"
	case "telegram":
		o.TargetKind, o.Conversation = "chat", "-10"
	}
	o.AdmissionTarget = o.Conversation
	member := channel.Member{ID: o.Sender, RunAs: o.Principal}
	require.NoError(t, s.RecordMember(ctx, o, "inbound.sender", member, false))
	change := channel.Changes{Provider: c.Provider}
	snap, err := s.Permissions(ctx, o.Project, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	ids := []string{c.ID}
	change.Edits = []channel.Edit{
		{IDs: ids, Field: "inbound.sender", Op: "add", Members: []channel.Member{member}},
		{IDs: ids, Field: "inbound.sender", Op: "mode", Mode: "list"},
		{IDs: ids, Field: "inbound." + o.TargetKind, Op: "mode", Mode: "all"},
		{IDs: ids, Field: "actions.reply", Op: "mode", Mode: "allow"},
	}
	_, err = s.Permissions(ctx, o.Project, []channel.Changes{change}, true)
	require.NoError(t, err)
	return o
}

func TestChannelUpgradeManagedRecovery(t *testing.T) {
	db := testutil.NewTestDB(t)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	c := channelUpgradeBot("telegram")
	seedLegacyChannelSender(t, db, c.Provider, true)
	execChannelUpgradeSQL(t, db, `INSERT OR REPLACE INTO app_settings(key,value) VALUES ('send_message_allow_explicit_targets','true'),('send_message_allow_explicit_targets:default','false');
		INSERT INTO channel_targets(id,project_id,platform,target_kind,name,target_id,thread_id,is_home) VALUES ('home','default','telegram','chat','room','-20','7',1)`)
	s := NewChannelStore(db)
	require.NoError(t, s.ImportBot(ctx, c, []byte("fixture-sealed"), "82"))
	grantTestBotAccess(t, s, c)
	require.NoError(t, s.Bind(owner, "default", c.ID, "route", "managed"))
	require.NoError(t, s.Acquire(ctx, c, "original"))
	require.NoError(t, s.BotCheckpoint(ctx, c, "original", "93"))
	o, err := s.Resolve(owner, "default", c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	change := channel.Changes{Provider: c.Provider}
	snapshot, err := s.Permissions(owner, "default", []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snapshot[0].Version
	change.Edits = []channel.Edit{{IDs: []string{c.ID}, Field: "actions.send", Op: "mode", Mode: "ask"}}
	request := channel.Action{Origin: o, Operation: "send", Kind: "chat", Target: "-20", Thread: "7", Body: "pending"}
	require.ErrorIs(t, s.Authorize(owner, request), channel.ErrUnavailable)
	member := channel.Member{ID: "-20:7"}
	require.NoError(t, s.RecordMember(owner, o, "outbound.chat", member, false))
	change.Edits = append(change.Edits, channel.Edit{IDs: []string{c.ID}, Field: "outbound.chat", Op: "add", Members: []channel.Member{member}})
	_, err = s.Permissions(owner, "default", []channel.Changes{change}, true)
	require.NoError(t, err)
	require.ErrorIs(t, s.Authorize(owner, request), channel.ErrReview)
	var id, payload string
	require.NoError(t, db.QueryRow(`SELECT alert_id,payload FROM channel_reviews`).Scan(&id, &payload))
	o.Sender, o.Conversation, o.TargetKind, o.AdmissionTarget, o.Parent = "17", "-20", "chat", "-20", "7"
	reply := channel.Action{Origin: o, Operation: "reply", Kind: "chat", Target: "-20", Thread: "7", Body: "queued"}
	require.NoError(t, s.Queue(owner, "reply", reply, time.Unix(1, 0)))
	// Restore a consistent snapshot with a live lease and two outstanding actions.
	backup := filepath.Join(t.TempDir(), "managed.db")
	execChannelUpgradeSQL(t, db, `VACUUM INTO ?`, backup)
	require.NoError(t, db.Close())
	restored, err := sql.Open("sqlite", backup)
	require.NoError(t, err)
	defer restored.Close()
	restored.SetMaxOpenConns(1)
	execChannelUpgradeSQL(t, restored, `PRAGMA foreign_keys=ON`)
	s = NewChannelStore(restored)
	require.NoError(t, s.ImportBot(ctx, c, []byte("stale"), "82"))
	var route string
	require.NoError(t, restored.QueryRow(`SELECT native_id FROM channel_routes WHERE connection_id=? AND kind='route'`, c.ID).Scan(&route))
	require.Equal(t, "managed", route)
	sealed, err := s.Mailbox(ctx, c)
	require.NoError(t, err)
	require.Equal(t, []byte("fixture-sealed"), sealed)
	cursor, _, err := s.Checkpoint(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "93", cursor)
	require.ErrorIs(t, s.Acquire(ctx, c, "second"), channel.ErrConflict)
	execChannelUpgradeSQL(t, restored, `UPDATE channel_runtime SET expires=0 WHERE connection_id=?`, c.ID)
	require.NoError(t, s.Acquire(ctx, c, "second"))
	require.ErrorIs(t, s.BotCheckpoint(ctx, c, "original", "101"), channel.ErrConflict)
	var pending bool
	require.NoError(t, restored.QueryRow(`SELECT outcome='pending' AND decision_state='pending' AND payload=? FROM channel_reviews JOIN alerts ON id=alert_id WHERE alert_id=?`, payload, id).Scan(&pending))
	require.True(t, pending)
	var target, audit bool
	require.NoError(t, restored.QueryRow(`SELECT connection_id='' AND is_home AND thread_id='7' AND name='room', EXISTS(SELECT 1 FROM channel_permission_audit WHERE project_id='default' AND provider='telegram') FROM channel_targets WHERE id='home'`).Scan(&target, &audit))
	require.True(t, target)
	require.True(t, audit)
	request.Thread = "8"
	require.ErrorIs(t, s.Authorize(owner, request), channel.ErrUnavailable)
	queued, _, err := s.Claim(ctx, "reply")
	require.NoError(t, err)
	require.Equal(t, reply, queued)
	require.NoError(t, s.Authorize(owner, queued))
	_, _, err = s.Claim(ctx, "reply")
	require.ErrorIs(t, err, channel.ErrUnavailable)
	execChannelUpgradeSQL(t, restored, `UPDATE channel_connections SET enabled=0,revision=revision+1 WHERE id=?`, c.ID)
	require.NoError(t, s.ImportBot(ctx, c, []byte("stale"), "82"))
	_, err = s.Resolve(owner, "default", c.Provider, "")
	require.Error(t, err)
	require.Error(t, s.Authorize(owner, queued))
	require.Error(t, s.Renew(ctx, c, "second"))
}
