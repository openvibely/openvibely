package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type xRuntime struct {
	*XAccounts
	c           channel.Connection
	opts        xAccountConfig
	inboxReady  chan struct{}
	budgetCheck chan struct{}
	lease       string
	ended       chan error
	connected   chan struct{}
	bearerID    string
}

func (x *XAccounts) open(ctx context.Context, c channel.Connection) (channel.Runtime, error) {
	r := &xRuntime{XAccounts: x, c: c, budgetCheck: make(chan struct{}, 1), inboxReady: make(chan struct{}, 1), ended: make(chan error, 1), connected: make(chan struct{}, 1)}
	if json.Unmarshal([]byte(c.Config), &r.opts) != nil || !xNumeric.MatchString(c.Account) {
		return nil, channel.ErrTerminal
	}
	g, t, err := x.token(ctx, c)
	if err != nil {
		return nil, err
	}
	if !t.valid(r.opts.Scopes) || g.C.Scope != c.Scope {
		return nil, channel.ErrTerminal
	}
	return r, nil
}
func (r *xRuntime) Identity() (string, string) { return r.c.Scope, r.c.Account }
func (r *xRuntime) Close()                     { r.leaveStream() }

// Intake can degrade independently of the account's outbound runtime.
func (r *xRuntime) Run(ctx context.Context, gen channel.Generation) error {
	ctx = persistence.WithMaintenanceOrg(ctx, r.c.OwnerID)
	r.lease = gen.Lease
	if r.opts.Intake {
		defer func() { _ = r.db.XGap(context.WithoutCancel(ctx), r.c) }()
	}
	defer r.setFallback("", time.Time{}, false)
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	var retryAt time.Time
	var recovery xGapRecovery
	pollHealthy, catchUp, pollStopped := false, false, false
	var retry, pollTimer <-chan time.Time
	reason := ""
	attempt := 0
	joined, listening := false, false
	fallback := func(err error) {
		r.leaveStream()
		joined = false
		catchUp = true
		recovery.retry = nil
		_ = r.db.XGap(ctx, r.c)
		reason = "X Activity stream unavailable"
		wait, retryable := xRetryWait(attempt, err)
		attempt++
		switch {
		case errors.Is(err, errXNoBearer):
			retryAt = time.Time{}
			retry = nil
			reason = "App bearer token missing"
			r.setFallback(reason, retryAt, pollHealthy)
			return
		case errors.Is(err, errXStreamDenied), errors.Is(err, errXUnauthorized):
			reason = "X Activity access or subscription unavailable"
			wait = 15 * time.Minute
		case !retryable:
			retryAt, retry = time.Time{}, nil
			reason = "X Activity request rejected. Check configuration and reconnect"
			r.setFallback(reason, retryAt, pollHealthy)
			return
		}
		retryAt = time.Now().Add(wait)
		retry = time.After(wait)
		r.setFallback(reason, retryAt, pollHealthy)
		if errors.Is(err, errXStreamDenied) || errors.Is(err, errXUnauthorized) {
			r.streamAlert(ctx, xStreamAuth, true)
		}
	}
	for {
		g, e := r.db.XLoad(ctx, r.c.ID)
		if e != nil {
			return e
		}
		if g.C.Revision != r.c.Revision || !g.C.Enabled {
			return channel.ErrConflict
		}
		enabled, err := r.intakeAllowed(ctx, g)
		if err != nil {
			return err
		}
		if !enabled {
			r.leaveStream()
			r.setFallback("", time.Time{}, false)
			r.streamAlert(ctx, xStreamAuth, false)
			if r.opts.Intake && xBudgetExhausted(g) {
				_ = r.db.XGap(ctx, r.c)
			}
			// A replacement runtime starts detached but may inherit an active
			// subscription from before reauthorization or a process restart.
			if e = r.waitForIntake(ctx, gen, g, tick.C); e != nil {
				return e
			}
			listening, joined = false, false
			retry, pollTimer = nil, nil
			pollHealthy, catchUp, pollStopped = false, false, false
			recovery = xGapRecovery{}
			attempt = 0
			continue
		}
		if !listening {
			// Serve saved polls before spending the replenished budget on
			// subscription lookup or opening the shared stream.
			_, saved, err := r.db.Checkpoint(ctx, r.c.ID)
			if err != nil {
				return err
			}
			data, interrupted := strings.CutPrefix(saved, xPollPrefix)
			if interrupted {
				var state xPollState
				if err := json.Unmarshal([]byte(data), &state); err != nil {
					return err
				}
				if len(state.Pending) > 0 {
					if err := r.drainPoll(ctx, gen.Lease, &state); err != nil {
						if current, e := r.db.XLoad(ctx, r.c.ID); e == nil && xBudgetExhausted(current) {
							continue
						}
						return err
					}
					if err := r.savePollState(ctx, gen.Lease, &state); err != nil {
						return err
					}
					continue // Recheck the balance before reconnecting.
				}
			}
			// Stream frames can be queued without a pending poll. Pin the gap
			// before their handoff advances the live checkpoint.
			m, err := r.db.XNextMention(ctx, r.c.ID, gen.Lease)
			if err != nil {
				return err
			}
			if m.Seq != 0 {
				if !interrupted {
					if _, err := r.pinRecovery(ctx, gen.Lease); err != nil {
						return err
					}
				}
				if err := r.consumeMention(ctx, gen.Lease, m); err != nil {
					if current, e := r.db.XLoad(ctx, r.c.ID); e == nil && xBudgetExhausted(current) {
						continue
					}
					return err
				}
				if !gen.Pulse() {
					return channel.ErrConflict
				}
				continue // Recheck budget and permissions before the next frame.
			}
			catchUp = g.Subscription != "" || interrupted
			r.streamAlert(ctx, xStreamBudget, false)
		}
		if !joined && (!listening || (retry != nil && !time.Now().Before(retryAt))) {
			retry = nil
			g, t, e := r.token(ctx, r.c)
			if e != nil {
				return e
			}
			// Discard a queued confirmation from a stream that already ended.
			select {
			case <-r.connected:
			default:
			}
			if e = r.joinStream(ctx, g, t, catchUp); e != nil {
				fallback(e)
			} else {
				joined = true
				r.setFallback("", time.Time{}, false)
			}
		}
		listening = true
		if !joined && pollTimer == nil && !pollStopped {
			if recovery.active {
				err = r.pollMentionsFrom(ctx, gen.Lease, &recovery.cursor)
			} else {
				err = r.pollMentions(ctx, gen.Lease)
			}
			if err == nil {
				recovery = xGapRecovery{}
			}
			pollHealthy = err == nil
			wait := time.Minute
			if err != nil {
				delay, ok := xRetryWait(0, err)
				pollStopped = !ok
				if delay > wait {
					wait = delay
				}
				r.setFallback(reason+". Mention poll failed", retryAt, false)
				if errors.Is(err, channel.ErrConflict) {
					return err
				}
			} else {
				r.setFallback(reason, retryAt, pollHealthy)
			}
			if !pollStopped {
				pollTimer = time.After(wait)
			}
			// A poll may have spent the last reservation.
			continue
		}
		// New frames still enter SQLite. Keep them from advancing the checkpoint
		// past the gap until the replacement stream confirms its connection.
		inbox := r.inboxReady
		if joined && catchUp {
			inbox = nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.budgetCheck:
			continue
		case <-r.connected:
			if joined {
				r.streamAlert(ctx, xStreamAuth, false)
				if catchUp {
					catchUp, pollHealthy, pollTimer = false, false, nil
					if !recovery.active {
						recovery.cursor, err = r.pinRecovery(ctx, gen.Lease)
						if err != nil {
							return err
						}
						recovery.active = true
					}
					recovery.attempt = 0
					recovery.retry = time.After(0)
				}
			}
		case <-recovery.retry:
			err = r.pollMentionsFrom(ctx, gen.Lease, &recovery.cursor)
			if errors.Is(err, channel.ErrConflict) {
				return err
			}
			if err != nil {
				_ = r.db.XGap(ctx, r.c)
			} else {
				// A successful catch-up supersedes an earlier polling rejection.
				pollStopped = false
			}
			recovery.schedule(err)
		case <-pollTimer:
			pollTimer = nil
		case <-retry:
			continue
		case err := <-r.ended:
			if err == errXBearerChanged {
				pollStopped = false
				if joined {
					catchUp = true
					recovery.retry = nil
					_ = r.db.XGap(ctx, r.c)
				}
				joined = false
				retryAt = time.Time{}
				retry = time.After(0)
				attempt = 0
				continue
			}
			if joined {
				fallback(err)
			}
		case <-tick.C:
			g, _, err := r.token(ctx, r.c)
			if err != nil {
				return err
			}
			// A different server sharing the store can rotate the app too.
			var app xApp
			if err := r.unseal(appLabel(r.c), g.App, &app); err != nil {
				return err
			}
			if r.bearerID != xDigest(app.Bearer) {
				r.resetBearer(r.c, r.bearerID)
			}
			if joined {
				attempt = 0
			}
			if !gen.Pulse() {
				return channel.ErrConflict
			}
		case <-inbox:
			if err := r.processNextMention(ctx); err != nil {
				// A concurrent reservation can consume the remaining balance.
				if g, e := r.db.XLoad(ctx, r.c.ID); e == nil && xBudgetExhausted(g) {
					continue
				}
				return err
			}
			if !gen.Pulse() {
				return channel.ErrConflict
			}
		}
	}
}

