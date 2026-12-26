package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration277PersonalGitHubOrganizations(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "accounts.db"))
	require.NoError(t, goose.UpTo(db, ".", 276))
	_, err := db.Exec(`INSERT INTO organizations(id,name) VALUES('second','Second')`)
	require.NoError(t, err)
	add := func(id, org, provider, kind, account string) error {
		owner, ref := org, "native:app"
		if kind == "user" {
			owner, ref = "local-owner", "native:personal"
		} else if provider == "email" {
			ref = "channel_mailboxes"
		}
		_, err := db.Exec(`INSERT INTO channel_connections(id,org_id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled)
			VALUES(?,?,?,?,?,'github.com',?,?,?,1)`, id, org, provider, kind, owner, account, account, ref)
		return err
	}
	const personal = "pat:local-owner:alice"
	require.NoError(t, add("first", "default", "github", "user", personal))
	require.NoError(t, goose.UpTo(db, ".", 277))
	require.NoError(t, add("other", "second", "github", "user", personal))
	require.ErrorContains(t, add("duplicate", "default", "github", "user", personal), "UNIQUE")
	for _, provider := range []string{"github", "email"} {
		require.NoError(t, add(provider, "default", provider, "organization", "shared"))
		require.ErrorContains(t, add(provider+"-other", "second", provider, "organization", "shared"), "UNIQUE")
	}
	// Restoring global uniqueness must fail safely while both accounts are enabled.
	require.ErrorContains(t, goose.DownTo(db, ".", 276), "UNIQUE")
	_, err = db.Exec(`UPDATE channel_connections SET enabled=0 WHERE id='other'`)
	require.NoError(t, err)
	require.NoError(t, goose.DownTo(db, ".", 276))
	_, err = db.Exec(`UPDATE channel_connections SET enabled=1 WHERE id='other'`)
	require.ErrorContains(t, err, "UNIQUE")
}
