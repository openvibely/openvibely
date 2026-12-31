package components

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/layout"
)

//go:embed testdata/htmx-2.0.11.min.js
var htmx2011 []byte

const htmx2011SHA256 = "d6fdc75f204e6bdefa99b69bf1e6d4ac69b8a364f77929f45c13476b4000f717"

func TestBrowserFunctional_HTMXHistoryNavigationAndTitlesInChrome(t *testing.T) {
	chrome := testChromePath(t)

	actualHash := fmt.Sprintf("%x", sha256.Sum256(htmx2011))
	if actualHash != htmx2011SHA256 {
		t.Fatalf("pinned HTMX 2.0.11 fixture hash = %s, want %s", actualHash, htmx2011SHA256)
	}

	var historyMissRequests atomic.Int32
	var ordinaryBetaRequests atomic.Int32
	var fixtureServer *httptest.Server
	fixtureServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmx2011)
		case "/alpha":
			isRestore := r.Header.Get("HX-History-Restore-Request") == "true"
			if isRestore {
				historyMissRequests.Add(1)
				if r.Header.Get("HX-Request") != "true" {
					http.Error(w, "history restore omitted HX-Request", http.StatusBadRequest)
					return
				}
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(historyFixtureDocument("Alpha", "alpha", isRestore, !isRestore)))
		case "/beta":
			if r.Header.Get("HX-History-Restore-Request") == "true" {
				historyMissRequests.Add(1)
				if r.Header.Get("HX-Request") != "true" {
					http.Error(w, "history restore omitted HX-Request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(historyFixtureDocument("Beta", "beta", true, false)))
				return
			}
			ordinaryBetaRequests.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(historyFixtureFragment("Beta", "beta")))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fixtureServer.Close()

	runHeadlessChromeFixture(t, chrome, fixtureServer.URL+"/alpha", "history", 10000, 25*time.Second)
	if got := ordinaryBetaRequests.Load(); got != 1 {
		t.Fatalf("ordinary programmatic navigation requests to beta = %d, want 1; cache-hit Back/Forward unexpectedly used the server", got)
	}
	if got := historyMissRequests.Load(); got != 1 {
		t.Fatalf("HTMX history cache-miss requests = %d, want 1", got)
	}
}

