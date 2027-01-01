package channel

import (
	"context"
	"crypto/rand"
	"errors"
	randv2 "math/rand/v2"
	"sync"
	"time"
)

type Health struct {
	Warning                string
	State                  string
	Generation             uint64
	LastSuccess, NextRetry time.Time
	Retries                int
	RateLimited            bool
}
type Manager struct {
	mu         sync.Mutex
	slots      map[string]*slot
	factories  map[string]Factory
	pool       chan struct{}
	owner      Ownership
	closed     bool
	seq        uint64
	backoff    time.Duration
	limits     map[string]Limit
	deliveries chan struct{}

	onAuthentication func(ctx context.Context, c Connection, failed bool)
}
type slot struct {
	conn       Connection
	ctx        context.Context
	stop       context.CancelFunc
	done       chan struct{}
	health     Health
	runtime    Runtime
	attemptCtx context.Context
	inflight   sync.WaitGroup
	lease      string

	// A rename updates future alerts without mutating the running connection.
	displayName string

	// A bot may still receive events while its provider is throttling sends.
	sendLimitedUntil time.Time
}
type Generation struct {
	manager *Manager
	slot    *slot
	Lease   string
	attempt uint64
}

func (g Generation) Pulse() bool { return g.PulseWithWarning("") }

// PulseWithWarning records a successful poll with an optional user-facing notice.
func (g Generation) PulseWithWarning(warning string) bool {
	m, s := g.manager, g.slot
	m.mu.Lock()
	if m.slots[s.conn.ID] != s || s.ctx.Err() != nil || s.health.Generation != g.attempt || s.runtime == nil || s.attemptCtx.Err() != nil {
		m.mu.Unlock()
		return false
	}
	first, notify := s.health.State != "ready", m.onAuthentication
	s.health.State = "ready"
	s.health.Warning = warning
	s.health.LastSuccess = time.Now()
	// Opening alone does not prove the listener can process events.
	s.health.Retries = 0
	m.mu.Unlock()
	if first && notify != nil {
		notify(s.ctx, s.conn, false)
	}
	return true
}
func NewManager(limit int, owner Ownership) *Manager {
	return &Manager{limits: map[string]Limit{}, deliveries: make(chan struct{}, max(1, limit)), pool: make(chan struct{}, max(1, limit)), owner: owner, slots: map[string]*slot{}, factories: map[string]Factory{}, backoff: time.Second}
}

// SetAuthenticationHandler reports credential rejection and the first ready
// signal of each attempt. Callbacks run outside the manager lock.
func (m *Manager) SetAuthenticationHandler(handler func(context.Context, Connection, bool)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onAuthentication = handler
}

// Limit applies shared provider/app budgets and independent account windows.
// Callers install the provider-specific limiter before loading any connections.
type Limit func(context.Context, Connection, string) error

func (m *Manager) SetLimit(provider string, limit Limit) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.limits[provider] = limit
}
func (m *Manager) wait(ctx context.Context, c Connection, op string) error {
	m.mu.Lock()
	limit := m.limits[c.Provider]
	m.mu.Unlock()
	if limit != nil {
		return limit(ctx, c, op)
	}
	return ctx.Err()
}
func (g Generation) WaitForPoll(ctx context.Context) error {
	if err := g.manager.wait(ctx, g.slot.conn, "poll"); err != nil {
		return err
	}
	g.manager.mu.Lock()
	defer g.manager.mu.Unlock()
	if g.slot.health.Generation != g.attempt || g.slot.runtime == nil || g.slot.attemptCtx.Err() != nil {
		return ErrConflict
	}
	return ctx.Err()
}
func (m *Manager) Register(provider string, f Factory) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.factories[provider] = f
}
func (m *Manager) Status(id string, stall time.Duration) Health {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.slots[id]
	if s == nil {
		return Health{State: "stopped"}
	}
	h := s.health
	if s.ctx.Err() != nil {
		h.State = "stopped"
		h.RateLimited = false
		return h
	}
	if time.Now().Before(s.sendLimitedUntil) {
		h.RateLimited = true
	}
	if h.State == "ready" && stall > 0 && time.Since(h.LastSuccess) > stall {
		h.State = "stalled"
	}
	return h
}
func (m *Manager) Stop(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.slots[id]; s != nil {
		s.stop()
	}
}

