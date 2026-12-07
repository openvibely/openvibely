import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import vm from 'node:vm';

const window = new EventTarget();
const document = new EventTarget();
const calls = [];
let hold, fail = false;
window.openVibelyLive = {promptNavigation: async (scope, mode, anchor, signal) => {
    calls.push({...scope, mode, anchor});
    if (hold) await new Promise(resolve => { hold = resolve; });
    if (fail) throw Error('unavailable');
    return {items: [{id: 'one'}], has_earlier: false};
}};
vm.runInNewContext(readFileSync(new URL('../../assets/prompt-history.js', import.meta.url), 'utf8'), {
    window, document, URL, AbortController, location: {origin: 'http://localhost'},
    setTimeout, clearTimeout,
    setInterval() { throw Error('Prompt indexes must not poll'); },
    fetch() { throw Error('Prompt indexes must use WebSocket'); }
});
const emit = (name, detail) => {
    const event = new Event(name);
    event.detail = detail;
    window.dispatchEvent(event);
};
const settle = () => new Promise(resolve => setTimeout(resolve, 15));
const create = (projectID, taskID = null, instanceID = '') => window.createPromptHistory({
    dataset: {promptProjectId: projectID, promptInstanceId: instanceID}, hasAttribute: () => false,
    closest: () => taskID === null ? null : ({dataset: {taskId: taskID}})
}, () => {});
const task = create('p', 'local');
const remote = create('remote:p', 'remote:task');
const chat = create('p');
const remoteChat = create('remote:p');
const sideChat = create('p', 'page-task', 'example');
await settle();
assert.equal(calls.length, 5, 'each open fetches its index');
calls.length = 0;
emit('sse-task-event', {type: 'task_thread_execution_started', task_id: 'other', project_id: 'p'});
emit('sse-chat-live-event', {type: 'chat_new_message', project_id: 'other'});
await settle();
assert.equal(calls.length, 0, 'unrelated events do not refresh');
for (const [name, detail, expected] of [
    ['sse-task-event', {type: 'task_thread_execution_started', task_id: 'page-task'}, {task_id:'page-task', instance_id:'example'}],
    ['sse-task-event', {type: 'task_thread_execution_started', task_id: 'local'}, {task_id:'local'}],
    ['sse-task-event', {type: 'task_thread_execution_started', task_id: 'remote:task'}, {task_id:'remote:task'}],
    ['sse-chat-live-event', {type: 'chat_new_message', project_id: 'p'}, {task_id:'', project_id:'p'}],
    ['sse-chat-live-event', {type: 'chat_new_message', project_id: 'remote:p'}, {task_id:'', project_id:'remote:p'}]
]) {
    calls.length = 0;
    emit(name, detail); emit(name, detail);
    await settle();
    assert.equal(calls.length, 1, 'bursts coalesce for matching scope');
    for (const [key, value] of Object.entries(expected)) assert.equal(calls[0][key], value);
}
calls.length = 0;
hold = true;
emit('sse-task-event', {type: 'task_thread_execution_started', task_id: 'local'});
await settle();
emit('sse-task-event', {type: 'task_thread_input_applied', task_id: 'local'});
const release = hold; hold = null; release();
await settle();
assert.equal(calls.length, 2, 'event during fetch is reconciled afterward');
calls.length = 0;
fail = true;
emit('sse-live-connected', {reconnected: true});
await settle(); await settle();
assert.equal(calls.length, 5, 'reconnect refreshes all views without failure retry loops');
assert.equal(task.items.length, 1, 'failure retains previous index');
fail = false;
for (const history of [task, remote, chat, remoteChat, sideChat]) history.destroy();
calls.length = 0;
emit('sse-live-connected', {reconnected: true});
emit('sse-task-event', {type: 'task_thread_execution_started', task_id: 'local'});
await settle();
assert.equal(calls.length, 0, 'destroyed views no longer fetch');
console.log('Prompt history live-event checks passed');
