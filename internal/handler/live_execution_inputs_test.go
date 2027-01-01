package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func TestExecutionInputSnapshotBatches(t *testing.T) {
	for _, n := range []int{5, 10, 100} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			tc, server := liveTestServer(t)
			h := tc.handler
			reads := &questionReadCounter{ChatInputRequestStore: h.chatInputRequestRepo}
			h.chatInputRequestRepo = reads
			agent, err := tc.llmConfigRepo.GetDefault(targetOwnerContext(t))
			require.NoError(t, err)
			var commands []liveCommand
			for i := range n {
				task := createTask(t, h, "default", fmt.Sprintf("Running %d", i))
				ex := createExec(t, h, task.ID, agent.ID, func(e *models.Execution) { e.Status = models.ExecRunning })
				cmd := executionCommand(ex.ID, ex, 0)
				cmd.Inputs = true
				commands = append(commands, cmd)
			}
			for attempt := range 2 {
				client := dialLive(t, server.URL)
				start := time.Now()
				for _, cmd := range commands {
					client.send(t, cmd)
				}
				seen := map[string]bool{}
				for len(seen) < n {
					select {
					case f, ok := <-client.frames:
						require.True(t, ok)
						if f.Event == "subscribed" {
							continue
						}
						require.Equal(t, "input_snapshot", f.Event)
						require.Equal(t, "", f.Data)
						require.False(t, seen[f.ID])
						seen[f.ID] = true
					case <-time.After(5 * time.Second):
						t.Fatal("missing input snapshot")
					}
				}
				count := reads.reads.Swap(0)
				t.Logf("n=%d attempt=%d questionSQL=%d elapsed=%s", n, attempt, count, time.Since(start))
				require.Positive(t, count)
				require.Less(t, count, int64(n))
				client.conn.CloseNow()
			}
		})
	}
}

func TestExecutionInputSnapshotLiveAndReconnect(t *testing.T) {
	tc, server := liveTestServer(t)
	h := tc.handler
	ex := createRunningChatStreamExecution(t, tc, "hello")
	cmd := executionCommand("live", ex, 5)
	cmd.Inputs = true
	client := dialLive(t, server.URL)
	client.send(t, cmd)
	require.Equal(t, "", client.next(t, "live", "input_snapshot").Data)
	q, err := h.chatInputRequests.create("default", ex.ID, []chatInputRequestQuestion{{ID: "q", Question: "Choose <script>"}})
	require.NoError(t, err)
	require.NoError(t, h.persistChatInputRequest(targetOwnerContext(t), q))
	frame := client.next(t, "live", "input_snapshot")
	require.Contains(t, frame.Data, q.ID)
	require.NotContains(t, frame.Data, "<script>")
	h.executionStreamHub.Publish(events.ExecutionStreamEvent{Type: events.ExecutionStreamDelta, ExecID: ex.ID, Offset: 6, Delta: "!"})
	frame = client.next(t, "live", "message")
	require.Equal(t, 5, frame.Start)
	require.Equal(t, 6, frame.Offset)
	require.NoError(t, h.persistChatInputRequestResolution(targetOwnerContext(t), q.ID, "default", nil))
	require.Equal(t, "", client.next(t, "live", "input_snapshot").Data)
	client.conn.CloseNow()
	approval, err := h.chatInputRequests.create("default", ex.ID, q.Questions, &persistence.ChatInstallationRequest{Manifest: []byte(`{"platform":"test","dependencies":[{"name":"sample"}]}`)})
	require.NoError(t, err)
	require.NoError(t, h.persistChatInputRequest(targetOwnerContext(t), approval))
	client = dialLive(t, server.URL)
	client.send(t, cmd)
	frame = client.next(t, "live", "input_snapshot")
	require.Contains(t, frame.Data, "sample")
	require.NotContains(t, frame.Data, q.ID)
}

