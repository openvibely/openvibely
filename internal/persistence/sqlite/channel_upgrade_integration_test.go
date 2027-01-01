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

func TestChannelUpgradeSingleProject(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			seedLegacyChannelSender(t, db, provider, false)
			s := NewChannelStore(db)
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			c := channelUpgradeBot(provider)
			review, err := s.ImportBot(ctx, c, []byte("synthetic-sealed"), "")
			require.NoError(t, err)
			require.Zero(t, review, "the aggregate workspace is not another eligible project")
			var project string
			require.NoError(t, db.QueryRow(`SELECT project_id FROM channel_assignments WHERE active AND is_default AND connection_id=?`, c.ID).Scan(&project))
			require.Equal(t, "default", project)
		})
	}
}

func TestChannelUpgradeReassignedSenderHistory(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			seedLegacyChannelSender(t, db, provider, true)
			s := NewChannelStore(db)
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			// A sender was reassigned after the previous author left. Keep their original
			// context for review, but never bind that task to the new principal.
			execChannelUpgradeSQL(t, db, `INSERT INTO users(id,username,disabled) VALUES('previous','former',1);
				INSERT INTO tasks(id,project_id,title,author_user_id,created_via,telegram_chat_id)
				VALUES('old','default','old','previous',?1,17),('current','default','current','local-owner',?1,17),
				('former','default','author only','previous',?1,17),('conflict','default','conflicting evidence','local-owner',?1,17)`, provider)
			switch provider {
			case "slack":
				execChannelUpgradeSQL(t, db, `INSERT INTO slack_task_context(task_id,slack_team_id,slack_channel_id,slack_thread_ts,slack_user_id)
					VALUES('old','T900','C10','100.001','U17'),('current','T900','C10','100.002','U17'),
					('former','T900','C10','100.003','U17'),('conflict','T900','C10','100.004','U17');
					INSERT INTO slack_task_provenance SELECT id,project_id,'T900','U17',CASE id WHEN 'conflict' THEN 'previous' ELSE author_user_id END FROM tasks WHERE id IN ('old','current','conflict')`)
			case "discord":
				execChannelUpgradeSQL(t, db, `INSERT INTO discord_task_context(task_id,discord_channel_id,discord_thread_id,discord_message_id,discord_user_id)
					VALUES('old','10','11','100','17'),('current','10','12','101','17'),
					('former','10','13','102','17'),('conflict','10','14','103','17');
					INSERT INTO discord_task_provenance SELECT id,project_id,'17',CASE id WHEN 'conflict' THEN 'previous' ELSE author_user_id END FROM tasks WHERE id IN ('old','current','conflict')`)
			case "telegram":
				execChannelUpgradeSQL(t, db, `INSERT INTO telegram_task_provenance SELECT id,17,CASE id WHEN 'conflict' THEN 'previous' ELSE author_user_id END FROM tasks WHERE id IN ('old','current','conflict')`)
			}
			c := channelUpgradeBot(provider)
			review, err := s.ImportBot(ctx, c, []byte("synthetic-sealed"), "")
			require.NoError(t, err)
			current, err := s.Origin(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}), "task", "current")
			require.NoError(t, err)
			require.Equal(t, c.ID, current.ConnectionID)
			require.Equal(t, models.BootstrapUserID, current.Principal)
			for _, id := range []string{"old", "former", "conflict"} {
				var bindings int
				require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_origins WHERE resource_id=?`, id).Scan(&bindings))
				if bindings != 0 {
					t.Errorf("task %s acquired a managed origin despite conflicting identity evidence", id)
				}
			}
			require.Equal(t, 3, review)
		})
	}
}

func TestChannelUpgradeSenderAssignments(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		for _, mode := range []string{"auth-on", "auth-off"} {
			for _, scenario := range []string{"selected", "ambiguous", "pending-review"} {
				t.Run(provider+"/"+mode+"/"+scenario, func(t *testing.T) {
					db := testutil.NewTestDB(t)
					ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
					s := NewChannelStore(db)
					s.SetEmailAuthOff(mode == "auth-off")
					c := channelUpgradeBot(provider)
					execChannelUpgradeSQL(t, db, `INSERT INTO projects(id,name) VALUES('other','Other')`)
					seedLegacyChannelSender(t, db, provider, scenario != "ambiguous")
					actor := models.BootstrapUserID
					if mode == "auth-off" || scenario == "pending-review" {
						actor = ""
						execChannelUpgradeSQL(t, db, `DELETE FROM slack_sender_identities; DELETE FROM discord_sender_identities`)
						execChannelUpgradeSQL(t, db, `UPDATE `+provider+`_authorized_users SET application_user_id='',mapping_review=?`, scenario == "pending-review")
					}
					review, err := s.ImportBot(ctx, c, []byte("fixture-sealed"), "")
					require.NoError(t, err)
					_, err = s.ImportBot(ctx, c, []byte("replacement"), "")
					require.NoError(t, err)
					var active, verified, policies int
					require.NoError(t, db.QueryRow(`SELECT (SELECT count(*) FROM channel_assignments WHERE active),
						(SELECT count(*) FROM channel_verified_members WHERE field='inbound.sender'),(SELECT count(*) FROM channel_permissions)`).Scan(&active, &verified, &policies))
					if scenario != "selected" {
						require.Zero(t, active, "unexpected grant, verified=%d policies=%d unresolved=%d", verified, policies, review)
						require.Zero(t, verified)
						require.Zero(t, policies)
						require.Equal(t, 1, review)
						return
					}
					require.Zero(t, review)
					require.Equal(t, 1, active)
					require.Equal(t, 1, verified)
					require.Equal(t, 1, policies)
					var runAs, sender string
					require.NoError(t, db.QueryRow(`SELECT run_as,native_id FROM channel_verified_members WHERE field='inbound.sender' AND project_id='default' AND connection_id=?`, c.ID).Scan(&runAs, &sender))
					require.Equal(t, actor, runAs)
					o, err := s.Resolve(ctx, "default", provider, "")
					require.NoError(t, err)
					require.Equal(t, c.ID, o.ConnectionID)
					o.Sender = sender
					principal, err := s.BotActor(ctx, o)
					require.NoError(t, err)
					require.Equal(t, models.BootstrapUserID, principal.UserID)
					if mode == "auth-off" {
						_, err = NewChannelStore(db).BotActor(ctx, o)
						require.Error(t, err, "enabling authentication must require a verified principal")
					}
				})
			}
		}
	}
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
	review, err := s.ImportBot(ctx, c, []byte("fixture-sealed"), "82")
	require.NoError(t, err)
	require.Zero(t, review)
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
	_, err = s.ImportBot(ctx, c, []byte("stale"), "82")
	require.NoError(t, err)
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
	_, err = s.ImportBot(ctx, c, []byte("stale"), "82")
	require.NoError(t, err)
	_, err = s.Resolve(owner, "default", c.Provider, "")
	require.Error(t, err)
	require.Error(t, s.Authorize(owner, queued))
	require.Error(t, s.Renew(ctx, c, "second"))
}
