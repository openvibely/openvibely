package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

var errClaimResolved = errors.New("publication claim no longer expired")
var errPublicationMissing = fmt.Errorf("publication missing: %w", sql.ErrNoRows)
var errNoReplyTarget = errors.New("no exact reply destination")
var errReviewChanged = errors.New("publication changed or unavailable; review a fresh draft")

// Only the persisted, authorized producer path can opt an alert into publishing.
func publicationForAlert(ctx context.Context, c *sql.Conn, a *models.Alert, ac models.AutomationContext) (any, error) {
	for _, b := range ac.Bindings {
		_, _, inbox, found, err := alertHandoffNodeIDs(ctx, c, a.ProjectID, b.AutomationID, b.VersionID, b.NodeID)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		node, err := automationTargetNodeIDByRole(ctx, c, a.ProjectID, b.AutomationID, b.VersionID, inbox, "publish_to_channel")
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(ac.Bindings) != 1 || a.DecisionState != models.AlertDecisionPending {
			return nil, errReviewChanged
		}
		p := &models.AlertPublication{AutomationID: b.AutomationID, VersionID: b.VersionID, InboxID: inbox, NodeID: node}
		if err := c.QueryRowContext(ctx, `SELECT n.role='fixed_schedule' FROM automation_definition_resources r
            JOIN automation_nodes n ON n.id=r.node_id AND n.version_id=r.version_id AND n.automation_id=r.automation_id
            WHERE r.project_id=? AND r.automation_id=? AND r.version_id=? AND r.node_id=? AND r.resource_type='task' AND r.resource_id=?`,
			a.ProjectID, b.AutomationID, b.VersionID, b.NodeID, a.SourceTaskID).Scan(&p.ScheduledSource); err != nil {
			return nil, errReviewChanged
		}
		if err := loadPublicationTarget(ctx, c, a, p); err != nil {
			if errors.Is(err, errNoReplyTarget) {
				a.DecisionState = models.AlertDecisionNotRequired
				a.ProcessingState = models.AlertProcessingNotApplicable
				a.Metadata[models.AlertManualResponseKey] = true
				return nil, nil
			}
			return nil, err
		}
		p.Subject, _ = a.Metadata["subject"].(string)
		if strings.TrimSpace(p.Subject) == "" {
			p.Subject = a.Title
		}
		a.Body = strings.TrimSpace(strings.ReplaceAll(a.Body, "\r\n", "\n"))
		p.Subject = strings.TrimSpace(p.Subject)
		if err := validatePublicationText(a.Body, p.Subject); err != nil {
			return nil, err
		}
		p.Revision = publicationRevision(a.Body, p, persistence.NewID())
		data, err := json.Marshal(p)
		return string(data), err
	}
	return nil, nil
}

func validatePublicationText(body, subject string) error {
	if body == "" || subject == "" || strings.ContainsAny(subject, "\r\n\x00") || strings.ContainsAny(body, "\r\x00") || utf8.RuneCountInString(body) > 20000 || utf8.RuneCountInString(subject) > 250 {
		return errors.New("invalid publication body or subject")
	}
	return nil
}

// Match only explicit direct recipients or a specific thread. A channel-wide
// post is not a reply. Never infer identifiers from links or use a home target.
func matchingReplyTarget(ctx context.Context, c sqlExecutor, a *models.Alert) (models.ChannelTarget, error) {
	platform, _ := a.Metadata["platform"].(string)
	kind, _ := a.Metadata["target_kind"].(string)
	target, _ := a.Metadata["target_id"].(string)
	thread, ok := a.Metadata["thread_id"].(string)
	if !ok || platform == "" || strings.TrimSpace(target) == "" || thread != strings.TrimSpace(thread) {
		return models.ChannelTarget{}, errNoReplyTarget
	}
	switch kind {
	case "user", "email":
		if thread != "" {
			return models.ChannelTarget{}, errNoReplyTarget
		}
	case "channel", "chat":
		if thread == "" {
			return models.ChannelTarget{}, errNoReplyTarget
		}
	default:
		return models.ChannelTarget{}, errNoReplyTarget
	}
	connection, _ := a.Metadata["connection_id"].(string)
	if connection == "" {
		return models.ChannelTarget{}, errNoReplyTarget
	}
	// Slack and Discord authorize the parent. Keep the exact reply thread in
	// the review snapshot.
	t := models.ChannelTarget{ProjectID: a.ProjectID, ConnectionID: connection, Platform: platform, TargetKind: kind, TargetID: target}
	if t.SupportsPublicationThread() {
		if parsed, err := t.PublicationThreadID(thread); err != nil || parsed != thread {
			return models.ChannelTarget{}, errNoReplyTarget
		}
	} else {
		t.ThreadID = thread
	}
	var allowed bool
	err := c.QueryRowContext(ctx, outboundDestinationsSQL(ctx, a.ProjectID, false)+`
        SELECT EXISTS(SELECT 1 FROM permitted WHERE connection_id=? AND platform=? AND target_kind=? AND target_id=? AND thread_id=?)`,
		a.ProjectID, connection, platform, kind, target, t.ThreadID).Scan(&allowed)
	if err != nil {
		return models.ChannelTarget{}, err
	}
	if !allowed {
		return models.ChannelTarget{}, errNoReplyTarget
	}
	t.ID = outboundDestinationID(t)
	t.ThreadID = thread
	return t, nil
}

