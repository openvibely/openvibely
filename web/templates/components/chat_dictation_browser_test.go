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
const calls = [];
if (location.search === '?mac') window.webkit = {messageHandlers: {ovDictation: {postMessage: data => calls.push(data)}}};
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
  if (location.search === '?mac') {
   const input = document.querySelector('#message-input');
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
   if (calls[1].action !== 'stop' || calls[1].id !== start.id) throw Error('native stop missing');
   check('');
   for (const [code, permission] of [['speech-denied','Speech Recognition'],['microphone-denied','Microphone']]) {
    mic.click();
    emit(start.id, 'final', 'stale');
    if (input.value !== 'before some words after') throw Error('late result');
    emit(calls.at(-1).id, 'error', code);
    check('Allow OpenVibely in System Settings → Privacy & Security → ' + permission);
   }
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
		runHeadlessChromeFixture(t, chrome, server.URL+"/"+query, "dictation errors"+query, 5000, 20*time.Second)
	}
}
