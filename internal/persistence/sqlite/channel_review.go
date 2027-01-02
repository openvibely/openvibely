package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/pkg/attachment"
)

// A task-bound reply can be requested by a different editor. Compare every
// saved routing field independently of that editor and of credential rotations.
// Joining tasks also invalidates outstanding reviews after deletion or a move.
func originalReplyMatches(ctx context.Context, q sqlExecutor, a channel.Action) bool {
	o := a.Origin
	if !a.IsOriginalReply() || o.Assignment == 0 || o.Sender == "" || o.Conversation == "" || a.Kind != o.TargetKind || a.Target != o.Conversation || a.DiscordConversation != "" || len(a.Media) != 0 {
		return false
	}
	var raw []byte
	var saved channel.Origin
	err := q.QueryRowContext(ctx, `SELECT c.origin FROM channel_origins c JOIN tasks t ON t.id=c.resource_id AND t.project_id=c.project_id
		WHERE c.kind='task' AND c.resource_id=? AND c.project_id=? AND c.connection_id=? AND t.trashed_at IS NULL`, a.OriginalTaskID, o.Project, o.ConnectionID).Scan(&raw)
	if err != nil || json.Unmarshal(raw, &saved) != nil || saved.Principal == "" || saved.Revision <= 0 {
		return false
	}
	current, ok := saved.WithCurrentRevision(o)
	want := current.OriginalReply(a.OriginalTaskID, o.Principal, a.Body)
	return ok && want.Origin == o && want.Operation == a.Operation && want.Target == a.Target && want.Thread == a.Thread && want.Subject == a.Subject
}

