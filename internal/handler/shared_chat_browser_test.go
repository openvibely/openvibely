package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_SharedProjectChatPickerInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	h, e := setupHubHandler(t)
	h.SetDesktopMode(true)
	srv, _, owner := fakeRemoteOV(t, "secret")
	const repo = "https://github.com/acme/foo.git"
	localProject := createProject(t, h, "Foo")
	setRepoURL(t, h, localProject.ID, repo)
	remoteProject := createProject(t, owner, "Foo")
	setRepoURL(t, owner, remoteProject.ID, repo)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	remoteCopy := remoteid.ID(savedServerID(t, h), remoteProject.ID)
	remoteAgent := createAgent(t, owner.llmConfigRepo)
	ctx := preferenceOwnerContext(t)
	require.Eventually(t, func() bool { return len(h.sharedProjects(ctx, h.remoteServerGroups(ctx))) == 1 }, 5*time.Second, 50*time.Millisecond)
	shared := h.sharedProjects(ctx, h.remoteServerGroups(ctx))[0]

	runner := `<script>
 (async function(){
 function wait(predicate){return new Promise((resolve,reject)=>{let deadline=Date.now()+15000;(function poll(){if(predicate() && !document.querySelector('.htmx-request, .htmx-settling, .htmx-swapping'))return resolve();if(Date.now()>deadline)return reject(Error('timeout: '+predicate));setTimeout(poll,30)})();})}
 function assert(ok,msg){if(!ok)throw Error(msg)}
 try {
 await wait(()=>window.openVibelyNavigate && document.getElementById('shared-chat-form') && document.getElementById('shared-chat-form')['htmx-internal-data'] && document.getElementById('shared-chat-form').getBoundingClientRect().height>0);
 assert(document.getElementById('project-selector').value==='` + shared.ID + `','shared project not selected');
 const chatTop=document.querySelector('#shared-chat-form').getBoundingClientRect().top;
 window.openVibelyNavigate('/tasks/new?project_id=` + url.QueryEscape(shared.ID) + `');
 await wait(()=>document.getElementById('task-thread-form'));
 await wait(()=>document.getElementById('task-thread-form').getBoundingClientRect().height>0);
 const taskTop=document.getElementById('task-thread-form').getBoundingClientRect().top;
 assert(Math.abs(chatTop-taskTop)<2,'composer tops differ: chat='+chatTop+' task='+taskTop);
 window.openVibelyNavigate('/chat?project_id=` + url.QueryEscape(shared.ID) + `');
 await wait(()=>document.getElementById('shared-chat-form'));
 const picker=document.getElementById('shared-chat-form-project-select');
 assert(picker,'picker missing');
 await wait(()=>document.getElementById('shared-chat-project').value==='` + localProject.ID + `' && document.getElementById('shared-chat-form').dataset.destinationModelsPending==='false');
 assert(picker.textContent.trim()==='Local','initial destination should be Local');
 const form=document.getElementById('shared-chat-form');
 assert(!form.querySelector('[id$="-mode-select"]') && new FormData(form).get('chat_mode')==='orchestrate','shared chat must use fixed Orchestrate mode');
 const message=document.getElementById('shared-chat-input');
 const stage=document.querySelector('#shared-chat-root [data-thread-empty-stage]');
 assert(stage,'shared chat has no particle backdrop');
 await wait(()=>stage._ovInit && !stage._ovPlaying && stage.querySelector('canvas').width>300);
 const canvas=stage.querySelector('canvas');
 const pixels=canvas.getContext('2d').getImageData(0,0,canvas.width,canvas.height).data;
 assert(pixels.some((value,index)=>index%4===3 && value>0),'particle backdrop is blank');
 const rootRect=document.getElementById('shared-chat-root').getBoundingClientRect();
 const composerRect=form.getBoundingClientRect();
 assert(composerRect.bottom<rootRect.bottom-rootRect.height*.15,'composer is still bottom aligned');
 form.dispatchEvent(new CustomEvent('htmx:beforeRequest',{bubbles:true,detail:{elt:form}}));
 assert(stage.hidden,'backdrop did not hide for send');
 form.dispatchEvent(new CustomEvent('htmx:afterRequest',{bubbles:true,detail:{elt:form,xhr:{status:204,responseText:''},successful:true}}));
 assert(!stage.hidden,'backdrop did not recover after blocked send');
 message.value='hello copy';message.dispatchEvent(new Event('input',{bubbles:true}));
 const sent=[];
 form.addEventListener('htmx:beforeRequest',event=>{if(event.detail.elt!==form)return;event.preventDefault();sent.push(event.detail.requestConfig.path);});
 message.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));
 await wait(()=>sent.length===1);
 assert(sent[0]==='/chat/send?project_id=` + url.QueryEscape(localProject.ID) + `','initial send did not use Local');
 picker.click();
 const option=id=>document.querySelector('[data-composer-destination-picker] button[data-value="'+id+'"]');
 await wait(()=>option('` + remoteCopy + `'));
 assert(sent.length===1,'opening picker submitted another message');
 assert(option('` + localProject.ID + `').textContent.trim()==='Local','local copy label');
 assert(option('` + remoteCopy + `').textContent.trim()==='Box','remote copy label');
 option('` + remoteCopy + `').click();
 await wait(()=>form.dataset.destinationModelsPending==='false');
 assert(sent.length===1,'selecting destination submitted a message');
 message.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));
 await wait(()=>sent.length===2);
 assert(sent[1]==='/chat/send?project_id=` + url.QueryEscape(remoteCopy) + `','wrong send URL: '+sent[1]);
 assert(picker.textContent.trim()==='Box','picker label');
 assert((await fetch('/browser-history',{method:'POST'})).ok,'could not seed sent conversation');
 const xhr={responseText:'<div>ok</div>',status:200,getResponseHeader:()=>null};
 form.dispatchEvent(new CustomEvent('htmx:afterRequest',{bubbles:true,detail:{elt:form,xhr:xhr,successful:true,requestConfig:{}}}));
 await wait(()=>location.pathname==='/chat' && new URLSearchParams(location.search).get('project_id')==='` + remoteCopy + `' && document.getElementById('chat-page-root'));
 assert(document.getElementById('chat-page-root').dataset.projectId==='` + remoteCopy + `','conversation did not use remote copy');
 // A conversation with history has a bottom-aligned composer, unlike an empty draft.
 assert(document.getElementById('chat-form').getBoundingClientRect().height>0,'conversation composer is hidden');
 assert(document.getElementById('chat-page-root').textContent.includes('hello copy'),'sent conversation history missing');
 assert(document.getElementById('project-selector').value==='` + shared.ID + `','workspace lost shared group');
 window.openVibelyNavigate('/tasks/new?project_id=` + url.QueryEscape(shared.ID) + `');
 await wait(()=>document.getElementById('new-task-project')?.value==='` + remoteCopy + `');
 assert(document.getElementById('task-thread-form-project-select').textContent.trim()==='Box','new task did not remember remote');
 const destinationRow=document.querySelector('[data-detail-property="destination_project"]');
 assert(destinationRow.textContent.includes('Server'),'Details destination must be labeled Server');
 assert(destinationRow.querySelector('[data-property-label]').textContent.trim()==='Box','Details destination must show server name');
 const destinations=Array.from(document.querySelectorAll('#task-property-picker [data-options="destination_project"] button')).map(option=>option.textContent.trim());
 assert(destinations.includes('Local')&&destinations.includes('Box'),'Details choices must use composer server labels: '+destinations);

 assert((await fetch('/browser-history',{method:'DELETE'})).ok,'could not clear conversation');
 window.openVibelyNavigate('/chat?project_id=` + url.QueryEscape(shared.ID) + `');
 await wait(()=>document.getElementById('shared-chat-project')?.value==='` + remoteCopy + `' && document.getElementById('shared-chat-form').dataset.destinationModelsPending==='false');
 assert(document.getElementById('shared-chat-form-project-select').textContent.trim()==='Box','blank Chat did not remember remote');
 await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)+' url='+location.href+' modelError='+document.querySelector('#shared-chat-form .chat-model-select')?._ovModelState?.error})}
 })();</script>`
	result := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-history" {
			if r.Method == http.MethodPost {
				task := &models.Task{ProjectID: remoteProject.ID, Title: "Sent conversation", Category: models.CategoryChat, Status: models.StatusCompleted, AgentID: &remoteAgent.ID}
				if err := owner.taskRepo.Create(ctx, task); err != nil {
					t.Error(err)
					w.WriteHeader(500)
					return
				}
				if err := owner.execRepo.Create(ctx, &models.Execution{TaskID: task.ID, AgentConfigID: remoteAgent.ID, Status: models.ExecCompleted, PromptSent: "hello copy", Output: "Hello"}); err != nil {
					t.Error(err)
					w.WriteHeader(500)
					return
				}
			} else if r.Method == http.MethodDelete {
				if _, err := owner.taskSvc.DeleteAllChat(ctx, remoteProject.ID); err != nil {
					t.Error(err)
					w.WriteHeader(500)
					return
				}
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/browser-result" {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8000))
			select {
			case result <- string(body):
			default:
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(r))
		for key, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, strings.Replace(rec.Body.String(), "</body>", runner+"</body>", 1))
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", "--no-default-browser-check", "--window-size=1280,900", server.URL+"/chat?project_id="+url.QueryEscape(shared.ID))
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case outcome := <-result:
		require.Equal(t, "pass", outcome)
	case <-time.After(50 * time.Second):
		t.Fatal("browser timed out")
	}
}
