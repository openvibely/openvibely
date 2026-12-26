package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

// Run the production transport in Chromium with controlled network completions
// and clocks. The native proxy deliberately ignores aborts to exercise both a
// stalled response and a late response after another attempt has succeeded.
func TestLiveWebSocketBrowserByteReplayAndNativeTicketRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	cases := []struct {
		name   string
		native bool
		script string
	}{
		{name: "git_settings_use_shared_socket", script: `
let http=0;
window.fetch=async()=>{http++;return new Response(null,{status:204})};
const ready={event:'ready',data:{ui_commands:'1',git_actions:'1'}};
const ids={task_id:'t'}, path='/tasks/t/worktree/action-settings?project_id=p';
const prefs=JSON.stringify({mode:'local',method:'ff',local_branch:'main'});
const save=()=>openVibelyJSON('git_save',path,{method:'POST',body:prefs},ids);
frame(sockets[0],ready);
const read=openVibelyJSON('git_settings',path,{},ids);
const cmd=sockets[0].sent.at(-1);
assert(cmd.op==='ui'&&cmd.mode==='git_settings'&&cmd.task_id==='t'&&cmd.project_id==='p','wrong Git scope');
frame(sockets[0],{id:cmd.id,event:'ui_result',data:{status:200,value:{preferences:JSON.parse(prefs)}}});
assert((await(await read).json()).preferences.method==='ff','missing Git settings');
const pending=save().then(()=>false,()=>true);
assert(sockets[0].sent.at(-1).fields.preferences[0]===prefs,'Git settings changed in transit');
sockets[0].close();assert(await pending,'lost save did not fail');
fireTimer(delay=>delay<1000);frame(sockets[1],ready);
assert(!http&&!sockets[1].sent.some(c=>c.mode==='git_save'),'Git save replayed');
sockets[1].close();fireTimer(delay=>delay<1000);frame(sockets[2],{event:'ready',data:{ui_commands:'1'}});
await save();assert(http===1,'server without Git commands needs HTTP');
`},
		{name: "ui_commands_are_not_replayed", script: `
let http=0;
window.fetch=async()=>{http++;return new Response(null,{status:204})};
const options={method:'POST',body:new URLSearchParams({message:'once'})};
const save=()=>openVibelyJSON('task_message','/tasks/t/thread?project_id=p',options,{task_id:'t'});
frame(sockets[0],{event:'ready',data:{ui_commands:'1'}});
const pending=save().then(()=>false,()=>true);
const sent=sockets[0].sent.at(-1);
assert(sent.op==='ui'&&sent.fields.message[0]==='once'&&sent.project_id==='p','command missing');
sockets[0].close(); assert(await pending,'lost acknowledgment should reject');
fireTimer(delay=>delay<1000);frame(sockets[1],{event:'ready',data:{ui_commands:'1'}});
assert(!http&&!sockets[1].sent.some(c=>c.op==='ui'),'write retried');
const read=openVibelyJSON('presence','/tasks/presence?project_id=p&task_id=a&task_id=b');
const cmd=sockets[1].sent.at(-1);
assert(cmd.fields.task_id.join(',')==='a,b','lost repeated task ids');
frame(sockets[1],{id:cmd.id,event:'ui_result',data:{status:200,value:{missing:['b']}}});
assert((await(await read).json()).missing[0]==='b'&&!http,'wrong read result');
sockets[1].close();fireTimer(delay=>delay<1000);frame(sockets[2],{event:'ready'});
await save();assert(http===1,'old server needs HTTP');
`},
		{name: "retry_controller_serializes_attempts", script: `
frame(sockets[0],{event:'ready'});
let attempts=[];
const retry=openVibelyRetry(attempt=>attempts.push(attempt));
assert(retry.start() && attempts.length===1,'initial attempt');
assert(!retry.start() && timers.size===0,'overlapping attempt');
attempts[0].fail();attempts[0].fail();
assert(timers.size===1,'duplicate failure scheduled extra retry');
assert(!retry.start(),'started during backoff');
fireTimer(delay=>delay===1000);
assert(attempts.length===2 && retry.active,'retry not active');
attempts[0].success();
assert(retry.active,'late success cancelled current attempt');
attempts[1].fail();fireTimer(delay=>delay===2000);
attempts[2].fail();fireTimer(delay=>delay===4000);
attempts[3].success();assert(timers.size===0 && !retry.active,'success left work pending');
retry.fail();fireTimer(delay=>delay===1000);
retry.cancel();attempts[4].fail();assert(timers.size===0,'cancelled attempt scheduled retry');
retry.fail();retry.dispose();assert(timers.size===0 && !retry.start(),'disposed retry restarted');
`},
		{name: "subscription_retry_waits_for_status", script: `
frame(sockets[0],{event:'ready'});
const sub=openVibelyLive.computer('project','task',{},{}), socket=sockets[0];
const id=socket.sent.find(c=>c.op==='computer').id;
frame(socket,{id,event:'subscribed'});frame(socket,{id,event:'retry'});
fireTimer(delay=>delay===1000);
frame(socket,{id,event:'subscribed'});frame(socket,{id,event:'retry'});
fireTimer(delay=>delay===2000);
frame(socket,{id,event:'computer_status',data:{ready:false}});
frame(socket,{id,event:'retry'});fireTimer(delay=>delay===1000);
frame(socket,{id,event:'retry'});sub.close();
assert(timers.size===0,'closed subscription retained retry');
`},

		{name: "chat_window_navigation", script: `
const socket=sockets[0];
const main=document.createElement('main');main.id='main-content';document.body.append(main);
openVibelyLive.live('p','',{taskState:true});
frame(socket,{event:'ready'});
const cmd=socket.sent.find(c=>c.op==='live');
assert(!cmd.chat_window,'Tasks requested Chat revisions');
socket.sent=[];
main.innerHTML='<section id="chat-page-root" data-project-id="p"><div id="chat-messages" data-window-limit="5"></div></section>';
const swap=()=>document.dispatchEvent(new CustomEvent('htmx:afterSwap',{detail:{target:main}}));
swap();swap();
main.replaceChildren();
document.dispatchEvent(new Event('htmx:historyRestore'));
assert(socket.sent.length===2 && socket.sent.every(c=>c.op==='set_chat_window' && c.id===cmd.id),'restarted or missed project subscription');
assert(socket.sent[0].chat_window===5 && socket.sent[1].chat_window===0,'wrong Chat window');
`},
		{name: "push_prompt_and_revision", script: `
document.body.insertAdjacentHTML('beforeend','<section id="chat-page-root" data-project-id="p"><div id="chat-messages" data-window-limit="5"></div></section>');
const socket=sockets[0];
let prompt,state;
const sub=openVibelyLive.live('p','',{taskState:true,promptTaskIDs:[''],listeners:{
 chat_new_message:e=>prompt=JSON.parse(e.data).prompt_reference,
 chat_response_done:e=>state=JSON.parse(e.data).chat_state
}});
frame(socket,{event:'ready'});
const cmd=socket.sent.find(c=>c.op==='live');
assert(cmd.chat_window===5 && cmd.prompt_task_ids[0]==='','missing viewer scope');
socket.sent=[];
frame(socket,{id:cmd.id,event:'chat_new_message',data:{exec_id:'one'},prompt_reference:{id:'one'}});
frame(socket,{id:cmd.id,event:'chat_response_done',data:{exec_id:'one'},chat_window:5,chat_state:{revision:'final'}});
assert(prompt?.id==='one' && state?.revision==='final' && !socket.sent.length,'missing inline payload');
sub.setPromptTasks(['t']);
assert(socket.sent.length===1 && socket.sent[0].op==='set_prompt_tasks' && socket.sent[0].id===cmd.id && socket.sent[0].prompt_task_ids[0]==='t','wrong updated scope');
assert(sub.command.prompt_task_ids[0]==='t','reconnect lost updated scope');
`},
		{name: "prompt_requests_use_shared_socket", script: `
frame(sockets[0],{event:'ready'});
const socket=sockets[0], scope={project_id:'p',task_id:'t'};
let got, failed=false, aborted=false;
openVibelyLive.promptNavigation(scope,'index','').then(value=>got=value);
let cmd=socket.sent.at(-1);
assert(cmd.op==='prompt_navigation' && cmd.project_id==='p' && cmd.mode==='index','wrong request');
frame(socket,{id:cmd.id,event:'done',data:{items:[{id:'one'}]}});
await Promise.resolve();
assert(got.items[0].id==='one' && timers.size===0,'response not delivered or deadline leaked');
const controller=new AbortController();
openVibelyLive.promptNavigation(scope,'window','old',controller.signal).catch(error=>aborted=error.name==='AbortError');
cmd=socket.sent.at(-1);controller.abort();
assert(socket.sent.at(-1).op==='unsubscribe','abort did not cancel server work');
frame(socket,{id:cmd.id,event:'done',data:{items:[]}});
await Promise.resolve();assert(aborted && timers.size===0,'abort cleanup failed');
openVibelyLive.promptNavigation(scope,'index','').catch(()=>failed=true);
cmd=socket.sent.at(-1);frame(socket,{id:cmd.id,event:'error',data:'denied'});
await Promise.resolve();assert(failed && timers.size===0,'failed request retained resources');
let disconnected=false;
openVibelyLive.promptNavigation(scope,'index','').catch(()=>disconnected=true);
socket.close();await Promise.resolve();assert(disconnected,'disconnect left request hanging');
fireTimer(delay=>delay<1000);frame(sockets[1],{event:'ready'});
assert(!sockets[1].sent.some(c=>c.op==='prompt_navigation'),'stale request replayed');
let recovered=false;
openVibelyLive.promptNavigation(scope,'index','').then(()=>recovered=true);
cmd=sockets[1].sent.at(-1);frame(sockets[1],{id:cmd.id,event:'done',data:{items:[]}});
await Promise.resolve();assert(recovered && timers.size===0,'request after reconnect failed');
let timedOut=false;
openVibelyLive.promptNavigation(scope,'index','').catch(()=>timedOut=true);
fireTimer(delay=>delay===35000);await Promise.resolve();assert(timedOut && timers.size===0,'deadline did not clean up');
assert(sockets.length===2,'request created its own connection');
`},
		{name: "byte_exact_replay", script: `
const encoder = new TextEncoder();
const length = value => encoder.encode(value).length;
let output = '';
let subscription = openVibelyLive.execution('execution', 0, 'project');
subscription.onmessage = event => { output += event.data; };
let socket = sockets[0];
frame(socket, {event:'ready'});
let id = socket.sent[0].id;
const initial = '\uFEFFhello';
frame(socket, {id, event:'message', data:initial, offset:length(initial)});
frame(socket, {id, event:'message', data:initial, offset:length(initial)});
assert(output === initial, 'leading BOM lost or duplicate replay applied');
socket.close();
fireTimer(delay => delay < 1000);
socket = sockets[1];
frame(socket, {event:'ready'});
assert(socket.sent[0].offset === length(output), 'reconnect offset differs from applied bytes');
const replay = initial + '\uFEFF日本語';
frame(socket, {id, event:'message', data:replay, offset:length(replay)});
assert(output === replay, 'BOM lost at overlap boundary');
// Recreate the view using its persisted output length on the same connection.
subscription.close();
subscription = openVibelyLive.execution('execution', length(output), 'project');
subscription.onmessage = event => { output += event.data; };
id = socket.sent.at(-1).id;
assert(socket.sent.at(-1).offset === length(replay), 'navigation persisted the wrong byte cursor');
const finalOutput = replay + '\uFEFFtail';
frame(socket, {id, event:'message', start:length(replay), data:'\uFEFFtail', offset:length(finalOutput)});
frame(socket, {id, event:'done', data:'completed'});
assert(output === finalOutput, 'content changed across frame/navigation boundary');
assert(subscription.readyState === 2 && sockets.length === 2 && socket.readyState === 1, 'completion replaced the shared connection');
assert(timers.size === 0, 'unexpected timer left after recovery');
`},
		{name: "queue_opt_in_survives_subscription_changes", script: `
const socket=sockets[0], project=window._sidebarSSE=openVibelyLive.live('project','',{taskState:true});
frame(socket,{event:'ready'});
const id=project.command.id;
function optIn(projectId='project') {
 const detail={verb:'post',target:{id:'task-thread-messages'},elt:{id:'task-thread-form',closest:()=>({dataset:{taskId:'task',projectId}})},headers:{}};
 document.dispatchEvent(new CustomEvent('htmx:configRequest',{detail}));
 return detail.headers['X-OpenVibely-Live-Queue'];
}
assert(optIn()==='task','missing opt-in before subscription');
frame(socket,{id,event:'subscribed',data:{task_state:true}});
assert(optIn()==='task','owner decides HTML fallback');
frame(socket,{id,event:'subscribed',data:{task_state:true,task_queue:true}});
assert(optIn()==='task'&&!optIn('other'),'wrong queue scope');
frame(socket,{id,event:'retry'});
assert(optIn()==='task','missing opt-in during retry');
socket.close();
assert(optIn()==='task','missing opt-in while disconnected');
`},
		{name: "task_snapshot_recovery", script: `
const socket=sockets[0];
const project=window._sidebarSSE=openVibelyLive.live('project','',{taskState:true});
frame(socket,{event:'ready'});
const id=project.command.id;
frame(socket,{id,event:'subscribed',data:{task_state:true}});
socket.sent=[];
frame(socket,{event:'reconcile'});
assert(socket.sent.length===1 && socket.sent[0].op==='refresh_tasks','older server lost recovery fallback');
frame(socket,{id,event:'subscribed',data:{task_state:true,task_recovery:true}});
socket.sent=[];
frame(socket,{event:'reconcile'});
assert(socket.sent.length===0,'duplicate recovery request');
frame(socket,{event:'servers_changed'});
assert(socket.sent.length===1 && socket.sent[0].op==='refresh_tasks','server changes must still refresh');
socket.sent=[];
let status;
window.addEventListener('openvibely-servers-changed', e=>status=e.detail.statuses[0].status);
frame(socket,{event:'servers_changed',data:{board_refresh:true,statuses:[{status:'connected'}]}});
assert(status==='connected' && !socket.sent.length,'pushed server update caused a second read');
`},
		{name: "thread_recovers_after_loss", script: `
const socket=sockets[0];
const project=openVibelyLive.live('project','',{});
const thread=openVibelyLive.thread('project','task',{});
frame(socket,{event:'ready'});
const id=thread.command.id;
frame(socket,{id,event:'subscribed'});
thread.command.task_project_id='owner';
socket.sent=[];
frame(socket,{event:'reconcile'});
assert(socket.sent.length===2 && socket.sent[0].op==='unsubscribe' && socket.sent[0].id===id,'wrong subscription released');
const renewed=socket.sent[1];
assert(renewed.id===id && renewed.task_only && renewed.task_id==='task' && renewed.task_project_id==='owner','lost thread ownership');
frame(socket,{id,event:'subscribed'});
let received=0;
thread.addEventListener('file_modified',()=>received++);
frame(socket,{id,event:'file_modified',data:'file'});
assert(received===1 && project.readyState===1 && sockets.length===1,'thread recovery interrupted live delivery');
thread.close();socket.sent=[];
frame(socket,{event:'reconcile'});
assert(!socket.sent.length,'closed thread renewed');
`},
		{name: "computer_recovers_after_loss_and_reconnect", script: `
let snapshots=0;
openVibelyLive.live('project','task',{});
const computer=openVibelyLive.computer('project','task',{viewer_mode:'view'}, {listeners:{computer_status:()=>snapshots++}});
const permission=openVibelyLive.computer('project','',{},{});
const socket=sockets[0];
frame(socket,{event:'ready'});
const commands=socket.sent.filter(command=>command.op==='computer');
assert(commands.length===2,'missing computer subscriptions');
socket.sent=[];
frame(socket,{event:'reconcile'});
assert(socket.sent.length===4,'loss recovery did not renew both computer subscriptions');
for (const command of commands) {
  assert(socket.sent.some(c=>c.op==='unsubscribe' && c.id===command.id),'missing unsubscribe');
  assert(socket.sent.some(c=>c.op==='computer' && c.id===command.id),'missing replacement subscription');
}
assert(timers.size===0,'loss recovery installed a timer');
frame(socket,{id:commands[0].id,event:'computer_status',data:{enabled:true}});
assert(snapshots===1,'snapshot not delivered');
socket.close();
fireTimer(delay=>delay<1000);
const reconnected=sockets[1];
frame(reconnected,{event:'ready'});
assert(reconnected.sent.filter(command=>command.op==='computer').length===2,'reconnect did not restore computer subscriptions');
frame(reconnected,{id:commands[0].id,event:'computer_status',data:{enabled:false}});
assert(snapshots===2,'reconnect snapshot not delivered');

computer.close();permission.close();reconnected.sent=[];
frame(reconnected,{event:'reconcile'});
assert(reconnected.sent.length===0,'closed computer subscriptions were recovered');
assert(sockets.length===2 && timers.size===0,'reconciliation created a socket or timer');
`},
		{name: "stalled_native_headers", native: true},
		{name: "stalled_native_body", native: true},
	}
	// The cases replace window timers and sockets. Give each its own global
	// object and storage, while paying for one browser process tree.
	openPage := transportBrowser(t, chrome)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nativeAttr := "false"
			setup, script := "", tc.script
			if tc.native {
				nativeAttr = "true"
				setup = fmt.Sprintf(`
const stallBody = %t;
let releaseStalled, requests = [];
window.fetch = function(url, options) {
    assert(url === '/events/native-ticket', 'unexpected request');
    requests.push(options);
    if (requests.length === 1) {
        const pending = new Promise(resolve => { releaseStalled = resolve; });
        return stallBody ? Promise.resolve({ok:true, json:() => pending}) : pending;
    }
    return Promise.resolve({ok:true, json:async() => ({url:'ws://localhost/recovered', ticket:'replacement'})});
};`, tc.name == "stalled_native_body")
				script = `
const subscription = openVibelyLive.execution('execution', 7, 'project');
await checkpoint();
assert(requests.length === 1 && sockets.length === 0, 'initial ticket request not pending');
fireTimer(delay => delay === 10000);
await checkpoint();
assert(requests[0].signal.aborted, 'deadline did not abort native request');
assert(timers.size === 1, 'timeout did not schedule recovery');
fireTimer(delay => delay < 1000);
await checkpoint();
assert(requests.length === 2 && sockets.length === 1, 'native ticket retry did not recover');
assert(!requests[1].signal.aborted && timers.size === 0, 'successful ticket retained its deadline');
const socket = sockets[0];
assert(socket.protocols[1] === 'ticket.replacement', 'wrong ticket selected');
frame(socket, {event:'ready'});
assert(socket.sent[0].offset === 7, 'pending execution was not resumed');
// Even a proxy that delivers an aborted response late cannot open another socket.
const stale = {url:'ws://localhost/stale', ticket:'stale'};
releaseStalled(stallBody ? stale : {ok:true, json:async() => stale});
await checkpoint();
window.dispatchEvent(new Event('online'));
await checkpoint();
assert(sockets.length === 1 && requests.length === 2 && timers.size === 0, 'late ticket created a duplicate connection');
`
			}
			page := `<html data-openvibely-native-window="` + nativeAttr + `"><head><script>
const reportFetch = window.fetch.bind(window);
const originalSetTimeout = window.setTimeout.bind(window);
const checkpoint = () => new Promise(resolve => originalSetTimeout(resolve, 0));
function assert(value, message) { if (!value) throw Error(message); }
const timers = new Map();
let nextTimer = 0;
window.setTimeout = function(callback, delay) { const id = ++nextTimer; timers.set(id, {callback, delay}); return id; };
window.clearTimeout = function(id) { timers.delete(id); };
function fireTimer(match) {
    const entry = Array.from(timers).find(([, timer]) => match(timer.delay));
    assert(entry, 'expected timer missing');
    timers.delete(entry[0]); entry[1].callback();
}
const sockets = [];
window.WebSocket = class {
    static OPEN = 1;
    constructor(url, protocols) { this.url = url; this.protocols = protocols; this.readyState = 1; this.sent = []; sockets.push(this); }
    send(command) { this.sent.push(JSON.parse(command)); }
    close() { this.readyState = 3; this.onclose?.(); }
};
function frame(socket, payload) { socket.onmessage({data:JSON.stringify(payload)}); }
` + setup + `
window.addEventListener('load', async function() {
    try {
` + script + `
        await reportFetch('/test/result?result=pass');
    } catch (error) {
        await reportFetch('/test/result?result=' + encodeURIComponent(error.stack));
    }
});
</script><script src="/static/retry.js"></script><script src="/static/live-transport.js"></script></head><body></body></html>`
			result := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/test/result" {
					result <- r.URL.Query().Get("result")
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, page)
			}))
			defer server.Close()
			openPage(t, server.URL)
			select {
			case got := <-result:
				require.Equal(t, "pass", strings.TrimSpace(got))
			case <-time.After(30 * time.Second):
				t.Fatal("transport browser regression timed out")
			}
		})
	}
}

