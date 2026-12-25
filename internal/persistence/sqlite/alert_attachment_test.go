package sqlite

import (
	"context"
	"encoding/base64"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/pkg/attachment"
	"github.com/stretchr/testify/require"
)

func TestChannelReviewMediaLifecycle(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	proj := createThreadInputProject(t, context.Background(), db).ID
	s := NewChannelStore(db)
	root := t.TempDir()
	s.SetAlertUploads(root)
	c := channel.Connection{ID: "fixture", Provider: "x", Account: "123", Scope: "app", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, s.Save(ctx, c, 0))
	require.NoError(t, s.Assign(ctx, proj, c.ID, true, false, 0))
	o, err := s.Resolve(ctx, proj, c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	change := channel.Changes{Provider: "x"}
	snap, err := s.Permissions(ctx, proj, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	for k, v := range map[string]string{"actions.media": "ask", "actions.send": "allow", "outbound.account": "all"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: k, Op: "mode", Mode: v})
	}
	_, err = s.Permissions(ctx, proj, []channel.Changes{change}, true)
	require.NoError(t, err)
	data := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 1024*1024)...)
	encoded := base64.StdEncoding.EncodeToString(data)
	a := channel.Action{Origin: o, Operation: "media", Kind: "account", Target: "me", Body: "Launch", Media: []string{encoded}}
	for _, invalid := range []string{"invalid!!!", base64.StdEncoding.EncodeToString([]byte("<script>"))} {
		bad := a
		bad.Media = []string{invalid}
		err := s.Authorize(ctx, bad)
		require.Error(t, err)
		require.NotErrorIs(t, err, channel.ErrReview)
	}
	submit := func() (string, string) {
		t.Helper()
		require.ErrorIs(t, s.Authorize(ctx, a), channel.ErrReview)
		var id, payload, body string
		require.NoError(t, db.QueryRow(`SELECT r.alert_id,r.payload,a.body FROM channel_reviews r JOIN alerts a ON a.id=r.alert_id ORDER BY r.rowid DESC LIMIT 1`).Scan(&id, &payload, &body))
		for _, text := range []string{payload, body} {
			require.Less(t, len(text), 2048)
			require.Contains(t, text, attachment.ReviewDigest(data))
			require.NotContains(t, text, encoded[:100])
		}
		path := filepath.Join(attachment.AlertDir(root, id), "media.png")
		require.FileExists(t, path)
		return id, path
	}
	_, err = db.Exec(`CREATE TRIGGER fail_attachment BEFORE INSERT ON alert_attachments BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	require.NoError(t, err)
	require.Error(t, s.Authorize(ctx, a))
	entries, err := os.ReadDir(filepath.Join(root, "alerts"))
	require.NoError(t, err)
	require.Empty(t, entries)
	_, err = db.Exec(`DROP TRIGGER fail_attachment`)
	require.NoError(t, err)
	id, path := submit()
	s = NewChannelStore(db)
	s.SetAlertUploads(root)
	require.NoError(t, s.SweepAlertUploads(ctx))
	require.FileExists(t, path)
	altered := append([]byte(nil), data...)
	altered[100] = 1
	require.NoError(t, os.WriteFile(path, altered, 0600))
	_, _, err = s.Review(ctx, proj, id, "approved")
	require.ErrorIs(t, err, channel.ErrConflict)
	_, _, err = s.Review(ctx, proj, id, "rejected")
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Dir(path))
	for _, result := range []channel.Result{{OK: true}, {Blocked: true}, {}} {
		id, path = submit()
		review, _, err := s.Review(ctx, proj, id, "approved")
		require.NoError(t, err)
		require.Equal(t, data, review.ReviewedMedia)
		dispatch := persistence.WithChannelReview(ctx, id)
		bad := review.Action
		bad.ReviewedMedia = altered
		require.Error(t, s.Authorize(dispatch, bad))
		require.NoError(t, s.Authorize(dispatch, review.Action))
		require.NoError(t, s.XCheck(dispatch, review.Action))
		require.Error(t, s.Authorize(dispatch, review.Action))
		require.NoError(t, s.FinishReview(ctx, id, result))
		if result.OK || result.Blocked {
			require.NoDirExists(t, filepath.Dir(path))
		} else {
			require.NoError(t, s.SweepAlertUploads(ctx))
			require.FileExists(t, path)
		}
	}
	// Pending X media remains available for review after restart and cleanup.
	id, path = submit()
	var expires int64
	var message string
	require.NoError(t, db.QueryRow(`SELECT expires,message FROM channel_reviews JOIN alerts ON id=alert_id WHERE id=?`, id).Scan(&expires, &message))
	require.Equal(t, int64(math.MaxInt64), expires)
	require.NotContains(t, message, "24 hours")
	_, err = db.Exec(`UPDATE alerts SET created_at=datetime('now','-2 days') WHERE id=?`, id)
	require.NoError(t, err)
	s = NewChannelStore(db)
	s.SetAlertUploads(root)
	require.NoError(t, s.SweepAlertUploads(ctx))
	require.FileExists(t, path)
	review, _, err := s.Review(ctx, proj, id, "approved")
	require.NoError(t, err)
	require.Equal(t, data, review.ReviewedMedia)
	_, err = db.Exec(`UPDATE alerts SET decided_at=datetime('now','-2 days') WHERE id=?`, id)
	require.NoError(t, err)
	require.NoError(t, s.SweepAlertUploads(ctx))
	require.NoFileExists(t, path)
	// Legacy approvals retain their original deadline.
	id, path = submit()
	_, err = db.Exec(`DROP TRIGGER immutable_channel_review; UPDATE channel_reviews SET expires=unixepoch()-1`)
	require.NoError(t, err)
	_, _, err = s.Review(ctx, proj, id, "approved")
	require.Error(t, err)
	require.NoError(t, s.SweepAlertUploads(ctx))
	require.NoFileExists(t, path)
	entries, err = os.ReadDir(filepath.Join(root, "alerts"))
	require.NoError(t, err)
	require.Empty(t, entries)
	id, path = submit()
	_, err = db.Exec(`DELETE FROM alerts WHERE id=?`, id)
	require.NoError(t, err)
	require.NoError(t, s.SweepAlertUploads(ctx))
	require.NoFileExists(t, path)
}