func TestBrowserFunctional_ExecutionInputSnapshotInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	h, e, configs := setupTestHandler(t)
	h.SetExecutionStreamHub(events.NewExecutionStreamHub())
	agent := createAgent(t, configs)
	project := createProject(t, h, "Live questions")
	task := createTask(t, h, project.ID, "Stream")
	run := createExec(t, h, task.ID, agent.ID, func(e *models.Execution) { e.Status = models.ExecRunning })
	q, err := h.chatInputRequests.create(project.ID, run.ID, []chatInputRequestQuestion{{ID: "q", Question: "Choose"}})
	require.NoError(t, err)
	approval, err := h.chatInputRequests.create(project.ID, run.ID, q.Questions, &persistence.ChatInstallationRequest{Manifest: []byte(`{"platform":"test","dependencies":[{"name":"sample"}]}`)})
	require.NoError(t, err)
	result := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/fixture":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<!doctype html><main id="page"></main><script>const project=%q,id=%q;</script>`, project.ID, run.ID)
			fmt.Fprint(w, executionInputFixture)
		case "/ask":
			ctx := models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			for _, item := range []*chatInputRequest{q, approval} {
				if err := h.persistChatInputRequest(ctx, item); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
			}
		case "/resolve":
			for _, item := range []*chatInputRequest{q, approval} {
				if err := h.persistChatInputRequestResolution(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}), item.ID, project.ID, nil); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
			}
		case "/report":
			result <- r.URL.Query().Get("error")
		default:
			e.ServeHTTP(w, r)
		}
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", server.URL+"/fixture")
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case msg := <-result:
		require.Empty(t, msg)
	case <-time.After(20 * time.Second):
		t.Fatal("Chrome timeout")
	}
}

const executionInputFixture = `
<script src="/static/retry.js"></script><script src="/static/live-transport.js"></script>
<script src="/static/thread-snapshots.js"></script><script src="/static/chat-input-requests.js"></script><script src="/static/skill-dependencies.js"></script>
<script>
(async()=>{
 const cache=openVibelyThreadCache, page=document.getElementById('page');
 const wait=async fn=>{for(let i=0;i<250;i++){if(fn())return;await new Promise(r=>setTimeout(r,15))}throw Error('timeout: '+fn)};
 let extra=0;
 const send=WebSocket.prototype.send;
 WebSocket.prototype.send=function(body){if(JSON.parse(body).mode==='questions')extra++;return send.call(this,body)};
 const request=window.fetch;window.fetch=(url,...args)=>{if(String(url).startsWith('/chat/input-requests'))extra++;return request(url,...args)};
 const mount=html=>{page.innerHTML=html;document.dispatchEvent(new CustomEvent('htmx:afterSwap',{detail:{target:page}}))};
 const empty='<div id="task-thread-view" data-project-id="'+project+'"><div data-execution-pair data-exec-id="'+id+'" data-exec-status="running" data-skill-approvals-loaded="'+project+'"></div></div>';
 const cards=()=>page.querySelectorAll('[data-chat-input-request-id]');
 const view=cache.execution(id,project,'');
 const state=()=>cache.inputState(page,project,id)?.inputs;
 await wait(()=>state()?.html==='');view.close();
 await fetch('/ask');await wait(()=>state()?.html.includes('sample'));
 mount(empty);await wait(()=>cards().length===2);
 if(!cards()[0]._chatInputInitialized||!page.querySelector('[data-skill-dependency-details]').textContent.includes('sample'))throw Error('uninitialized cards');
 const stale=page.innerHTML;
 window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));
 window.dispatchEvent(new CustomEvent('sse-chat-live-event',{detail:{type:'chat_user_input_requested',exec_id:id,project_id:project}}));
 mount(stale);if(cards().length!==2)throw Error('duplicate cards');
 mount('');await fetch('/resolve');await wait(()=>state()?.html==='');
 mount(stale);if(cards().length)throw Error('stale cards');
 cache.suppressReplay(id,project);
 mount(stale);const pair=page.firstChild.firstChild;
 const stream=cache.windowExecution(id,project,0,pair);await wait(()=>!cards().length);
 if(cache.runs.size || extra)throw Error('full replay or duplicate lookup '+extra);
 stream.close();await fetch('/report');
})().catch(e=>fetch('/report?error='+encodeURIComponent(e.stack)));
</script>`