func checkChannelAction(ctx context.Context, q sqlExecutor, a channel.Action) (int64, error) {
	o := a.Origin
	// A failed lookup during intake or queue promotion is retryable. Only
	// explicit denials should cause a message to be discarded.
	ingest := a.Operation == "ingest" && isChatProvider(o.Provider)
	denied := func(err error) error {
		if ingest && err != nil && err != sql.ErrNoRows && err != channel.ErrInvalidPolicy {
			return err
		}
		return channel.ErrUnavailable
	}
	live, err := resolveChannel(ctx, q, o.Project, o.Provider, o.ConnectionID)
	if err != nil || !live.Matches(o) {
		return 0, denied(err)
	}
	if a.OriginalTaskID != "" && !originalReplyMatches(ctx, q, a) {
		return 0, channel.ErrUnavailable
	}
	if o.Assignment == 0 {
		return 0, nil
	} // legacy router retains its original checks
	if allowed, err := channelRoleAllows(ctx, q, o.Project, o.Principal, o.Provider == "webhook" || o.Provider == "github" && a.Operation == "forward_feedback"); err != nil || !allowed {
		return 0, denied(err)
	}
	var eligible bool
	var ref, config string
	if err := q.QueryRowContext(ctx, `SELECT owner_kind!='user' OR owner_id=?,credential_ref,config FROM channel_connections WHERE id=?`, o.Principal, o.ConnectionID).Scan(&eligible, &ref, &config); err != nil || !eligible {
		return 0, denied(err)
	}
	if o.Provider == "webhook" && ref == "webhook_endpoints:"+o.Account {
		var ok bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM webhook_endpoints w JOIN channel_assignments a ON a.connection_id='legacy:webhook:'||w.id WHERE w.id=? AND a.project_id=? AND a.active AND w.enabled=1 AND a.webhook_actor<>'' AND a.webhook_actor=?)`, o.Account, o.Project, o.Principal).Scan(&ok); err != nil || !ok || a.Target != o.Account || o.Sender != o.Account {
			return 0, channel.ErrUnavailable
		}
	}
	if o.Provider == "x" && ref == "x_grants" {
		var opts channel.XOptions
		if json.Unmarshal([]byte(config), &opts) != nil || !opts.Allows(a) {
			return 0, channel.ErrUnavailable
		}
	}
	var memberErr error
	verify := func(key string, m channel.Member) bool {
		live, err := verifiedMember(ctx, q, o.Project, o.ConnectionID, key, m)
		memberErr = err
		return err == nil && live == m
	}
	d, rev, err := readRules(ctx, q, o.Project, o.Provider)
	if err != nil {
		return 0, err
	}
	// The original sender identifies the destination. It does not grant
	// Run as authority to the editor requesting an explicit reply.
	if a.IsOriginalReply() {
		return rev, d.Evaluate(a, verify)
	}
	if o.Provider == "email" && ref == "channel_mailboxes" {
		if !channel.ValidAddress(a.Target) || o.Sender != "" && (!o.EmailVerified && o.Principal != models.BootstrapUserID || !verify("inbound.sender", channel.Member{ID: o.Sender})) {
			return 0, denied(memberErr)
		}
	} else if ref == "channel_bots" && o.Sender != "" {
		if o.Principal == "" {
			return 0, channel.ErrUnavailable
		}
	} else if o.Sender != "" && o.Provider != "webhook" && !verify("inbound.sender", channel.Member{ID: o.Sender, RunAs: o.Principal}) {
		return 0, denied(memberErr)
	}
	if o.Provider == "x" && o.Sender != "" {
		if valid, err := lookupXSender(ctx, q, o, o.Sender, o.Principal); err != nil || !valid {
			return 0, denied(err)
		}
	}
	if o.Provider == "email" && o.EmailVerified && o.Sender != "" && d.EmailActor(o.ConnectionID, o.Sender) != o.Principal {
		return 0, channel.ErrEmailSenderDenied
	}
	if ref == "channel_bots" && o.Sender != "" {
		sender := d.Resolve(o.ConnectionID, "inbound.sender", channel.Fields(o.Provider)["inbound.sender"])
		if actor := d.SenderActor(o.ConnectionID, o.Sender); actor != "" && actor != o.Principal || actor == "" && o.Principal != models.BootstrapUserID || sender.Mode == "list" && actor != "" && !verify("inbound.sender", channel.Member{ID: o.Sender, RunAs: actor}) {
			return 0, denied(memberErr)
		}
	}
	decision := d.Evaluate(a, verify)
	if ingest && memberErr != nil {
		return rev, denied(memberErr)
	}
	return rev, decision
}

// Approved publication claims are themselves exact human reviews. They must
// still match the live automation, target, policy revision and both principals.
func currentPublication(ctx context.Context, q sqlExecutor, a channel.Action, claim *models.Alert) bool {
	saved, err := scanAlert(q.QueryRowContext(ctx, `SELECT `+alertSelectColumns+` FROM alerts WHERE project_id=? AND id=? AND claimant=? AND processing_state='claimed' AND decision_state='approved'`, a.Origin.Project, claim.ID, claim.Claimant))
	if err != nil || saved.Publication == nil || saved.ClaimExpiresAt == nil || !saved.ClaimExpiresAt.After(time.Now()) || !publicationCurrent(ctx, q, saved) {
		return false
	}
	p := saved.Publication
	t := p.Target
	active, err := publicationSourceActive(ctx, q, saved.ProjectID, p)
	if err != nil || !active || !canChannelAct(ctx, q, saved.ProjectID, p.ApprovedBy, false) || publicationApprovalExpired(saved, time.Now()) {
		return false
	}
	matches := a.Kind == t.TargetKind && a.Target == t.TargetID && a.DiscordConversation == ""
	if p.DiscordRecipient != "" {
		matches = t.Platform == "discord" && t.TargetKind == "channel" && t.ThreadID == "" &&
			a.DiscordConversation == t.TargetID && a.Kind == "user" && a.Target == p.DiscordRecipient
	}
	return matches && a.Operation == "send" && a.Origin.ConnectionID == t.ConnectionID && a.Thread == t.ThreadID &&
		a.Subject == p.Subject && a.Body == saved.Body && len(a.Media) == 0
}

// Check the original snapshot at both approval consumption and final X dispatch.
// Only the connection revision can differ in the submitted action, and only
// if that exact revision passed revalidation while the action was awaiting approval or delivery.
func matchesChannelReview(ctx context.Context, q sqlExecutor, id, outcome string, action persistence.ReviewedAction, rev int64) bool {
	var reviewer, raw, body string
	var renewed sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT reviewer,payload,body,x_connection_revision FROM channel_reviews r JOIN alerts a ON a.id=r.alert_id
 WHERE alert_id=? AND project_id=? AND outcome=? AND decision_state='approved' AND expires>unixepoch() AND coalesce(x_policy_revision,revision)=?`, id, action.Origin.Project, outcome, rev).Scan(&reviewer, &raw, &body, &renewed)
	if err != nil || !canChannelAct(ctx, q, action.Origin.Project, reviewer, true) {
		return false
	}
	if renewed.Valid {
		var original persistence.ReviewedAction
		if action.Origin.Provider != "x" || action.Origin.Revision != renewed.Int64 || json.Unmarshal([]byte(raw), &original) != nil {
			return false
		}
		action.Origin.Revision = original.Origin.Revision
	}
	data, err := json.Marshal(action)
	return err == nil && string(data) == raw && reviewBody(action.Action) == body
}

