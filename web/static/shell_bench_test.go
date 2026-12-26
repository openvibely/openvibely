package static

import (
	"io/fs"
	"testing"
)

func shellAssets(t testing.TB) []string {
	t.Helper()
	var names []string
	for _, pattern := range []string{"*.css", "*.js", "vendor/htmx.min.js", "vendor/idiomorph-ext.min.js"} {
		matches, err := fs.Glob(dist, pattern)
		if err != nil || len(matches) == 0 {
			t.Fatalf("matching %s: %v", pattern, err)
		}
		names = append(names, matches...)
	}
	return names
}

// Simulate the first request for each shell asset after process startup.
func BenchmarkColdShellGzip(b *testing.B) {
	names := shellAssets(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gzipCache.Clear()
		size := 0
		for _, name := range names {
			body, ok := gzipped(name)
			if !ok {
				b.Fatal(name)
			}
			size += len(body)
		}
		b.ReportMetric(float64(size), "wire-B")
	}
}