// transportBrowser returns a page opener for sequential transport fixtures.
// A fresh debugger connection owns each context and disposes it on detach.
func transportBrowser(t *testing.T, chrome string) func(*testing.T, string) {
	t.Helper()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--remote-debugging-port=0", "about:blank")
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	t.Cleanup(func() { stopHandlerBrowserProcess(t, cmd) })

	// startHandlerBrowserProcess assigns an isolated profile to the command.
	var profile string
	for _, arg := range cmd.Args {
		if path, ok := strings.CutPrefix(arg, "--user-data-dir="); ok {
			profile = path
			break
		}
	}
	require.NotEmpty(t, profile)
	var endpoint string
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
		lines := strings.Fields(string(data))
		if err != nil || len(lines) < 2 {
			return false
		}
		endpoint = "ws://127.0.0.1:" + lines[0] + lines[1]
		return true
	}, 10*time.Second, 25*time.Millisecond)

	return func(t *testing.T, url string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, endpoint, nil)
		require.NoError(t, err)
		t.Cleanup(func() { conn.CloseNow() })
		call := func(id int, method string, params map[string]any) string {
			t.Helper()
			require.NoError(t, wsjson.Write(ctx, conn, map[string]any{"id": id, "method": method, "params": params}))
			var reply struct {
				ID     int
				Error  *struct{ Message string }
				Result struct{ BrowserContextID string }
			}
			require.NoError(t, wsjson.Read(ctx, conn, &reply))
			require.Equal(t, id, reply.ID)
			require.Nil(t, reply.Error)
			return reply.Result.BrowserContextID
		}
		id := call(1, "Target.createBrowserContext", map[string]any{"disposeOnDetach": true})
		require.NotEmpty(t, id)
		call(2, "Target.createTarget", map[string]any{"url": url, "browserContextId": id})
	}
}
