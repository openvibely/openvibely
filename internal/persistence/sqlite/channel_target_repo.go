package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// ChannelTargetRepo lists permitted destinations and stores send audit rows.
type ChannelTargetRepo struct {
	db *sql.DB
}

func NewChannelTargetRepo(db *sql.DB) *ChannelTargetRepo { return &ChannelTargetRepo{db: db} }

func (r *ChannelTargetRepo) SummarizeByProject(ctx context.Context, projectID string) (persistence.ChannelTargetProjectSummary, error) {
	out := persistence.ChannelTargetProjectSummary{ByPlatform: map[string]persistence.ChannelTargetPlatformSummary{}}
	rows, err := r.db.QueryContext(ctx, outboundDestinationsSQL(ctx, projectID, true)+`
    SELECT platform,target_kind,COUNT(target_id),MAX(allow_all) FROM (
      SELECT platform,target_kind,target_id,0 AS allow_all FROM permitted
      UNION ALL
      -- A permission without a listed address must not increase the target count.
      SELECT platform,target_kind,NULL,1 FROM allow_all
    ) GROUP BY platform, target_kind ORDER BY platform, target_kind`, projectID)
	if err != nil {
		return out, fmt.Errorf("summarize channel targets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var platform, kind string
		var total int
		var allowAll bool
		if err := rows.Scan(&platform, &kind, &total, &allowAll); err != nil {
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
		if platformSummary.ByKind == nil {
			platformSummary.ByKind = map[string]int{}
		}
		if total > 0 {
			platformSummary.ByKind[kind] = total
		}
		if allowAll {
			platformSummary.AllowAllKinds = append(platformSummary.AllowAllKinds, kind)
		}
		out.ByPlatform[platform] = platformSummary
		out.Total += total
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.Configured = out.Total > 0
	return out, nil
}

// The destination picker, Chat list and summary all use the same outbound lists.
// The member array inherits independently of the action modes. Only the current
// grant and connection revision can supply proof. Mailboxes validate addresses
// on policy save. Sending still requires the normal live authorization checks.
func outboundDestinationsSQL(ctx context.Context, project string, includeXDM bool) string {
	// Only Chat supports X DMs. Exclude them from both fixed and matching publications.
	xDM := ""
	if includeXDM {
		xDM = ", ('x','user')"
	}
	p, _ := models.PrincipalFromContext(ctx)
	return `WITH accounts AS (
   SELECT a.project_id,c.id AS connection_id,c.provider AS platform,c.display_name,c.bot_username,c.revision,a.grant_revision,
          CASE WHEN c.credential_ref='x_grants' THEN c.config END AS x_config,
          json_extract(r.rules,'$.""') AS defaults, own.value AS overrides
   FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
   JOIN project_organizations o ON o.project_id=a.project_id AND o.org_id=c.org_id
   JOIN channel_permissions r ON r.project_id=a.project_id AND r.provider=c.provider
   LEFT JOIN json_each(r.rules) own ON own.key=c.id
   WHERE ` + analyticsProjectPredicate(ctx, "a.project_id", project) + ` AND a.active=1 AND c.enabled=1 AND c.legacy=0
   AND (c.owner_kind='organization' OR (c.owner_kind='user' AND c.owner_id=` + textLiteral(p.UserID) + `))
   AND (c.credential_ref<>'channel_bots' OR coalesce(json_extract(nullif(c.config,''),'$.disconnected'),0)=0)
   AND (c.provider<>'x' OR c.credential_ref<>'x_grants' OR (
     EXISTS (SELECT 1 FROM x_grants g WHERE g.connection=c.id AND length(g.sealed)>0)
     AND json_valid(c.config) AND json_extract(c.config,'$.AutomationConsent')=1
   ))
 ), kinds(platform,target_kind) AS (VALUES ('telegram','chat'), ('email','email'), ('x','account')` + xDM + `,
     ('slack','channel'), ('slack','user'), ('discord','channel'), ('discord','user')),
 eligible AS (
   SELECT a.*,k.target_kind FROM accounts a JOIN kinds k USING(platform)
   WHERE coalesce(nullif(json_extract(overrides,'$."actions.send".mode'),''),json_extract(defaults,'$."actions.send".mode')) IN ('allow','ask')
   AND (k.target_kind<>'user' OR coalesce(nullif(json_extract(overrides,'$."actions.dm".mode'),''),json_extract(defaults,'$."actions.dm".mode')) IN ('allow','ask'))
   AND (a.platform<>'x' OR CASE k.target_kind
     WHEN 'account' THEN a.x_config IS NULL OR EXISTS (SELECT 1 FROM json_each(a.x_config,'$.Scopes') WHERE value='tweet.write')
     WHEN 'user' THEN EXISTS (SELECT 1 FROM json_each(a.x_config,'$.Scopes') WHERE value='dm.read')
                  AND EXISTS (SELECT 1 FROM json_each(a.x_config,'$.Scopes') WHERE value='dm.write')
   END)
 ), allow_all AS (
   SELECT connection_id,platform,display_name,bot_username,target_kind FROM eligible
   WHERE coalesce(nullif(json_extract(overrides,'$."outbound.'||target_kind||'".mode'),''),
                  json_extract(defaults,'$."outbound.'||target_kind||'".mode'))='all'
   AND (platform<>'x' OR target_kind<>'user' OR json_array_length(x_config,'$.DMOptIn')>0)
 ), members AS (
   SELECT a.*,json_extract(m.value,'$.id') AS address
   FROM eligible a
   JOIN json_each(coalesce(json_extract(overrides,'$."outbound.'||a.target_kind||'".members'),
                           json_extract(defaults,'$."outbound.'||a.target_kind||'".members'))) m
   WHERE a.platform<>'x' OR a.target_kind<>'user' OR EXISTS (
     SELECT 1 FROM json_each(a.x_config,'$.DMOptIn') WHERE value=json_extract(m.value,'$.id'))
 ), permitted AS (
   SELECT m.project_id,m.connection_id,display_name,bot_username,platform,target_kind,coalesce(v.destination_name,'') AS destination_name,
     CASE WHEN platform='telegram' AND instr(address,':')>0 THEN substr(address,1,instr(address,':')-1) ELSE address END AS target_id,
     CASE WHEN platform='telegram' AND instr(address,':')>0 THEN substr(address,instr(address,':')+1) ELSE '' END AS thread_id
   FROM members m LEFT JOIN channel_verified_members v ON v.project_id=m.project_id AND v.connection_id=m.connection_id
     AND v.field='outbound.'||m.target_kind AND v.native_id=m.address AND v.run_as=''
     AND v.revision=m.revision AND v.grant_revision=m.grant_revision
   WHERE address<>'' AND (platform='email' OR v.connection_id IS NOT NULL)
 ) `
}

func outboundDestinationID(t models.ChannelTarget) string {
	return fmt.Sprintf("outbound-%x", sha256.Sum256([]byte(strings.Join([]string{t.ProjectID, t.ConnectionID, t.Platform, t.TargetKind, t.TargetID, t.ThreadID}, "\x00"))))
}

func permissionDestinations(ctx context.Context, q sqlExecutor, project string, forChat bool, limit, offset int) ([]models.ChannelTarget, error) {
	rows, err := q.QueryContext(ctx, outboundDestinationsSQL(ctx, project, forChat)+`SELECT project_id,connection_id,display_name,bot_username,platform,target_kind,target_id,thread_id,destination_name
 FROM permitted ORDER BY platform,connection_id,target_kind,target_id,thread_id LIMIT ? OFFSET ?`, project, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.ChannelTarget
	for rows.Next() {
		var t models.ChannelTarget
		if err := rows.Scan(&t.ProjectID, &t.ConnectionID, &t.ConnectionName, &t.BotUsername, &t.Platform, &t.TargetKind, &t.TargetID, &t.ThreadID, &t.DestinationName); err != nil {
			return nil, err
		}
		t.ID = outboundDestinationID(t)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (r *ChannelTargetRepo) ListByProject(ctx context.Context, projectID string) ([]models.ChannelTarget, error) {
	return permissionDestinations(ctx, r.db, projectID, false, -1, 0)
}

func (r *ChannelTargetRepo) ListByProjectPage(ctx context.Context, projectID string, limit, offset int) ([]models.ChannelTarget, error) {
	if limit <= 0 {
		return []models.ChannelTarget{}, nil
	}
	return permissionDestinations(ctx, r.db, projectID, true, limit, max(offset, 0))
}

// ListAllowAllAccounts pages senders independently of their listed destinations.
func (r *ChannelTargetRepo) ListAllowAllAccounts(ctx context.Context, projectID string, limit, offset int) ([]models.ChannelSendingAccount, error) {
	accounts := []models.ChannelSendingAccount{}
	if limit <= 0 {
		return accounts, nil
	}
	rows, err := r.db.QueryContext(ctx, outboundDestinationsSQL(ctx, projectID, true)+`
 SELECT connection_id,platform,display_name,bot_username,group_concat(target_kind ORDER BY target_kind)
 FROM allow_all GROUP BY platform,connection_id,display_name,bot_username
 ORDER BY platform,connection_id LIMIT ? OFFSET ?`, projectID, limit, max(offset, 0))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var account models.ChannelSendingAccount
		var kinds string
		if err := rows.Scan(&account.ConnectionID, &account.Platform, &account.Name, &account.BotUsername, &kinds); err != nil {
			return nil, err
		}
		account.AllowAllKinds = strings.Split(kinds, ",")
		accounts = append(accounts, account)
	}
	return accounts, rows.Err()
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

func normalizeChannelTargetField(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}
