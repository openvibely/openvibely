package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration242DispatchOrderIndexRoundTrip(t *testing.T) {
	db := openMigrationFixture(t, 200, filepath.Join(t.TempDir(), "dispatch-order.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 241))
	assertIndex := func(name string, want int) {
		t.Helper()
		var count int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&count))
		require.Equal(t, want, count)
	}
	for i := 0; i < 2; i++ {
		require.NoError(t, goose.UpTo(db, ".", 242))
		assertIndex("idx_automation_dispatch_order", 1)
		assertIndex("idx_automation_dispatch_pending", 1)
		require.NoError(t, goose.DownTo(db, ".", 241))
		assertIndex("idx_automation_dispatch_order", 0)
		assertIndex("idx_automation_dispatch_pending", 1)
	}
}
