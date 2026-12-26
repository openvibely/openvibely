package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/testutil"
)

func TestMain(m *testing.M) {
	var batch, virtual testutil.ChromeBatch
	batchedVirtualPage = virtual.WithPage
	batchedFixturePage = batch.WithPage
	m.Run()
	if err := virtual.Close(); err != nil {
		panic(err)
	}
	if err := batch.Close(); err != nil {
		panic(err)
	}
}

func TestBrowserFunctional_BatchStorageIsolation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<title>ready</title>")
	}))
	defer server.Close()
	chrome := chatNavigationChromePath(t)
	for range 2 {
		runComposerFocusCDP(t, chrome, server.URL, "batch-storage", func(b *composerFocusCDP) {
			b.waitFor("fixture loaded", "document.title", "ready")
			if got := b.evaluate(`[document.cookie,localStorage.getItem("marker")].join("|")`); got != "|" {
				t.Fatalf("state leaked: %q", got)
			}
			b.evaluate(`document.cookie="key=value";localStorage.setItem("marker","set");"ok"`)
			b.waitFor("fixture state stored", `[document.cookie,localStorage.getItem("marker")].join("|")`, "key=value|set")
		})
	}
}

// A real-time early exit misses the first timer. Running past the original
// dump-dom budget also fails by allowing the second timer to overwrite it.
func TestBrowserFunctional_VirtualPageBudget(t *testing.T) {
	runReconnectChromeFixture(t, `<main id="reconnect-result"></main><script>
		const result = document.getElementById('reconnect-result')
		setTimeout(() => result.dataset.testResult = 'pass', 7500)
		setTimeout(() => result.dataset.testResult = 'fail', 8500)
	</script>`)
}
