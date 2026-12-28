package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// ChannelTargetRepo stores outbound channel destinations and send audit rows.
type ChannelTargetRepo struct {
	db *sql.DB
}

func NewChannelTargetRepo(db *sql.DB) *ChannelTargetRepo { return &ChannelTargetRepo{db: db} }

func (r *ChannelTargetRepo) SummarizeByProject(ctx context.Context, projectID string) (persistence.ChannelTargetProjectSummary, error) {
	out := persistence.ChannelTargetProjectSummary{ByPlatform: map[string]persistence.ChannelTargetPlatformSummary{}}
	rows, err := r.db.QueryContext(ctx, `
		SELECT platform, target_kind, COUNT(*),
		       SUM(CASE WHEN is_home THEN 1 ELSE 0 END),
		       SUM(CASE WHEN name <> '' THEN 1 ELSE 0 END)
		FROM channel_targets
		WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+`
		GROUP BY platform, target_kind`, projectID)
	if err != nil {
		return out, fmt.Errorf("summarize channel targets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var platform, kind string
		var total, home, named int
		if err := rows.Scan(&platform, &kind, &total, &home, &named); err != nil {
			return out, fmt.Errorf("scan channel target summary: %w", err)
		}
		platform = normalizeChannelTargetField(platform)
		if platform == "" {
			platform = "unknown"
		}
		kind = normalizeChannelTargetField(kind)
		if kind == "" {
			kind = models.DefaultChannelTargetKind(platform)
		}
		platformSummary := out.ByPlatform[platform]
		platformSummary.Total += total
		platformSummary.Home += home
		platformSummary.Named += named
		if platformSummary.ByKind == nil {
			platformSummary.ByKind = map[string]int{}
		}
		platformSummary.ByKind[kind] += total
		out.ByPlatform[platform] = platformSummary
		out.Total += total
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.Configured = out.Total > 0
	return out, nil
}

const channelTargetListByProjectOrder = `
	ORDER BY platform ASC, is_home DESC, name ASC, target_id ASC, target_kind, thread_id, default_subject, connection_id`

func (r *ChannelTargetRepo) ListByProject(ctx context.Context, projectID string) ([]models.ChannelTarget, error) {
	rows, err := r.db.QueryContext(ctx, `
			SELECT id, connection_id, project_id, platform, target_kind, name, target_id, thread_id, is_home, default_subject, created_at, updated_at
			FROM channel_targets
			WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+channelTargetListByProjectOrder, projectID)
	if err != nil {
		return nil, fmt.Errorf("list channel targets: %w", err)
	}
	return scanChannelTargetRows(rows)
}