func publicationTarget(ctx context.Context, c sqlExecutor, project, id string) (models.ChannelTarget, error) {
	if strings.HasPrefix(id, "outbound-") {
		choices, err := permissionDestinations(ctx, c, project, false, -1, 0)
		if err != nil {
			return models.ChannelTarget{}, err
		}
		for _, dest := range choices {
			if dest.ID == id {
				// Keep mutable display names out of publication approval snapshots.
				dest.ConnectionName, dest.BotUsername, dest.DestinationName = "", "", ""
				return dest, nil
			}
		}
	}
	return models.ChannelTarget{}, errReviewChanged
}

// A fixed destination must still exist before offering draft actions or
// admitting a rerun. Matching resolves the recipient separately for each finding.
func publicationDestination(ctx context.Context, c sqlExecutor, project string, p *models.AlertPublication) (name string, target models.ChannelTarget, mode string, err error) {
	var id, thread string
	err = c.QueryRowContext(ctx, `SELECT a.name, COALESCE(json_extract(n.config_json,'$.destination'),''), COALESCE(json_extract(n.config_json,'$.destination_mode'),'fixed'), COALESCE(json_extract(n.config_json,'$.thread_id'),'')
        FROM automations a JOIN automation_nodes n ON n.automation_id=a.id AND n.version_id=a.published_version_id AND n.project_id=a.project_id
        WHERE a.project_id=? AND a.id=? AND a.published_version_id=? AND a.lifecycle_state='active' AND n.id=? AND n.role='publish_to_channel'`,
		project, p.AutomationID, p.VersionID, p.NodeID).Scan(&name, &id, &mode, &thread)
	if err != nil || mode == "matching" {
		return
	}
	if mode != "fixed" || id == "" {
		err = errReviewChanged
		return
	}
	target, err = publicationTarget(ctx, c, project, id)
	if err == nil && thread != "" {
		target.ThreadID, err = target.PublicationThreadID(thread)
	}
	return
}

// Read the destination and account configuration in the same SQLite snapshot.
func loadPublicationTarget(ctx context.Context, c sqlExecutor, a *models.Alert, p *models.AlertPublication) error {
	project := a.ProjectID
	name, t, mode, err := publicationDestination(ctx, c, project, p)
	if err != nil {
		return err
	}
	p.AutomationName = name
	if mode == "matching" {
		t, err = matchingReplyTarget(ctx, c, a)
		if err != nil {
			return err
		}
		if p.Target.ID != "" && (p.Target.ID != t.ID || p.Target.ThreadID != t.ThreadID) {
			return errReviewChanged
		}
	}
	if err := t.ValidateAddress(); err != nil {
		if mode == "matching" {
			return errNoReplyTarget
		}
		return err
	}
	p.Target = t
	return loadPublicationAccount(ctx, c, p)
}

const publicationApprovalTTL = 24 * time.Hour

func publicationApprovalExpired(a *models.Alert, now time.Time) bool {
	return a.DecidedAt == nil || now.Sub(*a.DecidedAt) >= publicationApprovalTTL
}

func renewPublicationApproval(a *models.Alert, actor string, now time.Time) {
	if publicationApprovalExpired(a, now) {
		a.Publication.ApprovedBy = actor
		a.DecidedAt = &now
	}
}

func loadPublicationAccount(ctx context.Context, c sqlExecutor, p *models.AlertPublication) error {
	t := p.Target
	if t.ConnectionID == "" || strings.HasPrefix(t.ConnectionID, "legacy:") {
		return errReviewChanged
	}
	o, err := resolveChannel(ctx, c, t.ProjectID, t.Platform, t.ConnectionID)
	if err != nil {
		return err
	}
	_, revision, err := readRules(ctx, c, t.ProjectID, t.Platform)
	if err != nil {
		return err
	}
	p.Account = fmt.Sprintf("%s · %s · %d/%d · policy %d", o.Scope, o.Account, o.Revision, o.Assignment, revision)
	return nil
}

func publicationRevision(body string, p *models.AlertPublication, nonce string) string {
	// The recipient and subject are already resolved. Keep the name, routing
	// defaults and database timestamps in the audit snapshot only.
	target := p.Target
	target.Name, target.Home, target.DefaultSubject = "", false, ""
	target.CreatedAt, target.UpdatedAt = time.Time{}, time.Time{}
	data, _ := json.Marshal([]any{nonce, body, p.Subject, p.AutomationID, p.VersionID, p.InboxID, p.NodeID, target, p.Account})
	return fmt.Sprintf("%s.%x", nonce, sha256.Sum256(data))
}

func publicationCurrent(ctx context.Context, c sqlExecutor, a *models.Alert) bool {
	p := a.Publication
	fresh := *p
	if loadPublicationTarget(ctx, c, a, &fresh) != nil {
		return false
	}
	return publicationRevisionMatches(a.Body, p, &fresh)
}

func publicationRevisionMatches(body string, p, fresh *models.AlertPublication) bool {
	nonce, _, _ := strings.Cut(p.Revision, ".")
	return publicationRevision(body, p, nonce) == p.Revision &&
		publicationRevision(body, fresh, nonce) == p.Revision
}

