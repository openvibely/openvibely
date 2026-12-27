package service

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/testutil/xfixture"
	"github.com/stretchr/testify/require"
)

func TestXRateScopeAndRestart(t *testing.T) {
	ctx, x, api, g, token := setupXRefresh(t, time.Hour)
	calls := 0
	api.Hook = func(req *http.Request) (int, string) {
		calls++
		if req.URL.Path == "/2/tweets" {
			return 429, `{"limit_scope":"user","retry_after":60}`
		}
		if strings.HasPrefix(req.URL.Path, "/2/dm_conversations/") {
			return 429, `{"limit_scope":"app","retry_after":120}`
		}
		return 200, "{}"
	}
	var retry channel.RetryAfter
	require.ErrorAs(t, x.request(ctx, g, token, "POST", "/tweets", nil, nil, nil), &retry)
	require.InDelta(t, 60, retry.Delay.Seconds(), 1.1)
	require.ErrorAs(t, x.request(ctx, g, token, "POST", "/dm_conversations/with/12/messages", nil, nil, nil), &retry)
	require.InDelta(t, 120, retry.Delay.Seconds(), 1.1)
	restart := OpenXAccounts(t.Context(), x.db, x.base, xfixture.Redirect, xfixture.LoadKey, api)
	require.ErrorAs(t, restart.request(ctx, g, token, "POST", "/tweets", nil, nil, nil), &retry)
	require.ErrorAs(t, restart.request(ctx, g, token, "POST", "/dm_conversations/with/99/messages", nil, nil, nil), &retry)
	require.Equal(t, 2, calls)
	saved, err := x.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.EqualValues(t, 2, saved.Used)
	require.NoError(t, restart.request(ctx, g, token, "GET", "/users/11/mentions?since_id=10", nil, nil, nil))
	other := g
	other.C.Account = "22"
	require.NoError(t, restart.checkRate(ctx, other, "POST /tweets"))
	require.ErrorAs(t, restart.checkRate(ctx, other, "POST /dm_conversations/with/:id/messages"), &retry)
	other.C.Scope = "other"
	require.NoError(t, restart.checkRate(ctx, other, "POST /dm_conversations/with/:id/messages"))
}

func TestXRateHeadersAndExpiry(t *testing.T) {
	ctx, x, _, g, _ := setupXRefresh(t, time.Hour)
	now := time.Now().Unix()
	res := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("success"))}
	res.Header.Set("x-rate-limit-remaining", "0")
	res.Header.Set("x-rate-limit-reset", strconv.FormatInt(now+30, 10))
	res.Header.Set("x-app-limit-24hour-remaining", "0")
	res.Header.Set("x-app-limit-24hour-reset", strconv.FormatInt(now+15, 10))
	endpoint := xEndpoint("GET", "/users/11/bookmarks?pagination_token=private")
	require.Equal(t, "GET /users/:id/bookmarks", endpoint)
	require.NoError(t, x.recordRate(ctx, g, endpoint, res))
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, "success", string(body))
	require.NoError(t, x.db.XLimit(ctx, g.C.Scope, g.C.Account, endpoint, now+1))
	limits, err := x.db.XLimits(ctx, g.C.Scope, g.C.Account)
	require.NoError(t, err)
	require.Equal(t, now+30, limits[endpoint])
	limits, err = x.db.XLimits(ctx, g.C.Scope, "22")
	require.NoError(t, err)
	require.Equal(t, now+15, limits[endpoint])
	require.NoError(t, x.checkRate(ctx, g, "POST /users/:id/bookmarks"))
	require.NoError(t, x.db.XLimit(ctx, g.C.Scope, "", xStreamEndpoint, now-1))
	require.NoError(t, x.checkRate(ctx, g, xStreamEndpoint))
}

func TestXServiceUnavailableRetryAfter(t *testing.T) {
	ctx, x, _, g, _ := setupXRefresh(t, time.Hour)
	for _, endpoint := range []string{xStreamEndpoint, "GET /users/:id/mentions", "POST /tweets", "DELETE /activity/subscriptions/:id"} {
		res := &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"180"}}}
		res.Header.Set("x-rate-limit-remaining", "12")
		res.Header.Set("x-rate-limit-reset", strconv.FormatInt(time.Now().Unix()+900, 10))
		err := x.recordRate(ctx, g, endpoint, res)
		require.ErrorIs(t, err, errXTransport)
		require.False(t, xRejected(err), "a failed POST may already have reached X")
		wait, ok := xRetryWait(15, err)
		require.True(t, ok)
		require.Equal(t, 180*time.Second, wait)
		var retry channel.RetryAfter
		require.ErrorAs(t, x.checkRate(ctx, g, endpoint), &retry)
		require.InDelta(t, 180, retry.Delay.Seconds(), 1.1)
	}
	require.NoError(t, x.checkRate(ctx, g, "GET /users/me"))
}

func TestXInitialOAuthRateScope(t *testing.T) {
	for _, scope := range []string{"user", "", "app"} {
		t.Run("scope_"+scope, func(t *testing.T) {
			ctx, x, api, g, token := setupXRefresh(t, time.Hour)
			g.C.Account = ""
			g.C.Revision = 0
			calls := 0
			api.Hook = func(req *http.Request) (int, string) {
				require.Equal(t, "/2/users/me", req.URL.Path)
				calls++
				if calls == 1 {
					return 429, `{"limit_scope":"` + scope + `","retry_after":60}`
				}
				return 200, `{"data":{"id":"22","username":"Support"}}`
			}
			var retry channel.RetryAfter
			_, err := x.me(ctx, g, token)
			require.ErrorAs(t, err, &retry)
			require.InDelta(t, 60, retry.Delay.Seconds(), 1.1)
			g.C.ID = "other"
			token.Access = "access-22"
			me, err := x.me(ctx, g, token)
			if scope == "app" {
				require.ErrorAs(t, err, &retry)
				require.Equal(t, 1, calls)
			} else {
				require.NoError(t, err)
				require.Equal(t, "22", me.ID)
				require.Equal(t, 2, calls)
			}
		})
	}
}

func TestXInitialOAuthRateHeaders(t *testing.T) {
	ctx, x, _, g, _ := setupXRefresh(t, time.Hour)
	g.C.Account = ""
	const endpoint = "GET /users/me"
	now := time.Now().Unix()
	res := &http.Response{StatusCode: 200, Header: http.Header{}}
	res.Header.Set("x-user-limit-24hour-remaining", "0")
	res.Header.Set("x-user-limit-24hour-reset", strconv.FormatInt(now+600, 10))
	res.Header.Set("x-rate-limit-remaining", "0")
	res.Header.Set("x-rate-limit-reset", strconv.FormatInt(now+300, 10))
	require.NoError(t, x.recordRate(ctx, g, endpoint, res))
	require.NoError(t, x.checkRate(ctx, g, endpoint))
	res.Header.Set("x-app-limit-24hour-remaining", "0")
	res.Header.Set("x-app-limit-24hour-reset", strconv.FormatInt(now+60, 10))
	require.NoError(t, x.recordRate(ctx, g, endpoint, res))
	limits, err := x.db.XLimits(ctx, g.C.Scope, "22")
	require.NoError(t, err)
	require.Equal(t, now+60, limits[endpoint])
}
