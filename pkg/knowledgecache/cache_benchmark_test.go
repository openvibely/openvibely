package knowledgecache

import (
	"sort"
	"testing"
	"time"
)

func BenchmarkWarm(b *testing.B) {
	c, err := New(time.Hour)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	root := b.TempDir()
	roots := []string{root}
	build := func() any { return 1 }
	c.Get("warm", roots, build)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.Get("warm", roots, build)
	}
}

// Run with -benchtime=30x. The delay is injected, not a catalog cost estimate.
func BenchmarkControlledContention(b *testing.B) {
	c, err := New(time.Hour)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	a, other := b.TempDir(), b.TempDir()
	c.Get("warm", []string{other}, func() any { return 1 })
	samples := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.Invalidate(a)
		entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			c.Get("cold", []string{a}, func() any { close(entered); <-release; return 2 })
		}()
		<-entered
		timer := time.AfterFunc(250*time.Millisecond, func() { close(release) })
		start := time.Now()
		c.Get("warm", []string{other}, func() any { panic("warm rebuild") })
		samples = append(samples, time.Since(start))
		<-done
		timer.Stop()
	}
	b.StopTimer()
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	b.ReportMetric(float64(samples[len(samples)/2].Nanoseconds()), "warm-median-ns")
	b.ReportMetric(float64(samples[(len(samples)*95-1)/100].Nanoseconds()), "warm-p95-ns")
}
