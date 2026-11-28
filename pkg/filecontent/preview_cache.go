package filecontent

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"
)

// PreviewCache retains only successful JPEG previews. Source bytes are hashed on
// every authorized read, so neither filesystem timestamps nor remote revisions
// can make replaced content reuse an old preview. A cache belongs to one fixed
// converter/settings version; changing settings requires a new cache.
// Entries expire after five minutes, with at most 64 entries / 32 MiB retained.
// At most two conversions (and their temporary source files) run concurrently.
type PreviewCache struct {
	mu                   sync.Mutex
	entries              map[[32]byte]*previewEntry
	flights              map[[32]byte]*previewFlight
	slots                chan struct{}
	bytes                int
	conversionStarts     uint64
	metrics              PreviewCacheStats
	maxBytes, maxEntries int
	retention            time.Duration
	convert              func(context.Context, []byte) ([]byte, error)
}
type previewEntry struct {
	data          []byte
	expires, used time.Time
	timer         *time.Timer
}
type previewFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	data    []byte
	err     error
}

func NewPreviewCache() *PreviewCache {
	c := &PreviewCache{entries: make(map[[32]byte]*previewEntry), flights: make(map[[32]byte]*previewFlight), slots: make(chan struct{}, 2), maxBytes: 32 << 20, maxEntries: 64, retention: 5 * time.Minute}
	c.convert = func(ctx context.Context, data []byte) ([]byte, error) {
		return nativeImagePreview(ctx, data, func(m nativePreviewMetrics) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.metrics.ProcessStarts += m.processStarts
			c.metrics.SourceWrites += m.sourceWrites
			c.metrics.SourceBytes += m.sourceBytes
			c.metrics.ConverterCPU += m.cpu
		})
	}
	return c
}

// Preview must be called only after authorization and a fresh, bounded source
// read. It never caches errors. Cancellation removes only this caller; the last
// departing caller cancels the shared conversion. Returned bytes are read-only.
func (c *PreviewCache) Preview(ctx context.Context, data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > 20<<20 {
		return nil, errors.New("image exceeds the preview size limit")
	}
	key := sha256.Sum256(data)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if e := c.entries[key]; e != nil {
		if time.Now().Before(e.expires) {
			e.used = time.Now()
			c.mu.Unlock()
			return e.data, nil
		}
		c.remove(key)
	}
	if f := c.flights[key]; f != nil {
		f.waiters++
		c.mu.Unlock()
		return c.wait(ctx, key, f)
	}
	// Publish the shared flight before admission. Queued callers must count as
	// waiters too, so one disconnect cannot cancel work they still need.
	work, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &previewFlight{done: make(chan struct{}), cancel: cancel, waiters: 1}
	c.flights[key] = f
	c.mu.Unlock()
	go c.run(work, key, f, data)
	return c.wait(ctx, key, f)
}

func (c *PreviewCache) wait(ctx context.Context, key [32]byte, f *previewFlight) ([]byte, error) {
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		f.waiters--
		if f.waiters == 0 {
			f.cancel()
			if c.flights[key] == f {
				delete(c.flights, key)
			}
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.done:
		return f.data, f.err
	}
}
func (c *PreviewCache) run(ctx context.Context, key [32]byte, f *previewFlight, data []byte) {
	defer f.cancel()
	var result []byte
	var err error
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
		// Admission may race with the last waiter leaving. Do not write a
		// source or start a converter for work already abandoned in the queue.
		if err = ctx.Err(); err == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			c.mu.Lock()
			c.conversionStarts++
			c.metrics.ActiveConversions++
			c.metrics.PeakConversions = max(c.metrics.PeakConversions, c.metrics.ActiveConversions)
			c.mu.Unlock()
			result, err = c.convert(ctx, data)
			c.mu.Lock()
			c.metrics.ActiveConversions--
			c.mu.Unlock()
		}
	case <-ctx.Done():
		err = ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	f.data, f.err = result, err
	if c.flights[key] == f {
		delete(c.flights, key)
		if err == nil && ctx.Err() == nil && len(result) > 0 && len(result) <= 8<<20 && len(result) <= c.maxBytes {
			for len(c.entries) >= c.maxEntries || c.bytes+len(result) > c.maxBytes {
				var oldest [32]byte
				var when time.Time
				for k, e := range c.entries {
					if when.IsZero() || e.used.Before(when) {
						oldest, when = k, e.used
					}
				}
				c.remove(oldest)
			}
			now := time.Now()
			e := &previewEntry{data: result, expires: now.Add(c.retention), used: now}
			c.entries[key] = e
			c.bytes += len(result)
			c.metrics.PeakRetainedBytes = max(c.metrics.PeakRetainedBytes, c.bytes)
			e.timer = time.AfterFunc(c.retention, func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				if c.entries[key] == e {
					c.remove(key)
				}
			})
		}
	}
	close(f.done)
}
func (c *PreviewCache) remove(key [32]byte) {
	if e := c.entries[key]; e != nil {
		e.timer.Stop()
		c.bytes -= len(e.data)
		delete(c.entries, key)
	}
}

// ConversionStarts reports admitted converter invocations, including failures,
// for diagnostics and end-to-end validation. Cache hits do not increment it.
func (c *PreviewCache) ConversionStarts() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conversionStarts
}

// PreviewCacheStats reports cumulative native conversion work and current cache
// storage. ConverterCPU is user+system CPU for directly spawned decoder processes,
// measured by os.ProcessState on macOS and Windows; external codec services are
// not included. Source counts record successful temporary source writes.
type PreviewCacheStats struct {
	ConversionStarts, ProcessStarts, SourceWrites, SourceBytes uint64
	ConverterCPU                                               time.Duration
	ActiveConversions, PeakConversions                         int
	RetainedBytes, RetainedEntries, PeakRetainedBytes          int
}

func (c *PreviewCache) Stats() PreviewCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.metrics
	s.ConversionStarts = c.conversionStarts
	s.RetainedBytes, s.RetainedEntries = c.bytes, len(c.entries)
	return s
}
