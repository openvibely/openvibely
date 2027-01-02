package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_PageQueuedMessageLiveCancellationBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	for _, phase := range []string{"subscribed", "before-subscription", "during-subscription"} {
		t.Run(phase, func(t *testing.T) { testPageQueueCancellation(t, chrome, phase) })
	}
}

func testPageQueueCancellation(t *testing.T, chrome, phase string) {
	env := setupPluginPages(t)
	env.h.broadcaster = events.NewBroadcaster()
	env.e.GET("/events/ws", env.h.LiveWebSocket, env.h.AuthMiddleware())
	sendPageTest(t, env, env.inA, "active")
	first := env.starts[0]
	runner := `<script>(async function(){
 const wait=async(fn,label)=>{const until=Date.now()+6000;while(Date.now()<until){if(fn())return;await new Promise(r=>setTimeout(r,30));}throw Error(label);};
 try{
 if(document.readyState==='loading')await new Promise(r=>document.addEventListener('DOMContentLoaded',r,{once:true}));
 document.querySelector('[data-page-chat-toggle]').click();
 const form=document.getElementById('task-thread-form');
 const phase='` + phase + `';
 const subscribed=()=>window._sidebarSSE?.taskQueue;
 if(phase==='subscribed')await wait(subscribed,'live queue subscription missing');
 const input=document.getElementById('task-message-input');
 let response;
 form.addEventListener('htmx:afterRequest',e=>{if(e.detail.elt===form)response=e.detail.xhr;});
 input.value='queued follow-up';input.dispatchEvent(new Event('input',{bubbles:true}));
 form.requestSubmit();
 if(phase==='during-subscription'){
   await wait(subscribed,'subscription missing during send');
   await fetch('/admit',{method:'POST'});
 }
 await wait(()=>document.querySelector('.queued-input-row'),'live queue row missing');
 if(response)throw Error('Send returned before cancellation');
 const row=document.querySelector('.queued-input-row');
 if(!row.textContent.includes('queued follow-up'))throw Error('Wrong live message');
 const cancelled=await fetch('/thread-inputs/'+row.dataset.threadInputId+'/cancel',{method:'POST'});
 if(!cancelled.ok)throw Error('Cancellation failed '+cancelled.status);
 await wait(()=>!document.querySelector('.queued-input-row'),'live cancellation missing');
 if(phase==='subscribed')await window.releaseUIAck();else await fetch('/release',{method:'POST'});
 await wait(()=>response,'missing acknowledgment');
 if(response.status!==204||response.responseText||response.getResponseHeader('X-OpenVibely-Queued')!=='1')throw Error('Expected empty queue acknowledgment');
 if(input.value)throw Error('Accepted message left in composer');
 if(document.querySelector('.queued-input-row'))throw Error('Delayed acknowledgment restored cancelled message');
 await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)});}
})();</script>`
	release := make(chan struct{})
	connect := make(chan struct{})
	admit := make(chan struct{})
	result := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/admit" {
			close(admit)
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/events/ws" {
			if phase != "subscribed" {
				select {
				case <-connect:
				case <-time.After(10 * time.Second):
					t.Error("send never reached the server")
					return
				}
			}
			env.e.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/release" {
			close(release)
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/browser-result" {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8192))
			select {
			case result <- string(body):
			default:
			}
			w.WriteHeader(204)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/tasks/"+first.TaskID+"/thread") {
			t.Errorf("page bypassed its authorized adapter: %s", r.URL.String())
			http.Error(w, "wrong surface endpoint", 500)
			return
		}
		sending := r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/chat")
		if sending && phase == "during-subscription" {
			close(connect)
			select {
			case <-admit:
			case <-time.After(10 * time.Second):
				t.Error("subscription never opened")
				return
			}
		}
		rec := httptest.NewRecorder()
		env.e.ServeHTTP(rec, r)
		if sending {
			if phase == "before-subscription" {
				close(connect)
			}
			if r.Header.Get("X-OpenVibely-Live-Queue") != first.TaskID {
				t.Errorf("missing queue opt-in: %v", r.Header)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Second):
				t.Error("send not released")
			}
		}
		for key, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rec.Code)
		body := rec.Body.String()
		if r.URL.Path == "/p/"+env.inA.ID {
			if phase == "subscribed" {
				body = strings.Replace(body, "<head>", "<head>"+delayUIAck, 1)
			}
			body = strings.Replace(body, "</body>", runner+"</body>", 1)
		}
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--user-data-dir="+t.TempDir(), server.URL+"/p/"+env.inA.ID+"?project_id="+env.projA.ID)
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case outcome := <-result:
		require.Equal(t, "pass", outcome)
	case <-time.After(30 * time.Second):
		t.Fatal("browser timed out")
	}
}
