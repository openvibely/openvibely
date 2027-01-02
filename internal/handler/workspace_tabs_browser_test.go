package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

// Exercise the actual HTTP handlers, stores, upload sessions and WebSocket
// transport through the visible shell and its HTTP-mounted task panes.
func TestBrowserFunctional_BrowserWorkspaceTabsRealHandlers(t *testing.T) {
	runWorkspaceTabsHandlers(t, false, false)
}

func TestBrowserFunctional_BrowserWorkspaceTabsRemoteHandlers(t *testing.T) {
	runWorkspaceTabsHandlers(t, true, false)
}

func TestBrowserFunctional_BrowserWorkspaceTabsMissedNotifications(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(fmt.Sprintf("remote=%v", remote), func(t *testing.T) {
			runWorkspaceTabsHandlers(t, remote, true)
		})
	}
}

func runWorkspaceTabsHandlers(t *testing.T, remoteTask, missedNotifications bool) {
	chrome := handlerTestChromePath(t)
	localEvents := events.NewBroadcaster()
	hub := &remote.Hub{}
	stores := remote.Wrap(teststores.New(t, teststores.WithBroadcaster(localEvents)).Stores, &remote.Router{Hub: hub})
	env := wireTestHandler(t, stores, testHandlerOptions{broadcaster: localEvents, taskGoals: true})
	h, e := env.Handler, env.Echo
	h.SetRemote(hub, nil)
	t.Cleanup(hub.Shutdown)

	h.remoteHub().OnTask = h.broadcaster.Publish
	h.chatBroadcaster = events.NewChatBroadcaster()
	h.remoteHub().OnChat = h.chatBroadcaster.Publish
	owners := []*Handler{h, h}
	sid := ""
	if remoteTask {
		remoteEvents := events.NewBroadcaster()
		srv, _, owner := fakeRemoteOV(t, "secret", teststores.WithBroadcaster(remoteEvents))
		owners[1] = owner
		owner.broadcaster = remoteEvents
		owner.SetTaskGoalService(service.NewTaskGoalService(owner.remoteExecutor.Stores.TaskGoals, owner.taskRepo, remoteEvents))
		owner.chatBroadcaster = events.NewChatBroadcaster()
		owner.SetExecutionStreamHub(events.NewExecutionStreamHub())
		sid, _ = signInTwoUsers(t, h, e, srv.URL)
		// This fixture has no project-access service. Keep only its browser's
		// hub connection; authenticated cross-user filtering has separate tests.
		h.remoteHub().Close("bob", sid)
	}
	h.SetExecutionStreamHub(events.NewExecutionStreamHub())
	for _, owner := range owners {
		if owner.fileChangeBroadcaster == nil {
			owner.SetFileChangeBroadcaster(events.NewFileChangeBroadcaster())
		}
	}
	agent := createAgent(t, h.llmConfigRepo)
	projects := []*models.Project{createProject(t, h, "Left project"), createProject(t, owners[1], "Right project")}
	tasks := make([]*models.Task, 2)
	executions := make([]*models.Execution, 2)
	for i, p := range projects {
		if i == 1 && remoteTask {
			agent = createAgent(t, owners[i].llmConfigRepo)
		}
		tasks[i] = createTask(t, owners[i], p.ID, fmt.Sprintf("Conversation %d", i), func(task *models.Task) {
			task.Status = models.StatusRunning
			task.Category = models.CategoryScheduled
			task.AgentID = &agent.ID
		})
		executions[i] = createExec(t, owners[i], tasks[i].ID, agent.ID, func(exec *models.Execution) { exec.Status = models.ExecRunning; exec.PromptSent = "Initial prompt" })
	}
	taskRef, projectRef := tasks[1].ID, projects[1].ID
	if remoteTask {
		taskRef, projectRef = remoteid.ID(sid, taskRef), remoteid.ID(sid, projectRef)
	}
	missed := createTask(t, owners[1], projects[1].ID, "Deleted while disconnected")
	missedID := missed.ID
	if remoteTask {
		missedID = remoteid.ID(sid, missedID)
	}
	refs, _ := json.Marshal([]map[string]string{{"task_id": tasks[0].ID, "project_id": projects[0].ID}, {"task_id": taskRef, "project_id": projectRef}})
	script := strings.ReplaceAll(workspaceTabsRealBrowserScript, "TASK_REFS", string(refs))
	script = strings.ReplaceAll(script, "MISSED_TASK_ID", fmt.Sprintf("%q", missedID))
	recovery := `subscriptions.find(s=>s.project===refs[1].project_id&&!s.task&&!s.closed).handlers.onopen();`
	if missedNotifications {
		recovery = `window.dispatchEvent(new CustomEvent('sse-live-connected', {detail:{reconnected:true,reconciliation:true}}));`
	}
	script = strings.ReplaceAll(script, "RECOVER_MISSED_DELETE", recovery)
	question, err := owners[1].chatInputRequests.create(projects[1].ID, executions[1].ID, []chatInputRequestQuestion{{ID: "question", Question: "Choose a task"}})
	require.NoError(t, err)
	approval, err := owners[1].chatInputRequests.create(projects[1].ID, executions[1].ID, []chatInputRequestQuestion{{ID: "approval", Question: "Install dependencies?"}}, &persistence.ChatInstallationRequest{Manifest: []byte(`{"platform":"test","dependencies":[{"name":"sample"}]}`)})
	require.NoError(t, err)
	// The WebSocket feeds and debounce timers need to share the browser's real clock.
	runLiveBrowser(t, chrome, "/tasks?project_id="+projects[0].ID, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Preference writes verify the authenticated browser user, just as in the app.
		r = r.WithContext(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}))
		if r.URL.Path == "/test/timing" {
			i := 0
			if r.URL.Query().Get("side") == "1" {
				i = 1
			}
			status := models.TaskStatus(r.URL.Query().Get("status"))
			if err := owners[i].taskRepo.UpdateStatus(bootstrapRequest(r).Context(), tasks[i].ID, status); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/test/notifications-count" {
			count := owners[0].fileChangeBroadcaster.SubscriberCount()
			if remoteTask {
				count += owners[1].fileChangeBroadcaster.SubscriberCount()
			}
			fmt.Fprint(w, count)
			return
		}
		if r.URL.Path == "/test/project-notifications" {
			owners[1].broadcaster.Publish(events.TaskEvent{Type: events.AlertCreated, ProjectID: projects[1].ID, AlertID: tasks[1].ID, AlertTitle: "Project alert"})
			owners[1].broadcaster.Publish(events.TaskEvent{Type: events.AutomationInvocationStarted, ProjectID: projects[1].ID, AutomationID: tasks[1].ID, TaskName: "Project automation"})
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/test/background-input" {
			var err error
			switch r.URL.Query().Get("type") {
			case "settings", "initial":
				initial := r.URL.Query().Get("type") == "initial"
				goal := "Updated goal"
				if initial {
					goal = "Initial goal"
				}
				ctx := models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
				if _, err := owners[1].taskGoalSvc.SetGoal(ctx, tasks[1].ID, goal, service.GoalOptions{Actor: "user"}); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				if initial {
					break
				}
				if err := owners[1].scheduleRepo.Create(ctx, &models.Schedule{TaskID: tasks[1].ID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
			case "output", "before-files":
				name := "report.pdf"
				if r.URL.Query().Get("type") == "before-files" {
					name = "earlier.pdf"
				}
				file := &models.GeneratedFile{ProjectID: projects[1].ID, ExecutionID: executions[1].ID, FileName: name, FilePath: filepath.Join(t.TempDir(), name), MediaType: "application/pdf", FileSize: 42}
				if err := owners[1].attachmentRepo.CreateGeneratedFile(bootstrapRequest(r).Context(), file); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				owners[1].broadcaster.Publish(events.TaskEvent{Type: events.TaskFilesChanged, TaskID: tasks[1].ID, ProjectID: projects[1].ID, ExecID: executions[1].ID})
			case "question":
				err = owners[1].persistChatInputRequest(bootstrapRequest(r).Context(), question)
			case "resolved":
				err = owners[1].persistChatInputRequestResolution(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}), question.ID, projects[1].ID, nil)
			case "approval":
				err = owners[1].persistChatInputRequest(bootstrapRequest(r).Context(), approval)
			}
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/test/notification-rename" {
			task := *tasks[1]
			task.Title = "Renamed by another browser"
			if r.URL.Query().Has("inactive") {
				task.Title = "Renamed while inactive"
			}
			if r.URL.Query().Has("missed") {
				task.Title = "Renamed offline"
			}
			if err := owners[1].taskRepo.Update(bootstrapRequest(r).Context(), &task); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if !r.URL.Query().Has("missed") {
				owners[1].broadcaster.Publish(events.TaskEvent{Type: events.TaskBoardUpdated, TaskID: task.ID, ProjectID: task.ProjectID, TaskName: task.Title})
			}
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/test/notification-merge" {
			event := events.TaskEvent{
				Type: events.TaskMerged, TaskID: tasks[1].ID, ProjectID: tasks[1].ProjectID,
				Merge: &events.MergeNotification{ConfirmationKey: "pane-merge", MergeRevision: nextMergeRevision(), TargetBranch: "main", Method: "ff", Files: 3, Insertions: 12},
			}
			owners[1].broadcaster.Publish(event)
			owners[1].broadcaster.Publish(event)
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/test/notifications" {
			for i, task := range tasks {
				owners[i].broadcaster.Publish(events.TaskEvent{Type: events.TaskThreadInputQueued, TaskID: task.ID, ProjectID: task.ProjectID, ExecID: executions[i].ID, PendingInputID: fmt.Sprintf("notification-input-%d", i), Message: fmt.Sprintf("notification-message-%d", i)})
				owners[i].fileChangeBroadcaster.Publish(events.FileChangeEvent{Type: events.FileModified, TaskID: task.ID, ExecID: executions[i].ID, FilePath: fmt.Sprintf("notification-file-%d", i)})
			}
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/test/notification-start" {
			exec := createExec(t, owners[1], tasks[1].ID, agent.ID, func(exec *models.Execution) {
				exec.Status = models.ExecRunning
				exec.PromptSent = "notification-started-execution"
			})
			owners[1].broadcaster.Publish(events.TaskEvent{Type: events.TaskThreadExecutionStarted, TaskID: tasks[1].ID, ProjectID: tasks[1].ProjectID, ExecID: exec.ID})
			id := exec.ID
			if remoteTask {
				id = remoteid.ID(sid, id)
			}
			fmt.Fprint(w, id)
			return
		}
		if r.URL.Path == "/test/silent-delete" {
			require.NoError(t, owners[1].taskRepo.Delete(bootstrapRequest(r).Context(), missed.ID))
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/test/notification-delete" {
			owners[1].broadcaster.Publish(events.TaskEvent{Type: events.TaskDeleted, TaskID: tasks[1].ID, ProjectID: tasks[1].ProjectID})
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/test/right-streams" {
			fmt.Fprint(w, owners[1].executionStreamHub.SubscriberCount())
			return
		}
		if r.URL.Path == "/test/streams" {
			count := h.executionStreamHub.SubscriberCount()
			if remoteTask {
				count += owners[1].executionStreamHub.SubscriberCount()
			}
			fmt.Fprint(w, count)
			return
		}
		if r.URL.Path == "/test/tail" {
			text := " surviving-pane-tail"
			owners[1].executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: executions[1].ID, Type: events.ExecutionStreamDelta, Delta: text, Offset: len("unique-live-output-1") + len(text)})
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/test/publish" {
			for i, exec := range executions {
				text := fmt.Sprintf("unique-live-output-%d", i)
				owners[i].executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: exec.ID, Type: events.ExecutionStreamDelta, Delta: text, Offset: len(text)})
			}
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/events/ws" {
			e.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, r)
		for k, values := range rec.Header() {
			for _, v := range values {
				w.Header().Add(k, v)
			}
		}
		body := rec.Body.String()
		if r.Method == "GET" && r.Header.Get("HX-Request") == "" && strings.Contains(body, "</body>") {
			body = strings.Replace(body, "<head>", "<head>"+delayUIAck, 1)
			body = strings.Replace(body, "</body>", "<script>"+script+"</script></body>", 1)
		}
		w.WriteHeader(rec.Code)
		fmt.Fprint(w, body)
	}), "drafts saved")
	for i, task := range tasks {
		inputs, err := owners[i].threadInputRepo.ListPendingForTask(targetOwnerContext(t), task.ID)
		require.NoError(t, err)
		require.Len(t, inputs, 1)
		require.Equal(t, fmt.Sprintf("> Quoted context\n> unique-live-output-%d\n\nfollow-up-%d", i, i), inputs[0].Content)
		require.Equal(t, executions[i].ID, inputs[0].RunExecutionID)
		require.Equal(t, projects[i].ID, inputs[0].ProjectID)
		session := inputs[0].AttachmentSessionID
		require.NotEmpty(t, session)
		owner, err := os.ReadFile(filepath.Join(uploadsDir, "chat", "pending-owners", session))
		require.NoError(t, err)
		require.Equal(t, projects[i].ID, string(owner))
		content, err := os.ReadFile(filepath.Join(uploadsDir, "chat", "pending", session, fmt.Sprintf("pane-%d.txt", i)))
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("attachment-%d", i), string(content))
	}
}

