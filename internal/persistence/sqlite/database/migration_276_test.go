package database

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestChannelUpgrade276(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "fixture.db"))
	require.NoError(t, goose.UpTo(db, ".", 262))
	_, err := db.Exec(`INSERT OR REPLACE INTO app_settings(key,value) VALUES('email_address','a@example.org'),('email_password','fixture'); INSERT INTO user_github_connections(user_id,pat,login) VALUES('local-owner','fixture','alice'); INSERT INTO webhook_endpoints(id,project_id,name,path_token,enabled,secret,default_priority,run_as_user_id) VALUES('w','default','old','fixture',0,'secret',3,'local-owner')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 275))
	_, err = db.Exec(`INSERT INTO webhook_endpoints(id,project_id,name,path_token,enabled) VALUES ('new','default','new','fixture2',1)`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 276))
		for query, want := range map[string]string{
			`SELECT pat||login FROM organization_github_connections WHERE user_id='local-owner'`:                       `fixturealice`,
			`SELECT value FROM app_settings WHERE key='email_password'`:                                                `fixture`,
			`SELECT path_token||enabled||secret||default_priority||run_as_user_id FROM webhook_endpoints WHERE id='w'`: `fixture0secret3local-owner`,
			`SELECT enabled||legacy||owner_id FROM channel_connections WHERE id='legacy:webhook:w'`:                    `00w`,
			`SELECT enabled||legacy||owner_id FROM channel_connections WHERE id='legacy:webhook:new'`:                  `10new`,
			`SELECT count(*) FROM channel_assignments WHERE provider='webhook' AND project_id='default'`:               `2`,
			`SELECT count(*) FROM pragma_foreign_key_check`:                                                            `0`} {
			var got string
			require.NoError(t, db.QueryRow(query).Scan(&got), query)
			require.Equal(t, want, got, query)
		}
	}
}

func TestMigration276PersonalGitHubOrganizations(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "accounts.db"))
	require.NoError(t, goose.UpTo(db, ".", 275))
	_, err := db.Exec(`INSERT INTO organizations(id,name) VALUES('second','Second')`)
	require.NoError(t, err)
	add := func(id, org, provider, kind, account string) error {
		owner, ref := org, "fixture:app"
		if kind == "user" {
			owner, ref = "local-owner", "fixture:personal"
		} else if provider == "email" {
			ref = "channel_mailboxes"
		}
		_, err := db.Exec(`INSERT INTO channel_connections(id,org_id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled)
			VALUES(?,?,?,?,?,'github.com',?,?,?,1)`, id, org, provider, kind, owner, account, account, ref)
		return err
	}
	const personal = "pat:local-owner:alice"
	require.NoError(t, add("first", "default", "github", "user", personal))
	require.NoError(t, goose.UpTo(db, ".", 276))
	require.NoError(t, add("other", "second", "github", "user", personal))
	require.ErrorContains(t, add("duplicate", "default", "github", "user", personal), "UNIQUE")
	for _, provider := range []string{"github", "email"} {
		require.NoError(t, add(provider, "default", provider, "organization", "shared"))
		require.ErrorContains(t, add(provider+"-other", "second", provider, "organization", "shared"), "UNIQUE")
	}
	// Restoring global uniqueness must fail safely while both accounts are enabled.
	require.ErrorContains(t, goose.DownTo(db, ".", 275), "UNIQUE")
	// The failed downgrade must also roll back the preceding table drops.
	var tables int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('github_channel_credentials','github_channel_defaults')`).Scan(&tables))
	require.Equal(t, 2, tables)
	_, err = db.Exec(`UPDATE channel_connections SET enabled=0 WHERE id='other'`)
	require.NoError(t, err)
	require.NoError(t, goose.DownTo(db, ".", 275))
	_, err = db.Exec(`UPDATE channel_connections SET enabled=1 WHERE id='other'`)
	require.ErrorContains(t, err, "UNIQUE")
}

