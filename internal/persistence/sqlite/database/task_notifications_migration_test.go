package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration267PersonalReadBackfillAndRoundTrip(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "notifications.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 266))
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('alice','alice'),('bob','bob'); INSERT INTO alerts(id,project_id,type,severity,title,is_read) VALUES('old-read','default','custom','info','Read',1),('old-unread','default','custom','info','Unread',0)`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 267))
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM alert_reads WHERE alert_id='old-read' AND user_id IN ('alice','bob')`).Scan(&count))
	require.Equal(t, 2, count)
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM alert_reads WHERE alert_id='old-unread'`).Scan(&count))
	require.Zero(t, count)
	_, err = db.Exec(`INSERT INTO users(id,username) VALUES('new','new')`)
	require.NoError(t, err)
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM alert_reads WHERE user_id='new'`).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, goose.DownTo(db, ".", 266))
	require.NoError(t, goose.UpTo(db, ".", 267))
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM alerts WHERE id IN ('old-read','old-unread')`).Scan(&count))
	require.Equal(t, 2, count)
	rows, err := db.Query(`PRAGMA foreign_key_check`)
	require.NoError(t, err)
	defer rows.Close()
	require.False(t, rows.Next())
	require.NoError(t, rows.Err())
}

func TestMigration268FollowsExistingAccessibleCreatorsOnly(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "creator.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 267))
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('alice','alice'),('bob','bob');
 INSERT INTO org_memberships VALUES('default','alice','member'),('default','bob','member');
 INSERT INTO project_members VALUES('default','alice','editor');
 INSERT INTO tasks(id,project_id,title,author_user_id) VALUES('a','default','Existing','alice'),('b','default','No access','bob'),('c','default','Unknown','');
 INSERT INTO task_subscriptions VALUES('a','local-owner');`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 268))
	var got string
	require.NoError(t, db.QueryRow(`SELECT group_concat(pair) FROM (SELECT task_id||':'||user_id pair FROM task_subscriptions ORDER BY pair)`).Scan(&got))
	require.Equal(t, "a:alice,a:local-owner", got)
	require.NoError(t, goose.DownTo(db, ".", 267))
	require.NoError(t, goose.UpTo(db, ".", 268))
}

func TestMigration269SkipEmptyTaskNotifications(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "empty-audience.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 268))
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title) VALUES('unfollowed','default','No followers')`)
	require.NoError(t, err)
	check := func(want int64) {
		t.Helper()
		result, err := db.Exec(`INSERT INTO alerts(project_id,task_id,type,severity,title,source) VALUES('default','unfollowed','custom','info','Follow-up','task_execution')`)
		require.NoError(t, err)
		rows, err := result.RowsAffected()
		require.NoError(t, err)
		require.Equal(t, want, rows)
	}
	check(1)
	require.NoError(t, goose.UpTo(db, ".", 269))
	check(0)
	require.NoError(t, goose.DownTo(db, ".", 268))
	check(1)
}
