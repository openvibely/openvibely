package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// ConfigureConnections runs before handing out router copies. Converted
// providers require an explicit policy. Existing providers retain their gates.
func (r *ChannelMessageRouter) ConfigureConnections(store persistence.ChannelStore, m *channel.Manager, policy channel.Policy) {
	r.connections, r.manager, r.policy = store, m, policy
}

func (r *ChannelMessageRouter) SetSteeringInputs(inputs persistence.ThreadInputStore) {
	r.steeringInputs = inputs
}

func (r *ChannelMessageRouter) ForWork(task string, execution ...string) *ChannelMessageRouter {
	if r == nil {
		return nil
	}
	out := *r
	out.task = task
	if len(execution) > 0 {
		out.execution = execution[0]
	}
	return &out
}
func (r *ChannelMessageRouter) withXAccount(account string) *ChannelMessageRouter {
	if r != nil {
		r.xAccount = account
	}
	return r
}
func (r *ChannelMessageRouter) workOrigin(ctx context.Context) (channel.Origin, error) {
	if r == nil || r.connections == nil {
		return channel.Origin{}, nil
	}
	return r.connections.WorkOrigin(ctx, r.task, r.execution)
}

// FollowupContext pins the caller's verified conversation before switching tasks.
func (r *ChannelMessageRouter) FollowupContext(ctx context.Context, reply ChannelReplyContext) (context.Context, error) {
	if reply.ConnectionID == "" || strings.HasPrefix(reply.ConnectionID, "legacy:") {
		return ctx, nil
	}
	if r == nil {
		return ctx, channel.ErrUnavailable
	}
	o, err := r.workOrigin(ctx)
	if err != nil {
		return ctx, err
	}
	if o.ConnectionID != reply.ConnectionID || reply.Source != "" && o.Provider != reply.Source || o.Conversation == "" {
		return ctx, channel.ErrUnavailable
	}
	return persistence.WithFollowupOrigin(ctx, o), nil
}