func TestExecutionInputSnapshotRemote(t *testing.T) {
	viewer, e := setupHubHandler(t)
	viewer.broadcaster = events.NewBroadcaster()
	viewer.remoteHub().OnTask = viewer.broadcaster.Publish
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.SetExecutionStreamHub(events.NewExecutionStreamHub())
	owner.broadcaster = events.NewBroadcaster()
	project := createProject(t, owner, "Question owner")
	agent := createAgent(t, owner.llmConfigRepo)
	task := createTask(t, owner, project.ID, "Remote questions")
	run := createExec(t, owner, task.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning })
	q, err := owner.chatInputRequests.create(project.ID, run.ID, []chatInputRequestQuestion{{ID: "choice", Question: "Remote choice"}})
	require.NoError(t, err)
	require.NoError(t, owner.persistChatInputRequest(targetOwnerContext(t), q))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Owner"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return owner.broadcaster.SubscriberCount() > 0 }, 5*time.Second, 20*time.Millisecond)
	sid := savedServerID(t, viewer)
	web := httptest.NewServer(e)
	defer web.Close()
	client := dialLive(t, web.URL)
	cmd := liveCommand{Op: "execution", ID: "remote", ProjectID: remoteid.ID(sid, project.ID), ExecID: remoteid.ID(sid, run.ID), Inputs: true}
	client.send(t, cmd)
	frame := client.next(t, cmd.ID, "input_snapshot")
	for _, s := range []string{cmd.ProjectID, cmd.ExecID, remoteid.ID(sid, q.ID), "Remote choice"} {
		require.Contains(t, frame.Data, s)
	}
	require.NoError(t, owner.persistChatInputRequestResolution(targetOwnerContext(t), q.ID, project.ID, nil))
	require.Equal(t, "", client.next(t, cmd.ID, "input_snapshot").Data)
}

type pausedInputRead struct {
	persistence.ChatInputRequestStore
	started, release chan struct{}
	once             sync.Once
}

func (p *pausedInputRead) ListByExecutions(ctx context.Context, project string, ids []string) ([]persistence.ChatInputRequestRecord, error) {
	records, err := p.ChatInputRequestStore.ListByExecutions(ctx, project, ids)
	paused := false
	p.once.Do(func() { paused = true; close(p.started) })
	if paused {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.release:
		}
	}
	return records, err
}
func TestExecutionInputSnapshotDuringRead(t *testing.T) {
	tc, server := liveTestServer(t)
	h := tc.handler
	ex := createRunningChatStreamExecution(t, tc, "hello")
	slow := &pausedInputRead{ChatInputRequestStore: h.chatInputRequestRepo, started: make(chan struct{}), release: make(chan struct{})}
	h.chatInputRequestRepo = slow
	client := dialLive(t, server.URL)
	cmd := executionCommand("stream", ex, 0)
	cmd.Inputs = true
	client.send(t, cmd)
	select {
	case <-slow.started:
	case <-time.After(time.Second):
		t.Fatal("read not started")
	}
	defer close(slow.release)
	require.Equal(t, "hello", client.next(t, cmd.ID, "message").Data)
	q, err := h.chatInputRequests.create("default", ex.ID, []chatInputRequestQuestion{{ID: "choice", Question: "Late question"}})
	require.NoError(t, err)
	require.NoError(t, h.persistChatInputRequest(targetOwnerContext(t), q))
	require.Contains(t, client.next(t, cmd.ID, "input_snapshot").Data, q.ID)
}

func TestExecutionInputSnapshotReadFailureKeepsText(t *testing.T) {
	tc, server := liveTestServer(t)
	h := tc.handler
	ex := createRunningChatStreamExecution(t, tc, "")
	h.chatInputRequestRepo = &pageQuestionReader{ChatInputRequestStore: h.chatInputRequestRepo, fail: true}
	client := dialLive(t, server.URL)
	cmd := executionCommand("stream", ex, 0)
	cmd.Inputs = true
	client.send(t, cmd)
	client.next(t, cmd.ID, "input_unavailable")
	h.executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: ex.ID, Type: events.ExecutionStreamDelta, Delta: "text", Offset: 4})
	require.Equal(t, "text", client.next(t, cmd.ID, "message").Data)
}