func TestBrowserFunctional_HTMXCardSearchRestoredInputInChrome(t *testing.T) {
	chrome := testChromePath(t)
	var rendered bytes.Buffer
	if err := layout.Base("Themes history fixture", nil, "").Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render base layout: %v", err)
	}
	baseHTML := rendered.String()
	marker := strings.Index(baseHTML, "// Shared card search/filter helper.")
	if marker < 0 {
		t.Fatal("rendered layout is missing card search helper")
	}
	start := strings.LastIndex(baseHTML[:marker], "<script>")
	end := strings.Index(baseHTML[marker:], "</script>")
	if start < 0 || end < 0 {
		t.Fatal("cannot isolate card search script")
	}
	helper := baseHTML[start : marker+end+len("</script>")]
	const runner = `<script>
window.addEventListener('DOMContentLoaded', function() {
  function expect(actual, expected, message) {
    if (JSON.stringify(actual) !== JSON.stringify(expected)) throw Error(message + ': ' + JSON.stringify(actual));
  }
  function waitFor(fn) {
    return new Promise(function(resolve,reject) {
      var started = performance.now();
      function poll() {
        if (fn()) return resolve();
        if (performance.now() - started > 3000) return reject(Error('navigation timed out'));
        setTimeout(poll, 25);
      }
      poll();
    });
  }
  var restores = [];
  document.body.addEventListener('htmx:historyRestore', function(event) {
    restores.push(!!event.detail.cacheMiss);
  });
  function type(value) {
    var input = document.querySelector('input[data-card-search]');
    input.value = value;
    input.dispatchEvent(new Event('input', {bubbles:true}));
  }
  function visible() {
    return Array.from(document.querySelectorAll('[data-search-card]'))
      .filter(function(card){return card.style.display !== 'none'})
      .map(function(card){return card.textContent});
  }
  (async function() {
    window.refreshCardSearches();
    type('dark');
    expect(visible(), ['Dark'], 'before navigation');
    document.getElementById('otherlink').click();
    await waitFor(function(){return !!document.querySelector('#other') && location.pathname === '/other'});
    history.back();
    await waitFor(function(){return !!document.querySelector('input[data-card-search]') && restores.length === 1});
    expect(restores[0], false, 'cache hit');
    expect(document.querySelector('input[data-card-search]').value, 'dark', 'restored term');
    expect(visible(), ['Dark'], 'restored cards');
    type('light');
    expect(visible(), ['Light'], 'edit restored search');
    history.forward();
    await waitFor(function(){return !!document.querySelector('#other') && restores.length === 2});
    history.back();
    await waitFor(function(){return !!document.querySelector('input[data-card-search]') && restores.length === 3});
    expect(restores[2], false, 'second cache hit');
    expect(visible(), ['Light'], 'second restored cards');
    type('nomatch');
    expect(visible(), [], 'no matching cards');
    type('');
    expect(visible(), ['Light','Dark'], 'clear term');
    var originalSetItem = Storage.prototype.setItem, writes = 0;
    Storage.prototype.setItem = function(key,value) {
      if (key === 'ov_card_search_themes') writes++;
      return originalSetItem.call(this,key,value);
    };
    window.refreshCardSearches();
    window.refreshCardSearches();
    writes = 0;
    type('dark');
    Storage.prototype.setItem = originalSetItem;
    expect(writes, 1, 'one listener after repeated initialization');
    expect(visible(), ['Dark'], 'final filtered cards');
    // Fresh inputs still honor URL query, then explicit server value, then saved term.
    var probe = document.createElement('div');
    probe.setAttribute('data-search-container', '');
    document.body.appendChild(probe);
    function fresh(initial) {
      probe.replaceChildren();
      var input = document.createElement('input');
      input.setAttribute('data-card-search', 'precedence-probe');
      if (initial !== null) input.setAttribute('data-card-search-initial', initial);
      probe.appendChild(input);
      sessionStorage.setItem('ov_card_search_precedence-probe', 'saved');
      window.refreshCardSearches(probe);
      return input.value;
    }
    history.replaceState(history.state, '', '/themes?search=url');
    expect(fresh('server'), 'url', 'URL wins');
    history.replaceState(history.state, '', '/themes');
    expect(fresh('server'), 'server', 'server value wins');
    expect(fresh(''), '', 'empty server value wins');
    expect(fresh(null), 'saved', 'saved term fallback');
    probe.remove();
    document.body.setAttribute('data-test-result', 'pass');
  })().catch(function(error) {
    document.body.setAttribute('data-test-error', String(error && error.stack || error));
    document.body.setAttribute('data-test-result', 'fail');
  });
});
</script>`
	var restoreRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("HX-History-Restore-Request") == "true" {
			restoreRequests.Add(1)
		}
		switch r.URL.Path {
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmx2011)
		case "/themes":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><script src="/htmx-2.0.11.min.js"></script></head><body data-test-result="pending"><main id="main-content" hx-history-elt><div data-search-container><input data-card-search="themes"><article data-search-card data-search-text="light">Light</article><article data-search-card data-search-text="dark">Dark</article><span data-search-no-results></span></div><a id="otherlink" hx-get="/other" hx-target="#main-content" hx-push-url="true">Other</a></main>%s%s</body></html>`, helper, runner)
		case "/other":
			w.Header().Set("HX-Push-Url", "/other")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<p id="other">Other</p>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runHeadlessChromeFixture(t, chrome, server.URL+"/themes", "card search history", 10000, 25*time.Second)
	if got := restoreRequests.Load(); got != 0 {
		t.Fatalf("history restore requests = %d, want cache hits only", got)
	}
}

func TestBrowserFunctional_HTMXHistoryOptOutPreventsSecretSnapshotInChrome(t *testing.T) {
	chrome := testChromePath(t)

	var renderedBase bytes.Buffer
	if err := layout.Base("Models history fixture", nil, "").Render(context.Background(), &renderedBase); err != nil {
		t.Fatalf("render base layout: %v", err)
	}
	baseHTML := renderedBase.String()
	cleanupStart := strings.Index(baseHTML, "(function() {\n\t\t\t\t\twindow.__ov_purgeSensitiveHTMXHistory")
	if cleanupStart < 0 {
		t.Fatal("rendered base layout is missing sensitive HTMX history cleanup")
	}
	cleanupEnd := strings.Index(baseHTML[cleanupStart:], "</script>")
	if cleanupEnd < 0 {
		t.Fatal("could not isolate the sensitive HTMX history cleanup script")
	}
	cleanupScript := baseHTML[cleanupStart : cleanupStart+cleanupEnd]
	const secret = "custom-oauth-secret-must-not-enter-history"
	runner := `<script>
