package components

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/openvibely/openvibely/internal/testutil"
)

// Preserve the original rasterizer and timer settings for each fixture type.
// ConfigureUIRendering only changes the compositor on macOS functional runs.
var componentBrowser = testutil.FixtureBrowser{
	Stop: stopTestBrowserProcess,
	Command: func(chrome string) *exec.Cmd {
		return componentCommand(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
			"--disable-dev-shm-usage", "--disable-background-networking", "--no-first-run", "--no-default-browser-check")
	},
}
var incrementalBrowser = testutil.FixtureBrowser{
	Stop: stopTestBrowserProcess,
	Command: func(chrome string) *exec.Cmd {
		// Test mode prevents startup infobars from changing the pinned output viewport.
		return componentCommand(chrome, "--headless=new", "--test-type", "--no-sandbox", "--disable-gpu", "--disable-background-timer-throttling", "--disable-renderer-backgrounding", "--no-first-run")
	},
}

func componentCommand(chrome string, args ...string) *exec.Cmd {
	if runtime.GOOS == "darwin" {
		args = append(args, "--disable-backgrounding-occluded-windows")
	}
	return exec.Command(chrome, args...)
}

func TestMain(m *testing.M) {
	defer func() {
		if err := errors.Join(componentBrowser.Close(), incrementalBrowser.Close()); err != nil {
			panic(err)
		}
	}()
	m.Run()
}

// Attach and activate before navigation. A URL supplied to createTarget can
// start hidden on macOS and suspend the fixture's requestAnimationFrame loop.
func withComponentPage(t *testing.T, browser *testutil.FixtureBrowser, chrome string, timeout time.Duration, run func(call func(string, any, any) bool, logPath string)) {
	t.Helper()
	browser.WithTarget(t, chrome, "about:blank", func(endpoint, _, logPath string) {
		ctx, cancel := context.WithTimeout(t.Context(), timeout+10*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, endpoint, nil)
		if err != nil {
			t.Fatalf("connect to component target: %v", err)
		}
		defer conn.CloseNow()
		call := testutil.CDPCaller(t, ctx, conn)
		call("Page.bringToFront", nil, nil)
		run(call, logPath)
	})
}
