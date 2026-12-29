package handler

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func TestHandler_GetTaskCachedRefreshIncludesBoundedThread(t *testing.T) {
	h, e, configs := setupTestHandler(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Cached task")
	task := createTask(t, h, project.ID, "Cached task", func(task *models.Task) {
		task.Status = models.StatusCompleted
	})
	for i := 0; i < 8; i++ {
		ex := createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) {
			ex.Status = models.ExecCompleted
			ex.PromptSent = fmt.Sprintf("prompt-%d", i)
			ex.StartedAt = time.Unix(int64(i+1), 0)
		})
		require.NoError(t, h.execRepo.Complete(targetOwnerContext(t), ex.ID, models.ExecCompleted, fmt.Sprintf("output-%d", i), "", 0, 0))
	}
	cold := htmxGet(e, "/tasks/"+task.ID)
	assertCode(t, cold, http.StatusOK)
	require.Contains(t, cold.Body.String(), `id="task-thread-view"`)
	require.NotContains(t, cold.Body.String(), "Thread is loading...")

	for _, tab := range []string{"chat", "details", "changes"} {
		t.Run(tab, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"?tab="+tab+"&poll=1&before=missing&limit=1", nil)
			req.Header.Set("HX-Request", "true")
			req.Header.Set("X-OpenVibely-Thread-Refresh", "true")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assertCode(t, rec, http.StatusOK)
			body := rec.Body.String()
			require.Contains(t, body, `data-initial-tab="`+tab+`"`)
			require.Contains(t, body, `id="task-thread-view"`)
			require.Contains(t, body, `id="task-thread-form"`)
			require.NotContains(t, body, "Thread is loading...")
			require.Contains(t, body, "output-7")
			require.Contains(t, body, "output-3")
			require.NotContains(t, body, "output-2")
		})
	}
}

// Exercise the real task endpoint rather than a fixture-built navigation response.
func TestTaskLazyCachedNavigationInChrome(t *testing.T) {
	testTaskCachedNavigationRefresh(t, true)
}

func TestTaskCompactCachedNavigationInChrome(t *testing.T) {
	for _, large := range []bool{false, true} {
		t.Run(fmt.Sprintf("large=%t", large), func(t *testing.T) { testTaskCachedNavigationRefresh(t, large, "compact") })
	}
}

