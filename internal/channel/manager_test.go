package channel

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type fake struct {
	Connection
	active      *atomic.Int32
	generations chan Generation
}

func (f *fake) Identity() (string, string) { return f.Scope, f.Account }
func (f *fake) Run(ctx context.Context, g Generation) error {
	f.generations <- g
	<-ctx.Done()
	return ctx.Err()
}
func (f *fake) Close()                              { f.active.Add(-1) }
func (f *fake) Send(context.Context, Action) Result { return Result{OK: true} }
func TestChannelHundredRuntimes(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	m := NewManager(6, nil)
	m.backoff = time.Millisecond
	var busy, peak, failures atomic.Int32
	var active [100]atomic.Int32
	generations := make(chan Generation, 200)
	var all []Connection
	for i := range active {
		id := fmt.Sprint(i)
		all = append(all, Connection{ID: id, Provider: "x", Account: id, Scope: "app", Enabled: true, Revision: 1, CredentialRef: "fixture"})
	}
	m.Register("x", func(ctx context.Context, c Connection) (Runtime, error) {
		current := busy.Add(1)
		defer busy.Add(-1)
		for high := peak.Load(); current > high; high = peak.Load() {
			if peak.CompareAndSwap(high, current) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		if c.ID == "0" {
			failures.Add(1)
			return nil, RetryAfter{Delay: time.Millisecond}
		}
		var i int
		fmt.Sscan(c.ID, &i)
		if active[i].Add(1) != 1 {
			t.Error("concurrent owner")
		}
		return &fake{c, &active[i], generations}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer m.Shutdown(ctx)
	start := time.Now()
	require.NoError(t, m.Reload(all))
	require.NoError(t, m.Reload(all))
	require.ErrorIs(t, m.Reload(append(all, all[0])), ErrConflict)
	var stale Generation
	for range 99 {
		select {
		case g := <-generations:
			if g.slot.conn.ID == "1" {
				stale = g
			}
			require.True(t, g.Pulse())
		case <-ctx.Done():
			t.Fatal("startup timeout")
		}
	}
	startup := time.Since(start)
	runtime.ReadMemStats(&after)
	require.LessOrEqual(t, peak.Load(), int32(6))
	require.Eventually(t, func() bool { return m.Status("0", 0).State == "disconnected" }, 4*time.Second, time.Millisecond)
	require.Equal(t, int32(8), failures.Load())
	t.Logf("startup=%s allocated=%dB peak opens=%d queued at completion=%d retries=%d", startup, after.TotalAlloc-before.TotalAlloc, peak.Load(), len(generations), m.Status("0", 0).Retries)
	require.Equal(t, "stalled", m.Status("1", time.Nanosecond).State)
	require.True(t, stale.PulseWithWarning("delayed"))
	require.Equal(t, "ready", m.Status("1", 0).State)
	require.Equal(t, "delayed", m.Status("1", 0).Warning)
	require.Empty(t, m.Status("2", 0).Warning)
	require.True(t, stale.Pulse())
	require.Empty(t, m.Status("1", 0).Warning)
	all[1].BotUsername = "renamed_bot"
	require.NoError(t, m.Reload(all))
	require.True(t, stale.Pulse(), "learning a username must not restart the listener")
	all[1].Revision++
	all[1].CredentialRef = "rotated"
	require.NoError(t, m.Reload(all))
	require.False(t, stale.Pulse())
	var group sync.WaitGroup
	for range 20 {
		group.Go(func() { _ = m.Reconnect("1"); m.Status("2", 0) })
	}
	group.Wait()
	for range 10 {
		all[1].Enabled = false
		require.NoError(t, m.Reload(all))
		all[1].Enabled = true
		require.NoError(t, m.Reload(all))
	}
	require.Eventually(t, func() bool { return m.Status("1", 0).State == "ready" }, time.Second, time.Millisecond)
	require.Equal(t, "ready", m.Status("2", 0).State)
	require.NoError(t, m.Reconnect("0"))
	require.Eventually(t, func() bool { return m.Status("0", 0).State == "backoff" }, time.Second, time.Millisecond)
	require.NoError(t, m.Shutdown(ctx))
	for i := range active {
		require.Zero(t, active[i].Load())
	}
	require.ErrorIs(t, m.Reload(all), ErrUnavailable)
}

func TestChannelManagerTerminalAndLimits(t *testing.T) {
	m := NewManager(1, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	defer m.Shutdown(ctx)
	var opened atomic.Int32
	var attempts atomic.Int32
	events := make(chan Generation, 2)
	m.SetLimit("x", func(ctx context.Context, c Connection, op string) error {
		if op == "send" {
			return RetryAfter{Delay: time.Hour}
		}
		return nil
	})
	m.Register("x", func(ctx context.Context, c Connection) (Runtime, error) {
		attempts.Add(1)
		if c.ID == "revoked" {
			return nil, ErrTerminal
		}
		opened.Add(1)
		return &fake{c, &opened, events}, nil
	})
	good := Connection{ID: "one", Provider: "x", Scope: "app", Account: "one", OwnerKind: "user", OwnerID: "owner", Revision: 1, Enabled: true, CredentialRef: "ref"}
	bad, missing := good, good
	bad.ID, bad.Account = "revoked", "two"
	missing.ID, missing.Account, missing.CredentialRef = "missing", "three", ""
	require.NoError(t, m.Test(ctx, good))
	require.Zero(t, opened.Load())
	require.NoError(t, m.Reload([]Connection{good, bad, missing}))
	select {
	case g := <-events:
		require.NoError(t, g.WaitForPoll(ctx))
	case <-ctx.Done():
		t.Fatal("runtime did not start")
	}
	require.Eventually(t, func() bool {
		return m.Status("revoked", 0).State == "disconnected" && m.Status("missing", 0).State == "disconnected"
	}, time.Second, time.Millisecond)
	require.Equal(t, int32(3), attempts.Load())
	require.Zero(t, m.Status("revoked", 0).Retries)
	a := Action{Origin: Origin{Provider: "x", ConnectionID: "one", Scope: "app", Account: "one", Revision: 1}, Operation: "send", Kind: "account"}
	allow := func(context.Context, Action) error { return nil }
	require.True(t, m.Send(ctx, a, allow).Blocked)
	a.Origin.Principal = good.OwnerID
	limited := m.Send(ctx, a, allow)
	require.False(t, limited.OK)
	require.True(t, limited.SafeToRetry)
	require.Equal(t, time.Hour, limited.RetryAfter)
	m.SetLimit("x", nil)
	require.True(t, m.Send(ctx, a, allow).OK)
	wrong := a
	wrong.Origin.Account = "two"
	require.False(t, m.Send(ctx, wrong, allow).OK)
	stopped := m.Send(ctx, a, func(attempt context.Context, _ Action) error {
		m.Stop(good.ID)
		<-attempt.Done()
		return nil
	})
	require.False(t, stopped.OK)
	require.True(t, stopped.SafeToRetry)
}

type throttledBot struct {
	Connection
	fail chan error
}

func (b *throttledBot) Identity() (string, string) { return b.Scope, b.Account }
func (b *throttledBot) Close()                     {}
func (b *throttledBot) Send(context.Context, Action) Result {
	return Result{SafeToRetry: true, RetryAfter: 5 * time.Minute}
}

func (b *throttledBot) Run(ctx context.Context, _ Generation) error {
	select {
	case err := <-b.fail:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestChannelManagerRecoverDuringSendLimit(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := NewManager(1, nil)
				defer m.Shutdown(t.Context())
				c := Connection{ID: "bot", Provider: provider, Scope: provider, Account: "41", Enabled: true, CredentialRef: "channel_bots", Revision: 1}
				fail := make(chan error)
				m.Register(provider, func(context.Context, Connection) (Runtime, error) {
					return &throttledBot{c, fail}, nil
				})
				require.NoError(t, m.Reload([]Connection{c}))
				ready := func() bool { return m.Status(c.ID, 0).State == "ready" }
				require.Eventually(t, ready, time.Second, time.Millisecond)
				a := Action{Origin: Origin{Provider: provider, ConnectionID: c.ID, Scope: c.Scope, Account: c.Account, Revision: c.Revision}, Operation: "send", Kind: "user", Target: "42"}
				if provider == "telegram" {
					a.Kind = "chat"
				}
				result := m.Send(t.Context(), a, func(context.Context, Action) error { return nil })
				require.Equal(t, 5*time.Minute, result.RetryAfter)
				until := time.Now().Add(result.RetryAfter)
				for _, err := range []error{ErrAuthentication, ErrTerminal} {
					fail <- err
					synctest.Wait()
					require.False(t, ready())
					time.Sleep(time.Minute)
					m.ReconnectFailed(c)
					require.Eventually(t, ready, time.Second, time.Millisecond)
					require.True(t, m.Status(c.ID, 0).RateLimited)
				}
				time.Sleep(time.Until(until))
				require.False(t, m.Status(c.ID, 0).RateLimited)
			})
		})
	}
}

type pollingFake struct{ *fake }

func (*pollingFake) ReadyOnPulse() bool { return true }

func TestChannelManagerAuthenticationSignals(t *testing.T) {
	m := NewManager(1, nil)
	defer m.Shutdown(t.Context())
	c := Connection{ID: "mailbox", Provider: "email", Account: "test", Enabled: true, CredentialRef: "fixture"}
	generations := make(chan Generation, 2)
	var active, recoveries atomic.Int32
	m.Register(c.Provider, func(_ context.Context, c Connection) (Runtime, error) {
		active.Add(1)
		return &pollingFake{&fake{c, &active, generations}}, nil
	})
	m.SetAuthenticationHandler(func(_ context.Context, conn Connection, failed bool) {
		if failed || conn != c {
			t.Error("unexpected authentication failure or account")
		}
		recoveries.Add(1)
	})
	start := func() Generation {
		t.Helper()
		select {
		case g := <-generations:
			return g
		case <-time.After(time.Second):
			t.Fatal("listener did not start")
			return Generation{}
		}
	}
	require.NoError(t, m.Reload([]Connection{c}))
	first := start()
	require.Zero(t, recoveries.Load())
	m.ReconnectFailed(c) // Still waiting for the first poll.
	require.True(t, first.Pulse())
	m.ReconnectFailed(c) // Already healthy.
	require.True(t, first.PulseWithWarning("poll notice"))
	require.Equal(t, int32(1), recoveries.Load())
	require.NoError(t, m.Reconnect(c.ID))
	second := start()
	require.False(t, first.Pulse())
	require.Equal(t, int32(1), recoveries.Load())
	require.True(t, second.Pulse())
	require.Equal(t, int32(2), recoveries.Load())
}

type intermittentRuntime struct {
	*fake
	pollOK bool
}

func (r *intermittentRuntime) Run(_ context.Context, g Generation) error {
	if r.pollOK {
		g.Pulse()
	}
	return fmt.Errorf("fixture disconnect")
}

func TestChannelManagerResetsRetriesAfterSuccessfulPoll(t *testing.T) {
	m := NewManager(1, nil)
	m.backoff = time.Millisecond
	defer m.Shutdown(context.Background())
	var attempts, active atomic.Int32
	c := Connection{ID: "one", Provider: "x", Scope: "app", Account: "one", Enabled: true, CredentialRef: "fixture"}
	m.Register(c.Provider, func(_ context.Context, c Connection) (Runtime, error) {
		active.Add(1)
		// Nine healthy sessions followed by failures before the first poll.
		return &intermittentRuntime{&fake{Connection: c, active: &active}, attempts.Add(1) <= 9}, nil
	})
	require.NoError(t, m.Reload([]Connection{c}))
	require.Eventually(t, func() bool { return m.Status(c.ID, 0).State == "disconnected" }, 4*time.Second, time.Millisecond)
	// The last healthy session's disconnect starts a fresh seven-retry budget.
	require.Equal(t, int32(9+7), attempts.Load())
	require.Equal(t, 7, m.Status(c.ID, 0).Retries)
}

func TestChannelManagerLegacyEditDoesNotBlockRestart(t *testing.T) {
	m := NewManager(1, nil)
	defer m.Shutdown(context.Background())
	var active atomic.Int32
	started := make(chan Generation, 2)
	m.Register("x", func(_ context.Context, c Connection) (Runtime, error) {
		active.Add(1)
		return &fake{c, &active, started}, nil
	})
	legacy := Connection{ID: "legacy:discord", Provider: "discord", Scope: "discord", Account: "old", Legacy: true, Revision: 1}
	managed := Connection{ID: "one", Provider: "x", Scope: "app", Account: "42", Enabled: true, Revision: 1, CredentialRef: "fixture"}
	start := func() Generation {
		t.Helper()
		require.NoError(t, m.Reload([]Connection{legacy, managed}))
		select {
		case g := <-started:
			return g
		case <-time.After(3 * time.Second):
			t.Fatal("X listener did not start")
			return Generation{}
		}
	}
	first := start()
	require.NoError(t, m.Reload(nil))
	legacy.Account = "replacement"
	legacy.Revision++
	second := start()
	require.False(t, first.Pulse())
	require.True(t, second.Pulse())
	managed.Account = "different"
	managed.Revision++
	require.ErrorIs(t, m.Reload([]Connection{legacy, managed}), ErrConflict)
}

type discordThreadFixture struct {
	*fake
	parent    string
	lookupErr error
	writes    int
}

func (f *discordThreadFixture) DiscordThreadParent(_ context.Context, id string) (string, error) {
	if id != "222" {
		return "", ErrUnavailable
	}
	return f.parent, f.lookupErr
}
func (f *discordThreadFixture) Send(context.Context, Action) Result {
	f.writes++
	return Result{OK: true}
}

func TestChannelDiscordThreadParent(t *testing.T) {
	ctx := t.Context()
	m := NewManager(1, nil)
	defer m.Shutdown(ctx)
	c := Connection{ID: "bot", Provider: "discord", Scope: "guild", Account: "bot", Revision: 1, Enabled: true, CredentialRef: "fixture"}
	started := make(chan Generation, 1)
	f := &discordThreadFixture{fake: &fake{c, new(atomic.Int32), started}, parent: "999"}
	m.Register("discord", func(context.Context, Connection) (Runtime, error) { return f, nil })
	require.NoError(t, m.Reload([]Connection{c}))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture did not start")
	}
	a := Action{Origin: Origin{Provider: c.Provider, ConnectionID: c.ID, Account: c.Account, Scope: c.Scope, Revision: 1}, Operation: "send", Kind: "channel", Target: "111", Thread: "222"}
	allow := func(context.Context, Action) error { return nil }
	require.True(t, m.Send(ctx, a, allow).Blocked)
	f.parent, f.lookupErr = a.Target, ErrUnavailable
	require.True(t, m.Send(ctx, a, allow).Blocked)
	require.False(t, m.Status(c.ID, 0).RateLimited)
	f.lookupErr = RetryAfter{Delay: 5 * time.Minute}
	require.Equal(t, Result{SafeToRetry: true, RetryAfter: 5 * time.Minute}, m.Send(ctx, a, allow))
	require.True(t, m.Status(c.ID, 0).RateLimited)
	require.Zero(t, f.writes)
	f.lookupErr = nil
	require.True(t, m.Send(ctx, a, allow).OK)
	require.Equal(t, 1, f.writes)

	// The conversation is the thread, while Thread identifies the message.
	a.Origin.Conversation, a.Origin.AdmissionTarget, a.Origin.Parent = "222", "111", "333"
	a.Origin.Sender, a.Origin.TargetKind = "author", "channel"
	a.Target, a.Thread = "222", "333"
	parent := Rule{Mode: "list", Members: []Member{{ID: "111"}}}
	rules := Rules{"inbound.channel": parent, "inbound.sender": {Mode: "all"}, "outbound.channel": parent, "actions.reply": {Mode: "allow"}, "actions.ack": {Mode: "allow"}}
	check := func(_ context.Context, action Action) error {
		return Document{"": rules}.Evaluate(action, func(_ string, m Member) bool { return m.ID == "111" })
	}
	for _, op := range []string{"reply", "ack"} {
		a.Operation = op
		before := f.writes
		f.parent = "999"
		require.True(t, m.Send(ctx, a, check).Blocked)
		f.parent, f.lookupErr = "111", ErrUnavailable
		require.True(t, m.Send(ctx, a, check).Blocked)
		f.lookupErr = nil
		rules["outbound.channel"] = Rule{Mode: "list", Members: []Member{{ID: "222"}}}
		require.False(t, m.Send(ctx, a, check).OK)
		require.Equal(t, before, f.writes)
		rules["outbound.channel"] = parent
		require.True(t, m.Send(ctx, a, check).OK)
		require.Equal(t, before+1, f.writes)
	}
}

