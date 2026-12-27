package sqlite

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Stream handoffs and completed polls share a high-water mark. Compare decimal
// IDs by length then lexically so unsigned IDs need no SQLite integer cast.
// A page can change without advancing the ID. Older events keep both values intact.
const xCheckpointCurrent = `(length(?1),?1) >= (length(checkpoint),checkpoint)`
const xCheckpointUpdate = `UPDATE channel_runtime SET
 checkpoint=CASE WHEN ` + xCheckpointCurrent + ` THEN ?1 ELSE checkpoint END, `
const xCheckpointOwner = ` WHERE connection_id=?2 AND lease=?3 AND lease<>'' AND expires>unixepoch()
 AND EXISTS(SELECT 1 FROM channel_connections WHERE id=?2 AND provider='x' AND enabled AND revision=?4)`

// A live event may advance the ID, but only the poller can replace an
// interrupted backfill. Its original query must survive newer stream events.
const xAdvanceCheckpoint = xCheckpointUpdate + `pagination=CASE WHEN pagination GLOB 'x-poll:*' THEN pagination
 WHEN ` + xCheckpointCurrent + ` THEN ?5 ELSE pagination END` + xCheckpointOwner

func (s *ChannelStore) XSavePoll(ctx context.Context, c channel.Connection, lease, id, page string) error {
	return channelChange(execBoundSQLite(ctx, s.db, xCheckpointUpdate+`pagination=?5`+xCheckpointOwner, id, c.ID, lease, c.Revision, page))
}

func (s *ChannelStore) XAdvanceCheckpoint(ctx context.Context, c channel.Connection, lease, id string) error {
	return channelChange(execBoundSQLite(ctx, s.db, xAdvanceCheckpoint, id, c.ID, lease, c.Revision, ""))
}

// Bind the event to the current project grants and live listener.
// The legacy NOT NULL expires column is written as zero and ignored on read.
// Stream replay and polling share the same per-project receipt key.
const xInsertMention = `INSERT INTO x_mention_inbox(connection_id,event_id,project_id,assignment,expires,sealed)
 SELECT c.id,?1,a.project_id,a.grant_revision,?2,?3 FROM channel_connections c
 JOIN channel_runtime r ON r.connection_id=c.id JOIN channel_assignments a ON a.connection_id=c.id
 WHERE c.id=?4 AND c.revision=?5 AND c.account=?6 AND c.scope=?7 AND c.enabled AND c.provider='x' AND NOT c.legacy
 AND r.lease=?8 AND r.lease<>'' AND r.expires>unixepoch() AND a.active
 AND NOT EXISTS(SELECT 1 FROM channel_receipts WHERE connection_id=c.id AND kind='mention' AND event_id=?1 AND project_id=a.project_id)
 ON CONFLICT(connection_id,event_id,project_id) DO NOTHING`

// A saved continuation must never point past mentions that are only in memory.
func (s *ChannelStore) XStagePoll(ctx context.Context, c channel.Connection, lease, page string, mentions []persistence.XMention) error {
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if err := channelChange(q.ExecContext(ctx, xCheckpointUpdate+`pagination=?5`+xCheckpointOwner, "", c.ID, lease, c.Revision, page)); err != nil {
			return err
		}
		for _, m := range mentions {
			if _, err := q.ExecContext(ctx, xInsertMention, m.ID, 0, m.Sealed, c.ID, c.Revision, c.Account, c.Scope, lease); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *ChannelStore) XStageMention(ctx context.Context, c channel.Connection, lease string, m persistence.XMention) (bool, error) {
	result, err := execBoundSQLite(ctx, s.db, xInsertMention, m.ID, 0, m.Sealed, c.ID, c.Revision, c.Account, c.Scope, lease)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

func (s *ChannelStore) XNextMention(ctx context.Context, id, lease string) (persistence.XMention, error) {
	return s.XPollMention(ctx, id, lease, "")
}

func (s *ChannelStore) XPollMention(ctx context.Context, id, lease, event string) (persistence.XMention, error) {
	return s.XProjectMention(ctx, id, lease, event, "")
}
func (s *ChannelStore) XProjectMention(ctx context.Context, id, lease, event, project string) (persistence.XMention, error) {
	var m persistence.XMention
	query := `SELECT seq,event_id,project_id,assignment,sealed FROM x_mention_inbox i
 JOIN channel_runtime r USING(connection_id) WHERE i.connection_id=? AND r.lease=? AND r.lease<>'' AND r.expires>unixepoch()`
	args := []any{id, lease}
	if event != "" {
		query += " AND i.event_id=?"
		args = append(args, event)
	}
	if project != "" {
		query += " AND i.project_id=?"
		args = append(args, project)
	}
	err := s.db.QueryRowContext(ctx, query+" ORDER BY seq LIMIT 1", args...).Scan(&m.Seq, &m.ID, &m.Project, &m.Assignment, &m.Sealed)
	if err == sql.ErrNoRows {
		return persistence.XMention{}, nil
	}
	return m, err
}

// Authorized handoffs remove their row in the receipt transaction. Discard
// rejected events by sequence so a stale reader cannot erase a replay.
func (s *ChannelStore) XDiscardMention(ctx context.Context, id, lease string, seq int64) error {
	_, err := execBoundSQLite(ctx, s.db, `DELETE FROM x_mention_inbox WHERE connection_id=? AND seq=? AND EXISTS(
 SELECT 1 FROM channel_runtime WHERE connection_id=? AND lease=? AND expires>unixepoch())`, id, seq, id, lease)
	return err
}
