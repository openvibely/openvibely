package filecontent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testPreviewCache(t *testing.T) *PreviewCache {
	c := NewPreviewCache()
	t.Cleanup(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for k := range c.entries {
			c.remove(k)
		}
	})
	return c
}
func TestPreviewCacheReuseAndBounds(t *testing.T) {
	c := testPreviewCache(t)
	calls := 0
	c.maxBytes = 6
	c.maxEntries = 2
	c.convert = func(_ context.Context, b []byte) ([]byte, error) { calls++; return append([]byte(nil), b...), nil }
	for i := 0; i < 20; i++ {
		b, e := c.Preview(context.Background(), []byte("aaa"))
		require.NoError(t, e)
		require.Equal(t, "aaa", string(b))
	}
	require.Equal(t, 1, calls)
	for _, s := range []string{"bbb", "ccc", "aaa"} {
		_, err := c.Preview(context.Background(), []byte(s))
		require.NoError(t, err)
		require.LessOrEqual(t, c.bytes, 6)
		require.LessOrEqual(t, len(c.entries), 2)
	}
	require.Equal(t, 4, calls)
}
func TestPreviewCacheConcurrentCancellation(t *testing.T) {
	c := testPreviewCache(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	c.convert = func(ctx context.Context, _ []byte) ([]byte, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
			return []byte("jpeg"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := c.Preview(ctx, []byte("source")); first <- err }()
	<-started
	var wg sync.WaitGroup
	for i := 0; i < 9; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, e := c.Preview(context.Background(), []byte("source"))
			require.NoError(t, e)
			require.Equal(t, "jpeg", string(b))
		}()
	}
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, f := range c.flights {
			return f.waiters == 10
		}
		return false
	}, time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-first, context.Canceled)
	close(release)
	wg.Wait()
	require.EqualValues(t, 1, calls.Load())
}
func TestPreviewCacheLastWaiterCancelsAndRetry(t *testing.T) {
	c := testPreviewCache(t)
	started := make(chan struct{})
	stopped := make(chan struct{})
	c.convert = func(ctx context.Context, _ []byte) ([]byte, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _, _ = c.Preview(ctx, []byte("source")) }()
	<-started
	cancel()
	<-done
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("converter did not stop")
	}
	// Wait for the worker to release its slot before changing the test converter.
	require.Eventually(t, func() bool { return len(c.slots) == 0 }, time.Second, time.Millisecond)
	c.convert = func(context.Context, []byte) ([]byte, error) { return nil, errors.New("missing decoder") }
	_, err := c.Preview(context.Background(), []byte("source"))
	require.Error(t, err)
	require.Eventually(t, func() bool { return len(c.slots) == 0 }, time.Second, time.Millisecond)
	c.convert = func(context.Context, []byte) ([]byte, error) { return []byte("ok"), nil }
	_, err = c.Preview(context.Background(), []byte("source"))
	require.NoError(t, err)
}
func TestPreviewCacheExpiryAndInputLimits(t *testing.T) {
	c := testPreviewCache(t)
	c.retention = 10 * time.Millisecond
	var calls atomic.Int32
	c.convert = func(context.Context, []byte) ([]byte, error) { calls.Add(1); return []byte("ok"), nil }
	for _, b := range [][]byte{nil, make([]byte, (20<<20)+1)} {
		_, err := c.Preview(context.Background(), b)
		require.Error(t, err)
	}
	require.Zero(t, calls.Load())
	_, err := c.Preview(context.Background(), []byte("source"))
	require.NoError(t, err)
	require.Eventually(t, func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.bytes == 0 && len(c.entries) == 0 }, time.Second, time.Millisecond)
	_, err = c.Preview(context.Background(), []byte("source"))
	require.NoError(t, err)
	require.EqualValues(t, 2, calls.Load())
}
func TestPreviewCacheDistinctConcurrency(t *testing.T) {
	c := testPreviewCache(t)
	var active, peak, calls atomic.Int32
	c.convert = func(context.Context, []byte) ([]byte, error) {
		n := active.Add(1)
		for old := peak.Load(); n > old; old = peak.Load() {
			if peak.CompareAndSwap(old, n) {
				break
			}
		}
		defer active.Add(-1)
		calls.Add(1)
		time.Sleep(10 * time.Millisecond)
		return []byte("jpeg"), nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := c.Preview(context.Background(), []byte(fmt.Sprint(i)))
			require.NoError(t, err)
		}(i)
	}
	wg.Wait()
	require.EqualValues(t, 10, calls.Load())
	require.LessOrEqual(t, peak.Load(), int32(2))
	require.Equal(t, 40, c.bytes)
}

