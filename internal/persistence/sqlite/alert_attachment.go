package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/pkg/attachment"
)

func (s *ChannelStore) SetAlertUploads(root string) { s.uploads = root }

// The alert ID selects the directory. No path from a caller or review payload
// is ever used to select a local file.
func (s *ChannelStore) saveAlertFile(ctx context.Context, q sqlExecutor, id string, m attachment.Prepared) error {
	dir := attachment.AlertDir(s.uploads, id)
	if dir == "" {
		return channel.ErrUnavailable
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, m.FileName), m.Data, 0600); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO alert_attachments(alert_id,file_name,media_type,file_size,digest) VALUES(?,?,?,?,?)`, id, m.FileName, m.MediaType, len(m.Data), attachment.ReviewDigest(m.Data))
	return err
}

// Only ever send the bytes that passed verification. Do not reopen the path
// after approval, even if the runtime waits for a rate limit before dispatch.
func (s *ChannelStore) restoreAlertFile(ctx context.Context, q sqlExecutor, id string, a *channel.Action) error {
	if a.Operation != "media" || len(a.Media) != 1 || !strings.HasPrefix(a.Media[0], "sha256:") {
		return nil
	}
	var name string
	var size int64
	dir := attachment.AlertDir(s.uploads, id)
	err := q.QueryRowContext(ctx, `SELECT file_name,file_size FROM alert_attachments WHERE alert_id=? AND digest=?`, id, a.Media[0]).Scan(&name, &size)
	if err != nil || dir == "" || !filepath.IsLocal(name) || size < 1 || size > attachment.MaxReviewBytes {
		return channel.ErrConflict
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return channel.ErrConflict
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil || int64(len(data)) != size || attachment.ReviewDigest(data) != a.Media[0] {
		return channel.ErrConflict
	}
	a.ReviewedMedia = data
	return nil
}

// Populate only the scoped detail response, never the list or a local path.
func (r *AlertRepo) loadAlertFile(ctx context.Context, a *models.Alert) error {
	p, _ := models.PrincipalFromContext(ctx)
	if !canChannelAct(ctx, r.db, a.ProjectID, p.UserID, true) {
		return nil
	}
	var m models.AlertAttachment
	var raw, digest string
	err := r.db.QueryRowContext(ctx, `SELECT f.file_name,f.media_type,f.file_size,f.digest,r.payload FROM alert_attachments f JOIN channel_reviews r USING(alert_id) WHERE f.alert_id=? AND r.outcome='pending' AND r.expires>unixepoch()`, a.ID).Scan(&m.FileName, &m.MediaType, &m.FileSize, &digest, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var review persistence.ReviewedAction
	if json.Unmarshal([]byte(raw), &review) != nil || review.Origin.Project != a.ProjectID || len(review.Media) != 1 || review.Media[0] != digest || reviewBody(review.Action) != a.Body {
		return channel.ErrConflict
	}
	m.Text = review.Body
	m.Destination = review.Origin.Provider + " · " + review.Origin.Account
	var handle string
	if review.Origin.Provider == "x" && r.db.QueryRowContext(ctx, `SELECT display_name FROM channel_connections WHERE id=? AND account=?`, review.Origin.ConnectionID, review.Origin.Account).Scan(&handle) == nil && handle != "" {
		m.Destination = "X · @" + handle + " (" + review.Origin.Account + ")"
	}
	a.Attachment = &m
	return nil
}

// Cleanup is after commit. An unlink error must not report a successful send
// as failed or change the review decision.
func (s *ChannelStore) releaseAlertFile(ctx context.Context, id string) {
	if err := s.cleanAlertFile(context.WithoutCancel(ctx), id); err != nil {
		applog.Infof("[alerts] attachment cleanup deferred for %s: %v", id, err)
	}
}

// Delete metadata before unlinking. A crash or failed unlink is recovered by
// the next sweep, including directories left by deleted alerts and rollbacks.
func (s *ChannelStore) cleanAlertFile(ctx context.Context, id string) error {
	dir := attachment.AlertDir(s.uploads, id)
	if dir == "" {
		return nil
	}
	var keep bool
	err := withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_reviews r JOIN alert_attachments f USING(alert_id)
 JOIN alerts a ON a.id=r.alert_id WHERE r.alert_id=? AND expires>unixepoch() AND
 (outcome='pending' OR (outcome IN ('approved','unknown') AND unixepoch(a.decided_at)>unixepoch()-86400)))`, id).Scan(&keep); err != nil {
			return err
		}
		if keep {
			return nil
		}
		_, err := q.ExecContext(ctx, `DELETE FROM alert_attachments WHERE alert_id=?`, id)
		return err
	})
	if err != nil || keep {
		return err
	}
	return os.RemoveAll(dir)
}

func (s *ChannelStore) SweepAlertUploads(ctx context.Context) error {
	if s.uploads == "" {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(s.uploads, "alerts"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures error
	for _, e := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e.IsDir() {
			failures = errors.Join(failures, s.cleanAlertFile(ctx, e.Name()))
		}
	}
	return failures
}
