package service

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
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
				restarted := NewXAccounts(x.db, x.base, xfixture.Key, xfixture.Redirect, api)
				restarted.SetAlertService(x.alerts)
				x = restarted
				if mode == "throttled" {
					require.Greater(t, time.Until(x.retryDisabledCleanup(ctx, pending[0])), 170*time.Second)
					require.EqualValues(t, 1, deletes.Load())
					return
				}
			}
			run, cancel := context.WithCancel(ctx)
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
	delay := time.Second
	for _, seconds := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		before := time.Now()
		next, d := xRemovalBackoff(delay, channel.ErrUnavailable)
		require.WithinDuration(t, before.Add(time.Duration(seconds)*time.Second), next, 100*time.Millisecond)
		delay = d
	}
}