func TestMigration276GitHubChannels(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "accounts.db"))
	require.NoError(t, goose.UpTo(db, ".", 275))
	_, err := db.Exec(`INSERT OR REPLACE INTO organization_github_connections(org_id,user_id,pat,login) VALUES('default','local-owner','token-secret','alice');
 INSERT OR REPLACE INTO app_settings(key,value) VALUES ('github_app_id','7'),('github_app_slug','example'),('github_app_installation_id','12'),('github_app_private_key','key-secret'),('github_api_endpoint','https://git.example.org/api/v3')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 276))
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM github_channel_credentials k JOIN channel_connections c ON c.id=k.connection_id WHERE k.secret='' AND c.config NOT LIKE '%secret%' AND ((k.original_pat AND c.scope='github.com') OR (k.original_app AND c.scope='git.example.org' AND c.account='app:12'))`).Scan(&count))
	require.Equal(t, 2, count)
	require.NoError(t, goose.DownTo(db, ".", 275))
	var token, key string
	require.NoError(t, db.QueryRow(`SELECT pat,(SELECT value FROM app_settings WHERE key='github_app_private_key') FROM organization_github_connections WHERE org_id='default' AND user_id='local-owner'`).Scan(&token, &key))
	require.Equal(t, "token-secret", token)
	require.Equal(t, "key-secret", key)
}

func TestMigration276EmailSenderAccess(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "mail.db"))
	require.NoError(t, goose.UpTo(db, ".", 275))
	_, err := db.Exec(`INSERT INTO email_authorized_senders(email_address) VALUES('One@example.org'),('two@example.org');
 INSERT INTO channel_permissions VALUES('default','email',3,'{
 "":{"inbound.sender":{"mode":"all","members":[{"id":"one@example.org"},{"id":"revoked@example.org"}]},"actions.send":{"mode":"ask"}},
 "limited":{"inbound.sender":{"mode":"list","members":null}},
 "off":{"inbound.sender":{"mode":"off","members":[]}},
 "custom":{"inbound.sender":{"mode":"","members":[{"id":"revoked@example.org"}]}}
 }')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 276))
	var raw string
	require.NoError(t, db.QueryRow(`SELECT rules FROM channel_permissions WHERE provider='email' AND project_id='default' AND revision=4`).Scan(&raw))
	var d channel.Document
	require.NoError(t, json.Unmarshal([]byte(raw), &d))
	all := []channel.Member{{ID: "one@example.org"}, {ID: "two@example.org"}}
	for _, id := range []string{"", "inherited", "custom", "limited", "off"} {
		v := d.Resolve(id, "inbound.sender", channel.Fields("email")["inbound.sender"])
		if id == "off" {
			require.Equal(t, "off", v.Mode)
			continue
		}
		require.Equal(t, "list", v.Mode)
		if id == "limited" {
			require.Equal(t, all[:1], v.Members)
		} else {
			require.Equal(t, all, v.Members)
		}
		require.Equal(t, id == "inherited" || id == "custom", v.InheritsMode)
	}
	require.Equal(t, "ask", d[""]["actions.send"].Mode)
}

func TestMigration276ProjectReceipts(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "events.db"))
	require.NoError(t, goose.UpTo(db, ".", 275))
	_, err := db.Exec(`INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id) VALUES('bot','x','organization','default','x','42','test','fixture',1,'default');
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','bot','x');
 INSERT INTO channel_receipts VALUES('bot','mention','1','default','task');
 INSERT INTO x_mention_inbox(connection_id,event_id,project_id,assignment,expires,sealed) VALUES('bot','2','default',1,0,X'1234');`)
	require.NoError(t, err)
	for _, v := range []int64{276, 275, 276} {
		if v == 275 {
			require.NoError(t, goose.DownTo(db, ".", v))
		} else {
			require.NoError(t, goose.UpTo(db, ".", v))
		}
		var data string
		require.NoError(t, db.QueryRow(`SELECT work_id||hex(sealed) FROM channel_receipts JOIN x_mention_inbox USING(connection_id,project_id) WHERE channel_receipts.event_id='1' AND x_mention_inbox.event_id='2'`).Scan(&data))
		require.Equal(t, "task1234", data)
	}
	_, err = db.Exec(`INSERT INTO channel_receipts VALUES('bot','mention','2','other','task2')`)
	require.NoError(t, err)
	var n int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM x_mention_inbox`).Scan(&n))
	require.Equal(t, 1, n)
	_, err = db.Exec(`INSERT INTO channel_receipts VALUES('bot','mention','2','default','task3')`)
	require.NoError(t, err)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM x_mention_inbox`).Scan(&n))
	require.Zero(t, n)
	require.Error(t, goose.DownTo(db, ".", 275))
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_receipts`).Scan(&n))
	require.Equal(t, 3, n)
}
