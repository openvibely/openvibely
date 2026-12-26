package database

import (
	"path/filepath"
	"testing"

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
