package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Run review changes in the same transaction as the grant or policy change.
// Never remove files on rollback.
func (s *ChannelStore) withReviewTx(ctx context.Context, fn func(sqlExecutor, *staleFiles) error) error {
	var files staleFiles
	err := withImmediateTx(ctx, s.db, func(q sqlExecutor) error { return fn(q, &files) })
	if err == nil {
		for _, id := range files {
			s.releaseAlertFile(ctx, id)
		}
	}
	return err
}

type staleFiles []string

// Only the immediately preceding revision is eligible for renewal. A later
// grant must never revive an approval invalidated by an earlier change.
// Include approved scheduled posts only before dispatch or after a confirmed unsent attempt.
func (files *staleFiles) recheckX(ctx context.Context, q sqlExecutor, project, connection string, previousConnection, newPolicy int64) error {
	rows, err := q.QueryContext(ctx, `SELECT r.alert_id,r.payload,a.body,a.project_id,r.x_connection_revision,
 coalesce(r.x_policy_revision,r.revision),r.expires>unixepoch()
 FROM channel_reviews r JOIN alerts a ON a.id=r.alert_id
 WHERE ((r.outcome='pending' AND a.decision_state='pending')
    OR (r.outcome='approved' AND a.decision_state='approved' AND EXISTS (
        SELECT 1 FROM channel_deliveries d WHERE d.review_id=r.alert_id AND d.state IN ('queued','retry'))))
 AND json_extract(r.payload,'$.Origin.Provider')='x'
 AND (?1='' OR a.project_id=?1) AND (?2='' OR json_extract(r.payload,'$.Origin.ConnectionID')=?2)`, project, connection)
	if err != nil {
		return err
	}
	defer rows.Close()
	type pending struct {
		id, raw, body, owner string
		revision             sql.NullInt64
		policy               int64
		valid                bool
	}
	var items []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.raw, &p.body, &p.owner, &p.revision, &p.policy, &p.valid); err != nil {
			return err
		}
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range items {
		var r persistence.ReviewedAction
		if err := json.Unmarshal([]byte(p.raw), &r); err != nil {
			return err
		}
		valid := p.valid && r.Origin.Project == p.owner && p.body == reviewBody(r.Action)
		if p.revision.Valid {
			r.Origin.Revision = p.revision.Int64
		}
		if previousConnection != 0 {
			valid = valid && r.Origin.Revision == previousConnection
			r.Origin.Revision++
		}
		if newPolicy != 0 {
			valid = valid && p.policy+1 == newPolicy
			p.policy = newPolicy
		}
		current, decision := checkChannelAction(ctx, q, r.Action)
		if valid && current == p.policy && decision == channel.ErrReview {
			if _, err := q.ExecContext(ctx, `UPDATE channel_reviews SET x_connection_revision=?,x_policy_revision=? WHERE alert_id=? AND outcome IN ('pending','approved')`, r.Origin.Revision, current, p.id); err != nil {
				return err
			}
			continue
		}
		if _, err := q.ExecContext(ctx, `UPDATE channel_reviews SET outcome='stale' WHERE alert_id=?`, p.id); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE alerts SET decision_state='dismissed',message='Stale. Account configuration changed. Request a new approval.',decided_at=CURRENT_TIMESTAMP,updated_at=CURRENT_TIMESTAMP WHERE id=?`, p.id); err != nil {
			return err
		}
		var job string
		err := q.QueryRowContext(ctx, `UPDATE channel_deliveries SET state='blocked' WHERE review_id=? AND state IN ('queued','retry') RETURNING id`, p.id).Scan(&job)
		if err == nil {
			err = syncDeliveryAudit(ctx, q, job)
		}
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if len(r.Media) > 0 {
			*files = append(*files, p.id)
		}
	}
	return nil
}