const workspaceTabsRealBrowserScript = `
(async()=>{
 const refs=TASK_REFS;
 const wait=async(fn,label)=>{for(let n=0;n<500;n++){if(await fn())return;await new Promise(r=>setTimeout(r,20));}throw Error(label);};
 const root=i=>Array.from(document.querySelectorAll('[data-task-pane]')).find(el=>el.dataset.taskId===refs[i].task_id);
 const form=i=>root(i)?.querySelector('form[id^="task-thread-form"]');
 const input=i=>form(i)?.querySelector('ov-editor');
 const reveal=async(i,name,selector)=>{
  const controller=window.taskWorkspaceFor(root(i));
  input(i).focus();controller.openPanel(name,false,false);
  await wait(()=>root(i).querySelector(selector),'first reveal '+i+' '+name);
  controller.closePanel(false,false);
 };
 await wait(()=>window.openVibelyTaskTabs,'tab controller');
 const subscriptions=[], nativeLive=window.openVibelyLive.live;
 window.openVibelyLive.live=function(project,task,handlers){
  const record={project,task,handlers,closed:false,opened:false};if(handlers?.listeners?.alert_created)subscriptions.push(record);
  const source=nativeLive(project,task,{...handlers,onopen:function(...args){record.opened=true;return handlers.onopen?.apply(this,args);}}), close=source.close;
  source.close=function(){record.closed=true;return close.call(source);};return source;
 };
 if(!sessionStorage.getItem('workspace-reload-check')) {
 const main=document.getElementById('main-content');const rect=main.getBoundingClientRect();
 if(!openVibelyTaskTabs.drop(refs[0],rect.x+40,rect.y+40,null))throw Error('open task');
 await wait(()=>form(0),'first actual pane');
 if(!openVibelyTaskTabs.drop(refs[1],rect.right-40,rect.y+40,refs[0]))throw Error('pair tasks');
 await wait(()=>form(1),'second actual pane');
 await wait(async()=>Number(await (await fetch('/test/streams')).text())===2,'two actual execution subscriptions');
 await wait(async()=>Number(await (await fetch('/test/notifications-count')).text())===2,'two task-owned notification subscriptions');
 // While another tab is visible, the execution stream must keep
 // the cached conversation's questions current without reloading it on return.
 if([0,1].some(i=>root(i).querySelector('[data-task-files],[data-chain-form],[data-detail-property],[data-schedule-next-run]')))throw Error('mounted hidden inspector');
 for(const i of [0,1]){
  const {task_id:id,project_id:project}=refs[i];
  const turn=form(i).querySelector('[name=expected_turn_id]')?.value;
  const stop=form(i).querySelector('[aria-label="Stop response"]')?.getAttribute('hx-post');
  const server=/^r-([a-f0-9]{16})-/.exec(project)?.[1]||'local';
  if(!turn||!stop?.includes('/tasks/'+id+'/cancel')||!stop.includes('expected_turn_id='+turn)||
     form(i).elements.server_id.value!==server||form(i).getAttribute('hx-post')!=='/tasks/'+id+'/thread?project_id='+project||
     form(i).dataset.steerEndpoint!=='/tasks/'+id+'/thread/steer?project_id='+project)throw Error('turn destination '+i+' '+stop);
 }
 if(!(await fetch('/test/background-input?type=before-files')).ok)throw Error('initial external file');
 if(!(await fetch('/test/background-input?type=initial')).ok)throw Error('initial external goal');
 for(const i of [0,1]){
  await reveal(i,'details','[data-detail-property]');
  await reveal(i,'schedules','[id^=task-schedule-panel]');
  await reveal(i,'chaining','[data-chain-form]');
  await reveal(i,'attachments','[data-task-files]');
 }
 await wait(()=>root(1).querySelector('[data-detail-editor="goal"][data-value="Initial goal"]'),'first reveal includes earlier goal');
 await wait(()=>root(1).querySelector('[data-task-files]').innerHTML.includes('earlier.pdf'),'first reveal includes earlier files');
 if(root(0).querySelector('[data-task-files]').innerHTML.includes('earlier.pdf'))throw Error('file crossed owners');
 const savedPair=openVibelyTaskTabs.snapshot().selected;
 const cached=root(1), exec=cached.querySelector('[data-execution-pair][data-exec-id]');
 await wait(()=>exec?.dataset.skillApprovalsLoaded===refs[1].project_id,'initial question check');
 if(!openVibelyTaskTabs.drop({task_id:MISSED_TASK_ID,project_id:refs[1].project_id},rect.x+40,rect.y+40,null))throw Error('open temporary tab');
 await wait(()=>cached.closest('[data-task-pane-slot]').hidden&&document.querySelector('[data-task-pane][data-task-id="'+MISSED_TASK_ID+'"]'),'hide split');
 const filePanels=[0,1].map(i=>root(i).querySelector('[data-task-files]'));
 const fileRequests=[0,0];
 filePanels.forEach((panel,i)=>panel.addEventListener('htmx:beforeRequest',event=>{if(event.detail.elt===panel)fileRequests[i]++;}));
 const made=await fetch('/test/background-input?type=output');
 if(!made.ok)throw Error(await made.text());
 await wait(()=>filePanels[1].innerHTML.includes('report.pdf'),'inactive task receives generated file');
 const nativeSnapshot=openVibelyLive.taskSnapshot;
 const chainRequests=[], settingsRequests=[];
 let snapshots=0;
 const countInputs=({detail})=>{
  if(detail.id===exec.dataset.execId&&detail.project===refs[1].project_id)snapshots++;
 };
 window.addEventListener('execution-input-snapshot',countInputs);
 openVibelyLive.taskSnapshot=(view,mode,options,signal)=>{
  if(mode==='schedule'||mode==='goal')settingsRequests.push(mode+':'+view.dataset.taskId);
  if(mode==='chain')chainRequests.push(view.dataset.taskId);
  return nativeSnapshot(view,mode,options,signal);
 };
 const settings=await fetch('/test/background-input?type=settings');
 if(!settings.ok)throw Error(await settings.text());
 // Simulate a save in another client while both editors are hidden.
 const chain=cached.querySelector('[data-chain-form]');
 const props=new URLSearchParams(new FormData(chain));
 props.set('chain_enabled','true');
 props.set('chain_child_model','updated-externally');
 const response=await fetch(chain.getAttribute('hx-put'),{method:'PUT',headers:{'X-Task-Pane':'1'},body:props});
 if(!response.ok||!(await response.text()).includes('updated-externally'))throw Error('external follow-up save failed '+response.status);
 for(const type of ['question','resolved','approval']){
  const result=await fetch('/test/background-input?type='+type);
  if(!result.ok)throw Error(await result.text());
  await wait(()=>{
   return type==='resolved'?!exec.querySelector('[data-chat-input-request-id]'):exec.querySelector('[data-chat-input-question-id="'+type+'"]');
  },'inactive '+type+' '+exec.dataset.execId+' '+refs[1].project_id);
  if(root(0).querySelector('[data-chat-input-request-id]'))throw Error('input crossed task owners');
 }
 window.removeEventListener('execution-input-snapshot',countInputs);
 // Hidden panels collect invalidations and fetch their snapshots on reveal.
 if(settingsRequests.length||chainRequests.length)throw Error('hidden panels requested snapshots');
 openVibelyTaskTabs.activate(savedPair);
 await wait(()=>cached.querySelector('[data-schedule-next-run]')&&cached.querySelector('[data-detail-editor="goal"][data-value="Updated goal"]'),'inactive schedule and goal refresh');
 await wait(()=>cached.querySelector('[data-chain-form]').elements.chain_child_model.value==='updated-externally','inactive follow-up refresh');
 await wait(()=>root(1)===cached&&!cached.closest('[data-task-pane-slot]').hidden&&exec.querySelector('[data-skill-dependency-details]'),'return to cached approval');
 document.querySelector('[data-close-workspace-task="'+MISSED_TASK_ID+'"]').click();
 await wait(async()=>Number(await (await fetch('/test/notifications-count')).text())===2,'restore split subscriptions');
 if(settingsRequests.sort().join()!=='goal:'+refs[1].task_id+',schedule:'+refs[1].task_id)throw Error('unexpected settings refreshes '+settingsRequests);
 if(chainRequests.join()!==refs[1].task_id||root(0).querySelector('[data-chain-form]').elements.chain_child_model.value==='updated-externally')throw Error('unexpected follow-up refreshes '+chainRequests);
 if(fileRequests.join()!=='0,1'||filePanels[0].innerHTML.includes('report.pdf'))throw Error('unexpected attachment refreshes '+fileRequests);
 if(snapshots!==3)throw Error('unexpected input snapshot count '+snapshots);
 openVibelyLive.taskSnapshot=nativeSnapshot;
 window.notificationCounts={};
 for(const name of ['sse-task-event','sse-file-change-event'])window.addEventListener(name,event=>{
  const data=event.detail||{}, key=data.message||data.file_path;
  if(key?.startsWith('notification-'))notificationCounts[key]=(notificationCounts[key]||0)+1;
 });
 const title=i=>root(i).querySelector('[data-breadcrumb-title]').textContent;
 const leftTitle=title(0), renamed='Renamed by another browser';
 await wait(()=>window.openVibelyTasks?.enabled&&!openVibelyTasks.tasks.has(refs[1].task_id),'other task outside active sidebar');
 let renameApplied=false;
 window.addEventListener('sse-task-event',event=>{
  const data=event.detail;
  if(data.type==='task_board_updated'&&data.task_id===refs[1].task_id&&data.task_name===renamed)renameApplied=title(1)===renamed;
 });
 await fetch('/test/notification-rename');
 await wait(()=>renameApplied,'other project rename applied on delivery');
 const pair=JSON.parse(document.documentElement.dataset.workspaceTabs).tabs.find(tab=>tab.kind==='split');
 const labels=document.querySelector('[data-workspace-tab="'+pair.id+'"]').children;
 if(title(0)!==leftTitle||labels[0].textContent!==leftTitle||labels[1].textContent!==renamed||pair.tasks[1].title!==renamed||document.getElementById('project-selector').value!==refs[0].project_id)throw Error('wrong rename target or saved label');
 const merges=[];
 window.addEventListener('task-merged',event=>merges.push(event.detail));
 // A repeated delivery of the same owner revision must only update the second pane once.
 await fetch('/test/notification-merge');
 await wait(()=>merges.length && taskPaneElement(root(1),'changes-content')._lastMerge?.token==='pane-merge','merge delivered to other project pane');
 if(merges[0].task_id!==refs[1].task_id || merges[0].project_id!==refs[1].project_id || taskPaneElement(root(0),'changes-content')._lastMerge)throw Error('merge crossed owners');
 await fetch('/test/notifications');
 await wait(()=>[0,1].every(i=>notificationCounts['notification-message-'+i]&&notificationCounts['notification-file-'+i]),'both owners receive task and file notifications');
 await wait(()=>root(1).querySelector('[data-thread-input-id]')?.textContent.includes('notification-message-1'),'other project queue updated by event');
 await new Promise(resolve=>setTimeout(resolve,100));
 if(merges.length!==1)throw Error('duplicate merge notification');
 if(Object.values(notificationCounts).some(count=>count!==1))throw Error('sidebar and pane delivered duplicate notification');
 if(root(0).textContent.includes('notification-message-1'))throw Error('notification crossed panes');
 await fetch('/test/publish');
 await wait(()=>root(0).textContent.includes('unique-live-output-0')&&root(1).textContent.includes('unique-live-output-1'),'simultaneous output');
 if(root(0).textContent.includes('unique-live-output-1')||root(1).textContent.includes('unique-live-output-0'))throw Error('stream crossed panes');
 for(const i of [0,1]){
  const host=root(i).querySelector('ov-task-checklist');
  await wait(()=>host?.store?.ready,'checklist snapshot '+i);
  const text='unique-live-output-'+i;
  const paragraph=()=>Array.from(root(i).querySelectorAll('.chat-bubble-assistant-msg .chat-markdown p')).find(p=>p.textContent.includes(text));
  await wait(paragraph,'rendered reply '+i);
  const p=paragraph();p.scrollIntoView({block:'center'});
  const log=index=>root(index).querySelector('[data-thread-role="task-thread-messages"]');
  const range=document.createRange();range.selectNodeContents(p);
  const selection=getSelection();selection.removeAllRanges();selection.addRange(range);
  p.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
  await wait(()=>document.querySelector('.ov-spark'),'quote control '+i);
  const spark=document.querySelector('.ov-spark');
  log(1-i).dispatchEvent(new Event('scroll'));
  if(!spark.isConnected)throw Error('other pane dismissed sparkle '+i);
  spark.click();
  document.querySelector('.ov-mini .join button').click();
  selection.removeAllRanges();
  await wait(()=>host.store.base.items[0]?.content===text,'saved checklist item '+i);
  host.querySelector('.ov-list-toggle').click();
 }
 for(let i=0;i<2;i++){
  input(i).value='follow-up-'+i;input(i).dispatchEvent(new Event('input',{bubbles:true}));
  const transfer=new DataTransfer();transfer.items.add(new File(['attachment-'+i],'pane-'+i+'.txt',{type:'text/plain'}));
  const file=form(i).querySelector('input[type=file]');file.files=transfer.files;file.dispatchEvent(new Event('change',{bubbles:true}));
 }
 await wait(()=>[0,1].every(i=>form(i).querySelector('[name=attachment_session_id]').value),'independent actual uploads');
 if(form(0).querySelector('[name=attachment_session_id]').value===form(1).querySelector('[name=attachment_session_id]').value)throw Error('shared attachment session');
 const queued=new Set();
 refs.forEach(ref=>{
  function onQueued(event){
   if(event.detail.type!=='task_thread_input_queued'||event.detail.task_id!==ref.task_id)return;
   window.removeEventListener('sse-task-event',onQueued);
   queued.add(ref.task_id);
  }
  window.addEventListener('sse-task-event',onQueued);
 });
 // Keep Chrome virtual time from running past the server while SQLite saves.
 const waitForQueued=i=>wait(()=>queued.has(refs[i].task_id),'live queued row '+i);
 // Composer action refreshes also bubble afterRequest through the form.
 // Resolve only the send itself, not a descendant's unrelated response.
 const sends=[0,1].map(i=>new Promise(resolve=>{
  const sender=form(i);
  const completed=event=>{
   if(event.detail.elt!==sender)return;
   sender.removeEventListener('htmx:afterRequest',completed);
   resolve(event.detail.xhr);
  };
  sender.addEventListener('htmx:afterRequest',completed);
 }));
 form(0).requestSubmit();
 await waitForQueued(0);
 if(input(1).value!=='follow-up-1'||!form(1).querySelector('[name=attachment_session_id]').value)throw Error('left send changed right composer');
 form(1).requestSubmit();
 await waitForQueued(1);
 // Both rows must arrive before either command acknowledgment.
 await window.releaseUIAck();
 await window.releaseUIAck();
 for(const [i,xhr] of (await Promise.all(sends)).entries()) {
  const rows=Array.from(root(i).querySelectorAll('[data-input-mode=queued]')).filter(row=>row.textContent.includes('follow-up-'+i));
  if(rows.length!==1)throw Error('pane '+i+' displayed '+rows.length+' copies of queued input');
  if(xhr.status!==204||xhr.getResponseHeader('X-OpenVibely-Queued')!=='1')throw Error('missing live queue acknowledgement for pane '+i);
 }
 for(const i of [0,1]) {
  input(i).value='unsent-'+i;input(i).dispatchEvent(new Event('input',{bubbles:true}));
  const key='task-thread-draft-'+refs[i].task_id;
  if(sessionStorage.getItem(key)!==null)throw Error('draft written to legacy key');
  if(sessionStorage.getItem(openVibelyWorkspacePrefix+'openvibely-'+key)!=='unsent-'+i)throw Error('missing scoped task draft');
  sessionStorage.setItem(key,'legacy draft'); // Older versions persisted drafts across reloads.
 }
 // Persist selection with the remote task focused, then restore the actual URL.
 input(1).focus();
 await fetch('/browser-result',{method:'POST',body:'drafts saved'});
 sessionStorage.setItem('workspace-reload-check','1');
 location.reload();return;
 }
 await wait(()=>form(0)&&form(1),'both owners restored after reload');
 if(input(0).value!=='unsent-0'||input(1).value!=='unsent-1')throw Error('reload lost or mixed task drafts');
 if(!openVibelyTaskTabs.snapshot().tabs.some(tab=>tab.id===openVibelyTaskTabs.snapshot().selected&&tab.kind==='split'&&tab.focused_task_id===refs[1].task_id))throw Error('remote pair selection not persisted');
 const control=(i,role)=>window.taskPaneElement(root(i),role);
 input(0).dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));input(0).focus();document.querySelector('[data-task-group-toggle]:not([hidden])').click();
 await wait(()=>!control(0,'task-details-panel').hidden,'local inspector open');
 if(control(0,'task-details-panel').dataset.overlay!=='false'||input(1).closest('[inert]'))throw Error('split panel blocked second task');
 input(1).dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));input(1).focus();
 await wait(()=>control(0,'task-details-panel').hidden&&!control(1,'task-details-panel').hidden,'remote inspector replaces local');
 document.querySelector('[data-task-group-toggle]:not([hidden])').click();input(0).focus();
 await wait(()=>control(0,'task-details-panel').hidden&&control(1,'task-details-panel').hidden,'closed inspector stays closed');
 // Each saved follow-up editor must still target its own pane on the next edit.
 const chainForm=i=>root(i).querySelector('[data-chain-form]');
 for(const i of [0,1])await reveal(i,'chaining','[data-chain-form]');
 const chainTargets=refs.map((_,i)=>chainForm(i).getAttribute('hx-target'));
 for(const [i,model] of [[0,'left'],[1,'right'],[1,'right-edited'],[0,'left-edited']]){
  input(i).focus();
  const editor=chainForm(i),otherModel=chainForm(1-i).elements.chain_child_model.value;
  editor.elements.chain_enabled.value='true';
  editor.elements.chain_child_model.value=model;
  // A live task_chain_changed snapshot may replace the other form after its own save.
  // Check both editors' ownership and values after this specific request completes.
  const done=new Promise(resolve=>editor.addEventListener('htmx:afterRequest',event=>resolve(event.detail.successful),{once:true}));
  editor.requestSubmit();
  if(!await done)throw Error('follow-up save failed '+model);
  const saved=chainForm(i);
  for(const side of [0,1]){
   const current=chainForm(side);
   if(current.getAttribute('hx-target')!==chainTargets[side]||!current.getAttribute('hx-put').includes('/tasks/'+refs[side].task_id+'/chain'))throw Error('follow-up editor lost its pane '+model);
  }
  if(editor.isConnected||chainForm(1-i).elements.chain_child_model.value!==otherModel)throw Error('follow-up save crossed panes '+model);
  if(saved.elements.chain_child_model.value!==model)throw Error('follow-up model did not persist '+model);
 }
 await wait(async()=>Number(await (await fetch('/test/notifications-count')).text())===2,'both pane subscriptions restored');
 for(const i of [0,1])await wait(()=>{
  return root(i).querySelector('.ov-list-toggle')?.textContent==='unique-live-output-'+i;
 },'restored checklist '+i);
 // Save independently of the composer to exercise live updates from another client.
 const rightList=root(1).querySelector('ov-task-checklist').store.base;
 const update=await fetch('/tasks/'+refs[1].task_id+'/checklist?project_id='+refs[1].project_id,{
  method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({items:rightList.items,revision:rightList.revision,mutation:'other-client',collapsed:true})
 });
 if(!update.ok)throw Error('external checklist save '+update.status);
 await wait(()=>root(1).querySelector('.ov-list-items')?.hidden,'right checklist live update');
 if(root(0).querySelector('.ov-list-items').hidden)throw Error('checklist update crossed panes');
 // Tab layout changes do not create visits. Navigate between actual views.
 window.taskWorkspaceFor(root(0)).openChanges();
 window.taskWorkspaceFor(root(0)).openThread();
 const pairURL=location.href;
 history.back();
 await wait(()=>location.href!==pairURL && !control(0,'tab-changes').classList.contains('hidden'),'Back restores Changes');
 history.forward();
 await wait(()=>location.href===pairURL&&form(0)&&form(1)&&control(0,'tab-changes').classList.contains('hidden'),'Forward restores conversation');
 // Browse the other owner's actual sidebar, then select its existing paired tab.
 const selector=document.getElementById('project-selector');
 if(!Array.from(selector.options).some(option=>option.value===refs[1].project_id))throw Error('owner project missing from selector');
 selector.value=refs[1].project_id;selector.dispatchEvent(new Event('change',{bubbles:true}));
 await wait(()=>new URLSearchParams(location.search).get('project_id')===refs[1].project_id&&!new URLSearchParams(location.search).has('workspace_tab')&&document.querySelector('[data-task-list-row="'+refs[1].task_id+'"]'),'owner sidebar loaded');
 await wait(async()=>Number(await (await fetch('/test/notifications-count')).text())===0,'leaving panes releases notification subscriptions');
 // Project notifications must retain server identity even without visible panes.
 const projectEvents=[];let alertRefreshes=0;
 window.addEventListener('sse-task-event',event=>{if(['alert_created','automation_invocation_started'].includes(event.detail?.type))projectEvents.push(event.detail);});
 document.body.addEventListener('alertUpdate',()=>alertRefreshes++);
 await fetch('/test/project-notifications');
 await wait(()=>projectEvents.length===2&&alertRefreshes>0,'project alert and automation delivered');
 if(projectEvents.some(event=>event.project_id!==refs[1].project_id||(event.alert_id||event.automation_id)!==refs[1].task_id))throw Error('project event lost server identity');

 document.querySelector('[data-task-list-row="'+refs[1].task_id+'"]').click();
 await wait(()=>form(0)&&form(1)&&openVibelyTaskTabs.snapshot().tabs.some(tab=>tab.id===openVibelyTaskTabs.snapshot().selected&&tab.kind==='split'&&tab.focused_task_id===refs[1].task_id),'owner sidebar selects existing pair');
 await wait(async()=>Number(await (await fetch('/test/notifications-count')).text())===2,'returning restores owner notifications');
 const otherProjectPairURL=location.href;
 history.go(-2);
 await wait(()=>location.href===pairURL&&form(0)&&form(1),'Back restores earlier pair');
 await wait(()=>selector.value===refs[0].project_id&&document.querySelector('[data-task-list-row="'+refs[0].task_id+'"]')&&!document.querySelector('[data-task-list-row="'+refs[1].task_id+'"]'),'Back restores browsing project and task list');
 if(!document.querySelector('[data-nav-base="/tasks"]').href.includes(encodeURIComponent(refs[0].project_id)))throw Error('Back left navigation links on other project');
 history.go(2);
 await wait(()=>location.href===otherProjectPairURL&&form(0)&&form(1),'Forward restores later pair');
 await wait(()=>selector.value===refs[1].project_id&&document.querySelector('[data-task-list-row="'+refs[1].task_id+'"]')&&!document.querySelector('[data-task-list-row="'+refs[0].task_id+'"]'),'Forward restores browsing project and task list');
 const closedRuntime=root(0).querySelector('[id^=task-thread-runtime-]');
 if(!closedRuntime?._transcript)throw Error('missing live transcript runtime before close');
 document.querySelector('[data-close-workspace-task="'+refs[0].task_id+'"]').click();
 // The existing bounded snapshot cache intentionally keeps background streams
 // across navigation. Closing a pane must release its view lease, not stop a run.
 await wait(()=>!root(0)&&!!root(1)&&Array.from(openVibelyThreadCache.runs.values()).filter(run=>run.task===refs[0].task_id).every(run=>run.views.size===0),'closed pane releases its stream views');
 // The runtime stays parked for sidebar reuse until the inactive pane is evicted.
 openVibelyTaskTabs.clearInactive();
 await wait(()=>!closedRuntime._transcript,'eviction releases closed pane runtime');
 await wait(async()=>Number(await (await fetch('/test/right-streams')).text())>0,'restored owner execution subscription');
 await fetch('/test/publish');
 await wait(()=>root(1).textContent.includes('unique-live-output-1'),'restored remote stream');
 await wait(async()=>Number(await (await fetch('/test/notifications-count')).text())===1,'closing releases only one notification subscription');
 await fetch('/test/tail');
 await wait(()=>root(1).textContent.includes('surviving-pane-tail'),'surviving pane continues receiving output');
 const startedID=await (await fetch('/test/notification-start')).text();
 await wait(()=>root(1).querySelector('[data-exec-id="'+startedID+'"]'),'new execution arrives through owner notifications');
 const target=root(1).getBoundingClientRect();
 if(!openVibelyTaskTabs.drop(refs[0],target.x+40,target.y+40,refs[1]))throw Error('restore split for timing');
 await wait(()=>form(0)&&form(1),'two panes for timing');
 // Exercise real timing notifications for both owners without reloading the inspector.
 for(const i of [0,1])await reveal(i,'details','[data-time-value]');
 const ticking=i=>!!root(i).querySelector('[data-time-value][data-execution-elapsed-ms]');
 await wait(()=>ticking(0)&&ticking(1),'both clocks running');
 for(const [side,status] of [[1,'completed'],[0,'completed'],[0,'running'],[1,'running']]) {
  const sibling=ticking(1-side);
  const result=await fetch('/test/timing?side='+side+'&status='+status);
  if(!result.ok)throw Error(await result.text());
  await wait(()=>ticking(side)===(status==='running')&&root(side).querySelector('[data-time-label]').textContent===(status==='running'?'Elapsed:':'Duration:'),'clock '+side+' '+status);
  if(ticking(1-side)!==sibling)throw Error('timing changed the other pane');
 }
 document.querySelector('[data-close-workspace-task="'+refs[0].task_id+'"]').click();
 await wait(()=>!root(0)&&form(1),'close timing partner');
 // Leave the owner project and its task page before the deletion arrives.
 selector.value=refs[0].project_id;selector.dispatchEvent(new Event('change',{bubbles:true}));
 await wait(()=>!root(1)&&document.querySelector('[data-task-list-row="'+refs[0].task_id+'"]'),'hide remote task in another project');
 // No pane is mounted to fetch a summary or update the saved title.
 const beforeRename=openVibelyTaskTabs.snapshot();
 const inactive=beforeRename.tabs.find(tab=>tab.tasks?.some(task=>task.task_id===refs[1].task_id));
 const backgroundTab=document.querySelector('[data-workspace-tab="'+inactive.id+'"]');
 await fetch('/test/notification-rename?inactive');
 await wait(()=>backgroundTab.children[0].textContent==='Renamed while inactive','inactive task label updated');
 const savedAfterRename=JSON.parse(document.documentElement.dataset.workspaceTabs);
 if(savedAfterRename.selected!==beforeRename.selected || savedAfterRename.tabs.find(tab=>tab.id===inactive.id).tasks[0].title!=='Renamed while inactive' ||
    root(1) || selector.value!==refs[0].project_id)throw Error('inactive rename changed the workspace or was not saved');
 // Change the owner's database without delivering a rename notification.
 if(!(await fetch('/test/notification-rename?missed')).ok)throw Error('offline rename failed');
 window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true,reconciliation:true}}));
 await wait(()=>backgroundTab.children[0].textContent==='Renamed offline','recover missed rename outside sidebar project');
 const recovered=JSON.parse(document.documentElement.dataset.workspaceTabs);
 if(recovered.selected!==beforeRename.selected || recovered.tabs.find(tab=>tab.id===inactive.id).tasks[0].title!=='Renamed offline' ||
    root(1) || selector.value!==refs[0].project_id)throw Error('missed rename changed the workspace or was not saved');
 // Exercise metadata edits after the running-stream checks because changing
 // category and model can replace the conversation controls.
 const area=document.getElementById('main-content').getBoundingClientRect();
 if(!openVibelyTaskTabs.drop(refs[0],area.x+40,area.y+40,refs[1]))throw Error('restore split for inspector');
 await wait(()=>form(0)&&form(1),'inspector split');
 for(const i of [0,1])await reveal(i,'details','[data-detail-property]');
 input(1).dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));input(1).focus();
 if(control(1,'task-details-panel').hidden)document.querySelector('[data-task-group-toggle]:not([hidden])').click();
 await wait(()=>!control(1,'task-details-panel').hidden,'inspect other project');
 // Only the left project has a sidebar feed. Save a priority through the picker,
 // then make external changes through the same property endpoint.
 const property=(i,field)=>root(i).querySelector('[data-detail-property="'+field+'"]');
 await wait(()=>openVibelyTasks.enabled&&!openVibelyTasks.tasks.has(refs[1].task_id),'independent inspector feed');
 for(const [field,value,label] of [['priority','4','Urgent'],['tag','bug','Bug'],['agent_id','','Auto'],['category','backlog','backlog']]) {
  if(field==='category') {
   await reveal(1,'schedules','[data-schedule-delete]');
   const schedule=root(1).querySelector('[data-schedule-delete]');
   const endpoint=new URL(schedule.getAttribute('hx-delete'),location.href);
   endpoint.searchParams.delete('from');
   const removed=await fetch(endpoint,{method:'DELETE',headers:{'HX-Request':'true'}});
   if(!removed.ok)throw Error('remove schedule: '+await removed.text());
  }
  const other=property(0,field).dataset.value;
  if(field==='priority') {
   property(1,field).click();
   root(1).querySelector('[data-options="priority"] button[data-value="4"]').click();
  } else {
   const response=await fetch('/tasks/'+encodeURIComponent(refs[1].task_id)+'/details/property?project_id='+encodeURIComponent(refs[1].project_id),{method:'PATCH',body:new URLSearchParams({field,value})});
   if(!response.ok)throw Error(field+': '+await response.text());
  }
  await wait(()=>{return property(1,field).dataset.value===value&&property(1,field).querySelector('[data-property-label]').textContent===label;},'cross-project inspector '+field);
  if(property(0,field).dataset.value!==other||openVibelyTasks.tasks.has(refs[1].task_id))throw Error('inspector crossed owners');
 }
 document.querySelector('[data-close-workspace-task="'+refs[0].task_id+'"]').click();
 window.openVibelyNavigate('/tasks?project_id='+encodeURIComponent(refs[0].project_id));
 await wait(()=>!root(1)&&!root(0),'hide edited task');
 const browsingURL=location.href;
 // Navigation replaces the active feed with an inactive project subscription.
 // Publish only after the server has acknowledged that subscription.
 await wait(()=>subscriptions.some(s=>s.project===refs[1].project_id&&!s.task&&!s.closed&&s.opened&&!s.handlers.taskState),'inactive project subscription ready for deletion');
 await fetch('/test/notification-delete');
 await wait(()=>!root(1)&&!openVibelyTaskTabs.snapshot().tabs.some(tab=>tab.tasks?.some(ref=>ref.task_id===refs[1].task_id)),'remote deletion removes pane and saved tab');
 await wait(async()=>Number(await (await fetch('/test/notifications-count')).text())===0,'deletion releases remaining notifications');
 if(location.href!==browsingURL)throw Error('inactive task deletion changed current page');
 // A deletion with no notification must be reconciled after reconnecting.
 const page=document.getElementById('main-content').getBoundingClientRect();
 // Menu backdrops reconcile on animation frames after the inspector is removed.
 await wait(()=>document.elementFromPoint(page.x+40,page.y+40)?.closest('#main-content'),'reconnect drop surface ready');
 if(!openVibelyTaskTabs.drop({task_id:MISSED_TASK_ID,project_id:refs[1].project_id},page.x+40,page.y+40,null))throw Error('open reconnect task');
 await wait(()=>document.querySelector('[data-task-pane][data-task-id="'+MISSED_TASK_ID+'"]'),'mount task for reconnect check');
 window.openVibelyNavigate('/tasks?project_id='+encodeURIComponent(refs[0].project_id));
 await wait(()=>!document.querySelector('[data-task-pane]'),'hide task before missed deletion');
 // A failed owner check must never be mistaken for a deletion.
 const originalJSON=window.openVibelyJSON;
 for(const status of [403,404,503,0]) {
  window.openVibelyJSON=(mode,...args)=>mode==='presence'?(status?Promise.resolve(new Response(JSON.stringify({missing:[MISSED_TASK_ID]}),{status})):Promise.reject(new TypeError('offline'))):originalJSON(mode,...args);
  try { await openVibelyTaskTabs.revalidateProject(refs[1].project_id); }
  finally { window.openVibelyJSON=originalJSON; }
  if(!openVibelyTaskTabs.snapshot().tabs.some(tab=>tab.tasks?.some(ref=>ref.task_id===MISSED_TASK_ID)))throw Error('owner failure removed a valid tab');
 }
 if(!subscriptions.some(s=>s.project===refs[1].project_id&&!s.task&&!s.closed))throw Error('inactive project subscription not retained');
 await fetch('/test/silent-delete');
 RECOVER_MISSED_DELETE
 await wait(()=>!openVibelyTaskTabs.snapshot().tabs.some(tab=>tab.tasks?.some(ref=>ref.task_id===MISSED_TASK_ID)),'reconnect removes task deleted without an event');
 await wait(()=>subscriptions.filter(s=>s.project===refs[1].project_id).every(s=>s.closed),'last task closes retained project subscription');
 await fetch('/browser-result',{method:'POST',body:'pass'});
})().catch(error=>fetch('/browser-result',{method:'POST',body:String(error.stack||error)}));
`

