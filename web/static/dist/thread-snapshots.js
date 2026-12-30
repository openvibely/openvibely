// Shared memory-only thread snapshots. Pages own render listeners; this owner
// retains execution subscriptions across navigation within the snapshot budget.
(function () {
    'use strict';
    if (window.openVibelyThreadCache) return;
    const pages = new Map(), runs = new Map(), prompts = new Map();
    // Only identifiers are kept for evicted active work; discovery must not
    // reload its output until the user opens it again. Reconcile on inventory changes.
    const suppressedThreads = new Set(), suppressedExecutions = new Set();
    const ttl = 30 * 60 * 1000, maxBytes = 64 * 1024 * 1024, maxThreads = 20;
    const encoder = new TextEncoder();
    let discovery = null, stopped = false, sweepTimer = null;
    const runKey = (project, id) => JSON.stringify([project, id]);
    const threadKey = (project, task) => JSON.stringify([project, task]);
    function projectID(value) {
        return value || document.getElementById('project-selector')?.value || new URLSearchParams(location.search).get('project_id') || '';
    }
    function group(run) { return threadKey(run.project, run.task || run.id); }
    function displayedThread() {
        const root = document.getElementById('task-thread-view') || document.getElementById('chat-page-root');
        if (!root || !root.getClientRects().length) return null;
        const project = root.closest('[data-project-id]')?.getAttribute('data-project-id');
        const task = root.id === 'chat-page-root' ? 'chat' : root.getAttribute('data-task-id');
        return project && task ? threadKey(project, task) : null;
    }
    function retainedTime(project, task) {
        const key = threadKey(project, task);
        let time = null;
        runs.forEach(run => { if (group(run) === key) time = Math.max(time || 0, run.time); });
        pages.forEach(page => { if (page.threadKey === key) time = Math.max(time || 0, page.time); });
        return time ?? Date.now();
    }
    // Normalize RFC3339 timestamps to UTC while preserving the fractional
    // precision used by the server (Date.parse alone truncates to milliseconds).
    function executionTime(value) {
        const millis = Date.parse(value);
        if (!Number.isFinite(millis)) return null;
        const fraction = String(value).match(/\.(\d+)(?:Z|[+-]\d\d:\d\d)$/)?.[1] || '';
        return new Date(millis).toISOString().slice(0, 19) + '.' + fraction.padEnd(9, '0').slice(0, 9);
    }
    function historyOrder(value) {
        // SQLite's 64-bit insertion sequence must not be rounded to a JS Number.
        const order = String(value ?? '');
        return /^[1-9][0-9]{0,18}$/.test(order) ? order.padStart(19, '0') : '';
    }
    function newestFirst(a, b) {
        if (a.startedAt !== b.startedAt) return a.startedAt > b.startedAt ? -1 : 1;
        if (a.historyOrder !== b.historyOrder) return a.historyOrder > b.historyOrder ? -1 : 1;
        return a.id === b.id ? 0 : a.id > b.id ? -1 : 1;
    }
    // The prompt record already has the lifetime, owner and eviction group of
    // the conversation. Only a successful, bounded open can seed its window.
    function paneRecord(project, task) {
        return prompts.get(JSON.stringify({project_id:project, task_id:task, instance_id:''}));
    }
    function rememberPane(pane) {
        const record = paneRecord(pane.project, pane.task);
        if (!record) return;
        record.pane = pane;
        record.paneBytes = JSON.stringify(pane).length * 2;
        scheduleSweep();
    }
    function invalidatePane(key) {
        prompts.forEach(record => {
            if (!key || key === record.threadKey) {
                delete record.pane;
                delete record.paneBytes;
            }
        });
    }
    function restorePane({project_id:project, task_id:task}) {
        if (!paneRecord(project, task)?.pane) return null;
        sweep();
        const record = paneRecord(project, task);
        const pane = record?.pane;
        if (!pane || pane.task !== task || pane.project !== project) return null;
        const messages = pane.messages.slice();
        for (const run of runs.values()) {
            if (run.task !== task || run.project !== project || run.terminal) continue;
            const index = messages.findIndex(m => m.id === run.id);
            const m = messages[index];
            // Discovery may have found a new turn since the window was saved.
            // Never splice a suffix, normalized seed or reset onto a different prefix.
            if (!m || m.status !== 'running' || m.window || !run.output.startsWith(m.output) ||
                encoder.encode(run.output).length !== run.offset || encoder.encode(m.output).length !== Number(m.offset)) return null;
            if (run.output !== m.output) messages[index] = {...m, output:run.output, offset:String(run.offset), rawRevision:''};
        }
        record.time = Date.now();
        return {...pane, messages, current:() => paneRecord(project, task)?.pane === pane};
    }
    function discard(run) {
        invalidatePane(group(run));
        window.releaseToolOutputState?.(run.id);
        if (run.live) suppressedExecutions.add(run.key);
        runs.delete(run.key);
        run.stream?.close();
        run.stream = null;
        run.live = false;
        // Release data even if a discarded page source still references the record.
        run.output = ''; run.delta = null; run.offset = 0;
        pages.forEach((page, id) => { if (page.runKeys?.includes(run.key)) pages.delete(id); });
    }
    function scheduleSweep() {
        if (sweepTimer !== null || stopped) return;
        sweepTimer = setTimeout(() => { sweepTimer = null; sweep(); }, 0);
    }
    function notify(view, name, data) {
        if (view.closed) return;
        const event = {type: name, data};
        const callbacks = (view.listeners[name] || []).slice();
        if (view['on' + name]) callbacks.push(view['on' + name]);
        callbacks.forEach(fn => { try { fn(event); } catch (error) { console.error('[thread-cache]', error); } });
    }
    function deliver(run, view) {
        if (view.closed || !view.ready) return;
        if (view.seed !== null && (run.offset >= view.offset || run.terminal)) {
            if (!run.output.startsWith(view.seed)) view.version = -1;
            view.seed = null;
        }
        if (view.version !== run.version || (run.terminal && view.offset > run.offset)) {
            view.version = run.version;
            view.seed = null;
            view.offset = 0;
            notify(view, 'reset', '');
        }
        if (view.offset < run.offset) {
            const delta = view.offset === run.deltaStart ? run.delta : new TextDecoder('utf-8', {ignoreBOM: true}).decode(encoder.encode(run.output).subarray(view.offset));
            view.offset = run.offset;
            notify(view, 'message', delta);
        }
        if (run.terminal && !view.terminal) {
            view.terminal = true;
            view.readyState = 2;
            notify(view, run.terminal.type, run.terminal.data);
        }
    }
    function changed(run) {
        prompts.forEach(record => {
            if (record.scope.project_id !== run.project) return;
            const item = record.items.find(item => item.id === run.id);
            if (item) { delete item.preview; item.revision = (item.revision || 0) + 1; }
        });
        if (run.views.size) run.time = Date.now();
        // Parsed rows belong to the old revision. Keep background updates as data,
        // never render into detached DOM or retain obsolete parsed transcripts.
        pages.forEach(page => {
            if (!page.runKeys?.includes(run.key) || !page.virtual?.length) return;
            // Projection keys can be DOM IDs. Use the captured project/execution
            // identity instead, and discard any unidentifiable legacy entries.
            page.virtual = page.virtual.filter(data => data.runKey && data.runKey !== run.key);
        });
        run.views.forEach(view => deliver(run, view));
        scheduleSweep();
    }
    // Windowed output has no full-buffer run. Its input snapshot belongs to
    // the mounted pair and is released with that view.
    const windowInputs = new WeakMap();
    function windowExecution(id, project, offset, container) {
        const pair = container.closest('[data-execution-pair]');
        const inputs = !!pair && !container.closest('#chat-page-root');
        const stream = window.openVibelyLive.execution(id, offset, project, inputs);
        if (inputs) {
            const owner = {project, id, stream};
            windowInputs.set(pair, owner);
            bindInputs(owner, () => windowInputs.get(pair) === owner);
        }
        return stream;
    }
    function inputState(root, project, id) {
        const direct = windowInputs.get(root);
        if (direct?.project === project && direct.id === id) return direct;
        return runs.get(runKey(project, id));
    }
    function bindInputs(owner, current) {
        owner.stream.addEventListener('input_snapshot', event => {
            if (current()) updateInputs(owner, {html: event.data});
        });
        owner.stream.addEventListener('input_unavailable', () => {
            if (current()) updateInputs(owner, {unavailable: true});
        });
    }
    function updateInputs(owner, inputs) {
        owner.inputs = inputs;
        window.dispatchEvent(new CustomEvent('execution-input-snapshot', {
            detail: {project: owner.project, id: owner.id}
        }));
    }
    function start(run) {
        if (run.stream || run.terminal || stopped) return;
        run.live = true;
        const stream = window.openVibelyLive.execution(run.id, run.offset, run.project, run.task !== 'chat');
        run.stream = stream;
        const current = () => runs.get(run.key) === run && run.stream === stream;
        bindInputs(run, current);
        stream.onmessage = event => {
            if (!current()) return;
            run.deltaStart = run.offset;
            run.delta = event.data;
            run.output += event.data;
            run.offset = stream.offset;
            changed(run);
        };
        stream.addEventListener('reset', event => {
            if (!current()) return;
            invalidatePane(group(run));
            run.delta = null; run.deltaStart = -1;
            run.output = event.data;
            run.offset = stream.offset;
            run.version++;
            changed(run);
        });
        function finish(type, event) {
            if (!current()) return;
            invalidatePane(group(run));
            if (type === 'error' && /^(execution not found|subscription denied|access blocked)$/.test(event.data)) {
                window.releaseToolOutputState?.(run.id);
                run.output = ''; run.offset = 0; run.version++;
                pages.forEach((page, id) => { if (page.runKeys?.includes(run.key)) pages.delete(id); });
                runs.delete(run.key);
            }
            run.live = false;
            run.stream = null;
            run.terminal = {type, data: event.data};
            changed(run);
            sweep();
        }
        stream.addEventListener('done', event => finish('done', event));
        stream.addEventListener('error', event => finish('error', event));
    }
    function ensure(id, project, task, seed, startedAt, insertionOrder) {
        const key = runKey(project, id), timestamp = executionTime(startedAt), order = historyOrder(insertionOrder);
        let run = runs.get(key);
        if (!run) {
            const output = seed || '';
            run = {key, id, project, task: task || '', output, offset: encoder.encode(output).length,
                version: 0, time: retainedTime(project, task || id),
                // Optimistic rows lack server metadata until discovery catches up.
                startedAt: timestamp || executionTime(new Date(Date.now()).toISOString()), historyOrder: order, live: false, stream: null, terminal: null, views: new Set()};
            runs.set(key, run);
        } else if (task) run.task = task;
        if (task) {
            // The execution may already be subscribed when navigation saves an
            // older shell. Reconcile the shell on every discovery, not only when
            // the stream is first created.
            pages.forEach((page, key) => {
                if (page.threadKey === group(run) && !page.executionIDs?.includes(id)) pages.delete(key);
            });
        }
        if (timestamp) run.startedAt = timestamp;
        if (order) run.historyOrder = order;
        start(run);
        return run;
    }
    function suppressReplay(id, project) {
        const key = runKey(projectID(project), id);
        const run = runs.get(key);
        if (run) discard(run);
        suppressedExecutions.add(key);
    }
    function execution(id, project, seed, container, initialOffset) {
        project = projectID(project);
        const seedBytes = encoder.encode(seed || '').length;
        const offset = Number.isSafeInteger(initialOffset) && initialOffset >= 0 ? initialOffset : seedBytes;
        // A windowed seed is a suffix, not a canonical transcript prefix.
        // Subscribe at its absolute cursor rather than replaying omitted history.
        if (!project) return window.openVibelyLive.execution(id, offset, project);
        if (container?.getAttribute?.('data-output-window')) {
            const key = runKey(project, id), existing = runs.get(key);
            if (existing) discard(existing);
            suppressedExecutions.add(key);
            return windowExecution(id, project, offset, container);
        }
        const root = container?.closest('[data-task-id]');
        const task = container?.closest('#chat-page-root') ? 'chat' : (root?.getAttribute('data-task-id') || '');
        // HTML can contain normalized legacy markers, whose display bytes are
        // not the server cursor. Rebuild canonical output from zero in that case;
        // keep the HTTP seed visible until replay reaches its actual byte offset.
        suppressedThreads.delete(threadKey(project, task || id));
        suppressedExecutions.delete(runKey(project, id));
        const pair = container?.closest('[data-execution-pair]');
        const run = ensure(id, project, task, offset === seedBytes ? seed : '', pair?.getAttribute('data-started-at'), pair?.getAttribute('data-history-order'));
        if (container) container.setAttribute('data-live-snapshot-key', run.key);
        run.time = Date.now();
        const view = {listeners: {}, offset, version: run.version,
            seed: seed || '', ready: false, readyState: 1, closed: false, terminal: false};
        // A fresh HTTP snapshot can be ahead of replay, or differ after a reset.
        // Start this listener from the retained buffer, without mutating the stream cursor.
        view.addEventListener = (name, fn) => { (view.listeners[name] || (view.listeners[name] = [])).push(fn); };
        view.close = () => {
            if (view.closed) return;
            view.closed = true;
            view.readyState = 2;
            run.views.delete(view);
            run.time = Date.now();
            sweep();
            scheduleSweep();
        };
        run.views.add(view);
        sweep();
        queueMicrotask(() => {
            if (view.closed) return;
            view.ready = true;
            notify(view, 'open', '');
            deliver(run, view);
        });
        return view;
    }
    function sweep() {
        const groups = new Map(), displayed = displayedThread();
        function add(key) {
            if (!groups.has(key)) groups.set(key, {key, pages: [], runs: [], prompts: [], strings: new Set(), bytes: 0, time: 0, pinned: key === displayed});
            return groups.get(key);
        }
        // Prune executions before counting page sources: pruning may invalidate
        // a shell that still references an older run.
        runs.forEach(run => {
            const g = add(group(run));
            g.runs.push(run.key);
            g.pinned ||= run.views.size > 0;
        });
        groups.forEach(g => {
            if (!g.pinned) {
                const ordered = g.runs.map(key => runs.get(key)).sort(newestFirst);
                ordered.slice(5).forEach(discard);
            }
            g.runs = g.runs.filter(key => runs.has(key));
            g.runs.forEach(key => {
                const run = runs.get(key);
                if (g.pinned) run.time = Date.now();
                g.time = Math.max(g.time, run.time);
                g.strings.add(run.output);
                if (run.inputs?.html) g.strings.add(run.inputs.html);
            });
        });
        pages.forEach((page, id) => {
            const g = add(page.threadKey || id);
            if (g.pinned) page.time = Date.now();
            g.pages.push(id); g.time = Math.max(g.time, page.time); g.strings.add(page.html);
            page.sources.forEach(source => g.strings.add(source.text));
            page.virtual?.forEach(data => {
                g.strings.add(data.source); g.strings.add(data.normalized);
                data.models.forEach(model => model.segments.forEach(seg => {
                    g.strings.add(seg.content || ''); g.strings.add(seg.resultOutput || ''); g.strings.add(seg.secondary || '');
                    g.bytes += 128;
                }));
            });
        });
        prompts.forEach((entry, key) => {
            const g = add(entry.threadKey);
            g.pinned ||= entry.listeners.size > 0;
            if (g.pinned) entry.time = Date.now();
            g.time = Math.max(g.time, entry.time);
            g.prompts.push(key);
            g.bytes += entry.paneBytes || 0;
            g.bytes += JSON.stringify(entry.items).length * 2;
        });
        groups.forEach(g => { g.strings.forEach(value => { g.bytes += (value || '').length * 2; }); });
        const idle = Array.from(groups.values()).filter(g => !g.pinned).sort((a,b) => a.time-b.time);
        let bytes = idle.reduce((sum,g) => sum+g.bytes, 0), count = idle.length;
        idle.forEach(g => {
            if (Date.now()-g.time <= ttl && bytes <= maxBytes && count <= maxThreads) return;
            if (g.runs.some(key => runs.get(key)?.live)) suppressedThreads.add(g.key);
            g.pages.forEach(id => {
                pages.get(id)?.executionIDs?.forEach(execID => window.releaseToolOutputState?.(execID));
                pages.delete(id);
            });
            g.runs.forEach(key => { const run = runs.get(key); if (run) discard(run); });
            g.prompts.forEach(key => { prompts.get(key)?.controller.abort(); prompts.delete(key); });
            window.openVibelyThreadCache.onEvict?.(g.key);
            bytes -= g.bytes; count--;
        });
    }
    function discover(active, server = '') {
        if (stopped || !Array.isArray(active)) return;
        const keys = new Set(), threads = new Set();
        active.forEach(item => {
            if (!item.id || !item.project_id || !item.task_id) return;
            const key = runKey(item.project_id, item.id);
            keys.add(key);
            // Update previously opened records before admitting/pruning any
            // older discoveries, even if their DOM lacked a timestamp.
            const run = runs.get(key), timestamp = executionTime(item.started_at);
            if (run && timestamp) run.startedAt = timestamp;
            const order = historyOrder(item.history_order);
            if (run && order) run.historyOrder = order;
            threads.add(threadKey(item.project_id, item.category === 'chat' ? 'chat' : item.task_id));
        });
        // A local snapshot says nothing about evicted runs on a slower peer.
        const belongsHere = key => (/^r-([a-f0-9]{16})-/i.exec(JSON.parse(key)[0])?.[1] || '') === server;
        suppressedExecutions.forEach(key => { if (!keys.has(key) && belongsHere(key)) suppressedExecutions.delete(key); });
        suppressedThreads.forEach(key => { if (!threads.has(key) && belongsHere(key)) suppressedThreads.delete(key); });
        suppressedThreads.delete(displayedThread());
        active.forEach(item => {
            if (!item.id || !item.project_id || !item.task_id) return;
            const task = item.category === 'chat' ? 'chat' : item.task_id;
            const bounded = Array.from(document.querySelectorAll('[data-output-window]')).some(node => node.dataset.execId === item.id && node.dataset.outputWindow.includes(':live-'));
            if (bounded) { suppressReplay(item.id, item.project_id); return; }
            if (suppressedThreads.has(threadKey(item.project_id, task)) || suppressedExecutions.has(runKey(item.project_id, item.id))) return;
            ensure(item.id, item.project_id, task, '', item.started_at, item.history_order);
            sweep();
        });
    }
    function connectDiscovery() {
        if (stopped || discovery || !window.openVibelyLive?.executionDiscovery) return;
        // IDs from a peer already include the server prefix. Each source sends
        // an initial inventory, then only additions, changes and removals.
        const sources = new Map();
        const feed = window.openVibelyLive.runningExecutions({
            onopen() { sources.clear(); },
            listeners: {
                running_executions(event) {
                    if (discovery !== feed) return;
                    const delta = JSON.parse(event.data);
                    if (!Array.isArray(delta?.items)) return;
                    const server = delta.server || '';
                    const active = sources.get(server) || new Map();
                    delta.removed?.forEach(id => active.delete(id));
                    delta.items.forEach(item => active.set(item.id, item));
                    if (active.size) sources.set(server, active);
                    else sources.delete(server);
                    discover(Array.from(active.values()), server);
                },
                error() { if (discovery === feed) clear(); }
            }
        });
        discovery = feed;
    }
    function disconnectDiscovery() {
        discovery?.close();
        discovery = null;
    }
    function clearChat(project) {
        const key = threadKey(project, 'chat');
        pages.forEach((page, id) => { if (page.threadKey === key) pages.delete(id); });
        runs.forEach(run => { if (group(run) === key) discard(run); });
    }
    function clear() {
        window.clearRenderedThreads?.();
        disconnectDiscovery();
        runs.forEach(run => { run.stream?.close(); run.views.forEach(view => { view.closed = true; view.readyState = 2; }); });
        runs.clear(); pages.clear();
        prompts.forEach(entry => entry.controller.abort()); prompts.clear();
        window.releaseToolOutputState?.();
        suppressedThreads.clear(); suppressedExecutions.clear();
        clearTimeout(sweepTimer); sweepTimer = null;
    }
    window.openVibelyThreadCache = {pages, runs, prompts, rememberPane, restorePane, invalidatePane, execution, inputState, windowExecution, sweep, discover, threadKey, runKey,
        source: key => runs.get(key), suppressReplay, clearChat, clear};
    document.addEventListener('htmx:afterSwap', scheduleSweep);
    document.addEventListener('htmx:historyRestore', scheduleSweep);
    window.addEventListener('live-transport-connected', connectDiscovery);
    window.addEventListener('live-transport-disconnected', () => {
        invalidatePane();
        disconnectDiscovery();
    });
    for (const name of ['sse-task-event','sse-chat-live-event']) window.addEventListener(name, event => {
        const data = event.detail;
        if (!data?.task_id || !data.project_id) return;
        const key = threadKey(data.project_id, data.task_id);
        invalidatePane(key);
        if (data.type === 'task_deleted') {
            runs.forEach(run => { if (group(run) === key) discard(run); });
        }
    });
    const interval = setInterval(sweep, 60000);
    window.addEventListener('pagehide', () => { stopped = true; clearInterval(interval); clear(); });
    window.addEventListener('pageshow', event => { if (event.persisted) location.reload(); });
})();
