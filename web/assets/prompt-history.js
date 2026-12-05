// Prompt metadata stays independent of the bounded, rendered conversation.
(function () {
    'use strict';
    const active = new Set();
    async function request(api, mode, anchor, signal) {
        const url = new URL(api, location.origin);
        url.searchParams.set('mode', mode);
        if (anchor) url.searchParams.set('anchor', anchor);
        const response = await fetch(url, {signal, headers: {Accept: 'application/json'}});
        if (!response.ok) throw Object.assign(Error('Could not load prompts. Try again.'), {silent: response.status === 404});
        return response.json();
    }
    window.createPromptHistory = function (messages, changed) {
        const api = messages.dataset.promptApi;
        if (!api) return null;
        const source = messages._promptHistorySource;
        const state = source?._promptHistoryState || {
            api, items: [], listeners: new Set(), previews: new Map(), controller: new AbortController(), loading: false,
            original: messages, layer: null, navigation: null
        };
        if (!source) { messages._promptHistoryState = state; active.add(state); }
        state.listeners.add(changed);
        const notify = () => state.listeners.forEach(fn => fn());
        async function index() {
            if (state.loading || state.controller.signal.aborted) return;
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
            } catch (error) { if (error.name !== 'AbortError' && !error.silent) window.showToast?.(error.message, 'error'); }
            finally { state.loading = false; notify(); }
        }
        function close(latest = true) {
            const restoreFocus = state.layer?.contains(document.activeElement);
            state.navigation?.abort(); state.paging?.abort(); state.paging = null;
            if (state.layer) window.finishChatEarlierRequest?.(state.layer.firstElementChild);
            if (state.layer) {
                state.layer.dispatchEvent(new CustomEvent('htmx:beforeCleanupElement', {bubbles: true, detail: {elt: state.layer}}));
                state.layer.remove(); state.layer = null;
            }
            const original = state.original;
            original.style.display = state.originalDisplay || '';
            if (latest) {
                const tracker = window.resolveScrollTracker?.('scrollTracker_' + original.id, original);
                if (tracker) { tracker.userScrolledUp = false; tracker.onIntentChange?.(); }
                original.scrollTop = original.scrollHeight;
            }
            window.initPromptNavigation?.();
            if (restoreFocus) requestAnimationFrame(() => {
                if (original.isConnected && !state.layer) original.parentElement.querySelector(':scope > [data-prompt-navigation] .ov-prompt-rail')?.focus({preventScroll: true});
            });
        }
        function fragment(html) {
            const template = document.createElement('template'); template.innerHTML = html;
            template.content.querySelectorAll('script').forEach(node => node.remove());
            template.content.querySelectorAll('[id]').forEach(node => { node.id = 'prompt-history-' + node.id; });
            template.content.querySelectorAll('[hx-preserve]').forEach(node => node.removeAttribute('hx-preserve'));
            return template.content;
        }
        function bindPaging(viewport, page) {
            state.window = {first: page.items[0].id, last: page.items.at(-1).id,
                older: page.has_earlier, newer: page.has_newer};
            viewport.dataset.containerId = viewport.id;
            let recheckPending = false, failedScrollTop = null;
            viewport.onscroll = async () => {
                if (!viewport.isConnected) return;
                if (state.paging) { recheckPending = true; return; }
                recheckPending = false;
                if (failedScrollTop === viewport.scrollTop) return;
                failedScrollTop = null;
                // Once the reader reaches a live row, continue in the live transcript.
                const top = viewport.getBoundingClientRect().top;
                const visible = Array.from(viewport.querySelectorAll('[data-execution-pair]')).find(row => row.getBoundingClientRect().bottom > top + 1);
                const live = visible && Array.from(state.original.querySelectorAll('[data-execution-pair]')).find(row => row.dataset.execId === visible.dataset.execId);
                if (!state.window.newer && viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight <= 1) {
                    close(); return;
                }
                if (live) {
                    const tracker = window.resolveScrollTracker?.('scrollTracker_' + state.original.id, state.original);
                    if (tracker) { tracker.userScrolledUp = true; tracker.onIntentChange?.(); }
                    const offset = visible.getBoundingClientRect().top - top;
                    close(false);
                    await window.renderVisibleChatRows?.(state.original);
                    state.original.scrollTop += live.getBoundingClientRect().top - state.original.getBoundingClientRect().top - offset;
                    window.rebaseChatVirtualScroll?.(state.original);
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
                } catch (error) {
                    failedScrollTop = viewport.scrollTop;
                    if (error.name !== 'AbortError' && !error.silent) window.showToast?.(error.message, 'error');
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
            state.navigation?.abort(); state.paging?.abort(); state.paging = null;
            if (state.layer) window.finishChatEarlierRequest?.(state.layer.firstElementChild);
            const navigation = new AbortController(); state.navigation = navigation;
            const abort = () => navigation.abort();
            state.controller.signal.addEventListener('abort', abort, {once: true});
            try {
                const page = await request(api, 'window', anchor, navigation.signal);
                if (navigation.signal.aborted || !state.original.isConnected) return;
                if (!page.items.length) return;
                const original = state.original;
                let layer = state.layer;
                if (!layer) {
                    layer = document.createElement('div');
                    layer.className = 'ov-prompt-history-layer';
                    const viewport = document.createElement('div');
                    viewport.className = original.className;
                    viewport.id = original.id + '-prompt-history';
                    viewport.dataset.chatTranscript = '';
                    viewport.dataset.promptApi = api;
                    viewport.dataset.promptHistory = '';
                    viewport._promptHistorySource = original;
                    layer.append(viewport);
                }
                const viewport = layer.firstElementChild;
                window.finishChatEarlierRequest?.(viewport);
                viewport.onscroll = null;
                viewport.replaceChildren(fragment(page.html));
                if (!state.layer) {
                    state.originalDisplay = original.style.display;
                    original.style.display = 'none';
                    original.parentElement.append(layer); state.layer = layer;
                }
                window.htmx?.process(viewport);
                await window.openVibelyThreadController?.prepareTranscript(viewport);
                await window.renderVisibleChatRows?.(viewport);
                if (navigation.signal.aborted || !viewport.isConnected) return;
                window.initPromptNavigation?.(viewport);
                const targetID = anchor;
                const pair = Array.from(viewport.querySelectorAll('[data-execution-pair]')).find(node => node.dataset.execId === targetID);
                if (pair) viewport.scrollTop += pair.getBoundingClientRect().top - viewport.getBoundingClientRect().top;
                const marker = Array.from(layer.querySelectorAll('.ov-prompt-marker')).find(node => node.dataset.promptId === targetID + ':0');
                marker?.focus({preventScroll: true});
                if (marker) marker.parentElement.scrollTop = Math.max(0, marker.offsetTop - marker.parentElement.clientHeight / 2);
                bindPaging(viewport, page);
            } finally { state.controller.signal.removeEventListener('abort', abort); }
        }
        if (!source) {
            index();
            state.interval = setInterval(index, 30000);
            state.close = close;
        }
        return {
            get items() { return state.items; },
            open, cancel: () => { state.navigation?.abort(); state.paging?.abort(); },
            revealLive(id) {
                if (!source || !id) return false;
                const original = state.original;
                const rows = window.getChatPromptRows?.(original) || Array.from(original.querySelectorAll('.chat-bubble-user-msg'), bubble => ({target: bubble, reveal: () => bubble}));
                const row = rows.find(row => row.target.closest('[data-execution-pair]')?.dataset.execId === id);
                if (!row) return false;
                close(false);
                const bubble = row.reveal();
                original.scrollTop += bubble.getBoundingClientRect().top - original.getBoundingClientRect().top;
                requestAnimationFrame(() => {
                    const marker = Array.from(original.parentElement.querySelectorAll(':scope > [data-prompt-navigation] .ov-prompt-marker')).find(node => node.dataset.promptId === id + ':0');
                    marker?.focus({preventScroll: true});
                });
                return true;
            },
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
                state.listeners.delete(changed);
                if (!source) {
                    state.controller.abort(); state.navigation?.abort(); state.paging?.abort(); clearInterval(state.interval);
                    state.layer?.remove(); state.original.style.display = state.originalDisplay || '';
                    active.delete(state); delete messages._promptHistoryState;
                }
            }
        };
    };
    document.addEventListener('ov:beforeThreadCache', () => active.forEach(state => { if (state.layer) state.close(false); }));
    document.addEventListener('htmx:beforeHistorySave', () => active.forEach(state => { if (state.layer) state.close(false); }));
    document.addEventListener('htmx:beforeSwap', event => {
        active.forEach(state => {
            if (!state.layer) return;
            const target = event.detail?.target;
            // Task polling must not replace the historical reading view.
            const config = event.detail?.requestConfig;
            const polling = config?.elt === target || /[?&]poll=1(?:&|$)/.test(config?.path || '');
            if (polling && target?.id === 'task-thread-view' && target.contains(state.original)) {
                event.detail.shouldSwap = false; event.preventDefault();
            }
        });
    }, true);
    document.addEventListener('htmx:beforeRequest', event => {
        if (!event.detail?.elt?.closest('form')) return;
        active.forEach(state => {
            const surface = event.detail.elt.closest('#task-thread-view, #chat-page-root');
            if (state.layer && surface?.contains(state.original)) state.close();
        });
    });
})();