// Only a wakeup can be coalesced. The payload is already committed to SQLite.
func (r *xRuntime) wakeInbox() {
	select {
	case r.inboxReady <- struct{}{}:
	default:
	}
}

func (r *xRuntime) stageMention(ctx context.Context, a xActivity) error {
	m := persistence.XMention{ID: a.Payload.ID}
	m.Sealed = r.seal(grantLabel(r.c)+"/mention/"+m.ID, a.Payload)
	staged, err := r.db.XStageMention(ctx, r.c, r.lease, m)
	if staged {
		r.wakeInbox()
	}
	return err
}

// Process a single row per turn so stream state and heartbeats stay responsive.
func (r *xRuntime) processNextMention(ctx context.Context) error {
	m, err := r.db.XNextMention(ctx, r.c.ID, r.lease)
	if err != nil || m.Seq == 0 {
		return err
	}
	if err := r.consumeMention(ctx, r.lease, m); err != nil {
		return err
	}
	r.wakeInbox()
	return nil
}

func (r *xRuntime) consumeMention(ctx context.Context, lease string, m persistence.XMention) error {
	var t XTweet
	if r.unseal(grantLabel(r.c)+"/mention/"+m.ID, m.Sealed, &t) != nil || t.ID != m.ID {
		return channel.ErrTerminal
	}
	return r.acceptMention(ctx, lease, t, m)
}