// Reload replaces the complete desired set. A replacement always waits for
// the previous listener and its in-flight sends, even across rapid toggles.
func (m *Manager) Reload(all []Connection) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrUnavailable
	}
	seen := map[string]bool{}
	identities := map[[3]string]bool{}
	for _, c := range all {
		// Legacy identities can change in place and belong to singleton listeners.
		if c.Legacy {
			continue
		}
		key := [3]string{c.Provider, c.Scope, c.Account}
		if seen[c.ID] || c.ID == "" || c.Enabled && identities[key] {
			return ErrConflict
		}
		seen[c.ID] = true
		if c.Enabled {
			identities[key] = true
		}
		if old := m.slots[c.ID]; old != nil {
			// A validated mailbox edit can move its IMAP host. The store
			// fences the old lease and clears the cursor at the new revision.
			mailboxMove := c.Provider == "email" && c.CredentialRef == "channel_mailboxes" && old.conn.CredentialRef == c.CredentialRef && c.Revision > old.conn.Revision
			if old.conn.Revision > c.Revision || old.conn.Account != c.Account || old.conn.Provider != c.Provider || old.conn.Scope != c.Scope && !mailboxMove {
				return ErrConflict
			}
		}
	}
	for id, s := range m.slots {
		if !seen[id] {
			s.stop()
		}
	}
	for _, c := range all {
		if !c.Legacy {
			m.start(c, false)
		}
	}
	return nil
}
func (m *Manager) Reconnect(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.slots[id]
	if m.closed || s == nil || !s.conn.Enabled || s.ctx.Err() != nil {
		return ErrUnavailable
	}
	m.reconnectLocked(s)
	return nil
}

// ReconnectFailed resumes an unchanged connection only if its listener has
// stopped retrying. Check the revision and health together so a concurrent
// save cannot restart a newer listener or interrupt a scheduled retry.
func (m *Manager) ReconnectFailed(c Connection) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.slots[c.ID]
	if m.closed || !c.Enabled || s == nil || !s.conn.Enabled || s.ctx.Err() != nil || s.conn.Revision != c.Revision {
		return
	}
	// A listener with a scheduled retry is in backoff. An outbound limit
	// is independent and must not prevent recovery of a stopped listener.
	switch s.health.State {
	case "authentication_failed", "disconnected":
		m.reconnectLocked(s)
	}
}

func (m *Manager) reconnectLocked(s *slot) {
	c := s.conn
	c.DisplayName = s.displayName
	m.start(c, true)
	m.slots[c.ID].sendLimitedUntil = s.sendLimitedUntil
}

