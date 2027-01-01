package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/openvibely/openvibely/internal/channel"
)

// WorkOrigin uses the conversation that submitted this specific instruction.
// An initial background run may have only a task origin. A follow-up with no
// execution origin must never inherit the task's sender or reply address.
func (s *ChannelStore) WorkOrigin(ctx context.Context, task, execution string) (channel.Origin, error) {
	if execution == "" {
		if task == "" {
			return channel.Origin{}, nil
		}
		return s.Origin(ctx, "task", task)
	}
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT origin FROM channel_origins WHERE `+accessibleProjectPredicate(ctx, "project_id", false)+` AND (
 (kind='execution' AND resource_id=?) OR
 (kind='task' AND resource_id=? AND EXISTS(SELECT 1 FROM executions WHERE id=? AND task_id=? AND is_followup=0)))
 ORDER BY kind LIMIT 1`, execution, task, execution, task).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return channel.Origin{}, nil
	}
	if err != nil {
		return channel.Origin{}, err
	}
	var o channel.Origin
	err = json.Unmarshal(raw, &o)
	return o, err
}

// ConversationInfo returns display labels only for the same active project
// grant. Never expose a personal connection to another editor.
func (s *ChannelStore) ConversationInfo(ctx context.Context, o channel.Origin) (connection, destination string, err error) {
	target := o.AdmissionTarget
	if target == "" {
		target = o.Conversation
	}
	err = s.db.QueryRowContext(ctx, `SELECT c.display_name, COALESCE((SELECT v.destination_name FROM channel_verified_members v
 WHERE v.connection_id=c.id AND v.project_id=a.project_id AND v.grant_revision=a.grant_revision AND v.revision=c.revision
 AND v.native_id=? AND v.field IN (?,?) AND v.destination_name<>'' ORDER BY v.field LIMIT 1),'')
 FROM channel_connections c JOIN channel_assignments a ON c.id=a.connection_id
 WHERE a.project_id=? AND c.id=? AND c.revision=? AND c.enabled=1 AND a.active=1 AND a.grant_revision=?
 AND (c.owner_kind!='user' OR c.owner_id=?) AND `+accessibleProjectPredicate(ctx, "a.project_id", false), target, "outbound."+o.TargetKind, "inbound."+o.TargetKind, o.Project, o.ConnectionID, o.Revision, o.Assignment, o.Principal).Scan(&connection, &destination)
	return
}

// This is a read-only snapshot for model context. Authorize would create an
// approval request under Ask, so it must only run on actual delivery.
func (s *ChannelStore) CanAutoReply(ctx context.Context, o channel.Origin) bool {
	_, err := checkChannelAction(ctx, s.db, channel.Action{Origin: o, Operation: "reply", Kind: o.TargetKind, Target: o.Conversation, Thread: o.Parent, Subject: o.EmailSubject})
	return err == nil || errors.Is(err, channel.ErrReview)
}
