// Package knowledgecache caches library projections and invalidates them on disk changes.
package knowledgecache

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

type entry struct {
	roots []string
	value any
}

// maxBuilders bounds concurrent filesystem/catalog work across independent keys.
const maxBuilders = 4

type flight struct {
	roots   []string
	done    chan struct{}
	invalid bool
	value   any
}

type Cache struct {
	mu      sync.Mutex // entries, flights, roots, pending and closed
	entries map[string]entry
	flights map[string]*flight
	roots   map[string]bool
	pending map[string]bool
	closed  bool

	watchMu sync.Mutex // watched and recursive watch registration
	watched map[string]bool
	watcher *fsnotify.Watcher
	slots   chan struct{}
	delay   time.Duration
	done    chan struct{}
	exited  chan struct{}
	once    sync.Once
}

func New(delay time.Duration) (*Cache, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	c := &Cache{
		watcher: w,
		entries: make(map[string]entry),
		flights: make(map[string]*flight),
		roots:   make(map[string]bool),
		pending: make(map[string]bool),
		watched: make(map[string]bool),
		slots:   make(chan struct{}, maxBuilders),
		delay:   delay,
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
	}
	go c.run()
	return c, nil
}

// Close stops watching without waiting for user callbacks. In-flight results are
// returned to their callers but cannot populate the closed cache.
func (c *Cache) Close() {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		clear(c.entries)
		for _, f := range c.flights {
			f.invalid = true
		}
		c.mu.Unlock()
		close(c.done)
		c.watcher.Close()
		<-c.exited
	})
}
func within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
func overlaps(roots []string, path string) bool {
	for _, root := range roots {
		if root != "" && (within(path, root) || within(root, path)) {
			return true
		}
	}
	return false
}
func (c *Cache) invalidateFlightsLocked(path string) {
	for _, f := range c.flights {
		if overlaps(f.roots, path) {
			f.invalid = true
		}
	}
}
func (c *Cache) invalidateLocked(path string) {
	c.invalidateFlightsLocked(path)
	for key, e := range c.entries {
		if overlaps(e.roots, path) {
			delete(c.entries, key)
		}
	}
}
func (c *Cache) Invalidate(path string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidateLocked(filepath.Clean(path))
}
func (c *Cache) addTree(root string) bool {
	ok := true
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			ok = false
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if !c.watched[path] {
			if c.watcher.Add(path) == nil {
				c.watched[path] = true
			} else {
				ok = false
			}
		}
		return nil
	})
	return ok
}

// Watch a parent as well so replacing or creating the root does not lose coverage.
func (c *Cache) watchRoot(root string) bool {
	parent := filepath.Dir(root)
	for {
		if info, err := os.Stat(parent); err == nil && info.IsDir() {
			break
		}
		next := filepath.Dir(parent)
		if next == parent {
			return false
		}
		parent = next
	}
	if !c.watched[parent] {
		if c.watcher.Add(parent) != nil {
			return false
		}
		c.watched[parent] = true
	}
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return true
	}
	return c.addTree(root)
}

// Get coalesces same-key misses and bounds independent builds. Watch traversal
// and callbacks never hold mu. A flight is a generation token: invalidation
// marks it unusable for publication, including while it is waiting for a slot.
// Failure to establish watches disables caching for that entry.
func (c *Cache) Get(key string, roots []string, build func() any) any {
	if c == nil {
		return build()
	}
	for {
		c.mu.Lock()
		if e, ok := c.entries[key]; ok {
			c.mu.Unlock()
			return e.value
		}
		if f := c.flights[key]; f != nil {
			c.mu.Unlock()
			<-f.done
			c.mu.Lock()
			valid := !f.invalid
			c.mu.Unlock()
			if valid {
				return f.value
			}
			continue
		}
		f := &flight{roots: append([]string(nil), roots...), done: make(chan struct{})}
		c.flights[key] = f
		for _, root := range roots {
			if root != "" {
				c.roots[root] = true
			}
		}
		c.mu.Unlock()
		return c.build(key, f, build)
	}
}

func (c *Cache) build(key string, f *flight, build func() any) (value any) {
	c.slots <- struct{}{}
	// Always wake waiters and release capacity, even if a callback panics.
	completed := false
	watched := true
	defer func() {
		c.mu.Lock()
		if !completed {
			f.invalid = true
		}
		if completed && watched && !f.invalid && !c.closed {
			c.entries[key] = entry{f.roots, value}
		}
		f.value = value
		delete(c.flights, key)
		close(f.done)
		c.mu.Unlock()
		<-c.slots
	}()
	c.watchMu.Lock()
	for _, root := range f.roots {
		if root != "" && !c.watchRoot(root) {
			watched = false
		}
	}
	c.watchMu.Unlock()
	value = build()
	completed = true
	return value
}
func (c *Cache) run() {
	defer close(c.exited)
	var timer *time.Timer
	var tick <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-c.done:
			return
		case e, ok := <-c.watcher.Events:
			if !ok {
				return
			}
			// Mark in-flight generations immediately, before watch I/O. Cached
			// entries retain the existing debounce policy.
			c.mu.Lock()
			c.invalidateFlightsLocked(e.Name)
			roots := make([]string, 0, len(c.roots))
			for root := range c.roots {
				roots = append(roots, root)
			}
			c.pending[e.Name] = true
			c.mu.Unlock()
			c.watchMu.Lock()
			if e.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				for path := range c.watched {
					if within(path, e.Name) {
						delete(c.watched, path)
					}
				}
			}
			if e.Op&fsnotify.Create != 0 {
				for _, root := range roots {
					if within(e.Name, root) {
						c.addTree(e.Name)
					} else if within(root, e.Name) {
						c.watchRoot(root)
					}
				}
			}
			c.watchMu.Unlock()
			if tick == nil {
				timer = time.NewTimer(c.delay)
				tick = timer.C
			}
		case _, ok := <-c.watcher.Errors:
			if !ok {
				return
			}
			c.mu.Lock()
			clear(c.entries)
			for _, f := range c.flights {
				f.invalid = true
			}
			c.mu.Unlock()
		case <-tick:
			c.mu.Lock()
			for path := range c.pending {
				c.invalidateLocked(path)
			}
			clear(c.pending)
			c.mu.Unlock()
			tick = nil
		}
	}
}

var sharedMu sync.Mutex
var shared *Cache

// Shared owns one watcher for the application, not one per conversation.
func Shared() *Cache {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if shared == nil {
		shared, _ = New(10 * time.Second)
	}
	return shared
}
func Invalidate(path string) {
	if path != "" {
		Shared().Invalidate(path)
	}
}
func CloseShared() {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if shared != nil {
		shared.Close()
		shared = nil
	}
}
