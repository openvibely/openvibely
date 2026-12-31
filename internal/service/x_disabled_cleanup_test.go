package service

import (
	"context"
	"fmt"
	"net/http"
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

func TestXDisabledCleanup(t *testing.T) {
	for _, mode := range []string{"restart", "enable", "expired", "revoked", "throttled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, x, api, g, _ := setupXRefresh(t, time.Hour)
			o, err := x.db.Inbound(ctx, g.C.ID, "", g.C.Account)
			require.NoError(t, err)
			require.NoError(t, x.db.XSubscription(ctx, g.C, "11"))
			var deletes, refresh atomic.Int32
			api.Hook = func(req *http.Request) (int, string) {
				if req.URL.Path == "/2/oauth2/token" {
					refresh.Add(1)
					if mode == "revoked" {
						return 400, `{"error":"invalid_grant"}`
					}
					return 0, ""
				}
				if req.Method != "DELETE" || req.URL.Path != "/2/activity/subscriptions/11" {
					t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
					return 500, ""
				}
				n := deletes.Add(1)
				switch mode {
				case "throttled":
					return 429, `{"retry_after":180}`
				case "expired", "revoked":
					if req.Header.Get("Authorization") != "Bearer access-11" {
						return 401, "{}"
					}
				case "restart":
					if n < 3 {
						return 503, "{}"
					}
				default:
					return 503, "{}"
				}
				return 200, `{"data":{"deleted":true}}`
			}
			result, err := x.Manage(ctx, o.Project, XManage{Operation: "disable", Connection: g.C.ID, Revision: g.C.Revision})
			require.NoError(t, err)
			require.Equal(t, map[string]bool{"disabled": true, "unsubscribed": false}, result)
			alerts, err := x.alerts.ListByProject(ctx, o.Project, 10)
			require.NoError(t, err)
			require.Len(t, alerts, 1)
			require.Equal(t, xStreamBudget, alerts[0].Source)
			pending, err := x.db.XPendingRemovals(ctx)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			disabled, err := x.db.XLoad(ctx, g.C.ID)
			require.NoError(t, err)
			require.False(t, disabled.C.Enabled)
			_, _, err = x.token(ctx, disabled.C)
			require.ErrorIs(t, err, channel.ErrTerminal)
			switch mode {
			case "enable":
				// Isolate the stale worker from the re-enabled runtime's own policy checks.
				x.router.manager.Register("x", func(context.Context, channel.Connection) (channel.Runtime, error) { return nil, channel.ErrTerminal })
				_, err = x.Manage(ctx, o.Project, XManage{Operation: "enable", Connection: g.C.ID, Revision: disabled.C.Revision})
				require.NoError(t, err)
				require.True(t, x.retryDisabledCleanup(ctx, pending[0]).IsZero())
				require.EqualValues(t, 1, deletes.Load())
				rows, err := x.alerts.ListByProject(ctx, o.Project, 10)
				require.NoError(t, err)
				require.Empty(t, rows)
				return
			case "restart", "throttled":
				restarted := OpenXAccounts(t.Context(), x.db, x.base, xfixture.Redirect, xfixture.LoadKey, api)
				restarted.SetAlertService(x.alerts)
				x = restarted
				if mode == "throttled" {
					require.Greater(t, time.Until(x.retryDisabledCleanup(ctx, pending[0])), 170*time.Second)
					require.EqualValues(t, 1, deletes.Load())
					return
				}
			}
			// The server starts cleanup without a signed-in user or organization.
			run, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); x.RunDisabledCleanup(run) }()
			defer func() { cancel(); <-done }()
			if mode == "restart" {
				require.Eventually(t, func() bool { return deletes.Load() == 2 }, time.Second, 10*time.Millisecond)
				rows, e := x.alerts.ListByProject(ctx, o.Project, 10)
				require.NoError(t, e)
				require.Len(t, rows, 1)
				require.Equal(t, alerts[0].ID, rows[0].ID)
			}
			require.Eventually(t, func() bool { rows, e := x.db.XPendingRemovals(ctx); return e == nil && len(rows) == 0 }, 4*time.Second, 10*time.Millisecond)
			after, err := x.db.XLoad(ctx, g.C.ID)
			require.NoError(t, err)
			require.False(t, after.C.Enabled)
			if mode == "revoked" {
				require.Equal(t, "reauthorize", after.Problem)
				require.Equal(t, "11", after.Subscription)
				require.EqualValues(t, 1, refresh.Load())
				rows, e := x.alerts.ListByProject(ctx, o.Project, 10)
				require.NoError(t, e)
				require.Len(t, rows, 1)
				require.Equal(t, xStreamBudget, rows[0].Source)
				_, err = x.Manage(ctx, o.Project, XManage{Operation: "enable", Connection: g.C.ID, Revision: after.C.Revision})
				require.NoError(t, err)
				rows, e = x.alerts.ListByProject(ctx, o.Project, 10)
				require.NoError(t, e)
				require.Len(t, rows, 1)
				require.Equal(t, xReconnect, rows[0].Source)
				require.Equal(t, xReconnect+":"+g.C.ID, rows[0].IdempotencyKey)
				return
			}
			if mode == "expired" {
				require.EqualValues(t, 1, refresh.Load())
				require.NotEqual(t, g.Token, after.Token)
			}
			require.Empty(t, after.Subscription)
			require.Eventually(t, func() bool { rows, e := x.alerts.ListByProject(ctx, o.Project, 10); return e == nil && len(rows) == 0 }, time.Second, 10*time.Millisecond)
		})
	}
}