func (r *xRuntime) acceptMention(ctx context.Context, lease string, t XTweet, pending persistence.XMention) error {
	g, _, err := r.token(ctx, r.c)
	if err != nil {
		return err
	}
	if err = r.reserve(ctx, g); err != nil {
		return err
	}
	origins, err := r.db.InboundAssignments(ctx, r.c.ID, t.ConversationID)
	if err != nil {
		return err
	}
	var failures []error
	for _, o := range origins {
		if o.Revision != r.c.Revision || o.Provider != "x" || o.Account != r.c.Account || o.Scope != r.c.Scope {
			return channel.ErrConflict
		}
		var m persistence.XMention
		if pending.Seq != 0 {
			m, err = r.db.XProjectMention(ctx, r.c.ID, lease, t.ID, o.Project)
			if err != nil {
				return err
			}
			if m.Seq == 0 || m.Assignment != o.Assignment {
				continue
			}
		}
		if err := r.acceptProjectMention(ctx, lease, t, o); err != nil {
			failures = append(failures, err)
			continue
		}
		if m.Seq != 0 {
			if err := r.db.XDiscardMention(ctx, r.c.ID, lease, m.Seq); err != nil {
				return err
			}
		}
	}
	return errors.Join(failures...)
}

func (r *xRuntime) acceptProjectMention(ctx context.Context, lease string, t XTweet, o channel.Origin) error {
	if !xNumeric.MatchString(t.ID) || !xNumeric.MatchString(t.AuthorID) || t.AuthorID == r.c.Account {
		return nil
	}
	for _, ref := range t.References {
		if ref.Type == "retweeted" {
			return nil
		}
	}
	if t.ConversationID == "" {
		t.ConversationID = t.ID
	}
	if !xNumeric.MatchString(t.ConversationID) {
		return nil
	}
	text := strings.TrimSpace(stripXSelfMentions(t.mentionText(), r.c.DisplayName))
	if text == "" {
		return nil
	}
	o.Conversation = t.ConversationID
	user, err := r.base.authRepo.ResolveApplicationUser(ctx, o.Project, t.AuthorID)
	if errors.Is(err, persistence.ErrProjectDenied) {
		return nil
	}
	if err != nil {
		return err
	}
	o.Principal = user
	o.TargetKind = "account"
	o.Sender = t.AuthorID
	o.Parent = t.ID
	o.AdmissionTarget = r.c.Account
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: user, OrgID: r.c.OwnerID})
	a := channel.Action{Origin: o, Operation: "ingest", Kind: "account", Target: r.c.Account}
	if err = r.db.XCheck(ctx, a); err != nil {
		if errors.Is(err, channel.ErrUnavailable) {
			return nil
		}
		return err
	}
	e := channel.Event{Origin: o, Route: r.c.Account, Lease: lease, Kind: "mention", ID: t.ID, Checkpoint: t.ID, TargetKind: "account"}
	s := r.adapter(r.c, e)
	handed, err := s.ingestMention(ctx, text)
	// Only known denials and validation errors are terminal. Returning nil
	// lets acceptMention discard just this project's row. Leave unknown
	// failures and stale claims pending for retry.
	if err != nil {
		var reason string
		switch {
		case errors.Is(err, persistence.ErrProjectDenied):
			reason = "access denied for the project or a configured resource"
		case errors.Is(err, ErrTaskTitleRequired), errors.Is(err, ErrTaskPromptRequired), errors.Is(err, ErrInvalidTaskPriority),
			errors.Is(err, ErrTaskGoalTooLong), errors.Is(err, models.ErrInvalidTaskTag), errors.Is(err, channel.ErrInvalidPolicy):
			reason = "invalid task settings"
		default:
			return err
		}
		applog.Infof("[x] skipped mention %s for project %s: %s", t.ID, o.Project, reason)
		return nil
	}
	if !handed {
		return channel.ErrConflict
	}
	return nil
}

