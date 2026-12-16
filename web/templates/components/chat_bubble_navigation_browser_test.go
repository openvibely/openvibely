package components

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBrowserFunctional_ChatBubbleNavigation(t *testing.T) {
	chrome := testChromePath(t)
	var script bytes.Buffer
	if err := ChatAutoScrollScript().Render(context.Background(), &script); err != nil {
		t.Fatal(err)
	}
	var bubbles bytes.Buffer
	for _, role := range []string{"User", "Assistant", "User", "Assistant"} {
		if err := ChatBubble(role, "Message").Render(context.Background(), &bubbles); err != nil {
			t.Fatal(err)
		}
	}
	fixture := `<!doctype html><html><head><style>
 .transcript {height:250px;overflow:auto;width:500px;} .chat-bubble-user-msg,.chat-bubble-assistant-msg {height:100px;margin-bottom:10px;}
 </style></head><body data-test-result="pending"><div id="browser-result">pending</div>` + script.String() + `<script>
 (async function() {
 function assert(ok, message) { if (!ok) throw Error(message); }
 function key(target, name, options) { var event = new KeyboardEvent('keydown', Object.assign({key:name,metaKey:true,bubbles:true,cancelable:true},options)); target.dispatchEvent(event); return event.defaultPrevented; }
 try {
 for (var id of ['chat-messages','task-thread-messages']) {
  var host=document.createElement('section');
  host.innerHTML='<div class="transcript" id="'+id+'">` + bubbles.String() + `</div><form data-input-id="composer" hx-target="#'+id+'"><textarea id="composer">my draft</textarea></form>';
  document.body.appendChild(host);
  var el=document.getElementById(id), input=host.querySelector('textarea'), tracker=new window.ChatScrollTracker(el);
  input.focus(); el.scrollTop=50;
  for (var name of ['ArrowUp','ArrowDown']) {
   for (var modifier of ['metaKey','ctrlKey']) {
    var options={metaKey:false,[modifier]:true};
    assert(!key(input,name,options),id+' '+modifier+'+'+name+' intercepted in composer');
    assert(!key(document.body,name,options),id+' '+modifier+'+'+name+' intercepted on body');
    assert(el.scrollTop===50,id+' '+modifier+'+'+name+' moved transcript');
   }
   assert(!key(input,name,{metaKey:false}),id+' plain arrow intercepted');
   assert(!key(input,name,{shiftKey:true}),id+' selection shortcut intercepted');
   assert(!key(input,name,{isComposing:true}),id+' composition intercepted');
  }
  assert(input.value==='my draft' && document.activeElement===input,id+' draft or focus changed');
  tracker.destroy(); host.remove();
 }
 document.body.setAttribute('data-test-result','pass'); document.getElementById('browser-result').textContent='PASS';
 } catch(error) { document.body.setAttribute('data-test-result','fail'); document.body.setAttribute('data-test-error',error.stack || String(error)); }
 })();</script></body></html>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(fixture))
	}))
	defer server.Close()
	runHeadlessChromeFixture(t, chrome, server.URL, "chat bubble navigation", 10000, 25*time.Second)
}
