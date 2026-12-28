package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_RepositorySync(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := &models.Project{ID: "p", Name: "Example", RepoPath: "/tmp/example", IsDefault: true}
	saved := make(chan url.Values, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/projects/p":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			saved <- r.PostForm
			w.Header().Set("HX-Refresh", "true")
		case "/projects/p/repository-sync":
			w.Header().Set("Content-Type", "application/json")
			if r.FormValue("sync_fingerprint") != project.RepositorySyncFingerprint() {
				t.Errorf("%s did not use the dialog fingerprint", r.Method)
			}
			if r.Method == "POST" {
				if r.FormValue("sync_mode") != "ff" || r.FormValue("sync_branch") != "release" {
					t.Error("unexpected sync selection")
				}
				fmt.Fprint(w, `{"last_sync":172800}`)
				return
			}
			fmt.Fprint(w, `{"settings":{"mode":"ff","remote":"origin","branch":"main","trigger":"manual"},"branches":["main","release"],"remotes":["origin"]}`)
		case "/":
			fmt.Fprintf(w, `<!doctype html><html><head><link rel="stylesheet" href="%s"></head><body>`, static.URL("app.css"))
			if err := layout.ConfirmationDialog().Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			if err := EditProjectDialog(project, nil, true, 4, models.ProjectRepoPathHealth{}, true, false).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, "</body></html>")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "repository-sync", func(b *composerFocusCDP) {
		b.waitFor("dialog ready", `String(document.readyState==='complete' && document.getElementById('edit_project_modal').open)`, "true")
		b.evaluate(`document.querySelector('#edit-project-sync-tab').click();'ok'`)
		b.waitFor("sync ready", `String(!document.querySelector('[data-sync-controls]').hidden)`, "true")
		require.Equal(t, "Manual only", b.evaluate(`document.querySelector('[data-detail-property=trigger] [data-property-label]').textContent`))
		require.Equal(t, "release", b.evaluate(`document.querySelector('[data-detail-property=branch]').click();document.querySelector('#project-sync-picker [data-value=release]').click();document.querySelector('[data-detail-property=branch]').dataset.value`))
		b.evaluate(`document.querySelector('[data-sync-run]').click();'ok'`)
		b.waitFor("sync timestamp", `String(document.querySelector('[data-sync-last]').textContent.startsWith('Last synced'))`, "true")
		require.Equal(t, "true", b.evaluate(`document.querySelector('[data-detail-property=mode]').click();document.querySelector('#project-sync-picker [data-value=mirror]').click();document.querySelector('[data-sync-run]').click();String(!document.querySelector('[data-sync-warning]').hidden && document.getElementById('app_confirm_modal').open)`))
		b.evaluate(`document.getElementById('app_confirm_modal').close();'ok'`)
		b.waitFor("cancel mirror", `String(!document.querySelector('[data-sync-run]').disabled)`, "true")
		b.evaluate(`document.querySelector('[data-detail-property=trigger]').click();document.querySelector('#project-sync-picker [data-value=before_task]').click();document.querySelector('#edit-project-save-button').click();'ok'`)
		b.waitFor("confirm automatic reset", `String(document.getElementById('app_confirm_modal').open)`, "true")
		loads := b.loads
		b.evaluate(`document.getElementById('app_confirm_modal').close('confirm');'ok'`)
		select {
		case form := <-saved:
			require.Equal(t, "1", form.Get("confirm_mirror"))
			require.Equal(t, "mirror", form.Get("sync_mode"))
			require.Equal(t, "before_task", form.Get("sync_trigger"))
			require.Equal(t, "release", form.Get("sync_branch"))
		case <-time.After(5 * time.Second):
			t.Fatal("missing settings update")
		}
		// Saving reloads the page. Keep the browser alive until its response is
		// fully loaded so teardown cannot interrupt the fixture server rendering it.
		b.waitForPageLoad(loads)
	})
}