func (x *XAccounts) adapter(c channel.Connection, e channel.Event) *XService {
	b := x.base
	s := NewXService(b.settingsRepo, b.projectRepo, b.llmConfigRepo, b.taskRepo, b.execRepo, b.scheduleRepo, b.taskSvc)
	s.SetRepositories(b.authRepo, b.taskContextRepo, b.threadInputRepo)
	s.SetRuntime(b.agentRepo, b.chatBroadcaster, b.executionStreamHub, b.channelChatRunner, b.channelTaskRunner, b.queuedTurnPromoter, b.queuedTaskThreadPromoter, x.router)
	s.workerSvc = b.workerSvc
	s.managed = &e
	s.me = XUser{ID: c.Account}
	return s
}

// Only legacy rows without a managed origin may use the legacy adapter.
func (x *XAccounts) InputTools(ctx context.Context, task string, in models.ThreadInput) (*llmcontracts.RuntimeTools, bool) {
	o, err := x.db.Origin(ctx, "input", in.ID)
	if err != nil {
		return nil, true
	}
	if o.ConnectionID == "" {
		return nil, in.ConnectionID != "" && in.ConnectionID != "legacy:x"
	}
	if o.ConnectionID != in.ConnectionID || o.Provider != "x" || o.Project != in.ProjectID || o.Account != in.XAccountID || o.Sender != in.XUserID || o.Parent != in.XReplyToTweetID || o.Conversation != in.XConversationID {
		return nil, true
	}
	g, err := x.db.XLoad(ctx, o.ConnectionID)
	if err != nil || !g.C.Enabled || g.C.Revision != o.Revision {
		return nil, true
	}
	svc := x.adapter(g.C, channel.Event{Origin: o})
	return svc.RuntimeTools(task, o.Project, o.Account, o.Sender, o.Conversation, o.Parent, in.XUsername), true
}
