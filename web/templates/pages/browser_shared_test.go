//go:build linux || (darwin && !openvibely_native_ui)

package pages

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/openvibely/openvibely/internal/testutil"
)

func TestMain(m *testing.M) {
	var browser fixtureBrowser
	sharedFixturePage = browser.withPage
	defer func() {
		if err := browser.close(); err != nil {
			panic(err)
		}
	}()
	m.Run()
}

// Only the process and its empty default profile survive between fixtures.
// Never retain a testing.T, target connection or event buffer here.
type fixtureBrowser struct {
	mu            sync.Mutex
	cmd           *exec.Cmd
	dir, endpoint string
	uses          int
}

func (b *fixtureBrowser) close() error {
	if b.cmd != nil {
		stopBrowserProcess(b.cmd)
		b.cmd = nil
	}
	if b.dir == "" {
		return nil
	}
	err := os.RemoveAll(b.dir)
	b.dir, b.endpoint, b.uses = "", "", 0
	return err
}

func (b *fixtureBrowser) start(t *testing.T, chrome string) {
	t.Helper()
	// Keep Chrome's Unix socket path short even with a long inherited TMPDIR.
	dir, err := os.MkdirTemp("/tmp", "ov-pages-")
	if err != nil {
		t.Fatal(err)
	}
	b.dir = dir
	stderr, err := os.Create(filepath.Join(dir, "chrome.stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	cmd := fixtureChromeCommand(chrome)
	cmd.Args = append(cmd.Args, "--remote-debugging-port=0", "about:blank")
	cmd.Stderr = stderr
	testutil.ConfigureBrowserDirs(t, cmd, dir, filepath.Join(dir, "tmp"))
	testutil.GuardBrowserProcess(cmd)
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

func (b *fixtureBrowser) withPage(t *testing.T, chrome, url string, run func(*composerFocusCDP)) {
	t.Helper()
	// A nested fixture cannot wait for its caller to release the browser.
	if !b.mu.TryLock() {
		var private fixtureBrowser
		defer func() {
			if err := private.close(); err != nil {
				t.Error(err)
			}
		}()
		private.withPage(t, chrome, url, run)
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
			if err := b.close(); err != nil {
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
	control := &composerFocusCDP{t: t, ctx: ctx, conn: conn}
	var isolated struct{ BrowserContextID string }
	control.call("Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, &isolated)
	if isolated.BrowserContextID == "" {
		t.Fatal("Chrome returned an empty context ID")
	}
	control.contextID = isolated.BrowserContextID
	target := control.openTab("about:blank")
	host, _, _ := strings.Cut(b.endpoint, "/devtools/browser/")
	runFixtureTarget(t, host+"/devtools/page/"+target, control.contextID, url, run)

	// Wait for disposal before handing off. Detach and process retirement cover
	// abnormal returns. The page can outlive the setup deadline by minutes.
	cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	control.ctx = cleanup
	control.call("Target.disposeBrowserContext", map[string]any{"browserContextId": control.contextID}, nil)
	clean = true
}

func TestBrowserFunctional_SharedChromeIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<title>isolation</title>")
	}))
	defer server.Close()
	// Own the process here so a recycle boundary cannot hide a leak.
	var browser fixtureBrowser
	defer func() {
		if err := browser.close(); err != nil {
			t.Error(err)
		}
	}()
	var previous, extra, endpoint string
	for range 2 {
		browser.withPage(t, chrome, server.URL, func(b *composerFocusCDP) {
			if endpoint != "" && endpoint != browser.endpoint {
				t.Fatal("Chrome restarted between isolation probes")
			}
			endpoint = browser.endpoint
			b.waitFor("fixture loaded", "document.title", "isolation")
			if b.contextID == "" || b.contextID == previous {
				t.Fatalf("expected a fresh Chrome context, got %q", b.contextID)
			}
			previous = b.contextID
			const state = `[document.cookie,localStorage.marker,sessionStorage.marker,window.handled].join('|')`
			if got := b.evaluate(`dispatchEvent(new Event('probe'));` + state); got != "|||" {
				t.Fatalf("state or handler survived: %q", got)
			}
			b.evaluate(`document.cookie='marker=set';localStorage.marker=sessionStorage.marker='set';
				addEventListener('probe',()=>window.handled='yes');dispatchEvent(new Event('probe'));'ok'`)
			b.waitFor("state and listener installed", state, "marker=set|set|set|yes")
			// Deliberately leave a second tab open for context disposal.
			extra = b.openTab(server.URL)
		})

		// Inspect from the browser connection, outside either isolated context.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		control := &composerFocusCDP{t: t, ctx: ctx, conn: conn}
		var contexts struct{ BrowserContextIDs []string }
		control.call("Target.getBrowserContexts", nil, &contexts)
		if len(contexts.BrowserContextIDs) != 0 {
			t.Fatalf("contexts survived disposal: %v", contexts.BrowserContextIDs)
		}
		var targets struct {
			TargetInfos []struct{ TargetID, BrowserContextID string }
		}
		control.call("Target.getTargets", nil, &targets)
		for _, info := range targets.TargetInfos {
			if info.TargetID == extra || info.BrowserContextID == previous {
				t.Fatalf("target survived disposal: %+v", info)
			}
		}
	}
}

func TestBrowserFunctional_FixtureBrowserPanicCleanup(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var browser fixtureBrowser
	var dir string
	func() {
		defer func() {
			if p := recover(); p != "fixture panic" {
				t.Fatalf("unexpected panic: %v", p)
			}
		}()
		browser.withPage(t, chrome, "about:blank", func(*composerFocusCDP) {
			dir = browser.dir
			panic("fixture panic")
		})
	}()
	if _, err := os.Stat(dir); dir == "" || !os.IsNotExist(err) || browser.cmd != nil || browser.endpoint != "" {
		t.Fatalf("failed fixture retained browser or profile %q: %v", dir, err)
	}
}
