package pages

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/web/static"
)

func logicAsset(t *testing.T, name string) string {
	t.Helper()
	asset := httptest.NewRecorder()
	static.Handler().ServeHTTP(asset, httptest.NewRequest(http.MethodGet, static.URL(name), nil))
	if asset.Code != http.StatusOK {
		t.Fatalf("%s returned %d", name, asset.Code)
	}
	return asset.Body.String()
}

// Isolate local declarations from their enclosing view without adding test globals
// to production. Use rendered templates or served assets so stale builds fail here.
func logicSection(t *testing.T, source, start, end string) string {
	t.Helper()
	_, tail, found := strings.Cut(source, start)
	body, _, closed := strings.Cut(tail, end)
	if !found || !closed {
		t.Fatalf("missing JavaScript section from %q to %q", start, end)
	}
	return start + body + "\n"
}

// Execute the shipped JavaScript and assertions in one fresh realm. CDP reports
// syntax errors and thrown assertions directly, without a DOM result sentinel.
func runBrowserLogic(t *testing.T, source, checks string) {
	t.Helper()
	runComposerFocusCDP(t, chatNavigationChromePath(t), "about:blank", "logic", func(b *composerFocusCDP) {
		if got := b.evaluateAwait("(async () => {\n" + source + "\n" + checks + "\nreturn 'passed';\n})()"); got != "passed" {
			t.Fatalf("logic checks returned %q", got)
		}
	})
}
