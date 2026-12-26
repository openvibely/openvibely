package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration272ResourceOwnership(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "resources.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 271))
	_, err := db.Exec(`INSERT INTO user_github_connections(user_id,pat) VALUES('local-owner','legacy');
		INSERT INTO tasks(id,title,project_id,category) VALUES('old','old','__all_projects__','chat');
		INSERT INTO insight_reports (project_id, report_date, summary) VALUES ('__all_projects__','2026-10-29','legacy report');
		INSERT INTO insights (project_id, type, title) VALUES ('__all_projects__','bug_pattern','legacy insight')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 272))
	var owner, token string
	require.NoError(t, db.QueryRow(`SELECT chat_org_id,pat FROM tasks JOIN organization_github_connections ON chat_org_id=org_id WHERE tasks.id='old'`).Scan(&owner, &token))
	require.Equal(t, "default", owner)
	require.Equal(t, "legacy", token)
	var summary, title string
	require.NoError(t, db.QueryRow(`SELECT org_id, summary FROM insight_reports`).Scan(&owner, &summary))
	require.Equal(t, "default", owner)
	require.Equal(t, "legacy report", summary)
	require.NoError(t, db.QueryRow(`SELECT org_id, title FROM insights`).Scan(&owner, &title))
	require.Equal(t, "default", owner)
	require.Equal(t, "legacy insight", title)
	require.NoError(t, goose.DownTo(db, ".", 271))
	require.NoError(t, db.QueryRow(`SELECT pat FROM user_github_connections WHERE user_id='local-owner'`).Scan(&token))
	require.Equal(t, "legacy", token)
	require.NoError(t, goose.UpTo(db, ".", 272))
	_, err = db.Exec(`UPDATE tasks SET chat_org_id='missing' WHERE id='old'`)
	require.ErrorContains(t, err, "FOREIGN KEY")
	_, err = db.Exec(`INSERT INTO organizations(id,name) VALUES('second','Second'); UPDATE tasks SET chat_org_id='second' WHERE id='old'`)
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM organizations WHERE id='second'`)
	require.ErrorContains(t, err, "FOREIGN KEY")
	require.Error(t, goose.DownTo(db, ".", 271))
	require.NoError(t, db.QueryRow(`SELECT chat_org_id FROM tasks WHERE id='old'`).Scan(&owner))
	require.Equal(t, "second", owner)
	_, err = db.Exec(`UPDATE tasks SET chat_org_id='default' WHERE id='old';
		INSERT INTO insight_reports (project_id, report_date, org_id, scope_project_ids) VALUES ('__all_projects__','2026-10-30','second','[]')`)
	require.NoError(t, err)
	require.ErrorContains(t, goose.DownTo(db, ".", 271), "CHECK constraint failed")
	_, err = db.Exec(`DELETE FROM insight_reports WHERE org_id='second'`)
	require.NoError(t, err)
	require.NoError(t, goose.DownTo(db, ".", 271))
}

func TestMigration272WorkspacePreferencesBlockDowngrade(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "preferences.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 272))
	_, err := db.Exec(`INSERT INTO organizations(id,name) VALUES('second','Second');
		INSERT INTO user_preferences(user_id,key,value) VALUES('local-owner','ui.workspace_tabs','[]')`)
	require.NoError(t, err)
	for _, key := range []string{"ui.workspace_tabs", "ui.pinned_project_ids", "ui.selected_project_id", "ui.project_locations"} {
		pref := "workspace:second:" + key
		_, err = db.Exec(`INSERT INTO user_preferences(user_id,key,value) VALUES('local-owner',?,'saved')`, pref)
		require.NoError(t, err)
		require.ErrorContains(t, goose.DownTo(db, ".", 271), "CHECK constraint failed")
		version, err := goose.GetDBVersion(db)
		require.NoError(t, err)
		require.EqualValues(t, 272, version)
		var value string
		require.NoError(t, db.QueryRow(`SELECT value FROM user_preferences WHERE key=?`, pref).Scan(&value))
		require.Equal(t, "saved", value)
		_, err = db.Exec(`DELETE FROM user_preferences WHERE key=?`, pref)
		require.NoError(t, err)
	}
	require.NoError(t, goose.DownTo(db, ".", 271))
}

func TestMigration272OrganizationReferences(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "references.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 272))
	for _, table := range []string{"tasks", "thread_inputs", "project_audit_events", "agents", "agent_configs", "provider_connections", "oauth_connections", "channel_connections", "organization_settings", "organization_github_connections", "insight_reports", "insights"} {
		column := "org_id"
		if table == "tasks" || table == "thread_inputs" {
			column = "chat_org_id"
		}
		var action string
		require.NoError(t, db.QueryRow(`SELECT on_delete FROM pragma_foreign_key_list(?) WHERE "table"='organizations' AND "from"=? AND "to"='id'`, table, column).Scan(&action), table)
		require.Equal(t, "RESTRICT", action, table)
	}
}
