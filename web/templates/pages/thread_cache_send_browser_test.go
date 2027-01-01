package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

var sharedThreadPage func(*testing.T, string, string, func(*composerFocusCDP))

func threadChromeCommand(chrome string) *exec.Cmd {
	return exec.Command(chrome, "--headless=new", "--disable-backgrounding-occluded-windows", "--no-sandbox", "--disable-gpu", "--disable-background-timer-throttling", "--no-first-run")
}

// Use real HTMX requests and page swaps, with small deterministic thread shells.
func runThreadSendNavigation(t *testing.T, script string) {
	t.Helper()
	chrome := chatNavigationChromePath(t)
	controller := renderBrowserComponent(t, components.ThreadControllerScript())
	result := make(chan string, 1)
	var revision atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/poster":
			w.Header().Set("Cache-Control", "private, max-age=3600")
			serveTestPoster(w)
			return
		case "/result":
			result <- r.URL.Query().Get("status")
			return
		case "/release":
			close(release)
			return
		case "/events/running-executions":
			fmt.Fprint(w, "[]")
			return
		case "/tasks/a/thread":
			if r.Method != "POST" || r.URL.Query().Get("project_id") != "p" {
				http.Error(w, "bad send", 400)
				return
			}
			if r.FormValue("message") == "hold" {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				case <-time.After(5 * time.Second):
					http.Error(w, "timeout", 500)
					return
				}
			}
			fmt.Fprint(w, `<p id="sent">Accepted</p><button id="task-thread-form-primary-action" hx-swap-oob="true">Stop A</button>`)
			return
		case "/settings/save":
			w.WriteHeader(204)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/tasks/") {
			http.NotFound(w, r)
			return
		}
		task := strings.TrimPrefix(r.URL.Path, "/tasks/")
		status := "completed"
		if task == "c" {
			status = "running"
		}
		fragment := fmt.Sprintf(`<div id="task-thread-view" data-task-thread-view data-project-id="p" data-task-id="%s" data-task-status="%s" data-version="%d"><div id="task-thread-messages" data-chat-transcript><div data-execution-pair data-exec-id="run-%s">Task %s</div></div><form id="task-thread-form" hx-post="/tasks/%s/thread?project_id=p" hx-target="#task-thread-messages" hx-swap="beforeend"><input name="message" value="send"><button id="task-thread-form-primary-action">Send</button></form></div>`, task, status, revision.Add(1), task, task, task)
		w.Header().Set("Content-Type", "text/html")
		if r.Header.Get("HX-Request") == "true" {
			if task == "slow" && r.Header.Get("X-OpenVibely-Thread-Refresh") == "true" {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			if task == "b" || task == "a" {
				time.Sleep(120 * time.Millisecond)
			}
			fmt.Fprint(w, fragment)
			return
		}
		fmt.Fprintf(w, `<!doctype html><script src="/static/vendor/htmx.min.js"></script><script src="/static/thread-snapshots.js"></script><script src="/static/thread-navigation.js"></script><script src="/static/page-navigation.js"></script><main id="main-content" hx-history-elt>%s</main>%s
<script>window.addEventListener('DOMContentLoaded',async()=>{
 const cache=openVibelyThreadCache, pages=cache.pages, root=()=>document.getElementById('task-thread-view');
 const nav=id=>openVibelyNavigate('/tasks/'+id);
 const assert=(ok,msg)=>{if(!ok)throw Error(msg)};
 const report=status=>fetch('/result?status='+encodeURIComponent(status));
 function send(value='send') {
  const form=document.getElementById('task-thread-form');form.elements.message.value=value;
  return new Promise((resolve,reject)=>{
   form.addEventListener('htmx:afterRequest',e=>e.detail.successful?resolve():reject(Error('send failed')),{once:true});
   form.requestSubmit();
  });
 }
 try { %s } catch(e){await report(String(e)+' '+e.stack)}
});</script>`, fragment, controller, script)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wait := func(diagnostic func() string) {
		t.Helper()
		select {
		case status := <-result:
			if !strings.HasPrefix(status, "pass") {
				t.Fatal(status)
			}
			t.Log(status)
		case <-ctx.Done():
			t.Fatal("timeout: " + diagnostic())
		}
	}
	if sharedThreadPage != nil && !strings.HasPrefix(t.Name(), "TestBrowserPerformance_") {
		sharedThreadPage(t, chrome, server.URL+"/tasks/a", func(b *composerFocusCDP) {
			wait(b.eventDiagnostic)
		})
		return
	}
	// Keep the dedicated launch for performance measurements and native builds.
	cmd := exec.CommandContext(ctx, chrome, "--headless=new", "--user-data-dir="+t.TempDir(), "--disable-backgrounding-occluded-windows", "--no-sandbox", "--disable-gpu", "--disable-background-timer-throttling", "--no-first-run", server.URL+"/tasks/a")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	defer stopBrowserProcess(cmd)
	wait(stderr.String)
}

