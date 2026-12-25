package knowledgecache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"
)

func receive(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("operation did not complete")
	}
}

func gate(t *testing.T) (chan struct{}, func()) {
	t.Helper()
	ch := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(ch) }) }
	t.Cleanup(release)
	return ch, release
}

func TestIndependentWarmAndCold(t *testing.T) {
	c, err := New(time.Hour)
	require.NoError(t, err)
	defer c.Close()
	a, b := t.TempDir(), t.TempDir()
	getCached(t, c, "warm", []string{b}, func() (any, error) { return 1, nil })
	hold, release := gate(t)
	entered, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		getCached(t, c, "a", []string{a}, func() (any, error) { close(entered); <-hold; return 2, nil })
	}()
	receive(t, entered)
	warm := make(chan struct{})
	go func() {
		defer close(warm)
		getCached(t, c, "warm", []string{b}, func() (any, error) { t.Error("warm rebuilt"); return 0, nil })
	}()
	receive(t, warm)
	cold := make(chan struct{})
	go func() { defer close(cold); getCached(t, c, "cold", []string{b}, func() (any, error) { return 3, nil }) }()
	receive(t, cold)
	release()
	receive(t, done)
}

func TestCoalescingAndBound(t *testing.T) {
	c, err := New(time.Hour)
	require.NoError(t, err)
	defer c.Close()
	hold, release := gate(t)
	entered := make(chan struct{}, 32)
	var builds, active, peak atomic.Int32
	build := func() (any, error) {
		builds.Add(1)
		n := active.Add(1)
		for old := peak.Load(); n > old; old = peak.Load() {
			if peak.CompareAndSwap(old, n) {
				break
			}
		}
		entered <- struct{}{}
		<-hold
		active.Add(-1)
		return 1, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); getCached(t, c, fmt.Sprint(i%8), nil, build) }(i)
	}
	for i := 0; i < maxBuilders; i++ {
		receive(t, entered)
	}
	require.EqualValues(t, maxBuilders, active.Load())
	release()
	wg.Wait()
	require.EqualValues(t, 8, builds.Load())
	require.EqualValues(t, maxBuilders, peak.Load())
	t.Logf("peak builders=%d", peak.Load())
}

func TestInvalidationDuringBuild(t *testing.T) {
	for _, scope := range []string{"root", "ancestor", "descendant", "global"} {
		t.Run(scope, func(t *testing.T) {
			c, err := New(time.Hour)
			require.NoError(t, err)
			defer c.Close()
			parent, global := t.TempDir(), t.TempDir()
			root := filepath.Join(parent, "project")
			require.NoError(t, os.Mkdir(root, 0700))
			hold, release := gate(t)
			entered := make(chan struct{}, 2)
			var wg sync.WaitGroup
			for _, key := range []string{"a", "b"} {
				wg.Add(1)
				go func(key string) {
					defer wg.Done()
					getCached(t, c, key, []string{root, global}, func() (any, error) { entered <- struct{}{}; <-hold; return "old", nil })
				}(key)
			}
			receive(t, entered)
			receive(t, entered)
			path := map[string]string{"root": root, "ancestor": parent, "descendant": filepath.Join(root, "child"), "global": global}[scope]
			c.Invalidate(path)
			release()
			wg.Wait()
			for _, key := range []string{"a", "b"} {
				require.Equal(t, "new", getCached(t, c, key, []string{root, global}, func() (any, error) { return "new", nil }))
				require.Equal(t, "new", getCached(t, c, key, nil, func() (any, error) { t.Error("warm rebuilt"); return nil, nil }))
			}
		})
	}
}

