//go:build linux || (darwin && !openvibely_native_ui)

package pages

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/openvibely/openvibely/internal/testutil"
)

func TestMain(m *testing.M) {
	browser := newFixtureBrowser()
	sharedFixturePage = browser.withPage
	checkSharedChrome = checkSharedProcessIsolation
	// Thread navigation uses Chrome's default viewport and rasterizer settings.
	threads := newFixtureBrowser()
	threads.Command = threadChromeCommand
	sharedThreadPage = threads.withPage
	defer func() {
		if err := errors.Join(browser.Close(), threads.Close()); err != nil {
			panic(err)
		}
	}()
	m.Run()
}

type fixtureBrowser struct{ testutil.FixtureBrowser }

func newFixtureBrowser() *fixtureBrowser {
	return &fixtureBrowser{testutil.FixtureBrowser{Command: fixtureChromeCommand, Stop: stopBrowserProcess}}
}

func (b *fixtureBrowser) withPage(t *testing.T, chrome, url string, run func(*composerFocusCDP)) {
	t.Helper()
	b.WithTarget(t, chrome, "about:blank", func(endpoint, contextID, _ string) {
		runFixtureTarget(t, endpoint, contextID, url, run)
	})
}

func checkSharedProcessIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<title>isolation</title>")
	}))
	defer server.Close()
	// Own the process here so a recycle boundary cannot hide a leak.
	browser := newFixtureBrowser()
	defer func() {
		if err := browser.Close(); err != nil {
			t.Error(err)
		}
	}()
	var previous, extra, endpoint string
	for range 2 {
		browser.withPage(t, chrome, server.URL, func(b *composerFocusCDP) {
			_, current, _ := browser.State()
			if endpoint != "" && endpoint != current {
				t.Fatal("Chrome restarted between isolation probes")
			}
			endpoint = current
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

func TestBrowserComponent_FixtureBrowserPanicCleanup(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	browser := newFixtureBrowser()
	var dir string
	func() {
		defer func() {
			if p := recover(); p != "fixture panic" {
				t.Fatalf("unexpected panic: %v", p)
			}
		}()
		browser.withPage(t, chrome, "about:blank", func(*composerFocusCDP) {
			dir, _, _ = browser.State()
			panic("fixture panic")
		})
	}()
	_, endpoint, running := browser.State()
	if _, err := os.Stat(dir); dir == "" || !os.IsNotExist(err) || running || endpoint != "" {
		t.Fatalf("failed fixture retained browser or profile %q: %v", dir, err)
	}
}
