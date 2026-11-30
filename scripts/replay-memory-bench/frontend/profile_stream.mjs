#!/usr/bin/env node
// Node 22+, no npm dependencies. Called only by the opt-in Go fixture hook.
import {readFile, writeFile, mkdir, open} from 'node:fs/promises';
import {join} from 'node:path';

const [output, chromeData, pageURL] = process.argv.slice(2);
const delay = ms => new Promise(resolve => setTimeout(resolve, ms));
await mkdir(output, {recursive:true});
class CDP {
    constructor(socket) {
        this.socket = socket; this.next = 0; this.pending = new Map(); this.listeners = new Map();
        socket.addEventListener('message', event => {
            const message = JSON.parse(event.data);
            if (!message.id) {
                for (const fn of this.listeners.get(message.method) || []) fn(message.params, message.sessionId);
                return;
            }
            const pending = this.pending.get(message.id);
            if (!pending) return;
            this.pending.delete(message.id); clearTimeout(pending.timer);
            if (message.error) pending.reject(Error(JSON.stringify(message.error)));
            else pending.resolve(message.result);
        });
    }
    on(method, fn) {
        const listeners = this.listeners.get(method) || new Set();
        listeners.add(fn); this.listeners.set(method, listeners);
        return () => listeners.delete(fn);
    }
    send(method, params = {}, sessionId) {
        return new Promise((resolve, reject) => {
            const id = ++this.next;
            const timer = setTimeout(() => {this.pending.delete(id); reject(Error('CDP timeout: '+method));}, 60000);
            this.pending.set(id, {resolve, reject, timer});
            this.socket.send(JSON.stringify({id, method, params, ...(sessionId ? {sessionId} : {})}));
        });
    }
    close() {
        for (const p of this.pending.values()) {clearTimeout(p.timer); p.reject(Error('CDP closed'));}
        this.pending.clear(); this.socket.close();
    }
}
let client;
try {
    let endpoint;
    for (let attempt=0; attempt<300; attempt++) {
        try {
            const [port, path] = (await readFile(join(chromeData, 'DevToolsActivePort'), 'utf8')).trim().split('\n');
            endpoint = `ws://127.0.0.1:${port}${path}`;
            break;
        } catch {await delay(50);}
    }
    if (!endpoint) throw Error('Missing Chrome debugging endpoint');
    const socket = new WebSocket(endpoint);
    await new Promise((resolve, reject) => {
        socket.addEventListener('open', resolve, {once:true});
        socket.addEventListener('error', reject, {once:true});
    });
    client = new CDP(socket);
    const {targetInfos} = await client.send('Target.getTargets');
    const target = targetInfos.find(t => t.type === 'page' && t.url.startsWith(pageURL));
    if (!target) throw Error('Benchmark page target missing');
    const {sessionId} = await client.send('Target.attachToTarget', {targetId:target.targetId, flatten:true});
    const send = (method, params) => client.send(method, params, sessionId);
    const evaluate = async expression => {
        const result = await send('Runtime.evaluate', {expression, returnByValue:true, awaitPromise:true});
        if (result.exceptionDetails) throw Error(JSON.stringify(result.exceptionDetails));
        return result.result.value;
    };
    const waitPhase = async phase => {
        const deadline = Date.now()+180000;
        while (Date.now()<deadline) {
            if (await evaluate(`window._profilePhase === ${JSON.stringify(phase)}`)) return;
            await delay(200);
        }
        throw Error('Timed out waiting for phase '+phase);
    };
    await waitPhase('ready');
    const scripts = new Map();
    client.on('Debugger.scriptParsed', (params, id) => {if (id === sessionId) scripts.set(params.scriptId, params);});
    await send('Debugger.enable');
    await send('HeapProfiler.enable');
    const snapshot = async name => {
        await send('HeapProfiler.collectGarbage');
        const handle = await open(join(output, name+'.heapsnapshot'), 'w');
        let writes = Promise.resolve();
        const off = client.on('HeapProfiler.addHeapSnapshotChunk', (params, id) => {
            if (id === sessionId) writes = writes.then(() => handle.write(params.chunk));
        });
        try {await send('HeapProfiler.takeHeapSnapshot', {reportProgress:false}); await writes;}
        finally {off(); await handle.close();}
        return {heap:await send('Runtime.getHeapUsage'), dom:await send('Memory.getDOMCounters')};
    };
    const before = await snapshot('before');
    await send('Profiler.enable');
    await send('Profiler.setSamplingInterval', {interval:1000});
    // Include subsequently collected objects to expose churn, not just survivors.
    await send('HeapProfiler.startSampling', {samplingInterval:32768, includeObjectsCollectedByMajorGC:true, includeObjectsCollectedByMinorGC:true});
    await client.send('Tracing.start', {categories:'devtools.timeline,v8,disabled-by-default-devtools.timeline,disabled-by-default-v8.gc,disabled-by-default-v8.cpu_profiler', transferMode:'ReturnAsStream'});
    await send('Profiler.start');
    await evaluate("window._profilePhase = 'running'");
    await waitPhase('finished');
    const {profile:cpu} = await send('Profiler.stop');
    const {profile:allocation} = await send('HeapProfiler.stopSampling');
    const traceComplete = new Promise(resolve => {
        const off = client.on('Tracing.tracingComplete', params => {off(); resolve(params);});
    });
    await client.send('Tracing.end');
    const {stream, dataLossOccurred} = await traceComplete;
    if (!stream || dataLossOccurred) throw Error('Incomplete Chrome trace');
    const trace = await open(join(output, 'trace.json'), 'w');
    try {
        while (true) {
            const chunk = await client.send('IO.read', {handle:stream});
            await trace.write(chunk.base64Encoded ? Buffer.from(chunk.data, 'base64') : chunk.data);
            if (chunk.eof) break;
        }
    } finally {await trace.close(); await client.send('IO.close', {handle:stream});}
    await writeFile(join(output, 'cpu.cpuprofile'), JSON.stringify(cpu));
    await writeFile(join(output, 'allocations.heapprofile'), JSON.stringify(allocation));
    const after = await snapshot('after');
    await mkdir(join(output, 'sources'), {recursive:true});
    // Save inline fixture and loaded JS so ephemeral localhost URLs remain useful.
    for (const [id, script] of scripts) {
        if (!script.url || !script.url.startsWith(pageURL)) continue;
        const {scriptSource} = await send('Debugger.getScriptSource', {scriptId:id});
        await writeFile(join(output, 'sources', id+'.js'), scriptSource);
    }
    await writeFile(join(output, 'metadata.json'), JSON.stringify({browser:await client.send('Browser.getVersion'), before, after, scripts:[...scripts.values()], samplingIntervalBytes:32768, cpuSamplingIntervalMicros:1000, scope:'Main-page JS CPU and allocation sampling; browser-wide trace includes worker threads. Snapshots after forced GC, outside streaming capture. Includes benchmark instrumentation; diagnostic timings must not be compared with unprofiled runs.'}, null, 2));
    await evaluate("window._profilePhase = 'saved'");
} catch (error) {
    await writeFile(join(output, 'error.txt'), String(error.stack || error));
    console.error(error); process.exitCode = 1;
} finally {client?.close();}
