package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/internal/testutil/xfixture"
	"github.com/stretchr/testify/require"
)

func verifyXIntakeSender(t *testing.T, ctx context.Context, x *XAccounts, project string, connections ...string) *models.XAuthorizedUser {
	t.Helper()
	sender := &models.XAuthorizedUser{ProjectID: project, XUserID: "77", ApplicationUserID: models.BootstrapUserID}
	require.NoError(t, x.base.authRepo.Create(ctx, sender))
	for _, id := range connections {
		o, err := x.db.Resolve(ctx, project, "x", id)
		require.NoError(t, err)
		require.NoError(t, x.db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: sender.XUserID, RunAs: sender.ApplicationUserID}, false))
	}
	return sender
}

func TestXStreamBudgetPause(t *testing.T) {
	env := teststores.New(t)
	ctx, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	db := env.ChannelConnections.(persistence.XStore)
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	delivered := make(chan string, 1)
	var deletes, polls, resumed atomic.Int32
	var fail, appLimit atomic.Bool
	fail.Store(true)
	api := &xfixture.API{Streams: make(chan *io.PipeWriter, 4), Hook: func(req *http.Request) (int, string) {
		if strings.HasSuffix(req.URL.Path, "/mentions") {
			if req.URL.Path == "/2/users/11/mentions" {
				if req.URL.Query().Get("since_id") != "100" {
					t.Error("lost the recovery checkpoint")
				}
				resumed.Add(1)
				return 200, `{"data":[{"id":"101","author_id":"77","conversation_id":"99","text":"before budget pause","created_at":"2025-01-01T00:00:00Z"}]}`
			}
			if req.URL.Path != "/2/users/22/mentions" {
				t.Errorf("unexpected mention poll %s", req.URL.Path)
			}
			polls.Add(1)
			return 200, `{"data":[]}`
		}
		if req.Method == "DELETE" {
			if req.URL.Path != "/2/activity/subscriptions/11" && !(appLimit.Load() && req.URL.Path == "/2/activity/subscriptions/22") {
				t.Errorf("unexpected removal %s", req.URL.Path)
			}
			deletes.Add(1)
			if fail.Load() {
				return 503, "{}"
			}
		}
		return 0, ""
	}}
	start := func() (*XAccounts, *channel.Manager) {
		m := channel.NewManager(2, db)
		router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
		router.ConfigureConnections(db, m, db.Authorize)
		base.SetRuntime(nil, nil, nil, func(_ context.Context, req ChannelChatRunRequest) { delivered <- req.Message }, nil, nil, nil, router)
		x := OpenXAccounts(t.Context(), db, base, xfixture.Redirect, xfixture.LoadKey, api)
		x.SetAlertService(NewAlertService(env.Alerts, nil))
		t.Cleanup(func() { _ = m.Shutdown(ctx) })
		return x, m
	}
	x, m := start()
	app := x.seal(appLabel(channel.Connection{OwnerID: models.DefaultOrgID, Scope: "app"}), xApp{Bearer: "app-bearer"})
	for _, id := range []string{"11", "22"} {
		c := channel.Connection{ID: "receiver-" + id, Provider: "x", Scope: "app", OwnerID: models.DefaultOrgID, Account: id, DisplayName: "user" + id, Config: `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read"]}`}
		token := xToken{Access: "access-" + id, Refresh: "refresh-" + id, Scope: "tweet.read", Until: time.Now().Unix() + 3600}
		require.NoError(t, db.XCommit(ctx, project.ID, persistence.XGrant{C: c, App: app, Token: x.seal(grantLabel(c), token), AppCap: 18, Cap: 10, Estimate: 1}, false, false))
	}
	verifyXIntakeSender(t, ctx, x, project.ID, "receiver-11", "receiver-22")
	change := channel.Changes{Provider: "x"}
	snap, err := db.Permissions(ctx, project.ID, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	for _, field := range []string{"inbound.account", "inbound.sender"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: field, Op: "mode", Mode: "all"})
	}
	_, err = db.Permissions(ctx, project.ID, []channel.Changes{change}, true)
	require.NoError(t, err)
	require.NoError(t, x.router.ReloadConnections(ctx))
	members := func(n int) bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		s := x.streams["app"]
		return s != nil && s.connected && s.members["22"] != nil && len(s.members) == n
	}
	require.Eventually(t, func() bool { return members(2) }, 4*time.Second, 10*time.Millisecond)
	g, err := db.XLoad(ctx, "receiver-11")
	require.NoError(t, err)
	// Recovery began before the pause. Unsubscribing must not lose this work.
	x.mu.Lock()
	receiver := x.streams["app"].members["11"]
	x.mu.Unlock()
	require.NoError(t, db.XAdvanceCheckpoint(ctx, g.C, receiver.lease, "100"))
	_, err = receiver.pinRecovery(ctx, receiver.lease)
	require.NoError(t, err)
	require.NoError(t, db.XReserve(ctx, g, g.Cap-g.Used-1))
	g, err = db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.NoError(t, x.reserve(ctx, g))
	alerts := func() []models.Alert {
		rows, e := env.Alerts.ListByProject(ctx, project.ID, 20)
		if e != nil {
			return nil
		}
		return rows
	}
	require.Eventually(t, func() bool { return members(1) && len(alerts()) == 1 && deletes.Load() >= 2 }, 5*time.Second, 20*time.Millisecond)
	first := alerts()[0]
	require.Equal(t, xStreamBudget, first.Source)
	require.Len(t, api.Streams, 1)
	require.NoError(t, m.Shutdown(ctx))
	require.Zero(t, polls.Load())
	previous := deletes.Load()
	x, _ = start()
	require.NoError(t, x.router.ReloadConnections(ctx))
	require.Eventually(t, func() bool { return members(1) && deletes.Load() > previous }, 4*time.Second, 10*time.Millisecond)
	require.Equal(t, first.ID, alerts()[0].ID)
	fail.Store(false)
	require.Eventually(t, func() bool {
		v, e := db.XLoad(ctx, g.C.ID)
		return e == nil && v.Subscription == "" && len(alerts()) == 0
	}, 5*time.Second, 10*time.Millisecond)
	require.True(t, members(1))
	require.Error(t, db.XReserve(ctx, g, 1))
	require.Zero(t, resumed.Load(), "no recovery while out of budget")
	require.NoError(t, env.Fixtures.ExpireXCosts(ctx, g.C.ID))
	require.Eventually(t, func() bool { return members(2) }, 20*time.Second, 50*time.Millisecond)
	require.Len(t, api.Streams, 2, "only the restart should open a second HTTP stream")
	require.EqualValues(t, 1, polls.Load(), "only the active account catches up after restart")
	select {
	case message := <-delivered:
		require.Equal(t, "before budget pause", message)
	case <-time.After(3 * time.Second):
		t.Fatal("saved recovery did not resume after the budget reset")
	}
	require.Eventually(t, func() bool {
		id, page, err := db.Checkpoint(ctx, g.C.ID)
		return err == nil && id == "101" && page == ""
	}, 3*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, resumed.Load())
	v, err := db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, "11", v.Subscription)

	// Exhaust the common allowance while both accounts have room individually.
	appLimit.Store(true)
	other, err := db.XLoad(ctx, "receiver-22")
	require.NoError(t, err)
	require.NoError(t, db.XReserve(ctx, other, other.Cap-other.Used-1))
	v, err = db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.NoError(t, db.XReserve(ctx, v, v.AppCap-v.AppUsed-1))
	v, err = db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.NoError(t, x.reserve(ctx, v))
	require.Eventually(t, func() bool {
		for _, id := range []string{g.C.ID, other.C.ID} {
			grant, e := db.XLoad(ctx, id)
			if e != nil || grant.Subscription != "" || grant.Used >= grant.Cap || grant.AppUsed != grant.AppCap {
				return false
			}
		}
		return true
	}, 3*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, polls.Load(), "no additional polls at the shared cap")
}