func TestBrowserFunctional_RemoteSwarmCatalogUpdatesInChrome(t *testing.T) {
	chrome := handlerTestChromePath(t)
	hub := &remote.Hub{}
	stores := remote.Wrap(teststores.New(t).Stores, &remote.Router{Hub: hub})
	env := wireTestHandler(t, stores, testHandlerOptions{broadcaster: events.NewBroadcaster()})
	env.Handler.SetRemote(hub, nil)
	t.Cleanup(hub.Shutdown)
	srv, _, owner := fakeRemoteOV(t, "secret")
	sid, _ := signInTwoUsers(t, env.Handler, env.Echo, srv.URL)
	hub.Close("bob", sid)
	project := createProject(t, owner, "Remote swarm")
	agent := createAgent(t, owner.llmConfigRepo)
	var refs []map[string]string
	for _, role := range []models.SwarmRole{models.SwarmRoleParent, models.SwarmRoleWorker} {
		task := createTask(t, owner, project.ID, string(role), func(task *models.Task) { task.SwarmRole = role; task.AgentID = &agent.ID })
		refs = append(refs, map[string]string{"task_id": remoteid.ID(sid, task.ID), "project_id": remoteid.ID(sid, project.ID)})
	}
	raw, err := json.Marshal(refs)
	require.NoError(t, err)
	runner := `<script>addEventListener('load',async()=>{
 const refs=` + string(raw) + `;
 const wait=async(fn,label)=>{for(let i=0;i<250;i++){if(fn())return;await new Promise(r=>setTimeout(r,20))}throw Error(label)};
 const picker=i=>document.querySelector('[data-task-pane][data-task-id="'+refs[i].task_id+'"] .chat-model-select');
 let result='pass';try{
 await wait(()=>window.openVibelyTaskTabs,'tabs');
 const rect=document.getElementById('main-content').getBoundingClientRect();
 for(const i of [0,1]){
  openVibelyTaskTabs.drop(refs[i],i?rect.right-40:rect.left+40,rect.top+40,i?refs[0]:null);
  await wait(()=>picker(i)?._ovModels&&!picker(i).form.dataset.modelCatalogPending,'initial catalog '+i);
 }
 const selected=refs.map((_,i)=>picker(i).form.elements.agent_id.value);
 const added=await (await fetch('/test/add-model')).text();
 for(const i of [0,1]){
  await wait(()=>picker(i)._ovModels.some(m=>m.id===added),'missing live model in '+(i?'worker':'parent'));
  if(picker(i).hasAttribute('data-remember-task-model')||picker(i).form.elements.agent_id.value!==selected[i])throw Error('changed swarm selection or persistence');
 }
 }catch(e){result=String(e.stack||e)}await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	runLiveBoardBrowser(t, chrome, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/test/add-model" {
			added := createAgent(t, owner.llmConfigRepo, func(m *models.LLMConfig) { m.Name = "Added"; m.Model = "added-model"; m.IsDefault = false })
			owner.broadcastProviderCatalog()
			fmt.Fprint(w, remoteid.ID(sid, added.ID))
			return
		}
		env.Echo.ServeHTTP(w, r)
	}), "default", runner)
}
