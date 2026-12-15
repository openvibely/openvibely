package components

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_TaskNavigationFailure(t *testing.T) {
	chrome := testChromePath(t)
	const local = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const remote = "r-1234567890abcdef-cccccccccccccccccccccccccccccccc"
	const offline = "r-1234567890abcdef-dddddddddddddddddddddddddddddddd"
	var panel, rows, waiting bytes.Buffer
	ctx := context.Background()
	if err := layout.TaskListHeaderControls("project").Render(ctx, &panel); err != nil {
		t.Fatal(err)
	}
	if err := layout.TaskListPanel("project").Render(ctx, &panel); err != nil {
		t.Fatal(err)
	}
	tasks := []models.Task{
		{ID: local, Title: "B <example>"},
		{ID: remote, Title: "Remote"},
		{ID: offline, Title: "Offline"},
	}
	if err := layout.TaskListPanelContent("project", []layout.TaskListGroup{{Label: "Active", Tasks: tasks}}).Render(ctx, &rows); err != nil {
		t.Fatal(err)
	}
	if err := layout.ServerWaitingContent("Oldmac").Render(ctx, &waiting); err != nil {
		t.Fatal(err)
	}
	var localAttempts, remoteAttempts, offlineAttempts atomic.Int32
	var recovered atomic.Bool
	retryStarted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/static/vendor/htmx.min.js", "/static/thread-navigation.js", "/static/page-navigation.js":
			static.ServeAsset(w, r)
		case "/analytics":
			if r.URL.Query().Get("project_id") != "project" {
				t.Error("lost analytics project")
			}
			if !recovered.Load() {
				panic(http.ErrAbortHandler)
			}
			fmt.Fprint(w, `<div id="analytics">Analytics</div>`)
		case "/disconnect":
			recovered.Store(false)
		case "/slow-script.js":
			// Let sidebar timers run while the parser is still blocking DOMContentLoaded.
			w.Header().Set("Content-Type", "application/javascript")
			time.Sleep(150 * time.Millisecond)
		case "/tasks/sidebar":
			w.Write(rows.Bytes())
		case "/tasks/" + local:
			if r.URL.Query().Get("from") != "tasks" {
				t.Error("lost task query")
			}
			switch localAttempts.Add(1) {
			case 1:
				w.Header().Set("X-OpenVibely-Permission-Denied", "true")
				w.Header().Set("HX-Reswap", "none")
				http.Error(w, "raw server error", http.StatusForbidden)
				return
			case 2, 4:
				http.Error(w, "raw server error", 503)
				return
			}
			fmt.Fprint(w, `<div id="task-thread-view" data-task-id="`+local+`">Loaded B</div>`)
		case "/retry-started":
			select {
			case <-retryStarted:
			case <-r.Context().Done():
			}
		case "/recover":
			recovered.Store(true)
		case "/tasks/" + remote:
			switch remoteAttempts.Add(1) {
			case 1:
				http.Error(w, "raw server error", http.StatusNotFound)
			case 2:
				http.Error(w, "unavailable", 502)
			case 3:
				close(retryStarted)
				select {
				case <-r.Context().Done():
				case <-time.After(4 * time.Second):
					fmt.Fprint(w, `<div id="late">Late</div>`)
				}
			default:
				// Chrome can transparently repeat a dropped GET on a new connection.
				if !recovered.Load() {
					panic(http.ErrAbortHandler)
				}
				fmt.Fprint(w, `<div id="remote-loaded">Remote</div>`)
			}
		case "/tasks/" + offline:
			if offlineAttempts.Add(1) == 1 {
				w.Write(waiting.Bytes())
				return
			}
			fmt.Fprint(w, `<div id="connected">Connected</div>`)
		case "/tasks/a":
			fmt.Fprintf(w, `<!doctype html><body data-test-result="pending"><script src="/static/vendor/htmx.min.js"></script><script src="/static/page-navigation.js"></script><script src="/static/thread-navigation.js"></script>%s<script src="/slow-script.js"></script><a data-nav-base="/analytics" href="/analytics?project_id=project" hx-get="/analytics?project_id=project" hx-target="#main-content" hx-push-url="true"><span class="sidebar-text">Analytics</span></a><main id="main-content" hx-history-elt><div id="old" data-task-server-switch>Task A</div></main><script>
window.addEventListener('load',async()=>{try{
 const wait=async(fn,label)=>{for(let i=0;i<150;i++){if(fn())return;await new Promise(r=>setTimeout(r,20))}throw Error(label)};
 const q=s=>document.querySelector(s),row=i=>document.querySelectorAll('[data-task-list-row]')[i],selected=i=>row(i).matches('[aria-current=page]');
 // An earlier swap can clear the settling class before the new button is wired.
 const wired=new WeakSet();document.addEventListener('htmx:afterProcessNode',e=>wired.add(e.detail.elt));
 const retry=()=>{const button=q('[data-page-load-error] button');return wired.has(button)&&button};
 await wait(()=>row(2)&&!q('.htmx-settling'),'sidebar');
 for(const [index,status,message] of [[0,403,'You don’t have permission to view this task.'],[1,404,'This task could not be found. It may have been deleted or moved.']]){
  row(index).click();
  await wait(()=>q('[data-page-load-error]')?.textContent.includes('HTTP '+status),'missing error '+status);
  const panel=q('[data-page-load-error]');
  if(q('#old')||!selected(index)||location.href!==row(index).href||panel.querySelector('button')||!panel.textContent.includes(message)||panel.textContent.includes('raw server error'))throw Error('wrong destination or content for '+status);
 }
 row(0).click();
 await wait(retry,'missing local error');
 if(!q('main').textContent.includes('The task is temporarily unavailable. Try again in a moment.'))throw Error('missing temporary error message');
 if(!selected(0)||q('#old')||!q('main').textContent.includes('B <example>')||q('main').textContent.includes('raw server error')||location.pathname!==row(0).pathname)throw Error('wrong local selection, title or page');
 const depth=history.length;retry().click();await wait(()=>q('#task-thread-view'),'retry failed');
 if(history.length!==depth||!selected(0))throw Error('retry changed history or selection');
 row(1).click();await wait(retry,'remote error');if(!selected(1))throw Error('remote selection');
 retry().click();await fetch('/retry-started');row(2).click();await wait(()=>q('[data-server-waiting]'),'missing waiting page');
 if(!selected(2)||retry())throw Error('retry displaced offline task');
 window.dispatchEvent(new Event('openvibely-servers-changed'));await wait(()=>q('#connected'),'automatic reconnect');
 row(0).click();await wait(retry,'cached task failure');if(q('#task-thread-view')||!selected(0))throw Error('stale cached task');
 retry().click();await wait(()=>q('#task-thread-view')&&!q('.htmx-settling'),'local conversation');
 const localURL=location.href, beforeDrop=history.length;
 row(1).click();await wait(()=>retry()&&selected(1)&&!q('main').hasAttribute('data-page-loading')&&q('main').textContent.includes('Couldn’t connect. Check your connection and try again.'),'network failure');
 if(location.href!==row(1).href||history.length!==beforeDrop+1)throw Error('network error missing history entry');
 const failedButton=retry();failedButton.click();await wait(()=>retry()&&retry()!==failedButton&&!retry().disabled&&!q('main').hasAttribute('data-page-loading'),'repeated network error');
 if(history.length!==beforeDrop+1)throw Error('failed retry added history');
 await fetch('/recover');retry().click();await wait(()=>q('#remote-loaded'),'network retry');
 if(location.href!==row(1).href||!selected(1)||history.length!==beforeDrop+1)throw Error('network retry lost destination or added history');
 history.back();await wait(()=>location.href===localURL&&selected(0)&&q('#task-thread-view'),'Back did not restore local conversation');
 history.forward();await wait(()=>location.href===row(1).href&&selected(1)&&q('#remote-loaded'),'Forward did not restore recovered task');
 await fetch('/disconnect');const analytics=q('[data-nav-base="/analytics"]');analytics.click();
 await wait(retry,'missing analytics connection error');
 if(location.href!==analytics.href||q('#remote-loaded')||!q('main').textContent.includes('Couldn’t load “Analytics”')||retry().title!=='Retry loading this page')throw Error('wrong analytics failure destination');
 await fetch('/recover');retry().click();await wait(()=>q('#analytics'),'analytics retry failed');
 document.body.dataset.testResult='pass';
}catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack}});
</script>`, panel.String())
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL+"/tasks/a", "task navigation errors", 1200, 900, 15*time.Second)
}

