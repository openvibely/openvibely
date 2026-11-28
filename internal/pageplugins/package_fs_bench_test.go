package pageplugins

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

func hashFixture(b *testing.B, count, size int) string {
	b.Helper()
	root := b.TempDir()
	data := bytes.Repeat([]byte("x"), size)
	for i := 0; i < count; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("asset-%04d", i)), data, 0600); err != nil {
			b.Fatal(err)
		}
	}
	return root
}

func BenchmarkHashTree(b *testing.B) {
	for _, tc := range []struct {
		name        string
		count, size int
	}{{"100x1KiB", 100, 1024}, {"2000x1KiB", 2000, 1024}, {"4x16MiB", 4, 16 << 20}} {
		b.Run(tc.name, func(b *testing.B) {
			root := hashFixture(b, tc.count, tc.size)
			b.ReportAllocs()
			b.SetBytes(int64(tc.count * tc.size))
			b.ResetTimer()
			for b.Loop() {
				if _, err := HashTree(os.DirFS(root)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Setup and the first publication for replacements are excluded from timing.
// Use -memprofile to inspect the cumulative HashTree allocation on the real path.
func BenchmarkPublishHashTree(b *testing.B) {
	for _, replacement := range []bool{false, true} {
		name := "initial"
		if replacement {
			name = "replacement"
		}
		b.Run(name, func(b *testing.B) {
			source := hashFixture(b, 1998, 1024)
			manifest := func(version string) {
				raw := fmt.Sprintf(`{"schema_version":1,"id":"bench.hash","name":"Hash benchmark","version":%q,"pages":[{"id":"main","title":"Main","entry":"index.html"}]}`, version)
				if err := os.WriteFile(filepath.Join(source, ManifestFile), []byte(raw), 0600); err != nil {
					b.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(source, "index.html"), []byte("<p>Benchmark</p>"), 0600); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				env := teststores.New(b)
				project := &models.Project{Name: "Benchmark"}
				if err := env.Projects.Create(b.Context(), project); err != nil {
					b.Fatal(err)
				}
				m := NewManager(env.PagePlugins, b.TempDir())
				manifest("1.0.0")
				if replacement {
					if _, err := m.PublishToInstance(b.Context(), source, project.ID, "", "benchmark", ""); err != nil {
						b.Fatal(err)
					}
					manifest("2.0.0")
				}
				b.StartTimer()
				if _, err := m.PublishToInstance(b.Context(), source, project.ID, "", "benchmark", ""); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				m.StopAll()
			}
		})
	}
}
