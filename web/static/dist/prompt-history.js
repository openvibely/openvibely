// Prompt metadata stays independent of the bounded, rendered conversation.
(function () {
    'use strict';
    const active = new Set();
    const watches = new Map();
    const pendingForms = new WeakSet();
    function request(scope, mode, anchor, signal) {
        return window.openVibelyLive.promptNavigation(scope, mode, anchor, signal);
    }
    // Records belong to the shared thread budget, not to a mounted rail.
    function records() { return window.openVibelyThreadCache?.prompts; }
    function notify(record) { record.listeners.forEach(fn => fn()); }
    function sortItems(items) {
        return items.sort((a, b) => String(a.started_at || '').localeCompare(String(b.started_at || '')) ||
            String(a.order || '').padStart(20, '0').localeCompare(String(b.order || '').padStart(20, '0')));
    }
    async function loadIndex(record) {
        if (record.loading || record.controller.signal.aborted) return record.loading;
        const revision = record.revision;
        const controller = new AbortController();
        record.indexController = controller;
        const abort = () => controller.abort();
        record.controller.signal.addEventListener('abort', abort, {once: true});
        record.loading = (async () => {
            let anchor = '';
            const pages = [];
            try {
                do {
                    const page = await request(record.scope, 'index', anchor, controller.signal);
                    if (controller.signal.aborted) return;
                    pages.push(page.items);
                    const next = page.items[0]?.id;
                    if (page.has_earlier && (!next || next === anchor)) throw Error('Prompt index stopped advancing');
                    anchor = page.has_earlier ? next : '';
                } while (anchor);
                if (record.controller.signal.aborted) return;
                if (record.revision !== revision) { record.dirty = true; return; }
                const old = new Map(record.items.map(item => [item.id, item]));
                // Older pages arrive last, but each page is already chronological.
                const items = [];
                for (let i = pages.length - 1; i >= 0; i--) {
                    for (const item of pages[i]) items.push(Object.assign(old.get(item.id) || {}, item));
                }
                record.items = items;
                record.ready = true;
                record.dirty = record.revision !== revision;
            } catch { if (!controller.signal.aborted) record.dirty = true; }
            finally {
                record.controller.signal.removeEventListener('abort', abort);
                // A cancelled request may finish after its replacement has started.
                if (record.indexController === controller) {
                    record.indexController = null;
                    record.loading = null; notify(record);
                    if (record.revision !== revision && record.listeners.size && !record.controller.signal.aborted) loadIndex(record);
                }
            }
        })();
        return record.loading;
    }
    function reconcile(record) {
        record.dirty = true; record.revision++;
        record.updateRevision = (record.updateRevision || 0) + 1;
        record.items.forEach(item => { delete item.preview; item.revision = (item.revision || 0) + 1; });
        if (!record.listeners.size || record.timer) return;
        record.timer = setTimeout(() => { record.timer = null; loadIndex(record); }, 0);
    }
    function promptTaskIDs(watcher) {
        // Page conversations require their instance-specific authorization.
        return Array.from(watcher.records).filter(r => !r.scope.instance_id).map(r => r.scope.task_id);
    }
    function watch(record) {
        if (!window.openVibelyLive.live) return;
        const project = record.projectID;
        let watcher = watches.get(project);
        if (!watcher) {
            watcher = {records: new Set([record]), opened: false};
            watches.set(project, watcher);
            const listeners = Object.fromEntries([...promptEvents].map(type => [type, event => {
                try { refreshFromEvent({detail: JSON.parse(event.data)}); } catch { /* Invalid frames are ignored. */ }
            }]));
            watcher.stream = window.openVibelyLive.live(project, '', {
                listeners, promptTaskIDs: promptTaskIDs(watcher),
                onopen() {
                    // On first admission, fetch only after subscription is ready.
                    // Subsequent opens imply a gap in the event stream.
                    watcher.records.forEach(record => {
                        if (watcher.opened) reconcile(record);
                        else if (!record.ready) loadIndex(record);
                    });
                    watcher.opened = true;
                }
            });
        } else {
            watcher.records.add(record);
            if (!record.scope.instance_id) watcher.stream.setPromptTasks(promptTaskIDs(watcher));
        }
        record.controller.signal.addEventListener('abort', () => {
            watcher.records.delete(record);
            if (!watcher.records.size) { watcher.stream.close(); watches.delete(project); }
            else if (!record.scope.instance_id) watcher.stream.setPromptTasks(promptTaskIDs(watcher));
        }, {once:true});
        record.watcher = watcher;
    }
    function recordFor(scope, taskID) {
        const key = JSON.stringify(scope);
        let record = records()?.get(key);
        if (!record) {
            record = {scope, taskID, projectID: scope.project_id, items: [], ready: false, dirty: true,
                revision: 0, listeners: new Set(), controller: new AbortController(), time: Date.now(),
                threadKey: window.openVibelyThreadCache?.threadKey(scope.project_id, taskID || 'chat') || key};
            records()?.set(key, record);
            watch(record);
        }
        record.time = Date.now();
        return record;
    }
    window.createPromptHistory = function (messages, changed) {
        const projectID = messages.dataset.promptProjectId;
        if (!projectID) return null;
        const taskID = messages.closest(':is(#task-thread-view,[data-task-thread-view])')?.dataset.taskId || null;
        const scope = {project_id: projectID, task_id: taskID || '', instance_id: messages.dataset.promptInstanceId || ''};
        const record = recordFor(scope, taskID);
        const state = {
            taskID, projectID, record, controller: new AbortController(),
            messages, navigation: null, window: null, resuming: false
        };
        active.add(state);
        record.listeners.add(changed);
        function cancelLatest() {
            if (!state.resuming) return;
            state.resuming.cancelled = true;
            state.resuming = false;
            window.htmx?.trigger(messages, 'htmx:abort');
        }
        async function resumeLatest() {
            if (state.resuming) return state.resuming.promise;
            if (!state.window || !messages.isConnected) return;
            const resuming = {cancelled: false};
            state.resuming = resuming;
            state.navigation?.abort(); state.paging?.abort();
            window.finishChatEarlierRequest?.(messages);
            resuming.promise = (async () => {
                try {
                    const url = new URL(messages.dataset.earlierUrlBase, location.origin);
                    url.searchParams.delete('before'); url.searchParams.delete('poll');
                    await window.htmx.ajax('GET', url.pathname + url.search, {
                        source: messages, target: messages, select: '#' + messages.id, swap: 'outerHTML'
                    });
                    if (resuming.cancelled) return;
                    const current = document.getElementById(messages.id);
                    if (current && current !== messages) {
                        const tracker = window.resolveScrollTracker?.('scrollTracker_' + current.id, current);
                        if (tracker) { tracker.userScrolledUp = false; tracker.onIntentChange?.(); }
                        await window.openVibelyThreadController?.hydrate({
                            messages: current, tracker, defaultPinned: true,
                            state: {scrollTop: 0, userScrolledUp: false, pinned: true}
                        });
                        if (resuming.cancelled || !current.isConnected) return;
                    }
                    window._initThreadStreaming?.();
                } catch (error) {
                    if (!resuming.cancelled) throw error;
                } finally { if (state.resuming === resuming) state.resuming = false; }
            })();
            return resuming.promise;
        }

        function releaseRows() {
            window.finishChatEarlierRequest?.(messages);
            window.openVibelyThreadController?.releaseTranscript(messages);
            if (messages.matches(':is(#task-thread-messages,[data-task-thread-messages])')) window._taskThreadStreamingActive = false;
            window.resetChatVirtualTranscript?.(messages);
            messages.replaceChildren();
        }
        function trimWindow(viewport, range, direction) {
            const limit = Math.max(15, Number(viewport.dataset.windowLimit) || 30);
            const rows = Array.from(viewport.querySelectorAll(':scope > [data-execution-pair]'));
            const bounds = viewport.getBoundingClientRect();
            const visible = rows.find(row => row.getBoundingClientRect().bottom > bounds.top);
            const offset = visible?.getBoundingClientRect().top;
            while (rows.length > limit) {
                const row = direction === 'older' ? rows.at(-1) : rows[0];
                const rect = row.getBoundingClientRect();
                if (direction === 'older' ? rect.top < bounds.bottom : rect.bottom > bounds.top) break;
                row.remove();
                if (direction === 'older') { rows.pop(); range.newer = true; }
                else { rows.shift(); range.older = true; }
            }
            if (visible?.isConnected) viewport.scrollTop += visible.getBoundingClientRect().top - offset;
            range.first = rows[0]?.dataset.execId || range.first;
            range.last = rows.at(-1)?.dataset.execId || range.last;
        }
        function fragment(html) {
            const template = document.createElement('template'); template.innerHTML = html;
            template.content.querySelectorAll('script').forEach(node => node.remove());
            template.content.querySelectorAll('[hx-preserve]').forEach(node => node.removeAttribute('hx-preserve'));
            return template.content;
        }
        function bindPaging(viewport, page) {
            state.window = {first: page.items[0].id, last: page.items.at(-1).id,
                older: page.has_earlier, newer: page.has_newer};
            viewport.dataset.promptWindow = JSON.stringify(state.window);
            viewport.dataset.containerId = viewport.id;
            let recheckPending = false, failedScrollTop = null;
            viewport.onscroll = async () => {
                if (!viewport.isConnected) return;
                if (state.paging) { recheckPending = true; return; }
                recheckPending = false;
                if (failedScrollTop === viewport.scrollTop) return;
                failedScrollTop = null;
                if (!state.window || state.resuming) return;
                if (!state.opening && !state.window.newer && viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight <= 1) {
                    resumeLatest().catch(() => { /* Keep the current transcript on failure. */ });
                    return;
                }
                const range = state.window;
                const direction = viewport.scrollTop < 400 && range.older ? 'older' :
                    viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight < 400 && range.newer ? 'newer' : null;
                if (!direction) return;
                const paging = new AbortController(); state.paging = paging;
                let applied = false;
                try {
                    const next = await request(scope, direction, direction === 'older' ? range.first : range.last, paging.signal);
                    if (paging.signal.aborted || !viewport.isConnected || range !== state.window) return;
                    const content = fragment(next.html);
                    const ids = new Set(Array.from(viewport.querySelectorAll('[data-execution-pair]'), row => row.dataset.execId));
                    content.querySelectorAll('[data-execution-pair]').forEach(row => { if (ids.has(row.dataset.execId)) row.remove(); });
                    const height = viewport.scrollHeight, scroll = viewport.scrollTop;
                    window.prepareChatEarlierSwap?.(viewport);
                    if (direction === 'older') viewport.prepend(content); else viewport.append(content);
                    if (window.afterChatEarlierSwap) {
                        window.afterChatEarlierSwap(viewport);
                        await window.restoreChatEarlierScroll?.(viewport);
                    } else {
                        window.htmx?.process(viewport);
                        await window.openVibelyThreadController?.prepareTranscript(viewport);
                        if (direction === 'older') viewport.scrollTop = scroll + viewport.scrollHeight - height;
                    }
                    await window.renderVisibleChatRows?.(viewport);
                    if (paging.signal.aborted || range !== state.window) return;
                    applied = next.items.length > 0;
                    if (direction === 'older') {
                        range.first = next.items[0]?.id || range.first; range.older = next.has_earlier;
                    } else {
                        range.last = next.items.at(-1)?.id || range.last; range.newer = next.has_newer;
                    }
                    trimWindow(viewport, range, direction);
                    viewport.dataset.promptWindow = JSON.stringify(range);
                } catch {
                    failedScrollTop = viewport.scrollTop;
                } finally {
                    if (state.paging === paging) {
                        window.finishChatEarlierRequest?.(viewport);
                        state.paging = null;
                        // Re-read the latest position after a successful page. Scrolls
                        // during fetching/rendering must not require another gesture.
                        // Failures wait for a new gesture rather than retrying in a loop.
                        if (applied && !paging.signal.aborted &&
                            (recheckPending || viewport.scrollHeight <= viewport.clientHeight)) {
                            requestAnimationFrame(() => {
                                if (range === state.window && !paging.signal.aborted) viewport.onscroll?.();
                            });
                        }
                    }
                }
            };
            // A wheel gesture at a hard edge does not always emit a scroll event.
            const retryFromGesture = () => { failedScrollTop = null; viewport.onscroll?.(); };
            viewport.onwheel = retryFromGesture;
            viewport.ontouchmove = retryFromGesture;
            if (viewport.scrollHeight <= viewport.clientHeight) requestAnimationFrame(() => viewport.onscroll?.());
        }
        async function open(anchor) {
            cancelLatest();
            state.navigation?.abort(); state.paging?.abort(); state.paging = null;
            window.finishChatEarlierRequest?.(messages);
            const navigation = new AbortController(); state.navigation = navigation; state.opening = navigation;
            const abort = () => navigation.abort();
            state.controller.signal.addEventListener('abort', abort, {once: true});
            try {
                const page = await request(scope, 'window', anchor, navigation.signal);
                if (navigation.signal.aborted || !messages.isConnected) return;
                if (!page.items.length) return;
                const viewport = messages;
                // The old window can start paging while this window request is
                // in flight. It must not hold the replacement's paging lock.
                state.paging?.abort(); state.paging = null;
                viewport.onscroll = null;
                releaseRows();
                viewport.dataset.promptHistory = '';
                viewport.append(fragment(page.html));
                const renderedWindow = Symbol();
                state.renderedWindow = renderedWindow;
                window.htmx?.process(viewport);
                await window.openVibelyThreadController?.prepareTranscript(viewport);
                await window.renderVisibleChatRows?.(viewport);
                if (state.controller.signal.aborted || !viewport.isConnected || state.renderedWindow !== renderedWindow) return;
                // This window now owns visibility as well as scroll position;
                // the released transcript's hydration must not reveal it later.
                viewport.style.visibility = '';
                viewport.removeAttribute('data-transcript-hydrating');
                window.releaseInitialTranscriptRender?.(viewport);
                // Paging belongs to the displayed window, even if a nearby marker
                // cancelled the original jump while its rows were rendering.
                bindPaging(viewport, page);
                if (navigation.signal.aborted) return;
                window.initPromptNavigation?.(viewport);
                const targetID = anchor;
                const pair = Array.from(viewport.querySelectorAll('[data-execution-pair]')).find(node => node.dataset.execId === targetID);
                if (pair) viewport.scrollTop += pair.getBoundingClientRect().top - viewport.getBoundingClientRect().top;
                const marker = Array.from(messages.parentElement.querySelectorAll(':scope > [data-prompt-navigation] .ov-prompt-marker')).find(node => node.dataset.promptId === targetID + ':0');
                marker?.focus({preventScroll: true});
                if (marker) marker.parentElement.scrollTop = Math.max(0, marker.offsetTop - marker.parentElement.clientHeight / 2);
            } finally {
                state.controller.signal.removeEventListener('abort', abort);
                if (state.opening === navigation) state.opening = null;
            }
        }
        if (messages.hasAttribute('data-prompt-history') && messages.dataset.promptWindow) {
            const range = JSON.parse(messages.dataset.promptWindow);
            bindPaging(messages, {items: [{id: range.first}, {id: range.last}], has_earlier: range.older, has_newer: range.newer});
        }
        if ((!record.watcher || record.watcher.opened) && (!record.ready || record.dirty)) loadIndex(record);
        state.resumeLatest = resumeLatest;
        return {
            get items() { return record.items; },
            get ready() { return record.ready; },
            open, cancel: () => { cancelLatest(); state.navigation?.abort(); state.paging?.abort(); },
            async preview(id) {
                const item = record.items.find(item => item.id === id);
                if (!item) return request(scope, 'preview', id, state.controller.signal);
                if (item.preview) return item.preview;
                if (!item.pending) {
                    const revision = item.revision || 0;
                    item.pending = request(scope, 'preview', id, record.controller.signal).then(data => {
                        if ((item.revision || 0) === revision && !record.controller.signal.aborted) item.preview = data;
                        return data;
                    }).finally(() => { item.pending = null; });
                }
                return item.pending;
            },
            remember(id, prompt, response) {
                const item = record.items.find(item => item.id === id);
                if (item) item.preview = {prompt: Array.from(prompt).slice(0, 240).join(''), response: Array.from(response).slice(0, 240).join('')};
            },
            destroy() {
                state.controller.abort(); state.navigation?.abort(); state.paging?.abort(); record.listeners.delete(changed);
                record.time = Date.now();
                active.delete(state);
                if (!records()) record.controller.abort();
                messages.onscroll = messages.onwheel = messages.ontouchmove = null;
            }
        };
    };
    // The shared live connection already forwards local and remote conversation events.
    const promptEvents = new Set([
        'task_thread_execution_started', 'task_thread_input_applied', 'task_thread_input_steered',
        'chat_history_cleared', 'chat_new_message', 'chat_thread_input_applied', 'chat_turn_steered', 'chat_response_done',
        'task_status_changed', 'task_deleted'
    ]);
    function eachRecord(fn) {
        const all = new Set(records()?.values() || []);
        active.forEach(state => all.add(state.record));
        all.forEach(fn);
    }
    function refreshFromEvent(event) {
        const data = event.detail || {};
        if (!promptEvents.has(data.type)) return;
        if (data.type === 'chat_history_cleared') window.openVibelyThreadCache?.clearChat?.(data.project_id);
        eachRecord(record => {
            const matches = record.taskID !== null
                ? data.task_id === record.taskID
                : data.project_id === record.projectID && !data.is_task_followup && (data.type.startsWith('chat_') ||
                    (data.type === 'task_deleted' && (record.loading || record.items.some(item => item.task_id === data.task_id) ||
                        [...(record.updates?.values() || [])].some(update => update.taskID === data.task_id))));
            if (!matches) return;
            if (record.pane) window.openVibelyThreadCache.invalidatePane(record.threadKey);
            if (data.type === 'chat_history_cleared') {
                clearTimeout(record.timer);
                record.timer = null;
                record.indexController?.abort();
                record.indexController = record.loading = null;
                record.updates?.forEach(update => { update.cancelled = true; });
                record.revision++;
                record.items = [];
                record.ready = true;
                record.dirty = false;
                notify(record); return;
            }
            if (data.type === 'task_deleted' && record.taskID === null) {
                record.items = record.items.filter(item => item.task_id !== data.task_id);
                record.updates?.forEach(update => { if (update.taskID === data.task_id) update.cancelled = true; });
                record.revision++;
                if (record.loading) {
                    record.dirty = true;
                    record.indexController?.abort();
                    record.indexController = null;
                    record.loading = null;
                    loadIndex(record);
                }
                notify(record); return;
            }
            if (data.type === 'task_deleted') {
                record.controller.abort();
                records()?.delete(JSON.stringify(record.scope));
                record.items = []; notify(record); return;
            }
            if (data.type === 'task_status_changed') {
                record.items.forEach(item => { delete item.preview; item.revision = (item.revision || 0) + 1; });
                return;
            }
            const existing = record.items.find(item => item.id === data.exec_id);
            if (existing) {
                delete existing.preview;
                existing.revision = (existing.revision || 0) + 1;
            }
            // A missing ID means this peer cannot describe the change. Recover
            // once, on demand, rather than guessing which tick changed.
            if (!data.exec_id) {
                reconcile(record);
                return;
            }
            if (existing) { notify(record); return; }
            record.updates ||= new Map();
            if (record.updates.has(data.exec_id)) return;
            const update = {taskID: data.task_id, cancelled: false};
            record.updates.set(data.exec_id, update);
            (async () => {
                // Finish an initial snapshot before merging later events.
                if (record.loading) await record.loading;
                try {
                    const revision = record.updateRevision || 0;
                    const ref = data.prompt_reference;
                    const page = ref && ref.id === data.exec_id && ref.task_id === data.task_id
                        ? {items: [ref]} : await request(record.scope, 'reference', data.exec_id, record.controller.signal);
                    if (record.controller.signal.aborted || update.cancelled || (record.updateRevision || 0) !== revision) return;
                    (page.items || []).forEach(item => {
                        if (!record.items.some(old => old.id === item.id)) record.items.push(item);
                    });
                    sortItems(record.items);
                    notify(record);
                } catch { record.dirty = true; }
                finally { record.updates.delete(data.exec_id); }
            })();
        });
    }
    window.addEventListener('sse-task-event', event => { if (!window.openVibelyLive.live) refreshFromEvent(event); });
    window.addEventListener('sse-chat-live-event', event => { if (!window.openVibelyLive.live) refreshFromEvent(event); });
    window.addEventListener('sse-live-connected', event => {
        if (window.openVibelyLive.live && !event.detail?.reconciliation) return;
        eachRecord(record => {
            reconcile(record);
        });
    });
    window.resumePromptHistoryLatest = function (messages) {
        const state = [...active].find(state => state.messages === messages && state.window);
        if (!state) return false;
        state.resumeLatest().catch(() => { /* Keep the current transcript and unsent input on failure. */ });
        return true;
    };
    document.addEventListener('htmx:beforeSwap', event => {
        active.forEach(state => {
            if (!state.messages.hasAttribute('data-prompt-history') || state.resuming) return;
            const target = event.detail?.target;
            if (target === state.messages || (target?.matches(':is(#task-thread-view,[data-task-thread-view],#chat-page-root)') && target.contains(state.messages))) {
                event.detail.shouldSwap = false; event.preventDefault();
            }
        });
    }, true);
    document.addEventListener('htmx:confirm', event => {
        const form = event.detail?.elt?.closest('form');
        if (!form) return;
        active.forEach(state => {
            const surface = form.closest(':is(#task-thread-view,[data-task-thread-view]), #chat-page-root');
            if (!state.window || !surface?.contains(state.messages)) return;
            event.preventDefault();
            if (pendingForms.has(form)) return;
            pendingForms.add(form);
            state.resumeLatest().then(() => {
                if (!state.messages.isConnected && form.isConnected) event.detail.issueRequest(true);
            }).catch(() => { /* Keep the current transcript and unsent input on failure. */ })
                .finally(() => pendingForms.delete(form));
        });
    });
})();