func TestBrowserFunctional_ThreadSendInvalidation(t *testing.T) {
	runThreadSendNavigation(t, `
 root().querySelector('[data-execution-pair]').innerHTML='<div class="chat-bubble-user-msg"><div class="whitespace-pre-wrap">Ask <span data-user-mention="u1">alice</span></div></div>';
 await nav('b'); await nav('c');
 const stream={addEventListener(){}, close(){this.closed=true}};
 window.openVibelyLive={execution:()=>stream};
 const view=cache.execution('run-c','p','',root());view.close();
 const run=[...cache.runs.values()][0];
 await nav('a');
 const a=pages.get('/tasks/a'), b=pages.get('/tasks/b'), c=pages.get('/tasks/c');
 assert(a&&b&&c,'cache warmup');
 assert(a.html.includes('data-user-mention="u1"'),'cached user badge lost');
 pages.set('/tasks/a?tab=changes',a);
 const foreign={...a,threadKey:cache.threadKey('q','a')};
 pages.set('/tasks/a?project_id=q',foreign);
 const sent=send('hold');
 assert(!pages.has('/tasks/a')&&!pages.has('/tasks/a?tab=changes'),'A tabs survived send');
 assert(pages.get('/tasks/b')===b && pages.get('/tasks/c')===c && pages.get('/tasks/a?project_id=q')===foreign,'wrong scope at send');
 const switched=nav('b');
 assert(root().dataset.taskId==='b'&&!pages.has('/tasks/a'),'stale A saved or B preview missed');
 const cachedVersion=root().dataset.version;
 // Simulate another writer populating a stale A entry during the request.
 pages.set('/tasks/a',a);
 await fetch('/release');await sent;
 assert(!pages.has('/tasks/a')&&pages.get('/tasks/b')===b&&pages.get('/tasks/c')===c&&pages.get('/tasks/a?project_id=q')===foreign,'late response invalidated wrong pages '+JSON.stringify([...pages.keys()]));
 assert(document.getElementById('task-thread-form-primary-action').textContent==='Send','A response changed B composer');
 await switched;
 assert(root().dataset.taskId==='b'&&root().dataset.version!==cachedVersion&&!document.querySelector('#sent'),'B refresh lost or A response leaked');
 assert(cache.runs.get(run.key)===run&&run.stream===stream&&!stream.closed,'stream lost');
 stream.offset=4;stream.onmessage({data:'live'});assert(run.output==='live','stream no longer receives bytes');
 const returning=nav('a');assert(root().dataset.taskId==='b','stale A preview restored');await returning;
 await nav('b');const refresh=nav('a');
 assert(root().dataset.taskId==='a','missing A preview');
 await send();await refresh;
 assert(document.querySelector('#sent')&&location.pathname==='/tasks/a','same-thread GET overwrote send');
 await htmx.ajax('POST','/settings/save',{source:document.body,target:'body',swap:'none'});
 assert(!pages.size&&cache.runs.get(run.key)===run&&!stream.closed,'global invalidation');
 pages.set('/tasks/b',b);
 htmx.trigger(root(),'htmx:beforeRequest',{xhr:{},requestConfig:{verb:'post',path:'/unknown'}});
 assert(!pages.size,'unknown mutation did not clear pages');
 await report('pass');`)
}

func TestBrowserPerformance_ThreadPreviewAfterSend(t *testing.T) {
	runThreadSendNavigation(t, `
 await nav('b');await nav('c');for(let i=0;i<17;i++)await nav('extra-'+i);await nav('a');
 assert(pages.size===20,'expected 20 cached threads');
 await send();assert(document.querySelector('#sent'),'send did not complete');
 const retained=pages.size;
 let hits=0;
 document.addEventListener('htmx:beforeSwap',e=>{if(e.detail._ovCachedPreview)hits++});
 const start=performance.now();const refresh=nav('b');
 const cached=root().dataset.taskId==='b';
 const version=root().dataset.version;
 const displayed=()=>{assert(root().dataset.taskId==='b'&&root().getBoundingClientRect().height>0,'B not visible');return performance.now()-start};
 const previewMS=cached?displayed():null;
 await refresh;
 const refreshMS=displayed();
 assert(!cached||root().dataset.version!==version,'server refresh missing');
 await report('pass '+JSON.stringify({retained,hits,previewMS,firstMS:previewMS??refreshMS,refreshMS}));`)
}

