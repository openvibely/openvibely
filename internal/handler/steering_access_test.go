package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/stretchr/testify/require"
)

func steeringEditor(t *testing.T, tc *TestContext, username string) models.Principal {
	t.Helper()
	ctx := targetOwnerContext(t)
	tc.handler.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "steering fixture")
	tc.handler.SetOrganizationService(org)
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := org.Accept(ctx, invite, username, "synthetic-password", "")
	require.NoError(t, err)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", member.UserID, "editor"))
	return member.Principal
}

func TestSteeringAccessAndSubmission(t *testing.T) {
	for _, kind := range []string{"chat", "task"} {
		t.Run(kind, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			owner := targetOwnerContext(t)
			bob := models.WithPrincipal(t.Context(), steeringEditor(t, tc, "bob"))
			agent := createAgent(t, tc.llmConfigRepo)
			task := &models.Task{ProjectID: "default", Title: "Owner execution", Prompt: "test", AgentID: &agent.ID, Status: models.StatusRunning, Category: models.CategoryActive}
			if kind == "chat" {
				task.Category = models.CategoryChat
			}
			require.NoError(t, tc.taskRepo.Create(owner, task))
			active := createOwnerExecution(t, tc.handler, task.ID, agent.ID)
			base := "/tasks/" + task.ID + "/thread"
			send := base
			if kind == "chat" {
				base = "/chat"
				send = base + "/send"
			}
			request := func(ctx context.Context, method, path string, values url.Values, status int) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(method, path+"?project_id=default", strings.NewReader(values.Encode())).WithContext(ctx)
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("HX-Request", "true")
				rec := httptest.NewRecorder()
				tc.echo.ServeHTTP(rec, req)
				require.Equal(t, status, rec.Code, "%s %s %s", method, path, rec.Body.String())
				return rec
			}
			access := func(ctx context.Context) steeringAccess {
				t.Helper()
				rec := request(ctx, "GET", base+"/steering-access", nil, http.StatusOK)
				require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
				var a steeringAccess
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &a))
				require.Equal(t, active.ID, a.ExecutionID)
				return a
			}
			pending := func() []models.ThreadInput {
				var rows []models.ThreadInput
				var err error
				if kind == "chat" {
					rows, err = tc.stores.ThreadInputs.ListPendingForChat(owner, task.ProjectID)
				} else {
					rows, err = tc.stores.ThreadInputs.ListPendingForTask(owner, task.ID)
				}
				require.NoError(t, err)
				return rows
			}
			require.True(t, access(owner).Allowed)
			require.False(t, access(bob).Allowed)
			form := url.Values{"message": {"Keep this draft"}, "agent_id": {agent.ID}, "expected_turn_id": {active.ID}}
			denied := request(bob, "POST", base+"/steer", form, http.StatusForbidden)
			require.Contains(t, denied.Body.String(), components.SteeringDeniedMessage)
			require.Empty(t, pending(), "denied steering must not create a queued follow-up")
			request(bob, "POST", send, form, http.StatusOK)
			rows := pending()
			require.Len(t, rows, 1)
			queued := rows[0]
			require.Equal(t, models.ThreadInputModeQueued, queued.InputMode)
			require.NotContains(t, access(owner).QueuedInputIDs, queued.ID)
			for _, actor := range []context.Context{bob, owner} {
				denied = request(actor, "POST", base+"/queued/"+queued.ID+"/steer", form, http.StatusForbidden)
				require.Contains(t, denied.Body.String(), components.SteeringDeniedMessage)
				require.Equal(t, rows, pending(), "conversion must preserve Bob's original queued follow-up")
			}
			request(owner, "POST", base+"/steer", form, http.StatusOK)
			require.Len(t, pending(), 2)
		})
	}
}