window.addEventListener('DOMContentLoaded', function() {
  function fail(message) {
    document.body.setAttribute('data-test-result', 'fail');
    document.body.setAttribute('data-test-error', message);
  }
  (async function() {
    await window.openVibelyNavigate('/other');
    // HTMX 2.0.11 stores new snapshots in sessionStorage. Check this separately
    // from the legacy localStorage cleanup below.
    var sessionCache = sessionStorage.getItem('htmx-history-cache') || '';
    if (sessionCache.indexOf('` + secret + `') !== -1) throw new Error('secret entered HTMX session history cache');
    var sessionEntries = JSON.parse(sessionCache || '[]');
    if (sessionEntries.some(function(entry) {
      return new URL(entry.url, window.location.href).pathname === '/models';
    })) {
      throw new Error('Models page entered HTMX session history cache');
    }
    var cache = localStorage.getItem('htmx-history-cache') || '';
    if (cache.indexOf('` + secret + `') !== -1) throw new Error('secret entered HTMX history cache');
    var entries = JSON.parse(cache || '[]');
    if (entries.some(function(entry) {
      return new URL(entry.url, window.location.href).pathname === '/models';
    })) {
      throw new Error('Models page remained in HTMX history cache');
    }
    if (!entries.some(function(entry) { return entry.url === '/retained'; })) {
      throw new Error('unrelated HTMX history entry was removed');
    }
    document.body.setAttribute('data-test-result', 'pass');
  })().catch(function(error) { fail(String(error && error.stack || error)); });
});
</script>`

	fixtureServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/models":
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><script>
localStorage.setItem('htmx-history-cache', JSON.stringify([
  {url: '/models?edit=custom#oauth', content: '<div data-secret="%s">Models</div>', title: 'Models', scroll: 0},
  {url: '/retained', content: '<div>Retained</div>', title: 'Retained', scroll: 0}
]));
</script><script>%s</script><script src="/htmx-2.0.11.min.js"></script><script src="/static/page-navigation.js"></script>%s</head><body data-test-result="pending"><main id="main-content"><div id="models-container" hx-history="false" data-secret="%s">Models</div></main></body></html>`, secret, cleanupScript, runner, secret)
		case "/other":
			_, _ = w.Write([]byte(`<div id="other-page">Other</div>`))
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmx2011)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fixtureServer.Close()

	runHeadlessChromeFixture(t, chrome, fixtureServer.URL+"/models", "Models HTMX history opt-out", 5000, 20*time.Second)
}