func (r *AlertRepo) publicationMutation(ctx context.Context, project, id string, fn func(*sql.Conn, *models.Alert) error) error {
	return r.withImmediateAlertMutation(ctx, func(c *sql.Conn) error {
		a, err := scanAlert(c.QueryRowContext(ctx, `SELECT `+alertSelectColumns+` FROM alerts WHERE project_id=? AND id=? AND publication_json IS NOT NULL`, project, id))
		if errors.Is(err, sql.ErrNoRows) {
			return errPublicationMissing
		}
		if err != nil {
			return err
		}
		if err = fn(c, a); err != nil {
			return err
		}
		return savePublication(ctx, c, a)
	}, func() {
		r.automationRepo.PublishResourceInvalidations(context.WithoutCancel(ctx), events.AutomationTransitionCreated, project, "alert", id)
	})
}

func savePublication(ctx context.Context, c sqlExecutor, a *models.Alert) error {
	raw, err := json.Marshal(a.Publication)
	if err != nil {
		return err
	}
	_, err = c.ExecContext(ctx, `UPDATE alerts SET publication_json=?,body=?,decision_state=?,decided_at=?,processing_state=?,processing_error=?,
        claimant=NULLIF(?,''),claimed_at=?,claim_expires_at=?,updated_at=CURRENT_TIMESTAMP WHERE project_id=? AND id=?`, string(raw), a.Body, a.DecisionState, a.DecidedAt, a.ProcessingState, a.ProcessingError, a.Claimant, a.ClaimedAt, a.ClaimExpiresAt, a.ProjectID, a.ID)
	return err
}

// The queue owns recovery after the initial synchronous attempt. A provider
// delay may exceed the 30-minute dispatch claim, but never the human approval.
func queuePublicationClaim(ctx context.Context, q sqlExecutor, a *models.Alert, due time.Time, progress channel.DeliveryProgress) error {
	if a.DecidedAt == nil || !due.Before(a.DecidedAt.Add(publicationApprovalTTL)) {
		return errReviewChanged
	}
	return channelChange(q.ExecContext(ctx, `UPDATE alerts SET claim_expires_at=?,updated_at=CURRENT_TIMESTAMP,
  publication_json=json_set(publication_json,'$.attempts[#-1].delivered_parts',?,'$.attempts[#-1].total_parts',?)
  WHERE project_id=? AND id=? AND claimant=? AND processing_state='claimed'
  AND decision_state='approved' AND claim_expires_at>?`, a.DecidedAt.Add(publicationApprovalTTL).UTC(),
		progress.NextPart, progress.TotalParts, a.ProjectID, a.ID, a.Claimant, time.Now().UTC()))
}

// Record a queued continuation atomically with the delivery receipt. A
// revoked or expired claim must never finish a different publication attempt.
func finishQueuedPublication(ctx context.Context, q sqlExecutor, project, id, claim, state, message string, progress channel.DeliveryProgress) error {
	a, err := scanAlert(q.QueryRowContext(ctx, `SELECT `+alertSelectColumns+` FROM alerts WHERE project_id=? AND id=? AND claimant=? AND processing_state='claimed' AND publication_json IS NOT NULL`, project, id, claim))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	attempts := a.Publication.Attempts
	if len(attempts) == 0 || attempts[len(attempts)-1].ID != claim {
		return errReviewChanged
	}
	last := &attempts[len(attempts)-1]
	last.DeliveredParts, last.TotalParts = progress.NextPart, progress.TotalParts
	switch state {
	case "retry":
		return savePublication(ctx, q, a)
	case "sent":
		last.DeliveredParts = progress.TotalParts
		message = ""
	case "blocked":
		if publicationApprovalExpired(a, time.Now()) {
			message = progress.Report("expired", false)
		}
	}
	if err := finishPublication(ctx, q, a, claim, "", message, false); err != nil {
		return err
	}
	return savePublication(ctx, q, a)
}

