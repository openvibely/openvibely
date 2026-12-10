package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_RemoteProjectCopy(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	ctx := layout.WithRemoteServers(context.Background(), []layout.RemoteServer{{ID: "0123456789abcdef", Name: "Cloud"}})
	var content bytes.Buffer
	if err := RemoteProjectCopy("local-project").Render(ctx, &content); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/projects/local-project/remote-copy" {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				fmt.Fprint(w, `{"project_id":"r-0123456789abcdef-cloud-project"}`)
			} else {
				fmt.Fprint(w, `{"source":{"repo_url":"https://github.com/acme/project.git"},"servers":[{"id":"0123456789abcdef","name":"Cloud"}]}`)
			}
			return
		}
		fmt.Fprintf(w, `<!doctype html><html><head><link rel="stylesheet" href="%s"></head><body><form id="task-thread-form"><textarea>Keep my draft</textarea></form><script>document.getElementById('task-thread-form').addEventListener('remote-project-added',e=>window.selectedProject=e.detail.projectID)</script>%s</body></html>`, static.URL("app.css"), content.String())
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "remote-project-copy", func(browser *composerFocusCDP) {
		browser.waitFor("dialog ready", `String(!!document.querySelector('[data-copy-open]')?.onclick)`, "true")
		browser.click("[data-copy-open]")
		browser.waitFor("connected server without a project", `document.querySelector('[data-copy-server]').value`, "0123456789abcdef")
		browser.click("[data-copy-submit]")
		browser.waitFor("remote destination selected", `window.selectedProject||''`, "r-0123456789abcdef-cloud-project")
		browser.waitFor("draft retained", `document.querySelector('textarea').value`, "Keep my draft")
		browser.waitFor("dialog closed", `String(document.querySelector('dialog').open)`, "false")
	})
}