func TestBrowserFunctional_RenderedSidebarRetention(t *testing.T) {
	runThreadSendNavigation(t, `
 const a=root(), m=a.querySelector('[data-chat-transcript]'), input=a.querySelector('[name=message]');
 m.style.cssText='height:120px;overflow:auto';
 m.firstChild.innerHTML='<button data-task-mention>One</button><div style="height:900px">Answer</div><img src="/poster?thumbnail=1">';
 const img=m.querySelector('img'); await img.decode();
 m.scrollTop=123;input.value='draft';
 await nav('b');
 assert(!a.offsetWidth && document.querySelectorAll('#task-thread-view').length===1,'hidden view leaked into document');
 pages.delete('/tasks/a');
 const returning=nav('a');
 assert(root()===a && m.scrollTop===123 && m.querySelector('img')===img && img.naturalWidth,'lost rendered content');
 assert(document.activeElement===input && input.value==='draft','composer not immediately ready');
 document.dispatchEvent(new KeyboardEvent('keydown',{key:'Meta',bubbles:true}));
 m.scrollTop+=90;
 assert(m.scrollTop===213,'lost native scroll');
 input.setRangeText(' pasted',5,5,'end');
 await returning;
 assert(document.activeElement===input && input.value==='draft pasted','refresh replaced composer');
 assert(performance.getEntriesByName(location.origin+'/poster?thumbnail=1').filter(e=>e.transferSize>0).length===1,'thumbnail transferred twice');
 await report('pass');`)
}

func TestBrowserFunctional_RenderedSidebarStreamResume(t *testing.T) {
	runThreadSendNavigation(t, `
 const a=root(), node=a.querySelector('[data-execution-pair]');
 const stream={addEventListener(){},close(){this.closed=true}};
 window.openVibelyLive={execution:()=>stream};
 let delivered='';
 window._initThreadStreaming=()=>{
  if(root()!==a)return;
  const view=openVibelyThreadController.attach('run-a','p',delivered,node,delivered.length);
  view.onmessage=e=>delivered+=e.data;
 };
 _initThreadStreaming(); await nav('b');
 const run=cache.runs.get(cache.runKey('p','run-a'));
 assert(!run.views.size&&!stream.closed,'hidden view still subscribed or stream stopped');
 stream.offset=4;stream.onmessage({data:'live'});
 assert(!delivered&&run.output==='live','hidden renderer received output or cache missed it');
 const back=nav('a');await Promise.resolve();
 assert(root()===a&&delivered==='live'&&run.views.size===1,'missed replay on resume');await back;
 await nav('b');document.dispatchEvent(new CustomEvent('workspace-task-removed',{detail:{task_id:'a'}}));
 assert(!a.isConnected&&!pages.has('/tasks/a'),'removed task retained');
 await report('pass');`)
}

func TestBrowserFunctional_RenderedSidebarEviction(t *testing.T) {
	runThreadSendNavigation(t, `
 const first=root();
 await nav('one');const second=root();
 const shell=pages.get('/tasks/a');
 for(let i=2;i<=20;i++)await nav('item'+i);
 assert(first.isConnected && second.isConnected,'evicted before capacity');
 const revisit=nav('a');assert(root()===first,'missed oldest retained page'); await revisit;
 await nav('extra');
 assert(!second.isConnected,'LRU not released');
 const now=Date.now; Date.now=()=>now()+31*60*1000;
 const last=root();await nav('end');Date.now=now;
 assert(!first.isConnected && last.isConnected,'expiry failed');
 pages.set('/tasks/a',{...shell,time:now()});
 const local=nav('a');assert(root()!==first && root().dataset.taskId==='a','data-only fallback failed');await local;
 cache.clear();assert(!last.isConnected,'retained pages survived cache clear');
 await report('pass');`)
}

func TestBrowserFunctional_RapidTaskSteps(t *testing.T) {
	runThreadSendNavigation(t, `
 const original=root();await nav('slow');const slow=root(), input=slow.querySelector('[name=message]');
 await nav('other');
 const pending=[];
 for(let i=0;i<16;i++){
  pending.push(nav(i%2?'slow':'a').catch(e=>e.name));
  assert(root()===(i%2?slow:original) && document.activeElement===root().querySelector('[name=message]'),'wrong selection or focus at '+i);
 }
 input.value='first key';
 await fetch('/release');await Promise.all(pending);
 assert(location.pathname==='/tasks/slow' && document.activeElement===input && input.value==='first key','stale navigation or draft loss');
 await report('pass');`)
}

func TestBrowserFunctional_ThreadVisibilityInvalidation(t *testing.T) {
	runThreadSendNavigation(t, `
 const notify=(type,id)=>window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type,task_id:id,project_id:'p'}}));
 const editor=root().querySelector('[name=message]');
 editor.value='draft';
 notify('task_board_updated','a');
 assert(root().querySelector('[name=message]')===editor && editor.value==='draft','live update replaced the composer');
 await nav('b');
 await nav('a');
 const b=pages.get('/tasks/b');
 assert(b,'cache warmup');
 pages.set('/tasks/b?from=trash',b);
 pages.set('/tasks/b?project_id=q',{...b,threadKey:cache.threadKey('q','b')});
 notify('task_board_updated','b');
 assert(!pages.has('/tasks/b')&&!pages.has('/tasks/b?from=trash')&&pages.has('/tasks/b?project_id=q'),'visibility scope');
 const returning=nav('b');
 assert(root().dataset.taskId==='a','restored stale parked thread');
 await returning;
 notify('task_deleted','a');
 const deleted=nav('a');
 assert(root().dataset.taskId==='b','restored permanently deleted thread');
 await deleted;
 await report('pass');`)
}
