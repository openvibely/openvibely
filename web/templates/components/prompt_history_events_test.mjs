import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import vm from 'node:vm';

const window = new EventTarget();
const document = new EventTarget();
const calls = [];
let hold, fail = false;
vm.runInNewContext(readFileSync(new URL('../../assets/prompt-history.js', import.meta.url), 'utf8'), {
    window, document, URL, AbortController, location: {origin: 'http://localhost'},
    setTimeout, clearTimeout,
    setInterval() { throw Error('Prompt indexes must not poll'); },
    fetch: async url => {
        calls.push(String(url));
        if (hold) await new Promise(resolve => { hold = resolve; });
        return {ok: !fail, status: 503, json: async () => ({items: [{id: 'one'}], has_earlier: false})};
    }
});
const emit = (name, detail) => {
    const event = new Event(name);
    event.detail = detail;
    window.dispatchEvent(event);
};
const settle = () => new Promise(resolve => setTimeout(resolve, 15));
const create = (api, taskID = null) => window.createPromptHistory({
    dataset: {promptApi: api}, hasAttribute: () => false,
    closest: () => taskID === null ? null : ({dataset: {taskId: taskID}})
}, () => {});
const task = create('/tasks/local/thread/prompts?project_id=p', 'local');
const remote = create('/tasks/remote%3Atask/thread/prompts?project_id=remote%3Ap', 'remote:task');
const chat = create('/chat/prompts?project_id=p');
const remoteChat = create('/chat/prompts?project_id=remote%3Ap');
const sideChat = create('/api/plugin-pages/example/chat/thread/prompts?project_id=p', 'page-task');
await settle();
assert.equal(calls.length, 5, 'each open fetches its index');
calls.length = 0;
emit('sse-task-event', {type: 'task_thread_execution_started', task_id: 'other', project_id: 'p'});
emit('sse-chat-live-event', {type: 'chat_new_message', project_id: 'other'});
await settle();
assert.equal(calls.length, 0, 'unrelated events do not refresh');
for (const [name, detail, expected] of [
    ['sse-task-event', {type: 'task_thread_execution_started', task_id: 'page-task'}, '/api/plugin-pages/example/chat/thread/prompts?'],
    ['sse-task-event', {type: 'task_thread_execution_started', task_id: 'local'}, '/tasks/local/'],
    ['sse-task-event', {type: 'task_thread_execution_started', task_id: 'remote:task'}, '/tasks/remote%3Atask/'],
    ['sse-chat-live-event', {type: 'chat_new_message', project_id: 'p'}, '/chat/prompts?project_id=p&'],
    ['sse-chat-live-event', {type: 'chat_new_message', project_id: 'remote:p'}, '/chat/prompts?project_id=remote%3Ap&']
]) {
    calls.length = 0;
    emit(name, detail); emit(name, detail);
    await settle();
    assert.equal(calls.length, 1, 'bursts coalesce for matching scope');
    assert.ok(calls[0].includes(expected));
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
