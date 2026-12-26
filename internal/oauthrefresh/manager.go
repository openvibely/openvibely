// Package oauthrefresh coordinates rotating OAuth grants. Adapters own token
// formats, provider error classification and revision-checked persistence.
package oauthrefresh

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"
)

var ErrReauthenticationRequired = errors.New("OAuth reauthentication required")

// LeaseStore serializes refreshes across processes sharing a credential store.
type LeaseStore interface {
	TryAcquireOAuthRefreshLease(context.Context, string, string, time.Time, time.Duration) (bool, error)
	ReleaseOAuthRefreshLease(context.Context, string, string) error
}

// Fresh also handles a 401 for a token already replaced by another caller.
func Fresh(access, rejected string, expires time.Time, minTTL time.Duration) bool {
	if access == "" {
		return false
	}
	if rejected != "" {
		return access != rejected
	}
	return !expires.Before(time.Now().Add(minTTL))
}

type call[T any] struct {
	done     chan struct{}
	value    T
	err      error
	canceled bool
}

// Manager's zero value is ready to use. One caller performs the exchange and
// commits its result. Waiters may cancel without canceling the owner.
type Manager[T any] struct {
	mu     sync.Mutex
	active map[string]*call[T]
}

type Grant[T any] struct {
	Store LeaseStore
	ID    string
	// Observe reloads the current credential and reports whether it is usable.
	Observe func() (T, bool, error)
	// Rotate exchanges and saves the new credential under the lease.
	Rotate func() (T, error)
	// Reauthorize must only mark the generation used for the failed exchange.
	Reauthorize func() error
}

func (m *Manager[T]) Refresh(ctx context.Context, key string, g Grant[T]) (T, error) {
	var zero T
	for {
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		m.mu.Lock()
		if c := m.active[key]; c != nil {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-c.done:
			}
			if c.canceled {
				continue
			}
			if ctx.Err() != nil {
				return zero, ctx.Err()
			}
			return c.value, c.err
		}
		if m.active == nil {
			m.active = make(map[string]*call[T])
		}
		c := &call[T]{done: make(chan struct{})}
		m.active[key] = c
		m.mu.Unlock()
		c.value, c.err = g.run(ctx)
		c.canceled = ctx.Err() != nil && (errors.Is(c.err, context.Canceled) || errors.Is(c.err, context.DeadlineExceeded))
		m.mu.Lock()
		delete(m.active, key)
		close(c.done)
		m.mu.Unlock()
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		return c.value, c.err
	}
}

func (g Grant[T]) run(ctx context.Context) (T, error) {
	var zero T
	if g.Store != nil {
		owner := rand.Text()
		for {
			ok, err := g.Store.TryAcquireOAuthRefreshLease(ctx, g.ID, owner, time.Now(), 45*time.Second)
			if err != nil {
				return zero, err
			}
			if ok {
				break
			}
			if g.Observe != nil {
				if v, done, err := g.Observe(); done || err != nil {
					return v, err
				}
			}
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		defer func() {
			release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = g.Store.ReleaseOAuthRefreshLease(release, g.ID, owner)
		}()
	}
	// A process may have rotated the token immediately before we got the lease.
	if g.Observe != nil {
		if v, done, err := g.Observe(); done || err != nil {
			return v, err
		}
	}
	v, err := g.Rotate()
	if errors.Is(err, ErrReauthenticationRequired) && g.Reauthorize != nil {
		if e := g.Reauthorize(); e != nil {
			return zero, e
		}
	}
	return v, err
}

// Schedule checks idle credentials immediately and periodically. Failed passes
// retry with bounded backoff. Never replay a rotation inside a failed pass.
func Schedule(ctx context.Context, interval time.Duration, check func(startup bool) error) {
	retry := time.Minute
	for startup := true; ctx.Err() == nil; startup = false {
		delay := interval
		if check(startup) != nil {
			delay = min(retry, interval)
			retry = min(2*delay, interval)
		} else {
			retry = time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