func TestXIntakeAccountAllowlist(t *testing.T) {
	for _, mode := range []string{"stream", "poll"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			env := teststores.New(t)
			ctx, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
			ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
			db := env.ChannelConnections.(persistence.XStore)
			manager := channel.NewManager(2, db)
			router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			router.ConfigureConnections(db, manager, db.Authorize)
			base.SetRuntime(nil, nil, nil, nil, nil, nil, nil, router)
			var polls, removals atomic.Int32
			api := &xfixture.API{Streams: make(chan *io.PipeWriter, 2), Hook: func(req *http.Request) (int, string) {
				switch req.URL.Path {
				case "/2/users/22/mentions":
					t.Error("excluded account polled mentions")
					return 200, `{"data":[]}`
				case "/2/users/11/mentions":
					polls.Add(1)
					return 200, `{"data":[]}`
				case "/2/activity/subscriptions/22":
					if req.Method == http.MethodDelete {
						removals.Add(1)
					}
				}
				return 0, ""
			}}
			x := OpenXAccounts(t.Context(), db, base, xfixture.Redirect, xfixture.LoadKey, api)
			defer manager.Shutdown(ctx)
			var credentials xApp
			if mode == "stream" {
				credentials.Bearer = "app-bearer"
			}
			app := x.seal(appLabel(channel.Connection{OwnerID: models.DefaultOrgID, Scope: "app"}), credentials)
			for _, id := range []string{"11", "22"} {
				c := channel.Connection{ID: "receiver-" + id, Provider: "x", Scope: "app", OwnerID: models.DefaultOrgID, Account: id, Config: `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read"]}`}
				token := xToken{Access: "access-" + id, Refresh: "refresh-" + id, Scope: "tweet.read", Until: time.Now().Unix() + 3600}
				require.NoError(t, db.XCommit(ctx, project.ID, persistence.XGrant{C: c, App: app, Token: x.seal(grantLabel(c), token), AppCap: 50, Cap: 20, Estimate: 1}, false, false))
				o, err := db.Resolve(ctx, project.ID, "x", c.ID)
				require.NoError(t, err)
				require.NoError(t, db.RecordMember(ctx, o, "inbound.account", channel.Member{ID: "11"}, false))
				if id == "22" && mode == "stream" {
					c.Revision = o.Revision
					require.NoError(t, db.XSubscription(ctx, c, "22"))
				}
			}
			sender := verifyXIntakeSender(t, ctx, x, project.ID, "receiver-11", "receiver-22")
			change := channel.Changes{Provider: "x"}
			snap, err := db.Permissions(ctx, project.ID, []channel.Changes{change}, false)
			require.NoError(t, err)
			change.Version = snap[0].Version
			change.Edits = []channel.Edit{
				{IDs: []string{""}, Field: "inbound.account", Op: "mode", Mode: "list"},
				{IDs: []string{""}, Field: "inbound.account", Op: "add", Members: []channel.Member{{ID: "11"}}},
				{IDs: []string{""}, Field: "inbound.sender", Op: "mode", Mode: "all"},
			}
			_, err = db.Permissions(ctx, project.ID, []channel.Changes{change}, true)
			require.NoError(t, err)
			allowed, err := db.XListening(ctx, "receiver-22")
			require.NoError(t, err)
			require.False(t, allowed)
			require.NoError(t, router.ReloadConnections(ctx))
			require.Eventually(t, func() bool {
				statuses, err := x.List(ctx, project.ID)
				if err != nil {
					return false
				}
				var active bool
				for _, v := range statuses {
					if v.Connection.ID == "receiver-11" {
						active = v.Streaming || v.PollHealthy
					}
				}
				if !active {
					return false
				}
				if mode == "poll" {
					return polls.Load() == 1
				}
				excluded, err := db.XLoad(ctx, "receiver-22")
				return err == nil && excluded.Subscription == "" && removals.Load() == 1 && len(api.Streams) == 1
			}, 4*time.Second, 10*time.Millisecond)
			excluded, err := db.XLoad(ctx, "receiver-22")
			require.NoError(t, err)
			require.Empty(t, excluded.Subscription)
			require.Zero(t, excluded.Used)
			// Even in allow-all mode, losing the last verified sender stops paid intake.
			require.NoError(t, env.XAuth.Delete(ctx, project.ID, sender.ID))
			allowed, err = db.XListening(ctx, "receiver-11")
			require.NoError(t, err)
			require.False(t, allowed)
			require.Eventually(t, func() bool {
				statuses, e := x.List(ctx, project.ID)
				for _, v := range statuses {
					if v.Connection.ID == "receiver-11" {
						g, err := db.XLoad(ctx, v.Connection.ID)
						return e == nil && err == nil && g.Subscription == "" && !v.Streaming && !v.Polling
					}
				}
				return false
			}, 20*time.Second, 100*time.Millisecond)
			verifyXIntakeSender(t, ctx, x, project.ID, "receiver-11")
			require.Eventually(t, func() bool {
				if mode == "poll" {
					return polls.Load() == 2
				}
				return len(api.Streams) == 2
			}, 20*time.Second, 100*time.Millisecond)
		})
	}
}

