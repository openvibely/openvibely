package components

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_TaskEarlierPagesStayInTheirPane(t *testing.T) {
	chrome := testChromePath(t)
	tasks := map[string]*models.Task{"left": {ID: "left", ProjectID: "project-left"}, "right": {ID: "right", ProjectID: "project-right"}}
	renderPage := func(ctx context.Context, task *models.Task, cursor string, more bool) string {
		t.Helper()
		var out bytes.Buffer
		execs := []models.Execution{{ID: task.ID + "-" + cursor, TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Question " + cursor, Output: "Answer " + cursor}}
		if err := TaskThreadEarlierMessages(task, execs, nil, more, 1).Render(ctx, &out); err != nil {
			t.Error(err)
		}
		return out.String()
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if strings.HasPrefix(r.URL.Path, "/tasks/") {
			id := strings.Split(r.URL.Path, "/")[2]
			task := tasks[id]
			if task == nil || r.Header.Get("X-Task-Pane") != "1" {
				http.Error(w, "missing pane source", 400)
				return
			}
			cursor := "older"
			more := true
			if r.URL.Query().Get("before") == id+"-older" {
				cursor = "oldest"
				more = false
			}
			fmt.Fprint(w, renderPage(WithTaskPane(r.Context()), task, cursor, more))
			return
		}
		fmt.Fprint(w, `<!doctype html><html><body data-test-result="pending"><script src="/static/vendor/htmx.min.js"></script>`)
		for _, id := range []string{"left", "right"} {
			ctx := WithTaskPane(context.Background())
			fmt.Fprintf(w, `<section data-pane="%s" hx-headers='{"X-Task-Pane":"1"}'><div id="%s">%s</div></section>`, id, TaskPaneDOMID(ctx, id, "task-thread-messages"), renderPage(ctx, tasks[id], "latest", true))
		}
		fmt.Fprint(w, `<script>
window.addEventListener('load',async()=>{
 try {
  const panes=[...document.querySelectorAll('[data-pane]')];
  async function page(pane, manual=false) {
   const loader=pane.querySelector('[data-earlier-loader]');
   if(!loader) throw Error('missing loader');
   const done=new Promise((resolve,reject)=>{
    const timer=setTimeout(()=>reject(Error('paging timed out: '+pane.dataset.pane)),3000);
    pane.addEventListener('htmx:afterSettle',()=>{clearTimeout(timer);resolve();},{once:true});
   });
   if(manual) htmx.ajax('GET',loader.getAttribute('hx-get'),{source:loader,target:loader,swap:'outerHTML'});
   else htmx.trigger(loader,'ov:load-earlier');
   await done;
  }
  function verify() {
   const ids=[...document.querySelectorAll('[id]')].map(n=>n.id);
   if(new Set(ids).size!==ids.length)throw Error('duplicate IDs after paging');
   for(const pane of panes)for(const row of pane.querySelectorAll('[data-execution-pair]')) {
    if(!row.dataset.execId.startsWith(pane.dataset.pane+'-'))throw Error('message inserted into neighboring task');
   }
  }
  await Promise.all(panes.map(p=>page(p)));
  verify();
  // Keep the first pane mounted but hidden: its loader must not catch the second request.
  panes[0].hidden=true;
  await page(panes[1]);verify();
  if(!panes[1].querySelector('[data-exec-id="right-oldest"]'))throw Error('right oldest message missing');
  if(!panes[0].querySelector('[data-earlier-loader]'))throw Error('neighbor loader replaced');
  panes[0].hidden=false;
  await page(panes[0],true);verify();
  if(document.querySelector('[data-earlier-loader]'))throw Error('final page retained a loader');
  for(const pane of panes)if(pane.querySelectorAll('[data-execution-pair]').length!==3)throw Error('lost or duplicated messages');
  document.body.dataset.testResult='pass';
 } catch(e) {document.body.dataset.testResult='fail';document.body.dataset.testError=String(e);}
});</script></body></html>`)
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL, "task earlier panes", 1200, 800, 20*time.Second)
}

func TestTaskEarlierMessagesKeepPaneTargets(t *testing.T) {
	for _, pane := range []bool{false, true} {
		ctx := context.Background()
		if pane {
			ctx = WithTaskPane(ctx)
		}
		task := &models.Task{ID: "task-one", ProjectID: "project-one"}
		execs := []models.Execution{{ID: "running-one", TaskID: task.ID, Status: models.ExecRunning}}
		var out bytes.Buffer
		if err := TaskThreadEarlierMessages(task, execs, nil, true, 20).Render(ctx, &out); err != nil {
			t.Fatal(err)
		}
		messages := TaskPaneDOMID(ctx, task.ID, "task-thread-messages")
		view := TaskPaneDOMID(ctx, task.ID, "task-thread-view")
		for _, expected := range []string{`hx-target="#` + messages + `-earlier-loader"`, `data-container-id="` + messages + `"`, `data-messages-container="` + messages + `"`, `data-pause-polling-target="` + view + `"`} {
			if !strings.Contains(out.String(), expected) {
				t.Errorf("pane=%v missing %s", pane, expected)
			}
		}
	}
}