func (s *ChannelStore) Authorize(ctx context.Context, a channel.Action) error {
	if a.Origin.Provider == "email" && a.Origin.Sender != "" && !s.emailAuthOff && !a.Origin.EmailVerified {
		return channel.ErrUnavailable
	}
	if !a.IsOriginalReply() && channel.IsBot(a.Origin.Provider) && a.Origin.Assignment != 0 && a.Origin.Sender != "" && managedBotOrigin(ctx, s.db, a.Origin) {
		if _, err := s.BotActor(ctx, a.Origin); err != nil {
			if a.Operation == "ingest" {
				return err
			}
			return channel.ErrUnavailable
		}
	}
	var pendingID string
	dispatch := persistence.IssueDispatch(ctx)
	var issue *persistence.ReviewedIssue
	if dispatch != nil {
		if a.Origin.Project != dispatch.Project || a.Origin.Provider != "github" || a.Operation != "create_issue" {
			return channel.ErrUnavailable
		}
		issue = &dispatch.ReviewedIssue
	}
	err := withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		o := a.Origin
		if o.Assignment != 0 {
			p, _ := models.PrincipalFromContext(ctx)
			if p.UserID != o.Principal {
				return channel.ErrUnavailable
			}
		}
		rev, decision := checkChannelAction(ctx, q, a)
		if decision != nil && decision != channel.ErrReview {
			return decision
		}
		if id, token := persistence.DeliveryClaim(ctx); id != "" {
			var active bool
			if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_deliveries WHERE id=? AND project_id=? AND connection_id=? AND state='sending' AND claim=? AND expires>unixepoch())`, id, o.Project, o.ConnectionID, token).Scan(&active); err != nil || !active {
				return channel.ErrUnavailable
			}
		}
		if claim := persistence.ChannelPublication(ctx); claim != nil && o.Assignment != 0 {
			if !currentPublication(ctx, q, a, claim) {
				return channel.ErrUnavailable
			}
			return nil
		}
		var media attachment.Prepared
		reviewID := persistence.ChannelReview(ctx)
		if a.ReviewedMedia != nil && (reviewID == "" || len(a.Media) != 1 || attachment.ReviewDigest(a.ReviewedMedia) != a.Media[0]) {
			return channel.ErrUnavailable
		}
		// A new approval for the full message would replay its delivered prefix.
		if a.Progress.NextPart > 0 && decision == channel.ErrReview && reviewID == "" {
			return channel.ErrUnavailable
		}
		if decision == channel.ErrReview && o.Provider == "x" && a.Operation == "media" && reviewID == "" {
			if len(a.Media) != 1 {
				return channel.ErrUnavailable
			}
			var err error
			media, err = attachment.DecodeReviewMedia(a.Media[0])
			if err != nil {
				return err
			}
			// The file is owned by this alert. Bind its digest into the immutable review.
			a.Media = []string{attachment.ReviewDigest(media.Data)}
		}
		if id := reviewID; id != "" {
			if decision != channel.ErrReview || !matchesChannelReview(ctx, q, id, "approved", persistence.ReviewedAction{Action: a, Issue: issue}, rev) {
				return channel.ErrUnavailable
			}
			// A crash after this transaction has an uncertain outcome. Never reclaim.
			if err := channelChange(q.ExecContext(ctx, `UPDATE channel_reviews SET outcome='unknown' WHERE alert_id=? AND outcome='approved' AND expires>unixepoch()`, id)); err != nil {
				return err
			}
			decision = nil
		}
		if decision == nil {
			// Commit the automation dispatch and review consumption together.
			if dispatch != nil {
				return markGitHubIssueDedupDispatched(ctx, q, o.Project, dispatch.Repository, dispatch.Fingerprint, dispatch.Claim.OwnerToken)
			}
			return nil
		}
		raw, err := json.Marshal(persistence.ReviewedAction{Action: a, Issue: issue})
		if err != nil {
			return err
		}
		id := persistence.NewID()
		body := reviewBody(a)
		message := "Approve this exact action within 24 hours to dispatch once."
		var deadline any
		if o.Provider == "x" {
			// The immutable deadline also parks scheduled sends until a decision.
			deadline = int64(math.MaxInt64)
			message = "Approve this exact action to dispatch once."
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO alerts(id,project_id,type,title,message,body,source,decision_state) VALUES(?,?,'channel_review',?,?,?,'channel','pending')`, id, o.Project, "Review "+o.Provider+" "+a.Operation, message, body); err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, `INSERT INTO channel_reviews(alert_id,payload,revision,expires) VALUES(?,?,?,coalesce(?,unixepoch()+86400))`, id, string(raw), rev, deadline)
		if err != nil {
			return err
		}
		if delivery, token := persistence.DeliveryClaim(ctx); delivery != "" && o.Provider == "x" && a.Operation == "send" && a.Kind == "account" && a.Target == "me" {
			// Park the job atomically with its Alert. Waiting for a decision isn't a send attempt.
			if err := channelChange(q.ExecContext(ctx, `UPDATE channel_deliveries SET review_id=?,state='queued',
				due=(SELECT expires FROM channel_reviews WHERE alert_id=?),attempts=attempts-1,claim='',expires=0
				WHERE id=? AND state='sending' AND claim=? AND review_id=''`, id, id, delivery, token)); err != nil {
				return err
			}
			if err := syncDeliveryAudit(ctx, q, delivery); err != nil {
				return err
			}
		}
		pendingID = id
		if media.Data != nil {
			return s.saveAlertFile(ctx, q, id, media)
		}
		return nil
	})
	if err != nil && pendingID != "" {
		s.releaseAlertFile(ctx, pendingID)
	}
	if err == nil && pendingID != "" {
		if s.broadcaster != nil {
			s.broadcaster.Publish(events.TaskEvent{Type: events.AlertCreated, ProjectID: a.Origin.Project, AlertID: pendingID})
		}
		return channel.ErrReview
	}
	if err == nil && dispatch != nil {
		dispatch.Dispatched = true
	}
	return err
}

