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
