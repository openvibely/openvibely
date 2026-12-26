package service

import (
	"context"
	"errors"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
)

type xRemovalRetry struct {
	revision     int64
	next         time.Time
	attempt      int
	unauthorized bool
}

// RunDisabledCleanup is independent of the account runtime, which must stay
// stopped. Scan on startup, after a disable, and periodically for other writers.
func (x *XAccounts) RunDisabledCleanup(ctx context.Context) {
	for ctx.Err() == nil {
		next := time.Now().Add(time.Minute)
		if x.base.startAllowed() {
			pending, err := x.db.XPendingRemovals(ctx)
			if err != nil {
				next = time.Now().Add(time.Second)
			}
			for _, o := range pending {
				if ctx.Err() != nil || !x.base.startAllowed() {
					break
				}
				unlock := x.lock(o.ConnectionID)
				at := x.retryDisabledCleanup(ctx, o)
				unlock()
				if !at.IsZero() && at.Before(next) {
					next = at
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-x.cleanupWake:
		case <-time.After(time.Until(next)):
		}
	}
}

func (x *XAccounts) retryDisabledCleanup(ctx context.Context, o channel.Origin) time.Time {
	retry := xRemovalRetry{revision: o.Revision}
	if v, ok := x.cleanupRetries.Load(o.ConnectionID); ok && v.(xRemovalRetry).revision == o.Revision {
		retry = v.(xRemovalRetry)
	}
	if time.Now().Before(retry.next) {
		return retry.next
	}
	g, err := x.db.XLoad(ctx, o.ConnectionID)
	if err != nil {
		return time.Now().Add(time.Second)
	}
	if g.Problem == persistence.XCleanupRejected || g.C.Enabled || g.C.Revision != o.Revision || len(g.Token) == 0 || g.Subscription == "" {
		return time.Time{}
	}
	ctx = persistence.WithMaintenanceOrg(ctx, g.C.OwnerID)
	next, _ := x.removeDisabledSubscription(ctx, o.Project, g, retry)
	return next
}

// Called with the connection lock held, including for the initial attempt.
func (x *XAccounts) removeDisabledSubscription(ctx context.Context, project string, g persistence.XGrant, retry xRemovalRetry) (time.Time, bool) {
	var rejected string
	if retry.unauthorized {
		var t xToken
		if x.unseal(grantLabel(g.C), g.Token, &t) == nil {
			rejected = t.Access
		}
	}
	v, err := x.refreshCredential(ctx, g.C, rejected, time.Minute, true)
	if err == nil {
		g = v.g
		err = x.unsubscribe(ctx, g, v.t, g.C.Revision)
		retry.unauthorized = errors.Is(err, errXUnauthorized)
	}
	if x.alerts != nil && project != "" {
		_ = x.alerts.xAccountAlert(ctx, project, g.C, xStreamBudget, err != nil)
	}
	if err == nil {
		x.cleanupRetries.Delete(g.C.ID)
		return time.Time{}, true
	}
	delay, ok := xRemovalWait(retry.attempt, err)
	if !ok {
		x.cleanupRetries.Delete(g.C.ID)
		if ctx.Err() == nil && g.Problem != "reauthorize" {
			_ = x.db.XProblem(ctx, g, persistence.XCleanupRejected)
		}
		return time.Time{}, false
	}
	retry.next = time.Now().Add(delay)
	retry.attempt++
	x.cleanupRetries.Store(g.C.ID, retry)
	return retry.next, false
}
