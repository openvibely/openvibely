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

func TestMigration279EmailSenderAccess(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "mail.db"))
	require.NoError(t, goose.UpTo(db, ".", 278))
	_, err := db.Exec(`INSERT INTO email_authorized_senders(email_address) VALUES('One@example.org'),('two@example.org');
 INSERT INTO channel_permissions VALUES('default','email',3,'{
 "":{"inbound.sender":{"mode":"all","members":[{"id":"one@example.org"},{"id":"revoked@example.org"}]},"actions.send":{"mode":"ask"}},
 "limited":{"inbound.sender":{"mode":"list","members":null}},
 "off":{"inbound.sender":{"mode":"off","members":[]}},
 "custom":{"inbound.sender":{"mode":"","members":[{"id":"revoked@example.org"}]}}
 }')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 279))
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
