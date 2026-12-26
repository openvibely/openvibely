package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_SplashAndDitherCompatibleThemeColors(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var rendered bytes.Buffer
	if err := layout.Base("Splash", nil, "").Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	html := rendered.String()
	start := strings.Index(html, `<div id="ov-splash"`)
	if start < 0 {
		t.Fatal("splash missing")
	}
	end := strings.Index(html[start:], `<script src=`)
	if end < 0 {
		t.Fatal("splash end missing")
	}
	splash := html[start : start+end]
	// Exercise the fallback CSS in a modern browser, without the headless startup skip.
	splash = strings.ReplaceAll(splash, "@supports (color: color-mix(in oklab, red, white))", "@supports (color: unsupported-color)")
	splash = strings.ReplaceAll(splash, "navigator.webdriver", "false")
	splash = strings.ReplaceAll(splash, "/HeadlessChrome/i.test(navigator.userAgent)", "false")
	source, err := os.ReadFile("../../assets/thread-empty-stage.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(source)
	colorStart := strings.Index(js, "  function dotColor(stage)")
	colorEnd := strings.Index(js[colorStart:], "\n  function dots(")
	colorJS := js[colorStart : colorStart+colorEnd]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/return" {
			fmt.Fprint(w, `<!doctype html><body><script>
				sessionStorage.clear();
				localStorage.clear();
				const testCase = location.search.slice(1);
				const key = 'openvibely.splash.closed';
				Date.now = () => 1800000000000;
				if (testCase === 'blocked') {
					Object.defineProperty(window, 'localStorage', {get() { throw new Error('blocked'); }});
				} else if (testCase !== 'cold') {
					localStorage.setItem(key, String(Date.now() - Number(testCase)));
				}
			</script>`+splash+`<script>
				window.result = testCase + ':' + (document.getElementById('ov-splash') ? 'shown' : 'skipped');
				if (testCase === 'cold') {
					dispatchEvent(new Event('pagehide'));
					window.result += ':' + localStorage.getItem(key);
					document.getElementById('ov-splash').remove();
					dispatchEvent(new Event('pagehide'));
					window.result += ':' + localStorage.getItem(key);
				}
			</script></body>`)
			return
		}
		if r.URL.Path == "/direct" {
			// Simulate a ready peer on the same origin, without a referrer or opener.
			fmt.Fprint(w, `<!doctype html><body><script>
				const peer = new BroadcastChannel('openvibely.splash');
				window.fades = 0;
				document.addEventListener('ov-splash-fading', () => window.fades++);
				peer.onmessage = e => {
					if (e.data === 'open?') {
						window.asked = !!document.getElementById('ov-splash');
						peer.postMessage('open');
					}
					if (e.data === 'open') window.answered = true;
				};
			</script>`+splash+`</body>`)
			return
		}
		fmt.Fprint(w, `<!doctype html><html data-theme="dark" style="--ov-primary-action-color:#7480ff;--shell-page:#15191e"><body><div id="desktop-login-transition"></div>`+splash+`<div id="stage"></div><canvas id="probe" width="1" height="1"></canvas><script>`+colorJS+`</script></body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "splash-compatible-colors", func(b *composerFocusCDP) {
		b.waitFor("splash ready", `String(!!document.querySelector('.ov-splash-wave'))`, "true")
		b.waitFor("visible fallback visor", `getComputedStyle(document.querySelector('.ov-splash-wave')).stroke`, "rgb(116, 128, 255)")
		b.waitFor("visible visor core", `getComputedStyle(document.querySelectorAll('.ov-splash-wave')[1]).stroke`, "rgb(232, 234, 255)")
		b.evaluate(`window.initialWave=document.querySelector('.ov-splash-wave').getAttribute('d');document.dispatchEvent(new Event('ov-desktop-revealed'));'start'`)
		b.waitFor("visor animates", `String(document.querySelector('.ov-splash-wave').getAttribute('d')!==window.initialWave)`, "true")
		b.waitFor("native dots use accent", `dotColor(document.getElementById('stage'))`, "rgb(116, 128, 255)")
		b.evaluate(`document.documentElement.style.setProperty('--ov-primary','#d06030');'theme'`)
		b.waitFor("imported theme visor updates", `getComputedStyle(document.querySelector('.ov-splash-wave')).stroke`, "rgb(208, 96, 48)")
		b.waitFor("canvas accepts imported accent", `(function(){var c=document.getElementById('probe').getContext('2d');c.fillStyle=dotColor(document.getElementById('stage'));c.fillRect(0,0,1,1);return Array.from(c.getImageData(0,0,1,1).data).join(',');})()`, "208,96,48,255")

		// A link opened without an opener gets a fresh sessionStorage namespace.
		// Exercise a same-origin referrer with no previous splash flag.
		b.evaluate(`sessionStorage.removeItem('openvibely.splash');
			var frame = document.createElement('iframe');
			frame.onload = function() {
				window.linkSplash = frame.contentDocument.getElementById('ov-splash') ? 'shown' : 'skipped';
			};
			frame.src = '/chat';
			document.body.appendChild(frame);
			'linked'`)
		b.waitFor("in-app link skips repeated splash", "String(window.linkSplash)", "skipped")
	})
	runComposerFocusCDP(t, chrome, server.URL+"/return?cold", "splash-return", func(b *composerFocusCDP) {
		b.waitFor("only a ready page records its exit", "String(window.result)", "cold:shown:null:1800000000000")
		for _, tc := range []struct{ age, want string }{
			{"59999", "skipped"}, {"60000", "shown"}, {"-1", "shown"}, {"invalid", "shown"}, {"blocked", "shown"},
		} {
			b.call("Page.navigate", map[string]any{"url": server.URL + "/return?" + tc.age}, nil)
			b.waitFor("splash after "+tc.age, "String(window.result)", tc.age+":"+tc.want)
		}
	})
	runComposerFocusCDP(t, chrome, server.URL+"/direct", "splash-open-peer", func(b *composerFocusCDP) {
		b.waitFor("direct link consults an active tab", "String(window.asked)", "true")
		b.waitFor("peer skips the repeat animation", "String(!document.getElementById('ov-splash') && window.fades === 1)", "true")
		b.evaluate("peer.postMessage('open?'); 'ask'")
		b.waitFor("loaded tab can answer the next one", "String(window.answered)", "true")
	})
}