func TestCloseDuringBuildAndPanic(t *testing.T) {
	c, err := New(time.Hour)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	hold, release := gate(t)
	entered, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		getCached(t, c, "key", nil, func() (any, error) { close(entered); <-hold; return 1, nil })
	}()
	receive(t, entered)
	closed := make(chan struct{})
	go func() { c.Close(); close(closed) }()
	receive(t, closed)
	release()
	receive(t, done)
	c.mu.Lock()
	require.Empty(t, c.entries)
	c.mu.Unlock()
	require.Panics(t, func() { getCached(t, c, "panic", nil, func() (any, error) { panic("test") }) })
	require.Equal(t, 2, getCached(t, c, "panic", nil, func() (any, error) { return 2, nil }))
	c.Close()
}

func TestWatchFailureAndRootReplacement(t *testing.T) {
	t.Run("failure", func(t *testing.T) {
		c, err := New(time.Hour)
		require.NoError(t, err)
		defer c.Close()
		// A regular file cannot be the parent of a watched directory.
		path := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(path, []byte("x"), 0600))
		builds := 0
		for i := 0; i < 2; i++ {
			getCached(t, c, "key", []string{filepath.Join(path, "child")}, func() (any, error) { builds++; return builds, nil })
		}
		require.Equal(t, 2, builds)
	})
	t.Run("replacement", func(t *testing.T) {
		c, err := New(time.Millisecond)
		require.NoError(t, err)
		defer c.Close()
		parent := t.TempDir()
		root := filepath.Join(parent, "root")
		require.NoError(t, os.Mkdir(root, 0700))
		read := func() (any, error) { v, _ := os.ReadFile(filepath.Join(root, "value")); return string(v), nil }
		get := func() any { return getCached(t, c, "key", []string{root}, read) }
		require.Equal(t, "", get())
		require.NoError(t, os.Rename(root, filepath.Join(parent, "old")))
		require.NoError(t, os.Mkdir(root, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(root, "value"), []byte("new"), 0600))
		require.Eventually(t, func() bool { return get() == "new" }, 3*time.Second, time.Millisecond*10)
		require.NoError(t, os.RemoveAll(root))
		require.Eventually(t, func() bool { return get() == "" }, 3*time.Second, time.Millisecond*10)
	})
}

func TestWatcherErrorInvalidatesFlight(t *testing.T) {
	// Own the synthetic channels: sending into fsnotify's real Errors channel
	// races its asynchronous backend shutdown on kqueue.
	c := &Cache{
		watchMu: make(chan struct{}, 1),
		watcher: &fsnotify.Watcher{Events: make(chan fsnotify.Event), Errors: make(chan error)},
		entries: make(map[string]entry), flights: make(map[string]*flight),
		roots: make(map[string]bool), pending: make(map[string]bool),
		slots: make(chan struct{}, maxBuilders), done: make(chan struct{}), exited: make(chan struct{}),
	}
	go c.run()
	defer func() { close(c.done); <-c.exited }()

	hold, release := gate(t)
	entered, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		getCached(t, c, "key", nil, func() (any, error) { close(entered); <-hold; return "old", nil })
	}()
	receive(t, entered)
	c.watcher.Errors <- errors.New("watch overflow")
	require.Eventually(t, func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.flights["key"].invalid }, time.Second, time.Millisecond)
	release()
	receive(t, done)
	require.Equal(t, "new", getCached(t, c, "key", nil, func() (any, error) { return "new", nil }))
}

func TestCloseWithQueuedAndCoalescedBuilds(t *testing.T) {
	c, err := New(time.Hour)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	hold, release := gate(t)
	entered := make(chan struct{}, maxBuilders)
	var wg sync.WaitGroup
	for i := 0; i < maxBuilders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			getCached(t, c, fmt.Sprint(i), nil, func() (any, error) { entered <- struct{}{}; <-hold; return i, nil })
		}(i)
	}
	for i := 0; i < maxBuilders; i++ {
		receive(t, entered)
	}
	// Queue another key behind the resource bound and another caller on key 0.
	for _, key := range []string{"queued", "0"} {
		wg.Add(1)
		go func(key string) { defer wg.Done(); getCached(t, c, key, nil, func() (any, error) { return 1, nil }) }(key)
	}
	require.Eventually(t, func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.flights["queued"] != nil }, time.Second, time.Millisecond)
	closed := make(chan struct{})
	go func() { c.Close(); close(closed) }()
	receive(t, closed)
	release()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	receive(t, done)
	c.mu.Lock()
	require.Empty(t, c.entries)
	require.Empty(t, c.flights)
	c.mu.Unlock()
}