func testTaskCachedNavigationRefresh(t *testing.T, large bool, modes ...string) {
	outputMode := "full"
	if len(modes) > 0 {
		outputMode = modes[0]
	}
	if testing.Short() {
		t.Skip("skipping browser regression in short mode")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome/Chromium executable not found")
	}
	h, e, configs := setupTestHandler(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Thread navigation")
	task := createTask(t, h, project.ID, "Cached task", func(task *models.Task) {
		task.Status = models.StatusCompleted
		task.Category = models.CategoryCompleted
	})
	other := createTask(t, h, project.ID, "Other task")
	ex := createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) {
		ex.Status = models.ExecCompleted
		ex.PromptSent = "Read tool output"
	})
	output := "[Using tool: shell | echo example]\n[Tool shell done]\n" + strings.Repeat("line of tool output\n", 200) + "[/Tool]\n"
	if large {
		output = strings.Repeat("**Earlier message**\n"+output, 180)
	}
	require.NoError(t, h.execRepo.Complete(testOrgContext(t), ex.ID, models.ExecCompleted, output, "", 0, 0))
	path := "/tasks/" + task.ID
	runner := fmt.Sprintf(`<script>
window.addEventListener('DOMContentLoaded',function(){
 const wait=ms=>new Promise(r=>setTimeout(r,ms));
 const assert=(ok,message)=>{if(!ok)throw Error(message)};
 async function until(check,label){for(let i=0;i<400;i++){if(check())return;await wait(10)}throw Error('Timeout: '+label)}
 let parsedSources=0;
 const originalLink=window.linkStreamingToolResults;
 window.linkStreamingToolResults=function(...args){parsedSources++;return originalLink.apply(this,args)};
 const view=()=>document.getElementById('task-thread-view');
 document.documentElement.setAttribute('data-thread-width','focused');
 // Exercise classic scrollbar geometry even on hosts with overlay scrollbars.
 const scrollbarStyle=document.createElement('style');
 scrollbarStyle.textContent='[data-chat-transcript], [data-thread-refresh-preview] { scrollbar-width: auto; } [data-chat-transcript]::-webkit-scrollbar, [data-thread-refresh-preview]::-webkit-scrollbar { width: 12px; }';
 document.head.appendChild(scrollbarStyle);
 let refreshPreviewChecks=0, refreshPreviewError='';
 // Compare against the original transcript during the page swap. Nested
 // composer swaps can fire after it has been replaced, while the frozen
 // preview still covers the new transcript during hydration.
 document.addEventListener('htmx:beforeSwap',event=>{
   if(event.detail.target?.id!=='main-content')return;
   const preview=document.querySelector('[data-thread-refresh-preview]');
   if(!preview)return;
   refreshPreviewChecks++;
   const live=document.getElementById('task-thread-messages');
   const a=live.firstElementChild.getBoundingClientRect(), b=preview.firstElementChild.getBoundingClientRect();
   if(Math.abs(a.left-b.left)>1 || Math.abs(a.width-b.width)>1 || getComputedStyle(live).scrollbarWidth!==getComputedStyle(preview).scrollbarWidth)refreshPreviewError='refresh preview shifted horizontally: '+JSON.stringify({live:{left:a.left,width:a.width},preview:{left:b.left,width:b.width},liveScroll:live.clientWidth,previewScroll:preview.clientWidth});
   const row=preview.firstElementChild;
   if(document.documentElement.dataset.threadWidth==='focused' && (!row || getComputedStyle(row).maxWidth!=='820px' || getComputedStyle(preview).paddingLeft!=='28px'))refreshPreviewError='refresh preview lost focused conversation width';
 },true); // Run after preview capture, before bubbling handlers materialize rows.
 let cachedShellError='';
 document.addEventListener('htmx:beforeSwap',event=>{
   if(!event.detail._ovCachedPreview)return;
   const shell=document.createElement('template');shell.innerHTML=event.detail.serverResponse;
   if(!shell.content.querySelector('[data-execution-pair]'))return;
   if(shell.content.querySelector('[data-execution-pair] [data-raw-content], [data-execution-pair] .stream-tool, [data-execution-pair] .chat-markdown'))cachedShellError='cached shell contains transcript output HTML';
   if(!shell.content.querySelector('[data-cached-thread-source]'))cachedShellError='cached shell has no structured source references';
 },true);

 const toggle=()=>document.querySelector('.stream-tool-output-toggle');
 const compact=document.documentElement.dataset.outputDetail==='compact';
 const foldStates=new Map();let foldChecks=0;
 async function checkToggle(){
   let fold;
   if(compact){
     await until(()=>typeof document.querySelector('.stream-activity-summary')?.onclick==='function','activity summary hydrated');
     fold=document.querySelector('.stream-activity-summary');
     const key=fold.parentElement.dataset.toolDisclosureKey;
     assert(fold.getAttribute('aria-expanded')===String(foldStates.get(key)||false),'activity expansion choice lost during navigation');
     if(fold.getAttribute('aria-expanded')!=='true')fold.click();
   }
   await until(()=>toggle() && toggle().isConnected,'tool hydration');
   await until(()=>document.querySelector('.chat-stream-content')._renderedRevision,'render revision');
   // Rendering is followed by layout settling before the transcript is revealed.
   await until(()=>getComputedStyle(document.getElementById('task-thread-messages')).visibility==='visible','transcript reveal');
   const button=toggle(), expanded=button.getAttribute('aria-expanded');
   button.click(); assert(button.getAttribute('aria-expanded')!==expanded,'tool toggle lost its handler');
   assert(button.closest('.stream-tool').textContent.includes('line of tool output'),'wrong tool output after navigation');
   if(fold){
     const expanded=++foldChecks %% 2===1;
     if(!expanded)fold.click();
     assert(fold.getAttribute('aria-expanded')===String(expanded),'activity choice not applied');
     foldStates.set(fold.parentElement.dataset.toolDisclosureKey,expanded);
   }
 }
 (async function(){
   await until(()=>view() && (compact?document.querySelector('.stream-activity-summary'):toggle()),'initial thread');
   await checkToggle();
   assert(document.querySelectorAll('.stream-tool').length<40,'initial task page rendered offscreen tools');
   await window.materializeVirtualChatRows(view(),{renderLazy:false});
   const originalPrompt=document.querySelector('.chat-bubble-user-msg').textContent;
   await openVibelyNavigateProject(%q);
   await until(()=>view()?.dataset.taskId===%q,'other thread');
   await fetch('/advance');
   let warmURL=%q;
   for(let round=0;round<2;round++){
     document.documentElement.dataset.threadWidth=round===0?'focused':'full';
     // Hold the cached page's delayed initializer until the user has scrolled.
     // This makes its stale saved-position race deterministic rather than CPU-dependent.
     const nativeTimeout=window.setTimeout;
     let delayedInit=null;
     if(round===1 && %t) window.setTimeout=function(callback,delay,...args){
       if(delay===100 && String(callback).includes('_restoreThreadScrollOrBottom')){
         delayedInit=()=>callback(...args);return 0;
       }
       return nativeTimeout(callback,delay,...args);
     };
     // Rebuild from cached data so the delayed initializer runs even with a parked editor.
     if(round===1) window.releaseStandaloneThread(new URL(warmURL,location.href).pathname.split("/").pop());
     const beforeWarmParses=parsedSources;
     let done=false;
     const warm=openVibelyNavigateProject(warmURL).then(()=>{done=true});
     await until(()=>view()?.dataset.taskId===%q,'cached preview');
     assert(!done,'preview waited for network');
     await checkToggle();
     assert(!cachedShellError,cachedShellError);
     await window.materializeVirtualChatRows(view(),{renderLazy:false});
     assert(document.querySelector('.chat-bubble-user-msg').textContent===originalPrompt,'cached user message missing');
     assert(parsedSources===beforeWarmParses,'cached preview reparsed the execution');
     assert(document.querySelectorAll('.stream-tool').length<40,'cached preview rendered offscreen tools');
     const form=document.getElementById('task-thread-form');
     if(round===0){
       assert(!form.querySelector('#pending-thread-inputs').textContent.includes('queued-while-away'),'preview unexpectedly has new queue');
       // Simulate stale active-turn controls in a cached composer.
       const action=form.querySelector('#task-thread-form-primary-action');
       action.dataset.composerRunning='true'; action.dataset.activeTurnId='old-turn';
       const guard=document.createElement('input'); guard.type='hidden'; guard.name='expected_turn_id'; guard.value='old-turn'; form.appendChild(guard);
     }
     window.taskWorkspace.togglePanel();
     const panelOpen=round===0;
     assert(document.getElementById('task-details-panel').hidden!==panelOpen,'panel did not toggle during refresh');
     const input=form.querySelector('ov-editor'); input.value='draft typed during refresh'; input.dispatchEvent(new Event('input',{bubbles:true}));
     const messages=document.getElementById('task-thread-messages');
     let readingHistory=false;
     if(round===1 && messages.querySelectorAll('[data-virtual-chat-row]').length>100){
       // Settle the panel resize and disclosure layout before the reader scrolls.
       await window.renderVisibleChatRows(messages);
       await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
       messages.dispatchEvent(new WheelEvent('wheel',{deltaY:-600,bubbles:true}));
       messages.scrollTop=Math.max(0,messages.scrollTop-600);
       // Deliver input before releasing the older initializer, but before
       // asynchronous render completion saves a newer navigation snapshot.
       messages.dispatchEvent(new Event('scroll'));
       assert(delayedInit && window.resolveScrollTracker('scrollTracker_task-thread-messages', messages).userScrolledUp,'test did not establish upward reading before initialization');
       window.setTimeout=nativeTimeout;
       delayedInit();
       await window.renderVisibleChatRows(messages); await wait(40);
       assert(messages.scrollHeight-messages.scrollTop-messages.clientHeight>100,'delayed initializer pulled reader to bottom');
       readingHistory=true;
     }
     let lost=false;
     const observer=new MutationObserver(()=>{if(!view() || document.getElementById('task-thread-form')!==form)lost=true});
     observer.observe(document.getElementById('main-content'),{childList:true,subtree:true});
     await fetch('/release-refresh');
     await warm; await wait(150); observer.disconnect();
     assert(!lost,'refresh removed the cached transcript or composer');
     assert(document.getElementById('task-thread-form')===form && input.value==='draft typed during refresh','refresh lost composer edits');
     await until(()=>Array.from(view().querySelectorAll('[data-raw-content]')).some(el=>el.getAttribute('data-raw-content').includes('authoritative-update')),'fresh server output');
     if(readingHistory){const freshMessages=document.getElementById('task-thread-messages');assert(freshMessages.scrollHeight-freshMessages.scrollTop-freshMessages.clientHeight>100,'refresh pulled the history reader to the bottom')}
     assert(document.getElementById('task-details-panel').hidden!==panelOpen,'refresh reset the chosen panel');
     assert(new URL(location.href).searchParams.get('tab')===(panelOpen?'details':'chat'),'refresh committed the wrong tab URL');
     assert(form.querySelector('#pending-thread-inputs').textContent.includes('queued-while-away'),'fresh queued input missing from preserved composer');
     assert(form.querySelector('#task-thread-form-primary-action').dataset.composerRunning==='false','stale running state survived refresh');
     assert(!form.querySelector('input[name="expected_turn_id"]'),'stale turn guard survived refresh');
     await checkToggle();
     if(round===0){warmURL=location.pathname+location.search;await openVibelyNavigateProject(%q);await until(()=>view()?.dataset.taskId===%q,'other thread again')}
     else {
       form.querySelector('#pending-thread-inputs button[aria-label="Cancel queued follow-up"]').click();
       await until(()=>!form.querySelector('#pending-thread-inputs').textContent.includes('queued-while-away'),'refreshed queue cancel handler');
       assert(input.value==='draft typed during refresh','queue action lost the draft');
     }
   }
   assert(refreshPreviewChecks>0,'focused refresh preview was not exercised');
   assert(!refreshPreviewError,refreshPreviewError);
   const currentTaskID=view().dataset.taskId;
   history.back();
   await until(()=>view() && view().dataset.taskId!==currentTaskID,'browser back to other task');
   history.forward();
   await until(()=>view()?.dataset.taskId===currentTaskID,'browser forward to task');
   await checkToggle(); await wait(100);
   assert(getComputedStyle(document.getElementById('task-thread-messages')).visibility==='visible','history restored a hidden transcript');
   assert(document.querySelectorAll('.stream-tool').length<40,'history restoration rendered offscreen tools');
   await fetch('/browser-result?status=pass');
 })().catch(e=>fetch('/browser-result?status='+encodeURIComponent(e.stack||String(e))));
});</script>`, "/tasks/"+other.ID, other.ID, path, large, task.ID, "/tasks/"+other.ID, other.ID)
	var threadRequests atomic.Int32
	var warmRequests atomic.Int32
	releaseRefresh := make(chan struct{}, 2)
	results := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-result" {
			select {
			case results <- r.URL.Query().Get("status"):
			default:
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/release-refresh" {
			results <- "preview ready"
			releaseRefresh <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/advance" {
			if err := h.execRepo.Complete(bootstrapRequest(r).Context(), ex.ID, models.ExecCompleted, output+"\nauthoritative-update", "", 0, 0); err != nil {
				t.Error(err)
			}
			pending := &models.ThreadInput{
				Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID,
				RunExecutionID: ex.ID, AgentConfigID: agent.ID,
				InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending,
				Content: "queued-while-away",
			}
			if err := h.threadInputRepo.CreateQueued(bootstrapRequest(r).Context(), pending); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/events") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == path+"/thread" {
			threadRequests.Add(1)
		}
		if r.URL.Path == path && r.Header.Get("X-OpenVibely-Thread-Refresh") == "true" {
			warmRequests.Add(1)
			// Keep the response pending until the browser finishes exercising the preview.
			select {
			case <-releaseRefresh:
			case <-r.Context().Done():
				return
			}
		}
		if r.URL.Path == path && r.Header.Get("HX-Request") != "true" {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, r)
			w.Header().Set("Content-Type", "text/html")
			// Exercise the selected output mode independently of app defaults.
			// Set the preference before layout and transcript scripts initialize.
			html := strings.Replace(rec.Body.String(), "<head>", `<head><script>localStorage.setItem('openvibely.outputDetail',`+fmt.Sprintf("%q", outputMode)+`);</script>`, 1)
			_, _ = w.Write([]byte(strings.Replace(html, "</body>", runner+"</body>", 1)))
			return
		}
		e.ServeHTTP(w, r)
	}))
	defer server.Close()
	cmd := exec.CommandContext(t.Context(), chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-background-timer-throttling", "--no-first-run", "--window-size=1280,900", server.URL+path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	var outcome string
	// Bound each preview and the final history navigation independently.
	for phase := 0; phase < 3; phase++ {
		select {
		case outcome = <-results:
		case <-time.After(30 * time.Second):
			outcome = fmt.Sprintf("timeout in phase %d", phase)
		}
		if outcome != "preview ready" {
			break
		}
	}
	stopHandlerBrowserProcess(t, cmd)
	require.Equal(t, "pass", outcome, stderr.String())
	require.EqualValues(t, 2, warmRequests.Load(), "both returns should request an embedded thread")
	require.Zero(t, threadRequests.Load(), "a full page load embeds the thread")
}