func TestBrowserFunctional_SidebarHostedIdentityPayloadIsInertInChrome(t *testing.T) {
	chrome := testChromePath(t)

	var renderedSidebar bytes.Buffer
	if err := layout.Sidebar(nil, "").Render(context.Background(), &renderedSidebar); err != nil {
		t.Fatalf("render sidebar: %v", err)
	}
	rendered := renderedSidebar.String()
	marker := strings.Index(rendered, "fetch('/auth/me'")
	if marker < 0 {
		t.Fatal("rendered sidebar is missing hosted identity update script")
	}
	// Include the real account menu and dialogs without starting unrelated sidebar services.
	footerStart := strings.LastIndex(rendered[:marker], `<div class="sidebar-footer `)
	scriptEndOffset := strings.Index(rendered[marker:], "</script>")
	if footerStart < 0 || scriptEndOffset < 0 {
		t.Fatal("could not isolate rendered account footer")
	}
	var menu bytes.Buffer
	if err := templates.MenuStyles().Render(context.Background(), &menu); err != nil {
		t.Fatal(err)
	}
	accountFooter := menu.String() + rendered[footerStart:marker+scriptEndOffset+len("</script>")]

	payload := `</script><img src=x onerror="window.__identityPayloadExecuted=true"><script>window.__identityPayloadExecuted=true</script>javascript:alert(1);background:url(https://attacker.example/x)`
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	identityBody, err := json.Marshal(map[string]any{
		"authenticated": true,
		"auth_source":   "hosted_sso",
		"subject":       payload,
		"email":         payload,
		"username":      payload,
		"display":       payload,
	})
	if err != nil {
		t.Fatal(err)
	}

	fixture := `<!doctype html><html><body data-test-result="pending">
<script>window.__identityPayloadExecuted = false;</script>
` + accountFooter + `
<script>
(function pollForIdentity() {
  var started = performance.now();
  function fail(message) {
    document.body.setAttribute('data-test-result', 'fail');
    document.body.setAttribute('data-test-error', message);
  }
  function poll() {
    var expected = ` + string(payloadJSON) + `;
    var name = document.getElementById('sidebar-auth-name');
    var avatar = document.getElementById('sidebar-auth-avatar');
    var menuAvatar = document.getElementById('account-menu-avatar');
    var menuName = document.getElementById('account-menu-name');
    var logout = document.getElementById('sidebar-logout-label');
    if (name && name.textContent === expected && logout && logout.textContent === 'Log out of this workspace') {
      if (window.__identityPayloadExecuted) return fail('payload executed');
      if (!menuName || menuName.textContent !== expected) return fail('menu identity mismatch');
      if (name.children.length !== 0 || menuName.children.length !== 0 || document.querySelector('img') || document.querySelector('script[src]')) return fail('payload created active DOM');
      for (var element of [name, avatar, menuName, menuAvatar, logout]) {
        for (var attribute of ['href', 'src', 'style', 'onclick', 'onerror']) {
          if (element.hasAttribute(attribute)) return fail('identity reached ' + attribute + ' sink');
        }
      }
      if (avatar.textContent !== '<' || menuAvatar.textContent !== '<') return fail('avatar text was not derived inertly');
      document.body.setAttribute('data-test-result', 'pass');
      return;
    }
    if (performance.now() - started > 2500) return fail('timed out waiting for identity update');
    setTimeout(poll, 10);
  }
  poll();
})();
</script></body></html>`

	fixtureServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(fixture))
		case "/auth/me":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write(identityBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fixtureServer.Close()

	runHeadlessChromeFixture(t, chrome, fixtureServer.URL+"/", "hosted identity", 5000, 20*time.Second)
}