// Opt-in real decoder measurements; paths are separated by the OS path-list separator.
func TestNativePreviewCacheMeasurements(t *testing.T) {
	paths := os.Getenv("HEIC_PREVIEW_FIXTURES")
	if paths == "" {
		t.Skip("set HEIC_PREVIEW_FIXTURES to valid native decoder fixtures")
	}
	stats := func(v []time.Duration) string {
		sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
		return fmt.Sprintf("median=%s p95=%s", v[len(v)/2], v[(len(v)*95+99)/100-1])
	}
	for _, path := range strings.Split(paths, string(os.PathListSeparator)) {
		t.Run(path, func(t *testing.T) {
			source, err := os.ReadFile(path)
			require.NoError(t, err)
			c := testPreviewCache(t)
			starts := 0
			c.convert = func(ctx context.Context, b []byte) ([]byte, error) { starts++; return NativeImagePreview(ctx, b) }
			var baseline, warm []time.Duration
			for i := 0; i < 20; i++ {
				start := time.Now()
				b, e := os.ReadFile(path)
				require.NoError(t, e)
				_, e = NativeImagePreview(context.Background(), b)
				require.NoError(t, e)
				baseline = append(baseline, time.Since(start))
			}
			var cold time.Duration
			for i := 0; i < 20; i++ {
				start := time.Now()
				b, e := os.ReadFile(path)
				require.NoError(t, e)
				_, e = c.Preview(context.Background(), b)
				require.NoError(t, e)
				elapsed := time.Since(start)
				if i == 0 {
					cold = elapsed
				} else {
					warm = append(warm, elapsed)
				}
			}
			require.Equal(t, 1, starts)
			t.Logf("bytes=%d baseline %s cold=%s warm %s starts=20->%d source-write-bytes=%d->%d retained=%d", len(source), stats(baseline), cold, stats(warm), starts, 20*len(source), len(source), c.bytes)
		})
	}
}

func TestNativePreviewCacheConcurrentMeasurements(t *testing.T) {
	paths := os.Getenv("HEIC_PREVIEW_FIXTURES")
	if paths == "" {
		t.Skip("set HEIC_PREVIEW_FIXTURES")
	}
	source, err := os.ReadFile(strings.Split(paths, string(os.PathListSeparator))[0])
	require.NoError(t, err)
	for _, distinct := range []bool{false, true} {
		c := testPreviewCache(t)
		var starts, active, peak atomic.Int32
		c.convert = func(ctx context.Context, b []byte) ([]byte, error) {
			starts.Add(1)
			n := active.Add(1)
			for old := peak.Load(); n > old; old = peak.Load() {
				if peak.CompareAndSwap(old, n) {
					break
				}
			}
			defer active.Add(-1)
			return NativeImagePreview(ctx, b)
		}
		var wg sync.WaitGroup
		start := time.Now()
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				b := source
				if distinct {
					b = append(append([]byte(nil), source...), byte(i))
				}
				_, err := c.Preview(context.Background(), b)
				require.NoError(t, err)
			}(i)
		}
		wg.Wait()
		want := 1
		if distinct {
			want = 10
		}
		require.EqualValues(t, want, starts.Load())
		require.LessOrEqual(t, peak.Load(), int32(2))
		t.Logf("distinct=%t starts=%d peak-converters=%d elapsed=%s retained=%d peak-source-temp-bound=%d", distinct, starts.Load(), peak.Load(), time.Since(start), c.bytes, int(peak.Load())*(len(source)+1))
	}
}

func TestNativePreviewUnavailableAndLimits(t *testing.T) {
	for _, data := range [][]byte{nil, make([]byte, (20<<20)+1), []byte("not a HEIC file")} {
		_, err := NativeImagePreview(context.Background(), data)
		require.Error(t, err)
	}
}

