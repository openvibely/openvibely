package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/httpretry"
	"github.com/openvibely/openvibely/internal/persistence"
)

const xStreamEndpoint = "GET /activity/stream"

// Bucket by route, never by search text, pagination token, handle or target ID.
func xEndpoint(method, path string) string {
	path, _, _ = strings.Cut(path, "?")
	if strings.HasPrefix(path, "/users/by/username/") {
		return method + " /users/by/username/:username"
	}
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if xNumeric.MatchString(part) {
			parts[i] = ":id"
		}
	}
	return method + " " + strings.Join(parts, "/")
}

func (x *XAccounts) checkRate(ctx context.Context, g persistence.XGrant, endpoint string) error {
	limits, err := x.db.XLimits(ctx, g.C.Scope, g.C.Account)
	if err != nil {
		return err
	}
	if delay := time.Until(time.Unix(limits[endpoint], 0)); delay > 0 {
		return channel.RetryAfter{Delay: delay}
	}
	return nil
}

// Only consume a 429 body. A successful last request must still be decoded
// and confirmed, even if recording the next reset fails.
func (x *XAccounts) recordRate(ctx context.Context, g persistence.XGrant, endpoint string, res *http.Response) error {
	h := res.Header
	limited := res.StatusCode == http.StatusTooManyRequests
	if !limited && h.Get("x-rate-limit-remaining") != "0" && h.Get("x-app-limit-24hour-remaining") != "0" && h.Get("x-user-limit-24hour-remaining") != "0" {
		return nil
	}
	now := time.Now()
	var latest int64
	save := func(account string, until int64) {
		if until <= now.Unix() {
			until = now.Unix() + 900
		}
		if until > latest {
			latest = until
		}
		if err := x.db.XLimit(ctx, g.C.Scope, account, endpoint, until); err != nil {
			applog.Infof("[x] failed to save rate limit for %s: %v", endpoint, err)
		}
	}
	number := func(key string) int64 { v, _ := strconv.ParseInt(h.Get(key), 10, 64); return v }
	appEmpty := h.Get("x-app-limit-24hour-remaining") == "0"
	userEmpty := h.Get("x-user-limit-24hour-remaining") == "0"
	if appEmpty {
		save("", number("x-app-limit-24hour-reset"))
	}
	if userEmpty {
		save(g.C.Account, number("x-user-limit-24hour-reset"))
	}
	if limited || h.Get("x-rate-limit-remaining") == "0" {
		var detail struct {
			Scope string `json:"limit_scope"`
			Reset int64  `json:"reset"`
			Retry int64  `json:"retry_after"`
		}
		if limited {
			_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&detail)
		}
		account := g.C.Account
		if endpoint == xStreamEndpoint || detail.Scope == "app" || (limited && detail.Scope == "" && appEmpty && !userEmpty) {
			account = ""
		}
		until := detail.Reset
		if until == 0 {
			until = number("x-rate-limit-reset")
		}
		if wait := httpretry.RetryAfter(h, now); wait > 0 {
			// Persist whole seconds without rounding a server deadline down.
			until = now.Add(wait).Add(time.Second - 1).Unix()
		} else if detail.Retry > 0 && detail.Retry <= 86400*7 {
			until = now.Unix() + detail.Retry + 1
		}
		if until == 0 && latest != 0 {
			until = latest
		}
		save(account, until)
	}
	if limited {
		return channel.RetryAfter{Delay: time.Until(time.Unix(latest, 0))}
	}
	return nil
}

// X schedules attempts alongside live stream events. Each attempt must go
// back through the permission, rate limit and spending checks.
func xRetryPolicy() httpretry.Policy {
	p := httpretry.DefaultPolicy()
	p.UnlimitedRetries = true
	p.LocalBackoffCap = time.Minute
	p.RetryableError = func(err error) bool {
		var limit channel.RetryAfter
		return errors.Is(err, errXTransport) || errors.Is(err, channel.ErrRefreshPending) || errors.As(err, &limit)
	}
	return p
}

// Stream reconnects and outstanding cleanup remain scheduled until the
// account lifecycle stops them. A provider reset overrides local backoff.
func xRetryWait(attempt int, err error) time.Duration {
	return xRateWait(xRetryPolicy().Backoff(attempt, nil), err)
}

func xRateWait(delay time.Duration, err error) time.Duration {
	// Keep the one-minute ceiling even after jitter.
	if delay > time.Minute {
		delay = time.Minute
	}
	var limit channel.RetryAfter
	if errors.As(err, &limit) && limit.Delay > delay {
		return limit.Delay
	}
	return delay
}
