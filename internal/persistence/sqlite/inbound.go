package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Read first so idle installations don't compete for the SQLite writer. The
// version comparison fences concurrent claim, retry, dismissal and completion.
func (s *ChannelStore) ClaimInbound(ctx context.Context, id, lease string, now int64) (channel.Event, []byte, error) {
	var e channel.Event
	var key string
	var version int64
	err := s.db.QueryRowContext(ctx, `SELECT i.id,i.version FROM channel_inbound_events i
 WHERE i.connection_id=?1 AND ((i.status='pending' AND i.due<=?2) OR (i.status='processing' AND (i.due<=?2 OR i.lease<>?3)))
 AND NOT EXISTS (SELECT 1 FROM channel_inbound_events x WHERE x.connection_id=i.connection_id AND x.project_id=i.project_id AND x.conversation=i.conversation AND x.thread=i.thread AND x.seq<i.seq AND x.status IN ('pending','processing'))
 ORDER BY i.seq LIMIT 1`, id, now, lease).Scan(&key, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return e, nil, nil
	}
	if err != nil {
		return e, nil, err
	}
	var raw, project string
	var payload []byte
	e.Claim, e.Lease, e.Kind = persistence.NewID(), lease, "message"
	err = withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		return q.QueryRowContext(ctx, `UPDATE channel_inbound_events SET status='processing',claim=?1,lease=?2,due=?3+300,updated=?3,version=version+1
 WHERE id=?4 AND version=?5 AND EXISTS(SELECT 1 FROM channel_runtime r JOIN channel_connections c ON c.id=r.connection_id WHERE c.id=?6 AND c.enabled AND r.lease=?2 AND r.lease<>'' AND r.expires>unixepoch())
 RETURNING origin,event_id,project_id,payload`, e.Claim, lease, now, key, version, id).Scan(&raw, &e.ID, &project, &payload)
	})
	if err != nil {
		return channel.Event{}, nil, err
	}
	if json.Unmarshal([]byte(raw), &e.Origin) != nil || e.Origin.ConnectionID != id || e.Origin.Project != project || e.Origin.Principal == "" || e.Origin.Sender == "" || !channel.IsBot(e.Origin.Provider) {
		e.Origin = channel.Origin{Project: project, ConnectionID: id}
		payload = nil
	}
	e.Route, e.TargetKind = e.Origin.AdmissionTarget, e.Origin.TargetKind
	return e, payload, nil
}

// Accept clears the claim in the work transaction. A late failure (including
// failure after commit) can therefore never put accepted work back in flight.
func (s *ChannelStore) FailInbound(ctx context.Context, e channel.Event, now int64, reason string, permanent bool) error {
	_, err := execBoundSQLite(ctx, s.db, `UPDATE channel_inbound_events SET
 status=CASE WHEN ?1 OR (attempts+1>=8 AND ?2-received>=86400) THEN 'failed' ELSE 'pending' END,
 attempts=attempts+1,updated=?2,due=?2+min(180,1<<min(8,attempts)),reason=?3,retryable=NOT ?1,claim='',lease='',version=version+1
 WHERE connection_id=?4 AND project_id=?5 AND event_id=?6 AND claim=?7 AND status='processing' AND lease=?8
 AND EXISTS(SELECT 1 FROM channel_runtime WHERE connection_id=?4 AND lease=?8 AND expires>unixepoch())`, permanent, now, safeInboundReason(reason), e.Origin.ConnectionID, e.Origin.Project, e.ID, e.Claim, e.Lease)
	return err
}

func safeInboundReason(s string) string {
	switch s {
	case "model selection failed", "attachment download failed", "attachment storage failed", "command handoff failed", "chat handoff failed", "original access revoked", "invalid original admission", "invalid payload", "handoff outcome unknown", "provider unavailable":
		return s
	default:
		return "message processing failed"
	}
}