func (m *Manager) start(c Connection, force bool) {
	var wait chan struct{}
	if old := m.slots[c.ID]; old != nil {
		// Changing bot labels leaves the running listener and its lease intact.
		previous := old.conn
		previous.BotUsername = c.BotUsername
		if c.CredentialRef == "channel_bots" {
			previous.DisplayName = c.DisplayName
		}
		if previous == c && !force && old.ctx.Err() == nil {
			old.displayName = c.DisplayName
			return
		}
		old.stop()
		wait = old.done
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &slot{conn: c, displayName: c.DisplayName, ctx: ctx, stop: cancel, done: make(chan struct{}), health: Health{State: "starting"}}
	m.slots[c.ID] = s
	f := m.factories[c.Provider]
	go func() {
		defer close(s.done)
		if wait != nil {
			<-wait
		}
		if s.ctx.Err() != nil {
			return
		}
		if !c.Enabled || f == nil || c.CredentialRef == "" || c.Account == "" {
			m.mu.Lock()
			s.health.State = "disconnected"
			m.mu.Unlock()
			return
		}
		m.loop(s, f)
	}()
}
func (m *Manager) open(ctx context.Context, c Connection, f Factory) (Runtime, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := m.wait(ctx, c, "open"); err != nil {
		return nil, err
	}
	select {
	case m.pool <- struct{}{}:
		defer func() { <-m.pool }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	r, err := f(ctx, c)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, ErrTerminal
	}
	scope, id := r.Identity()
	if ctx.Err() != nil {
		r.Close()
		return nil, ctx.Err()
	}
	if id != c.Account || scope != c.Scope {
		r.Close()
		return nil, ErrTerminal
	}
	return r, nil
}
func (m *Manager) Test(ctx context.Context, c Connection) error {
	m.mu.Lock()
	f := m.factories[c.Provider]
	closed := m.closed
	m.mu.Unlock()
	if closed || f == nil || c.CredentialRef == "" || c.Account == "" {
		return ErrUnavailable
	}
	r, err := m.open(ctx, c, f)
	if err != nil {
		return ErrUnavailable
	}
	r.Close()
	return nil
}
func (m *Manager) loop(s *slot, f Factory) {
	delay := time.Duration(randv2.IntN(50)) * time.Millisecond
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(delay):
		}
		m.mu.Lock()
		m.seq++
		s.health.Generation = m.seq
		s.health.State = "starting"
		s.health.NextRetry = time.Time{}
		s.health.RateLimited = false
		m.mu.Unlock()
		err := m.attempt(s, f)
		if s.ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		if errors.Is(err, ErrAuthentication) {
			s.health.State = "authentication_failed"
			notify := m.onAuthentication
			c := s.conn
			c.DisplayName = s.displayName
			m.mu.Unlock()
			if notify != nil {
				notify(s.ctx, c, true)
			}
			return
		}
		// Idle grant recovery can outlast the normal startup retry window.
		if errors.Is(err, ErrTerminal) || (s.health.Retries >= 7 && !errors.Is(err, ErrRefreshPending)) {
			s.health.State = "disconnected"
			m.mu.Unlock()
			return
		}
		base := m.backoff << min(s.health.Retries, 7)
		delay = base + time.Duration(randv2.Int64N(int64(base)))
		var retry RetryAfter
		if errors.As(err, &retry) {
			s.health.RateLimited = IsBot(s.conn.Provider)
			delay = max(delay, retry.Delay)
		}
		s.health.Retries++
		s.health.NextRetry = time.Now().Add(delay)
		s.health.State = "backoff"
		m.mu.Unlock()
	}
}
func (m *Manager) attempt(s *slot, f Factory) error {
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	token := rand.Text()
	if m.owner != nil {
		if err := m.owner.Acquire(ctx, s.conn, token); err != nil {
			return err
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if m.owner.Renew(ctx, s.conn, token) != nil {
						cancel()
						return
					}
				}
			}
		}()
		defer func() {
			cancel()
			<-done
			cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			_ = m.owner.Release(cleanup, s.conn.ID, token)
		}()
	}
	r, err := m.open(ctx, s.conn, f)
	if err != nil {
		return err
	}
	defer r.Close()
	listener, polling := r.(interface{ ReadyOnPulse() bool })
	waitForPulse := polling && listener.ReadyOnPulse()
	m.mu.Lock()
	s.runtime = r
	s.attemptCtx = ctx
	s.lease = token
	// Some providers open local settings before contacting their server.
	if !waitForPulse {
		s.health.State = "ready"
		s.health.LastSuccess = time.Now()
	}
	g := Generation{m, s, token, s.health.Generation}
	notify := m.onAuthentication
	m.mu.Unlock()
	if !waitForPulse && notify != nil {
		notify(s.ctx, s.conn, false)
	}
	err = r.Run(ctx, g)
	cancel()
	m.mu.Lock()
	s.runtime = nil
	m.mu.Unlock()
	s.inflight.Wait()
	return err
}

// DiscordDMRecipient uses the same account and lookup as dispatch, without a write.
func (m *Manager) DiscordDMRecipient(ctx context.Context, o Origin, conversation string) (string, error) {
	if o.Provider != "discord" || conversation == "" {
		return "", ErrUnavailable
	}
	var recipient string
	a := Action{Origin: o, Operation: "send", Kind: "channel", Target: conversation}
	if !m.prepareDelivery(ctx, a, nil, &recipient).OK {
		return "", ErrUnavailable
	}
	return recipient, nil
}

func (m *Manager) Send(ctx context.Context, a Action, authorize Policy) Result {
	return m.prepareDelivery(ctx, a, authorize, nil)
}

func discordLookupFailure(err error) Result {
	var retry RetryAfter
	if errors.As(err, &retry) {
		return Result{SafeToRetry: true, RetryAfter: retry.Delay}
	}
	return Result{Blocked: true}
}

