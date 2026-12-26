package memory

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/openvibely/openvibely/pkg/knowledgecache"
	"golang.org/x/sync/semaphore"
)

var storeLocks sync.Map

// LockStore serializes managed memory transactions, including scoped maintenance
// operations. Resolve directory aliases so both tool surfaces use the same lock.
func LockStore(dir string) func() {
	lock := storeLock(dir)
	_ = lock.Acquire(context.Background(), 1)
	return func() { lock.Release(1) }
}

func storeLock(dir string) *semaphore.Weighted {
	dir, _ = filepath.Abs(dir)
	// Resolve the existing ancestor even before the first save creates the store.
	for parent := dir; ; parent = filepath.Dir(parent) {
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			suffix, _ := filepath.Rel(parent, dir)
			dir = filepath.Join(resolved, suffix)
			break
		}
		if parent == filepath.Dir(parent) {
			break
		}
	}
	lock, _ := storeLocks.LoadOrStore(dir, semaphore.NewWeighted(1))
	return lock.(*semaphore.Weighted)
}

type fileVersion struct {
	Exists bool
	Hash   [32]byte
}

func version(path string) (fileVersion, error) {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return fileVersion{}, nil
	}
	if err != nil {
		return fileVersion{}, err
	}
	defer file.Close()

	hash := sha256.New()
	// Hide File.WriteTo so CopyBuffer always uses this bounded, per-call buffer.
	buffer := make([]byte, 64*1024)
	if _, err := io.CopyBuffer(hash, struct{ io.Reader }{file}, buffer); err != nil {
		return fileVersion{}, err
	}
	result := fileVersion{Exists: true}
	hash.Sum(result.Hash[:0])
	return result, nil
}

// FileSession remembers what a maintenance model has actually read. A lock alone
// cannot protect a model's read/think/write interval from a concurrent task save.
type FileSession struct {
	once sync.Once
	mu   *semaphore.Weighted
	seen map[string]fileVersion
}

// Both waits share the caller's deadline. A cancelled store wait must also
// release the session so other operations can proceed.
func (s *FileSession) lock(ctx context.Context, root string) (func(), error) {
	s.once.Do(func() { s.mu = semaphore.NewWeighted(1) })
	if err := s.mu.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	store := storeLock(root)
	if err := store.Acquire(ctx, 1); err != nil {
		s.mu.Release(1)
		return nil, err
	}
	return func() {
		store.Release(1)
		s.mu.Release(1)
	}, nil
}

// Read records the bytes actually read, even if an external editor replaces the
// file before the next mutation. Unmanaged files need no version tracking.
func (s *FileSession) Read(ctx context.Context, path string, read func() ([]byte, error)) ([]byte, error) {
	root, err := managedMemoryRoot(path)
	if err != nil {
		return nil, err
	}
	if root == "" {
		return read()
	}
	unlock, err := s.lock(ctx, root)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := read()
	if stopped := ctx.Err(); stopped != nil {
		return nil, stopped
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var current fileVersion
	if err == nil {
		current.Exists = true
		hash := sha256.New()
		for offset := 0; offset < len(data); {
			end := offset + min(len(data)-offset, 256<<10)
			hash.Write(data[offset:end])
			if stopped := ctx.Err(); stopped != nil {
				return nil, stopped
			}
			offset = end
		}
		hash.Sum(current.Hash[:0])
	}
	if s.seen == nil {
		s.seen = make(map[string]fileVersion)
	}
	s.seen[path] = current
	return data, err
}

// Mutate requires a fresh read before changing an existing managed memory file.
func (s *FileSession) Mutate(ctx context.Context, path string, operation func() error) error {
	root, err := managedMemoryRoot(path)
	if err != nil {
		return err
	}
	if root == "" {
		return operation()
	}
	unlock, err := s.lock(ctx, root)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := version(path)
	if err != nil {
		return err
	}
	if s.seen == nil {
		s.seen = make(map[string]fileVersion)
	}
	previous, read := s.seen[path]
	if (read && previous != current) || (!read && current.Exists) {
		return fmt.Errorf("memory file changed or has not been read in this session: read_file %s, then retry using its current contents", path)
	}
	if err := operation(); err != nil {
		return err
	}
	next, err := version(path)
	if err != nil {
		return err
	}
	s.seen[path] = next
	knowledgecache.Invalidate(root)
	return nil
}

// MemoryAncestor returns the managed memory directory containing a path, if any.
func MemoryAncestor(dir string) string {
	for ; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if !strings.EqualFold(filepath.Base(dir), MemoryDirName) {
			continue
		}
		parent := filepath.Dir(dir)
		orgs := filepath.Dir(parent)
		if strings.EqualFold(filepath.Base(parent), ".openvibely") || (strings.EqualFold(filepath.Base(orgs), "organizations") && strings.EqualFold(filepath.Base(filepath.Dir(orgs)), ".openvibely")) {
			return dir
		}
	}
	return ""
}

// managedMemoryRoot recognizes both the configured memory path and directory
// aliases into it. Atomic writes replace the leaf, so resolve only its parent.
func managedMemoryRoot(path string) (string, error) {
	dir := filepath.Dir(path)
	if root := MemoryAncestor(dir); root != "" {
		return root, nil
	}
	resolved, err := evalSymlinksLenient(dir)
	if err != nil {
		return "", err
	}
	return MemoryAncestor(resolved), nil
}

// IsManagedMemoryPath reports whether a scoped file requires memory redaction.
func IsManagedMemoryPath(path string) (bool, error) {
	root, err := managedMemoryRoot(path)
	return root != "", err
}
