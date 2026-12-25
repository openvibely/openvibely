//go:build darwin || linux

package agenttools

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestReadFileSpecialFiles(t *testing.T) {
	// Keep the socket path below the Unix domain socket length limit.
	dir, err := os.MkdirTemp("/tmp", "ov-read-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	listener, err := net.Listen("unix", filepath.Join(dir, "socket"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fifo := filepath.Join(dir, "progress.pipe")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"fifo-link": fifo, "device-link": os.DevNull} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for name, kind := range map[string]string{"socket": "socket", "progress.pipe": "named pipe", "fifo-link": "named pipe", "device-link": "device"} {
		t.Run(name, func(t *testing.T) {
			expectPromptRejection(t, kind, func() error { _, err := runRead(t, dir, name); return err })
		})
	}
	t.Run("fifo substituted after stat", func(t *testing.T) {
		expectPromptRejection(t, "named pipe", func() error { _, _, err := openCheckedPath(t.Context(), fifo); return err })
	})
}
