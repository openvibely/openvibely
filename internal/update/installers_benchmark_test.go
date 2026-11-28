package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// Set OPENVIBELY_PACKAGE_BENCH_DIR to reuse the same on-disk fixtures across runs.
func BenchmarkExtractPackagedBinary(b *testing.B) {
	root := os.Getenv("OPENVIBELY_PACKAGE_BENCH_DIR")
	if root == "" {
		root = b.TempDir()
	}
	for _, format := range []string{"zip", "tar.gz"} {
		for _, mib := range []int{16, 64, 128} {
			b.Run(fmt.Sprintf("%s/%dMiB", format, mib), func(b *testing.B) {
				b.StopTimer()
				archive := filepath.Join(root, fmt.Sprintf("%d.%s", mib, format))
				size := int64(mib) << 20
				expected := sha256.New()
				if _, err := io.CopyN(expected, rand.New(rand.NewSource(1718)), size); err != nil {
					b.Fatal(err)
				}
				if _, err := os.Stat(archive); os.IsNotExist(err) {
					makePackageBenchmarkFixture(b, archive, format, size)
				}
				info, err := os.Stat(archive)
				if err != nil {
					b.Fatal(err)
				}
				b.Logf("compressed=%d uncompressed=%d", info.Size(), size)
				dir := b.TempDir()
				b.ReportAllocs()
				b.SetBytes(size)
				b.ResetTimer()
				b.StartTimer()
				for n := 0; n < b.N; n++ {
					input, err := os.Open(archive)
					if err != nil {
						b.Fatal(err)
					}
					output := filepath.Join(dir, fmt.Sprintf("output-%d", n))
					err = extractPackagedBinary(input, info.Size(), format, output)
					closeErr := input.Close()
					if err != nil {
						b.Fatal(err)
					}
					if closeErr != nil {
						b.Fatal(closeErr)
					}
					b.StopTimer()
					got := sha256.New()
					f, err := os.Open(output)
					if err != nil {
						b.Fatal(err)
					}
					stat, err := f.Stat()
					if err != nil {
						b.Fatal(err)
					}
					if _, err := io.Copy(got, f); err != nil {
						b.Fatal(err)
					}
					f.Close()
					if fmt.Sprintf("%x", got.Sum(nil)) != fmt.Sprintf("%x", expected.Sum(nil)) || stat.Mode().Perm() != 0755 {
						b.Fatal("executable bytes or permissions differ")
					}
					if err := os.Remove(output); err != nil {
						b.Fatal(err)
					}
					b.StartTimer()
				}
				b.StopTimer()
			})
		}
	}
}

func makePackageBenchmarkFixture(b *testing.B, filename, format string, size int64) {
	b.Helper()
	f, err := os.Create(filename)
	if err != nil {
		b.Fatal(err)
	}
	payload := rand.New(rand.NewSource(1718))
	if format == "zip" {
		zw := zip.NewWriter(f)
		h := &zip.FileHeader{Name: "openvibely", Method: zip.Deflate}
		h.SetMode(0755)
		w, err := zw.CreateHeader(h)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.CopyN(w, payload, size); err != nil {
			b.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			b.Fatal(err)
		}
	} else {
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: "openvibely", Mode: 0755, Size: size, Typeflag: tar.TypeReg}); err != nil {
			b.Fatal(err)
		}
		if _, err := io.CopyN(tw, payload, size); err != nil {
			b.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			b.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			b.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
}

// Run in a fresh test subprocess with an existing fixture, excluding generation
// and hashing from heap observations. Samples Go HeapAlloc every millisecond.
func TestPackagedBinarySampleHeap(t *testing.T) {
	filename := os.Getenv("OPENVIBELY_PACKAGE_HEAP_FILE")
	if filename == "" {
		t.Skip("requires an on-disk benchmark fixture")
	}
	format := os.Getenv("OPENVIBELY_PACKAGE_HEAP_FORMAT")
	input, err := os.Open(filename)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "executable")
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	base := stats.HeapAlloc
	var peak atomic.Uint64
	peak.Store(base)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			runtime.ReadMemStats(&stats)
			if stats.HeapAlloc > peak.Load() {
				peak.Store(stats.HeapAlloc)
			}
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	}()
	err = extractPackagedBinary(input, info.Size(), format, output)
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("base_heap=%d peak_heap=%d additional_heap=%d", base, peak.Load(), peak.Load()-base)
}
