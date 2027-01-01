package testutil

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TemplateChromePath checks the outer test even when a nested fixture requests
// Chrome. Check before skipping so coverage catches unclassified callers.
func TemplateChromePath(t *testing.T) string {
	t.Helper()
	name, _, _ := strings.Cut(t.Name(), "/")
	if !strings.HasPrefix(name, "TestBrowserFunctional_") && !strings.HasPrefix(name, "TestBrowserPerformance_") &&
		!strings.HasPrefix(name, "TestBrowserLogic_") && !strings.HasPrefix(name, "TestBrowserComponent_") {
		t.Fatalf("%s has no browser suite (see docs/ui-tests.md)", name)
	}
	if os.Getenv("OPENVIBELY_SKIP_BROWSER_TESTS") == "1" {
		t.Skip("browser tests run in an isolated CI step")
	}
	for _, candidate := range []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "google-chrome", "chromium", "chromium-browser"} {
		if resolved, err := exec.LookPath(candidate); err == nil {
			return resolved
		}
	}
	t.Skip("Chrome or Chromium is required for browser tests")
	return ""
}
