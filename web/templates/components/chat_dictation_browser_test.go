package components

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	templateui "github.com/openvibely/openvibely/web/templates"
)

func TestBrowserComponent_ComposerDictationErrors(t *testing.T) {
	chrome := testChromePath(t)
	var form bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{FormID: "chat-form", InputID: "message-input", PostEndpoint: "/chat/send", TargetID: "chat-messages"}).Render(context.Background(), &form); err != nil {
		t.Fatal(err)
	}
	var tooltips bytes.Buffer
	if err := templateui.Tooltips().Render(context.Background(), &tooltips); err != nil {
		t.Fatal(err)
	}
	fixture := `<!doctype html><style>.hidden {display:none}</style><body data-test-result="pending"><div id="browser-result"></div><div id="chat-messages"></div>
<script>
let current, failStart = false, errors = [];
window.alert = () => errors.push('unexpected alert');
window.showToast = (text, status) => errors.push(status + ': ' + text);
window.webkitSpeechRecognition = undefined;
const calls = [];
if (location.search === '?mac') window.webkit = {messageHandlers: {ovDictation: {postMessage: data => calls.push(data)}}};
window.SpeechRecognition = location.search ? undefined : class {
 constructor() { current = this; }
 start() { if (failStart) throw new Error('failed'); }
 stop() {}
};
</script><div data-task-pane-slot>` + form.String() + `</div>` + tooltips.String() + `<script>
window.addEventListener('load', async () => {
 try {
  const mic = document.querySelector('.stt-btn');
  function check(expected) {
   if (mic.classList.contains('stt-recording')) throw Error('still recording');
   if (errors.length !== (expected ? 1 : 0) || (expected && !errors[0].startsWith('error: ' + expected))) {
    throw Error('expected ' + expected + ', got ' + JSON.stringify(errors));
   }
   errors = [];
  }
  if (location.search === '?mac') {
   const input = document.querySelector('#message-input');
   let submits = 0;
   input.form.requestSubmit = () => submits++;
   input.value = 'before after';
   input.setSelectionRange(6, 6);
   const emit = (id, kind, value) => window.dispatchEvent(new CustomEvent('ov-dictation', {detail:{id,kind,value}}));
   mic.click();
   const start = calls[0];
   if (start.action !== 'start' || !start.language) throw Error('native start missing');
   emit(start.id, 'partial', 'some');
   emit(start.id, 'partial', 'some words');
   if (input.value !== 'before some words after') throw Error(input.value);
   mic.click();
   if (calls[1].action !== 'finish' || calls[1].id !== start.id) throw Error('native finish missing');
   check('');
   emit(start.id, 'final', 'some more words');
   await new Promise(resolve => setTimeout(resolve, 600));
   if (submits) throw Error('manual stop sent the message');
   if (input.value !== 'before some more words after' || calls.at(-1).action !== 'stop') throw Error('lost final words');
   mic.click();
   const editing = calls.at(-1).id;
   mic.click();
   input.value = 'edited';
   emit(editing, 'final', 'late words');
   if (input.value !== 'edited') throw Error('overwrote edits');
   check('');
   for (const [code, permission] of [['speech-denied','Speech Recognition'],['microphone-denied','Microphone']]) {
    mic.click();
    emit(start.id, 'final', 'stale');
    if (input.value !== 'edited') throw Error('late result');
    emit(calls.at(-1).id, 'error', code);
    check('Allow OpenVibely in System Settings → Privacy & Security → ' + permission);
   }
   const wait = ms => new Promise(resolve => setTimeout(resolve, ms));
   input.value = '';
   mic.click();
   const early = calls.at(-1).id;
   emit(early, 'partial', 'hello');
   const tip = document.getElementById('ov-shared-tooltip');
   function checkCountdown(seconds) {
    if (tip.hidden || !tip.getClientRects().length || tip.textContent !== 'Auto-send in ' + seconds + 's...') {
     throw Error('expected visible countdown ' + seconds + ', got ' + tip.textContent);
    }
   }
   mic.dispatchEvent(new PointerEvent('pointerover', {bubbles:true}));
   await wait(600);
   checkCountdown(2);
   await wait(400);
   emit(early, 'final', 'hello world');
   await wait(700);
   checkCountdown(1);
   if (submits) throw Error('sent before silence deadline');
   await wait(500);
   if (submits !== 1 || input.value !== 'hello world') throw Error('missed original deadline');
   check('');
   mic.click();
   emit(calls.at(-1).id, 'final', 'cancel');
   mic.click();
   check('');
   mic.click();
   emit(calls.at(-1).id, 'final', 'revise');
   input.value = 'my edit';
   input.dispatchEvent(new Event('input', {bubbles:true}));
   check('');
   if (input.value !== 'my edit') throw Error('lost edit');
   const pane = mic.closest('[data-task-pane-slot]');
   for (const [kind, attr] of [['partial','hidden'], ['final','hidden'], ['partial','inert']]) {
    input.value = '';
    mic.click();
    const session = calls.at(-1).id;
    emit(session, kind, 'keep draft');
    pane.setAttribute(attr, '');
    await wait(0);
    if (calls.at(-1).action !== 'stop' || calls.at(-1).id !== session) throw Error('hidden pane still listening');
    check('');
    pane.removeAttribute(attr);
    emit(session, 'final', 'late result');
    if (input.value !== 'keep draft') throw Error('lost hidden draft');
   }
   await wait(2200);
   if (submits !== 1) throw Error('sent after cancellation');
  } else if (location.search) {
   mic.click();
   check('Dictation is unavailable');
  } else {
   for (const [error, expected] of [['not-allowed','Dictation was denied'],['audio-capture','Cannot access'],['network','Dictation lost'],['aborted',''],['no-speech','']]) {
    mic.click();
    current.onerror({error});
    current.onend();
    check(expected);
   }
   failStart = true;
   mic.click();
   check('Dictation failed');
  }
  document.body.dataset.testResult = 'pass';
  document.getElementById('browser-result').textContent = 'PASS';
 } catch (e) {
  document.body.dataset.testResult = 'fail';
  document.body.dataset.testError = e.stack;
 }
});
</script></body>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(fixture))
	}))
	defer server.Close()
	for _, query := range []string{"", "?unsupported", "?mac"} {
		url := server.URL + "/" + query
		const timeout = 20 * time.Second
		withComponentPage(t, &componentBrowser, chrome, timeout, func(call func(string, any, any) bool, _ string) {
			// Pause before navigation so even the first countdown uses virtual time.
			call("Emulation.setVirtualTimePolicy", map[string]any{"policy": "pause"}, nil)
			call("Page.navigate", map[string]any{"url": url}, nil)
			call("Emulation.setVirtualTimePolicy", map[string]any{"policy": "pauseIfNetworkFetchesPending", "budget": 8000}, nil)
			for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
				var state struct {
					Result struct {
						Value struct{ Status, Error string }
					}
				}
				if call("Runtime.evaluate", map[string]any{
					"expression":    `({status: document.body?.dataset.testResult, error: document.body?.dataset.testError})`,
					"returnByValue": true,
				}, &state) {
					switch state.Result.Value.Status {
					case "pass":
						return
					case "fail":
						t.Fatalf("dictation errors %s: %s", url, state.Result.Value.Error)
					}
				}
				time.Sleep(25 * time.Millisecond)
			}
			t.Fatalf("dictation errors %s: timed out waiting for result", url)
		})
	}
}

func TestBrowserComponent_ComposerDictationAutoSend(t *testing.T) {
	chrome := testChromePath(t)
	var form bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{FormID: "chat-form", InputID: "message-input", PostEndpoint: "/chat/send", TargetID: "chat-messages"}).Render(context.Background(), &form); err != nil {
		t.Fatal(err)
	}
	fixture := `<!doctype html><body data-test-result="pending"><div id="browser-result"></div><div id="chat-messages"></div>
