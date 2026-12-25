package knowledgecache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestExternalChangesAndIsolation(t *testing.T) {
	c, err := New(30 * time.Millisecond)
	require.NoError(t, err)
	defer c.Close()
	root := t.TempDir()
	other := t.TempDir()
	path := filepath.Join(root, "MEMORIES.md")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0600))
	builds := 0
	get := func() string {
		return getCached(t, c, "project-a", []string{root}, func() (any, error) { builds++; b, _ := os.ReadFile(path); return string(b), nil }).(string)
	}
	require.Equal(t, "old", get())
	require.Equal(t, "old", get())
	require.Equal(t, 1, builds)
	otherBuilds := 0
	getOther := func() any {
		return getCached(t, c, "project-b", []string{other}, func() (any, error) { otherBuilds++; return "isolated", nil })
	}
	getOther()
	tmp := filepath.Join(root, "replacement")
	require.NoError(t, os.WriteFile(tmp, []byte("new"), 0600))
	require.NoError(t, os.Rename(tmp, path))
	require.Eventually(t, func() bool { return get() == "new" }, 3*time.Second, 10*time.Millisecond)
	getOther()
	require.Equal(t, 1, otherBuilds)
	require.NoError(t, os.Remove(path))
	require.Eventually(t, func() bool { return get() == "" }, 3*time.Second, 10*time.Millisecond)
	nested := filepath.Join(root, "new", "nested")
	require.NoError(t, os.MkdirAll(nested, 0700))
	require.Eventually(t, func() bool { c.watchMu <- struct{}{}; defer func() { <-c.watchMu }(); return c.watched[nested] }, 3*time.Second, 10*time.Millisecond)
}
func TestImmediateInvalidationAndAbsentRoot(t *testing.T) {
	c, err := New(time.Hour)
	require.NoError(t, err)
	defer c.Close()
	root := filepath.Join(t.TempDir(), "memories")
	builds := 0
	get := func() any {
		return getCached(t, c, "project", []string{root}, func() (any, error) { builds++; return builds, nil })
	}
	require.Equal(t, 1, get())
	require.Equal(t, 1, get())
	// Check explicit invalidation while the filesystem is stable. Creating the
	// directory can deliver both CREATE and CHMOD, including during a rebuild.
	c.Invalidate(root)
	require.Equal(t, 2, get())
	require.Equal(t, 2, get())
	require.NoError(t, os.MkdirAll(root, 0700))
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.pending[root]
	}, 3*time.Second, time.Millisecond)
	// The parent watch must discover the previously absent root and watch it.
	require.Eventually(t, func() bool {
		c.watchMu <- struct{}{}
		defer func() { <-c.watchMu }()
		return c.watched[root]
	}, 3*time.Second, time.Millisecond)
}

func getCached(t *testing.T, c *Cache, key string, roots []string, build func() (any, error)) any {
	t.Helper()
	value, err := c.GetContext(t.Context(), key, roots, build)
	if err != nil {
		t.Errorf("GetContext(%q): %v", key, err)
	}
	return value
}

func TestGetCompatibility(t *testing.T) {
	c, err := New(time.Hour)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "original", c.Get("key", nil, func() any { return "original" }))
	value, err := c.GetContext(t.Context(), "key", nil, func() (any, error) { return "rebuilt", nil })
	require.NoError(t, err)
	require.Equal(t, "original", value)
}
