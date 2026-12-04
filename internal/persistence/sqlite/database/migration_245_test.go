package database

import (
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
)

func TestMigration245GroupsCredentialsAndPreservesModelIDs(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "providers.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 244))
	_, err := db.Exec(`INSERT INTO agent_configs(id,name,provider,model,api_key) VALUES ('personal-a','Personal A','openai','model-a','personal-key'),('personal-b','Personal B','openai','model-b','personal-key'),('work-a','Work A','openai','model-a','work-key')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 245))
	var a, b, work string
	require.NoError(t, db.QueryRow(`SELECT provider_connection_id FROM agent_configs WHERE id='personal-a'`).Scan(&a))
	require.NoError(t, db.QueryRow(`SELECT provider_connection_id FROM agent_configs WHERE id='personal-b'`).Scan(&b))
	require.NoError(t, db.QueryRow(`SELECT provider_connection_id FROM agent_configs WHERE id='work-a'`).Scan(&work))
	require.NotEmpty(t, a)
	require.Equal(t, a, b)
	require.NotEqual(t, a, work)
	require.NoError(t, goose.DownTo(db, ".", 244))
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM agent_configs WHERE id IN ('personal-a','personal-b','work-a')`).Scan(&count))
	require.Equal(t, 3, count)
}