// ReviewPublication is called only by the human Alerts action, never by decide_alert.
func (r *AlertRepo) ReviewPublication(ctx context.Context, project, id, revision, op, body, subject, recipient string, reservation *persistence.ActiveLaneTaskAdmission) error {
	actor, ok := models.PrincipalFromContext(ctx)
	if !ok || actor.UserID == "" {
		return persistence.ErrProjectDenied
	}
	return r.publicationMutation(ctx, project, id, func(c *sql.Conn, a *models.Alert) error {
		p := a.Publication
		role, err := projectRole(ctx, c, actor.UserID, project)
		if err != nil {
			return err
		}
		if role != "editor" && role != "maintainer" && role != "owner" {
			return persistence.ErrProjectDenied
		}
		if revision != p.Revision {
			return errReviewChanged
		}
		audit := func() error {
			return projectAudit(ctx, c, project, actor.UserID, "publication."+op, id, fmt.Sprintf(`{"revision":%q}`, p.Revision))
		}
		now := time.Now().UTC()
		if (op == "retry" || op == "edit") && a.CanRetryPublication() && publicationCurrent(ctx, c, a) {
			if err := requeuePublication(ctx, c, a); err != nil {
				return err
			}
			a.ProcessingState = models.AlertProcessingUnclaimed
			a.ProcessingError = ""
			a.Claimant = ""
			a.ClaimedAt = nil
			if op == "retry" {
				if recipient != p.DiscordRecipient {
					return errReviewChanged
				}
				renewPublicationApproval(a, actor.UserID, now)
				return audit()
			}
			// Continue to review in this transaction. No queued state is visible to the inbox.
		}
		if a.ProcessingState == models.AlertProcessingUnclaimed && a.DecisionState == models.AlertDecisionApproved && (op == "edit" || op == "reject") {
			if err := returnPublicationForReview(ctx, c, a); err != nil {
				return err
			}
			a.DecisionState = models.AlertDecisionPending
			a.DecidedAt = nil
			p.ApprovedBy = ""
			p.DiscordRecipient = ""
		}
		if a.ProcessingState != models.AlertProcessingUnclaimed || a.DecisionState != models.AlertDecisionPending {
			return errReviewChanged
		}
		switch op {
		case "edit":
			body = strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
			subject = strings.TrimSpace(subject)
			if err := validatePublicationText(body, subject); err != nil {
				return err
			}
			if err := loadPublicationTarget(ctx, c, a, p); err != nil {
				return err
			}
			a.Body = body
			p.Subject = subject
			p.Revision = publicationRevision(body, p, persistence.NewID())
			return audit()
		case "approve":
			if !publicationCurrent(ctx, c, a) {
				return errReviewChanged
			}
			a.DecisionState = models.AlertDecisionApproved
			p.ApprovedBy = actor.UserID
			p.DiscordRecipient = recipient
		case "regenerate":
			if err := regeneratePublication(ctx, c, a, reservation); err != nil {
				return err
			}
			a.DecisionState = models.AlertDecisionRejected
		case "reject":
			a.DecisionState = models.AlertDecisionRejected
		default:
			return errReviewChanged
		}
		a.DecidedAt = &now
		if err := recordAlertDecisionProjection(ctx, c, project, id, a.DecisionState, p.Revision); err != nil {
			return err
		}
		return audit()
	})
}

// A source may itself be a schedule. Admit only that trigger, preserving its
// next run and leaving other triggers (especially the inbox) untouched.
func regeneratePublication(ctx context.Context, c *sql.Conn, a *models.Alert, reservation *persistence.ActiveLaneTaskAdmission) error {
	p := a.Publication
	if _, _, _, err := publicationDestination(ctx, c, a.ProjectID, p); err != nil {
		return err
	}
	var input automationTaskAdmissionInput
	err := c.QueryRowContext(ctx, `SELECT r.node_id,t.id,t.status,t.category,v.adapter_key
        FROM automation_definition_resources r JOIN tasks t ON t.id=r.resource_id AND t.project_id=r.project_id
        JOIN automations au ON au.id=r.automation_id AND au.published_version_id=r.version_id
        JOIN automation_versions v ON v.id=r.version_id
        WHERE r.project_id=? AND r.automation_id=? AND r.version_id=? AND r.resource_type='task' AND t.id=? AND au.lifecycle_state='active'`,
		a.ProjectID, p.AutomationID, p.VersionID, a.SourceTaskID).Scan(&input.triggerNodeID, &input.taskID, &input.taskStatus, &input.taskCategory, &input.adapterKey)
	if err != nil {
		return err
	}
	if input.taskStatus == models.StatusRunning || input.taskStatus == models.StatusQueued {
		return persistence.ErrAutomationTaskBusy
	}
	if !p.ScheduledSource {
		// The service holds this task's lifecycle lock through worker submission.
		if reservation == nil || reservation.Task.ID != input.taskID || input.taskCategory == models.CategoryChat || input.taskCategory == models.CategoryScheduled {
			return errReviewChanged
		}
		move := persistence.ActiveLaneTaskMove{ID: input.taskID, ExpectedStatus: input.taskStatus, ExpectedCategory: input.taskCategory}
		admissions, err := moveTasksToActiveLaneTx(ctx, c, a.ProjectID, []persistence.ActiveLaneTaskMove{move}, models.StatusRunning)
		if err != nil {
			return err
		}
		if len(admissions) != 1 || admissions[0].ExecutionID == "" {
			return persistence.ErrAutomationTaskBusy
		}
		// Pin this execution to the producer before rejecting the old draft. The
		// worker promotes this same task_execution activity when the run starts.
		key := "execution:" + admissions[0].ExecutionID
		binding := models.AutomationBinding{AutomationID: p.AutomationID, VersionID: p.VersionID, NodeID: input.triggerNodeID}
		_, _, err = recordProjectionEventWithExecutor(ctx, c, persistence.AutomationProjectionEvent{
			Context: models.AutomationContext{ProjectID: a.ProjectID}, Binding: binding,
			WorkItemKey: key + ":root", WorkItemKind: "task_execution", WorkItemTitle: admissions[0].Task.Title,
			ActivityKey: key + ":run", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityPending,
			Resources: []models.AutomationActivityResource{{ResourceType: "execution", ResourceID: admissions[0].ExecutionID}},
			EventKey:  key + ":entered", ToNodeID: binding.NodeID, Transition: models.AutomationTransitionEntered,
		})
		if err != nil {
			return err
		}
		*reservation = admissions[0]
		return nil
	}
	if reservation != nil {
		return errReviewChanged
	}
	input.projectID, input.automationID, input.versionID = a.ProjectID, p.AutomationID, p.VersionID
	err = c.QueryRowContext(ctx, `SELECT o.schedule_id FROM automation_trigger_owners o JOIN schedules s ON o.schedule_id=s.id
        WHERE o.project_id=? AND o.automation_id=? AND o.version_id=? AND o.node_id=? AND o.ownership_state='active' AND s.enabled=1 AND s.task_id=?`,
		a.ProjectID, p.AutomationID, p.VersionID, input.triggerNodeID, input.taskID).Scan(&input.triggerResourceID)
	if err != nil {
		return err
	}
	input.triggerResourceType, input.occurrenceKey, input.now = "manual", "manual:"+persistence.NewID(), time.Now().UTC()
	admission, err := claimAutomationTaskAdmission(ctx, c, input)
	if err != nil {
		return err
	}
	if admission.dispatch == nil {
		return persistence.ErrAutomationTaskBusy
	}
	return nil
}