func TestWarmHitDuringWatchCoordination(t *testing.T) {
	c, err := New(time.Hour)
	require.NoError(t, err)
	defer c.Close()
	getCached(t, c, "warm", nil, func() (any, error) { return 1, nil })
	c.watchMu <- struct{}{}
	var once sync.Once
	release := func() { once.Do(func() { <-c.watchMu }) }
	defer release()
	done := make(chan struct{})
	root := t.TempDir()
	go func() {
		defer close(done)
		getCached(t, c, "cold", []string{root}, func() (any, error) { return 2, nil })
	}()
	require.Eventually(t, func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.flights["cold"] != nil }, time.Second, time.Millisecond)
	warm := make(chan struct{})
	go func() {
		defer close(warm)
		getCached(t, c, "warm", nil, func() (any, error) { t.Error("warm rebuilt"); return nil, nil })
	}()
	receive(t, warm)
	release()
	receive(t, done)
}

func TestCacheWaitCancellation(t *testing.T) {
	for _, stage := range []string{"refresh", "slot", "watch"} {
		for _, stop := range []string{"cancel", "deadline", "parent"} {
			t.Run(stage+"/"+stop, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					// No roots or OS watcher needed to exercise the wait paths.
					c := &Cache{entries: map[string]entry{}, flights: map[string]*flight{}, slots: make(chan struct{}, 1), watchMu: make(chan struct{}, 1)}
					release := make(chan struct{})
					switch stage {
					case "refresh":
						go getCached(t, c, "key", nil, func() (any, error) { <-release; return "original", nil })
						synctest.Wait()
					case "slot":
						c.slots <- struct{}{}
					case "watch":
						c.watchMu <- struct{}{}
					}
					parent, elapsed, want := time.Minute, 30*time.Second, context.DeadlineExceeded
					if stop == "parent" {
						parent = 3 * time.Second
						elapsed = parent
					}
					ctx, cancel := context.WithTimeout(t.Context(), parent)
					defer cancel()
					if stop == "cancel" {
						elapsed = time.Second
						want = context.Canceled
						time.AfterFunc(elapsed, cancel)
					}
					start := time.Now()
					_, err := c.GetContext(ctx, "key", nil, func() (any, error) { t.Fatal("unexpected refresh"); return nil, nil })
					require.ErrorIs(t, err, want)
					require.Equal(t, elapsed, time.Since(start))
					expected := "retry"
					switch stage {
					case "refresh":
						close(release)
						synctest.Wait()
						expected = "original"
					case "slot":
						<-c.slots
					case "watch":
						<-c.watchMu
					}
					require.Empty(t, c.flights)
					require.Empty(t, c.slots)
					value, err := c.GetContext(t.Context(), "key", nil, func() (any, error) { return "retry", nil })
					require.NoError(t, err)
					require.Equal(t, expected, value)
				})
			})
		}
	}
}

func TestCancelledBuilderWakesWaiter(t *testing.T) {
	c, err := New(time.Hour)
	require.NoError(t, err)
	defer c.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	first := make(chan error, 1)
	go func() {
		_, err := c.GetContext(ctx, "key", nil, func() (any, error) { close(entered); <-ctx.Done(); return "partial", nil })
		first <- err
	}()
	receive(t, entered)
	retry, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	time.AfterFunc(10*time.Millisecond, cancel)
	value, err := c.GetContext(retry, "key", nil, func() (any, error) { return "fresh", nil })
	require.NoError(t, err)
	require.ErrorIs(t, <-first, context.Canceled)
	require.Equal(t, "fresh", value)
}