func (m *Manager) prepareDelivery(ctx context.Context, a Action, authorize Policy, lookupOnly *string) Result {
	fail := Result{SafeToRetry: true}
	o := a.Origin
	m.mu.Lock()
	s := m.slots[o.ConnectionID]
	if s != nil && s.conn.OwnerKind == "user" && s.conn.OwnerID != o.Principal {
		m.mu.Unlock()
		return Result{Blocked: true}
	}
	if s == nil || s.ctx.Err() != nil || s.runtime == nil || s.conn.Provider != o.Provider || s.conn.Account != o.Account || s.conn.Scope != o.Scope || s.conn.Revision != o.Revision || !Supports(o.Provider, a.Operation, a.Kind) {
		m.mu.Unlock()
		return fail
	}
	r, lease, attempt := s.runtime, s.lease, s.attemptCtx
	s.inflight.Add(1)
	m.mu.Unlock()
	defer s.inflight.Done()
	// Suppress disabled replies before policy evaluation can request a review.
	if replies, ok := r.(interface{ AutomaticRepliesEnabled() bool }); ok && a.Operation == "reply" && !a.IsOriginalReply() && !replies.AutomaticRepliesEnabled() {
		return Result{Blocked: true}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(attempt, cancel)
	defer stop()
	if err := m.wait(ctx, s.conn, a.Operation); err != nil {
		var retry RetryAfter
		if errors.As(err, &retry) {
			fail.RetryAfter = retry.Delay
		}
		return fail
	}
	select {
	case m.deliveries <- struct{}{}:
		defer func() { <-m.deliveries }()
	case <-ctx.Done():
		return fail
	}
	if m.owner != nil && m.owner.Renew(ctx, s.conn, lease) != nil {
		return fail
	}
	scope, id := r.Identity()
	if scope != o.Scope || id != o.Account || ctx.Err() != nil || attempt.Err() != nil {
		return fail
	}
	// Verify before final authorization so a slow lookup cannot outlive a grant.
	if a.discordThreadReply() || (o.Provider == "discord" && a.Operation == "send" && a.Thread != "") {
		thread, expectedParent := a.Thread, a.Target
		if a.discordThreadReply() {
			thread, expectedParent = a.Target, o.AdmissionTarget
		}
		resolver, ok := r.(DiscordThreadResolver)
		if !ok || a.Kind != "channel" || thread == "" || expectedParent == "" {
			return Result{Blocked: true}
		}
		parent, err := resolver.DiscordThreadParent(ctx, thread)
		if err != nil {
			return m.trackSendLimit(s, discordLookupFailure(err))
		}
		if parent != expectedParent {
			return Result{Blocked: true}
		}
	} else if o.Provider == "discord" && a.Kind == "channel" {
		resolver, ok := r.(DiscordDestinationResolver)
		if !ok || a.Target == "" {
			return Result{Blocked: true}
		}
		recipient, err := resolver.DiscordDMRecipient(ctx, a.Target)
		if err != nil {
			return m.trackSendLimit(s, discordLookupFailure(err))
		}
		if recipient != "" {
			// Replies and acknowledgements must match their immutable origin.
			if a.Operation != "send" {
				return Result{Blocked: true}
			}
			a.DiscordConversation = a.Target
			a.Kind, a.Target = "user", recipient
		}
	}
	if lookupOnly != nil {
		if a.Kind == "user" {
			*lookupOnly = a.Target
		}
		return Result{OK: ctx.Err() == nil && attempt.Err() == nil}
	}
	if authorize == nil || authorize(ctx, a) != nil {
		return Result{}
	}
	if attempt.Err() != nil || ctx.Err() != nil {
		return fail
	}
	return m.trackSendLimit(s, r.Send(ctx, a))
}

// Destination checks and sends can both be rate limited. This timestamp is
// display only. X tracks limits per endpoint separately.
func (m *Manager) trackSendLimit(s *slot, result Result) Result {
	if result.RetryAfter > 0 && IsBot(s.conn.Provider) {
		until := time.Now().Add(result.RetryAfter)
		m.mu.Lock()
		if until.After(s.sendLimitedUntil) {
			s.sendLimitedUntil = until
		}
		m.mu.Unlock()
	}
	return result
}
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	var pending []chan struct{}
	for _, s := range m.slots {
		s.stop()
		pending = append(pending, s.done)
	}
	m.mu.Unlock()
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// WithBot holds the exact live generation through execution preparation. A
// disconnected or replaced account cannot supply tools for another bot.
func (m *Manager) WithBot(ctx context.Context, o Origin, use func(context.Context, Runtime) error) error {
	m.mu.Lock()
	s := m.slots[o.ConnectionID]
	if s == nil || s.runtime == nil || s.ctx.Err() != nil || s.attemptCtx.Err() != nil || s.conn.CredentialRef != "channel_bots" || s.conn.Provider != o.Provider || s.conn.Account != o.Account || s.conn.Scope != o.Scope || s.conn.Revision != o.Revision {
		m.mu.Unlock()
		return ErrUnavailable
	}
	runtime, attempt, lease := s.runtime, s.attemptCtx, s.lease
	s.inflight.Add(1)
	m.mu.Unlock()
	defer s.inflight.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(attempt, cancel)
	defer stop()
	if m.owner != nil && m.owner.Renew(ctx, s.conn, lease) != nil {
		return ErrUnavailable
	}
	return use(ctx, runtime)
}
