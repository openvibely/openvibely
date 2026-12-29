import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import vm from 'node:vm';

const window = new EventTarget(), document = new EventTarget();
document.getElementById = () => null;
const calls = [];
const watches = new Map();
let release, delay = false, fail = false, emptyReference = false;
window.openVibelyLive = {promptNavigation: async (scope, mode, anchor, signal) => {
    calls.push({...scope, mode, anchor});
    if (delay) await new Promise(resolve => { release = resolve; });
    if (fail) throw Error('unavailable');
    if (mode === 'preview') return {prompt:'A prompt', response:'An answer'};
    if (mode === 'reference') return {items:emptyReference ? null : [{id:anchor, task_id:scope.task_id || 'new-chat-task', order:'2', started_at:'2026'}]};
    return {items: [{id: 'one', task_id:scope.task_id || 'chat-task', order:'1', started_at:'2026'}], has_earlier: false};
}, live(project, task, handlers) {
    assert.equal(task,'');
    watches.set(project,handlers);
    setTimeout(()=>handlers.onopen(),0);
    return {setPromptTasks(ids){handlers.promptTaskIDs=ids;},close(){watches.delete(project);}};
}};
const context = vm.createContext({window, document, URL, URLSearchParams, AbortController, TextEncoder, TextDecoder,
    location: {origin: 'http://localhost', search:''}, setTimeout, clearTimeout, setInterval:()=>0, clearInterval,
    fetch() { throw Error('Prompt indexes must use WebSocket'); }});
