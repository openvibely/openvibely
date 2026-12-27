package sqlite

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/pkg/attachment"
	"github.com/stretchr/testify/require"
)

func TestAttachmentRepo_CleanupOrphanedFiles_PreservesPendingAlertMedia(t *testing.T) {
	ctx := persistence.WithServerMaintenance(t.Context())
	db := testutil.NewTestDB(t)
	root := t.TempDir()
	store := NewChannelStore(db)
	store.SetAlertUploads(root)
	id := persistence.NewID()
	_, err := db.ExecContext(ctx, `INSERT INTO alerts(id, project_id, title, decision_state) VALUES (?, 'default', 'Review', 'pending')`, id)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO channel_reviews(alert_id, payload, revision, expires) VALUES (?, '{}', 1, unixepoch()+3600)`, id)
	require.NoError(t, err)
	media := attachment.Prepared{FileName: "media.png", MediaType: "image/png", Data: []byte("pending review")}
	require.NoError(t, store.saveAlertFile(ctx, db, id, media))

	// Only the top-level alerts directory belongs to the review sweep.
	orphan := filepath.Join(root, "task", "alerts", media.FileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(orphan), 0700))
	require.NoError(t, os.WriteFile(orphan, media.Data, 0600))

	removed, err := NewAttachmentRepo(db).CleanupOrphanedFiles(ctx, root)
	require.NoError(t, err)
	require.NoFileExists(t, orphan)
	require.Equal(t, 1, removed)
	require.NoError(t, store.SweepAlertUploads(ctx))
	action := channel.Action{Operation: "media", Media: []string{attachment.ReviewDigest(media.Data)}}
	require.NoError(t, store.restoreAlertFile(ctx, db, id, &action))
	require.Equal(t, media.Data, action.ReviewedMedia)
}
