package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

// Loading older history leaves the latest execution offscreen. A fast warm
// response must not preserve its serialized placeholders before hydration finishes.
func TestBrowserFunctional_TaskPagedCachedNavigationInChrome(t *testing.T) {
	testTaskPagedCachedNavigation(t, "cache")
}

func TestBrowserFunctional_TaskBoundedCachedHistoryInChrome(t *testing.T) {
	testTaskPagedCachedNavigation(t, "bounded")
}

func TestBrowserFunctional_TaskPagedScrollStabilityInChrome(t *testing.T) {
	testTaskPagedCachedNavigation(t, "scroll")
}

func TestBrowserFunctional_TaskHiddenPagedScrollStabilityInChrome(t *testing.T) {
	testTaskPagedCachedNavigation(t, "hidden")
}

func TestBrowserFunctional_TaskHiddenLargeRowScrollStabilityInChrome(t *testing.T) {
	testTaskPagedCachedNavigation(t, "hidden-row")
}

func TestBrowserFunctional_TaskCompactPagingInChrome(t *testing.T) {
	for _, mode := range []string{"cache", "bounded", "scroll", "hidden", "hidden-row", "fold"} {
		t.Run(mode, func(t *testing.T) { testTaskPagedCachedNavigation(t, mode, "compact") })
	}
}

