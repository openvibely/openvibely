package components

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
)

func TestBrowserFunctional_ChatQueuedSubmissionSnapshots(t *testing.T) {
	chrome := testChromePath(t)
	for _, tc := range []struct {
		name      string
		taskID    string
		steer     bool
		recovery  bool
		checklist bool
		upload    bool
	}{
		{name: "checklist blocked fallback", taskID: "task", steer: true, checklist: true, upload: true},
		{name: "checklist steering", taskID: "task", steer: true, checklist: true},
		{name: "chat sends"}, {name: "chat steering", steer: true}, {name: "task steering", taskID: "task", steer: true},
		{name: "task steering settings recovery", taskID: "task", steer: true, recovery: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var content bytes.Buffer
			agents := []models.LLMConfig{{ID: "a", Name: "First", Provider: models.ProviderOpenAI, Model: "gpt-5.5"}, {ID: "b", Name: "Second", Provider: models.ProviderOpenAI, Model: "gpt-5.5"}}
			sendEndpoint, steerEndpoint := "/send", "/steer"
			if tc.taskID != "" {
				sendEndpoint += "?project_id=project"
				steerEndpoint += "?project_id=project"
			}
			formID := "audit-form"
			if tc.checklist {
				formID = "task-thread-form"
				content.WriteString(`<script src="/task-checklist.js"></script>`)
			}
			err := ChatInputForm(ChatInputFormConfig{FormID: formID, InputID: "message", TargetID: "messages", PostEndpoint: sendEndpoint, SteerEndpoint: steerEndpoint, IsRunning: true, ActiveTurnID: "turn", TaskID: tc.taskID, ProjectID: "project", Agents: agents, SelectedAgentID: "a", ShowModelSelector: true}).Render(context.Background(), &content)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var records []map[string]string
			modelReads := 0
			release := make(chan struct{})
			var once sync.Once
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/task-checklist.js":
					http.ServeFile(w, r, "../../assets/task-checklist.js")
				case "/htmx.js":
					w.Header().Set("Content-Type", "text/javascript")
					_, _ = w.Write(htmx2011)
				case "/conversation/model-settings":
					modelReads++
					if tc.recovery && modelReads == 1 {
						// Use a non-retryable response so the picker sees the failure before recovery.
						http.Error(w, "invalid model settings", http.StatusUnprocessableEntity)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{}`)
				case "/ui/model-favorites":
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{}`)
				case "/release":
					once.Do(func() { close(release) })
				case "/records":
					mu.Lock()
					defer mu.Unlock()
					_ = json.NewEncoder(w).Encode(records)
				case "/send", "/steer":
					if tc.taskID != "" && r.URL.Query().Get("project_id") != "project" {
						http.Error(w, "task request lost project context", http.StatusNotFound)
						return
					}
					_ = r.ParseForm()
					record := map[string]string{"path": r.URL.Path}
					for key := range r.PostForm {
						record[key] = r.PostForm.Get(key)
					}
					mu.Lock()
					records = append(records, record)
					mu.Unlock()
					if record["message"] == "first" || record["checklist_group"] == "desktop" {
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					if r.URL.Path == "/steer" {
						http.Error(w, "turn ended", http.StatusConflict)
						return
					}
					fmt.Fprint(w, `<div>accepted</div>`)
				default:
					fmt.Fprint(w, `<!doctype html><html><head><script src="/htmx.js"></script></head><body data-test-result="pending"><div id="messages"><div data-execution-pair="true" data-exec-status="running" data-exec-id="turn"></div></div>`+content.String()+`<div id="browser-result"></div><script>
(async()=>{
 const steer=`+fmt.Sprint(tc.steer)+`,assert=(ok,msg)=>{if(!ok)throw Error(msg)},wait=()=>new Promise(r=>setTimeout(r,20));
 const until=async(fn)=>{for(let i=0;i<200;i++){if(await fn())return;await wait();}throw Error('timed out waiting for queued requests');};
 try{
 const form=document.getElementById('`+formID+`'),message=form.querySelector('[name=message]'),attachment=form.querySelector('[name=attachment_session_id]'),model=form.querySelector('[name=agent_id]'),effort=form.querySelector('[name=reasoning_effort]');
 await form.querySelector('.chat-model-select')._ovModelState.ready;
 await until(()=>document.readyState==='complete'); // HTMX binds ordinary Chat on DOMContentLoaded.
 const completed=[];
 form.addEventListener('htmx:afterRequest',e=>{if(e.detail.elt===form)completed.push({intent:e.detail.xhr._chatSubmittedIntent,message:e.detail.xhr._chatSubmittedMessage,fallback:e.detail.xhr._chatSubmittedFallbackFromSteer});});
 const send=(text,isSteer=false)=>{message.value=text;message.dispatchEvent(new Event('input',{bubbles:true}));message.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true,metaKey:isSteer&&message.placeholder.includes('⌘'),ctrlKey:isSteer&&!message.placeholder.includes('⌘')}));};
 if(`+fmt.Sprint(tc.checklist)+`){
  window.ovTaskChecklist.receive('task',{revision:1,mutation:'initial',items:['desktop','mobile'].map(id=>({id,title:id,content:'Login',file_group:id}))});
  const choices=form.previousElementSibling.querySelectorAll('.ov-list-toggle');
  choices[0].click();
  send('first',true);
  await until(async()=>((await(await fetch('/records')).json())||[]).length===1);
  if(`+fmt.Sprint(tc.upload)+`){
   form._renderConversationUpload({files:[new File(['draft'],'next.txt')],attachments:[],projectID:'project'});
   await fetch('/release');await until(()=>completed.length===1);
   // Let the deferred fallback attempt run while the next upload is pending.
   await wait();
   assert(message.value==='first'&&choices[0].getAttribute('aria-pressed')==='true','blocked fallback lost draft or selection');
   form._renderConversationUpload({files:[],attachments:[{filename:'next.txt',size:5}],sessionID:'next',projectID:'project'});
   send('first');await until(()=>completed.length===2);
   const records=await(await fetch('/records')).json();
   assert(records.length===2&&records[1].path==='/send'&&records[1].checklist_group==='desktop'&&records[1].message==='> Quoted context\n> Login\n\nfirst','retry missing checklist context: '+JSON.stringify(records));
   assert(choices[0].getAttribute('aria-pressed')==='false','retry did not clear selection');
   send('later steering',true);await until(()=>completed.length===4);
   assert(completed[3].fallback===true,'later steering did not resume');
   document.body.dataset.testResult='pass';return;
  }
  send('first',true);
  choices[1].click();send('first',true);send('first',true);
  await fetch('/release');await until(()=>completed.length>=4);
  const records=await(await fetch('/records')).json();
  assert(JSON.stringify(records.map(r=>[r.path,r.checklist_group]))===JSON.stringify([['/steer','desktop'],['/send','desktop'],['/steer','mobile'],['/send','mobile']]),'one steer and fallback per group: '+JSON.stringify(records));
  document.body.dataset.testResult='pass';return;
 }
 if(`+fmt.Sprint(tc.recovery)+`){
  const picker=form.querySelector('.chat-model-select');
  assert(picker._ovModelState.error,'initial settings lookup failed');
  attachment.value='recovery-attachment';send('recovery message',true);
  await until(()=>completed.length===1&&!picker._ovModelState.error);
  assert(message.value==='recovery message'&&attachment.value==='recovery-attachment','blocked fallback preserves draft and attachment');
  assert(!form._chatNextSubmissionPayload,'blocked fallback clears handoff');
  send('recovery message');await until(()=>completed.length===2);
  send('later steering',true);await until(()=>completed.length===4);
  const records=await(await fetch('/records')).json();
  assert(JSON.stringify(records.map(r=>[r.path,r.message]))===JSON.stringify([['/steer','recovery message'],['/send','recovery message'],['/steer','later steering'],['/send','later steering']]),'steering resumes after settings recovery: '+JSON.stringify(records));
  assert(records[1].attachment_session_id==='recovery-attachment','manual retry preserves attachment');
  assert(completed[3].fallback===true,'later steering retains fallback handling');
  document.body.dataset.testResult='pass';return;
 }
 send('first');await until(async()=>((await(await fetch('/records')).json())||[]).length===1);
 attachment.value='second-attachment';model.value='a';effort.value='high';send('second',steer);
 if(steer)send('second',true); // A duplicate while queued must remain deduplicated.
 attachment.value='third-attachment';model.value='b';effort.value='low';send('third',steer);
 message.value='UNSENT DRAFT';attachment.value='draft-attachment';model.value='a';effort.value='medium';
 await fetch('/release');await until(()=>completed.length===(steer?5:3));
 const records=await(await fetch('/records')).json();
 const expected=steer?[['/send','first'],['/steer','second'],['/send','second'],['/steer','third'],['/send','third']]:[['/send','first'],['/send','second'],['/send','third']];
 assert(records.length===expected.length,'exact request count: '+JSON.stringify(records));
 expected.forEach(([path,text],i)=>{
  const row=records[i];assert(row.path===path&&row.message===text,'request '+i+' preserves path and text: '+JSON.stringify(row));
  assert(completed[i].message===text&&completed[i].intent===(path==='/steer'?'steer':'normal'),'completion metadata matches request '+i);
  if(i){const second=text==='second';assert(row.attachment_session_id===(second?'second-attachment':'third-attachment'),'attachment snapshot '+i);assert(row.agent_id===(second?'a':'b')&&row.reasoning_effort===(second?'high':'low'),'model snapshot '+i);}
  if(steer&&i&&path==='/send')assert(completed[i].fallback===true,'fallback completion marker '+i);
 });
 assert(message.value==='UNSENT DRAFT'&&attachment.value==='draft-attachment'&&model.value==='a'&&effort.value==='medium','unsent draft and settings stay intact');
 assert(!form._chatNextSubmissionPayload,'no leftover handoff snapshot');
 document.body.dataset.testResult='pass';
 }catch(e){document.body.dataset.testResult='fail';document.body.dataset.testError=e.stack;document.getElementById('browser-result').textContent=String(e);await fetch('/release');}
})();</script></body></html>`)
				}
			}))
			defer func() { once.Do(func() { close(release) }); srv.Close() }()
			runHeadlessChromeCDPFixture(t, chrome, srv.URL, tc.name, 1000, 800, 25*time.Second)
		})
	}
}