func TestBrowserFunctional_ReconnectRespectsTaskNavigation(t *testing.T) {
	chrome := testChromePath(t)
	for _, kind := range []string{"server", "repository", "failedSettings"} {
		t.Run(kind, func(t *testing.T) {
			waiting := layout.ServerWaitingContent("Oldmac")
			if kind == "repository" {
				waiting = layout.RepositoryWaitingContent()
			}
			var panel bytes.Buffer
			if err := waiting.Render(context.Background(), &panel); err != nil {
				t.Fatal(err)
			}
			var reloads, settingsRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/static/vendor/htmx.min.js", "/static/page-navigation.js":
					static.ServeAsset(w, r)
				case "/servers":
					if settingsRequests.Add(1) == 1 {
						http.Error(w, "raw server error", http.StatusServiceUnavailable)
						return
					}
					fmt.Fprint(w, `<div id="settings">Servers settings</div>`)
				case "/tasks/b":
					fmt.Fprint(w, `<div id="chosen">Task B</div>`)
				case "/tasks/a":
					if r.Header.Get("HX-Request") == "true" {
						reloads.Add(1)
						fmt.Fprint(w, `<div id="reconnected">Task A</div>`)
						return
					}
					fmt.Fprintf(w, `<!doctype html><body data-test-result="pending">
<script src="/static/vendor/htmx.min.js"></script><script src="/static/page-navigation.js"></script>
<a id="other" hx-get="/tasks/b" hx-target="#main-content" hx-push-url="true">Task B</a>
<main id="main-content" hx-history-elt>%s</main>
<script>
window.addEventListener('load',()=>{
 if(%t){
  document.addEventListener('htmx:afterSettle',()=>{
   const panel=document.querySelector('[data-page-load-error]');
   if(panel && location.pathname==='/servers' && !document.querySelector('[data-server-waiting]') && panel.textContent.includes('Servers settings') && panel.textContent.includes('HTTP 503') && panel.querySelector('button')){
    window.dispatchEvent(new Event('openvibely-servers-changed'));
    panel.querySelector('button').click();
    return;
   }
   document.body.dataset.testResult=document.querySelector('#settings') && location.pathname==='/servers'?'pass':'fail';
  });
  document.querySelector('[data-server-waiting] a').click();
  if(!document.querySelector('main[data-page-loading]')){document.body.dataset.testError='Missing loading indicator';document.body.dataset.testResult='fail';return;}
  window.dispatchEvent(new Event('openvibely-servers-changed'));
  return;
 }
 document.addEventListener('htmx:afterSwap',()=>{
  const ok=document.getElementById('chosen') && location.pathname==='/tasks/b';
  if(!ok)document.body.dataset.testError='Reconnection displaced Task B: '+location.pathname;
  document.body.dataset.testResult=ok?'pass':'fail';
 });
 document.getElementById('other').click();
 // Deliver the reconnect before the asynchronous Task B response can swap.
 window.dispatchEvent(new Event('openvibely-servers-changed'));
});
</script>`, panel.String(), kind == "failedSettings")
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			runHeadlessChromeCDPFixture(t, chrome, server.URL+"/tasks/a", "reconnect during navigation", 1200, 900, 10*time.Second)
			if reloads.Load() != 0 {
				t.Error("reconnection requested the outgoing page")
			}
		})
	}
}
