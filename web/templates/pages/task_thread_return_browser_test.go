package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_TaskThreadReturnPaintsAtBottom(t *testing.T) {
	testThreadReturn(t, false, false, false)
}

func TestBrowserFunctional_ChatReturnPaintsAtBottom(t *testing.T) {
	testThreadReturn(t, true, false, false)
}

func TestBrowserFunctional_RunningTaskReturnPaintsAtBottom(t *testing.T) {
	testThreadReturn(t, false, true, false)
}

func TestBrowserFunctional_RunningChatReturnPaintsAtBottom(t *testing.T) {
	testThreadReturn(t, true, true, false)
}

// The earlier-messages loader carries runtime state that must not defeat transcript preservation.
func TestBrowserFunctional_TaskThreadWithEarlierReturnPaintsAtBottom(t *testing.T) {
	testThreadReturn(t, false, false, true)
}

func TestBrowserFunctional_ChatWithEarlierReturnPaintsAtBottom(t *testing.T) {
	testThreadReturn(t, true, false, true)
}

func testThreadReturn(t *testing.T, chat, running, earlier bool) {
	t.Helper()
	runPage := isolatedFixturePages(t, chatNavigationChromePath(t), "thread-return")
	for _, mode := range []string{"full", "compact"} {
		t.Run(mode, func(t *testing.T) { testThreadReturnMode(t, chat, running, earlier, mode, runPage) })
	}
}

