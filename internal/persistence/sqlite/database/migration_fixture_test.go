package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

// Keep only a few common starting points. Each test still migrates its own
// file to its exact predecessor before inserting scenario-specific rows.
var migrationSnapshots = struct {
	sync.Mutex
	files map[int64][]byte
}{files: make(map[int64][]byte)}

func migrationSnapshot(t *testing.T, version int64) []byte {
	t.Helper()
	migrationSnapshots.Lock()
	defer migrationSnapshots.Unlock()
	if data, ok := migrationSnapshots.files[version]; ok {
		return data
	}
	path := filepath.Join(t.TempDir(), "baseline.db")
	db := openMigrationTestDB(t, path)
	require.NoError(t, goose.UpTo(db, ".", version))
	// Close the last connection to checkpoint the WAL before reading the file.
	require.NoError(t, db.Close())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	migrationSnapshots.files[version] = data
	return data
}

func openMigrationFixture(t *testing.T, version int64, path string) *sql.DB {
	t.Helper()
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, os.WriteFile(path, migrationSnapshot(t, version), 0600))
	db := openMigrationTestDB(t, path)
	got, err := goose.GetDBVersion(db)
	require.NoError(t, err)
	require.Equal(t, version, got)
	return db
}

func TestMigrationFixtureIsolation(t *testing.T) {
	first := openMigrationFixture(t, 100, filepath.Join(t.TempDir(), "first.db"))
	_, err := first.Exec("CREATE TABLE fixture_marker (n INTEGER)")
	require.NoError(t, err)
	require.NoError(t, first.Close())

	next := openMigrationFixture(t, 100, filepath.Join(t.TempDir(), "next.db"))
	var count int
	require.NoError(t, next.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name='fixture_marker'").Scan(&count))
	require.Zero(t, count)
	require.NoError(t, next.QueryRow("PRAGMA foreign_keys").Scan(&count))
	require.Equal(t, 1, count)
}