func TestXRemovalBackoff(t *testing.T) {
	for attempt, seconds := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		wait, ok := xRemovalWait(attempt, channel.ErrUnavailable)
		require.True(t, ok)
		require.InDelta(t, seconds, wait.Seconds(), float64(seconds)*0.1)
	}
	wait, ok := xRemovalWait(12, channel.RetryAfter{Delay: 6 * time.Minute})
	require.True(t, ok)
	require.Equal(t, 6*time.Minute, wait)
}

func TestXUnconfirmedSubscriptionCleanup(t *testing.T) {
	for _, found := range []bool{true, false} {
		t.Run(fmt.Sprintf("found=%t", found), func(t *testing.T) {
			ctx, x, api, g, token := setupXRefresh(t, time.Hour)
			o, err := x.db.Inbound(ctx, g.C.ID, "", g.C.Account)
			require.NoError(t, err)
			require.NoError(t, x.db.XRotateApp(ctx, o.Project, g, x.seal(appLabel(g.C), xApp{Bearer: "app-bearer"})))
			g, err = x.db.XLoad(ctx, g.C.ID)
			require.NoError(t, err)
			runtime, err := x.open(ctx, g.C)
			require.NoError(t, err)
			var created, failedLookup bool
			var removed []string
			api.Hook = func(req *http.Request) (int, string) {
				if req.Method == "DELETE" {
					removed = append(removed, req.URL.Path)
					return 200, `{"data":{"deleted":true}}`
				}
				require.Equal(t, "/2/activity/subscriptions", req.URL.Path)
				if req.Method == "POST" {
					saved, e := x.db.XLoad(ctx, g.C.ID)
					require.NoError(t, e)
					require.Equal(t, xSubscriptionPending, saved.Subscription)
					created = true
					return 201, `{"data":` // connection lost during the creation response
				}
				require.Equal(t, "11", req.URL.Query().Get("user_id"))
				if !created {
					return 200, `{"data":[]}`
				}
				if !failedLookup {
					failedLookup = true
					return 503, `{}`
				}
				if req.URL.Query().Get("pagination_token") == "" {
					return 200, `{"data":[{"event_type":"post.mention.create","filter":{"user_id":"22"},"tag":"ov-idle","subscription_id":"22"},{"event_type":"post.mention.create","filter":{"user_id":"11"},"tag":"another-app","subscription_id":"33"},{"event_type":"post.mention.create","filter":{"user_id":"11"},"tag":"ov-idle","subscription_id":"44","webhook_id":"55"}],"meta":{"next_token":"next"}}`
				}
				require.Equal(t, "next", req.URL.Query().Get("pagination_token"))
				if !found {
					return 200, `{"data":[]}`
				}
				return 200, `{"data":[{"event_type":"post.mention.create","filter":{"user_id":"11"},"tag":"ov-idle","subscription_id":"123"}]}`
			}
			require.ErrorIs(t, runtime.(*xRuntime).joinStream(ctx, g, token, false), errXTransport)
			g, err = x.db.XLoad(ctx, g.C.ID)
			require.NoError(t, err)
			require.NoError(t, x.db.XReserve(ctx, g, g.Cap-g.Used))
			res, err := x.Manage(ctx, o.Project, XManage{Operation: "disable", Connection: g.C.ID, Revision: g.C.Revision})
			require.NoError(t, err)
			require.Equal(t, map[string]bool{"disabled": true, "unsubscribed": false}, res)
			require.True(t, failedLookup)
			rows, err := x.alerts.ListByProject(ctx, o.Project, 10)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			restart := OpenXAccounts(t.Context(), x.db, x.base, xfixture.Redirect, xfixture.LoadKey, api)
			restart.SetAlertService(x.alerts)
			pending, err := restart.db.XPendingRemovals(ctx)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.True(t, restart.retryDisabledCleanup(ctx, pending[0]).IsZero())
			if found {
				require.Equal(t, []string{"/2/activity/subscriptions/123"}, removed)
			} else {
				require.Empty(t, removed)
			}
			after, err := restart.db.XLoad(ctx, g.C.ID)
			require.NoError(t, err)
			require.Empty(t, after.Subscription)
			rows, err = x.alerts.ListByProject(ctx, o.Project, 10)
			require.NoError(t, err)
			require.Empty(t, rows)
		})
	}
}

