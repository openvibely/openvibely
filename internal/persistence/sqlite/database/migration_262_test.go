package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration262IndigoPreference(t *testing.T) {
	for _, saved := range []string{"openvibely-dark", "dark", "openvibely-layered", "openvibely-light", "openvibely-indigo", "tokyo-night", ""} {
		t.Run(saved, func(t *testing.T) {
			db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "theme.db"))
			goose.SetBaseFS(migrations.FS)
			require.NoError(t, goose.SetDialect("sqlite3"))
			require.NoError(t, goose.UpTo(db, ".", 261))
			if saved != "" {
				_, err := db.Exec(`INSERT INTO app_settings(key,value) VALUES('ui.theme',?)`, saved)
				require.NoError(t, err)
			}
			require.NoError(t, goose.UpTo(db, ".", 262))
			want := saved
			if saved == "openvibely-dark" || saved == "dark" || saved == "openvibely-layered" {
				want = "openvibely-indigo"
			}
			var got string
			require.NoError(t, db.QueryRow(`SELECT coalesce((SELECT value FROM app_settings WHERE key='ui.theme'),'')`).Scan(&got))
			require.Equal(t, want, got)
			// A later explicit Carbon selection must survive subsequent startups.
			_, err := db.Exec(`INSERT INTO app_settings(key,value) VALUES('ui.theme','openvibely-dark') ON CONFLICT(key) DO UPDATE SET value=excluded.value`)
			require.NoError(t, err)
			require.NoError(t, goose.UpTo(db, ".", 262))
			require.NoError(t, db.QueryRow(`SELECT value FROM app_settings WHERE key='ui.theme'`).Scan(&got))
			require.Equal(t, "openvibely-dark", got)
		})
	}
}
