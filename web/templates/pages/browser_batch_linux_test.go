package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/testutil"
)

func TestMain(m *testing.M) {
	var batch testutil.ChromeBatch
	batchedFixturePage = batch.WithPage
	m.Run()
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
