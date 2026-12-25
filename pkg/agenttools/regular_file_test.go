package agenttools

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func runRead(t *testing.T, dir, path string) (string, error) {
	t.Helper()
	input, err := json.Marshal(map[string]string{"file_path": path})
	if err != nil {
		t.Fatal(err)
	}
	return Execute(t.Context(), dir, "read_file", input)
}

func expectPromptRejection(t *testing.T, kind string, read func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- read() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), kind) || !strings.Contains(err.Error(), "Only regular files") {
			t.Fatalf("expected rejection of %s, got %v", kind, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("read blocked on %s", kind)
	}
}

func TestReadFileTypes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "progress.pipe")
	if err := os.WriteFile(path, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"progress.pipe", "hardlink", "symlink", "broken", "directory", "device"} {
		t.Run(name, func(t *testing.T) {
			target := filepath.Join(dir, name)
			switch name {
			case "hardlink":
				if err := os.Link(path, target); err != nil {
					t.Fatal(err)
				}
			case "symlink", "broken":
				source := path
				if name == "broken" {
					source += ".missing"
				}
				if err := os.Symlink(source, target); err != nil {
					if runtime.GOOS == "windows" {
						t.Skip(err)
					}
					t.Fatal(err)
				}
			case "directory", "device":
				kind := name
				if name == "directory" {
					target = dir
				} else {
					target = os.DevNull
				}
				expectPromptRejection(t, kind, func() error { _, err := runRead(t, dir, target); return err })
				return
			}
			got, err := runRead(t, dir, name)
			if name == "broken" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("broken link: %v", err)
				}
				return
			}
			if err != nil || got != "1\tok\n" {
				t.Fatalf("read %s: %q, %v", name, got, err)
			}
		})
	}
}

func BenchmarkReadRegularFile65MiB(b *testing.B) {
	const size = 65 << 20
	path := filepath.Join(b.TempDir(), "large")
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	_, err = f.WriteAt([]byte{'x'}, size-1)
	if closeErr := f.Close(); closeErr != nil {
		b.Fatal(closeErr)
	}
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(size)
	for b.Loop() {
		data, err := ReadRegularFile(b.Context(), path)
		if err != nil {
			b.Fatal(err)
		}
		if len(data) != size || data[size-1] != 'x' {
			b.Fatalf("incomplete read: %d bytes", len(data))
		}
	}
}