func TestXPausedIntakeRefreshesRejectedLookup(t *testing.T) {
	ctx, x, api, g, _ := setupXRefresh(t, time.Hour)
	require.NoError(t, x.db.XReserve(ctx, g, g.Cap))
	require.NoError(t, x.db.XSubscription(ctx, g.C, xSubscriptionPending))
	g, err := x.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	var rejected, refreshes, deletes atomic.Int32
	api.Hook = func(req *http.Request) (int, string) {
		switch req.URL.Path {
		case "/2/oauth2/token":
			refreshes.Add(1)
			return 0, ""
		case "/2/activity/subscriptions":
			if req.Header.Get("Authorization") == "Bearer old" {
				rejected.Add(1)
				return 401, "{}"
			}
			if req.Header.Get("Authorization") != "Bearer access-11" || req.Method != http.MethodGet {
				t.Error("expected a lookup with the refreshed token")
			}
			return 200, `{"data":[{"subscription_id":"11","event_type":"post.mention.create","filter":{"user_id":"11"},"tag":"ov-idle"}]}`
		case "/2/activity/subscriptions/11":
			if req.Method != http.MethodDelete || req.Header.Get("Authorization") != "Bearer access-11" {
				t.Error("expected removal with the refreshed token")
			}
			deletes.Add(1)
			return 200, `{"data":{"deleted":true}}`
		default:
			t.Errorf("unexpected request %s", req.URL.Path)
			return 400, "{}"
		}
	}
	r := &xRuntime{XAccounts: x, c: g.C, opts: xAccountConfig{Intake: true}}
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = r.waitForIntake(run, channel.Generation{}, g, nil) }()
	defer func() { cancel(); <-done }()
	require.Eventually(t, func() bool {
		current, err := x.db.XLoad(ctx, g.C.ID)
		return err == nil && current.Subscription == "" && current.Used == current.Cap
	}, 4*time.Second, 20*time.Millisecond)
	require.EqualValues(t, 1, rejected.Load())
	require.EqualValues(t, 1, refreshes.Load())
	require.EqualValues(t, 1, deletes.Load())
}