func (r *ChannelTargetRepo) ListByProjectPage(ctx context.Context, projectID string, limit, offset int) ([]models.ChannelTarget, error) {
	if limit <= 0 {
		return []models.ChannelTarget{}, nil
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := r.db.QueryContext(ctx, `
			SELECT connection_id, project_id, platform, target_kind, name, target_id, thread_id, is_home, default_subject
			FROM channel_targets
			WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+``+channelTargetListByProjectOrder+`
			LIMIT ? OFFSET ?`, projectID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list channel targets page: %w", err)
	}
	return scanChannelTargetListPageRows(rows)
}

func (r *ChannelTargetRepo) GetByID(ctx context.Context, id string) (*models.ChannelTarget, error) {
	return r.findOne(ctx, `
		SELECT id, connection_id, project_id, platform, target_kind, name, target_id, thread_id, is_home, default_subject, created_at, updated_at
		FROM channel_targets
		WHERE `+accessibleProjectPredicate(ctx, "project_id", false)+` AND id = ?`, id)
}

func (r *ChannelTargetRepo) FindHome(ctx context.Context, projectID, platform string) (*models.ChannelTarget, error) {
	return r.findOne(ctx, `
		SELECT id, connection_id, project_id, platform, target_kind, name, target_id, thread_id, is_home, default_subject, created_at, updated_at
		FROM channel_targets
		WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+` AND platform = ? AND is_home = 1
		ORDER BY updated_at DESC LIMIT 1`, projectID, normalizeChannelTargetField(platform))
}

func (r *ChannelTargetRepo) FindByName(ctx context.Context, projectID, platform, name string) (*models.ChannelTarget, error) {
	return r.findOne(ctx, `
		SELECT id, connection_id, project_id, platform, target_kind, name, target_id, thread_id, is_home, default_subject, created_at, updated_at
		FROM channel_targets
		WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+` AND platform = ? AND name = ?`, projectID, normalizeChannelTargetField(platform), normalizeChannelTargetField(name))
}

func (r *ChannelTargetRepo) FindByTarget(ctx context.Context, projectID, platform, targetID, threadID string) (*models.ChannelTarget, error) {
	return r.findOne(ctx, `
		SELECT id, connection_id, project_id, platform, target_kind, name, target_id, thread_id, is_home, default_subject, created_at, updated_at
		FROM channel_targets
		WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+` AND platform = ? AND target_id = ? AND thread_id = ? AND (?='' OR connection_id=?)`, projectID, normalizeChannelTargetField(platform), strings.TrimSpace(targetID), strings.TrimSpace(threadID), channel.TargetFilter(ctx), channel.TargetFilter(ctx))
}

func (r *ChannelTargetRepo) FindByTargetAndKind(ctx context.Context, projectID, platform, targetID, threadID, targetKind string) (*models.ChannelTarget, error) {
	return r.findOne(ctx, `
		SELECT id, connection_id, project_id, platform, target_kind, name, target_id, thread_id, is_home, default_subject, created_at, updated_at
		FROM channel_targets
		WHERE `+analyticsProjectPredicate(ctx, "project_id", projectID)+` AND platform = ? AND target_id = ? AND thread_id = ? AND target_kind = ? AND (?='' OR connection_id=?)`,
		projectID, normalizeChannelTargetField(platform), strings.TrimSpace(targetID), strings.TrimSpace(threadID), strings.TrimSpace(targetKind), channel.TargetFilter(ctx), channel.TargetFilter(ctx))
}

func (r *ChannelTargetRepo) Upsert(ctx context.Context, target models.ChannelTarget) error {
	return withImmediateTx(ctx, r.db, func(conn sqlExecutor) error {
		if err := requireProjectMutation(ctx, conn, target.ProjectID, false); err != nil {
			return err
		}
		return upsertChannelTarget(ctx, conn, target)
	})
}

func (r *ChannelTargetRepo) Delete(ctx context.Context, id string) error {
	res, err := execBoundSQLite(ctx, r.db, `DELETE FROM channel_targets WHERE `+managedProjectPredicate(ctx, "project_id")+` AND id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete channel target: %w", err)
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return fmt.Errorf("channel target not found")
	}
	return nil
}

func (r *ChannelTargetRepo) DeleteForProject(ctx context.Context, projectID, id string) error {
	res, err := execBoundSQLite(ctx, r.db, `DELETE FROM channel_targets WHERE `+managedProjectPredicate(ctx, "project_id")+` AND project_id = ? AND id = ?`, projectID, id)
	if err != nil {
		return fmt.Errorf("delete channel target: %w", err)
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return fmt.Errorf("channel target not found")
	}
	return nil
}

func (r *ChannelTargetRepo) DeleteProjectExcept(ctx context.Context, projectID string, keepIDs []string) error {
	args := []interface{}{projectID}
	query := `DELETE FROM channel_targets WHERE ` + managedProjectPredicate(ctx, "project_id") + ` AND project_id = ?`
	if len(keepIDs) > 0 {
		placeholders := make([]string, 0, len(keepIDs))
		for _, id := range keepIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			placeholders = append(placeholders, "?")
			args = append(args, id)
		}
		if len(placeholders) > 0 {
			query += ` AND id NOT IN (` + strings.Join(placeholders, ",") + `)`
		}
	}
	if _, err := execBoundSQLite(ctx, r.db, query, args...); err != nil {
		return fmt.Errorf("delete removed channel targets: %w", err)
	}
	return nil
}

func (r *ChannelTargetRepo) ReplaceProjectTargets(ctx context.Context, projectID string, targets []models.ChannelTarget) error {
	tx, cleanup, err := beginImmediateTx(ctx, r.db)
	if err != nil {
		return fmt.Errorf("begin replace channel targets: %w", err)
	}
	defer cleanup()
	if err := requireProjectMutation(ctx, tx, projectID, false); err != nil {
		return err
	}

	keepIDs := make([]string, 0, len(targets))
	for _, target := range targets {
		id := strings.TrimSpace(target.ID)
		if id == "" {
			return fmt.Errorf("channel target id is required")
		}
		keepIDs = append(keepIDs, id)
	}

	args := []interface{}{projectID}
	query := `DELETE FROM channel_targets WHERE ` + managedProjectPredicate(ctx, "project_id") + ` AND project_id = ?`
	if len(keepIDs) > 0 {
		placeholders := make([]string, 0, len(keepIDs))
		for _, id := range keepIDs {
			placeholders = append(placeholders, "?")
			args = append(args, id)
		}
		query += ` AND id NOT IN (` + strings.Join(placeholders, ",") + `)`
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("delete removed channel targets: %w", err)
	}

	// SQLite checks destination uniqueness after each row. Temporarily move
	// retained X targets off "me" so their accounts can trade places. Every
	// retained row is rewritten below, or the transaction rolls back.
	if _, err := tx.ExecContext(ctx, `UPDATE channel_targets SET target_id = 'swap:' || id
		WHERE project_id = ? AND platform = 'x' AND target_id = 'me'`, projectID); err != nil {
		return fmt.Errorf("stage X target replacement: %w", err)
	}

	for _, target := range targets {
		target.ProjectID = projectID
		// A full-form save may include old or revoked mailbox bindings. Leave
		// identical rows untouched without resolving or reassigning their mailbox.
		if target.Platform == "email" || channel.IsBot(target.Platform) {
			var unchanged bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_targets
    WHERE project_id=? AND id=? AND platform=? AND connection_id=? AND target_kind=?
    AND name=? AND target_id=? AND thread_id=? AND is_home=? AND default_subject=?)`,
				projectID, target.ID, target.Platform, target.ConnectionID, target.TargetKind, target.Name, target.TargetID, target.ThreadID, target.Home, target.DefaultSubject).Scan(&unchanged); err != nil {
				return err
			}
			if unchanged {
				continue
			}
		}
		if err := upsertChannelTarget(ctx, tx, target); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit replace channel targets: %w", err)
	}
	return nil
}