<script>
let current;
window.SpeechRecognition = class {
 constructor() { current = this; }
 start() {}
 stop() {}
 result(transcript) {
  const result = [{transcript}];
  result.isFinal = true;
  this.onresult({resultIndex: 0, results: [result]});
 }
};
Object.defineProperty(navigator, 'mediaDevices', {value: {
 getUserMedia: async () => ({getTracks: () => []})
}});
window.AudioContext = class {
 createAnalyser() { return {frequencyBinCount: 1024, getByteFrequencyData: data => data.fill(0)}; }
 createMediaStreamSource() { return {connect() {}}; }
 close() {}
};
</script>` + form.String() + `<script>
window.addEventListener('load', async () => {
 try {
  const mic = document.querySelector('.stt-btn');
  const input = document.getElementById('message-input');
  const sent = [];
  input.form.requestSubmit = () => sent.push(input.value);

  // Advance the silence threshold and final-result grace period independently.
  const timers = new Map();
  const schedule = window.setTimeout, cancel = window.clearTimeout;
  window.setTimeout = (fn, ms, ...args) => {
   if (ms !== 2000 && ms !== 500) return schedule(fn, ms, ...args);
   timers.set(ms, fn);
   return -ms;
  };
  window.clearTimeout = id => id < 0 ? timers.delete(-id) : cancel(id);
  function fire(ms) {
   const fn = timers.get(ms);
   if (!fn) throw Error('missing timer: ' + ms);
   timers.delete(ms);
   fn();
  }
  async function start(text) {
   input.value = text;
   input.setSelectionRange(text.length, text.length);
   mic.click();
   current.onstart();
   await Promise.resolve();
  }
  function check(text, count) {
   if (input.value !== text || sent.length !== count) throw Error(JSON.stringify({text, count, actual: input.value, sent}));
  }

  const draft = 'Review the draft before';
  for (const text of [draft, '']) {
   await start(text);
   fire(2000); fire(500);
   check(text, 0);
  }
  await start(draft);
  input.value += ' editing';
  input.dispatchEvent(new Event('input', {bubbles: true}));
  fire(2000); fire(500);
  check(draft + ' editing', 0);

  await start(draft);
  current.result('  ');
  fire(2000); fire(500);
  check(draft, 0);

  // Recognition can withdraw its interim result before finalizing it.
  for (const edited of [false, true]) {
   await start(draft);
   const interim = [{transcript: 'publishing'}];
   interim.isFinal = false;
   current.onresult({resultIndex: 0, results: [interim]});
   check(draft + ' publishing', 0);
   if (edited) {
    input.value = draft + ' my edit';
    input.dispatchEvent(new Event('input', {bubbles: true}));
   }
   current.onresult({resultIndex: 0, results: []});
   fire(2000); fire(500);
   check(edited ? draft + ' my edit' : draft, 0);
  }

  await start(draft);
  current.result('publishing');
  mic.click();
  if (timers.has(2000) || timers.has(500)) throw Error('manual stop left a timer');
  current.result('later');
  check(draft + ' publishing later ', 0);
  const previous = current;
  await start(draft);
  previous.result('stale');
  fire(2000); fire(500);
  check(draft, 0);

  await start(draft);
  current.result('editing');
  fire(2000);
  input.value += 'more';
  current.result('late');
  fire(500);
  check(draft + ' editing more', 0);

  await start(draft);
  current.result('discarded');
  fire(2000);
  await start(draft);
  fire(500);
  fire(2000); fire(500);
  check(draft, 0);

  await start(draft);
  current.result('sharing');
  fire(2000);
  check(draft + ' sharing ', 0);
  current.result('it');
  fire(500);
  check(draft + ' sharing it ', 1);
  if (sent[0].trim() !== draft + ' sharing it') throw Error('wrong submission');

  await start(draft);
  fire(2000);
  current.result('delivery');
  fire(500);
  check(draft + ' delivery ', 2);
  document.body.dataset.testResult = 'pass';
  document.getElementById('browser-result').textContent = 'PASS';
 } catch (e) {
  document.body.dataset.testResult = 'fail';
  document.body.dataset.testError = e.stack;
 }
});
</script></body>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(fixture))
	}))
	defer server.Close()
	runHeadlessChromeFixture(t, chrome, server.URL, "dictation auto-send", 5000, 20*time.Second)
}