func TestPreviewCacheDefaultCapacityOverflow(t *testing.T) {
	for _, outputSize := range []int{1, 1 << 20} {
		t.Run(fmt.Sprint(outputSize), func(t *testing.T) {
			c := testPreviewCache(t)
			calls := 0
			c.convert = func(context.Context, []byte) ([]byte, error) { calls++; return make([]byte, outputSize), nil }
			for i := 0; i < 65; i++ {
				_, err := c.Preview(context.Background(), []byte(fmt.Sprint(i)))
				require.NoError(t, err)
				c.mu.Lock()
				retained, entries := c.bytes, len(c.entries)
				c.mu.Unlock()
				require.LessOrEqual(t, retained, 32<<20)
				require.LessOrEqual(t, entries, 64)
			}
			_, err := c.Preview(context.Background(), []byte("0"))
			require.NoError(t, err)
			require.Equal(t, 66, calls)
		})
	}
}

func TestPreviewCacheSaturatedAdmissionSharesWaiters(t *testing.T) {
	for _, cancelBeforeAdmission := range []bool{true, false} {
		t.Run(fmt.Sprint(cancelBeforeAdmission), func(t *testing.T) {
			c := testPreviewCache(t)
			// Both converter slots are occupied by unrelated work.
			c.slots <- struct{}{}
			c.slots <- struct{}{}
			started := make(chan struct{})
			release := make(chan struct{})
			var calls atomic.Int32
			c.convert = func(ctx context.Context, _ []byte) ([]byte, error) {
				calls.Add(1)
				close(started)
				select {
				case <-release:
					return []byte("jpeg"), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			first := make(chan error, 1)
			second := make(chan error, 1)
			go func() { _, err := c.Preview(ctx, []byte("queued")); first <- err }()
			go func() { _, err := c.Preview(context.Background(), []byte("queued")); second <- err }()
			require.Eventually(t, func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				for _, f := range c.flights {
					return f.waiters == 2
				}
				return false
			}, time.Second, time.Millisecond)
			require.Zero(t, calls.Load())
			if !cancelBeforeAdmission {
				<-c.slots
				<-started
			}
			cancel()
			require.ErrorIs(t, <-first, context.Canceled)
			if cancelBeforeAdmission {
				<-c.slots
				<-started
			}
			close(release)
			require.NoError(t, <-second)
			require.EqualValues(t, 1, calls.Load())
			<-c.slots // release the remaining unrelated converter
		})
	}
}

func TestPreviewCacheAbandonedQueueDoesNotConvert(t *testing.T) {
	c := testPreviewCache(t)
	c.slots <- struct{}{}
	c.slots <- struct{}{}
	var calls atomic.Int32
	c.convert = func(context.Context, []byte) ([]byte, error) { calls.Add(1); return []byte("jpeg"), nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := c.Preview(ctx, []byte("queued")); done <- err }()
	var flight *previewFlight
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, f := range c.flights {
			flight = f
			return true
		}
		return false
	}, time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	select {
	case <-flight.done:
	case <-time.After(time.Second):
		t.Fatal("abandoned queued worker did not exit")
	}
	require.Zero(t, calls.Load())
	<-c.slots
	<-c.slots
}

func TestNativePreviewCacheMetrics(t *testing.T) {
	c := testPreviewCache(t)
	source, err := os.ReadFile("testdata/preview.heic")
	require.NoError(t, err)
	_, err = c.Preview(context.Background(), source)
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		require.Error(t, err)
		s := c.Stats()
		require.Zero(t, s.ProcessStarts)
		require.Zero(t, s.SourceWrites)
		require.Zero(t, s.SourceBytes)
		return
	}
	if runtime.GOOS == "windows" && err != nil {
		t.Skipf("requires a supported native decoder: %v", err)
	}
	require.NoError(t, err)
	_, err = c.Preview(context.Background(), source)
	require.NoError(t, err)
	s := c.Stats()
	require.EqualValues(t, 1, s.ConversionStarts)
	require.EqualValues(t, 1, s.ProcessStarts)
	require.EqualValues(t, 1, s.SourceWrites)
	require.EqualValues(t, len(source), s.SourceBytes)
	require.Positive(t, s.ConverterCPU)
	require.Zero(t, s.ActiveConversions)
	require.Equal(t, 1, s.PeakConversions)
	require.Positive(t, s.RetainedBytes)
	require.Equal(t, s.RetainedBytes, s.PeakRetainedBytes)
	require.Equal(t, 1, s.RetainedEntries)
}