type discordDestinationFixture struct {
	*fake
	recipient  string
	err        error
	writes     []Action
	retryAfter time.Duration
}

func (f *discordDestinationFixture) DiscordDMRecipient(context.Context, string) (string, error) {
	return f.recipient, f.err
}
func (f *discordDestinationFixture) Send(_ context.Context, a Action) Result {
	f.writes = append(f.writes, a)
	if f.retryAfter > 0 {
		return Result{SafeToRetry: true, RetryAfter: f.retryAfter}
	}
	return Result{OK: true}
}
func TestChannelDiscordDestination(t *testing.T) {
	ctx := t.Context()
	m := NewManager(1, nil)
	defer m.Shutdown(ctx)
	c := Connection{ID: "bot", Provider: "discord", Scope: "guild", Account: "bot", Revision: 1, Enabled: true, CredentialRef: "fixture"}
	started := make(chan Generation, 1)
	f := &discordDestinationFixture{fake: &fake{c, new(atomic.Int32), started}, recipient: "333"}
	m.Register("discord", func(context.Context, Connection) (Runtime, error) { return f, nil })
	require.NoError(t, m.Reload([]Connection{c}))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture did not start")
	}
	a := Action{Origin: Origin{Provider: c.Provider, ConnectionID: c.ID, Account: c.Account, Scope: c.Scope, Revision: 1}, Operation: "send", Kind: "channel", Target: "111"}
	rules := Rules{"actions.send": {Mode: "allow"}, "outbound.channel": {Mode: "all"}, "outbound.user": {Mode: "list", Members: []Member{{ID: "333"}}}, "actions.dm": {Mode: "off"}}
	var decision error
	check := func(_ context.Context, action Action) error {
		decision = Document{"": rules}.Evaluate(action, func(field string, m Member) bool { return field == "outbound.user" && m.ID == "333" })
		return decision
	}
	require.False(t, m.Send(ctx, a, check).OK)
	require.ErrorIs(t, decision, ErrUnavailable)
	rules["actions.dm"] = Rule{Mode: "ask"}
	require.False(t, m.Send(ctx, a, check).OK)
	require.ErrorIs(t, decision, ErrReview)
	rules["actions.dm"] = Rule{Mode: "allow"}
	f.recipient = "444"
	require.False(t, m.Send(ctx, a, check).OK)
	f.recipient, f.err = "", ErrUnavailable
	require.True(t, m.Send(ctx, a, check).Blocked)
	require.False(t, m.Status(c.ID, 0).RateLimited)
	f.err = RetryAfter{Delay: 100 * time.Millisecond}
	require.Equal(t, Result{SafeToRetry: true, RetryAfter: 100 * time.Millisecond}, m.Send(ctx, a, check))
	require.True(t, m.Status(c.ID, 0).RateLimited)
	require.Eventually(t, func() bool { return !m.Status(c.ID, 0).RateLimited }, time.Second, 5*time.Millisecond)
	require.Empty(t, f.writes)
	f.recipient, f.err = "333", nil
	require.True(t, m.Send(ctx, a, check).OK)
	require.Equal(t, "user", f.writes[0].Kind)
	require.Equal(t, "333", f.writes[0].Target)
	f.recipient = ""
	require.True(t, m.Send(ctx, a, check).OK)
	require.Equal(t, a, f.writes[1])

	// A listening bot can be healthy and have a temporary send limit.
	f.retryAfter = 100 * time.Millisecond
	require.Equal(t, f.retryAfter, m.Send(ctx, a, check).RetryAfter)
	require.True(t, m.Status(c.ID, 0).RateLimited)
	require.Eventually(t, func() bool { return !m.Status(c.ID, 0).RateLimited }, time.Second, time.Millisecond*5)
}

func TestChannelTemporaryRefreshOutlastsStartupRetries(t *testing.T) {
	m := NewManager(1, nil)
	m.backoff = time.Millisecond
	defer m.Shutdown(context.Background())
	var attempts, active atomic.Int32
	ready := make(chan Generation, 1)
	m.Register("x", func(ctx context.Context, c Connection) (Runtime, error) {
		if attempts.Add(1) <= 9 {
			return nil, ErrRefreshPending
		}
		active.Add(1)
		return &fake{c, &active, ready}, nil
	})
	require.NoError(t, m.Reload([]Connection{{ID: "idle", Account: "11", Scope: "app", Provider: "x", CredentialRef: "fixture", Enabled: true, Revision: 1}}))
	select {
	case <-ready:
		require.EqualValues(t, 10, attempts.Load())
	case <-time.After(3 * time.Second):
		t.Fatal("refresh retries stopped")
	}
}
