package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func memoryFile(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), ".openvibely", "memories")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "note")
}

func putMemory(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestFileVersionContents(t *testing.T) {
	for name, data := range map[string][]byte{
		"empty": {}, "small": []byte("a note\n"),
		"long-line": bytes.Repeat([]byte("x"), 2<<20),
		"binary":    bytes.Repeat([]byte{0, 255, 128, 10, 13, 1}, 200000),
	} {
		t.Run(name, func(t *testing.T) {
			path := memoryFile(t)
			putMemory(t, path, data)
			got, err := version(path)
			if err != nil || got != (fileVersion{true, sha256.Sum256(data)}) {
				t.Fatalf("version = %v, %v", got, err)
			}
		})
	}
	path := memoryFile(t)
	if got, err := version(path); err != nil || got != (fileVersion{}) {
		t.Fatalf("missing = %v, %v", got, err)
	}
	// An ENOTDIR open failure and an EISDIR read failure must remain errors.
	putMemory(t, path, nil)
	for _, bad := range []string{filepath.Join(path, "child"), filepath.Dir(path)} {
		if _, err := version(bad); err == nil {
			t.Fatalf("expected error for %s", bad)
		}
	}
}

func TestFileSessionLifecycleAndConflicts(t *testing.T) {
	ctx := context.Background()
	path := memoryFile(t)
	s := new(FileSession)
	noOp := func() error { return nil }
	check := func(data []byte, exists bool) {
		t.Helper()
		want := fileVersion{}
		if exists {
			want = fileVersion{true, sha256.Sum256(data)}
		}
		if got := s.seen[path]; got != want {
			t.Fatalf("recorded %v, want %v", got, want)
		}
	}
	for _, data := range [][]byte{[]byte("created"), []byte("edited")} {
		if err := s.Do(ctx, path, true, func() error { return os.WriteFile(path, data, 0600) }); err != nil {
			t.Fatal(err)
		}
		check(data, true)
	}
	unread := new(FileSession)
	if err := unread.Do(ctx, path, true, func() error { t.Fatal("unread write admitted"); return nil }); err == nil {
		t.Fatal("unread write accepted")
	}
	other := new(FileSession)
	if err := other.Do(ctx, path, false, noOp); err != nil {
		t.Fatal(err)
	}
	if err := other.Do(ctx, path, true, func() error { return os.WriteFile(path, []byte("concurrent"), 0600) }); err != nil {
		t.Fatal(err)
	}
	if err := s.Do(ctx, path, true, func() error { t.Fatal("stale write admitted"); return nil }); err == nil {
		t.Fatal("stale write accepted")
	}
	if err := s.Do(ctx, path, false, noOp); err != nil {
		t.Fatal(err)
	}
	check([]byte("concurrent"), true)
	if err := s.Do(ctx, path, true, func() error { return os.Remove(path) }); err != nil {
		t.Fatal(err)
	}
	check(nil, false)
	// Missing and empty have different versions and therefore conflict.
	putMemory(t, path, nil)
	if err := s.Do(ctx, path, true, noOp); err == nil {
		t.Fatal("missing-to-empty change accepted")
	}
}

func TestFileSessionFailuresAndAdmission(t *testing.T) {
	ctx := context.Background()
	path := memoryFile(t)
	s := new(FileSession)
	failure := errors.New("operation failed")
	noOp := func() error { return nil }
	if err := s.Do(ctx, path, false, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if got, ok := s.seen[path]; !ok || got.Exists {
		t.Fatal("failed missing read was not recorded")
	}
	putMemory(t, path, []byte("before"))
	unread := new(FileSession)
	if err := unread.Do(ctx, path, false, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, ok := unread.seen[path]; ok {
		t.Fatal("failed existing read recorded a version")
	}
	if err := unread.Do(ctx, path, true, noOp); err == nil {
		t.Fatal("failed existing read authorized a write")
	}
	if err := s.Do(ctx, path, false, noOp); err != nil {
		t.Fatal(err)
	}
	before := s.seen[path]
	if err := s.Do(ctx, path, true, func() error {
		putMemory(t, path, []byte("partial"))
		return failure
	}); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if s.seen[path] != before {
		t.Fatal("failed operation updated version")
	}
	if err := s.Do(ctx, path, true, noOp); err == nil {
		t.Fatal("partial failed write did not conflict")
	}
	// A post-operation read error must not record a new version.
	if err := s.Do(ctx, path, false, func() error {
		if err := os.Remove(path); err != nil {
			return err
		}
		return os.Mkdir(path, 0700)
	}); err == nil {
		t.Fatal("post-operation read error lost")
	}
	if s.seen[path] != before {
		t.Fatal("failed post-check updated version")
	}
	if err := s.Do(ctx, path, false, func() error { t.Fatal("pre-check read error admitted operation"); return nil }); err == nil {
		t.Fatal("pre-check read error lost")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Do(cancelled, path, false, func() error { t.Fatal("cancelled operation admitted"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// Unmanaged paths still invoke the callback directly, even with a cancelled context.
	unmanaged := filepath.Join(t.TempDir(), "plain")
	if err := s.Do(cancelled, unmanaged, true, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, ok := s.seen[unmanaged]; ok {
		t.Fatal("unmanaged version recorded")
	}
}

func TestFileSessionConcurrentStores(t *testing.T) {
	paths := []string{memoryFile(t), memoryFile(t)}
	for i, path := range paths {
		putMemory(t, path, bytes.Repeat([]byte{byte(i)}, 1<<20))
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		path := paths[i%len(paths)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := new(FileSession)
			for j := 0; j < 4; j++ {
				if err := s.Do(context.Background(), path, false, func() error { return nil }); err != nil {
					t.Error(err)
					return
				}
				expected, err := version(path)
				if err != nil || s.seen[path] != expected {
					t.Errorf("concurrent hash mismatch: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}