// ReconcileExpiredPublications runs independently of inboxes, which may have
// been removed while a provider request was in flight.
func (r *AlertRepo) ReconcileExpiredPublications(ctx context.Context, now time.Time) ([]*models.Alert, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT project_id, id, claimant FROM alerts
		WHERE publication_json IS NOT NULL AND processing_state='claimed' AND claim_expires_at<=?
		ORDER BY claim_expires_at, id LIMIT 100`, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type claim struct{ project, id, token string }
	var claims []claim
	for rows.Next() {
		var item claim
		if err := rows.Scan(&item.project, &item.id, &item.token); err != nil {
			return nil, err
		}
		claims = append(claims, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var recovered []*models.Alert
	var failures error
	for _, item := range claims {
		if err := ctx.Err(); err != nil {
			return recovered, errors.Join(failures, err)
		}
		var updated *models.Alert
		err := r.publicationMutation(ctx, item.project, item.id, func(c *sql.Conn, a *models.Alert) error {
			// The sender or another reconciler may already have finalized this attempt.
			if a.ProcessingState != models.AlertProcessingClaimed || a.Claimant != item.token || a.ClaimExpiresAt == nil || a.ClaimExpiresAt.After(now) {
				return errClaimResolved
			}
			updated = a
			return interruptPublication(ctx, c, a)
		})
		switch {
		case err == nil:
			recovered = append(recovered, updated)
		case errors.Is(err, errPublicationMissing), errors.Is(err, errClaimResolved):
			continue
		default:
			failures = errors.Join(failures, err)
		}
	}
	return recovered, failures
}

func (r *AlertRepo) ReadyPublications(ctx context.Context, project string, b models.AutomationBinding) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id FROM alerts WHERE project_id=? AND publication_json IS NOT NULL
        AND decision_state='approved' AND (processing_state='unclaimed' OR (processing_state='claimed' AND claim_expires_at<=?))
        AND json_extract(publication_json,'$.version_id')=? AND json_extract(publication_json,'$.automation_id')=? AND json_extract(publication_json,'$.inbox_id')=? ORDER BY created_at,id LIMIT 100`, project, time.Now().UTC(), b.VersionID, b.AutomationID, b.NodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Committing the attempt is the point of no automatic retry. In particular an
// expired lease cannot make an interrupted external side effect safe to repeat.
func (r *AlertRepo) BeginPublication(ctx context.Context, project, id string, b models.AutomationBinding) (*models.Alert, error) {
	var claimed *models.Alert
	err := r.publicationMutation(ctx, project, id, func(c *sql.Conn, a *models.Alert) error {
		p := a.Publication
		if a.ProcessingState != models.AlertProcessingUnclaimed && a.ProcessingState != models.AlertProcessingClaimed {
			return nil
		}
		// The reviewer can revoke a queued approval between the scan and claim.
		if a.DecisionState != models.AlertDecisionApproved {
			return nil
		}
		if p.ApprovedBy == "" || p.AutomationID != b.AutomationID || p.VersionID != b.VersionID || p.InboxID != b.NodeID {
			return errReviewChanged
		}
		if a.ProcessingState == models.AlertProcessingClaimed {
			if a.ClaimExpiresAt != nil && time.Now().After(*a.ClaimExpiresAt) {
				return interruptPublication(ctx, c, a)
			}
			return nil
		}
		var owned bool
		if err := c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM automation_artifact_mailbox_owners WHERE project_id=? AND automation_id=? AND artifact_type='alert' AND artifact_id=?)`, project, b.AutomationID, id).Scan(&owned); err != nil || !owned {
			return errReviewChanged
		}
		if active, err := publicationSourceActive(ctx, c, project, p); err != nil || !active {
			return err
		}
		if !publicationCurrent(ctx, c, a) {
			a.ProcessingState = models.AlertProcessingFailed
			a.ProcessingError = "Review invalidated by a change to the message, destination, account or automation. Create a new proposal."
			return publicationProjection(ctx, c, a, "stale", models.AutomationTransitionFailed)
		}
		now := time.Now().UTC()
		expires := now.Add(30 * time.Minute)
		a.Claimant = persistence.NewID()
		a.ClaimedAt = &now
		a.ClaimExpiresAt = &expires
		a.ProcessingState = models.AlertProcessingClaimed
		p.Attempts = append(p.Attempts, models.PublicationAttempt{ID: a.Claimant, InvocationID: b.InvocationID, Started: now})
		claimed = a
		return publicationProjection(ctx, c, a, a.Claimant, models.AutomationTransitionEntered)
	})
	// A queued alert may be deleted between ReadyPublications and this claim.
	if errors.Is(err, errPublicationMissing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

func publicationSourceActive(ctx context.Context, c sqlExecutor, project string, p *models.AlertPublication) (bool, error) {
	var active bool
	err := c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM automations WHERE project_id=? AND id=? AND published_version_id=? AND lifecycle_state='active')`, project, p.AutomationID, p.VersionID).Scan(&active)
	return active, err
}

// PublicationReviewAvailability mirrors the write checks in a single snapshot.
// A new draft can use a changed fixed recipient, but approval requires the
// exact reviewed revision. Matching can regenerate even without a current match.
func (r *AlertRepo) PublicationReviewAvailability(ctx context.Context, a *models.Alert) (sourceActive, editable, current bool) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, false, false
	}
	defer tx.Rollback()
	fresh := *a.Publication
	if err := loadPublicationTarget(ctx, tx, a, &fresh); err != nil {
		_, _, _, sourceErr := publicationDestination(ctx, tx, a.ProjectID, a.Publication)
		return sourceErr == nil, false, false
	}
	return true, true, publicationRevisionMatches(a.Body, a.Publication, &fresh)
}