func testTaskPagedCachedNavigation(t *testing.T, mode string, modes ...string) {
	outputMode := "full"
	if len(modes) > 0 {
		outputMode = modes[0]
	}
	nativeWheel := mode == "native-wheel" || mode == "native-wheel-delayed"
	hiddenRow := mode == "hidden-row"
	bounded := mode == "bounded"
	hiddenPaging := mode == "hidden"
	scrollStability := mode == "scroll" || hiddenPaging
	nativeScript := ""
	initialWait := 10 * time.Second
	if nativeWheel {
		data, err := os.ReadFile("testdata/native_thread_scroll.js")
		require.NoError(t, err)
		// WebKit may need more than ten seconds to hydrate the initial
		// virtual transcript on a shared Intel runner. Keep wheel assertions
		// on their original deadlines and signal readiness before any input.
		initialWait = 30 * time.Second
		nativeScript = "await fetch('/native-transcript-ready', {method:'POST'});\n" + fmt.Sprintf("const expectDelayedHistory = %t;\n", mode == "native-wheel-delayed") + string(data)
	}
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	h, e, configs := setupTestHandler(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Paged navigation")
	task := createTask(t, h, project.ID, "Paged task", func(t *models.Task) { t.Status = models.StatusCompleted; t.Category = models.CategoryCompleted })
	other := createTask(t, h, project.ID, "Other task")
	type sample struct {
		Prompt string
		Output string
	}
	var samples []sample
	count := 10
	if scrollStability {
		count = 25
	}
	for i := 0; i < count; i++ {
		samples = append(samples, sample{fmt.Sprintf("Prompt %d", i), strings.Repeat("A paragraph of **formatted text**.\n\n", 20)})
	}
	samples[len(samples)-1].Output = strings.Repeat("**Progress**\n[Using tool: shell | echo example]\n[Tool shell done]\n"+strings.Repeat("tool output line\n", 100)+"[/Tool]\n", 120) + "Final answer.\n"

	if mode == "fold" {
		samples[len(samples)-1].Output = strings.Repeat("[Using tool: shell | echo compact]\n[Tool shell done]\n"+strings.Repeat("compact tool output\n", 100)+"[/Tool]\n", 160) + strings.Repeat("Final answer paragraph.\n\n", 30)
	}

	if nativeWheel {
		for i := range samples {
			samples[i].Output = strings.Repeat("Assistant progress.\n[Using tool: shell | echo example]\n[Tool shell done]\nresult\n[/Tool]\n", 40)
		}
	}

	if hiddenRow {
		samples[len(samples)-1].Output = strings.Repeat("Large **paragraph**.\n\n", 4000) + strings.Repeat("Tail progress paragraph.\n\n[Using tool: shell | echo tail]\n[Tool shell done]\nsmall result\n[/Tool]\n", 60) + "Latest message."
	}

	if scrollStability {
		// Preserve all four page loads. Each compact page needs offscreen
		// rows for anchor restoration.
		tools := 40
		if outputMode == "compact" {
			tools = 12
		}
		output := strings.Repeat("**Progress**\n[Using tool: shell | echo example]\n[Tool shell done]\nresult\n[/Tool]\n", tools)
		for i := range samples {
			samples[i].Output = output
		}
	}

	for i, s := range samples {
		if s.Output == "" {
			continue
		}
		ex := createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) {
			ex.Status = models.ExecCompleted
			ex.PromptSent = s.Prompt
			ex.StartedAt = time.Unix(int64(i+1), 0)
			ex.IsFollowup = i > 0
		})
		require.NoError(t, h.execRepo.Complete(testOrgContext(t), ex.ID, models.ExecCompleted, s.Output, "", 0, 0))
	}
	path := "/tasks/" + task.ID
	runner := fmt.Sprintf(`<script>
 window.addEventListener('DOMContentLoaded',()=>{
 const bounded=%t, scrollStability=%t, hiddenPaging=%t, hiddenRow=%t;
 const paint=()=>new Promise(r=>requestAnimationFrame(()=>requestAnimationFrame(r)));
 async function until(check,label,budget=10000){const deadline=performance.now()+budget;while(performance.now()<deadline){if(check())return;await paint()}throw Error('Timeout: '+label+' '+debug())}
 async function settled(label){
  await paint();
  await until(()=>{const m=messages();return m && m.dataset.transcriptHydrating!=='true' && m.dataset.earlierAnchorRestoring!=='true' && !window._chatContentRenderActive && !window._chatContentRenderQueue?.length && !Array.from(m.querySelectorAll('[data-chat-virtual-owner]')).some(o=>o._renderingRevision||o._scheduledChatRender||o._activeScheduledChatRender)},label);
 }
 const errors=window._pagedStartupErrors;
 const view=()=>document.querySelector('#main-content #task-thread-view, #main-content [data-task-pane-slot]:not([hidden]) [data-task-thread-view]');
 const messages=()=>view()?.querySelector('[data-thread-role=task-thread-messages]');
 function debug(){const m=messages();return JSON.stringify({errors,url:location.href,readyState:document.readyState,htmx:typeof window.htmx,htmxTrigger:typeof window.htmx?.trigger,view:!!view(),messages:!!m,virtualizer:typeof window.renderVisibleChatRows,queue:window._chatContentRenderQueue?.length,active:window._chatContentRenderActive,top:m?.scrollTop,height:m?.scrollHeight,viewport:m?.clientHeight,hydrating:m?.dataset.transcriptHydrating,owners:Array.from(m?.querySelectorAll('[data-chat-virtual-owner]')||[],o=>({rows:o._chatVirtualRows?.length,text:o.textContent.length,revision:!!o._renderedRevision,rendering:!!o._renderingRevision,scheduled:!!o._scheduledChatRender,active:!!o._activeScheduledChatRender,raw:!!o.getAttribute('data-raw-content'),class:o.className,rect:[o.getBoundingClientRect().top,o.getBoundingClientRect().height],ready:o._chatVirtualRows?.filter(r=>r.ready).length}))})}
 function visible(){const m=messages();if(!m||getComputedStyle(m).visibility!=='visible')return false;const b=m.getBoundingClientRect();return Array.from(m.querySelectorAll('.chat-markdown,.stream-tool,details.stream-thinking,.stream-activity-summary')).some(el=>{const r=el.getBoundingClientRect();return el.textContent.trim()&&r.height>0&&r.bottom>b.top&&r.top<b.bottom})}
 (async()=>{
  await until(visible,'initial messages',%d); await settled('initial render settled');
 %s
  if(document.documentElement.dataset.outputDetail==='compact' && %t){
   const m=messages();
   const row=Array.from(m.querySelectorAll('[data-chat-virtual-owner]')).flatMap(o=>o._chatVirtualRows||[]).find(r=>r.model.segments.filter(s=>s.type==='using').length===160);
   if(!row)throw Error('Missing large activity model');
   const target=row.node?.isConnected?row.node:row.placeholder;
   m.dispatchEvent(new WheelEvent('wheel',{deltaY:-100,bubbles:true}));
   m.scrollTop+=target.getBoundingClientRect().top-m.getBoundingClientRect().top-60;
   m.dispatchEvent(new Event('scroll'));await window.renderVisibleChatRows(m);await settled('activity visible');
   const fold=row.node.querySelector('.stream-activity-summary');
   if(!fold || fold.getAttribute('aria-expanded')!=='false')throw Error('Missing collapsed activity');
   const group=fold.parentElement;
   if(group.querySelector('.stream-tool'))throw Error('Collapsed group eagerly rendered tools');
   m.dispatchEvent(new WheelEvent('wheel',{deltaY:-100,bubbles:true}));
   m.scrollTop+=fold.getBoundingClientRect().top-m.getBoundingClientRect().top-60;
   m.dispatchEvent(new Event('scroll'));await settled('reading activity');
   if(!window.resolveScrollTracker('scrollTracker_task-thread-messages', m)?.userScrolledUp)throw Error('Fixture must establish a history reading position');
   const top=fold.getBoundingClientRect().top;
   fold.click();await until(()=>group.querySelector('.stream-tool'),'expanded activity');await settled('expanded tools');
   const count=group.querySelectorAll('.stream-tool').length;
   if(count>=40)throw Error('Expanded group rendered all tools: '+count);
   if(!group.textContent.includes('compact tool output'))throw Error('Wrong expanded output');
   if(Math.abs(fold.getBoundingClientRect().top-top)>3)throw Error('Expansion moved reading position '+JSON.stringify({before:top,after:fold.getBoundingClientRect().top,scroll:m.scrollTop,tracker:window.resolveScrollTracker('scrollTracker_task-thread-messages', m)?.userScrolledUp}));
   fold.click();await settled('collapsed tools');
   if(group.querySelector('.stream-tool'))throw Error('Collapse retained tool DOM');
   if(Math.abs(fold.getBoundingClientRect().top-top)>3)throw Error('Collapse moved reading position');
   await fetch('/browser-result?status=pass');return;
  }
  if(hiddenRow){
   const m=messages(),paint=()=>new Promise(r=>requestAnimationFrame(()=>requestAnimationFrame(r)));
   const owner=Array.from(m.querySelectorAll('[data-chat-virtual-owner]')).find(o=>o._chatVirtualRows?.[0]?.model.segments.some(s=>(s.content||'').length>=65536));
   if(!owner)throw Error('Missing large owner');const large=owner._chatVirtualRows[0];
   if(large.ready)throw Error('Large row already rendered');let release;const original=window.renderChatMarkdownAsync;
   window.renderChatMarkdownAsync=function(text,...args){if(text.length<65536)return original.call(this,text,...args);return new Promise(resolve=>{release=()=>resolve(original.call(this,text,...args))})};
   m.dispatchEvent(new WheelEvent('wheel',{deltaY:-100,bubbles:true}));
   m.scrollTop+=large.placeholder.getBoundingClientRect().bottom-m.getBoundingClientRect().top+50;
   m.dispatchEvent(new Event('scroll'));await paint();await until(()=>release && large.loading,'large row preparing');
   const bounds=m.getBoundingClientRect();
   const reading=owner._chatVirtualRows.find(row=>row.ready && row.node?.isConnected && row.node.getBoundingClientRect().top>=bounds.top && row.node.getBoundingClientRect().top<bounds.bottom);
   if(!reading)throw Error('Missing reading anchor');const top=reading.node.getBoundingClientRect().top;
   window.taskWorkspace.openChanges();release();await until(()=>large.ready,'large row finished hidden');
   for(let cycle=0;cycle<3;cycle++){
    window.taskWorkspace.openThread();
    // Check before the first visible paint, then again after virtual layout settles.
    const check=()=>{const el=reading.node.isConnected?reading.node:reading.placeholder;const shift=el.getBoundingClientRect().top-top;if(Math.abs(shift)>3)throw Error('Hidden large-row completion moved reading position '+shift+'px')};
    check();await paint();check();
    if(cycle<2)window.taskWorkspace.openChanges();
   }
   if(errors.length)throw Error('Browser errors '+JSON.stringify(errors));
   await fetch('/browser-result?status=pass');return;
  }

  if(scrollStability){
   const m=messages(), paint=()=>new Promise(r=>requestAnimationFrame(()=>requestAnimationFrame(r)));
   if(document.documentElement.dataset.outputDetail==='compact' && m.scrollHeight<2*m.clientHeight)throw Error('Paging fixture needs offscreen history');
   for(let page=0;page<4;page++){
    m.dispatchEvent(new WheelEvent('wheel',{deltaY:-200,bubbles:true}));
    // Deliver the simulated wheel's scroll before virtual rendering can outlast
    // the scroll tracker's input window and leave the workspace following the bottom.
    m.scrollTop=50;m.dispatchEvent(new Event('scroll'));
    await window.renderVisibleChatRows(m);await paint();
    m.scrollTop=8;
    const anchor=m.querySelector(':scope > [data-execution-pair]'), before=anchor.getBoundingClientRect().top;
    const count=m.querySelectorAll(':scope > [data-execution-pair]').length;
    let recording=true,maxShift=0;const trace=[];
    const sample=()=>{if(!recording)return;if(!m.clientHeight){requestAnimationFrame(sample);return;}const top=anchor.getBoundingClientRect().top;maxShift=Math.max(maxShift,Math.abs(top-before));trace.push({top,scroll:m.scrollTop,restoring:m.dataset.earlierAnchorRestoring,guard:!!m._earlierAnchor});requestAnimationFrame(sample)};
    requestAnimationFrame(sample);
    m.dispatchEvent(new WheelEvent('wheel',{deltaY:-200,bubbles:true}));
    if(hiddenPaging){
     await until(()=>m.dataset.earlierRequestLoading==='true','request started');
     window.taskWorkspace.openChanges();
    }
    await until(()=>m.querySelectorAll(':scope > [data-execution-pair]').length>count,'page appended');
    if(hiddenPaging){
     await until(()=>!window._chatContentRenderActive && !window._chatContentRenderQueue?.length,'hidden page render queue drained');await paint();
     if(!m._earlierAnchor)throw Error('Paging anchor discarded while Chat hidden');
     window.taskWorkspace.openThread();
    }
    await until(()=>m.dataset.earlierAnchorRestoring!=='true','page hydration');await settled('page render settled');recording=false;
    if(maxShift>3)throw Error('Page '+page+' moved visible content by '+maxShift+'px from '+before+' '+JSON.stringify(trace)+' '+debug());
    if(!visible())throw Error('Page '+page+' left empty viewport');
   }
   if(errors.length)throw Error('Browser errors '+JSON.stringify(errors));
   await fetch('/browser-result?status=pass');return;
  }
  const m=messages();m.dispatchEvent(new WheelEvent('wheel',{deltaY:-100000,bubbles:true}));m.scrollTop=0;m.dispatchEvent(new Event('scroll'));
  await until(()=>m.querySelectorAll(':scope > [data-execution-pair]').length>5,'older page');
  await until(()=>m.dataset.earlierAnchorRestoring!=='true','older page settled');await settled('history render settled');
  for(let round=0;round<2;round++){
   const pairs=Array.from(messages().querySelectorAll(':scope > [data-execution-pair]'));
   const older=pairs.slice(0,-5).flatMap(pair=>window.captureChatVirtualData(pair));
   const latest=pairs.slice(-5).flatMap(pair=>window.captureChatVirtualData(pair));
   if(bounded && (!older.length||!latest.length))throw Error('Missing parsed history fixture');
   await openVibelyNavigateProject(%q);await until(()=>view()?.dataset.taskId===%q,'other task');
   if(bounded){
    if(older.some(data=>window.findCachedChatVirtualData(data.key,data.source)))throw Error('Older row models survived in cache');
    if(!latest.every(data=>window.findCachedChatVirtualData(data.key,data.source)))throw Error('Latest row models missing from cache');
   }
   let previewCount=null,previewCursorValid=false;
   const preview=event=>{if(event.detail._ovCachedPreview){const t=document.createElement('template');t.innerHTML=event.detail.serverResponse;previewCount=t.content.querySelectorAll('[data-execution-pair]').length;const loader=t.content.querySelector('[data-earlier-loader]'),first=t.content.querySelector('[data-execution-pair]');previewCursorValid=!!loader && new URL(loader.getAttribute('hx-get'),location.href).searchParams.get('before')===first?.dataset.execId && loader.dataset.loading!=='true'}};
   document.addEventListener('htmx:beforeSwap',preview,true);
   await openVibelyNavigateProject(%q);await until(()=>view()?.dataset.taskId===%q,'return task');
   document.removeEventListener('htmx:beforeSwap',preview,true);
   if(bounded && !previewCursorValid)throw Error('Cached preview cannot reload earlier history');
   if(bounded && previewCount!==5)throw Error('Expected five cached executions, got '+previewCount);
   await until(visible,'visible returned messages');await settled('returned render settled');
   if(!visible())throw Error('Returned messages disappeared '+debug());
   if(errors.length)throw Error('Browser errors '+JSON.stringify(errors));
   if(bounded){
    const current=messages(),loader=current.querySelector('[data-earlier-loader]');
    const first=current.querySelector(':scope > [data-execution-pair]');
    if(!loader||new URL(loader.getAttribute('hx-get'),location.href).searchParams.get('before')!==first.dataset.execId)throw Error('Wrong cached history cursor');
    current.dispatchEvent(new WheelEvent('wheel',{deltaY:-100000,bubbles:true}));current.scrollTop=0;current.dispatchEvent(new Event('scroll'));
    await until(()=>current.querySelectorAll(':scope > [data-execution-pair]').length===10,'reloaded older page');
    await until(()=>current.dataset.earlierAnchorRestoring!=='true','reloaded older page settled');await settled('history render settled');
   }
  }
  await fetch('/browser-result?status=pass');
 })().catch(e=>fetch('/browser-result?status='+encodeURIComponent(String(e)+'\n'+(e.stack||''))));
 });</script>`, bounded, scrollStability, hiddenPaging, hiddenRow, initialWait.Milliseconds(), nativeScript, mode == "fold", "/tasks/"+other.ID, other.ID, path, task.ID)
	results := make(chan string, 1)
	var documentReady, transcriptReady chan struct{}
	if nativeWheel {
		documentReady = make(chan struct{})
		transcriptReady = make(chan struct{})
	}
	var documentDelivered, transcriptDelivered sync.Once
	var bridgeMu sync.Mutex
	var nativeBridge string
	nativeInputFinished := make(chan struct{})
	var finishNativeInput sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if nativeWheel && r.URL.Path == "/native-transcript-ready" && r.Method == "POST" {
			transcriptDelivered.Do(func() { close(transcriptReady) })
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if mode == "native-wheel-delayed" && r.URL.Path == "/native-input-finished" && r.Method == "POST" {
			finishNativeInput.Do(func() { close(nativeInputFinished) })
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if nativeWheel && r.URL.Path == "/native-test-bridge" && r.Method == "POST" {
			script, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
			if err != nil {
				http.Error(w, "invalid bridge", 400)
				return
			}
			bridgeMu.Lock()
			nativeBridge = "<script>" + string(script) + "</script>"
			bridgeMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-result" {
			select {
			case results <- r.URL.Query().Get("status"):
			default:
			}
			w.WriteHeader(204)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/events") {
			w.WriteHeader(204)
			return
		}
		// Release history only after the browser has observed input completion.
		// Native dispatch and timer cadence vary across runners; elapsed time
		// cannot establish this ordering. Cancellation also releases the wait.
		if mode == "native-wheel-delayed" && r.URL.Query().Get("before") != "" {
			select {
			case <-nativeInputFinished:
			case <-r.Context().Done():
				return
			}
		}
		if hiddenPaging && r.URL.Query().Get("before") != "" {
			time.Sleep(150 * time.Millisecond)
		}
		if bounded && r.URL.Path == path && r.Header.Get("X-OpenVibely-Thread-Refresh") == "true" {
			time.Sleep(200 * time.Millisecond)
		}
		if r.URL.Path == path && r.Header.Get("HX-Request") != "true" {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, r)
			w.Header().Set("Content-Type", "text/html")
			bridgeMu.Lock()
			bridge := nativeBridge
			bridgeMu.Unlock()
			// Capture startup failures before dependencies and page initializers run.
			// DOMContentLoaded-only listeners miss the error that caused a lazy
			// transcript never to mount, leaving only an unhelpful timeout.
			// Apply the selected output mode before transcript initialization.
			html := strings.Replace(rec.Body.String(), "<head>", `<head><script>
localStorage.setItem('openvibely.outputDetail',`+fmt.Sprintf("%q", outputMode)+`);
window._pagedStartupErrors=[];
window.addEventListener('error',function(event){
 const target=event.target;
 window._pagedStartupErrors.push({message:event.message||'Resource failed to load',
  source:event.filename||target?.src||target?.href||'',line:event.lineno,column:event.colno,
  stack:event.error?.stack||'',readyState:document.readyState});
},true);
window.addEventListener('unhandledrejection',function(event){
 window._pagedStartupErrors.push({message:String(event.reason),stack:event.reason?.stack||'',readyState:document.readyState});
});
document.addEventListener('htmx:responseError',function(event){
 window._pagedStartupErrors.push({message:'HTMX response error',status:event.detail?.xhr?.status,
  url:event.detail?.xhr?.responseURL||'',target:event.detail?.target?.id||''});
});
</script>`, 1)
			_, _ = w.Write([]byte(strings.Replace(html, "</body>", bridge+runner+"</body>", 1)))
			if documentReady != nil {
				documentDelivered.Do(func() { close(documentReady) })
			}
			return
		}
		e.ServeHTTP(w, r)
	}))
	defer server.Close()
	// Unblock a pending history request if the browser fails before signalling.
	defer finishNativeInput.Do(func() { close(nativeInputFinished) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-background-timer-throttling", "--no-first-run", "--window-size=1280,900", server.URL+path)
	// WebKit helpers can inherit stderr and keep a Go-managed pipe open
	// after the native host exits, delaying cmd.Wait past the shutdown deadline.
	hostLog, err := os.CreateTemp(t.TempDir(), "host-*.log")
	require.NoError(t, err)
	defer hostLog.Close()
	cmd.Stderr = hostLog
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	outcome := waitPagedBrowserResultWithHydration(ctx, documentReady, transcriptReady, results, 40*time.Second)
	stopHandlerBrowserProcess(t, cmd)
	stderr, err := os.ReadFile(hostLog.Name())
	require.NoError(t, err)
	require.Equal(t, "pass", outcome, "%s", stderr)
}

// Chrome keeps a single budget. Native paging bounds host startup, initial
// transcript hydration and the wheel scenario independently. Navigation
// cannot restart a completed phase.
func waitPagedBrowserResult(ctx context.Context, documentReady <-chan struct{}, results <-chan string, budget time.Duration) string {
	return waitPagedBrowserResultWithHydration(ctx, documentReady, nil, results, budget)
}

func waitPagedBrowserResultWithHydration(ctx context.Context, documentReady, transcriptReady <-chan struct{}, results <-chan string, budget time.Duration) string {
	if documentReady != nil {
		startup := time.NewTimer(budget)
		defer startup.Stop()
		select {
		case result := <-results:
			return result
		case <-documentReady:
		case <-startup.C:
			return "timeout: native startup (initial document not delivered)"
		case <-ctx.Done():
			return ctx.Err().Error()
		}
	}
	if transcriptReady != nil {
		hydration := time.NewTimer(budget)
		defer hydration.Stop()
		select {
		case result := <-results:
			return result
		case <-transcriptReady:
		case <-hydration.C:
			return "timeout: native transcript hydration"
		case <-ctx.Done():
			return ctx.Err().Error()
		}
	}
	scenario := time.NewTimer(budget)
	defer scenario.Stop()
	select {
	case result := <-results:
		return result
	case <-scenario.C:
		return "timeout: browser scenario"
	case <-ctx.Done():
		return ctx.Err().Error()
	}
}
