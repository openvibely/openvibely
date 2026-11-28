package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/memory"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/util"
)

var scopedEditBenchmarkSink string

// Measure the real scoped edit separately from filtering and a filesystem-only
// read/atomic-write control. The control is not subtracted from end-to-end time:
// these costs need not be additive (caches and GC affect each measurement).
func BenchmarkScopedEdit1MiB(b *testing.B) {
	const n = 1 << 20
	text := "before\n" + strings.Repeat("ordinary documentation text. ", n/29+1)[:n-len("before\n")]
	b.Run("filter", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			scopedEditBenchmarkSink = memory.Redact(text)
		}
	})
	b.Run("filesystem", func(b *testing.B) {
		path := filepath.Join(b.TempDir(), "guide.md")
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			data, err := os.ReadFile(path)
			if err != nil {
				b.Fatal(err)
			}
			if err := util.WriteFileAtomic(path, data, 0o644); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("end_to_end", func(b *testing.B) {
		repo := b.TempDir()
		_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "benchmark", repo, models.AgentToolConfig{
			ScopedFiles: []models.ScopedFilesConfig{{Directory: "docs", Permissions: []string{"read_write"}}},
		})
		if err != nil {
			b.Fatal(err)
		}
		path := filepath.Join(repo, "docs", "guide.md")
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			b.Fatal(err)
		}
		// Alternate equal-sized one-line changes without resetting the file in the loop.
		inputs := []json.RawMessage{
			json.RawMessage(`{"file_path":"guide.md","old_string":"before\n","new_string":"after!\n"}`),
			json.RawMessage(`{"file_path":"guide.md","old_string":"after!\n","new_string":"before\n"}`),
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, handled, isErr, err := rt.Executor(context.Background(), "edit_file", inputs[i%2])
			if err != nil || isErr || !handled {
				b.Fatalf("edit: handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
			}
			scopedEditBenchmarkSink = out
		}
		b.StopTimer()
		data, err := os.ReadFile(path)
		want := text
		if b.N%2 != 0 {
			want = "after!\n" + text[len("before\n"):]
		}
		if err != nil || string(data) != want {
			b.Fatalf("unexpected edited content (read error: %v)", err)
		}
	})
}