// Recheck after claim commit and the router's access checks. Never hold a
// database transaction open during provider I/O.
func (r *AlertRepo) PublicationStillCurrent(ctx context.Context, claimed *models.Alert) bool {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false
	}
	defer tx.Rollback()
	a, err := scanAlert(tx.QueryRowContext(ctx, `SELECT `+alertSelectColumns+` FROM alerts
        WHERE project_id=? AND id=? AND claimant=? AND processing_state='claimed'
        AND decision_state='approved' AND claim_expires_at>?`, claimed.ProjectID, claimed.ID, claimed.Claimant, time.Now().UTC()))
	return err == nil && a.Publication != nil && a.Publication.Revision == claimed.Publication.Revision &&
		a.Publication.ApprovedBy == claimed.Publication.ApprovedBy && publicationCurrent(ctx, tx, a)
}

func (r *AlertRepo) FinishPublication(ctx context.Context, project, id, claim, messageID, problem string, retryable bool) error {
	return r.publicationMutation(ctx, project, id, func(c *sql.Conn, a *models.Alert) error {
		return finishPublication(ctx, c, a, claim, messageID, problem, retryable)
	})
}

func interruptPublication(ctx context.Context, c *sql.Conn, a *models.Alert) error {
	problem := "Delivery interrupted or unconfirmed. Check the provider. Retry is blocked."
	// Queued multipart claims run until the original approval deadline.
	if attempts := a.Publication.Attempts; len(attempts) > 0 {
		last := attempts[len(attempts)-1]
		if last.DeliveredParts > 0 {
			progress := channel.DeliveryProgress{NextPart: last.DeliveredParts, TotalParts: last.TotalParts}
			problem = progress.Report("expired", false)
		}
	}
	return finishPublication(ctx, c, a, a.Claimant, "", problem, false)
}

func finishPublication(ctx context.Context, c sqlExecutor, a *models.Alert, claim, messageID, problem string, retryable bool) error {
	project, id := a.ProjectID, a.ID
	p := a.Publication
	if claim == "" || claim != a.Claimant || a.ProcessingState != models.AlertProcessingClaimed || len(p.Attempts) == 0 {
		return errReviewChanged
	}
	last := &p.Attempts[len(p.Attempts)-1]
	if last.ID != claim || last.Finished != nil {
		return errReviewChanged
	}
	now := time.Now().UTC()
	last.Finished = &now
	last.MessageID = messageID
	last.Error = problem
	last.Retryable = retryable
	a.ClaimExpiresAt = nil
	a.ProcessingError = problem
	a.ProcessingState = models.AlertProcessingCompleted
	transition := models.AutomationTransitionCompleted
	if problem != "" {
		a.ProcessingState = models.AlertProcessingFailed
		transition = models.AutomationTransitionFailed
	}
	// The existing terminal projection checks for open alert claims inside this transaction.
	if _, err := c.ExecContext(ctx, `UPDATE alerts SET processing_state=? WHERE project_id=? AND id=?`, a.ProcessingState, project, id); err != nil {
		return err
	}
	return publicationProjection(ctx, c, a, claim, transition)
}