func TestXDeleteNotFoundRequiresConfirmation(t *testing.T) {
	ctx, x, api, g, _ := setupXRefresh(t, time.Hour)
	o, err := x.db.Inbound(ctx, g.C.ID, "", g.C.Account)
	require.NoError(t, err)
	require.NoError(t, x.db.XSubscription(ctx, g.C, "11"))
	require.NoError(t, x.db.XReserve(ctx, g, g.Cap-g.Used))
	deletes, lookups := 0, 0
	api.Hook = func(req *http.Request) (int, string) {
		if req.Method == http.MethodDelete {
			deletes++
			require.Equal(t, "/2/activity/subscriptions/11", req.URL.Path)
			if deletes == 1 {
				return 200, `{"data":`
			} // lost deletion response
			return 404, `{}`
		}
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "/2/activity/subscriptions", req.URL.Path)
		require.Equal(t, "11", req.URL.Query().Get("user_id"))
		lookups++
		switch lookups {
		case 1:
			return 503, `{}`
		case 2:
			return 200, `{"data":[{"event_type":"post.mention.create","filter":{"user_id":"11"},"tag":"ov-idle","subscription_id":"11"}]}`
		case 3:
			return 200, `{"data":[{"event_type":"post.mention.create","filter":{"user_id":"11"},"tag":"another-app","subscription_id":"22"}],"meta":{"next_token":"next"}}`
		default:
			require.Equal(t, "next", req.URL.Query().Get("pagination_token"))
			return 200, `{"data":[]}`
		}
	}
	_, err = x.Manage(ctx, o.Project, XManage{Operation: "disable", Connection: g.C.ID, Revision: g.C.Revision})
	require.NoError(t, err)
	var warning string
	for i := 0; i < 3; i++ {
		alerts, err := x.alerts.ListByProject(ctx, o.Project, 10)
		require.NoError(t, err)
		require.Len(t, alerts, 1)
		if i == 0 {
			warning = alerts[0].ID
		}
		require.Equal(t, warning, alerts[0].ID)
		pending, err := x.db.XPendingRemovals(ctx)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		restart := OpenXAccounts(t.Context(), x.db, x.base, xfixture.Redirect, xfixture.LoadKey, api)
		restart.SetAlertService(x.alerts)
		require.Equal(t, i == 2, restart.retryDisabledCleanup(ctx, pending[0]).IsZero())
	}
	require.Equal(t, 4, deletes)
	require.Equal(t, 4, lookups)
	after, err := x.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.Empty(t, after.Subscription)
	alerts, err := x.alerts.ListByProject(ctx, o.Project, 10)
	require.NoError(t, err)
	require.Empty(t, alerts)
}

