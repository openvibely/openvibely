package memory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkFileVersion(b *testing.B) {
	benchmarkMemoryVersion(b, false)
}

func BenchmarkFileSessionDo(b *testing.B) {
	benchmarkMemoryVersion(b, true)
}

func benchmarkMemoryVersion(b *testing.B, wrapped bool) {
	for _, mib := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("%dMiB", mib), func(b *testing.B) {
			root := filepath.Join(b.TempDir(), ".openvibely", "memories")
			if err := os.MkdirAll(root, 0700); err != nil {
				b.Fatal(err)
			}
			path := filepath.Join(root, "note")
			data := make([]byte, mib<<20)
			for i := range data {
				data[i] = byte(i)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				b.Fatal(err)
			}
			session := new(FileSession)
			ctx := context.Background()
			noOp := func() error { return nil }
			// Warm the session and verify this fixture enters the managed-memory wrapper.
			if err := session.Do(ctx, path, false, noOp); err != nil {
				b.Fatal(err)
			}
			if !session.seen[path].Exists {
				b.Fatal("fixture bypassed memory version checks")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if wrapped {
					if err := session.Do(ctx, path, false, noOp); err != nil {
						b.Fatal(err)
					}
				} else {
					if _, err := version(path); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
