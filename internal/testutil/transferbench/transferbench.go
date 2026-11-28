// Package transferbench supplies bounded deterministic fixtures and heap sampling.
package transferbench

import (
	"runtime"
	"testing"
	"time"
)

type Pattern struct{}

func (Pattern) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0x5a
	}
	return len(p), nil
}

// Peak reports sampled HeapAlloc above a post-fixture GC baseline, including
// uncollected garbage. Sampling is approximate (1 ms); it includes HTTP/server
// and repository work in the process and may miss short-lived peaks.
func Peak(b *testing.B) func() {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	base := m.HeapAlloc
	done := make(chan struct{})
	result := make(chan uint64)
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		peak := base
		for {
			select {
			case <-ticker.C:
				runtime.ReadMemStats(&m)
				if m.HeapAlloc > peak {
					peak = m.HeapAlloc
				}
			case <-done:
				result <- peak - base
				return
			}
		}
	}()
	return func() { close(done); b.ReportMetric(float64(<-result), "peak-heap-B") }
}