func (r *ChannelMessageRouter) routeSend(ctx context.Context, project string, req SendMessageRequest, t resolvedMessageTarget) (res SendMessageResult) {
	id := t.ConnectionID
	if req.ConnectionID != "" {
		if id != "" && id != req.ConnectionID {
			return beforeSendError("target connection mismatch")
		}
		id = req.ConnectionID
	}
	defer func() { res.ConnectionID = id }()
	fail := beforeSendError(channel.ErrUnavailable.Error())
	o := channel.Origin{Project: project, Provider: t.Platform}
	if r.connections != nil {
		var work channel.Origin
		var err error
		if t.original != nil {
			work = *t.original
		} else {
			work, err = r.workOrigin(ctx)
		}
		if err != nil || work.ConnectionID != "" && work.Project != project {
			return fail
		}
		if work.Provider == t.Platform {
			if id != "" && id != work.ConnectionID {
				return fail
			}
			id = work.ConnectionID
		}
		o, err = r.connections.Resolve(ctx, project, t.Platform, id)
		if err != nil {
			return fail
		}
		id = o.ConnectionID
		if work.Provider == t.Platform {
			var ok bool
			o, ok = work.WithCurrentRevision(o)
			if !ok {
				return fail
			}
		}
	} else if id != "" {
		return fail
	}
	p, _ := models.PrincipalFromContext(ctx)
	o.Principal = p.UserID
	if o.Principal == "" && r.authOff {
		o.Principal = models.BootstrapUserID
	}
	a := channel.Action{Origin: o, Operation: "send", Kind: t.TargetKind, Target: t.TargetID, Thread: t.ThreadID, Body: req.Message, Subject: strings.TrimSpace(req.Subject)}
	if t.original != nil {
		a = o.OriginalReply(r.task, o.Principal, req.Message)
	} else {
		if t.Platform == "x" {
			a.OperationID = req.OperationID
		}
		if a.Subject == "" && persistence.ChannelPublication(ctx) == nil {
			a.Subject = t.DefaultSubject
		}
	}
	a.ExecutionID = r.execution
	if o.Assignment != 0 {
		if t.Platform == "x" && r.xAccount != "" && (o.Account != r.xAccount || o.Sender == "") {
			return fail
		}
		// A direct publication must identify its sending connection.
		if t.DirectTarget && t.ConnectionID == "" {
			return fail
		}
		if t.original == nil && models.ValidateChannelThreadID(t.Platform, t.TargetKind, t.ThreadID) != nil {
			return fail
		}
		// X replies are split at dispatch using the exact approved text.
		if a.Operation != "reply" {
			if problem := outboundContentError(t.Platform, t.TargetKind, req.Message); problem != "" {
				return beforeSendError(problem)
			}
		}
		var result channel.Result
		if r.scheduledRun && (channel.IsBot(t.Platform) || t.Platform == "x" && a.Kind == "account" && a.Target == "me") && persistence.ChannelPublication(ctx) == nil && persistence.IssueDispatch(ctx) == nil {
			// Claim the initial attempt too. Retry only confirmed unsent parts.
			deliveryID := persistence.NewID()
			if err := r.connections.Queue(ctx, deliveryID, a, time.Now()); err != nil {
				return fail
			}
			defer func() { res.DeliveryID = deliveryID }()
			var err error
			result, err = r.runDelivery(ctx, deliveryID)
			if err != nil {
				return SendMessageResult{Error: "Scheduled delivery recorded. Check delivery status before resending."}
			}
			if result.PendingReview {
				return SendMessageResult{Queued: true, Error: channel.ErrReview.Error()}
			}
			if !deliveryRetryDue(time.Now(), result).IsZero() {
				return SendMessageResult{Queued: true}
			}
		} else {
			result = r.sendBound(ctx, a, nil)
			if result.NextPart > 0 && result.CanRetryDelivery() {
				if deliveryID, err := r.queueRemaining(ctx, a, result); err == nil {
					return SendMessageResult{DeliveryID: deliveryID, Queued: true}
				}
			}
		}
		if result.PendingReview {
			return SendMessageResult{Error: channel.ErrReview.Error()}
		}
		if message := result.RejectionMessage(); message != "" {
			return SendMessageResult{deliveryReport: true, Error: message, SafeToRetry: result.Blocked && result.MessageID == "" && result.NextPart == 0}
		}
		if result.Blocked && result.MessageID == "" {
			return beforeSendError("channel delivery blocked before sending")
		}
		if result.NextPart > 0 {
			return SendMessageResult{deliveryReport: true, Error: result.Progress().Report("unknown", result.RetryAfter > 0)}
		}
		if !result.OK {
			return SendMessageResult{SafeToRetry: result.SafeToRetry, MessageID: result.MessageID, Error: "channel delivery blocked or unconfirmed"}
		}
		return SendMessageResult{OK: true, MessageID: result.MessageID}
	}
	if channel.IsBot(t.Platform) && r.ManagedBots() {
		return fail
	}
	if t.Platform == "email" {
		return beforeSendError("Select an assigned Email mailbox")
	}
	if r.policy != nil && r.policy(ctx, a) != nil {
		return fail
	}
	if id != "" {
		current, err := r.connections.Resolve(ctx, project, t.Platform, id)
		if err != nil || !current.Matches(o) {
			return fail
		}
	}
	return r.dispatch(context.WithValue(ctx, legacyDispatchKey{}, o), req, t)
}

// Keep the active organization, but never transfer a reviewer's privileges to the sender.
func withChannelActor(ctx context.Context, user string) context.Context {
	p, _ := models.PrincipalFromContext(ctx)
	return models.WithPrincipal(ctx, models.Principal{UserID: user, OrgID: p.OrgID})
}

func (r *ChannelMessageRouter) sendBound(ctx context.Context, a channel.Action, renew func(context.Context, channel.Origin) error) channel.Result {
	o := a.Origin
	if r.manager == nil || r.connections == nil || r.policy == nil || o.Assignment == 0 || o.Principal == "" || o.ConnectionID == "" || a.Target == "" {
		return channel.Result{Blocked: true}
	}
	ctx = withChannelActor(ctx, o.Principal)
	if o.Provider == "github" && r.native != nil && persistence.ChannelReview(ctx) != "" {
		return r.native.reviewGitHub(ctx, a)
	}
	var checkErr error
	result := r.manager.Send(ctx, a, func(ctx context.Context, a channel.Action) error {
		// Manager invokes this after all waits. Check ownership last, since
		// permission checks can themselves block.
		checkErr = r.authorizeDelivery(ctx, a)
		if checkErr == nil && renew != nil {
			checkErr = renew(ctx, a.Origin)
		}
		if checkErr == nil {
			checkErr = r.policy(ctx, a)
			if checkErr != nil && !errors.Is(checkErr, channel.ErrReview) {
				checkErr = authz.ErrDenied
			}
		}
		if d := persistence.IssueDispatch(ctx); checkErr == nil && d != nil && !d.Dispatched {
			checkErr = authz.ErrDenied
		}
		return checkErr
	})
	if errors.Is(checkErr, channel.ErrReview) {
		return channel.Result{Blocked: true, PendingReview: true}
	}
	if checkErr != nil {
		return preSendFailure(checkErr)
	}
	if d := persistence.IssueDispatch(ctx); d != nil && d.Dispatched {
		d.ConfirmedUnsent = !result.OK && result.MessageID == "" && len(result.Data) == 0 && (result.Blocked || result.SafeToRetry)
	}
	return result
}