func (s *ChannelStore) InboundMessages(ctx context.Context, project string) ([]channel.InboundSummary, error) {
	p, _ := models.PrincipalFromContext(ctx)
	if !canChannelAct(ctx, s.db, project, p.UserID, true) {
		return nil, persistence.ErrProjectDenied
	}
	rows, err := s.db.QueryContext(ctx, `SELECT i.id,c.provider,coalesce(nullif(c.display_name,''),c.id),p.name,i.status,i.reason,i.attempts,i.received,i.updated,i.due,i.version,i.retryable
 FROM channel_inbound_events i JOIN channel_connections c ON c.id=i.connection_id JOIN projects p ON p.id=i.project_id
 WHERE i.project_id=? AND c.id IN (SELECT id FROM channel_connections WHERE `+channelVisibility(ctx)+`) AND i.status IN ('pending','failed','processing') ORDER BY i.seq`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []channel.InboundSummary
	for rows.Next() {
		var m channel.InboundSummary
		if err := rows.Scan(&m.ID, &m.Provider, &m.Connection, &m.Project, &m.Status, &m.Reason, &m.Attempts, &m.Received, &m.Updated, &m.Due, &m.Version, &m.Retryable); err != nil {
			return nil, err
		}
		if m.Reason != "" {
			m.Reason = safeInboundReason(m.Reason)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *ChannelStore) ChangeInbound(ctx context.Context, project, id string, version int64, action string) error {
	p, _ := models.PrincipalFromContext(ctx)
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if !canChannelAct(ctx, q, project, p.UserID, true) {
			return persistence.ErrProjectDenied
		}
		filter := ` WHERE project_id=?1 AND id=?2 AND version=?3 AND status IN ('failed','pending') AND (status='failed' OR attempts>0 OR reason<>'') AND connection_id IN (SELECT id FROM channel_connections WHERE ` + channelVisibility(ctx) + `)`
		switch action {
		case "dismiss":
			return channelChange(q.ExecContext(ctx, `UPDATE channel_inbound_events SET status='dismissed',payload=NULL,updated=unixepoch(),version=version+1`+filter, project, id, version))
		case "retry":
			var raw string
			if err := q.QueryRowContext(ctx, `SELECT origin FROM channel_inbound_events`+filter+` AND retryable`, project, id, version).Scan(&raw); err != nil {
				return channel.ErrConflict
			}
			var o channel.Origin
			if json.Unmarshal([]byte(raw), &o) != nil || o.Project != project || o.Principal == "" {
				return channel.ErrConflict
			}
			live, err := resolveChannel(ctx, q, project, o.Provider, o.ConnectionID)
			current, ok := o.WithCurrentRevision(live)
			if err != nil || !ok {
				return channel.ErrConflict
			}
			d, _, err := readRules(ctx, q, project, o.Provider)
			if err != nil || s.inboundActor(d, o) != o.Principal {
				return channel.ErrConflict
			}
			if _, err := checkChannelAction(ctx, q, channel.Action{Origin: current, Operation: "ingest", Kind: o.TargetKind, Target: o.AdmissionTarget}); err != nil {
				return channel.ErrConflict
			}
			return channelChange(q.ExecContext(ctx, `UPDATE channel_inbound_events SET status='pending',due=unixepoch(),updated=unixepoch(),version=version+1`+filter, project, id, version))
		default:
			return channel.ErrConflict
		}
	})
}

// A revoke followed by a restore between polls must not revive old work.
// Evaluate the new document even on paused accounts, where Resolve cannot
// run. Native proofs are checked again on the live installation at handoff.
func (s *ChannelStore) revokeInbound(ctx context.Context, q sqlExecutor, project, provider string, d channel.Document) error {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT origin FROM channel_inbound_events WHERE project_id=? AND status IN ('pending','processing','failed') AND retryable AND origin->>'Provider'=?`, project, provider)
	if err != nil {
		return err
	}
	defer rows.Close()
	var revoked []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var o channel.Origin
		if err := json.Unmarshal([]byte(raw), &o); err != nil {
			return err
		}
		actor := s.inboundActor(d, o)
		action := channel.Action{Origin: o, Operation: "ingest", Kind: o.TargetKind, Target: o.AdmissionTarget}
		if actor != o.Principal || d.Evaluate(action, func(string, channel.Member) bool { return true }) != nil {
			revoked = append(revoked, raw)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, raw := range revoked {
		if _, err := q.ExecContext(ctx, revokeInboundSQL+` AND origin=?`, project, raw); err != nil {
			return err
		}
	}
	return nil
}

const revokeInboundSQL = `UPDATE channel_inbound_events SET status='failed',retryable=0,reason='original access revoked',claim='',lease='',updated=unixepoch(),version=version+1 WHERE project_id=? AND status IN ('pending','processing','failed') AND retryable`
