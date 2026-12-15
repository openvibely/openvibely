package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestTaskChecklistValidation(t *testing.T) {
	item := models.ChecklistItem{ID: "a", Title: "First", Content: "First message"}
	state := models.TaskChecklist{Mutation: "one", Items: []models.ChecklistItem{item}}
	require.True(t, validChecklist(state))
	state.Selected = "unknown"
	require.False(t, validChecklist(state))
	state.Selected = "a"
	state.Items = append(state.Items, item)
	require.False(t, validChecklist(state))
	state.Items = state.Items[:1]
	state.Items[0].Content = strings.Repeat("x", checklistLimit)
	require.False(t, validChecklist(state))
}

func TestTaskChecklistBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	withTaskAttachmentUploadsDir(t)
	b := events.NewBroadcaster()
	st := teststores.New(t, teststores.WithBroadcaster(b))
	env := wireTestHandler(t, st.Stores, testHandlerOptions{broadcaster: b})
	h := env.Handler
	agent := createAgent(t, h.llmConfigRepo)
	project := createProject(t, h, "Checklist test")
	task := createTask(t, h, project.ID, "Review", func(t *models.Task) { t.Status = models.StatusPending; t.Category = models.CategoryActive })
	ex := createExec(t, h, task.ID, agent.ID, func(x *models.Execution) { x.PromptSent = "review this" })
	require.NoError(t, h.execRepo.Complete(t.Context(), ex.ID, models.ExecCompleted, "Found two issues.\n\n1. **First issue.** More details.\n2. **Second issue.** Other details.", "", 0, 0))
	path := "/tasks/" + task.ID
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks" && r.Header.Get("HX-Request") == "" {
			r.URL.Path = path
		}
		if r.URL.Path == path+"/thread" && r.Method == http.MethodPost {
			if !strings.Contains(r.FormValue("message"), "> First issue. More details.\n> Check this\n\nwhy") {
				http.Error(w, "missing quote", 400)
				return
			}
			fmt.Fprint(w, "<div id='sent-test'>Accepted</div>")
			return
		}
		env.Echo.ServeHTTP(w, r)
	})
	runLiveBoardBrowser(t, chrome, app, project.ID, `<script>
 window.addEventListener('load',async()=>{
 const $=selector=>document.querySelector(selector);
 const pause=ms=>new Promise(resolve=>setTimeout(resolve,ms));
 const wait=async(test,label)=>{for(let i=0;i<200;i++){if(test())return;await pause(35)}throw Error(label)};
 const check=(ok,label)=>{if(!ok)throw Error(label)};
 const finish=body=>fetch('/browser-result',{method:'POST',body});
 try {
 const host=$('ov-task-checklist');
 await wait(()=>host?.store?.ready && $('.chat-markdown p'),'initial socket state');
 const s=host.store;
 let requests=0, polls=0;
 const original=window.openVibelyHTTP;
 window.openVibelyHTTP=async(url,options)=>{if(String(url).includes('/checklist')){requests++;await pause(100)}return original(url,options)};
 document.addEventListener('htmx:afterRequest',e=>{if(e.detail.xhr?.responseURL.includes('poll=1'))polls++});
 const log=$('#task-thread-messages');
 await wait(()=>!log.hasAttribute('data-transcript-hydrating') && $('.chat-markdown p').getBoundingClientRect().height,'rendered paragraph');
 await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
 const p=$('.chat-markdown p'),rect=p.getBoundingClientRect();
 log.dispatchEvent(new PointerEvent('pointermove',{bubbles:true,clientX:rect.left-48,clientY:rect.top+6}));
 await wait(()=>$('.ov-spark'),'gutter hover '+document.elementFromPoint(rect.left+150,rect.top+6)?.tagName);
 check(!$('.ov-mini'),'hover opened popup');
 $('.ov-spark').click();$('.ov-spark').click();check(!$('.ov-mini'),'sparkle toggle');
 p.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));await wait(()=>$('.ov-spark'),'paragraph hover');
 $('.ov-spark').click();$('.ov-mini textarea').value='Check this';$('.ov-mini .join button').click();
 check(document.querySelectorAll('.ov-list-toggle').length===2,'list not split immediately');
 await wait(()=>s.base.revision===1,'save list');
 const row=$('.ov-list-toggle');row.click();row.click();check(!s.view.selected,'deselect');row.click();
 $('.ov-list-head').click();check(s.view.selected && !$('#task-message-input').value,'collapse changed draft');
 await pause(150);check(requests===1,'debounce');
 await wait(()=>s.base.revision===2,'selection');
 await wait(()=>polls>0,'thread polling');await pause(150);
 check(row.isConnected && s.view.collapsed && s.view.selected,'poll replaced checklist');
 const form=$('#task-thread-form');
 const old=form._captureChatSubmission({message:'old'});
 ovTaskChecklist.complete(old,false);check(s.view.selected,'failed send cleared selection');
 $('.ov-list-head').click();$('.ov-list-row:nth-child(2) button').click();
 ovTaskChecklist.complete(old,true);check(s.view.selected===s.view.items[1].id,'old response cleared newer selection');
 row.click();$('#task-message-input').value='why';form.requestSubmit();
 await wait(()=>$('#sent-test') && !s.view.selected && !s.busy,'one-shot context');
 check(form._captureChatSubmission({message:'again'}).message==='again','repeated context');
 $('.ov-list-row .btn').click();$('.ov-list-row .btn').click();
 await wait(()=>!s.busy && !host.firstChild && !s.base.items.length,'delete');
 // A manual selection quotes just those words. The optional file is a
 // task-owned attachment with its actual (possibly uniquified) file name.
 const text=$('.chat-markdown li strong').firstChild;
 getSelection().setBaseAndExtent(text,0,text,5);
 text.parentElement.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
 $('.ov-spark').click();
 const transfer=new DataTransfer();transfer.items.add(new File(['example'],'sample.txt',{type:'text/plain'}));
 $('.ov-mini input[type=file]').files=transfer.files;
 $('.ov-mini .join button').click();
 await wait(()=>s.base.items.length===1,'save attachment');
 check(s.base.items[0].content==='First' && s.base.items[0].attachments[0]==='sample.txt','selected text or attachment lost');
 $('.ov-list-toggle').click();
 const holder=host.parentElement;
 host.remove();
 const other=document.createElement('ov-task-checklist');other.dataset.task='other';holder.prepend(other);
 check(!other.firstChild && !form._captureChatSubmission({message:'other'}).checklist,'cross-task context');
 await wait(()=>s.base.selected && !s.busy,'detached save');
 other.replaceWith(host);
 check($('.ov-list-toggle').getAttribute('aria-pressed')==='true','selection lost on return');
 finish('pass');
 }catch(e){finish(String(e)+' '+e.stack)}
 });</script>`)
}

