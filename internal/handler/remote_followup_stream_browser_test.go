package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

func TestRemoteFollowupStreamBrowser(t *testing.T) {
	for _, mode := range []string{"web", "desktop", "openCompleted", "queuedWithAttachment", "reconnectBeforeSend", "reconnectWhileQueued"} {
		t.Run(mode, func(t *testing.T) { testRemoteFollowupStream(t, mode) })
	}
}

func testRemoteFollowupStream(t *testing.T, mode string) {
	desktop := mode != "web"
	queued := mode == "queuedWithAttachment" || mode == "reconnectWhileQueued"
	reconnect := mode == "reconnectBeforeSend" || mode == "reconnectWhileQueued"
	chrome := handlerTestChromePath(t)
	localEvents := events.NewBroadcaster()
	hub := &remote.Hub{}
	stores := remote.Wrap(teststores.New(t, teststores.WithBroadcaster(localEvents)).Stores, &remote.Router{Hub: hub})
	env := wireTestHandler(t, stores, testHandlerOptions{broadcaster: localEvents, taskGoals: true})
	viewer, e := env.Handler, env.Echo
	viewer.SetRemote(hub, nil)
	viewer.SetProjectAccessService(service.NewProjectAccessService(stores.ProjectAccess))
	t.Cleanup(hub.Shutdown)
	viewer.chatBroadcaster = events.NewChatBroadcaster()
	hub.OnChat = viewer.chatBroadcaster.Publish
	viewer.remoteHub().OnTask = viewer.broadcaster.Publish
	feed := events.NewBroadcaster()
	srv, _, owner := fakeRemoteOV(t, "secret", teststores.WithBroadcaster(feed))
	owner.broadcaster = feed
	owner.SetTaskGoalService(service.NewTaskGoalService(owner.remoteExecutor.Stores.TaskGoals, owner.taskRepo, feed))
	owner.chatBroadcaster = events.NewChatBroadcaster()
	for _, h := range []*Handler{owner, viewer} {
		h.SetExecutionStreamHub(events.NewExecutionStreamHub())
		h.SetFileChangeBroadcaster(events.NewFileChangeBroadcaster())
	}
	project := createProject(t, owner, "Owner project")
	openCompleted := mode == "openCompleted"
	if openCompleted {
		local := createProject(t, viewer, "Owner project")
		const repo = "https://github.com/acme/shared.git"
		setRepoURL(t, owner, project.ID, repo)
		setRepoURL(t, viewer, local.ID, repo)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Owner"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}, "enabled": {"true"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sid := savedServerID(t, viewer)
	agent := createAgent(t, owner.llmConfigRepo)
	task := createTask(t, owner, project.ID, "Remote conversation", func(task *models.Task) {
		task.Status, task.Category, task.AgentID = models.StatusRunning, models.CategoryActive, &agent.ID
	})
	first := createExec(t, owner, task.ID, agent.ID, func(exec *models.Execution) {
		exec.Status = models.ExecRunning
		exec.PromptSent = "Initial prompt"
	})
	// Hold the follow-up open so a completed transcript cannot mask a lost stream.
	started := make(chan string, 1)
	owner.startStreamingResponseOverride = func(p streamingResponseParams) error {
		started <- p.ExecID
		if p.updateWorkDone != nil {
			p.updateWorkDone()
		}
		return nil
	}
	// A fast owner may already have output when the viewer loads the new reply.
	var prefix string
	if desktop {
		prefix = "early output "
	}
	hold, release := make(chan struct{}), make(chan struct{})
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
		failed := func(err error) bool {
			if err != nil {
				http.Error(w, err.Error(), 500)
				return true
			}
			return false
		}
		switch r.URL.Path {
		case "/test/hold":
			close(hold)
		case "/test/release":
			close(release)
		case "/test/first":
			const firstText = "first reply"
			if failed(owner.execRepo.AppendOutput(ctx, first.ID, firstText)) {
				return
			}
			owner.executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: first.ID, Type: events.ExecutionStreamDelta, Delta: firstText, Offset: len(firstText)})
		case "/test/complete":
			if failed(owner.execRepo.Complete(ctx, first.ID, models.ExecCompleted, "first reply", "", 0, 0)) ||
				failed(owner.taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted)) ||
				failed(owner.taskRepo.UpdateCategory(ctx, task.ID, models.CategoryCompleted)) {
				return
			}
			owner.executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: first.ID, Type: events.ExecutionStreamDone})
		case "/test/send", "/test/run":
			if r.URL.Path == "/test/send" {
				_, err := actThreadSend(owner, ctx, threadSendArgs{TaskRef: TaskRef{TaskID: task.ID}, AgentID: agent.ID, Message: "Second turn"})
				if failed(err) {
					return
				}
				if queued {
					// Let the viewer render the queued row before admitting the worker.
					return
				}
			}
			select {
			case id := <-started:
				if failed(owner.execRepo.MarkRunning(ctx, id)) ||
					failed(owner.taskRepo.UpdateStatus(ctx, task.ID, models.StatusRunning)) {
					return
				}
				if prefix != "" {
					if failed(owner.execRepo.AppendOutput(ctx, id, prefix)) {
						return
					}
					owner.executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: id, Type: events.ExecutionStreamDelta, Delta: prefix, Offset: len(prefix)})
				}
				feed.Publish(events.TaskEvent{Type: events.TaskThreadExecutionRunning, ProjectID: project.ID, TaskID: task.ID, ExecID: id})
				fmt.Fprint(w, id)
			case <-time.After(3 * time.Second):
				http.Error(w, "follow-up did not start", 500)
			}
		case "/test/chunk":
			const text = "second reply streaming"
			owner.executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: r.URL.Query().Get("id"), Type: events.ExecutionStreamDelta, Delta: text, Offset: len(prefix) + len(text)})
		case "/test/streams":
			fmt.Fprint(w, owner.executionStreamHub.SubscriberCount())
		default:
			if r.URL.Path == "/events/ws" {
				select {
				case <-hold:
					select {
					case <-release:
					case <-r.Context().Done():
						return
					case <-time.After(5 * time.Second):
						return
					}
				default:
				}
			}
			if desktop {
				ctx = layout.WithNativeWindow(layout.WithDesktopMode(ctx, true), true)
			}
			e.ServeHTTP(w, r.WithContext(ctx))
		}
	})
	projectID := remoteid.ID(sid, project.ID)
	if openCompleted {
		ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
		require.Eventually(t, func() bool {
			return len(viewer.sharedProjects(ctx, viewer.remoteServerGroups(ctx))) == 1
		}, 5*time.Second, 50*time.Millisecond)
		_, err := viewer.readPromptNavigation(ctx, liveCommand{ProjectID: projectID, TaskID: remoteid.ID(sid, task.ID), Mode: "index"})
		require.NoError(t, err)
		projectID = viewer.sharedProjects(ctx, viewer.remoteServerGroups(ctx))[0].ID
	}
	runLiveProjectBrowser(t, chrome, app, "/tasks", projectID, fmt.Sprintf(`<script>
(async()=>{
 const task=%q, project=%q, prefix=%q, queued=%t, reconnect=%t, openCompleted=%t;
 const call=async path=>{const res=await fetch('/test/'+path);if(!res.ok)throw Error(await res.text());return res.text()};
 const wait=async fn=>{for(let n=0;n<200;n++){if(await fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('Timed out: '+fn+' '+document.body.innerText.slice(0,400))};
 const row=()=>document.querySelector('[data-task-list-row="'+task+'"]');
 const thread=()=>document.querySelector('#task-thread-view[data-task-id="'+task+'"]');
 const streaming=async()=>Number(await call('streams'))>0;
 // The remote catalog can arrive after the sidebar has selected Default.
 const selector=document.getElementById('project-selector');
 await wait(()=>window.openVibelyTaskTabs&&Array.from(selector.options).some(option=>option.value===project));
 if(selector.value!==project){
   selector.value=project;
   const change=new CustomEvent('change',{bubbles:true,detail:{}});
   selector.dispatchEvent(change);
   await change.detail.navigation;
 }
 await wait(()=>selector.value===project&&row());
 if(openCompleted)await call('complete');
 row().click();
 if(!openCompleted){
   await wait(()=>thread()?.querySelector('form[id^="task-thread-form"]')&&streaming());
   if(prefix){
     await call('first');
     await wait(()=>thread()?.innerText.includes('first reply'));
   }
   await call('complete');
 }
 await wait(()=>thread()?.innerText.includes('first reply')&&thread().querySelector('[data-exec-status=completed]'));
 const session=()=>thread().querySelector('[name=attachment_session_id]').value;
 const draft=()=>thread().querySelector('textarea[name=message]');
 let upload, editor, queuedID;
 if(queued||reconnect){
   const transfer=new DataTransfer();
   transfer.items.add(new File(['test'],'pane.txt',{type:'text/plain'}));
   const file=thread().querySelector('input[type=file]');
   file.files=transfer.files;
   file.dispatchEvent(new Event('change',{bubbles:true}));
   await wait(session);
   upload=session();
   editor=draft();
   editor.value='unsent draft';
   draft().dispatchEvent(new Event('input',{bubbles:true}));
 }
 // Drop the real viewer socket and hold its replacement until the owner has started.
 let disconnect;
 if(reconnect){
   const send=WebSocket.prototype.send;
   let socket;
   WebSocket.prototype.send=function(...args){socket=this;return send.apply(this,args)};
   try{await window.taskThreadSnapshot(thread(),'composer')}finally{WebSocket.prototype.send=send}
   await call('hold');
   const down=new Promise(resolve=>window.addEventListener('live-transport-disconnected',resolve,{once:true}));
   disconnect=async()=>{socket.close();await down};
 }
 if(reconnect&&!queued)await disconnect();
 let id=await call('send');
 if(queued){
   await wait(()=>thread()?.querySelector('[data-execution-pair][data-exec-status=queued]'));
   queuedID=thread().querySelector('[data-execution-pair][data-exec-status=queued]').dataset.execId;
   if(reconnect)await disconnect();
   id=await call('run');
 }
 if(reconnect)await call('release');
 await wait(()=>thread()?.textContent.includes('Second turn')&&streaming());
 if(prefix)await wait(()=>thread()?.innerText.includes(prefix.trim()));
 await call('chunk?id='+encodeURIComponent(id));
 await wait(()=>thread()?.innerText.includes(prefix+'second reply streaming'));
 if(queued||reconnect){
   if(editor!==draft()||session()!==upload||draft().value!=='unsent draft'||!thread().innerText.includes('pane.txt'))throw Error('Lost draft or upload');
   const rows=thread().querySelectorAll('[data-execution-pair]');
   if(rows.length!==2||rows[1].dataset.execStatus!=='running'||(queuedID&&rows[1].dataset.execId!==queuedID))throw Error('Expected one running reply');
 }
 // Reuse the live reply as a transcript refresh does. Prepending older output
 // must persist the current offset exactly once, without a stale listener.
 const reply=thread().querySelector('[data-streaming-resume="true"]');
 window.openVibelyThreadController.detachWithin(reply);
 window._initThreadStreaming();
 const offset=reply.dataset.initialByteLength;
 const writes=new MutationObserver(()=>{});
 writes.observe(reply,{attributeFilter:['data-initial-byte-length']});
 const text='older output '+reply.dataset.rawContent;
 reply.dispatchEvent(new CustomEvent('chat-output-prepend',{detail:{text}}));
 const count=writes.takeRecords().length;
 writes.disconnect();
 if(count!==1||reply.dataset.initialByteLength!==offset||reply.dataset.rawContent!==text)throw Error('Unexpected prepend state after reconnect, offset writes='+count);
 return 'pass';
})().catch(String).then(body=>fetch('/browser-result',{method:'POST',body}));
</script>`, remoteid.ID(sid, task.ID), projectID, prefix, queued, reconnect, openCompleted))
}