func TestXDisconnectSharedProjectAlerts(t *testing.T) {
	for _, mode := range []string{"individual", "bulk", "subscription removal failed", "reauthorize"} {
		t.Run(mode, func(t *testing.T) {
			env := teststores.New(t)
			_, base, _, _, first, second := setupXServiceTestWithStores(t, env)
			ctx, x, api, g, _ := setupXGrant(t, env, base, first.ID, time.Hour)
			require.NoError(t, x.db.Assign(ctx, second.ID, g.C.ID, true, false, 0))
			require.NoError(t, x.db.XSubscription(ctx, g.C, "11"))
			if mode == "reauthorize" {
				require.NoError(t, x.db.XProblem(ctx, g, "reauthorize"))
				x.reconnectAlert(ctx, g.C, true)
				incidents, err := x.alerts.ListByProject(ctx, models.AllProjectsID, 10)
				require.NoError(t, err)
				require.Len(t, incidents, 1)
				require.Equal(t, models.AlertScopeOrganization, incidents[0].Scope)
			}
			other := channel.Connection{ID: "other", Account: "22"}
			projects := []string{first.ID, second.ID}
			for _, project := range projects {
				for _, source := range []string{xStreamAuth, xStreamBudget} {
					require.NoError(t, x.alerts.xAccountAlert(ctx, project, g.C, source, true))
				}
				require.NoError(t, x.alerts.xAccountAlert(ctx, project, other, xStreamAuth, true))
			}
			failed := mode == "subscription removal failed"
			api.Hook = func(req *http.Request) (int, string) {
				if req.Method == http.MethodDelete {
					if failed {
						return 503, `{}`
					}
					return 200, `{"data":{"deleted":true}}`
				}
				return 0, ""
			}
			revision, err := x.db.XAssignmentSetRevision(ctx, g.C.ID)
			require.NoError(t, err)
			op := XManage{Operation: "disconnect", Project: first.ID, Connection: g.C.ID, Revision: g.C.Revision, AssignmentSetRevision: revision}
			if mode == "bulk" {
				err := x.disconnectSelection(ctx, []XManage{op}, func(ds []persistence.XDisconnect) error {
					return x.db.(nativeStore).RemoveNativeChannels(ctx, first.ID, nil, nil, nil, false, ds...)
				})
				require.NoError(t, err)
			} else {
				result, err := x.Manage(ctx, first.ID, op)
				require.NoError(t, err)
				require.Equal(t, !failed, result.(map[string]bool)["unsubscribed"])
			}
			want := []string{xStreamAuth + ":" + other.ID}
			if failed {
				want = append(want, xStreamBudget+":"+g.C.ID)
			}
			for _, project := range projects {
				alerts, err := x.alerts.ListByProject(ctx, project, 10)
				require.NoError(t, err)
				var keys []string
				for _, alert := range alerts {
					keys = append(keys, alert.IdempotencyKey)
				}
				require.ElementsMatch(t, want, keys, project)
			}
		})
	}
}

func TestXDisconnectSurvivesBrowserClose(t *testing.T) {
	for _, mode := range []string{"bulk after commit", "individual during unsubscribe"} {
		t.Run(mode, func(t *testing.T) {
			ctx, x, api, g, token := setupXRefresh(t, time.Hour)
			o, err := x.db.Inbound(ctx, g.C.ID, "", g.C.Account)
			require.NoError(t, err)
			require.NoError(t, x.db.XSubscription(ctx, g.C, "11"))
			request, closeTab := context.WithCancel(ctx)
			defer closeTab()
			var calls []string
			api.Hook = func(req *http.Request) (int, string) {
				calls = append(calls, req.Method+" "+req.URL.Path)
				if req.Method == http.MethodDelete {
					closeTab()
					require.NoError(t, req.Context().Err())
					return 200, `{"data":{"deleted":true}}`
				}
				require.NoError(t, req.Context().Err())
				require.Equal(t, token.Refresh, req.PostFormValue("token"))
				return 200, `{}`
			}
			assignments, err := x.db.XAssignmentSetRevision(ctx, g.C.ID)
			require.NoError(t, err)
			op := XManage{Operation: "disconnect", Project: o.Project, Connection: g.C.ID, Revision: g.C.Revision, AssignmentSetRevision: assignments}
			if mode == "bulk after commit" {
				err := x.disconnectSelection(request, []XManage{op}, func(ds []persistence.XDisconnect) error {
					err := x.db.(nativeStore).RemoveNativeChannels(request, o.Project, nil, nil, nil, false, ds...)
					closeTab()
					return err
				})
				require.NoError(t, err)
			} else {
				result, err := x.Manage(request, o.Project, op)
				require.NoError(t, err)
				require.Equal(t, map[string]bool{"disconnected": true, "revoked": true, "unsubscribed": true}, result)
			}
			require.ErrorIs(t, request.Err(), context.Canceled)
			require.Equal(t, []string{"DELETE /2/activity/subscriptions/11", "POST /2/oauth2/revoke"}, calls)
		})
	}
}