// Called after rate-limit waits and lease renewal, immediately before the write.
func (r *ChannelMessageRouter) authorizeDelivery(ctx context.Context, a channel.Action) error {
	if a.ExecutionID != "" && r.steeringInputs != nil {
		if err := CheckSteeringParticipants(ctx, r.steeringInputs, a.ExecutionID); err != nil {
			return err
		}
	}
	o := a.Origin
	if err := r.requireProject(ctx, o.Project, authz.Edit); err != nil {
		return err
	}
	live, err := r.connections.Resolve(ctx, o.Project, o.Provider, o.ConnectionID)
	if err != nil {
		return err
	}
	if _, ok := o.WithCurrentRevision(live); !ok {
		return channel.ErrUnavailable
	}
	if live.Revision != o.Revision {
		return channel.ErrConfigChanged
	}
	return nil
}

// ReloadConnections reconciles a complete revision snapshot after startup,
// credential rotation, revocation or local services resume.
func (r *ChannelMessageRouter) ReloadConnections(ctx context.Context) error {
	if r.manager == nil || r.connections == nil {
		return channel.ErrUnavailable
	}
	// Reload stops every omitted listener. Read the full local inventory without
	// inheriting the caller's visibility filters, but honor request cancellation.
	inventory, cancel := context.WithCancel(persistence.WithServerMaintenance(context.Background()))
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	all, err := r.connections.Desired(inventory)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	listeners := all[:0]
	for _, c := range all {
		if c.CredentialRef == "native:deleted" || c.Provider == "webhook" || c.Provider == "github" && strings.HasPrefix(c.CredentialRef, "native:") {
			continue
		}
		if c.Provider == "email" && c.CredentialRef == "channel_mailboxes" || c.CredentialRef == "channel_bots" {
			if !c.Enabled || r.native == nil {
				continue
			}
			assigned, err := r.native.db.MailboxAssigned(inventory, c)
			if err != nil {
				return err
			}
			if !assigned {
				continue
			}
		}
		listeners = append(listeners, c)
	}
	if err := r.manager.Reload(listeners); err != nil {
		return err
	}
	if r.native != nil {
		r.native.mailStarts.Range(func(id, _ any) bool {
			if r.manager.Status(id.(string), 0).State == "stopped" {
				r.native.mailStarts.Delete(id)
			}
			return true
		})
	}
	return nil
}

// Receive is called after adapter authenticity checks. Verify must apply the
// existing installation, verified sender and Run as checks for this project.
func (r *ChannelMessageRouter) Receive(ctx context.Context, e channel.Event, verify func(context.Context, channel.Origin) (models.Principal, error), work func(context.Context, persistence.Tx, channel.Origin) (string, error)) (bool, error) {
	if r.connections == nil || r.manager == nil || verify == nil || r.policy == nil || work == nil {
		return false, authz.ErrDenied
	}
	origins, err := r.connections.InboundAssignments(persistence.WithServerMaintenance(ctx), e.Origin.ConnectionID, e.Origin.Conversation)
	if err != nil {
		return false, err
	}
	var accepted, eligible bool
	var failures []error
	for _, o := range origins {
		if o.Account != e.Origin.Account || o.Scope != e.Origin.Scope || o.Provider != e.Origin.Provider || e.Origin.Sender == "" || !channel.Supports(o.Provider, "ingest", e.TargetKind) {
			return false, authz.ErrDenied
		}
		ok, err := r.receiveProject(ctx, e, o, verify, work)
		if errors.Is(err, authz.ErrDenied) || errors.Is(err, persistence.ErrProjectDenied) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		eligible = true
		accepted = accepted || ok
	}
	if !eligible && len(failures) == 0 {
		return false, authz.ErrDenied
	}
	return accepted, errors.Join(failures...)
}

