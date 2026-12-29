//go:build loadtest

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/internal/testutil/xfixture"
	"github.com/stretchr/testify/require"
)

// Calls reaching the simulated provider are counted separately from queue attempts.
// Hold a subscription lookup outside xfixture.API's lock to simulate one slow grant.
type channelLoadTransport struct {
	*xfixture.API
	slow, release                       chan struct{}
	stall, timeout, outage              atomic.Bool
	calls, streams, polls, posts, wrong atomic.Int64
}

func (f *channelLoadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.calls.Add(1)
	id := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer access-")
	switch path := req.URL.Path; {
	case path == "/2/activity/stream":
		f.streams.Add(1)
	case path == "/2/activity/subscriptions" && req.Method == http.MethodGet:
		if req.URL.Query().Get("user_id") != id {
			f.wrong.Add(1)
		}
		if id == "1000" && !f.stall.Swap(true) {
			close(f.slow)
			select {
			case <-f.release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
	case strings.HasSuffix(path, "/mentions"):
		f.polls.Add(1)
		if path != "/2/users/"+id+"/mentions" {
			f.wrong.Add(1)
		}
		if id == "1001" && !f.timeout.Swap(true) {
			return nil, context.DeadlineExceeded
		}
	}
	return f.API.RoundTrip(req)
}

func TestLoadSharedXAppAndBotQueues(t *testing.T) {
	if os.Getenv("CI") != "" || os.Getenv("GITHUB_ACTIONS") != "" {
		t.Skip("Channel load testing is manual and local only")
	}
	const count = 100
	env := teststores.New(t)
	ctx, base, _, auth, project, _ := setupXServiceTestWithStores(t, env)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	db := env.ChannelConnections.(persistence.XStore)
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Load", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	api := &channelLoadTransport{API: &xfixture.API{Streams: make(chan *io.PipeWriter, 8)}, slow: make(chan struct{}), release: make(chan struct{})}
	api.Hook = func(req *http.Request) (int, string) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/mentions"):
			if req.URL.Path == "/2/users/1002/mentions" && !api.outage.Swap(true) {
				return 503, `{}`
			}
			if req.URL.Query().Get("since_id") == "101" {
				id := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer access-")
				return 200, fmt.Sprintf(`{"data":[{"id":"102","author_id":"77","conversation_id":"99","text":"event 102 for %s","created_at":%q}]}`, id, time.Now().UTC().Format(time.RFC3339))
			}
			return 200, `{"data":[]}`
		case req.URL.Path == "/2/tweets" && api.posts.Add(1) == 1:
			return 429, `{"limit_scope":"app","retry_after":1}`
		}
		return 0, ""
	}
	start := func() *XAccounts {
		r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
		r.ConfigureConnections(db, channel.NewManager(8, db), db.Authorize)
		r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
		base.SetRuntime(nil, nil, nil, func(context.Context, ChannelChatRunRequest) {}, nil, nil, nil, r)
		t.Cleanup(func() { require.NoError(t, r.manager.Shutdown(context.Background())) })
		return OpenXAccounts(t.Context(), db, base, xfixture.Redirect, xfixture.LoadKey, api)
	}
	x := start()
	app := x.seal(appLabel(channel.Connection{OwnerID: models.DefaultOrgID, Scope: "app"}), xApp{Bearer: "app-bearer"})
	var origins []channel.Origin
	for _, sender := range []string{"77", "88"} {
		require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: project.ID, XUserID: sender, Username: "sender" + sender, ApplicationUserID: models.BootstrapUserID}))
	}
	for n := range count {
		id := fmt.Sprint(1000 + n)
		c := channel.Connection{ID: "load-" + id, Provider: "x", Scope: "app", OwnerID: models.DefaultOrgID, Account: id, DisplayName: "user" + id, Config: `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read","tweet.write"]}`}
		token := xToken{Access: "access-" + id, Refresh: "refresh-" + id, Scope: "tweet.read tweet.write", Until: time.Now().Add(time.Hour).Unix()}
		require.NoError(t, db.XCommit(ctx, project.ID, persistence.XGrant{C: c, App: app, AppCap: 2500, Cap: 25, Estimate: 1, Token: x.seal(grantLabel(c), token)}, false, false))
		o, err := db.Resolve(ctx, project.ID, "x", c.ID)
		require.NoError(t, err)
		o.Principal = models.BootstrapUserID
		origins = append(origins, o)
		for _, sender := range []string{"77", "88"} {
			require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: sender, RunAs: o.Principal}, false))
		}
	}
	nativePolicy(t, ctx, db, project.ID, "x", nativeMode("inbound.account", "all"), nativeMode("inbound.sender", "list"), nativeList("", "inbound.sender", "77"), nativeMode("actions.send", "allow"), nativeMode("outbound.account", "all"))
	waitMembers := func(want int) {
		t.Helper()
		require.Eventually(t, func() bool {
			x.mu.Lock()
			defer x.mu.Unlock()
			s := x.streams["app"]
			return s != nil && s.connected && len(s.members) == want
		}, 30*time.Second, 10*time.Millisecond, "expected %d active X receivers", want)
	}
	stream := func() *io.PipeWriter {
		t.Helper()
		select {
		case w := <-api.Streams:
			waitMembers(count)
			return w
		case <-time.After(20 * time.Second):
			t.Fatal("missing shared stream")
			return nil
		}
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	workers := runtime.NumGoroutine()
	begin := time.Now()
	require.NoError(t, x.router.ReloadConnections(ctx))
	select {
	case <-api.slow:
	case <-time.After(20 * time.Second):
		t.Fatal("missing slow grant")
	}
	waitMembers(count - 1)
	fast := time.Since(begin)
	close(api.release)
	w := stream()
	startup := time.Since(begin)
	runtime.GC()
	runtime.ReadMemStats(&after)
	t.Logf("X receivers=%d app=1 open slots=8 startup=%v 99 ready with 1 stalled=%v heap bytes=%d->%d goroutines=%d->%d API calls=%d", count, startup, fast, before.HeapAlloc, after.HeapAlloc, workers, runtime.NumGoroutine(), api.calls.Load())
	require.EqualValues(t, 1, api.streams.Load())
	require.Zero(t, api.polls.Load())
	write := func(event, sender string) {
		t.Helper()
		for _, o := range origins {
			_, err := fmt.Fprintf(w, `{"data":{"created_at":%q,"event_type":"post.mention.create","filter":{"user_id":%q},"tag":"ov-%s","payload":{"id":%q,"author_id":%q,"conversation_id":"99","text":"event %s for %s"}}}`+"\n", time.Now().UTC().Format(time.RFC3339), o.Account, o.ConnectionID, event, sender, event, o.Account)
			require.NoError(t, err)
		}
	}
	waitCursor := func(want string) {
		t.Helper()
		require.Eventually(t, func() bool {
			for _, o := range origins {
				id, page, err := db.Checkpoint(ctx, o.ConnectionID)
				if err != nil || id != want || page != "" {
					return false
				}
			}
			return true
		}, 45*time.Second, 30*time.Millisecond, "waiting for all 100 checkpoints at %s", want)
	}
	finishBots := startBotQueueLoad(t, ctx, x.router, project.ID)
	begin = time.Now()
	write("100", "88")
	write("101", "77")
	write("101", "77")
	waitCursor("101")
	t.Logf("X stream 300 frames (100 denied, 100 allowed + replay) to all checkpoints=%v", time.Since(begin))
	begin = time.Now()
	require.NoError(t, w.Close()) // Drop all 100 listeners at once.
	w = stream()
	write("101", "77")
	write("102", "77")
	waitCursor("102")
	t.Logf("X reconnect and handoff=%v polls=%d streams=%d", time.Since(begin), api.polls.Load(), api.streams.Load())
	require.True(t, api.timeout.Load() && api.outage.Load())
	require.EqualValues(t, 2, api.streams.Load())
	// One app-wide 429 must defer a second account without a second HTTP
	// request. The simulator records the uncertain post before losing its reply.
	var expectedWrites []string
	queue := func(i int) {
		o := origins[i]
		body := "publish " + o.Account
		if i == 2 {
			body = "uncertain"
		}
		a := channel.Action{Origin: o, Kind: "account", Target: "me", Operation: "send", Body: body}
		require.NoError(t, db.Queue(ctx, o.ConnectionID, a, time.Now()))
		expectedWrites = append(expectedWrites, o.Account+":"+body)
	}
	checkState := func(i int, want string) {
		t.Helper()
		state, err := env.Fixtures.ChannelDeliveryState(ctx, origins[i].ConnectionID)
		require.NoError(t, err)
		require.Equal(t, want, state, "delivery %d", i)
	}
	for i := range 2 {
		queue(i)
		require.NoError(t, x.router.DeliverJob(ctx, origins[i].ConnectionID))
		checkState(i, "retry")
	}
	require.EqualValues(t, 1, api.posts.Load())
	require.Eventually(t, func() bool {
		ids, err := db.Due(ctx)
		return err == nil && slices.Contains(ids, origins[0].ConnectionID) && slices.Contains(ids, origins[1].ConnectionID)
	}, 6*time.Second, 20*time.Millisecond)
	for i := 2; i < count; i++ {
		queue(i)
	}
	begin = time.Now()
	// Two delivery passes compete for the same page of claims.
	var passes sync.WaitGroup
	for range 2 {
		passes.Go(func() {
			if err := x.router.RunDeliveryPass(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	passes.Wait()
	require.NoError(t, x.router.RunDeliveryPass(ctx))
	for i := range origins {
		if i == 2 {
			checkState(i, "unknown")
		} else {
			checkState(i, "sent")
		}
	}
	t.Logf("X queue drain after app reset=%v 100 jobs, 2 retry states, POST calls=%d", time.Since(begin), api.posts.Load())
	finishBots()
	require.NoError(t, x.router.manager.Shutdown(ctx))
	x = start()
	require.NoError(t, x.router.ReloadConnections(ctx))
	w = stream()
	write("101", "77")
	write("102", "77")
	write("103", "77")
	waitCursor("103")
	require.NoError(t, x.router.RunDeliveryPass(ctx))
	for _, o := range origins {
		require.ErrorIs(t, x.router.DeliverJob(ctx, o.ConnectionID), channel.ErrUnavailable)
	}
	checkState(2, "unknown")
	require.NoError(t, x.router.manager.Shutdown(ctx))
	require.EqualValues(t, count+1, api.posts.Load())
	require.ElementsMatch(t, expectedWrites, api.Writes)
	require.EqualValues(t, 3, api.streams.Load())
	require.Zero(t, api.wrong.Load())
	tasks, err := env.Tasks.ListByProject(ctx, project.ID, string(models.CategoryChat))
	require.NoError(t, err)
	inputs, err := env.ThreadInputs.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)
	var got, want []string
	check := func(kind, id, text string) {
		o, err := db.Origin(ctx, kind, id)
		require.NoError(t, err)
		require.Equal(t, "77", o.Sender)
		require.Equal(t, "load-"+o.Account, o.ConnectionID)
		require.Contains(t, text, "event "+o.Parent+" for "+o.Account)
		got = append(got, o.ConnectionID+"/"+o.Parent)
	}
	for _, task := range tasks {
		check("task", task.ID, task.Prompt)
	}
	for _, input := range inputs {
		check("input", input.ID, input.Content)
	}
	for _, o := range origins {
		for _, event := range []string{"101", "102", "103"} {
			want = append(want, o.ConnectionID+"/"+event)
		}
	}
	require.ElementsMatch(t, want, got)
	t.Logf("X effects=%d tasks=%d queued=%d API calls=%d polls=%d writes=%d wrong lookups=%d, zero duplicate or unintended effects", len(got), len(tasks), len(inputs), api.calls.Load(), api.polls.Load(), len(api.Writes), api.wrong.Load())
	checkSharedAppLoadBudget(t, ctx, x, api, origins)
}

// Take identical balance snapshots after stopping the listeners. Concurrent
// requests must reserve against the live shared balance before reaching HTTP.
func checkSharedAppLoadBudget(t *testing.T, ctx context.Context, x *XAccounts, api *channelLoadTransport, origins []channel.Origin) {
	t.Helper()
	const remaining = 7
	first, err := x.db.XLoad(ctx, origins[0].ConnectionID)
	require.NoError(t, err)
	require.NoError(t, x.db.XSetAppCap(ctx, origins[0].Project, first, first.AppUsed+remaining))
	before := api.calls.Load()
	var wg sync.WaitGroup
	var throttled atomic.Int64
	start := make(chan struct{})
	grants := make([]persistence.XGrant, len(origins))
	for i, o := range origins {
		grants[i], err = x.db.XLoad(ctx, o.ConnectionID)
		require.NoError(t, err)
		require.EqualValues(t, remaining, grants[i].AppCap-grants[i].AppUsed)
	}
	for _, g := range grants {
		wg.Go(func() {
			<-start
			var token xToken
			if err := x.unseal(grantLabel(g.C), g.Token, &token); err != nil {
				t.Error(err)
				return
			}
			user, err := x.me(ctx, g, token)
			var retry channel.RetryAfter
			if errors.As(err, &retry) && retry.Delay > 0 {
				throttled.Add(1)
			} else if err != nil || user.ID != g.C.Account {
				t.Errorf("unexpected lookup for account %s, got %s, error %v", g.C.Account, user.ID, err)
			}
		})
	}
	close(start)
	wg.Wait()
	last, err := x.db.XLoad(ctx, first.C.ID)
	require.NoError(t, err)
	t.Logf("shared app budget: requests=%d available=%d provider calls=%d locally throttled=%d used=%d cap=%d", len(grants), remaining, api.calls.Load()-before, throttled.Load(), last.AppUsed, last.AppCap)
	require.EqualValues(t, remaining, api.calls.Load()-before)
	require.EqualValues(t, len(grants)-remaining, throttled.Load())
	require.Equal(t, last.AppCap, last.AppUsed)
}

// Exercise the shared gateway boundary under the same SQLite load as the X
// receivers. Each installation sees identical native IDs and has its own lease.
func startBotQueueLoad(t *testing.T, ctx context.Context, r *ChannelMessageRouter, project string) func() {
	t.Helper()
	const events = 16
	db := r.connections
	work, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	stop := func() { cancel(); workers.Wait() }
	t.Cleanup(stop)
	var bots []botMessage
	for _, provider := range []string{"slack", "discord", "telegram"} {
		kind, target, sender := "channel", "123", "71"
		switch provider {
		case "slack":
			kind, target, sender = "channel", "C1", "U1"
		case "telegram":
			kind, target = "chat", "-123"
		}
		for i := range 2 {
			c := channel.Connection{ID: fmt.Sprintf("%s-%d", provider, i), Provider: provider, Scope: provider, Account: fmt.Sprint(42 + i), OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_bots", Revision: 1}
			if provider == "slack" {
				c.Scope = fmt.Sprint("T", i+1)
			}
			require.NoError(t, db.Save(ctx, c, 0))
			require.NoError(t, db.Assign(ctx, project, c.ID, true, false, 0))
			m := botMessage{connection: c.ID, provider: provider, scope: c.Scope, account: c.Account, lease: "lease-" + c.ID, sender: sender, conversation: target, kind: kind, target: target}
			require.NoError(t, db.Acquire(ctx, c, m.lease))
			// The simulated gateways bypass Manager.attempt. Match its heartbeat
			// even on race builds where intake can outlast the 30s lease.
			workers.Go(func() {
				ticker := time.NewTicker(10 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-work.Done():
						return
					case <-ticker.C:
						if err := db.Renew(ctx, c, m.lease); err != nil {
							t.Errorf("gateway %s lost its lease: %v", c.ID, err)
							return
						}
					}
				}
			})
			bots = append(bots, m)
		}
		allow := nativeMode("inbound.sender", "all")
		allow.RunAs = models.BootstrapUserID
		nativePolicy(t, ctx, db, project, provider, allow, nativeMode("inbound."+kind, "all"))
	}
	var expected, effects []string
	var lag []time.Duration
	started := make(map[string]time.Time)
	for i := range events {
		for _, m := range bots {
			m.id = fmt.Sprint(i + 1)
			m.thread = fmt.Sprint(i%4 + 1)
			key := m.connection + "/" + m.id
			m.payload = []byte(key)
			expected = append(expected, key)
			started[key] = time.Now()
			require.True(t, r.receiveInstallation(ctx, m), key)
			require.True(t, r.receiveInstallation(ctx, m), key)
		}
	}
	var mu sync.Mutex
	var attempts atomic.Int64
	for _, m := range bots {
		var failed atomic.Bool
		workers.Go(func() {
			r.runInbound(work, m.connection, m.lease, func(actor context.Context, e channel.Event, payload []byte) bool {
				attempts.Add(1)
				key := m.connection + "/" + e.ID
				o := e.Origin
				if o.ConnectionID != m.connection || o.Provider != m.provider || o.Account != m.account || o.Scope != m.scope || o.Project != project || o.Sender != m.sender || o.Principal != models.BootstrapUserID || string(payload) != key {
					t.Errorf("wrong bot origin for %s: %+v", key, o)
				}
				if e.ID == "1" && !failed.Swap(true) {
					failInbound(actor, "provider unavailable", false)
					return false
				}
				_, err := r.acceptBot(actor, e, "task", func(persistence.Tx) (string, error) {
					mu.Lock()
					defer mu.Unlock()
					effects = append(effects, key)
					lag = append(lag, time.Since(started[key]))
					return persistence.NewID(), nil
				})
				if err != nil {
					t.Errorf("bot %s accept failed: %v", key, err)
				}
				return err == nil
			})
		})
	}
	return func() {
		require.Eventually(t, func() bool {
			pending, err := r.InboundMessages(ctx, project)
			return err == nil && len(pending) == 0
		}, 15*time.Second, 50*time.Millisecond)
		stop()
		require.ElementsMatch(t, expected, effects)
		require.EqualValues(t, len(expected)+len(bots), attempts.Load())
		slices.Sort(lag)
		t.Logf("Slack/Discord/Telegram installations=%d events each=%d + replay, handoffs=%d retries=%d effects=%d queue lag p50=%v p95=%v max=%v", len(bots), events, attempts.Load(), attempts.Load()-int64(len(effects)), len(effects), lag[len(lag)/2], lag[len(lag)*95/100], lag[len(lag)-1])
		for _, m := range bots {
			require.NoError(t, db.Release(ctx, m.connection, m.lease))
		}
	}
}
