package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration275ProviderReasoningEfforts(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "efforts.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 274))
	_, err := db.Exec(`INSERT INTO agent_configs(id,name,reasoning_effort,updated_at,provider_connection_id)
		VALUES ('a','Existing','high','2024-01-01','p');
		INSERT INTO provider_connections(id,name,config_id) VALUES ('p','Work','a')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 275))
	var effort, date string
	require.NoError(t, db.QueryRow(`SELECT a.reasoning_effort, date(a.updated_at) FROM agent_configs a
		JOIN provider_connections p ON p.config_id=a.id WHERE p.id='p'`).Scan(&effort, &date))
	require.Equal(t, "high", effort)
	require.Equal(t, "2024-01-01", date)
	_, err = db.Exec(`INSERT INTO agent_configs(id,name,reasoning_effort) VALUES ('b','Second','none'),('c','Third','minimal');
		UPDATE agent_configs SET reasoning_effort='medium' WHERE id='a'`)
	require.NoError(t, err)
	require.NoError(t, db.QueryRow(`SELECT date(updated_at) FROM agent_configs WHERE id='a'`).Scan(&date))
	require.NotEqual(t, "2024-01-01", date)
	require.NoError(t, goose.DownTo(db, ".", 274))
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM agent_configs WHERE (id='a' AND reasoning_effort='medium')
		OR (id IN ('b','c') AND reasoning_effort='')`).Scan(&count))
	require.Equal(t, 3, count)
	require.NoError(t, goose.UpTo(db, ".", 275))
}