func TestXPausedIntakeStopsRejectedRemoval(t *testing.T) {
	ctx, x, api, g, _ := setupXRefresh(t, time.Hour)
	o, err := x.db.Inbound(ctx, g.C.ID, "", g.C.Account)
	require.NoError(t, err)
	require.NoError(t, x.db.XSubscription(ctx, g.C, "11"))
	g, err = x.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	var calls atomic.Int32
	api.Hook = func(req *http.Request) (int, string) {
		if req.Method != "DELETE" {
			t.Errorf("unexpected request %s", req.Method)
		}
		if calls.Add(1) == 1 {
			return 400, "{}"
		}
		return 200, `{"data":{"deleted":true}}`
	}
	run, cancel := context.WithTimeout(ctx, 5*time.Second)
	r := &xRuntime{XAccounts: x, c: g.C, budgetCheck: make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); _ = r.waitForIntake(run, channel.Generation{}, g, nil) }()
	defer func() { cancel(); <-done }()
	pulse := func() {
		select {
		case r.budgetCheck <- struct{}{}:
		case <-run.Done():
			t.Fatal("intake worker stopped")
		}
	}
	pulse()
	// Even once the initial one-second backoff would have elapsed, checks
	// must not reissue a permanent rejection with unchanged credentials.
	require.Never(t, func() bool { return calls.Load() > 1 }, 1200*time.Millisecond, 25*time.Millisecond)
	pulse()
	pulse()
	require.EqualValues(t, 1, calls.Load())
	require.NoError(t, x.db.XRotateApp(ctx, o.Project, g, x.seal(appLabel(g.C), xApp{Bearer: "replacement"})))
	pulse()
	pulse()
	require.EqualValues(t, 2, calls.Load())
	after, err := x.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.Empty(t, after.Subscription)
}