func runHeadlessChromeFixture(t *testing.T, chrome, targetURL, name string, virtualTimeBudget int, timeout time.Duration) string {
	t.Helper()
	tempDir := t.TempDir()
	stdoutPath := filepath.Join(tempDir, "chrome-stdout.html")
	stderrPath := filepath.Join(tempDir, "chrome-stderr.log")
	stdoutFile, err := os.Create(stdoutPath)
	if err != nil {
		t.Fatalf("create Chrome stdout file: %v", err)
	}
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		_ = stdoutFile.Close()
		t.Fatalf("create Chrome stderr file: %v", err)
	}

	cmd := exec.Command(chrome,
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-software-rasterizer",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--no-first-run",
		"--no-default-browser-check",

		fmt.Sprintf("--virtual-time-budget=%d", virtualTimeBudget),
		"--dump-dom",
		targetURL,
	)
	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile
	configureTestBrowserProcess(cmd)
	if err := startTestBrowserProcess(t, cmd); err != nil {
		_ = stdoutFile.Close()
		_ = stderrFile.Close()
		t.Fatalf("start Chrome %s fixture: %v", name, err)
	}

	deadline := time.Now().Add(timeout)
	var result string
	for time.Now().Before(deadline) {
		if output, readErr := os.ReadFile(stdoutPath); readErr == nil {
			result = string(output)
			if strings.Contains(result, `data-test-result="pass"`) || strings.Contains(result, `data-test-result="fail"`) {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	stopTestBrowserProcess(cmd)
	_ = stdoutFile.Close()
	_ = stderrFile.Close()

	if strings.Contains(result, `data-test-result="pass"`) {
		return result
	}
	stderr, _ := os.ReadFile(stderrPath)
	rootState := regexp.MustCompile(`<main id="fixture-root"[^>]*>`).FindString(result)
	if rootState == "" {
		rootState = regexp.MustCompile(`<body[^>]*>`).FindString(result)
	}
	if len(result) > 5000 {
		result = result[len(result)-5000:]
	}
	if len(stderr) > 5000 {
		stderr = stderr[len(stderr)-5000:]
	}
	t.Fatalf("real %s fixture failed:\nFixture state: %s\nDOM tail:\n%s\nChrome stderr tail:\n%s", name, rootState, result, stderr)
	return ""
}

func testChromePath(t *testing.T) string {
	t.Helper()
	if os.Getenv("OPENVIBELY_SKIP_BROWSER_TESTS") == "1" {
		t.Skip("browser tests run in an isolated CI step")
	}
	chrome := "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	if _, err := os.Stat(chrome); err == nil {
		return chrome
	}
	for _, candidate := range []string{"google-chrome", "chromium", "chromium-browser"} {
		if resolved, err := exec.LookPath(candidate); err == nil {
			return resolved
		}
	}
	t.Skip("Chrome or Chromium is required for real HTMX history integration coverage")
	return ""
}

func historyFixtureDocument(title, page string, cacheMiss, runTest bool) string {
	testScript := ""
	if runTest {
		testScript = `<script>
window.addEventListener('DOMContentLoaded', function() {
  function fail(message) { throw new Error(message); }
  function currentPage() { return document.getElementById('history-page'); }
  function waitForPage(page, title, cacheMiss) {
    return new Promise(function(resolve, reject) {
      var started = performance.now();
      function poll() {
        var content = currentPage();
        var shell = document.getElementById('history-shell');
        if (window.location.pathname === '/' + page && content && content.getAttribute('data-page') === page &&
            document.title === title + ' - OpenVibely' && shell &&
            shell.getAttribute('data-history-cache-miss') === String(cacheMiss)) {
          resolve();
          return;
        }
        if (performance.now() - started > 2500) {
          reject(new Error('timed out waiting for ' + page + '; path=' + window.location.pathname +
            '; title=' + document.title + '; content=' + (content && content.getAttribute('data-page')) +
            '; cacheMiss=' + (shell && shell.getAttribute('data-history-cache-miss'))));
          return;
        }
        setTimeout(poll, 10);
      }
      poll();
    });
  }
  function markFailure(error) {
    var result = currentPage() || document.body.appendChild(document.createElement('div'));
    result.setAttribute('data-test-result', 'fail');
    result.setAttribute('data-test-error', String(error && error.stack || error));
  }

  (async function() {
    if (!window.htmx || htmx.version !== '2.0.11') fail('expected real HTMX 2.0.11, got ' + (window.htmx && htmx.version));

    await window.openVibelyNavigate('/beta');
    await waitForPage('beta', 'Beta', false);
    if (!history.state || history.state.htmx !== true) fail('programmatic navigation did not create HTMX history state');
    var cache = JSON.parse(sessionStorage.getItem('htmx-history-cache') || '[]');
    if (!cache.some(function(item) { return item.url === '/alpha'; })) fail('HTMX did not cache the outgoing alpha page');

    history.back();
    await waitForPage('alpha', 'Alpha', false);
    history.forward();
    await waitForPage('beta', 'Beta', false);

    sessionStorage.removeItem('htmx-history-cache');
    history.back();
    await waitForPage('alpha', 'Alpha', true);

    history.forward();
    await waitForPage('beta', 'Beta', false);

    var result = currentPage();
    result.setAttribute('data-test-result', 'pass');
    result.setAttribute('data-htmx-version', htmx.version);
    result.setAttribute('data-final-title', document.title);
  })().catch(markFailure);
});
</script>`
	}

	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>` + html.EscapeString(title) + ` - OpenVibely</title>` +
		`<script src="/htmx-2.0.11.min.js"></script><script src="/static/page-navigation.js"></script>` + testScript + `</head><body>` +
		`<div id="history-shell" data-history-cache-miss="` + fmt.Sprintf("%t", cacheMiss) + `"><main id="main-content">` +
		historyFixtureFragment(title, page) + `</main></div></body></html>`
}

func historyFixtureFragment(title, page string) string {
	documentTitle := title + " - OpenVibely"
	return `<div id="history-page" data-page="` + html.EscapeString(page) + `">` +
		`<span hidden aria-hidden="true" data-openvibely-page-title="` + html.EscapeString(documentTitle) + `"></span>` +
		`<h1>` + html.EscapeString(title) + `</h1></div>`
}
