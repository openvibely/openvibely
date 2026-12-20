package components

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBrowserFunctional_ComposerDictationErrors(t *testing.T) {
	chrome := testChromePath(t)
	var form bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{FormID: "chat-form", InputID: "message-input", PostEndpoint: "/chat/send", TargetID: "chat-messages"}).Render(context.Background(), &form); err != nil {
		t.Fatal(err)
	}
	fixture := `<!doctype html><body data-test-result="pending"><div id="browser-result"></div><div id="chat-messages"></div>
<script>
let current, failStart = false, errors = [];
window.alert = () => errors.push('unexpected alert');
window.showToast = (text, status) => errors.push(status + ': ' + text);
window.webkitSpeechRecognition = undefined;
window.SpeechRecognition = location.search ? undefined : class {
 constructor() { current = this; }
 start() { if (failStart) throw new Error('failed'); }
 stop() {}
};
</script>` + form.String() + `<script>
window.addEventListener('load', () => {
 try {
  const mic = document.querySelector('.stt-btn');
  function check(expected) {
   if (mic.classList.contains('stt-recording')) throw Error('still recording');
   if (errors.length !== (expected ? 1 : 0) || (expected && !errors[0].startsWith('error: ' + expected))) {
    throw Error('expected ' + expected + ', got ' + JSON.stringify(errors));
   }
   errors = [];
  }
  if (location.search) {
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
	for _, query := range []string{"", "?unsupported"} {
		runHeadlessChromeFixture(t, chrome, server.URL+"/"+query, "dictation errors"+query, 5000, 20*time.Second)
	}
}

func TestBrowserFunctional_ComposerDictationAutoSend(t *testing.T) {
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
