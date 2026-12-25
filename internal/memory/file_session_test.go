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
	"testing/synctest"
	"time"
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
		if err := s.Mutate(ctx, path, func() error { return os.WriteFile(path, data, 0600) }); err != nil {
			t.Fatal(err)
		}
		check(data, true)
	}
	unread := new(FileSession)
	if err := unread.Mutate(ctx, path, func() error { t.Fatal("unread write admitted"); return nil }); err == nil {
		t.Fatal("unread write accepted")
	}
	other := new(FileSession)
	if _, err := other.Read(ctx, path, func() ([]byte, error) { return os.ReadFile(path) }); err != nil {
		t.Fatal(err)
	}
	if err := other.Mutate(ctx, path, func() error { return os.WriteFile(path, []byte("concurrent"), 0600) }); err != nil {
		t.Fatal(err)
	}
	if err := s.Mutate(ctx, path, func() error { t.Fatal("stale write admitted"); return nil }); err == nil {
		t.Fatal("stale write accepted")
	}
	if _, err := s.Read(ctx, path, func() ([]byte, error) { return os.ReadFile(path) }); err != nil {
		t.Fatal(err)
	}
	check([]byte("concurrent"), true)
	if err := s.Mutate(ctx, path, func() error { return os.Remove(path) }); err != nil {
		t.Fatal(err)
	}
	check(nil, false)
	// Missing and empty have different versions and therefore conflict.
	putMemory(t, path, nil)
	if err := s.Mutate(ctx, path, noOp); err == nil {
		t.Fatal("missing-to-empty change accepted")
	}
}

func TestFileSessionFailuresAndAdmission(t *testing.T) {
	ctx := context.Background()
	path := memoryFile(t)
	s := new(FileSession)
	failure := errors.New("operation failed")
	noOp := func() error { return nil }
	if _, err := s.Read(ctx, path, func() ([]byte, error) { return os.ReadFile(path) }); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if got, ok := s.seen[path]; !ok || got.Exists {
		t.Fatal("failed missing read was not recorded")
	}
	putMemory(t, path, []byte("before"))
	unread := new(FileSession)
	if _, err := unread.Read(ctx, path, func() ([]byte, error) { return nil, failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, ok := unread.seen[path]; ok {
		t.Fatal("failed existing read recorded a version")
	}
	if err := unread.Mutate(ctx, path, noOp); err == nil {
		t.Fatal("failed existing read authorized a write")
	}
	if _, err := s.Read(ctx, path, func() ([]byte, error) { return os.ReadFile(path) }); err != nil {
		t.Fatal(err)
	}
	before := s.seen[path]
	if err := s.Mutate(ctx, path, func() error {
		putMemory(t, path, []byte("partial"))
		return failure
	}); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if s.seen[path] != before {
		t.Fatal("failed operation updated version")
	}
	if err := s.Mutate(ctx, path, noOp); err == nil {
		t.Fatal("partial failed write did not conflict")
	}
	// A post-operation read error must not record a new version.
	if _, err := s.Read(ctx, path, func() ([]byte, error) { return os.ReadFile(path) }); err != nil {
		t.Fatal(err)
	}
	before = s.seen[path]
	if err := s.Mutate(ctx, path, func() error {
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
	if err := s.Mutate(ctx, path, func() error { t.Fatal("pre-check read error admitted operation"); return nil }); err == nil {
		t.Fatal("pre-check read error lost")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Read(cancelled, path, func() ([]byte, error) { t.Fatal("cancelled operation admitted"); return nil, nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// Unmanaged paths still invoke the callback directly, even with a cancelled context.
	unmanaged := filepath.Join(t.TempDir(), "plain")
	if err := s.Mutate(cancelled, unmanaged, func() error { return failure }); !errors.Is(err, failure) {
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
				if _, err := s.Read(context.Background(), path, func() ([]byte, error) { return os.ReadFile(path) }); err != nil {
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

func TestFileSessionReadUsesReturnedBytes(t *testing.T) {
	path := memoryFile(t)
	// A directory would fail either of the old pre/post fingerprint reads.
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("line\n"), 100000)
	var session FileSession
	calls := 0
	read := func() ([]byte, error) { calls++; return data, nil }
	got, err := session.Read(t.Context(), path, read)
	if err != nil || calls != 1 || !bytes.Equal(got, data) {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	if session.seen[path] != (fileVersion{Exists: true, Hash: sha256.Sum256(data)}) {
		t.Fatal("incorrect fingerprint")
	}
	plain := filepath.Join(t.TempDir(), "ordinary")
	if _, err := session.Read(t.Context(), plain, read); err != nil || calls != 2 {
		t.Fatalf("ordinary read calls=%d err=%v", calls, err)
	}
	if _, ok := session.seen[plain]; ok {
		t.Fatal("ordinary file fingerprinted")
	}
}

func TestFileSessionCancelledReadDoesNotAuthorizeWrite(t *testing.T) {
	path := memoryFile(t)
	putMemory(t, path, []byte("existing"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var session FileSession
	_, err := session.Read(ctx, path, func() ([]byte, error) { data, err := os.ReadFile(path); cancel(); return data, err })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("read: %v", err)
	}
	if _, ok := session.seen[path]; ok {
		t.Fatal("recorded cancelled read")
	}
}

func TestFileSessionReadLockWait(t *testing.T) {
	for _, held := range []string{"session", "store"} {
		for _, stop := range []string{"cancel", "deadline"} {
			t.Run(held+"/"+stop, func(t *testing.T) {
				path := memoryFile(t)
				synctest.Test(t, func(t *testing.T) {
					var session FileSession
					var release func()
					if held == "session" {
						var err error
						release, err = session.lock(t.Context(), filepath.Dir(filepath.Dir(path)))
						if err != nil {
							t.Fatal(err)
						}
					} else {
						release = LockStore(filepath.Dir(path))
					}
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					want, elapsed := context.DeadlineExceeded, 30*time.Second
					if stop == "cancel" {
						want, elapsed = context.Canceled, time.Second
						time.AfterFunc(elapsed, cancel)
					}
					start := time.Now()
					_, err := session.Read(ctx, path, func() ([]byte, error) {
						t.Fatal("read started while locked")
						return nil, nil
					})
					release()
					if !errors.Is(err, want) || time.Since(start) != elapsed {
						t.Fatalf("read returned %v after %v", err, time.Since(start))
					}
					retry, done := context.WithTimeout(t.Context(), time.Second)
					defer done()
					if _, err := session.Read(retry, path, func() ([]byte, error) { return nil, nil }); err != nil {
						t.Fatalf("retry after unlock: %v", err)
					}
				})
			})
		}
	}
}
