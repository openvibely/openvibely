package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_BreadcrumbUsesLiveWorkspace(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var markup bytes.Buffer
	for _, kind := range []string{"Task", "Automation", "Custom Page"} {
		id := strings.ReplaceAll(kind, " ", "")
		err := components.BreadcrumbSelector(models.BreadcrumbSelector{ID: id, Kind: kind, CurrentName: "Current", SearchURL: "/results?project_id=remote-owner&current_id=remote-task", CreateURL: "/new?project_id=remote-owner", CreateLabel: "Create"}).Render(context.Background(), &markup)
		if err != nil {
			t.Fatal(err)
		}
	}
	result := make(chan string, 1)
	runner := `<script>
window.addEventListener('DOMContentLoaded', async function() {
 function check(ok, message) { if (!ok) throw new Error(message); }
 async function waitFor(fn) { for (var i=0;i<200;i++) { if(fn()) return; await new Promise(r=>setTimeout(r,10)); } throw new Error('results timeout'); }
 try {
 var select=document.getElementById('project-selector');
 var grouped=false;
 window.openVibelyProjectTab=function(id){return id;};
 window.openVibelyProjectPage=function(id){return grouped&&(id==='remote-owner'||id==='local-owner')?'group':id;};
 for(var phase of ['initial','remote-owner','local-owner','all']) {
 grouped=phase!=='initial';
 var scope=phase==='initial'?'remote-owner':phase;
 select.value=scope;
 window.dispatchEvent(new CustomEvent('openvibely-project-catalog-updated'));
 for(var root of document.querySelectorAll('[data-breadcrumb-selector]')) {
 var expected=!grouped?'remote-owner':scope==='all'?'all':'group';
 var search=root.querySelector('[data-searchable-selector-search]');
 var results=root.querySelector('[data-searchable-selector-results]');
 results.innerHTML='';
 root.querySelector('[data-searchable-selector-trigger]').click();
 await waitFor(()=>results.querySelector('[data-scope]'));
 check(results.querySelector('[data-scope]').dataset.scope===expected,'wrong workspace: '+results.innerHTML);
 check(results.textContent.includes('Remote task'),'missing remote result');
 check(results.textContent.includes('Local task')===grouped,'wrong local membership');
 check(new URL(root.querySelector('a[data-searchable-selector-action]').href).searchParams.get('project_id')===expected,'wrong create scope');
 search.value='needle'; results.innerHTML=''; htmx.trigger(search,'search');
 await waitFor(()=>results.querySelector('[data-search="needle"]'));
 window.dispatchEvent(new CustomEvent('openvibely-workspace-scope-changed'));
 check(!root.querySelector('dialog').open,'old workspace menu remains open');
 }
 }
 await fetch('/report?result=pass');
 } catch(e) { await fetch('/report?result='+encodeURIComponent(e.stack||e)); }
});</script>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/report" {
			result <- r.URL.Query().Get("result")
			return
		}
		if r.URL.Path == "/results" {
			if r.URL.Query().Get("current_id") != "remote-task" {
				http.Error(w, "lost current id", 400)
				return
			}
			scope := r.URL.Query().Get("project_id")
			text := "Remote task"
			if scope == "group" || scope == "all" {
				text = "Local task Remote task"
			}
			fmt.Fprintf(w, `<div data-scope="%s" data-search="%s">%s</div>`, scope, r.URL.Query().Get("search"), text)
			return
		}
		fmt.Fprint(w, `<!doctype html><html><head><script src="`+static.URL("vendor/htmx.min.js")+`"></script></head><body><select id="project-selector"><option>remote-owner</option><option>local-owner</option><option>all</option></select>`+markup.String()+runner+`</body></html>`)
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", "--disable-background-timer-throttling", server.URL)
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	defer stopBrowserProcess(cmd)
	select {
	case got := <-result:
		if got != "pass" {
			t.Fatal(got)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("browser timeout")
	}
}
