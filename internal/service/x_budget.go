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

func (r *xRuntime) intakeAllowed(ctx context.Context, g persistence.XGrant) (bool, error) {
	if !r.opts.Intake || xBudgetExhausted(g) {
		return false, nil
	}
	return r.db.XListening(ctx, r.c.ID)
}

// Keep the lease alive without polling X. The stored subscription ID survives
// a restart and is cleared only after X confirms removal.
func (r *xRuntime) waitForIntake(ctx context.Context, gen channel.Generation, g persistence.XGrant, tick <-chan time.Time) error {
	attempt := 0
	var retryAt time.Time
	var stoppedApp, rejectedAccess string
	if g.Subscription == "" {
		r.streamAlert(ctx, xStreamBudget, false)
	}
	for {
		if g.C.Revision != r.c.Revision || !g.C.Enabled {
			return channel.ErrConflict
		}
		if g.Subscription != "" && stoppedApp != xDigest(string(g.App)) && !time.Now().Before(retryAt) {
			v, err := r.ensureToken(ctx, r.c, rejectedAccess, time.Minute)
			if err == nil {
				rejectedAccess = ""
				err = r.unsubscribe(ctx, v.g, v.t, r.c.Revision)
				// Cleanup lookups bypass normal 401 recovery at the spending cap.
				if errors.Is(err, errXUnauthorized) {
					rejectedAccess = v.t.Access
				}
			}
			if err == nil {
				g.Subscription = ""
				r.streamAlert(ctx, xStreamBudget, false)
			} else {
				r.streamAlert(ctx, xStreamBudget, true)
				if delay, ok := xRemovalWait(attempt, err); ok {
					retryAt = time.Now().Add(delay)
					attempt++
				} else {
					// Heartbeats still check for permission, budget or app changes.
					stoppedApp = xDigest(string(g.App))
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
		// Outbound-only consent cannot change without a new runtime.
		if !r.opts.Intake && g.Subscription == "" {
			continue
		}
		var err error
		g, err = r.db.XLoad(ctx, r.c.ID)
		if err != nil {
			return err
		}
		allowed, err := r.intakeAllowed(ctx, g)
		if err != nil {
			return err
		}
		if allowed {
			return nil
		}
	}
}
