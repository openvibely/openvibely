package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration278GitHubChannels(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "accounts.db"))
	require.NoError(t, goose.UpTo(db, ".", 277))
	_, err := db.Exec(`INSERT OR REPLACE INTO organization_github_connections(org_id,user_id,pat,login) VALUES('default','local-owner','token-secret','alice');
 INSERT OR REPLACE INTO app_settings(key,value) VALUES ('github_app_id','7'),('github_app_slug','example'),('github_app_installation_id','12'),('github_app_private_key','key-secret'),('github_api_endpoint','https://git.example.org/api/v3')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 278))
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM github_channel_credentials k JOIN channel_connections c ON c.id=k.connection_id WHERE k.secret='' AND c.config NOT LIKE '%secret%' AND ((k.original_pat AND c.scope='github.com') OR (k.original_app AND c.scope='git.example.org' AND c.account='app:12'))`).Scan(&count))
	require.Equal(t, 2, count)
	require.NoError(t, goose.DownTo(db, ".", 277))
	var token, key string
	require.NoError(t, db.QueryRow(`SELECT pat,(SELECT value FROM app_settings WHERE key='github_app_private_key') FROM organization_github_connections WHERE org_id='default' AND user_id='local-owner'`).Scan(&token, &key))
	require.Equal(t, "token-secret", token)
	require.Equal(t, "key-secret", key)
}