func TestEquivalentEditorsCanSteer(t *testing.T) {
	tc := NewStoreTestContext(t)
	alice := models.WithPrincipal(t.Context(), steeringEditor(t, tc, "alice"))
	bob := models.WithPrincipal(t.Context(), steeringEditor(t, tc, "bob"))
	agent := createAgent(t, tc.llmConfigRepo)
	task := &models.Task{ProjectID: "default", Title: "Peer execution", Prompt: "test", AgentID: &agent.ID, Status: models.StatusRunning, Category: models.CategoryActive}
	require.NoError(t, tc.taskRepo.Create(alice, task))
	active := createExecAs(t, alice, tc.handler, task.ID, agent.ID)
	ref := TaskRef{TaskID: task.ID}
	access, err := actSteeringAccess(tc.handler, bob, ref)
	require.NoError(t, err)
	require.Equal(t, active.ID, access.ExecutionID)
	require.True(t, access.Allowed)
	result, err := actThreadSteer(tc.handler, bob, threadSteerArgs{TaskRef: ref, Message: "from a peer", ExpectedTurnID: active.ID})
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputModeSteering, result.InputMode)
}

func TestBrowserFunctional_SteeringAccess(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	for _, kind := range []string{"chat", "task"} {
		t.Run(kind, func(t *testing.T) {
			checkSteeringBrowser(t, chrome, kind)
		})
	}
}

