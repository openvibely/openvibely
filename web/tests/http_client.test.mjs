import {test} from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {runInNewContext} from 'node:vm';
import {setImmediate} from 'node:timers/promises';

const source = readFileSync(new URL('../templates/http_client.js', import.meta.url), 'utf8');
const pending = () => new Promise(() => {});
function fixture(fetch, random = 0.5) {
  let now = 0;
  const timers = new Map(), calls = [], window = {};
  runInNewContext(source, {
    window, AbortController, DOMException, TypeError, URL,
    Math: Object.assign(Object.create(Math), {random: () => random}),
    performance: {now: () => now}, Date: {now: () => now, parse: Date.parse},
    setTimeout(fn, ms) { timers.set(fn, ms); return fn; },
    clearTimeout(fn) { timers.delete(fn); },
    fetch(url, init) { calls.push(now); return fetch(init, calls.length); },
  });
  async function tick(expected) {
    await setImmediate();
    assert.equal(timers.size, 1);
    const [[fn, ms]] = timers;
    assert.equal(ms, expected);
    timers.delete(fn);
    now += ms;
    fn();
  }
  return {calls, timers, tick, run: options => window.openVibelyHTTP('/models', options)};
}

test('six retries, exponential delay capped at 30s, then stop', async () => {
  const f = fixture(() => new Response('', {status:503}));
  const done = assert.rejects(f.run({deadlineMs:90000}), /HTTP 503/);
  for (const ms of [1000,2000,4000,8000,16000,30000]) await f.tick(ms);
  await done;
  assert.equal(f.calls.length, 7);
  assert.equal(f.timers.size, 0);
});

test('default deadline bounds stalled headers and bodies even if fetch ignores abort', async () => {
  const signals = [];
  const f = fixture(({signal}, n) => {
    signals.push(signal);
    return n % 2 ? pending() : {ok:true, text:pending};
  });
  const done = assert.rejects(f.run(), {name:'TimeoutError'});
  for (const ms of [10000,1000,10000,2000,10000,4000,8000]) await f.tick(ms);
  await done;
  assert.deepEqual(f.calls, [0,11000,23000,37000]);
  assert.ok(signals.every(s => s.aborted));
});

test('retry transient GET and HEAD failures, never replay writes by default', async () => {
  for (const status of [408,500,502,503,504,529]) {
    const f = fixture((_, n) => n === 1 ? new Response('', {status}) : new Response('ok'), 0);
    const done = f.run({method:'HEAD'});
    await f.tick(900);
    assert.equal(await done, 'ok');
  }
  for (const status of [400,401,403,404,429]) {
    const f = fixture(() => new Response('', {status}));
    await assert.rejects(f.run(), new RegExp(String(status)));
    assert.equal(f.timers.size, 0);
  }
  for (const method of ['POST','PUT','DELETE','PATCH']) {
    const f = fixture(() => { throw new TypeError('offline'); });
    await assert.rejects(f.run({method}), /offline/);
    assert.equal(f.calls.length, 1);
  }
  const f = fixture((_, n) => { if (n === 1) throw new TypeError('offline'); return new Response('ok'); }, 1);
  const done = f.run({method:'POST', allowReplay:true, body:'read-only'});
  await f.tick(1100);
  assert.equal(await done, 'ok');
});

test('Retry-After is a minimum, never shorten it to fit the deadline or cap', async () => {
  for (const [header, budget, wait] of [['3',45000,3000], [new Date(5000).toUTCString(),45000,5000], ['60',45000,0], ['121',180000,0]]) {
    const f = fixture(() => new Response('', {status:503, headers:{'Retry-After':header}}));
    const done = assert.rejects(f.run({deadlineMs:budget, maxRetries:1}), /503/);
    if (wait) await f.tick(wait);
    await done;
    assert.equal(f.calls.length, wait ? 2 : 1);
  }
});

test('caller cancellation interrupts fetch and backoff without retry', async () => {
  for (const fetch of [pending, () => new Response('', {status:502})]) {
    const f = fixture(fetch), controller = new AbortController();
    const done = assert.rejects(f.run({signal:controller.signal}), {name:'AbortError'});
    await setImmediate();
    controller.abort();
    await done;
    assert.equal(f.calls.length, 1);
    assert.equal(f.timers.size, 0);
  }
});