func TestXDisconnectExpiredGrant(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled", "refresh failed", "no subscription"} {
		t.Run(mode, func(t *testing.T) {
			ctx, x, api, g, _ := setupXRefresh(t, -time.Hour)
			o, err := x.db.Inbound(ctx, g.C.ID, "", g.C.Account)
			require.NoError(t, err)
			if mode != "no subscription" {
				require.NoError(t, x.db.XSubscription(ctx, g.C, "11"))
			}
			if mode == "disabled" {
				require.NoError(t, x.db.XSwitch(ctx, o.Project, g.C.ID, g.C.Revision, "disable"))
				g.C.Revision++
			}
			var calls []string
			api.Hook = func(req *http.Request) (int, string) {
				calls = append(calls, req.URL.Path)
				switch req.URL.Path {
				case "/2/oauth2/token":
					require.Equal(t, "refresh-11", req.PostFormValue("refresh_token"))
					if mode == "refresh failed" {
						return 503, `{}`
					}
					return 200, `{"access_token":"fresh","refresh_token":"rotated","expires_in":3600}`
				case "/2/activity/subscriptions/11":
					require.Equal(t, "DELETE", req.Method)
					require.Equal(t, "Bearer fresh", req.Header.Get("Authorization"))
					return 200, `{"data":{"deleted":true}}`
				case "/2/oauth2/revoke":
					expected := "rotated"
					if mode == "refresh failed" || mode == "no subscription" {
						expected = "refresh-11"
					}
					require.Equal(t, expected, req.PostFormValue("token"))
					return 200, `{}`
				}
				return 500, `{}`
			}
			result, err := x.Manage(ctx, o.Project, XManage{Operation: "disconnect", Connection: g.C.ID, Revision: g.C.Revision})
			require.NoError(t, err)
			require.Equal(t, map[string]bool{"disconnected": true, "revoked": true, "unsubscribed": mode != "refresh failed"}, result)
			expected := []string{"/2/oauth2/revoke"}
			if mode != "no subscription" {
				if mode != "refresh failed" {
					expected = append([]string{"/2/activity/subscriptions/11"}, expected...)
				}
				expected = append([]string{"/2/oauth2/token"}, expected...)
			}
			require.Equal(t, expected, calls)
			retired, err := x.db.XLoad(ctx, g.C.ID)
			require.NoError(t, err)
			require.Empty(t, retired.Token)
			require.False(t, retired.C.Enabled)
		})
	}
}

func TestXDisabledCleanupPermanentRejection(t *testing.T) {
	ctx, x, api, g, _ := setupXRefresh(t, time.Hour)
	o, err := x.db.Inbound(ctx, g.C.ID, "", g.C.Account)
	require.NoError(t, err)
	require.NoError(t, x.db.XSubscription(ctx, g.C, "11"))
	calls := 0
	api.Hook = func(req *http.Request) (int, string) {
		require.Equal(t, "DELETE", req.Method)
		calls++
		if calls == 1 {
			return 400, "{}"
		}
		return 200, `{"data":{"deleted":true}}`
	}
	result, err := x.Manage(ctx, o.Project, XManage{Operation: "disable", Connection: g.C.ID, Revision: g.C.Revision})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"disabled": true, "unsubscribed": false}, result)
	restart := OpenXAccounts(t.Context(), x.db, x.base, xfixture.Redirect, xfixture.LoadKey, api)
	restart.SetAlertService(x.alerts)
	pending, err := restart.db.XPendingRemovals(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)
	o.Revision++
	require.True(t, restart.retryDisabledCleanup(ctx, o).IsZero())
	require.Equal(t, 1, calls)
	alerts, err := x.alerts.ListByProject(ctx, o.Project, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	disabled, err := x.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, "11", disabled.Subscription)
	require.NoError(t, x.db.XRotateApp(ctx, o.Project, disabled, x.seal(appLabel(g.C), xApp{Bearer: "replacement"})))
	pending, err = restart.db.XPendingRemovals(ctx)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.True(t, restart.retryDisabledCleanup(ctx, pending[0]).IsZero())
	require.Equal(t, 2, calls)
	alerts, err = x.alerts.ListByProject(ctx, o.Project, 10)
	require.NoError(t, err)
	require.Empty(t, alerts)
}