func TestXStreamCapWarning(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cap, appCap int64
		want        string
	}{
		{"account", 2, 10, "account limit"},
		{"shared", 10, 3, "shared app limit"},
		{"both", 2, 2, "account and shared app limits"},
		{"exact", 4, 4, ""},
		{"reconnect", 3, 10, "$0.000004"},
		{"rejoin", 10, 2, "$0.000003"},
		{"second-page", 4, 10, "$0.000005"},
		{"concurrent-join", 3, 10, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := teststores.New(t)
			ctx, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
			ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
			db := env.ChannelConnections.(persistence.XStore)
			router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			router.ConfigureConnections(db, channel.NewManager(1, db), db.Authorize)
			base.SetRuntime(nil, nil, nil, nil, nil, nil, nil, router)
			api := &xfixture.API{}
			x := OpenXAccounts(t.Context(), db, base, xfixture.Redirect, xfixture.LoadKey, api)
			x.SetAlertService(NewAlertService(env.Alerts, nil))
			c := channel.Connection{ID: "receiver", Provider: "x", Scope: "app", OwnerID: models.DefaultOrgID, Account: "11", DisplayName: "Company", Config: `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read"]}`}
			token := xToken{Access: "access-11", Refresh: "refresh-11", Scope: "tweet.read", Until: time.Now().Unix() + 3600}
			app := x.seal(appLabel(c), xApp{Bearer: "app-bearer"})
			require.NoError(t, db.XCommit(ctx, project.ID, persistence.XGrant{C: c, App: app, Token: x.seal(grantLabel(c), token), Cap: tc.cap, AppCap: tc.appCap, Estimate: 1}, false, false))
			g, err := db.XLoad(ctx, c.ID)
			require.NoError(t, err)
			r := &xRuntime{XAccounts: x, c: g.C}
			b := events.NewBroadcaster()
			sub, err := b.SubscribeProject(project.ID)
			require.NoError(t, err)
			defer b.Unsubscribe(sub)
			r.alerts.broadcaster = b
			switch tc.name {
			case "reconnect", "rejoin", "second-page", "concurrent-join":
				api.Hook = func(req *http.Request) (int, string) {
					if req.URL.Path == "/2/activity/subscriptions" {
						if tc.name == "second-page" && req.URL.Query().Get("pagination_token") == "" {
							return 200, `{"data":[],"meta":{"next_token":"two"}}`
						}
						if tc.name == "concurrent-join" {
							// Another account opened the stream while our lookup was in flight.
							r.mu.Lock()
							r.streams[c.Scope] = &xStream{bearerID: xDigest("app-bearer"), members: map[string]*xRuntime{"other": {}}}
							r.mu.Unlock()
						}
						return 200, `{"data":[{"event_type":"post.mention.create","filter":{"user_id":"11"},"tag":"ov-receiver","subscription_id":"11"}]}`
					}
					return 503, "{}"
				}
				if tc.name == "rejoin" {
					r.streams[c.Scope] = &xStream{bearerID: xDigest("app-bearer"), members: map[string]*xRuntime{"other": {}}}
				}
				require.NoError(t, r.joinStream(ctx, g, token, true))
				defer r.leaveStream()
				rows, err := r.alerts.ListByProject(ctx, project.ID, 10)
				require.NoError(t, err)
				if tc.want == "" {
					require.Empty(t, rows)
					require.Empty(t, sub)
					return
				}
				require.Len(t, rows, 1)
				require.Contains(t, rows[0].Message, tc.want)
				return
			}
			// Normal spending must not trigger a configuration warning.
			if tc.want == "" {
				require.NoError(t, db.XReserve(ctx, g, 2))
				g, err = db.XLoad(ctx, c.ID)
				require.NoError(t, err)
			}
			// Stop after lookup so no background stream is needed.
			api.Hook = func(req *http.Request) (int, string) {
				if req.Method == "POST" {
					return 400, "{}"
				}
				return 0, ""
			}
			pollOnly := g
			pollOnly.App = x.seal(appLabel(c), xApp{})
			require.ErrorIs(t, r.joinStream(ctx, pollOnly, token, false), errXNoBearer)
			require.Empty(t, sub)
			if tc.name == "shared" {
				// Joining a shared stream only needs three charges.
				r.streams[c.Scope] = &xStream{}
				require.ErrorIs(t, r.joinStream(ctx, g, token, false), errXRejected)
				require.Empty(t, sub)
				delete(r.streams, c.Scope)
				require.NoError(t, env.Fixtures.ExpireXCosts(ctx, c.ID))
			}
			require.ErrorIs(t, r.joinStream(ctx, g, token, false), errXRejected)
			if tc.want == "" {
				require.Empty(t, sub)
				return
			}
			require.NotEmpty(t, sub)
			ev := <-sub
			require.Equal(t, xStreamCap, ev.AlertSource)
			require.Equal(t, "warning", ev.AlertSeverity)
			require.Contains(t, ev.AlertTitle, "@Company")
			require.Equal(t, "/alerts", ev.AlertURL)
			r.warnStreamCap(ctx, g, 4)
			fixed := g
			fixed.Cap, fixed.AppCap = 4, 4
			r.warnStreamCap(ctx, fixed, 4)
			rows, err := r.alerts.ListByProject(ctx, project.ID, 10)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Contains(t, rows[0].Message, tc.want)
			require.Contains(t, rows[0].Message, "$0.000004")
			require.NotContains(t, rows[0].Message, "polling")
			require.NoError(t, r.alerts.Delete(ctx, project.ID, ev.AlertID))
			r2 := OpenXAccounts(t.Context(), r.db, r.base, xfixture.Redirect, xfixture.LoadKey, api)
			r2.SetAlertService(r.alerts)
			restart := &xRuntime{XAccounts: r2, c: g.C}
			require.NoError(t, env.Fixtures.ExpireXCosts(ctx, c.ID))
			require.ErrorIs(t, restart.joinStream(ctx, g, token, false), errXRejected)
			rows, err = r.alerts.ListByProject(ctx, project.ID, 10)
			require.NoError(t, err)
			require.Empty(t, rows)
			for len(sub) > 0 {
				require.NotEqual(t, xStreamCap, (<-sub).AlertSource)
			}
		})
	}
}