func (r *ChannelMessageRouter) receiveProject(ctx context.Context, e channel.Event, o channel.Origin, verify func(context.Context, channel.Origin) (models.Principal, error), work func(context.Context, persistence.Tx, channel.Origin) (string, error)) (bool, error) {
	o.Sender, o.Parent, o.TargetKind = e.Origin.Sender, e.Origin.Parent, e.TargetKind
	o.AdmissionTarget = e.Route
	if o.AdmissionTarget == "" {
		o.AdmissionTarget = o.Conversation
	}
	principal, err := verify(ctx, o)
	if err != nil {
		return false, err
	}
	if principal.UserID == "" {
		return false, authz.ErrDenied
	}
	o.Principal = principal.UserID
	ctx = models.WithUserAction(models.WithPrincipal(ctx, principal))
	if err := r.requireProject(ctx, o.Project, authz.Edit); err != nil {
		return false, err
	}
	if err := r.policy(ctx, channel.Action{Origin: o, Operation: "ingest", Kind: e.TargetKind, Target: o.AdmissionTarget}); err != nil {
		if !errors.Is(err, channel.ErrUnavailable) {
			return false, err
		}
		return false, authz.ErrDenied
	}
	e.Origin = o
	return r.connections.Accept(ctx, e, func(tx persistence.Tx) (string, error) { return work(ctx, tx, o) })
}

// Move a synchronous send to the durable queue only when a later part was
// explicitly rejected. Keep the full reviewed content for reauthorization.
func (r *ChannelMessageRouter) queueRemaining(ctx context.Context, a channel.Action, result channel.Result) (string, error) {
	id := persistence.NewID()
	a.Progress = result.Progress()
	ctx = withChannelActor(context.WithoutCancel(ctx), a.Origin.Principal)
	return id, r.connections.Queue(ctx, id, a, deliveryRetryDue(time.Now(), result))
}

// The delivery claim is independent of the connection runtime lease.
func (r *ChannelMessageRouter) DeliverJob(ctx context.Context, id string) error {
	_, err := r.runDelivery(ctx, id)
	return err
}

func (r *ChannelMessageRouter) runDelivery(ctx context.Context, id string) (channel.Result, error) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	return r.deliverJobResult(ctx, id, ticker.C)
}

func (r *ChannelMessageRouter) deliverJobResult(ctx context.Context, id string, ticks <-chan time.Time) (channel.Result, error) {
	if r.connections == nil || r.manager == nil || r.policy == nil {
		return channel.Result{}, channel.ErrUnavailable
	}
	a, claim, err := r.connections.Claim(ctx, id)
	if err != nil {
		return channel.Result{}, err
	}
	if a.DeliveryReview != "" {
		ctx = persistence.WithChannelReview(ctx, a.DeliveryReview)
	}
	if a.Progress.PublicationID != "" {
		ctx = persistence.WithPublication(ctx, &models.Alert{ProjectID: a.Origin.Project, ID: a.Progress.PublicationID, Claimant: a.Progress.PublicationClaim})
	}
	work, cancel := context.WithCancelCause(persistence.WithDeliveryClaim(ctx, id, claim))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-work.Done():
				return
			case <-ticks:
				if err := r.connections.RenewDelivery(work, id, claim); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	defer func() {
		cancel(nil)
		<-done
	}()

	result := r.dispatchDelivery(work, a, func(ctx context.Context, o channel.Origin) error {
		err := r.connections.RenewDeliveryForDispatch(ctx, id, claim, o)
		// Denials and configuration edits are pre-send outcomes. A runtime
		// reload can also cancel the attempt without losing the job claim.
		attemptCanceled := ctx.Err() != nil && errors.Is(err, context.Canceled)
		if err != nil && !attemptCanceled && !errors.Is(err, authz.ErrDenied) && !errors.Is(err, channel.ErrConfigChanged) {
			cancel(err)
		}
		return err
	})
	if err := context.Cause(work); err != nil {
		// Do not commit after ownership loss. Recovery quarantines abandoned sends.
		return result, err
	}
	if result.PendingReview && a.Origin.Provider == "x" && a.Operation == "send" && a.Kind == "account" && a.Target == "me" {
		// Authorize already released this claim when it created the Alert.
		return result, nil
	}
	err = r.connections.Finish(work, id, claim, result, deliveryRetryDue(time.Now(), result))
	if err == nil && r.alerts != nil {
		if a.Progress.PublicationID != "" {
			r.alerts.publishProjectAlert(a.Origin.Project, a.Progress.PublicationID)
		}
		if a.DeliveryReview != "" {
			r.alerts.publishProjectAlert(a.Origin.Project, a.DeliveryReview)
		}
	}
	return result, err
}