func (r *ChannelTargetRepo) RecordSend(ctx context.Context, send models.ChannelMessageSend) error {
	if strings.TrimSpace(send.ID) == "" {
		return fmt.Errorf("channel message send id is required")
	}
	err := withImmediateTx(ctx, r.db, func(q sqlExecutor) error {
		_, err := q.ExecContext(ctx, `
		INSERT INTO channel_message_sends (id, connection_id, project_id, platform, target_kind, target_id, thread_id, requested_by_surface, requested_by_user, message_preview, success, error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			send.ID, send.ConnectionID, send.ProjectID, normalizeChannelTargetField(send.Platform), strings.TrimSpace(send.TargetKind), strings.TrimSpace(send.TargetID), strings.TrimSpace(send.ThreadID), strings.TrimSpace(send.RequestedBySurface), strings.TrimSpace(send.RequestedByUser), strings.TrimSpace(send.MessagePreview), send.Success, strings.TrimSpace(send.Error))
		if err != nil {
			return err
		}
		// The worker may already have finished by the time the audit is recorded.
		return syncDeliveryAudit(ctx, q, send.ID)
	})
	if err != nil {
		return fmt.Errorf("record channel message send: %w", err)
	}
	return nil
}

// Keep the existing success and error fields consistent with the queue in the
// same transaction. Direct sends have no matching delivery and retain their result.
func syncDeliveryAudit(ctx context.Context, q sqlExecutor, id string) error {
	_, err := q.ExecContext(ctx, `UPDATE channel_message_sends AS s SET
		success = (d.state='sent'),
		error = CASE d.state
			WHEN 'queued' THEN CASE WHEN EXISTS (SELECT 1 FROM channel_reviews WHERE alert_id=d.review_id AND outcome='pending') THEN 'Awaiting approval in Alerts' ELSE 'Queued for delivery' END
			WHEN 'retry' THEN 'Queued for automatic retry'
			WHEN 'sending' THEN 'Delivery in progress'
			WHEN 'blocked' THEN 'Delivery blocked. No further retries.'
			WHEN 'unknown' THEN 'Delivery unknown. Check before resending.'
			ELSE '' END
		FROM channel_deliveries AS d
		WHERE s.id=? AND d.id=s.id AND d.project_id=s.project_id AND d.connection_id=s.connection_id`, id)
	return err
}

func (r *ChannelTargetRepo) ListSendsByProject(ctx context.Context, projectID string) ([]models.ChannelMessageSend, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT s.id, s.connection_id, s.project_id, s.platform, s.target_kind, s.target_id, s.thread_id, s.requested_by_surface, s.requested_by_user, s.message_preview, s.success, s.error, s.created_at, coalesce(d.state,'')
		FROM channel_message_sends s LEFT JOIN channel_deliveries d
		 ON d.id=s.id AND d.project_id=s.project_id AND d.connection_id=s.connection_id
		WHERE `+analyticsProjectPredicate(ctx, "s.project_id", projectID)+`
		ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list channel message sends: %w", err)
	}
	defer rows.Close()
	var sends []models.ChannelMessageSend
	for rows.Next() {
		var s models.ChannelMessageSend
		if err := rows.Scan(&s.ID, &s.ConnectionID, &s.ProjectID, &s.Platform, &s.TargetKind, &s.TargetID, &s.ThreadID, &s.RequestedBySurface, &s.RequestedByUser, &s.MessagePreview, &s.Success, &s.Error, &s.CreatedAt, &s.DeliveryState); err != nil {
			return nil, fmt.Errorf("scan channel message send: %w", err)
		}
		sends = append(sends, s)
	}
	return sends, rows.Err()
}

func (r *ChannelTargetRepo) findOne(ctx context.Context, query string, args ...interface{}) (*models.ChannelTarget, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	t, err := scanChannelTarget(rows)
	if rows.Next() {
		return nil, channel.ErrUnavailable
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

type channelTargetScanner interface {
	Scan(dest ...interface{}) error
}

type channelTargetRows interface {
	channelTargetScanner
	Next() bool
	Close() error
	Err() error
}

func scanChannelTargetRows(rows channelTargetRows) ([]models.ChannelTarget, error) {
	defer rows.Close()
	var targets []models.ChannelTarget
	for rows.Next() {
		t, err := scanChannelTarget(rows)
		if err != nil {
			return nil, err
		}
		targets = append(targets, t)
	}
	return targets, rows.Err()
}

func scanChannelTargetListPageRows(rows channelTargetRows) ([]models.ChannelTarget, error) {
	defer rows.Close()
	var targets []models.ChannelTarget
	for rows.Next() {
		var t models.ChannelTarget
		if err := rows.Scan(&t.ConnectionID, &t.ProjectID, &t.Platform, &t.TargetKind, &t.Name, &t.TargetID, &t.ThreadID, &t.Home, &t.DefaultSubject); err != nil {
			return nil, fmt.Errorf("scan channel target list page: %w", err)
		}
		targets = append(targets, t)
	}
	return targets, rows.Err()
}

func scanChannelTarget(row channelTargetScanner) (models.ChannelTarget, error) {
	var t models.ChannelTarget
	if err := row.Scan(&t.ID, &t.ConnectionID, &t.ProjectID, &t.Platform, &t.TargetKind, &t.Name, &t.TargetID, &t.ThreadID, &t.Home, &t.DefaultSubject, &t.CreatedAt, &t.UpdatedAt); err != nil {
		if err == sql.ErrNoRows {
			return t, err
		}
		return t, fmt.Errorf("scan channel target: %w", err)
	}
	return t, nil
}

func normalizeChannelTargetField(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func upsertChannelTarget(ctx context.Context, exec sqlExecutor, target models.ChannelTarget) error {
	if strings.TrimSpace(target.ID) == "" {
		return fmt.Errorf("channel target id is required")
	}
	platform := normalizeChannelTargetField(target.Platform)
	name := normalizeChannelTargetField(target.Name)
	targetKind := normalizeChannelTargetField(target.TargetKind)
	if targetKind == "" {
		targetKind = models.DefaultChannelTargetKind(platform)
	}
	if target.Home {
		if _, err := exec.ExecContext(ctx, `UPDATE channel_targets SET is_home = 0, updated_at = CURRENT_TIMESTAMP WHERE project_id = ? AND platform = ?`, target.ProjectID, platform); err != nil {
			return fmt.Errorf("clear channel home target: %w", err)
		}
	}
	// An omitted connection can retain the previous binding. Validate the
	// effective connection before committing any target or home changes.
	var connectionID string
	err := exec.QueryRowContext(ctx, `
		INSERT INTO channel_targets (id, connection_id, project_id, platform, target_kind, name, target_id, thread_id, is_home, default_subject, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(id) DO UPDATE SET
			connection_id = CASE
				WHEN excluded.platform = channel_targets.platform THEN coalesce(nullif(excluded.connection_id,''),channel_targets.connection_id)
				WHEN excluded.connection_id = channel_targets.connection_id THEN ''
				ELSE excluded.connection_id
			END,
			platform = excluded.platform,
			target_kind = excluded.target_kind,
			name = excluded.name,
			target_id = excluded.target_id,
			thread_id = excluded.thread_id,
			is_home = excluded.is_home,
			default_subject = excluded.default_subject,
			updated_at = CURRENT_TIMESTAMP WHERE channel_targets.project_id=excluded.project_id RETURNING connection_id`,
		strings.TrimSpace(target.ID), target.ConnectionID, strings.TrimSpace(target.ProjectID), platform, targetKind, name, strings.TrimSpace(target.TargetID), strings.TrimSpace(target.ThreadID), target.Home, strings.TrimSpace(target.DefaultSubject)).Scan(&connectionID)
	if err == sql.ErrNoRows {
		return channel.ErrConflict
	}
	if err != nil {
		return fmt.Errorf("upsert channel target: %w", err)
	}
	_, err = resolveChannel(ctx, exec, target.ProjectID, platform, connectionID)
	return err
}