func checkSteeringBrowser(t *testing.T, chrome, kind string) {
	t.Helper()
	tc := NewStoreTestContext(t)
	bob := steeringEditor(t, tc, "bob")
	var active *models.Execution
	path := "/chat"
	ownerQueue := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: "default", InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "owner queue"}
	if kind == "chat" {
		active = createRunningChatStreamExecution(t, tc, "partial")
	} else {
		agent := createAgent(t, tc.llmConfigRepo)
		task := &models.Task{ProjectID: "default", Title: "Owner execution", Prompt: "test", AgentID: &agent.ID, Status: models.StatusRunning, Category: models.CategoryActive}
		require.NoError(t, tc.taskRepo.Create(targetOwnerContext(t), task))
		active = createOwnerExecution(t, tc.handler, task.ID, agent.ID)
		ownerQueue.Scope, ownerQueue.TaskID = models.ThreadInputScopeTask, task.ID
		path = "/tasks/" + task.ID
	}
	ownerQueue.AgentConfigID, ownerQueue.RunExecutionID = active.AgentConfigID, active.ID
	require.NoError(t, tc.stores.ThreadInputs.CreateQueued(targetOwnerContext(t), ownerQueue))
	// The local harness switches the authenticated principal independently of
	// the page so a stale grant can be exercised against the real POST guard.
	var owner atomic.Bool
	var steers atomic.Int32
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Use HTTP for role changes. A live socket retains its connection principal.
		if kind == "chat" && r.URL.Path == "/events/ws" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/fixture/owner" {
			owner.Store(r.URL.Query().Get("active") == "yes")
			w.WriteHeader(204)
			return
		}
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/steer") {
			steers.Add(1)
		}
		if !owner.Load() {
			r = r.WithContext(models.WithPrincipal(r.Context(), bob))
		}
		tc.echo.ServeHTTP(w, r)
	})
	runner := `<script>window.addEventListener('load',async()=>{
 const wait=async fn=>{for(let i=0;i<220;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn+' access='+document.querySelector('form[data-steering-access-endpoint]')?.dataset.steeringAccess+' model='+document.querySelector('form[data-steering-access-endpoint]')?.dataset.modelCatalogPending)};
 const check=(ok,reason)=>{if(!ok)throw Error(reason)};
 let result='pass';
 try {
  const form=document.querySelector('form[data-steering-access-endpoint]'), input=form.querySelector('[name=message]');
  const row='#thread-input-` + ownerQueue.ID + `', queued=()=>form.querySelector(row+' [hx-post*="/steer"]');
  const denied="You don't have the permissions required to steer this execution. Queue a follow-up instead.";
  const draft=text=>{input.value=text;input.dispatchEvent(new Event('input',{bubbles:true}))};
  const key=modifier=>input.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',ctrlKey:modifier,metaKey:modifier,bubbles:true,cancelable:true}));
  const action=()=>form.querySelector('[data-composer-running] button');
  const click=()=>action().dispatchEvent(new MouseEvent('click',{bubbles:true,cancelable:true,ctrlKey:true,metaKey:true}));
  await wait(()=>form.dataset.steeringAccess==='denied' && queued()?.disabled);
  check(!form.querySelector(row+' [aria-label="Edit message"]'),'another author’s message is editable');
  check(queued().dataset.tip===denied && !input.placeholder.includes('steers'),'denial hint');
  queued().dispatchEvent(new PointerEvent('pointerover',{bubbles:true,clientX:100,clientY:100}));
  await wait(()=>document.getElementById('ov-shared-tooltip')?.textContent===denied && !document.getElementById('ov-shared-tooltip').hidden);
  queued().click();draft('explicit queue');
  await wait(()=>!form._composerSendBlocked() && !action().disabled);
  const modifier=/Mac|iPhone|iPad|iPod|iOS/i.test(navigator.userAgentData?.platform||navigator.platform)?'Meta':'Control';
  document.dispatchEvent(new KeyboardEvent('keydown',{key:modifier}));
  check(action().disabled && action().dataset.tip===denied,'held modifier did not disable steering');
  document.dispatchEvent(new KeyboardEvent('keyup',{key:modifier}));
  check(!action().disabled,'modifier release left Queue disabled');
  key(true);click();
  await new Promise(r=>setTimeout(r,150));
  check(input.value==='explicit queue','denied shortcut discarded the draft');
  key(false);
  await wait(()=>form.querySelectorAll('[data-input-mode="queued"]').length===2 && input.value==='');
  await wait(()=>form.querySelector('[data-input-mode="queued"]:not('+row+') [aria-label="Edit message"]'));
  await fetch('/fixture/owner?active=yes');window.dispatchEvent(new Event('focus'));
  await wait(()=>form.dataset.steeringAccess==='allowed' && !queued()?.disabled);
  check(Array.from(form.querySelectorAll('[data-input-mode="queued"] button[hx-post*="/steer"]')).filter(b=>b.disabled).length===1,'owner must not elevate Bob’s queued message');
  queued().click();await wait(()=>form.querySelector(row)?.dataset.inputMode==='steering');
  draft('owner keyboard');key(true);await wait(()=>input.value==='');
  draft('owner click');click();await wait(()=>input.value==='');
  await fetch('/fixture/owner?active=no');draft('permission changed');key(true);
  await wait(()=>form.dataset.steeringAccess==='denied');
  check(input.value==='permission changed','403 discarded the draft');
 }catch(e){result=String(e.stack||e)}
 await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	runLiveProjectBrowser(t, chrome, app, path, "default", runner)
	require.Equal(t, int32(4), steers.Load(), "three authorized requests plus one stale grant")
	// Task queue saves can use the live socket. Assert the actual stored rows
	// independently of the transport used for the normal send.
	var pending []models.ThreadInput
	var err error
	if kind == "chat" {
		pending, err = tc.stores.ThreadInputs.ListPendingForChat(targetOwnerContext(t), "default")
	} else {
		pending, err = tc.stores.ThreadInputs.ListPendingForTask(targetOwnerContext(t), active.TaskID)
	}
	require.NoError(t, err)
	require.Len(t, pending, 4)
	var steered, queued []string
	for _, input := range pending {
		if input.InputMode == models.ThreadInputModeSteering {
			steered = append(steered, input.Content)
		} else {
			require.Equal(t, models.ThreadInputModeQueued, input.InputMode)
			queued = append(queued, input.Content)
		}
	}
	require.ElementsMatch(t, []string{"owner queue", "owner keyboard", "owner click"}, steered)
	require.Equal(t, []string{"explicit queue"}, queued, "only the explicit Enter should queue")
}