func (s *ChannelStore) Review(ctx context.Context, project, id, state string) (review persistence.ReviewedAction, handled bool, err error) {
	p, _ := models.PrincipalFromContext(ctx)
	err = withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		var raw, owner, outcome, body string
		var rev int64
		var renewed sql.NullInt64
		var valid bool
		err := q.QueryRowContext(ctx, `SELECT payload,coalesce(x_policy_revision,revision),x_connection_revision,project_id,outcome,expires>unixepoch(),body FROM channel_reviews r JOIN alerts a ON a.id=r.alert_id WHERE alert_id=?`, id).Scan(&raw, &rev, &renewed, &owner, &outcome, &valid, &body)
		if err == sql.ErrNoRows {
			return nil
		}
		handled = true
		if err != nil {
			return err
		}
		if project != owner && !models.IsAggregateProject(project) || !canChannelAct(ctx, q, owner, p.UserID, true) {
			return persistence.ErrProjectDenied
		}
		if outcome != "pending" || json.Unmarshal([]byte(raw), &review) != nil || review.Origin.Project != owner {
			return channel.ErrConflict
		}
		a := review.Action
		switch state {
		case "approved":
			display := reviewBody(a)
			if renewed.Valid && review.Origin.Provider == "x" {
				review.Origin.Revision = renewed.Int64
			}
			current, decision := checkChannelAction(ctx, q, review.Action)
			if !valid || body != display || current != rev || decision != channel.ErrReview {
				return channel.ErrConflict
			}
			if err := s.restoreAlertFile(ctx, q, id, &review.Action); err != nil {
				return err
			}
		case "rejected", "dismissed":
		default:
			return channel.ErrInvalidPolicy
		}
		if err := channelChange(q.ExecContext(ctx, `UPDATE alerts SET decision_state=?,decided_at=CURRENT_TIMESTAMP,updated_at=CURRENT_TIMESTAMP WHERE id=? AND decision_state='pending'`, state, id)); err != nil {
			return err
		}
		if err := channelChange(q.ExecContext(ctx, `UPDATE channel_reviews SET outcome=?,reviewer=? WHERE alert_id=? AND outcome='pending'`, state, p.UserID, id)); err != nil {
			return err
		}
		err = q.QueryRowContext(ctx, `UPDATE channel_deliveries SET state=CASE WHEN ?='approved' THEN 'queued' ELSE 'blocked' END,due=unixepoch()
			WHERE review_id=? AND state='queued' RETURNING id`, state, id).Scan(&review.DeliveryID)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		return syncDeliveryAudit(ctx, q, review.DeliveryID)
	})
	if err == nil && handled && state != "approved" && len(review.Media) > 0 {
		s.releaseAlertFile(ctx, id)
	}
	return
}
func (s *ChannelStore) FinishReview(ctx context.Context, id string, result channel.Result) error {
	state := "unknown"
	if result.OK {
		state = "sent"
	} else if result.MessageID == "" && (result.Blocked || result.SafeToRetry || result.RejectedBy != "") {
		state = "blocked"
	}
	message := "Channel delivery outcome: " + state
	if rejection := result.RejectionMessage(); rejection != "" {
		message = rejection
	} else if result.NextPart > 0 {
		message = result.Progress().Report(state, result.RetryAfter > 0)
	} else if len(result.Thread) > 0 {
		state, message = result.ThreadReport()
	} else if result.MediaUploadFailed {
		message = channel.MediaUploadFailureMessage
	} else if result.OK && result.PendingFollow {
		message = "Follow request sent, awaiting approval."
	}
	err := withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if err := channelChange(q.ExecContext(ctx, `UPDATE channel_reviews SET outcome=? WHERE alert_id=? AND outcome IN ('approved','unknown')`, state, id)); err != nil {
			return err
		}
		return channelChange(q.ExecContext(ctx, `UPDATE alerts SET message=?,updated_at=CURRENT_TIMESTAMP WHERE id=?`, message, id))
	})
	if err == nil && state != "unknown" {
		s.releaseAlertFile(ctx, id)
	}
	return err
}

// Render untrusted message text literally inside the Alerts Markdown viewer.
func reviewBody(a channel.Action) string {
	raw, _ := json.MarshalIndent(a, "", "  ")
	return "```json\n" + string(raw) + "\n```"
}
