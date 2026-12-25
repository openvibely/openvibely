package service

import (
	"context"
	"errors"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
)

func xBudgetExhausted(g persistence.XGrant) bool {
	return g.Used > g.Cap-g.Estimate || g.AppUsed > g.AppCap-g.Estimate
}

// Wake the receiver on local spend, including outbound requests. The heartbeat
// also catches concurrent reservations and spending by other processes.
func (x *XAccounts) wakeBudget(g persistence.XGrant) {
	g.Used += g.Estimate
	g.AppUsed += g.Estimate
	if !xBudgetExhausted(g) {
		return
	}
	wake := func(r *xRuntime) {
		select {
		case r.budgetCheck <- struct{}{}:
		default:
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if s := x.streams[g.C.Scope]; s != nil {
		for _, r := range s.members {
			wake(r)
		}
	}
	for _, f := range x.fallbacks {
		if f.runtime.c.Scope == g.C.Scope {
			wake(f.runtime)
		}
	}
}

// Keep the lease alive without polling X. The stored subscription ID survives
// a restart and is cleared only after X confirms removal.
func (r *xRuntime) waitForBudget(ctx context.Context, gen channel.Generation, g persistence.XGrant, tick <-chan time.Time) error {
	delay := time.Second
	var retryAt time.Time
	for xBudgetExhausted(g) {
		if g.C.Revision != r.c.Revision || !g.C.Enabled {
			return channel.ErrConflict
		}
		if g.Subscription != "" && !time.Now().Before(retryAt) {
			current, t, err := r.token(ctx, r.c)
			if err == nil {
				err = r.unsubscribe(ctx, current, t, r.c.Revision)
			}
			if err == nil {
				r.streamAlert(ctx, xStreamBudget, false)
			} else {
				r.streamAlert(ctx, xStreamBudget, true)
				wait := delay
				var limit channel.RetryAfter
				if errors.As(err, &limit) && limit.Delay > wait {
					wait = limit.Delay
				}
				retryAt = time.Now().Add(wait)
				delay *= 2
				if delay > time.Minute {
					delay = time.Minute
				}
			}
		}
		var retry <-chan time.Time
		if time.Until(retryAt) > 0 {
			retry = time.After(time.Until(retryAt))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-retry:
		case <-r.budgetCheck:
		case <-tick:
			if !gen.Pulse() {
				return channel.ErrConflict
			}
		}
		var err error
		g, err = r.db.XLoad(ctx, r.c.ID)
		if err != nil {
			return err
		}
	}
	r.streamAlert(ctx, xStreamBudget, false)
	return nil
}
