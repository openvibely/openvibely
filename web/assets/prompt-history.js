// Prompt metadata stays independent of the bounded, rendered conversation.
(function () {
    'use strict';
    const active = new Set();
    const pendingForms = new WeakSet();
    async function request(api, mode, anchor, signal) {
        const url = new URL(api, location.origin);
        url.searchParams.set('mode', mode);
        if (anchor) url.searchParams.set('anchor', anchor);
        const response = await fetch(url, {signal, headers: {Accept: 'application/json'}});
        if (!response.ok) throw Error('Prompt request failed: ' + response.status);
        return response.json();
    }
    window.createPromptHistory = function (messages, changed) {
        const api = messages.dataset.promptApi;
        if (!api) return null;
        const scope = new URL(api, location.origin);
        const taskMatch = scope.pathname.match(/^\/tasks\/([^/]+)\/thread\/prompts$/);
        const state = {
            taskID: taskMatch ? decodeURIComponent(taskMatch[1]) : null,
            projectID: scope.searchParams.get('project_id') || '',
            api, items: [], listeners: new Set([changed]), previews: new Map(), controller: new AbortController(), loading: false,
            messages, navigation: null, window: null, resuming: false
        };
        active.add(state);
        const notify = () => state.listeners.forEach(fn => fn());
        async function index() {
            if (state.controller.signal.aborted) return;
            if (state.loading) { state.indexDirty = true; return; }
            state.loading = true;
            let anchor = '', items = [];
            try {
                // No silent marker cap: exhaust metadata pages, not output pages.
                do {
                    const page = await request(api, 'index', anchor, state.controller.signal);
                    items = [...page.items, ...items];
                    const next = page.items[0]?.id;
                    if (page.has_earlier && (!next || next === anchor)) throw Error('Prompt index stopped advancing. Try again.');
                    anchor = page.has_earlier ? next : '';
                } while (anchor);
                state.items = items;
            } catch { /* Retain the current index; failed requests are logged by the server. */ }
            finally {
                state.loading = false;
                if (!state.controller.signal.aborted) {
                    notify();
                    if (state.indexDirty) { state.indexDirty = false; state.refreshIndex(); }
                }
            }
        }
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
                    const url = new URL(messages.dataset.earlierUrlBase || api.replace(/\/prompts(?=\?|$)/, ''), location.origin);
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
            if (messages.id === 'task-thread-messages') window._taskThreadStreamingActive = false;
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
                if (!state.window.newer && viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight <= 1) {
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
                    const next = await request(api, direction, direction === 'older' ? range.first : range.last, paging.signal);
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
            const navigation = new AbortController(); state.navigation = navigation;
            const abort = () => navigation.abort();
            state.controller.signal.addEventListener('abort', abort, {once: true});
            try {
                const page = await request(api, 'window', anchor, navigation.signal);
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
            } finally { state.controller.signal.removeEventListener('abort', abort); }
        }
        if (messages.hasAttribute('data-prompt-history') && messages.dataset.promptWindow) {
            const range = JSON.parse(messages.dataset.promptWindow);
            bindPaging(messages, {items: [{id: range.first}, {id: range.last}], has_earlier: range.older, has_newer: range.newer});
        }
        state.refreshIndex = () => {
            if (state.controller.signal.aborted) return;
            if (state.loading) { state.indexDirty = true; return; }
            if (state.indexTimer != null) return;
            state.indexTimer = setTimeout(() => { state.indexTimer = null; index(); }, 0);
        };
        index();
        state.resumeLatest = resumeLatest;
        return {
            get items() { return state.items; },
            open, cancel: () => { cancelLatest(); state.navigation?.abort(); state.paging?.abort(); },
            async preview(id) {
                let promise = state.previews.get(id);
                if (!promise) {
                    promise = request(api, 'preview', id, state.controller.signal);
                    state.previews.set(id, promise);
                    promise.catch(() => state.previews.delete(id));
                }
                return promise;
            },
            destroy() {
                state.controller.abort(); state.navigation?.abort(); state.paging?.abort(); clearTimeout(state.indexTimer);
                active.delete(state);
                messages.onscroll = messages.onwheel = messages.ontouchmove = null;
            }
        };
    };
    // The shared live connection already forwards local and remote conversation events.
    const promptEvents = new Set([
        'task_thread_execution_started', 'task_thread_input_applied', 'task_thread_input_steered',
        'chat_new_message', 'chat_thread_input_applied', 'chat_turn_steered', 'chat_response_done'
    ]);
    function refreshFromEvent(event) {
        const data = event.detail || {};
        if (!promptEvents.has(data.type)) return;
        active.forEach(state => {
            const matches = state.taskID !== null
                ? data.task_id === state.taskID
                : data.type.startsWith('chat_') && data.project_id === state.projectID && !data.is_task_followup;
            if (matches) state.refreshIndex();
        });
    }
    window.addEventListener('sse-task-event', refreshFromEvent);
    window.addEventListener('sse-chat-live-event', refreshFromEvent);
    // Also reconcile the first connection: an event may precede subscription readiness.
    window.addEventListener('sse-live-connected', () => {
        active.forEach(state => state.refreshIndex());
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
            if (target === state.messages || (['task-thread-view', 'chat-page-root'].includes(target?.id) && target.contains(state.messages))) {
                event.detail.shouldSwap = false; event.preventDefault();
            }
        });
    }, true);
    document.addEventListener('htmx:confirm', event => {
        const form = event.detail?.elt?.closest('form');
        if (!form) return;
        active.forEach(state => {
            const surface = form.closest('#task-thread-view, #chat-page-root');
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
