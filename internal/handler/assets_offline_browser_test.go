package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/auth"
)

// With every non-local host unresolvable, the app shell and login page must still load
// their framework styles and scripts, and must not request anything off the server.
func TestBrowserFunctional_AppAndLoginPagesLoadWithoutExternalNetworkInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping browser regression in short mode")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome/Chromium executable not found")
	}
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Offline Assets").Build()

	probe := `<script>window.addEventListener('load', async function() {
	  var problems = [];
	  var isLogin = location.pathname === '/probe/login';
	  if (!isLogin) {
	    if (!window.htmx) problems.push('htmx missing');
	  }
	  if (location.pathname === '/probe/chat') {
	    try { await window.ensureConversationRenderer(); }
	    catch (err) { problems.push(String(err)); }
	    if (!window.marked) problems.push('marked missing');
	    if (window.hljs) problems.push('highlight.js loaded for prose');
	    try { await window.ensureFileHighlighting(); }
	    catch (err) { problems.push(String(err)); }
	    if (!window.hljs) problems.push('highlight.js missing');
	    try {
	      var rendered = document.createElement('div');
	      rendered.innerHTML = window.renderChatMarkdown('**offline** <aside>literal</aside>');
	      if (rendered.querySelector('strong')?.textContent !== 'offline' || rendered.querySelector('aside') || !rendered.textContent.includes('<aside>literal</aside>')) problems.push('incorrect Markdown or raw HTML rendering');
	    } catch (err) { problems.push(String(err)); }
	  }
	  var button = document.createElement('button');
	  button.className = 'btn btn-primary';
	  button.textContent = 'Offline';
	  document.body.appendChild(button);
	  button.focus({preventScroll:true});
	  if (document.activeElement !== button || !button.offsetHeight || !button.offsetWidth) problems.push('button unusable');
	  // Compare the styled probe to the same control without the framework classes.
	  var padding = getComputedStyle(button).paddingInlineStart;
	  button.className = '';
	  if (padding === getComputedStyle(button).paddingInlineStart) problems.push('button styles missing');
	  // The theme can also paint body, so removing its utility class need not change its color.
	  var surface = document.createElement('div');
	  document.body.appendChild(surface);
	  var unstyled = getComputedStyle(surface).backgroundColor;
	  surface.className = 'bg-base-200';
	  if (getComputedStyle(surface).backgroundColor === unstyled || getComputedStyle(document.body).backgroundColor === unstyled) problems.push('Tailwind background missing');
	  performance.getEntriesByType('resource').forEach(function(entry) {
	    if (entry.name.indexOf(location.origin + '/') !== 0 && entry.name.indexOf('wails:') !== 0) problems.push('external request ' + entry.name);
	  });
	  fetch('/offline-result?page=' + encodeURIComponent(location.pathname) + '&status=' + (problems.length ? 'fail' : 'pass') + '&detail=' + encodeURIComponent(problems.join('; ')));
	});</script>`

	pagesUnderTest := map[string]string{
		"/probe/chat":  "/chat?project_id=" + project.ID,
		"/probe/tasks": "/tasks?project_id=" + project.ID,
		"/probe/login": "/login",
	}
	results := make(chan string, len(pagesUnderTest))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/offline-result" {
			q := r.URL.Query()
			results <- q.Get("page") + " " + q.Get("status") + " " + q.Get("detail")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if target, ok := pagesUnderTest[r.URL.Path]; ok {
			rec := httptest.NewRecorder()
			if target == "/login" {
				// The login page only renders when local auth is on; static assets stay public.
				tc.handler.SetAuthMode(auth.AuthModeLocal)
				tc.echo.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
				tc.handler.SetAuthMode(auth.AuthModeDisabled)
			} else {
				tc.echo.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, strings.Replace(rec.Body.String(), "</body>", probe+"</body>", 1))
			return
		}
		// The live-update stream never completes, which would hold the page's network open.
		if strings.HasPrefix(r.URL.Path, "/events") {
			http.NotFound(w, r)
			return
		}
		tc.echo.ServeHTTP(w, r)
	}))
	defer server.Close()

	for probePath := range pagesUnderTest {
		cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage",
			"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE localhost , EXCLUDE 127.0.0.1",
			server.URL+probePath)
		if err := startHandlerBrowserProcess(t, cmd); err != nil {
			t.Fatalf("start Chrome: %v", err)
		}
		select {
		case got := <-results:
			if !strings.HasPrefix(got, probePath+" pass") {
				t.Errorf("offline load failed: %s", got)
			}
		case <-time.After(30 * time.Second):
			t.Errorf("%s did not finish loading without external network", probePath)
		}
		stopHandlerBrowserProcess(t, cmd)
	}
}
