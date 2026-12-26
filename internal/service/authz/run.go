package authz

import (
	"context"
	"time"
)

// WatchRun interrupts long provider calls when their actor loses access.
// Each privileged operation must still check its own grant at use time.
func WatchRun(parent context.Context, check func(context.Context) error) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	stop := func() { cancel(context.Canceled) }
	if err := check(ctx); err != nil {
		cancel(err)
		return ctx, stop
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := check(ctx); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	return ctx, stop
}
