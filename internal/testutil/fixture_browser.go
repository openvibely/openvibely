package testutil

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// FixtureBrowser owns a Chrome process shared by sequential tests.
// Only the process and its empty default profile survive between fixtures.
// Never retain a testing.T, target connection or event buffer here.
type FixtureBrowser struct {
	Command       func(string) *exec.Cmd
	Stop          func(*exec.Cmd)
	mu            sync.Mutex
	cmd           *exec.Cmd
	dir, endpoint string
	uses          int
}

// State exposes the process lifetime for the isolation and panic tests.
func (b *FixtureBrowser) State() (dir, endpoint string, running bool) {
	return b.dir, b.endpoint, b.cmd != nil
}

func (b *FixtureBrowser) Close() error {
	if b.cmd != nil {
		b.Stop(b.cmd)
		b.cmd = nil
	}
	if b.dir == "" {
		return nil
	}
	err := os.RemoveAll(b.dir)
	b.dir, b.endpoint, b.uses = "", "", 0
	return err
}

func (b *FixtureBrowser) start(t *testing.T, chrome string) {
	t.Helper()
	// Keep Chrome's Unix socket path short even with a long inherited TMPDIR.
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = os.TempDir()
	}
	dir, err := os.MkdirTemp(root, "ov-ui-")
	if err != nil {
		t.Fatal(err)
	}
	b.dir = dir
	stderr, err := os.Create(filepath.Join(dir, "chrome.stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	cmd := b.Command(chrome)
	ConfigureUIRendering(t, cmd)
	cmd.Args = append(cmd.Args, "--remote-debugging-port=0", "about:blank")
	cmd.Stderr = stderr
	ConfigureBrowserDirs(t, cmd, dir, filepath.Join(dir, "tmp"))
	GuardBrowserProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start shared Chrome: %v", err)
	}
	b.cmd = cmd
	portFile := filepath.Join(dir, "profile", "DevToolsActivePort")
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		data, err := os.ReadFile(portFile)
		if fields := strings.Fields(string(data)); err == nil && len(fields) == 2 && strings.HasPrefix(fields[1], "/devtools/browser/") {
			b.endpoint = "ws://127.0.0.1:" + fields[0] + fields[1]
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("Chrome did not publish its debugging endpoint")
}

// WithTarget invokes run with a fresh context, disposing all its tabs on return.
func (b *FixtureBrowser) WithTarget(t *testing.T, chrome, url string, run func(endpoint, contextID, logPath string)) {
	t.Helper()
	// A nested fixture cannot wait for its caller to release the browser.
	if !b.mu.TryLock() {
		private := FixtureBrowser{Command: b.Command, Stop: b.Stop}
		defer func() {
			if err := private.Close(); err != nil {
				t.Error(err)
			}
		}()
		private.WithTarget(t, chrome, url, run)
		return
	}
	defer b.mu.Unlock()
	clean := false
	defer func() {
		// A panic or Goexit may unwind this frame before t.Failed is set.
		// Bound the lifetime of Chrome's process tree on long suite runs.
		if !clean || t.Failed() || b.uses >= 64 {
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
		b.start(t, chrome)
	}
	b.uses++
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, b.endpoint, nil)
	if err != nil {
		t.Fatalf("connect to shared Chrome: %v", err)
	}
	defer conn.CloseNow()
	call := CDPCaller(t, ctx, conn)
	var isolated struct{ BrowserContextID string }
	call("Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, &isolated)
	if isolated.BrowserContextID == "" {
		t.Fatal("Chrome returned an empty context ID")
	}
	var target struct{ TargetID string }
	call("Target.createTarget", map[string]any{"browserContextId": isolated.BrowserContextID, "url": url}, &target)
	if target.TargetID == "" {
		t.Fatal("missing target id")
	}
	host, _, _ := strings.Cut(b.endpoint, "/devtools/browser/")
	run(host+"/devtools/page/"+target.TargetID, isolated.BrowserContextID, filepath.Join(b.dir, "chrome.stderr"))

	// Wait for disposal before handing off. Detach and process retirement cover
	// abnormal returns. The page can outlive the setup deadline by minutes.
	cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	call = CDPCaller(t, cleanup, conn)
	call("Target.disposeBrowserContext", map[string]any{"browserContextId": isolated.BrowserContextID}, nil)
	clean = true
}

// CDPCaller returns a serial caller for a single DevTools connection. A false
// result means a navigation interrupted Runtime.evaluate.
func CDPCaller(t *testing.T, ctx context.Context, conn *websocket.Conn) func(string, any, any) bool {
	nextID := 0
	return func(method string, params any, result any) bool {
		t.Helper()
		nextID++
		request, marshalErr := json.Marshal(map[string]any{"id": nextID, "method": method, "params": params})
		if marshalErr != nil {
			t.Fatalf("marshal CDP %s request: %v", method, marshalErr)
		}
		if err := conn.Write(ctx, websocket.MessageText, request); err != nil {
			t.Fatalf("write CDP %s request: %v", method, err)
		}
		for {
			_, message, readErr := conn.Read(ctx)
			if readErr != nil {
				t.Fatalf("read CDP %s response: %v", method, readErr)
			}
			var response struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if json.Unmarshal(message, &response) != nil || response.ID != nextID {
				continue
			}
			if len(response.Error) > 0 {
				// Reloading fixtures can invalidate the execution context between
				// polling requests. Let the next poll inspect the new document.
				var protocolError struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}
				if method == "Runtime.evaluate" && json.Unmarshal(response.Error, &protocolError) == nil && protocolError.Code == -32000 {
					switch protocolError.Message {
					case "Inspected target navigated or closed", "Execution context was destroyed.", "Cannot find context with specified id":
						return false
					}
				}
				t.Fatalf("CDP %s error: %s", method, response.Error)
			}
			if result != nil && len(response.Result) > 0 {
				if err := json.Unmarshal(response.Result, result); err != nil {
					t.Fatalf("decode CDP %s result: %v", method, err)
				}
			}
			return true
		}
	}
}

// ConfigureUIRendering keeps dedicated performance runs on their original
// settings. Chrome remains headless and still renders real frames and layout.
func ConfigureUIRendering(t testing.TB, cmd *exec.Cmd) {
	if runtime.GOOS == "darwin" && strings.HasPrefix(t.Name(), "TestBrowser") && !strings.HasPrefix(t.Name(), "TestBrowserPerformance_") {
		// Let headless Chrome choose its compositor on macOS. Forcing software
		// compositing blocks the browser main thread on each new window.
		cmd.Args = slices.DeleteFunc(cmd.Args, func(s string) bool { return s == "--disable-gpu" || s == "--disable-software-rasterizer" })
	}
}
