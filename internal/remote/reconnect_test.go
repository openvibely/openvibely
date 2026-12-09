package remote

import (
	"context"
	"testing"
	"time"
)

func TestReconnectBackoffBoundsAndStableReset(t *testing.T) {
	ceiling := 2 * time.Second
	for attempt := 0; attempt < 30; attempt++ {
		if ceiling > 5*time.Minute {
			t.Fatal("backoff exceeds five minutes")
		}
		seen := map[time.Duration]bool{}
		for i := 0; i < 100; i++ {
			delay := reconnectDelay(ceiling)
			if delay < ceiling/2 || delay >= ceiling {
				t.Fatalf("delay %v outside [%v, %v)", delay, ceiling/2, ceiling)
			}
			seen[delay] = true
		}
		if len(seen) < 2 {
			t.Fatal("retry delay has no jitter")
		}
		ceiling = nextReconnectBackoff(ceiling, false)
	}
	if ceiling != 5*time.Minute {
		t.Fatalf("cap = %v", ceiling)
	}
	if got := nextReconnectBackoff(ceiling, true); got != 2*time.Second {
		t.Fatalf("stable reset = %v", got)
	}
}

func TestReconnectWaitCanBeSkippedAndCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &Conn{ctx: ctx, retryNow: make(chan struct{}, 1)}
	done := make(chan bool, 1)
	go func() { done <- c.waitReconnect(5 * time.Minute) }()
	if !c.ReconnectNow() {
		t.Fatal("retry rejected")
	}
	select {
	case retry := <-done:
		if !retry {
			t.Fatal("retry cancelled")
		}
	case <-time.After(time.Second):
		t.Fatal("manual retry did not skip wait")
	}
	go func() { done <- c.waitReconnect(5 * time.Minute) }()
	cancel()
	select {
	case retry := <-done:
		if retry {
			t.Fatal("retry after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not stop wait")
	}
	if c.ReconnectNow() {
		t.Fatal("cancelled connection accepted retry")
	}
}
