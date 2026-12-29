package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestChannelInboundUpgrade280(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "inbound.db"))
	require.NoError(t, goose.UpTo(db, ".", 279))
	const origin = `[{"Project":"default","Provider":"telegram","ConnectionID":"bot","Account":"42","Scope":"telegram","TargetKind":"chat","Sender":"71","Principal":"local-owner","Conversation":"-123","Parent":"5","AdmissionTarget":"-123:5","Assignment":1,"Revision":1}]`
	const payload = `{"Message":{"from":{"id":71},"chat":{"id":-123,"type":"supergroup"},"text":"hello"},"Topic":5}`
	_, err := db.Exec(`INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled) VALUES('bot','telegram','organization','default','telegram','42','bot','channel_bots',1);
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','bot','telegram');
 INSERT INTO channel_runtime(connection_id,checkpoint) VALUES('bot','11');`)
	require.NoError(t, err)
	for id, admission := range map[string]string{"11": origin, "9": origin, "10": "[]", "8": "malformed"} {
		_, err = db.Exec(`INSERT INTO channel_bot_events VALUES('bot',?,?)`, id, []byte(admission))
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO telegram_retries VALUES('bot',?,'default',?,'model selection failed',6,123456)`, id, []byte(payload))
		require.NoError(t, err)
	}
	_, err = db.Exec(`INSERT INTO channel_receipts VALUES('bot','message','9','default','accepted')`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 280))
		for query, want := range map[string]string{
			`SELECT count(*) FROM channel_inbound_events`:                                         "4",
			`SELECT count(*) FROM telegram_retries`:                                               "0",
			`SELECT checkpoint FROM channel_runtime WHERE connection_id='bot'`:                    "11",
			`SELECT count(*) FROM channel_inbound_events WHERE status='failed' AND NOT retryable`: "2",
			`SELECT status FROM channel_inbound_events WHERE event_id='9'`:                        "accepted",
			`SELECT payload FROM channel_inbound_events WHERE connection_id='bot' AND project_id='default' AND event_id='11' AND thread='5' AND status='pending' AND attempts=6 AND due=123456 AND reason='model selection failed' AND origin->>'Principal'='local-owner'`: payload,
		} {
			var got string
			require.NoError(t, db.QueryRow(query).Scan(&got), query)
			require.Equal(t, want, got, query)
		}
		require.NoError(t, goose.DownTo(db, ".", 279))
	}

	// The old poller may commit a receipt before its checkpoint is persisted.
	// Re-upgrade must fence the backup copy too, even without a legacy retry.
	_, err = db.Exec(`INSERT INTO channel_receipts VALUES('bot','message','11','default','work'); DELETE FROM telegram_retries WHERE event_id='11'`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 280))
	var completed int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_inbound_events WHERE event_id='11' AND status='accepted' AND payload IS NULL`).Scan(&completed))
	require.Equal(t, 1, completed)
}

func TestSlackInboundOrderUpgrade280(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "slack.db"))
	require.NoError(t, goose.UpTo(db, ".", 280))
	_, err := db.Exec(`INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled)
 VALUES('bot','slack','organization','default','T1','U9','bot','channel_bots',1);
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','bot','slack');
 INSERT INTO channel_bot_events VALUES('bot','T1|C1|10.01|U1','[]'),('bot','T1|C1|11.01|U1','[]');
 INSERT INTO channel_inbound_events(connection_id,event_id,project_id,origin,conversation,thread,attempts,due)
 SELECT connection_id,event_id,'default','{"Provider":"slack","Scope":"T1","Sender":"U1"}','C1','10.01',3,456 FROM channel_bot_events;`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 280))
		for id, want := range map[string]int{"T1|C1|10.01|U1": 1, "T1|C1|11.01|U1": 0} {
			var root int
			require.NoError(t, db.QueryRow(`SELECT slack_root FROM channel_inbound_events WHERE event_id=? AND thread='10.01' AND attempts=3 AND due=456`, id).Scan(&root))
			require.Equal(t, want, root)
		}
		require.NoError(t, goose.DownTo(db, ".", 279))
	}
}