func publicationProjection(ctx context.Context, c sqlExecutor, a *models.Alert, attempt string, transition models.AutomationTransitionState) error {
	p := a.Publication
	items, err := alertAutomationWorkItems(ctx, c, a.ProjectID, a.ID)
	if err != nil {
		return err
	}
	for _, i := range items {
		if i.automationID != p.AutomationID || i.versionID != p.VersionID {
			continue
		}
		b := models.AutomationBinding{AutomationID: p.AutomationID, VersionID: p.VersionID, WorkItemID: i.workItemID, NodeID: p.NodeID}
		if len(p.Attempts) > 0 && p.Attempts[len(p.Attempts)-1].ID == attempt {
			b.InvocationID = p.Attempts[len(p.Attempts)-1].InvocationID
		}
		key := "alert:" + a.ID + ":publish:" + attempt
		e := persistence.AutomationProjectionEvent{Context: models.AutomationContext{ProjectID: a.ProjectID, Bindings: []models.AutomationBinding{b}},
			Binding: b, ActivityType: "publish_to_channel",
			ActivityKey: key, EventKey: key + ":" + string(transition),
			Resources: alertAutomationResources(a.ID, nil, nil), FromNodeID: i.fromNodeID, ToNodeID: p.NodeID,
			Transition: transition, ActivityStatus: models.AutomationActivityRunning,
		}
		switch transition {
		case models.AutomationTransitionCompleted:
			e.ActivityStatus = models.AutomationActivityCompleted
			e.ToNodeID, err = automationTargetNodeIDByRole(ctx, c, a.ProjectID, p.AutomationID, p.VersionID, p.NodeID, "completed")
			if err != nil {
				return err
			}
		case models.AutomationTransitionFailed:
			e.ActivityStatus = models.AutomationActivityFailed
		}
		meta, _ := json.Marshal(map[string]any{
			"destination": p.Target.ID, "platform": p.Target.Platform, "revision": p.Revision,
			"attempts": p.Attempts, "error": a.ProcessingError,
		})
		e.MetadataJSON = string(meta)
		_, _, err = recordProjectionEventWithExecutor(ctx, c, e)
		return err
	}
	// A graph can be removed while the router is in flight. Preserve its receipt.
	if transition != models.AutomationTransitionEntered && len(p.Attempts) > 0 {
		return nil
	}
	return errReviewChanged
}

func requeuePublication(ctx context.Context, c *sql.Conn, a *models.Alert) error {
	p := a.Publication
	items, err := alertAutomationWorkItems(ctx, c, a.ProjectID, a.ID)
	if err != nil {
		return err
	}
	if len(items) != 1 || items[0].automationID != p.AutomationID || items[0].versionID != p.VersionID || items[0].fromNodeID != p.NodeID {
		return errReviewChanged
	}
	// Supersede the live failure on the publishing node without overwriting
	// the failed attempt or counting the retry as a successful publication.
	b := models.AutomationBinding{AutomationID: p.AutomationID, VersionID: p.VersionID, NodeID: p.NodeID, WorkItemID: items[0].workItemID}
	key := "alert:" + a.ID + ":retry:" + a.Claimant
	_, _, err = recordProjectionEventWithExecutor(ctx, c, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: a.ProjectID, Bindings: []models.AutomationBinding{b}}, Binding: b,
		ActivityKey: key, ActivityType: "publication_requeued", ActivityStatus: models.AutomationActivityCancelled,
		EventKey: key, FromNodeID: p.NodeID, ToNodeID: p.InboxID, Transition: models.AutomationTransitionEntered,
		Resources: alertAutomationResources(a.ID, nil, nil),
	})
	return err
}

func returnPublicationForReview(ctx context.Context, c *sql.Conn, a *models.Alert) error {
	p := a.Publication
	items, err := alertAutomationWorkItems(ctx, c, a.ProjectID, a.ID)
	if err != nil {
		return err
	}
	if len(items) != 1 || items[0].automationID != p.AutomationID || items[0].versionID != p.VersionID {
		return errReviewChanged
	}
	var gate string
	if err := c.QueryRowContext(ctx, `SELECT source_node_id FROM automation_edges WHERE project_id=? AND automation_id=? AND version_id=? AND target_node_id=?`, a.ProjectID, p.AutomationID, p.VersionID, p.InboxID).Scan(&gate); err != nil {
		return err
	}
	b := models.AutomationBinding{AutomationID: p.AutomationID, VersionID: p.VersionID, NodeID: gate, WorkItemID: items[0].workItemID}
	key := "alert:" + a.ID + ":revoke:" + p.Revision
	_, _, err = recordProjectionEventWithExecutor(ctx, c, persistence.AutomationProjectionEvent{Context: models.AutomationContext{ProjectID: a.ProjectID, Bindings: []models.AutomationBinding{b}}, Binding: b,
		ActivityKey: key, ActivityType: "human_decision", ActivityStatus: models.AutomationActivityCompleted, EventKey: key, FromNodeID: items[0].fromNodeID, ToNodeID: gate, Transition: models.AutomationTransitionWaiting,
		Resources: alertAutomationResources(a.ID, nil, nil)})
	return err
}

