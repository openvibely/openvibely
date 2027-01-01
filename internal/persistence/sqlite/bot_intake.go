package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func (s *ChannelStore) BotCheckpoint(ctx context.Context, c channel.Connection, lease, offset string) error {
	n, err := strconv.ParseInt(offset, 10, 64)
	if err != nil || n < 0 || lease == "" || c.Provider != "telegram" {
		return channel.ErrUnavailable
	}
	return channelChange(execBoundSQLite(ctx, s.db, `UPDATE channel_runtime SET checkpoint=? WHERE connection_id=? AND lease=? AND expires>unixepoch() AND CAST(checkpoint AS INTEGER)<=? AND EXISTS(SELECT 1 FROM channel_connections WHERE id=? AND enabled AND revision=?)`, offset, c.ID, lease, n, c.ID, c.Revision))
}
func (s *ChannelStore) BotEvent(ctx context.Context, id, event, lease string, origins []channel.Origin) ([]channel.Origin, error) {
	return s.StoreInbound(ctx, id, event, lease, origins, nil, "")
}

func (s *ChannelStore) StoreInbound(ctx context.Context, id, event, lease string, origins []channel.Origin, payload []byte, thread string) ([]channel.Origin, error) {
	var saved []channel.Origin
	err := withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		var org string
		err := q.QueryRowContext(ctx, `SELECT c.org_id FROM channel_runtime r JOIN channel_connections c ON c.id=r.connection_id
   WHERE r.connection_id=? AND r.lease=? AND r.lease<>'' AND r.expires>unixepoch() AND c.enabled`, id, lease).Scan(&org)
		if err == sql.ErrNoRows {
			return channel.ErrConflict
		}
		if err != nil {
			return err
		}

		// A revocation can commit between routing and this write. Only narrow the
		// original candidates, and freeze even an empty set before acknowledging.
		eligible := make([]channel.Origin, 0, len(origins))
		for _, o := range origins {
			if o.ConnectionID != id || !channel.IsBot(o.Provider) || o.Assignment == 0 || o.Principal == "" || o.Sender == "" {
				return channel.ErrConflict
			}
			actor := models.WithPrincipal(ctx, models.Principal{OrgID: org, UserID: o.Principal})
			d, _, err := readRules(actor, q, o.Project, o.Provider)
			if err != nil {
				return err
			}
			if s.inboundActor(d, o) != o.Principal {
				continue
			}
			_, err = checkChannelAction(actor, q, channel.Action{Origin: o, Operation: "ingest", Kind: o.TargetKind, Target: o.AdmissionTarget})
			if err == channel.ErrUnavailable {
				continue
			}
			if err != nil {
				return err
			}
			eligible = append(eligible, o)
		}
		raw, err := json.Marshal(eligible)
		if err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO channel_bot_events VALUES(?,?,?)`, id, event, raw); err != nil {
			return err
		}
		if err := q.QueryRowContext(ctx, `SELECT origins FROM channel_bot_events WHERE connection_id=? AND event_id=?`, id, event).Scan(&raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &saved); err != nil {
			return err
		}
		if len(payload) == 0 {
			return nil
		}
		// An admission from before upgrade may still await provider redelivery.
		// Require the same route and grant before filling a missing payload.
		live := make(map[string]channel.Origin, len(eligible))
		for _, o := range eligible {
			live[o.Project] = o
		}
		for _, o := range saved {
			current, ok := o.WithCurrentRevision(live[o.Project])
			if !ok || current != live[o.Project] {
				continue
			}
			origin, err := json.Marshal(o)
			if err != nil {
				return err
			}
			if _, err = q.ExecContext(ctx, `INSERT INTO channel_inbound_events(connection_id,event_id,project_id,origin,conversation,thread,payload)
 SELECT ?1,?2,?3,?4,?5,?6,?7 WHERE NOT EXISTS (SELECT 1 FROM channel_receipts WHERE connection_id=?1 AND kind='message' AND event_id=?2 AND project_id=?3)
 ON CONFLICT(connection_id,event_id,project_id) DO NOTHING`, id, event, o.Project, string(origin), o.Conversation, thread, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return saved, err
}

func (s *ChannelStore) inboundActor(d channel.Document, o channel.Origin) string {
	if s.emailAuthOff {
		return models.BootstrapUserID
	}
	return d.SenderActor(o.ConnectionID, o.Sender)
}

func (s *ChannelStore) BotActor(ctx context.Context, o channel.Origin) (models.Principal, error) {
	var org string
	if err := s.db.QueryRowContext(ctx, `SELECT org_id FROM project_organizations WHERE project_id=?`, o.Project).Scan(&org); err != nil {
		return models.Principal{}, err
	}
	ctx = models.WithPrincipal(ctx, models.Principal{OrgID: org})
	d, _, err := readRules(ctx, s.db, o.Project, o.Provider)
	if err != nil {
		return models.Principal{}, err
	}
	actor := s.inboundActor(d, o)
	if actor == "" || o.Principal != "" && actor != o.Principal {
		return models.Principal{}, channel.ErrUnavailable
	}
	allowed, err := channelRoleAllows(ctx, s.db, o.Project, actor, false)
	if err != nil {
		return models.Principal{}, err
	}
	if !allowed {
		return models.Principal{}, channel.ErrUnavailable
	}
	u, err := NewOrganizationRepo(s.db).UserByID(ctx, actor)
	if err != nil {
		return models.Principal{}, err
	}
	if u == nil || u.Disabled {
		return models.Principal{}, channel.ErrUnavailable
	}
	return u.Principal, nil
}

func bindBotProof(ctx context.Context, q sqlExecutor, project string, a channel.AccountPolicy, field string, m channel.Member) error {
	if !channel.HasBotProof(ctx, channel.BotProof{Connection: a.ID, Field: field, ID: m.ID, Revision: a.Revision}) {
		return nil
	}
	return recordPermissionMember(ctx, q, project, a, field, m)
}

func recordPermissionMember(ctx context.Context, q sqlExecutor, project string, a channel.AccountPolicy, field string, m channel.Member) error {
	name := channel.DestinationNames(ctx)[channel.BotProof{Connection: a.ID, Field: field, ID: m.ID, Revision: a.Revision}]
	return channelChange(q.ExecContext(ctx, `INSERT INTO channel_verified_members(project_id,connection_id,field,native_id,run_as,revision,grant_revision,destination_name) SELECT project_id,connection_id,?,?,?,?,grant_revision,? FROM channel_assignments WHERE project_id=? AND connection_id=? AND active=1 ON CONFLICT DO UPDATE SET revision=excluded.revision,grant_revision=excluded.grant_revision,run_as=excluded.run_as,destination_name=excluded.destination_name`, field, m.ID, m.RunAs, a.Revision, name, project, a.ID))
}

func requireBotDelegation(ctx context.Context, q sqlExecutor, o channel.Origin) error {
	actor, ok := models.PrincipalFromContext(ctx)
	if !ok || actor.UserID != o.Principal || o.Sender == "" || o.Assignment == 0 {
		return persistence.ErrProjectDenied
	}
	live, err := resolveChannel(ctx, q, o.Project, o.Provider, o.ConnectionID)
	if err == nil {
		o, ok = o.WithCurrentRevision(live)
		if !ok {
			return persistence.ErrProjectDenied
		}
		_, err = checkChannelAction(ctx, q, channel.Action{Origin: o, Operation: "ingest", Kind: o.TargetKind, Target: o.AdmissionTarget})
	}
	// Only a confirmed denial should cancel a turn. Preserve failed lookups.
	if err == channel.ErrUnavailable || err == channel.ErrReview {
		return persistence.ErrProjectDenied
	}
	return err
}

// BotExecutionOrigin uses the same managed/legacy distinction as CheckExecutionGoal.
// A task's origin cannot stand in for a missing execution origin.
func (s *ChannelStore) BotExecutionOrigin(ctx context.Context, execution string) (channel.Origin, bool, error) {
	o, err := readChannelOrigin(ctx, s.db, "execution", execution)
	if err != nil {
		return channel.Origin{}, false, err
	}
	if !channel.IsBot(o.Provider) || o.ConnectionID == "" {
		return channel.Origin{}, false, channel.ErrUnavailable
	}
	managed, err := lookupManagedBotOrigin(ctx, s.db, o)
	return o, managed, err
}

func lookupManagedBotOrigin(ctx context.Context, q sqlExecutor, o channel.Origin) (bool, error) {
	var ref string
	err := q.QueryRowContext(ctx, `SELECT credential_ref FROM channel_connections WHERE id=?`, o.ConnectionID).Scan(&ref)
	// Missing and deleted bots must still revalidate their grants. Older adapters keep their own checks.
	if err == sql.ErrNoRows {
		return true, nil
	}
	return ref == "channel_bots" || ref == "native:deleted", err
}

func managedBotOrigin(ctx context.Context, q sqlExecutor, o channel.Origin) bool {
	managed, err := lookupManagedBotOrigin(ctx, q, o)
	// A failed lookup must never fall back to legacy authorization.
	return err != nil || managed
}

// QueueBotNotice records a command response in the same transaction as its
// event receipt. Delivery still goes through the normal claim and policy path.
func (s *ChannelStore) QueueBotNotice(ctx context.Context, tx persistence.Tx, a channel.Action) (string, error) {
	q, err := executorFromTx(tx)
	if err != nil {
		return "", err
	}
	if a.Operation != "reply" || a.Origin.Provider != "telegram" || requireBotDelegation(ctx, q, a.Origin) != nil {
		return "", channel.ErrUnavailable
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	id := persistence.NewID()
	_, err = q.ExecContext(ctx, `INSERT INTO channel_deliveries(id,project_id,connection_id,action,state,due) VALUES(?,?,?,?,'queued',unixepoch())`, id, a.Origin.Project, a.Origin.ConnectionID, string(raw))
	return id, err
}

// Draft output must be allowed immediately. An Ask policy only reviews the
// final reply, never an intermediate model fragment.
func (s *ChannelStore) AllowBotDraft(ctx context.Context, a channel.Action) error {
	if a.Operation != "reply" || a.Origin.Provider != "telegram" {
		return channel.ErrUnavailable
	}
	if _, err := s.BotActor(ctx, a.Origin); err != nil {
		return err
	}
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error { _, err := checkChannelAction(ctx, q, a); return err })
}