// Classify failures only before dispatch. A provider's empty result is uncertain.
func preSendFailure(err error) channel.Result {
	if errors.Is(err, authz.ErrDenied) || errors.Is(err, channel.ErrUnavailable) {
		return channel.Result{Blocked: true}
	}
	return channel.Result{SafeToRetry: true}
}

func (r *ChannelMessageRouter) dispatchDelivery(ctx context.Context, a channel.Action, renew func(context.Context, channel.Origin) error) channel.Result {
	o := a.Origin
	// Background deliveries have no session. Resolve scope from the stored project.
	if p, _ := models.PrincipalFromContext(ctx); p.OrgID == "" && r.access != nil {
		project, err := r.access.store.Get(persistence.WithServerMaintenance(ctx), o.Project)
		if err != nil {
			return preSendFailure(err)
		}
		if project == nil || project.OrgID == "" {
			return channel.Result{Blocked: true}
		}
		ctx = models.WithPrincipal(ctx, models.Principal{UserID: o.Principal, OrgID: project.OrgID})
	}
	live, err := r.connections.Resolve(ctx, o.Project, o.Provider, o.ConnectionID)
	if err != nil {
		return preSendFailure(err)
	}
	var ok bool
	a.Origin, ok = o.WithCurrentRevision(live)
	if !ok {
		return preSendFailure(channel.ErrUnavailable)
	}
	return r.sendBound(ctx, a, renew)
}

const defaultDeliveryRetryDelay = time.Minute

func deliveryRetryDue(now time.Time, result channel.Result) time.Time {
	if !result.CanRetryDelivery() {
		return time.Time{}
	}
	delay := result.RetryAfter
	if delay <= 0 {
		delay = defaultDeliveryRetryDelay
	}
	// SQLite stores whole seconds. Round up so the provider window has elapsed.
	due := now.Add(delay)
	if due.Nanosecond() != 0 {
		due = due.Truncate(time.Second).Add(time.Second)
	}
	return due
}

// HandleReply returns true even on a blocked managed reply: the singleton must
// never be tried as a fallback. Preserve legacy formatting and response switches.
func (r *ChannelMessageRouter) HandleReply(ctx context.Context, task *models.Task, reply ChannelReplyContext, body, problem string) bool {
	// Queued web turns carry an explicit source. Claim them even if the
	// router is unavailable so a legacy sender can't notify the task creator.
	// Channel retries clear Source to resolve their saved execution origin.
	if reply.Source == models.TaskOriginWeb {
		return true
	}
	if r == nil || r.connections == nil {
		return reply.ConnectionID != ""
	}
	o, err := r.workOrigin(ctx)
	if err != nil {
		return true
	}
	provider := reply.Source
	if provider == "" {
		provider = task.CreatedVia
	}
	if o.ConnectionID != "" {
		if o.Project != task.ProjectID || reply.ConnectionID != "" && reply.ConnectionID != o.ConnectionID || reply.Source != "" && reply.Source != o.Provider {
			return true
		}
		if problem != "" {
			body = problem
		}
		if o.Provider == "x" && problem != "" {
			return true
		}
		a := channel.Action{ExecutionID: r.execution, Origin: o, Operation: "reply", Kind: o.TargetKind, Target: o.Conversation, Thread: o.Parent, Body: body}
		if o.Provider == "email" {
			a.Subject = o.EmailSubject
		}
		if r.execution != "" {
			id := "reply:" + r.execution
			if r.connections.Queue(ctx, id, a, time.Now()) == nil {
				_ = r.DeliverJob(ctx, id)
			}
		}
		return true
	}
	// A manual follow-up has no execution origin. Never retry it through
	// an older singleton sender, even after the connection is disabled.
	if r.task != "" && r.execution != "" && task.Category != models.CategoryChat && reply.Source == "" {
		if original, err := r.connections.Origin(ctx, "task", r.task); err != nil || original.ConnectionID != "" {
			return true
		}
	}
	if reply.ConnectionID != "" && !strings.HasPrefix(reply.ConnectionID, "legacy:") {
		return true
	}
	if r.ManagedBots() && channel.IsBot(provider) {
		return true
	}
	if len(channel.Capabilities(provider)) == 0 {
		return false
	}
	live, err := r.connections.Resolve(ctx, task.ProjectID, provider, reply.ConnectionID)
	if err != nil || live.Assignment != 0 || live.Provider == "x" && live.Account != "" && live.Account != reply.XAccountID {
		return true
	}
	return r.policy != nil && r.policy(ctx, channel.Action{Origin: live, Operation: "reply", Body: body}) != nil
}

