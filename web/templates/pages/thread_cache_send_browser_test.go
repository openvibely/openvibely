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
)

// Use real HTMX requests and page swaps, with small deterministic thread shells.
func runThreadSendNavigation(t *testing.T, script string) {
	t.Helper()
	chrome := chatNavigationChromePath(t)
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
		fmt.Fprintf(w, `<!doctype html><script src="/static/vendor/htmx.min.js"></script><script src="/static/thread-snapshots.js"></script><script src="/static/thread-navigation.js"></script><script src="/static/page-navigation.js"></script><main id="main-content" hx-history-elt>%s</main>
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
});</script>`, fragment, script)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, chrome, "--headless=new", "--user-data-dir="+t.TempDir(), "--disable-backgrounding-occluded-windows", "--no-sandbox", "--disable-gpu", "--disable-background-timer-throttling", "--no-first-run", server.URL+"/tasks/a")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	defer stopBrowserProcess(cmd)
	select {
	case status := <-result:
		if !strings.HasPrefix(status, "pass") {
			t.Fatal(status)
		}
		t.Log(status)
	case <-ctx.Done():
		t.Fatal("timeout: " + stderr.String())
	}
}

func TestBrowserFunctional_ThreadSendInvalidation(t *testing.T) {
	runThreadSendNavigation(t, `
 await nav('b'); await nav('c');
 const stream={addEventListener(){}, close(){this.closed=true}};
 window.openVibelyLive={execution:()=>stream};
 const view=cache.execution('run-c','p','',root());view.close();
 const run=[...cache.runs.values()][0];
 await nav('a');
 const a=pages.get('/tasks/a'), b=pages.get('/tasks/b'), c=pages.get('/tasks/c');
 assert(a&&b&&c,'cache warmup');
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

func TestBrowserFunctional_CachedViewportSurvivesEarlyRefresh(t *testing.T) {
	runThreadSendNavigation(t, `
 const messages=()=>root().querySelector('[data-chat-transcript]');
 const preview=()=>document.querySelector('[data-thread-cached-preview]');
 const pair=messages().firstElementChild;
 pair.innerHTML='<div data-virtual-chat-row style="height:240px;margin-bottom:16px"></div><div data-raw-content="source only" data-chat-virtual-owner><div data-chat-lazy-row="0"><b id="test-label" onclick="return false">Visible answer</b><button data-task-mention="private">One</button><div class="stream-tool-summary"><svg class="tool-status-icon tool-status-done"><title>private</title></svg>Context compacted</div><input value="private"><details><summary>More</summary>closed body</details></div><div data-virtual-chat-row style="height:5000px"></div><div data-chat-lazy-row="1">Offscreen answer</div></div>';
 messages().style.cssText='height:120px;overflow:auto';
 messages().scrollTop=250;
 const answerTop=pair.querySelector('b').getBoundingClientRect().top;
 await nav('b');
 // Keep the first render blocked until the authoritative replacement arrives.
 window.addEventListener('htmx:beforeSwap',e=>{
  if(!e.detail._ovCachedPreview && e.detail.target.id==='main-content')
   e.detail.serverResponse=e.detail.serverResponse.replace('data-chat-transcript','data-chat-transcript data-transcript-hydrating="true"');
 },true);
 const returning=nav('a');
 assert(preview()?.inert && preview().innerText.includes('Visible answer'),'missing initial preview');
 assert(Math.abs(preview().querySelector('b').getBoundingClientRect().top-answerTop)<1,'preview lost offscreen prompt spacing');
 assert(preview().querySelector('.ov-preview-mention')?.textContent==='One'&&!preview().querySelector('[data-task-mention]'),'missing mention styling or retained link');
 assert(preview().querySelector('.stream-tool-summary > svg.tool-status-done path'),'missing compaction check');
 assert(!preview().querySelector('[id],[onclick],[data-raw-content],input')&&!/private|closed body|Offscreen answer|source only/.test(preview().innerText),'preview retained offscreen or hidden data');
 function scroll(deltaY){
  const box=preview().getBoundingClientRect();
  document.body.dispatchEvent(new WheelEvent('wheel',{clientX:box.left+10,clientY:box.top+10,deltaY,bubbles:true,cancelable:true}));
  assert(preview()?.isConnected,'scroll removed pending preview');
 }
 scroll(-40);
 const first=messages();await returning;
 assert(messages()!==first && preview()?.innerText.includes('Visible answer'),'fast refresh cleared preview');
 messages().style.cssText='height:120px;overflow:auto';
 messages().firstElementChild.style.height='500px';
 messages().scrollTop=300;
 scroll(-30);
 messages().removeAttribute('data-transcript-hydrating');await Promise.resolve();
 assert(!preview() && messages().textContent.includes('Task a'),'stale preview survived reveal');
 assert(messages().scrollTop===230,'lost or repeated scroll across early refresh: '+messages().scrollTop);
 const output=messages().firstElementChild;
 output.dataset.rawContent='big';output.textContent='x'.repeat(150000);
 await nav('b');assert(pages.get('/tasks/a')&&!pages.get('/tasks/a').preview,'oversized snapshot retained');
 await report('pass');`)
}

func TestBrowserFunctional_CachedVideoThumbnail(t *testing.T) {
	runThreadSendNavigation(t, `
 const pair=root().querySelector('[data-execution-pair]');
 pair.innerHTML='<div data-raw-content="source"><span class="attachment-video-thumbnail" style="display:block;position:relative;width:48px;height:48px"><img src="/poster?thumbnail=1" style="width:48px;height:48px"><span class="attachment-video-play">&#9654;</span></span></div>';
 pair.parentElement.style.height='120px';
 await pair.querySelector('img').decode();
 await nav('b');
 const returning=nav('a');
 const preview=document.querySelector('[data-thread-cached-preview] .attachment-video-thumbnail');
 const poster=preview?.querySelector('canvas');
 assert(poster?.getContext('2d').getImageData(1,1,1,1).data[3]===255,'missing thumbnail pixels');
 assert(!preview.querySelector('[src]') && preview.querySelector('.attachment-video-play'),'preview retained media source or lost play icon');
 await returning;
 assert(performance.getEntriesByName(location.origin+'/poster?thumbnail=1').filter(e=>e.transferSize>0).length===1,'thumbnail fetched again');
 await report('pass');`)
}

func TestBrowserFunctional_FastRefreshYieldsToCachedViewport(t *testing.T) {
	runThreadSendNavigation(t, `
 await nav('fast');
 root().querySelector('[data-chat-transcript]').style.height='120px';
 const pair=root().querySelector('[data-execution-pair]');
 pair.innerHTML='<div data-raw-content="source">Saved answer</div>';
 pair.insertAdjacentHTML('beforebegin','<div data-earlier-loader hx-get="/earlier"><span data-earlier-loader-idle>Scroll up</span></div>');
 await nav('other');
 const started=performance.now();
 const returning=nav('fast');
 const preview=document.querySelector('[data-thread-cached-preview]');
 assert(preview?.textContent.includes('Saved answer'),'missing saved answer');
 assert(preview.innerText.includes('Scroll up')&&!preview.querySelector('[hx-get]'),'missing or active earlier messages hint');
 await new Promise(resolve=>requestAnimationFrame(resolve));
 assert(preview.isConnected,'server replaced preview before first frame '+(performance.now()-started)+' '+document.visibilityState);
 await returning;
 assert(!preview.isConnected && root().innerText.includes('Task fast'),'refresh failed');
 await report('pass');`)
}

func TestBrowserFunctional_RapidTaskSteps(t *testing.T) {
	runThreadSendNavigation(t, `
 for(const id of ['b','c','d']) {
  root().querySelector('[data-chat-transcript]').style.height='120px';
  root().querySelector('[data-execution-pair]').innerHTML='<div data-raw-content="source">Answer '+root().dataset.taskId+'</div>';
  await nav(id);
 }
 const step=id=>openVibelyNavigate('/tasks/'+id,null,null,false,{taskStep:true});
 const frame=()=>document.querySelector('#main-content > [data-task-pane-preview]');
 const first=step('c').catch(e=>e.name);
 const middle=step('b').catch(e=>e.name);
 assert(frame()?.inert && frame().innerText.includes('Answer b')&&!root(),'intermediate page rebuilt or missing');
 const last=step('a');
 assert(frame()?.innerText.includes('Answer a')&&!frame().querySelector('form'),'incorrect destination preview');
 await last;
 assert(await first==='AbortError' && await middle==='AbortError','intermediate navigation committed');
 assert(!frame() && root().dataset.taskId==='a' && location.pathname==='/tasks/a','final step did not settle');
 root().querySelector('form input').focus();
 assert(document.activeElement.name==='message','composer unavailable');
 await report('pass');
 `)
}

func TestBrowserFunctional_RapidStepComposer(t *testing.T) {
	for _, mode := range []string{"pause", "typing", "click"} {
		t.Run(mode, func(t *testing.T) {
			runThreadSendNavigation(t, `
 const mode='`+mode+`';
 document.querySelector('main').style.height='350px';
 await nav('slow');
 root().querySelector('form').className='chat-input-container';
 root().querySelector('[data-chat-transcript]').style.height='120px';
 root().querySelector('[data-execution-pair]').innerHTML='<div data-raw-content="source">Saved answer</div>';
 const box=root().querySelector('form').getBoundingClientRect();
 await nav('other');
 const step=id=>openVibelyNavigate('/tasks/'+id,null,null,false,{taskStep:true});
 const first=step('b').catch(e=>e.name);
 const last=step('slow');
 assert(document.querySelector('[data-task-pane-preview]')?.inert && !root(),'expected inert destination');
 if(mode==='typing'){
  document.body.dispatchEvent(new KeyboardEvent('keydown',{key:'X',bubbles:true,cancelable:true}));
 }else if(mode==='click'){
  const clientX=box.left+5,clientY=box.top+5;
  document.elementFromPoint(clientX,clientY).dispatchEvent(new PointerEvent('pointerdown',{clientX,clientY,bubbles:true,cancelable:true}));
 }else await new Promise(resolve=>setTimeout(resolve,170));
 const input=root()?.querySelector('[name=message]');
 assert(input && root().dataset.taskId==='slow','composer still inert before response');
 if(mode!=='pause')assert(document.activeElement===input,'composer did not receive focus');
 assert(input.value===(mode==='typing'?'sendX':'send'),'first key or existing draft lost');
 input.value+=' more';const draft=input.value;
 await fetch('/release');await last;
 assert(await first==='AbortError' && input.isConnected && input.value===draft,'refresh replaced draft');
 if(mode!=='pause')assert(document.activeElement===input,'refresh lost focus');
 await report('pass');`)
		})
	}
}

func TestBrowserFunctional_SupersededCachedRefreshCannotSwap(t *testing.T) {
	runThreadSendNavigation(t, `
 await nav('fast');
 root().querySelector('[data-chat-transcript]').style.height='120px';
 root().querySelector('[data-execution-pair]').innerHTML='<div data-raw-content="source">Saved answer</div>';
 await nav('other');
 // Hold the refresh after the response arrives, when aborting the XHR alone
 // can no longer stop a late swap or history update.
 let release,arrived;
 const gate=new Promise(r=>release=r),received=new Promise(r=>arrived=r);
 document.addEventListener('htmx:beforeRequest',e=>{
  if(e.detail.previewPaint){e.detail.previewPaint=gate;e.detail.xhr.addEventListener('loadend',arrived)}
 },{once:true});
 const first=nav('fast').then(()=> 'unexpected success',e=>e.name);
 await received;
 const second=nav('newer');release();
 await second;
 assert(await first==='AbortError','superseded refresh completed');
 assert(root().dataset.taskId==='newer' && location.pathname==='/tasks/newer','late replacement');
 assert(!document.querySelector('[data-thread-cached-preview]'),'stale overlay');
 const back=nav('fast');
 assert(document.querySelector('[data-thread-cached-preview]')?.innerText.includes('Saved answer'),'interrupted return lost preview');
 await back;
 await report('pass');`)
}