func testThreadReturnMode(t *testing.T, chat, running, earlier bool, mode string, runPage func(*testing.T, string, func(*composerFocusCDP))) {
	t.Helper()
	// The paint signal and request may arrive in either order. Never let a
	// previous navigation release a later refresh.
	var markup fixtureMarkup
	var paints sync.Map
	gate := func(id string) chan struct{} {
		ch, _ := paints.LoadOrStore(id, make(chan struct{}))
		return ch.(chan struct{})
	}
	projects := []models.Project{{ID: "one", Name: "One"}, {ID: "two", Name: "Two"}}
	var updated, earlierRequests atomic.Int32
	// Keep offscreen rows for scroll restoration and virtual rendering. The
	// earlier-loader case intentionally fits entirely inside the viewport.
	const response = "A formatted **response**.\n\n[Using tool: shell | echo example]\n[Tool shell done]\nresult\n[/Tool]\n"
	repeats := 24
	if earlier {
		repeats = 1
	}
	output := strings.Repeat(response, repeats) + "Final answer"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/painted" {
			close(gate(r.URL.Query().Get("id")))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Query().Get("before") != "" {
			earlierRequests.Add(1)
		}
		if r.URL.Path == "/advance" {
			updated.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/tasks/")
		if chat && r.URL.Path == "/chat" {
			id = r.URL.Query().Get("project_id")
		}
		id = strings.TrimSuffix(id, "/thread")
		if id != "one" && id != "two" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		task := &models.Task{ID: id, ProjectID: id, Title: id, Status: models.StatusCompleted, Category: models.CategoryCompleted}
		executions := []models.Execution{{ID: "exec-" + id, TaskID: id, Status: models.ExecCompleted, PromptSent: "Read the project", Output: output, StartedAt: time.Unix(1, 0)}}
		revision := updated.Load()
		if revision > 0 && id == "one" {
			executions[0].Output += "\n\nUpdated server answer" + strings.Repeat(".", int(revision))
		}
		if running {
			executions[0].Status = models.ExecRunning
			task.Status = models.StatusRunning
		}
		ctx := layout.WithUIPreferences(layout.WithDesktopMode(r.Context(), true), layout.UIPreferences{PinnedProjectIDs: []string{"one", "two"}, ProjectLocations: `{"one":"/tasks/one?project_id=one","two":"/tasks/two?project_id=two"}`})
		key := fmt.Sprintf("%s/%d", id, revision)
		if r.Header.Get("HX-Request") == "true" && (chat || r.Header.Get("X-OpenVibely-Thread-Refresh") == "true") {
			id := r.Header.Get("X-Fixture-Paint")
			if id == "" {
				t.Errorf("missing paint gate for %s", r.URL)
				return
			}
			select {
			case <-gate(id):
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Second):
				t.Errorf("missing paint for %s", r.URL)
				return
			}
		}
		if chat {
			ctx = layout.WithUIPreferences(ctx, layout.UIPreferences{PinnedProjectIDs: []string{"one", "two"}, ProjectLocations: `{"one":"/chat?project_id=one","two":"/chat?project_id=two"}`})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Header.Get("HX-Request") == "true" {

				markup.serve(t, w, "chat/"+key, ctx, ChatContent(nil, executions, id, nil, nil, nil, false, earlier, 30))
			} else {
				_ = Chat(projects, id, nil, executions, nil, nil, nil, false, earlier, 30).Render(ctx, w)
			}
			return
		}
		thread := components.TaskThreadView(task, executions, nil, nil, nil, nil, earlier, 30)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if strings.HasSuffix(r.URL.Path, "/thread") {
			markup.serve(t, w, "thread/"+key, r.Context(), thread)
			return
		}
		if r.Header.Get("HX-Request") == "true" {
			if r.Header.Get("X-OpenVibely-Thread-Refresh") == "true" {

				markup.serve(t, w, "refresh/"+key, r.Context(), TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "chat", nil, thread))
			} else {
				_ = TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "chat", nil).Render(r.Context(), w)
			}
			return
		}
		_ = TaskDetailPage(projects, task, nil, nil, nil, nil, nil, nil, "chat", nil).Render(layout.WithUIPreferences(layout.WithDesktopMode(r.Context(), true), layout.UIPreferences{PinnedProjectIDs: []string{"one", "two"}, ProjectLocations: `{"one":"/tasks/one?project_id=one","two":"/tasks/two?project_id=two"}`}), w)
	}))
	defer server.Close()
	entry := "/tasks/one?project_id=one"
	if chat {
		entry = "/chat?project_id=one"
	}
	runPage(t, server.URL+entry, func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1600, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("display preferences", `String(document.readyState==='complete' && !!window.openVibelyDisplay)`, "true")
		b.evaluate(`window.openVibelyDisplay.set('output', '` + mode + `'); 'ok'`)
		marker := ".stream-tool"
		if mode == "compact" {
			marker = ".stream-activity-summary"
		}
		b.waitFor("rendered transcript", `String(!!document.querySelector('#task-thread-messages `+marker+`, #chat-messages `+marker+`') && !document.querySelector('#task-thread-messages, #chat-messages').hasAttribute('data-transcript-hydrating'))`, "true")
		runningJS := "false"
		if running {
			runningJS = "true"
		}
		earlierJS := "false"
		if earlier {
			earlierJS = "true"
		}
		result := b.evaluateAwait(`(async()=>{
 const paint=()=>new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
 // Keep real HTMX requests in flight through the cached paint and any
 // scroll input from the caller, including on a slow renderer.
 let ticket=0;
 document.addEventListener('htmx:beforeRequest',event=>{
  const path=new URL(event.detail.requestConfig.path,location.href).pathname;
  if(!/^\/(chat|tasks\/(one|two))$/.test(path))return;
  const id=++ticket;
  event.detail.xhr.setRequestHeader('X-Fixture-Paint',String(id));
  paint().then(paint).then(()=>fetch('/painted?id='+id));
 });
 const messages=()=>document.querySelector('#task-thread-messages, #chat-messages');
 if(!` + earlierJS + ` && messages().scrollHeight-messages().clientHeight<=280)throw Error('Transcript must allow reading 280px above bottom without reaching the top');
 const trace=[];
 // Supply a complete retained index while exercising the real page replacement.
 window.createPromptHistory=messages=>({ready:true,items:Array.from({length:80},(_,i)=>({label:'Prompt',id:i===79?'exec-'+(messages.closest('#task-thread-view')?.dataset.taskId||messages.closest('#chat-page-root')?.dataset.projectId):'older-'+i})),destroy(){}});
 let railSeen=false,railBlink=false;

 // Exercise asynchronous hydration while the server refresh is on screen.
 const renderVisible=window.renderVisibleChatRows;
 window.renderVisibleChatRows=async function(...args){
  if(document.querySelector('[data-thread-refresh-preview]'))await paint();
  return renderVisible.apply(this,args);
 };
 let recording=false,seenVisible=false,blink=false,stopped=false,unsafePreview=false,overlap=false,missingFade=false;
 const transcripts=new Set();
 let missingCaret=false,railMismatch=false,expectedRail=null;
 let cachedFrames=0,blankFrames=0,missingText=false;
 function frame(){
  if(stopped)return;
  const m=messages();
  if(recording&&m&&m.clientHeight&&(document.getElementById('task-thread-view')?.dataset.taskId||document.getElementById('chat-page-root')?.dataset.projectId)==='one'){
   const preview=document.querySelector('[data-thread-refresh-preview]');
   if(preview && getComputedStyle(m).opacity !== '0' && m.checkVisibility({visibilityProperty:true}))overlap=true;
   if(preview){
    const fade=document.querySelector('[data-thread-refresh-fade]');
    const expected=getComputedStyle(m.parentElement,'::after');
    if(!fade || getComputedStyle(fade).backgroundImage!==expected.backgroundImage || getComputedStyle(fade).height!==expected.height)missingFade=true;
   }
   if(preview && (preview.querySelector('[id], [data-exec-id], [data-raw-content], script, iframe') || !preview.inert))unsafePreview=true;
   const liveRail=m.parentElement.querySelector('[data-prompt-navigation]');
   const railVisible=!!document.querySelector('[data-thread-rail-preview]')||!!(liveRail?.checkVisibility({visibilityProperty:true})&&liveRail.dataset.rail==='true');
   if(railVisible)railSeen=true;else if(railSeen)railBlink=true;
   const visible=(m.checkVisibility({visibilityProperty:true})&&getComputedStyle(m).opacity!=='0')||!!preview;
   // Check the first frame too. A fast switch can hide the cached transcript
   // before the live page has ever painted, which the blink check misses.
   if(m.id==='task-thread-messages'){
    if(!visible)blankFrames++;
    if(!preview && visible){
     cachedFrames++;
     const label=m.querySelector('.stream-activity-summary');
     if(label?.getAttribute('aria-expanded')==='false' && !label.querySelector('.tool-disclosure-caret svg path'))missingCaret=true;
     if(expectedRail){
      const rail=liveRail?.querySelector('.ov-prompt-rail');
      if(!rail || getComputedStyle(rail).maskImage!==expectedRail.mask || rail.scrollTop!==expectedRail.scroll ||
         Math.abs(rail.getBoundingClientRect().top-expectedRail.top)>0.1)railMismatch=true;
     }
     if(!m.innerText.includes('Final answer'))missingText=true;
    }
   }
   if(visible&&!preview)transcripts.add(m);
   if(visible)seenVisible=true;else if(seenVisible)blink=true;
   trace.push({visible,distance:preview ? preview.scrollHeight-preview.clientHeight-preview.scrollTop : m.scrollHeight-m.clientHeight-m.scrollTop});
  }
  requestAnimationFrame(frame);
 }
 async function switchTo(id){
  document.querySelector('[data-project-tab="'+id+'"]').click();
  let deadline=performance.now()+5000;
  while(new URLSearchParams(location.search).get('project_id')!==id||window.openVibelyProtectedProjectID){
   if(performance.now()>deadline)throw Error('Project switch did not finish: '+id);
   await paint();
  }
  // Navigation and transcript hydration are separate asynchronous phases.
  deadline=performance.now()+5000;
  while(!messages() || messages().hasAttribute('data-transcript-hydrating')){
   if(performance.now()>deadline)throw Error('Transcript did not become ready: '+id);
   await paint();
  }
  await paint();await paint();
 }
 requestAnimationFrame(frame);
 try {
  // Leave while reading, first for an uncached destination, then a retained one.
  if(messages().id==='task-thread-messages'&&!` + earlierJS + `){
   for(const warm of [false,true]){
    const original=messages();
    original.dispatchEvent(new WheelEvent('wheel',{deltaY:-280,bubbles:true}));
    original.scrollTop-=280;
    resolveScrollTracker('scrollTracker_'+original.id,original).flushPendingScrollIntent();
    await paint();
    const top=original.scrollTop;
    const offset=(m,row)=>row.getBoundingClientRect().top-m.getBoundingClientRect().top;
    const row=Array.from(original.querySelectorAll('[data-chat-lazy-row]:not([data-virtual-chat-row])')).find(n=>offset(original,n)>=0);
    const rowTop=row&&offset(original,row);
    if(original.scrollHeight-original.clientHeight-top<275)throw Error('Failed to scroll up');
    await switchTo('two');
    if(warm)await fetch('/advance');
    // HTMX mounts the cached page before sending the refresh. Hold that
    // request so a slow paint cannot race the server replacing the page.
    let release;
    const restored=new Promise(resolve=>{release=resolve});
    function holdRefresh({detail:{target,xhr}}){
     if(target.id!=='main-content')return;
     const send=xhr.send.bind(xhr);
     xhr.send=(...args)=>restored.then(()=>send(...args));
    }
    document.addEventListener('htmx:beforeSend',holdRefresh);
    const returning=switchTo('one');
    document.removeEventListener('htmx:beforeSend',holdRefresh);
    try {
     await paint();
     if(messages()!==original||Math.abs(original.scrollTop-top)>3)throw Error('Reading position lost on restore '+JSON.stringify({warm,top,actual:original.scrollTop}));
    } finally {release();}
    await returning;
    const current=messages();
    const sameRow=row&&current.querySelector('[data-chat-lazy-row="'+row.dataset.chatLazyRow+'"]');
    const drift=row?(sameRow?offset(current,sameRow)-rowTop:Infinity):current.scrollTop-top;
    if(Math.abs(drift)>3)throw Error('Reading position lost on refresh '+JSON.stringify({warm,top,actual:current.scrollTop,drift}));
    current.dispatchEvent(new WheelEvent('wheel',{deltaY:500,bubbles:true}));
    current.scrollTop=current.scrollHeight;
    resolveScrollTracker('scrollTracker_'+current.id,current).flushPendingScrollIntent();
    await paint();
   }
  }
  for(let i=0;i<3;i++){
   const rail=messages().parentElement.querySelector('[data-prompt-navigation][data-rail=true] .ov-prompt-rail');
   expectedRail=rail && {mask:getComputedStyle(rail).maskImage,scroll:rail.scrollTop,top:rail.getBoundingClientRect().top};
   await switchTo('two');
   seenVisible=false;railSeen=false;recording=true;transcripts.clear();
   await switchTo('one');recording=false;
   // Each visit must paint. Earlier frames can mask an entirely hidden later return.
   if(!seenVisible)throw Error('No visible frame on return '+(i+1));
   if(!messages().textContent.includes('Final answer'))throw Error('Lost preserved output');
   if(` + earlierJS + ` && !messages().querySelector('[data-earlier-loader]'))throw Error('Missing earlier-messages loader');
   if(!` + runningJS + ` && transcripts.size>1)throw Error('Unchanged server refresh replaced the visible transcript');
  }
  if(messages().id==='task-thread-messages' && (!cachedFrames||blankFrames||missingText))
   throw Error('Missing cached task content '+JSON.stringify({cachedFrames,blankFrames,missingText}));
  if(blink)throw Error('Visible cached transcript was hidden again during server refresh');
  const bad=trace.filter(x=>x.visible&&Math.abs(x.distance)>3);
  if(bad.length)throw Error('Visible return frames away from bottom: '+JSON.stringify(bad));
  if(!trace.some(x=>x.visible))throw Error('No visible return frames');
  // A changed server transcript must still replace the cached snapshot.
  await switchTo('two');await fetch('/advance');seenVisible=false;railSeen=false;recording=true;await switchTo('one');recording=false;
  if(missingCaret||railMismatch)throw Error('Preview lost presentation '+JSON.stringify({missingCaret,railMismatch}));
  if(blink)throw Error('Changed refresh flickered');
  if(overlap)throw Error('Live transcript overlapped refresh preview');
  if(missingFade)throw Error('Refresh preview lost header fade');
  if(railBlink)throw Error('Cached rail disappeared during authoritative refresh');
  if(!` + earlierJS + `&&!railSeen)throw Error('Rail never appeared');
  if(unsafePreview)throw Error('Preview retained active transcript identity');
  if(trace.some(x=>x.visible&&Math.abs(x.distance)>3))throw Error('Refresh moved the visible transcript');
  if(document.querySelector('[data-thread-refresh-preview], [data-thread-rail-preview], [data-thread-rail-handoff], [data-thread-transcript-handoff], [data-thread-refresh-fade]'))throw Error('Refresh preview was not released');
  if(!messages().textContent.includes('Updated server answer'))throw Error('Kept stale transcript');
  // Leave while a replacement is still rendering: no static preview or
  // renderer waiter may survive the next project navigation.
  await switchTo('two');await fetch('/advance');
  let release;
  const gate=new Promise(resolve=>{release=resolve});
  window.renderVisibleChatRows=async function(...args){
   if(document.querySelector('[data-thread-refresh-preview]'))await gate;
   return renderVisible.apply(this,args);
  };
  document.querySelector('[data-project-tab="one"]').click();
  let deadline=performance.now()+5000;
  try {
   while(!document.querySelector('[data-thread-refresh-preview]')){
    if(performance.now()>deadline)throw Error('Missing preview during blocked hydration');
    await paint();
   }
   const departingPreview=document.querySelector('[data-thread-refresh-preview]');
   const departingRail=document.querySelector('[data-thread-rail-preview]');
   if(!` + earlierJS + `&&!departingRail)throw Error('Missing rail during blocked hydration');
   document.querySelector('[data-project-tab="two"]').click();
   deadline=performance.now()+5000;
   while(new URLSearchParams(location.search).get('project_id')!=='two'||window.openVibelyProtectedProjectID){
    if(performance.now()>deadline)throw Error('Could not leave hydrating thread');
    await paint();
   }
   if(departingPreview.isConnected||departingRail?.isConnected)throw Error('Navigation retained stale preview');
  } finally {release();}
  deadline=performance.now()+5000;
  while(document.querySelector('[data-thread-refresh-preview]')){
   if(performance.now()>deadline)throw Error('Destination preview did not finish');
   await paint();
  }
  // A native scroll on the restored page must survive the authoritative refresh.
  if(messages().id==='task-thread-messages'&&!` + earlierJS + `){
   await switchTo('one');const original=messages();await switchTo('two');
   const returning=switchTo('one');
   const until=performance.now()+4000;
   while(messages()!==original){
    if(performance.now()>until)throw Error('Missing retained page');
    await new Promise(resolve=>setTimeout(resolve,2));
   }
   for(const deltaY of [-60,-90]){
    original.dispatchEvent(new WheelEvent('wheel',{deltaY,bubbles:true}));
    original.scrollTop+=deltaY;
    resolveScrollTracker('scrollTracker_'+original.id,original).flushPendingScrollIntent();
   }
   await returning;
   const m=messages(),distance=m.scrollHeight-m.scrollTop-m.clientHeight;
   if(Math.abs(distance-150)>3)throw Error('Unexpected scroll distance '+distance);
  }
  return 'pass';
 } finally {stopped=true;window.renderVisibleChatRows=renderVisible;}
})()`)
		if result != "pass" {
			t.Fatal(result)
		}
		if n := earlierRequests.Load(); n != 0 {
			t.Fatalf("opening a short thread requested earlier messages %d times without user scrolling", n)
		}
	})
}
