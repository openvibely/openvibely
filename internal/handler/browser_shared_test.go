package handler

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/openvibely/openvibely/internal/testutil"
)

// A CDP target inherits the process viewport. Preserve the original launch
// dimensions for the model picker and the wide workspace separately.
var (
	liveBrowser  = handlerBrowser("--no-default-browser-check", "--window-size=1280,900")
	modelBrowser = handlerBrowser()
)

func handlerBrowser(options ...string) *testutil.FixtureBrowser {
	return &testutil.FixtureBrowser{
		Command: func(chrome string) *exec.Cmd {
			args := []string{"--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run"}
			// macOS may throttle a new headless window even after bringToFront.
			if runtime.GOOS == "darwin" {
				args = append(args, "--disable-background-timer-throttling", "--disable-backgrounding-occluded-windows", "--disable-renderer-backgrounding")
			}
			return exec.Command(chrome, append(args, options...)...)
		},
		Stop: func(cmd *exec.Cmd) { killHandlerBrowserProcess(cmd); _ = cmd.Wait() },
	}
}

func TestMain(m *testing.M) {
	defer func() {
		if err := errors.Join(liveBrowser.Close(), modelBrowser.Close()); err != nil {
			panic(err)
		}
	}()
	m.Run()
}

func withLivePage(t *testing.T, browser *testutil.FixtureBrowser, chrome, url string, check func()) {
	t.Helper()
	// Native WebViews have their own profile and shutdown handshake, without CDP.
	if native := os.Getenv("OPENVIBELY_NATIVE_TEST_HOST"); native != "" && native == chrome {
		cmd := browser.Command(chrome)
		cmd.Args = append(cmd.Args, url)
		if err := startHandlerBrowserProcess(t, cmd); err != nil {
			t.Fatal(err)
		}
		defer stopHandlerBrowserProcess(t, cmd)
		check()
		return
	}
	browser.WithTarget(t, chrome, "about:blank", func(endpoint, _, _ string) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		call := testutil.CDPCaller(t, ctx, conn)
		call("Page.bringToFront", nil, nil)
		var navigation struct{ ErrorText string }
		call("Page.navigate", map[string]any{"url": url}, &navigation)
		if navigation.ErrorText != "" {
			t.Fatalf("navigate to %s: %s", url, navigation.ErrorText)
		}
		// Ensure the new renderer has the foreground after the process swap.
		call("Page.bringToFront", nil, nil)
		check()
	})
}
