package memory

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/openvibely/openvibely/pkg/knowledgecache"
)

var storeLocks sync.Map

// LockStore serializes managed memory transactions, including scoped maintenance
// operations. Resolve directory aliases so both tool surfaces use the same lock.
func LockStore(dir string) func() {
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
	lock, _ := storeLocks.LoadOrStore(dir, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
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
	mu   sync.Mutex
	seen map[string]fileVersion
}

func memoryAncestor(dir string) string {
	for ; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if filepath.Base(dir) == MemoryDirName && filepath.Base(filepath.Dir(dir)) == ".openvibely" {
			return dir
		}
	}
	return ""
}

// managedMemoryRoot recognizes both the configured memory path and directory
// aliases into it. Atomic writes replace the leaf, so resolve only its parent.
func managedMemoryRoot(path string) (string, error) {
	dir := filepath.Dir(path)
	if root := memoryAncestor(dir); root != "" {
		return root, nil
	}
	resolved, err := evalSymlinksLenient(dir)
	if err != nil {
		return "", err
	}
	return memoryAncestor(resolved), nil
}

// IsManagedMemoryPath reports whether a scoped file requires memory redaction.
func IsManagedMemoryPath(path string) (bool, error) {
	root, err := managedMemoryRoot(path)
	return root != "", err
}

// Do leaves unrelated scoped files unchanged. Existing managed memory files must
// be read in this session before mutation; stale writes require a fresh read.
func (s *FileSession) Do(ctx context.Context, path string, write bool, operation func() error) error {
	root, err := managedMemoryRoot(path)
	if err != nil {
		return err
	}
	if root == "" {
		return operation()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock := LockStore(root)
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
	if write && ((read && previous != current) || (!read && current.Exists)) {
		return fmt.Errorf("memory file changed or has not been read in this session: read_file %s, then retry using its current contents", path)
	}
	if err := operation(); err != nil {
		if !write && !current.Exists {
			s.seen[path] = current
		}
		return err
	}
	next, err := version(path)
	if err != nil {
		return err
	}
	s.seen[path] = next
	if write {
		knowledgecache.Invalidate(root)
	}
	return nil
}
