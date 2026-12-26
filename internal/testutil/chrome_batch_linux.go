package testutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// ChromeBatch amortizes startup across sequential Linux functional fixtures.
// Each call owns a new incognito context. Limit the lifetime of the process
// tree so crashes and accumulated browser state cannot span the full suite.
type ChromeBatch struct {
	mu            sync.Mutex
	cmd           *exec.Cmd
	dir, endpoint string
	uses          int
}

// Close reaps the guarded browser before removing the private profile.
func (b *ChromeBatch) Close() error {
	if b.cmd != nil {
		StopBrowserProcessGroup(b.cmd)
		b.cmd = nil
	}
	if b.dir == "" {
		return nil
	}
	err := os.RemoveAll(b.dir)
	b.dir, b.endpoint, b.uses = "", "", 0
	return err
}

func (b *ChromeBatch) start(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	var err error
	b.dir, err = os.MkdirTemp("/tmp", "ov-batch-")
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := os.Create(filepath.Join(b.dir, "chrome.stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	cmd.Stderr = stderr
	cmd.Args = append(cmd.Args, "--remote-debugging-port=0", "about:blank")
	configureBrowserDirs(t, cmd, b.dir, b.dir)
	GuardBrowserProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	b.cmd = cmd
	portFile := filepath.Join(b.dir, "profile", "DevToolsActivePort")
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		data, err := os.ReadFile(portFile)
		if lines := strings.Fields(string(data)); err == nil && len(lines) == 2 {
			b.endpoint = "ws://127.0.0.1:" + lines[0] + lines[1]
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("Chrome did not publish its debugging endpoint")
}

// WithPage calls run with a blank target's debugger URL. Use a separate
// batch for each set of launch flags and call Close after m.Run returns.
func (b *ChromeBatch) WithPage(t *testing.T, cmd *exec.Cmd, run func(string)) {
	t.Helper()
	b.withTarget(t, cmd, "about:blank", run)
}

// WithURL opens a new isolated target directly on the fixture URL for tests
// that report results over HTTP instead of driving the page through CDP.
func (b *ChromeBatch) WithURL(t *testing.T, cmd *exec.Cmd, url string, run func()) {
	t.Helper()
	b.withTarget(t, cmd, url, func(string) { run() })
}

func (b *ChromeBatch) withTarget(t *testing.T, cmd *exec.Cmd, url string, run func(string)) {
	t.Helper()
	// Nested or parallel fixtures must never wait for their own caller.
	if !b.mu.TryLock() {
		var private ChromeBatch
		defer func() {
			if err := private.Close(); err != nil {
				t.Error(err)
			}
		}()
		private.withTarget(t, cmd, url, run)
		return
	}
	defer b.mu.Unlock()
	defer func() {
		if t.Failed() || b.uses >= 32 || b.endpoint == "" {
			if t.Failed() && b.dir != "" {
				data, _ := os.ReadFile(filepath.Join(b.dir, "chrome.stderr"))
				t.Logf("Chrome stderr tail: %s", data[max(0, len(data)-5000):])
			}
			if err := b.Close(); err != nil {
				t.Error(err)
			}
		}
	}()

	if b.cmd == nil {
		b.start(t, cmd)
	}
	b.uses++
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, b.endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Chrome destroys this connection's context even on Fatal or panic.
	defer conn.CloseNow()
	call := func(id int, method string, params map[string]any) string {
		t.Helper()
		if err := wsjson.Write(ctx, conn, map[string]any{"id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		var reply struct {
			ID     int
			Error  *struct{ Message string }
			Result struct{ BrowserContextID, TargetID string }
		}
		if err := wsjson.Read(ctx, conn, &reply); err != nil {
			t.Fatal(err)
		}
		if reply.ID != id || reply.Error != nil {
			t.Fatalf("%s failed: got response %d, error %v", method, reply.ID, reply.Error)
		}
		if method == "Target.createBrowserContext" {
			return reply.Result.BrowserContextID
		}
		return reply.Result.TargetID
	}
	id := call(1, "Target.createBrowserContext", map[string]any{"disposeOnDetach": true})
	if id == "" {
		t.Fatal("Chrome returned an empty context ID")
	}
	target := call(2, "Target.createTarget", map[string]any{"browserContextId": id, "url": url})
	if target == "" {
		t.Fatal("Chrome returned an empty target ID")
	}
	host, _, _ := strings.Cut(b.endpoint, "/devtools/browser/")
	run(host + "/devtools/page/" + target)
}