func TestBrowserFunctional_QueuedSteerUsesRowTurn(t *testing.T) {
	chrome := testChromePath(t)
	base, err := os.ReadFile("../layout/base.templ")
	if err != nil {
		t.Fatal(err)
	}
	_, editor, found := strings.Cut(string(base), "window.setPendingInputPreview = function")
	if !found {
		t.Fatal("missing pending input editor")
	}
	editor, _, _ = strings.Cut(editor, "</script>")
	var rows, live, refreshed, late, promoted, submitted bytes.Buffer
	input := models.ThreadInput{ID: "initial", TaskID: "task", RunExecutionID: "current", InputMode: models.ThreadInputModeQueued}
	waiting := models.ThreadInput{ID: "waiting", TaskID: "task", InputMode: models.ThreadInputModeQueued}
	previous := input
	previous.ID = "previously-enabled"
	previous.RunExecutionID = "previous"
	if err := ChatComposerQueuedInputRowsForTask([]models.ThreadInput{input, waiting, previous}, TaskQueuedSteerEndpoint, "task").Render(context.Background(), &rows); err != nil {
		t.Fatal(err)
	}
	waiting.RunExecutionID = "current"
	bound := waiting
	bound.ID = "waiting-live"
	lateRow := waiting
	lateRow.ID = "late"
	lateRow.RunExecutionID = "previous"
	if err := ChatQueuedInputRowOOBForTask(lateRow.ID, "late message", TaskQueuedSteerEndpoint(lateRow), false, "task", lateRow.RunExecutionID).Render(context.Background(), &late); err != nil {
		t.Fatal(err)
	}
	applied := lateRow
	applied.ID = "already-applied"
	if err := ChatQueuedInputRowOOBForTask(applied.ID, "already running", TaskQueuedSteerEndpoint(applied), false, "task", applied.RunExecutionID).Render(context.Background(), &promoted); err != nil {
		t.Fatal(err)
	}
	lateRow.RunExecutionID = "current"
	if err := ChatQueuedInputRowOOBForTask(lateRow.ID, "just queued", TaskQueuedSteerEndpoint(lateRow), false, "task", lateRow.RunExecutionID).Render(context.Background(), &submitted); err != nil {
		t.Fatal(err)
	}
	lateLive := lateRow
	lateLive.ID = "late-live"
	previous.RunExecutionID = "current"
	if err := ChatComposerQueuedInputRowsForTask([]models.ThreadInput{waiting, bound, lateRow, lateLive, previous}, TaskQueuedSteerEndpoint, "task").Render(context.Background(), &refreshed); err != nil {
		t.Fatal(err)
	}
	if err := TaskThreadLiveEventsScript("task").Render(context.Background(), &live); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmx2011)
		case "/task-mentions.js":
			http.ServeFile(w, r, "../../assets/task-mentions.js")
		case "/submit":
			fmt.Fprint(w, submitted.String())
		case "/promoted":
			fmt.Fprint(w, promoted.String())
		case "/late":
			fmt.Fprint(w, late.String())
		case "/tasks/task/thread/pending-inputs":
			if r.URL.Query().Get("reconnect") == "1" {
				w.Header().Set("X-Active-Turn-ID", "current")
			}
			fmt.Fprint(w, refreshed.String())
		case "/tasks/task/thread/queued/previously-enabled/steer", "/tasks/task/thread/queued/initial/steer", "/tasks/task/thread/queued/live/steer", "/tasks/task/thread/queued/waiting/steer", "/tasks/task/thread/queued/waiting-live/steer",
			"/tasks/task/thread/queued/late/steer", "/tasks/task/thread/queued/late-live/steer":
			if r.Method != http.MethodPost || r.FormValue("expected_turn_id") != "current" || len(r.PostForm) != 0 {
				t.Errorf("unexpected steering request %s with body %v", r.URL, r.PostForm)
			}
			w.WriteHeader(http.StatusNoContent)
		case "/":
			fmt.Fprint(w, `<!doctype html><script src="/htmx.js"></script><script src="/task-mentions.js"></script><body data-test-result="pending">
<div id="task-thread-view" data-task-id="task"><form id="task-thread-form">
<input type="hidden" name="expected_turn_id" value="previous"><textarea name="message">draft</textarea>`+rows.String()+`</form></div>
<script>window.appendPendingThreadInputEditButton = () => {}; window.setPendingInputPreview = function`+editor+`</script>`+live.String()+`
<script>
const liveScript = document.currentScript.previousElementSibling;
window.addEventListener('load', async () => {
  window.dispatchEvent(new CustomEvent('sse-task-event', {detail: {type:'task_thread_input_queued', task_id:'task', pending_input_id:'live', exec_id:'current'}}));
  const steer = id => document.querySelector('#thread-input-' + id + ' button[hx-post*="/steer"]');
  async function clickSteer(id) {
    const button = steer(id);
    if (!button || button.disabled) throw Error('Steer unavailable for ' + id);
    const result = await new Promise(resolve => {
      button.addEventListener('htmx:afterRequest', resolve, {once:true});
      button.click();
    });
    if (result.detail.xhr.status !== 204) throw Error('Steer failed for ' + id);
  }
  try {
    await clickSteer('initial');
    await clickSteer('live');
    window.dispatchEvent(new CustomEvent('sse-task-event', {detail: {type:'task_thread_input_queued', task_id:'task', pending_input_id:'waiting-live'}}));
    const replayRow = document.getElementById('thread-input-waiting').cloneNode(true);
    const waitingHTML = '<div id="pending-thread-inputs" data-task-id="task">' + replayRow.outerHTML + '</div>';
    const original = new Map();
    function rememberDisabled(id) {
      const button = steer(id);
      if (!button?.disabled) throw Error('Expected disabled Steer for ' + id);
      original.set(id, [button.closest('[data-thread-input-id]'), button]);
    }
    async function verifyEnabled(id) {
      const [row, button] = original.get(id);
      for (let i = 0; i < 300 && button.disabled; i++) await new Promise(resolve => setTimeout(resolve, 10));
      if (!row.isConnected || steer(id) !== button) throw Error('Replaced queued row or button for ' + id);
      await clickSteer(id);
    }
    for (const id of ['waiting', 'waiting-live']) rememberDisabled(id);
    // Start a new turn while the previous turn's pending-inputs response is in flight.
    const originalFetch = window.fetch.bind(window);
    let oldReady, releaseOld, turnReads = 0;
    const oldLookup = new Promise(resolve => { oldReady = resolve; });
    const holdOld = new Promise(resolve => { releaseOld = resolve; });
    window.fetch = async (url, options) => {
      const response = await originalFetch(url, options);
      if (!String(url).includes('/thread/pending-inputs') || ++turnReads !== 1) return response;
      const oldRows = (await response.text()).replaceAll('expected_turn_id=current', 'expected_turn_id=previous');
      oldReady();
      await holdOld;
      return new Response(oldRows);
    };
    const start = exec_id => window.dispatchEvent(new CustomEvent('sse-task-event', {detail: {type:'task_thread_execution_started', task_id:'task', exec_id}}));
    const enabled = steer('previously-enabled');
    if (!enabled || enabled.disabled || !enabled.getAttribute('hx-post').includes('expected_turn_id=previous')) throw Error('Expected enabled Steer for previous turn');
    start('previous');
    await oldLookup;
    start('current');
    if (!enabled.disabled) throw Error('Stale Steer remained clickable during the turn change');
    releaseOld();
    await verifyEnabled('waiting');
    await verifyEnabled('waiting-live');
    if (steer('previously-enabled') !== enabled) throw Error('Replaced the enabled Steer button');
    await clickSteer('previously-enabled');
    if (turnReads !== 2) throw Error('Expected a fresh lookup after the turn changed');
    window.fetch = originalFetch;
    // The next execution starts with no rows mounted. Neither arrival should replace the queue.
    const queue = document.getElementById('pending-thread-inputs');
    queue.replaceChildren();
    window.dispatchEvent(new CustomEvent('sse-task-event', {detail: {type:'task_thread_execution_started', task_id:'task', exec_id:'current'}}));
    // Mount the transcript and rerun the live script with the start event buffered.
    if (!window._pendingTaskThreadLiveEvents.task) throw Error('Missing buffered start');
    document.getElementById('task-thread-view').insertAdjacentHTML('beforeend', '<div id="task-thread-messages"><div data-exec-id="current"></div></div>');
    queue.append(replayRow);
    original.set('waiting', [replayRow, steer('waiting')]);
    const remount = document.createElement('script');
    remount.textContent = liveScript.textContent;
    document.body.append(remount);
    await verifyEnabled('waiting');
    replayRow.remove();
    // Several live rows mounted together should share a single pending-inputs lookup.
    let lookups = 0, started, release;
    const firstLookup = new Promise(resolve => { started = resolve; });
    const holdResponse = new Promise(resolve => { release = resolve; });
    window.fetch = async (url, options) => {
      const response = originalFetch(url, options);
      if (String(url).includes('/thread/pending-inputs') && ++lookups === 1) {
        started();
        await holdResponse;
      }
      return response;
    };
    const batch = ['waiting', 'waiting-live', 'late-live'];
    for (const id of batch) {
      window.dispatchEvent(new CustomEvent('sse-task-event', {detail: {type:'task_thread_input_queued', task_id:'task', pending_input_id:id, exec_id:id === 'late-live' ? 'previous' : ''}}));
      rememberDisabled(id);
    }
    await firstLookup;
    // Hold the first batch until a later row has mounted from the HTMX response.
    const mounted = new Promise(resolve => document.body.addEventListener('htmx:afterSettle', resolve, {once:true}));
    await htmx.ajax('POST', '/late', {target:'#task-thread-form', swap:'none'});
    await mounted;
    rememberDisabled('late');
    if (lookups !== 1) throw Error('Expected one pending-inputs lookup, got ' + lookups);
    release();
    for (const id of batch) await verifyEnabled(id);
    await verifyEnabled('late');
    if (lookups !== 2) throw Error('A later batch must request fresh turn IDs');
    if (!queue.isConnected || queue.children.length !== batch.length + 1) throw Error('Replaced or duplicated pending inputs');
    // The applied event can beat the original send response to the browser.
    window.fetch = originalFetch;
    const kept = steer('waiting');
    window.dispatchEvent(new CustomEvent('sse-task-event', {detail:{type:'task_thread_input_applied', task_id:'task', pending_input_id:'already-applied', exec_id:'current'}}));
    const staleMounted = new Promise(resolve => document.body.addEventListener('htmx:oobAfterSwap', resolve, {once:true}));
    await htmx.ajax('POST', '/promoted', {target:'#task-thread-form', swap:'none'});
    await staleMounted;
    for (let i = 0; i < 100 && steer('already-applied'); i++) await new Promise(resolve => setTimeout(resolve, 10));
    if (document.getElementById('thread-input-already-applied')) throw Error('Promoted message still displayed as queued');
    if (!queue.isConnected || steer('waiting') !== kept || queue.children.length !== batch.length + 1) throw Error('Changed unrelated queue rows');
    // Miss a turn change while disconnected. Reconcile before HTMX processes the rows.
    queue.replaceChildren();
    document.querySelector('#task-thread-messages [data-exec-id]').dataset.execId = 'previous';
    start('previous');
    const waitForQueue = queue => new Promise(resolve => {
      document.body.addEventListener('htmx:afterSettle', function settled() {
        if (queue.isConnected || !steer('waiting')) return;
        document.body.removeEventListener('htmx:afterSettle', settled);
        resolve();
      });
    });
    let reconnectAttempts = 0;
    window.fetch = (url, options) => {
      if (String(url).includes('reconnect=1') && ++reconnectAttempts === 1) {
        return Promise.reject(new TypeError('Network unavailable'));
      }
      return originalFetch(url, options);
    };
    const reconnected = waitForQueue(queue);
    window.dispatchEvent(new CustomEvent('sse-live-connected', {detail:{reconnected:true}}));
    await reconnected;
    window.fetch = originalFetch;
    if (reconnectAttempts !== 2) throw Error('Expected one network retry on reconnect');
    await clickSteer('waiting');
    // The recovered turn must also protect rows that arrive after reconnect.
    document.getElementById('thread-input-late-live').remove();
    window.dispatchEvent(new CustomEvent('sse-task-event', {detail: {type:'task_thread_input_queued', task_id:'task', pending_input_id:'late-live', exec_id:'previous'}}));
    rememberDisabled('late-live');
    await verifyEnabled('late-live');
    // An applied event during reconnect invalidates the snapshot, even on the same turn.
    const offlineQueue = document.getElementById('pending-thread-inputs');
    offlineQueue.replaceChildren();
    document.querySelector('#task-thread-messages [data-exec-id]').dataset.execId = 'current';
    let reconnectReads = 0;
    window.fetch = async (url, options) => {
      if (String(url).includes('reconnect=1') && ++reconnectReads === 1) {
        for (const id of ['applied-1', 'applied-2']) {
          window.dispatchEvent(new CustomEvent('sse-task-event', {detail: {type:'task_thread_input_applied', task_id:'task', pending_input_id:id, exec_id:'current'}}));
        }
        return new Response('<div id="pending-thread-inputs" data-task-id="task"></div>');
      }
      return originalFetch(url, options);
    };
    window.dispatchEvent(new CustomEvent('sse-live-connected', {detail:{reconnected:true}}));
    await waitForQueue(offlineQueue);
    window.fetch = originalFetch;
    if (reconnectReads !== 2) throw Error('Expected one fresh queue request after live events, got ' + reconnectReads);
    await clickSteer('waiting');
    // A local send appends its row through HTMX without a live queue event.
    for (const trigger of ['reconnect', 'task_status_changed', 'task_category_changed']) {
      const localQueue = document.getElementById('pending-thread-inputs');
      document.getElementById('thread-input-late').remove();
      const staleHTML = localQueue.outerHTML;
      let releaseSnapshot, localReads = 0;
      window.fetch = (url, options) => {
        if (String(url).includes('reconnect=1') && ++localReads === 1) {
          return new Promise(resolve => { releaseSnapshot = () => resolve(new Response(staleHTML, {headers:{'X-Active-Turn-ID':'current'}})); });
        }
        return originalFetch(url, options);
      };
      const localRefresh = waitForQueue(localQueue);
      if (trigger === 'reconnect') {
        window.dispatchEvent(new CustomEvent('sse-live-connected', {detail:{reconnected:true}}));
      } else {
        window.dispatchEvent(new CustomEvent('sse-task-event', {detail:{type:trigger, task_id:'task'}}));
      }
      await htmx.ajax('POST', '/submit', {target:'#task-thread-form', swap:'none'});
      if (!steer('late')) throw Error('Local submission did not display the queued message');
      if (!releaseSnapshot) throw Error(trigger + ' bypassed the guarded queue refresh');
      releaseSnapshot();
      await localRefresh;
      window.fetch = originalFetch;
      if (!steer('late')) throw Error(trigger + ' response erased the newly queued message');
      if (localReads !== 2) throw Error('Expected one fresh queue request after submission, got ' + localReads);
      await clickSteer('late');
    }
    // Save through the editor while a status refresh still holds the old text.
    const editQueue = document.getElementById('pending-thread-inputs');
    const preview = () => document.querySelector('#thread-input-late [data-pending-input-content]');
    let releaseEditSnapshot, editReads = 0, saved = 'original';
    window.fetch = (url, options) => {
      if (url === '/thread-inputs/late/edit-hold') return Promise.resolve(Response.json({content:saved}));
      if (url === '/thread-inputs/late/edit') {
        saved = options.body.get('content');
        return Promise.resolve(Response.json({content:saved}));
      }
      if (String(url).includes('reconnect=1')) {
        const copy = editQueue.cloneNode(true);
        window.setPendingInputPreview(copy.querySelector('#thread-input-late [data-pending-input-content]'), saved);
        const snapshot = new Response(copy.outerHTML, {headers:{'X-Active-Turn-ID':'current'}});
        if (++editReads === 1) return new Promise(resolve => { releaseEditSnapshot = () => resolve(snapshot); });
        return Promise.resolve(snapshot);
      }
      return originalFetch(url, options);
    };
    const editedRefresh = waitForQueue(editQueue);
    window.dispatchEvent(new CustomEvent('sse-task-event', {detail:{type:'task_status_changed', task_id:'task'}}));
    const project = document.createElement('input');
    project.type = 'hidden'; project.name = '_project_id'; project.value = 'local';
    document.getElementById('task-thread-form').append(project);
    await window.editPendingThreadInput(document.querySelector('#thread-input-late [aria-label="Edit message"]'));
    const dialog = document.getElementById('pending-input-editor');
    const draft = 'revised [Remote](ov://task/r-1234567890abcdef-peer/t3)';
    const textarea = dialog.querySelector('textarea');
    textarea.value = draft;
    window.ovTaskMentions.sync(textarea);
    window.openVibelySharedProjects = {local:['local']};
    await dialog.querySelector('form').onsubmit({preventDefault(){}});
    if (!dialog.open || saved !== 'original' || textarea.value !== draft) throw Error('Disconnected edit lost the draft or submitted it');
    window.openVibelySharedProjects.local.push('r-1234567890abcdef-peer');
    await dialog.querySelector('form').onsubmit({preventDefault(){}});
    if (saved !== 'revised [Remote](ov://task/peer/r-1234567890abcdef-t3)') throw Error('Incorrect queued mention: ' + saved);
    releaseEditSnapshot();
    await editedRefresh;
    window.fetch = originalFetch;
    if (preview().textContent !== 'revised @Remote' || editReads !== 2) throw Error('Stale refresh overwrote edit: ' + preview().textContent + ', reads=' + editReads);
    await clickSteer('late');
    // Promotion changes the turn before the worker is ready. The queue still
    // returns a disabled row until the running event triggers a fresh lookup.
    const waiting = steer('waiting');
    waiting.setAttribute('hx-post', '/tasks/task/thread/queued/waiting/steer?expected_turn_id=previous');
    const lookupDone = new Promise(resolve => {
      window.fetch = (url, options) => {
        if (!String(url).includes('/thread/pending-inputs')) return originalFetch(url, options);
        setTimeout(resolve, 0);
        return Promise.resolve(new Response(waitingHTML));
      };
    });
    start('current');
    rememberDisabled('waiting');
    await lookupDone;
    window.fetch = originalFetch;
    if (!waiting.disabled) throw Error('Steer enabled before worker admission');
    // A transient failure at worker admission must recover without another event.
    let admissionReads = 0;
    window.fetch = (url, options) => {
      if (String(url).includes('/thread/pending-inputs') && ++admissionReads === 1) {
        return Promise.resolve(new Response('', {status: 503}));
      }
      return originalFetch(url, options);
    };
    window.dispatchEvent(new CustomEvent('sse-task-event', {detail:{type:'task_thread_execution_running', task_id:'task', exec_id:'current'}}));
    await verifyEnabled('waiting');
    window.fetch = originalFetch;
    if (admissionReads !== 2) throw Error('Expected one retry after 503, got ' + admissionReads);
    document.body.dataset.testResult = 'pass';
  } catch (e) {
    document.body.dataset.testError = e.stack;
    document.body.dataset.testResult = 'fail';
  }
});</script>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	runHeadlessChromeCDPFixture(t, chrome, srv.URL, "queued steer turn", 1000, 800, 10*time.Second)
}