// RunDeliveryPass processes a bounded page of due jobs. Claims are exclusive
// across processes. Do not start this worker until native policy is installed.
func (r *ChannelMessageRouter) RunDeliveryPass(ctx context.Context) error {
	if r.connections == nil || r.policy == nil || r.manager == nil {
		return channel.ErrUnavailable
	}
	ids, err := r.connections.Due(ctx)
	if err != nil {
		return err
	}
	var first error
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := r.DeliverJob(ctx, id); err != nil && err != channel.ErrUnavailable && first == nil {
			first = err
		}
	}
	return first
}

func (r *ChannelMessageRouter) Permissions(ctx context.Context, project string, changes []channel.Changes, save bool) ([]channel.Snapshot, error) {
	if r == nil || r.connections == nil || r.requireProject(ctx, project, authz.Manage) != nil {
		return nil, authz.ErrDenied
	}
	ctx = channel.WithVerifiedIdentities(ctx, map[channel.IdentityKey]channel.IdentityProfile{})
	if r.ManagedBots() || r.xAccounts != nil {
		var err error
		ctx, err = r.validatePermissionMembers(ctx, project, changes, save, false)
		if err != nil {
			return nil, err
		}
	}
	for _, change := range changes {
		if change.Provider == "github" && len(change.Edits) > 0 {
			var err error
			ctx, err = r.validateGitHubSenders(ctx, project, change)
			if err != nil {
				return nil, err
			}
		}
	}
	return r.connections.Permissions(ctx, project, changes, save)
}

// ReviewChannelAction is called only by the human Alerts decision handler.
func (r *ChannelMessageRouter) ReviewChannelAction(ctx context.Context, project, id, state string) (bool, error) {
	if r == nil || r.connections == nil {
		return false, nil
	}
	review, handled, err := r.connections.Review(ctx, project, id, state)
	if err != nil || !handled || state != "approved" {
		return handled, err
	}
	if review.DeliveryID != "" {
		// Approval already made the job due. A background worker may claim it first.
		err := r.DeliverJob(ctx, review.DeliveryID)
		if errors.Is(err, channel.ErrUnavailable) {
			err = nil
		}
		return true, err
	}
	ctx = persistence.WithChannelReview(ctx, id)
	var result channel.Result
	if review.Issue != nil {
		result, err = r.sendReviewedIssue(ctx, review)
	} else {
		result = r.sendBound(ctx, review.Action, nil)
		if result.NextPart > 0 && result.CanRetryDelivery() {
			if _, err = r.queueRemaining(ctx, review.Action, result); err == nil {
				return true, nil
			}
		}
	}
	return true, errors.Join(err, r.connections.FinishReview(context.WithoutCancel(ctx), id, result))
}

// LegacyAllowed prevents a singleton listener or completion callback from
// taking over a converted (including revoked) project/provider assignment.
func (r *ChannelMessageRouter) LegacyAllowed(ctx context.Context, project, provider string) bool {
	if r.ManagedBots() && channel.IsBot(provider) {
		return false
	}
	if r == nil || r.connections == nil {
		return true
	}
	o, err := r.connections.Resolve(ctx, project, provider, "")
	return err == nil && o.Assignment == 0
}
func (r *ChannelMessageRouter) WebhookAllowed(ctx context.Context, project, endpoint string) bool {
	if r == nil || r.connections == nil {
		return true
	}
	o, err := r.connections.ResolveWebhook(ctx, project, endpoint)
	if err != nil {
		return false
	}
	if o.Assignment == 0 {
		return true
	}
	p, _ := models.PrincipalFromContext(ctx)
	o.Principal = p.UserID
	o.Sender = endpoint
	return o.Account == endpoint && r.policy != nil && r.policy(ctx, channel.Action{Origin: o, Operation: "ingest", Kind: "endpoint", Target: endpoint}) == nil
}

// Singleton senders are transport implementations, never an alternate public
// authorization path. Require the project resolved by routeSend in production.
type legacyDispatchKey struct{}

func (r *ChannelMessageRouter) permitsSingletonSend(ctx context.Context, provider string) bool {
	if r == nil || r.connections == nil {
		return true
	}
	o, ok := ctx.Value(legacyDispatchKey{}).(channel.Origin)
	return ok && o.Provider == provider && o.Assignment == 0 && r.requireProject(ctx, o.Project, authz.Edit) == nil && r.LegacyAllowed(ctx, o.Project, provider)
}