func TestTaskChecklistRemoteSubscription(t *testing.T) {
	caller, e := setupHubHandler(t)
	caller.broadcaster = events.NewBroadcaster()
	caller.remoteHub().OnTask = caller.broadcaster.Publish
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.broadcaster = events.NewBroadcaster()
	project := createProject(t, owner, "Remote checklist")
	task := createTask(t, owner, project.ID, "Remote task", func(t *models.Task) { t.Status = models.StatusCompleted })
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Cloud"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return owner.broadcaster.SubscriberCount() > 0 }, 5*time.Second, 20*time.Millisecond)
	server := savedServerID(t, caller)
	ref := TaskRef{TaskID: remoteid.ID(server, task.ID), ProjectID: remoteid.ID(server, project.ID)}
	ctx, cancel := context.WithCancel(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}))
	defer cancel()
	ch := make(chan liveFrame, 8)
	go caller.streamLive(ctx, liveCommand{Op: "live", TaskOnly: true, Checklist: true, TaskID: ref.TaskID, TaskProjectID: ref.ProjectID, ProjectID: ref.ProjectID}, func(f liveFrame) bool {
		select {
		case ch <- f:
			return true
		case <-ctx.Done():
			return false
		}
	})
	next := func() models.TaskChecklist {
		t.Helper()
		for {
			select {
			case f := <-ch:
				if f.Event == "subscribed" {
					continue
				}
				require.Equal(t, "checklist", f.Event)
				return f.Data.(models.TaskChecklist)
			case <-time.After(4 * time.Second):
				t.Fatal("no checklist update")
			}
		}
	}
	require.Empty(t, next().Items)
	save := models.TaskChecklist{Mutation: "first", Items: []models.ChecklistItem{{ID: "local-key", Title: "First", Content: "Quote " + task.ID}}}
	result, err := actChecklist(caller, ctx, checklistArgs{TaskRef: ref, State: save})
	require.NoError(t, err)
	require.Equal(t, save.Items, result.Items)
	require.Equal(t, result, next())
	result.Items = []models.ChecklistItem{}
	result.Mutation = "clear"
	result, err = actChecklist(caller, ctx, checklistArgs{TaskRef: ref, State: result})
	require.NoError(t, err)
	require.Empty(t, result.Items)
	require.Empty(t, next().Items)
}
