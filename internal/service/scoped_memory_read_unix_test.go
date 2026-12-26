//go:build darwin || linux

package service

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
)

func TestScopedFilesMemoryReadRejectsNamedPipe(t *testing.T) {
	repo := t.TempDir()
	const dir = ".openvibely/memories"
	_, rt, err := buildScopedFilesRuntimeTools(testOrgContext(t), "p1", repo, models.AgentToolConfig{ScopedFiles: []models.ScopedFilesConfig{{Directory: dir, Permissions: []string{"read"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(repo, dir, "progress.pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, _, err := rt.Executor(t.Context(), "read_file", json.RawMessage(`{"file_path":"progress.pipe"}`))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "named pipe") {
			t.Fatalf("expected named pipe error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("managed memory read blocked on a named pipe")
	}
}