for (const file of ['thread-snapshots.js','prompt-history.js']) vm.runInContext(readFileSync(new URL('../../assets/'+file, import.meta.url), 'utf8'), context);
const emit = (name, detail) => { const event = new Event(name); event.detail = detail; window.dispatchEvent(event);
    if(name==='sse-task-event'||name==='sse-chat-live-event') {
        const project=detail.project_id || (detail.task_id?.startsWith('remote:')?'remote:p':'p');
        watches.get(project)?.listeners[detail.type]?.({data:JSON.stringify(detail)});
    }
};
const settle = () => new Promise(resolve => setTimeout(resolve, 15));
const create = (projectID, taskID = null, instanceID = '') => window.createPromptHistory({
    dataset: {promptProjectId: projectID, promptInstanceId: instanceID}, hasAttribute: () => false,
    closest: () => taskID === null ? null : ({dataset: {taskId: taskID}})
}, () => {});
let task = create('p', 'local');
let remote = create('remote:p', 'remote:task');
const chat = create('p'), remoteChat = create('remote:p'), sideChat = create('p', 'page-task', 'example');
await settle();
assert.equal(calls.length, 5);
assert.deepEqual([...watches.get('p').promptTaskIDs], ['local','']);
assert.deepEqual([...watches.get('remote:p').promptTaskIDs], ['remote:task','']);
assert.equal(task.ready, true);
calls.length = 0;
await Promise.all([task.preview('one'), task.preview('one')]);
assert.equal(calls.length, 1, 'pending preview requests are shared');
task.destroy(); task = create('p','local');
assert.equal(task.ready, true, 'return is synchronously ready');
assert.equal(task.items.length, 1);
await task.preview('one');
await settle();
assert.equal(calls.length, 1, 'return and repeated hover do not fetch');
emit('sse-live-connected',{reconnected:true}); await settle();
assert.equal(calls.length,1,'sidebar retarget is not a cache reconnect');
assert.equal(watches.size,2,'one live subscription per cached project');
calls.length = 0;
remote.destroy();
const event = {type:'task_thread_execution_started',task_id:'remote:task',exec_id:'two'};
emit('sse-task-event',event); emit('sse-task-event',event);
await settle();
assert.equal(calls.length, 1);
assert.equal(calls[0].mode, 'reference', 'only new execution metadata is fetched');
remote = create('remote:p','remote:task');
assert.equal(remote.items.length, 2, 'remote changes update the offscreen cached rail');
await settle();
assert.equal(calls.length, 1, 'reopening remote thread needs no fetch');
// Existing prompt updates invalidate previews without reloading IDs.
calls.length=0;
emit('sse-task-event',{type:'task_thread_input_applied',task_id:'local',exec_id:'one'});
await settle();
assert.equal(calls.length,0);
await task.preview('one');
assert.equal(calls.length,1);
// An empty rerun reference must not dirty the cache or refetch on return.
emptyReference=true; calls.length=0;
emit('sse-task-event',{type:'task_thread_execution_started',task_id:'local',exec_id:'rerun'});
await settle(); emptyReference=false;
task.destroy(); task=create('p','local'); await settle();
assert.equal(calls.length,1,'rerun needs only its reference lookup');
assert.equal(task.items.length,1);
// Deleting another chat must not discard an in-flight new prompt.
calls.length=0; delay=true;
emit('sse-chat-live-event',{type:'chat_new_message',project_id:'p',task_id:'new-chat-task',exec_id:'new-chat'});
await settle();
emit('sse-task-event',{type:'task_deleted',project_id:'p',task_id:'chat-task'});
assert.equal(chat.items.length,0);
delay=false; release(); await settle();
assert.equal(chat.items[0].id,'new-chat');
const returnedChat=create('p'); await settle();
assert.equal(returnedChat.items[0].id,'new-chat');
assert.equal(calls.length,1,'return reuses the updated index');
returnedChat.destroy();
// Deleting the chat whose reference is pending must not resurrect its tick.
calls.length=0; delay=true;
emit('sse-chat-live-event',{type:'chat_new_message',project_id:'p',task_id:'new-chat-task',exec_id:'deleted-chat'});
await settle();
emit('sse-task-event',{type:'task_deleted',project_id:'p',task_id:'new-chat-task'});
delay=false; release(); await settle();
assert.equal(chat.items.length,0);
assert.equal(calls.length,1);
// Initial loads stay hidden and events arriving during them are merged afterward.
delay=true;
const slow=create('p','slow');
assert.equal(slow.ready,false);
emit('sse-task-event',{type:'task_thread_execution_started',task_id:'slow',exec_id:'two'});
await settle(); delay=false; release(); await settle();
assert.equal(slow.ready,true);
assert.equal(slow.items.length,2);
// A failed reconciliation must not replace a complete rail with partial data.
fail=true; calls.length=0;
for(const watcher of watches.values()) watcher.onopen();
await settle();
assert.equal(remote.items.length,2);
assert.equal(remote.ready,true);
assert.equal(calls.length,6);
fail=false;
for(const history of [task,remote,chat,remoteChat,sideChat,slow]) history.destroy();
// Shared cache limits apply to prompt-only threads as well.
for(let i=0;i<25;i++){const h=create('p','idle-'+i); await settle(); h.destroy();}
window.openVibelyThreadCache.sweep();
assert.ok(window.openVibelyThreadCache.prompts.size<=20);
const cached = [...window.openVibelyThreadCache.prompts.values()].filter(r=>r.projectID==='p' && !r.scope.instance_id);
assert.deepEqual([...watches.get('p').promptTaskIDs], cached.map(r=>r.scope.task_id), 'subscription follows eviction');
delay=true;
const evicted=create('p','evicted'); await settle();
window.openVibelyThreadCache.clear();
delay=false; release(); await settle();
assert.equal(evicted.ready,false,'late index response cannot resurrect an evicted record');
evicted.destroy();
assert.equal(window.openVibelyThreadCache.prompts.size,0);
assert.equal(watches.size,0,'eviction releases event subscriptions');
// Deletion during initial loading cancels the snapshot even before its IDs are known.
const pendingIndexes=[];
window.openVibelyLive.promptNavigation=(scope,mode,anchor,signal)=>{
    assert.equal(mode,'index');
    return new Promise(resolve=>pendingIndexes.push({resolve,signal}));
};
const firstLoad=create('delete-project'); await settle();
assert.equal(pendingIndexes.length,1);
emit('sse-task-event',{type:'task_deleted',project_id:'delete-project',task_id:'deleted-chat'});
assert.equal(pendingIndexes[0].signal.aborted,true);
assert.equal(pendingIndexes.length,2,'cancelled snapshot is replaced immediately');
const survivors=[{id:'kept',task_id:'kept-chat'}];
pendingIndexes[1].resolve({items:survivors,has_earlier:false}); await settle();
pendingIndexes[0].resolve({items:[{id:'gone',task_id:'deleted-chat'}],has_earlier:false}); await settle();
assert.equal(firstLoad.items[0].id,'kept','late response cannot restore a deleted tick');
firstLoad.destroy();
const returnAfterDelete=create('delete-project'); await settle();
assert.equal(pendingIndexes.length,2,'return uses the clean replacement snapshot');
// During refresh, retain surviving ticks and ignore the old response even if it arrives first.
watches.get('delete-project').onopen(); await settle();
emit('sse-task-event',{type:'task_deleted',project_id:'delete-project',task_id:'other-chat'});
assert.equal(pendingIndexes[2].signal.aborted,true);
assert.equal(returnAfterDelete.items[0].id,'kept');
pendingIndexes[2].resolve({items:[{id:'stale',task_id:'other-chat'}],has_earlier:false}); await settle();
assert.equal(returnAfterDelete.items[0].id,'kept');
pendingIndexes[3].resolve({items:survivors,has_earlier:false}); await settle();
assert.equal(returnAfterDelete.items[0].id,'kept');
emit('sse-task-event',{type:'task_deleted',project_id:'delete-project',task_id:'kept-chat'});
assert.equal(returnAfterDelete.items.length,0);
assert.equal(pendingIndexes.length,4,'deleting from a settled cache does not refetch');
const cache = window.openVibelyThreadCache;
cache.pages.set('past', {threadKey:cache.threadKey('delete-project','chat')});
cache.pages.set('task', {threadKey:cache.threadKey('delete-project','t')});
watches.get('delete-project').onopen(); await settle();
emit('sse-chat-live-event',{type:'chat_history_cleared',project_id:'delete-project'});
assert.equal(cache.pages.has('past'),false);
assert.equal(cache.pages.has('task'),true);
assert.equal(pendingIndexes[4].signal.aborted,true);
pendingIndexes[4].resolve({items:survivors,has_earlier:false}); await settle();
assert.equal(returnAfterDelete.items.length,0,'late index cannot restore cleared history');
assert.equal(pendingIndexes.length,5,'clearing history does not refetch');
returnAfterDelete.destroy();window.openVibelyThreadCache.clear();
// The first index page is the newest; references within each page are oldest first.
for (const count of [0, 1, 101, 20000]) {
    const project = 'paged-' + count;
    const ids = Array.from({length:count}, (_,i) => String(i));
    let badPage = '', requests = 0;
    window.openVibelyLive.promptNavigation = async (_scope, mode, anchor) => {
        assert.equal(mode, 'index');
        requests++;
        const end = anchor ? Number(anchor) : count, start = Math.max(0, end - 100);
        if (anchor && badPage === 'error') throw Error('older page failed');
        if (anchor && badPage === 'repeat') return {items:[{id:anchor}], has_earlier:true};
        return {items:ids.slice(start,end).map(id => ({id})), has_earlier:start > 0};
    };
    const h = create(project);
    await settle();
    assert.equal(h.ready, true);
    assert.deepEqual(Array.from(h.items, item => item.id), ids);
    assert.equal(requests, Math.max(1, Math.ceil(count / 100)));
    if (count === 101) {
        const original = h.items;
        for (badPage of ['error', 'repeat']) {
            watches.get(project).onopen(); await settle();
            assert.equal(h.items, original, 'do not publish part of a failed refresh');
        }
        badPage = '';
        watches.get(project).onopen(); await settle();
        assert.notEqual(h.items, original, 'the next load recovers');
        assert.ok(original.every((item,i) => item === h.items[i]), 'keep existing reference objects');
    }
    h.destroy();
    window.openVibelyThreadCache.clear();
}

// A visibility change expires the standalone and pane shells for every origin.
// Only a permanent deletion also evicts execution data.
context.location.href = 'http://localhost/tasks/other';
vm.runInContext(readFileSync(new URL('../../assets/thread-navigation.js', import.meta.url), 'utf8'), context);
const archived = '/tasks/a?from=archive&project_id=p';
const pane = 'http://localhost/tasks/a?project_id=all&task_pane=1';
const other = '/tasks/b?project_id=p';
cache.pages.set(archived, {});
cache.pages.set(pane, {});
cache.pages.set(other, {});
const runKey = cache.runKey('p','exec');
cache.runs.set(runKey, {key:runKey, project:'p', task:'a', id:'exec'});
emit('sse-task-event',{type:'task_board_updated',project_id:'p',task_id:'a'});
assert(!cache.pages.has(archived) && !cache.pages.has(pane));
assert(cache.pages.has(other) && cache.runs.has(runKey));
cache.pages.set(pane, {});
emit('sse-task-event',{type:'task_deleted',project_id:'p',task_id:'a'});
assert(!cache.pages.has(pane) && !cache.runs.has(runKey));
assert(cache.pages.has(other));
console.log('Prompt history cache and live-event checks passed');