// Only an outstanding position for this publication's own graph version can
// be cancelled. Completed work and earlier delivery attempts remain historical.
func cancelDeletedPublications(ctx context.Context, conn *sql.Conn, predicate string, args []any) ([]persistence.AutomationProjectionEvent, error) {
	rows, err := conn.QueryContext(ctx, `SELECT a.project_id, a.id, w.automation_id, w.origin_version_id, w.id, p.node_id
 FROM (SELECT project_id, id, publication_json FROM alerts WHERE `+predicate+` AND publication_json IS NOT NULL) a
 JOIN automation_work_items w ON w.project_id=a.project_id AND w.work_item_key='alert:' || a.id
  AND w.automation_id=json_extract(a.publication_json,'$.automation_id')
  AND w.origin_version_id=json_extract(a.publication_json,'$.version_id')
 JOIN automation_work_item_positions p ON p.work_item_id=w.id
 WHERE w.status IN ('active','waiting','blocked','failed')`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []persistence.AutomationProjectionEvent
	for rows.Next() {
		var project, id string
		var b models.AutomationBinding
		if err := rows.Scan(&project, &id, &b.AutomationID, &b.VersionID, &b.WorkItemID, &b.NodeID); err != nil {
			return nil, err
		}
		key := "alert:" + id + ":deleted"
		pending = append(pending, persistence.AutomationProjectionEvent{
			Context: models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{b}}, Binding: b,
			ActivityKey: key, ActivityType: "publication_deleted", ActivityStatus: models.AutomationActivityCancelled,
			Resources: alertAutomationResources(id, nil, nil), EventKey: key, FromNodeID: b.NodeID, Transition: models.AutomationTransitionCancelled,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, event := range pending {
		if _, _, err := recordProjectionEventWithExecutor(ctx, conn, event); err != nil {
			return nil, err
		}
	}
	return pending, nil
}

type carriedPublication struct {
	alert    *models.Alert
	producer models.AutomationBinding
}

// A graph save replaces every node ID. Move only outstanding reviews whose
// producer, approval path and publishing destination still exist. The deletion
// trigger dismisses everything left on the old version.
func carryPublicationReviews(ctx context.Context, c *sql.Conn, in persistence.AutomationSaveWrite, nodes, tasks map[string]string) ([]carriedPublication, error) {
	rows, err := c.QueryContext(ctx, `SELECT `+alertSelectColumns+` FROM alerts
        WHERE publication_json IS NOT NULL AND project_id=? AND decision_state IN ('pending','approved') AND processing_state='unclaimed'
          AND json_extract(publication_json,'$.automation_id')=? AND json_extract(publication_json,'$.version_id')=?`, in.ProjectID, in.AutomationID, in.ExpectedCurrentGraphID)
	if err != nil {
		return nil, err
	}
	var candidates []*models.Alert
	for rows.Next() {
		a, err := scanAlert(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, a)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var kept []carriedPublication
	for _, a := range candidates {
		p := a.Publication
		nonce, _, _ := strings.Cut(p.Revision, ".")
		if a.SourceTaskID == nil || publicationRevision(a.Body, p, nonce) != p.Revision {
			continue
		}
		var key, inboxKey, publishKey string
		err := c.QueryRowContext(ctx, `SELECT producer.node_key, inbox.node_key, pub.node_key
            FROM automation_definition_resources r JOIN automation_nodes producer ON producer.id=r.node_id
            JOIN automation_nodes inbox ON inbox.version_id=r.version_id AND inbox.id=?
            JOIN automation_nodes pub ON pub.version_id=r.version_id AND pub.id=?
            JOIN automation_nodes next ON next.version_id=? AND next.node_key=pub.node_key
              AND coalesce(json_extract(next.config_json,'$.destination_mode'),'fixed')=coalesce(json_extract(pub.config_json,'$.destination_mode'),'fixed')
              AND coalesce(json_extract(next.config_json,'$.thread_id'),'')=coalesce(json_extract(pub.config_json,'$.thread_id'),'')
              AND (json_extract(pub.config_json,'$.destination_mode')='matching'
                   OR json_extract(next.config_json,'$.destination') IS json_extract(pub.config_json,'$.destination'))
            WHERE r.project_id=? AND r.automation_id=? AND r.version_id=? AND r.resource_type='task' AND r.resource_id=?`, p.InboxID, p.NodeID, in.GraphID, a.ProjectID, p.AutomationID, p.VersionID, *a.SourceTaskID).Scan(&key, &inboxKey, &publishKey)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if tasks[key] != *a.SourceTaskID {
			continue
		}
		_, _, inbox, found, err := alertHandoffNodeIDs(ctx, c, a.ProjectID, p.AutomationID, in.GraphID, nodes[key])
		if err != nil {
			return nil, err
		}
		if !found || inbox != nodes[inboxKey] {
			continue
		}
		node, err := automationTargetNodeIDByRole(ctx, c, a.ProjectID, p.AutomationID, in.GraphID, inbox, "publish_to_channel")
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if node != nodes[publishKey] {
			continue
		}
		// Retain the reviewed snapshot. Approval and dispatch still check the live
		// address and sender against it. Stale browser requests must refresh.
		p.VersionID, p.InboxID, p.NodeID, p.AutomationName = in.GraphID, inbox, node, in.Candidate.Name
		p.Revision = publicationRevision(a.Body, p, persistence.NewID())
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		if _, err = c.ExecContext(ctx, `UPDATE alerts SET publication_json=?,updated_at=CURRENT_TIMESTAMP WHERE project_id=? AND id=?`, string(raw), a.ProjectID, a.ID); err != nil {
			return nil, err
		}
		kept = append(kept, carriedPublication{alert: a, producer: models.AutomationBinding{AutomationID: p.AutomationID, VersionID: p.VersionID, NodeID: nodes[key]}})
	}
	return kept, nil
}
