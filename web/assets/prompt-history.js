// Prompt metadata stays independent of the bounded, rendered conversation.
(function () {
    'use strict';
    const active = new Set();
    async function request(api, mode, anchor, signal) {
        const url = new URL(api, location.origin);
        url.searchParams.set('mode', mode);
        if (anchor) url.searchParams.set('anchor', anchor);
        const response = await fetch(url, {signal, headers: {Accept: 'application/json'}});
        if (!response.ok) throw Error(response.status === 404 ? 'Prompt no longer available.' : 'Could not load prompts. Try again.');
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
            } catch (error) { if (error.name !== 'AbortError') window.showToast?.(error.message, 'error'); }
            finally { state.loading = false; notify(); }
        }
        function close(latest = true) {
            const restoreFocus = state.layer?.contains(document.activeElement);
            state.navigation?.abort();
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
        async function open(anchor) {
            state.navigation?.abort();
            const navigation = new AbortController(); state.navigation = navigation;
            const abort = () => navigation.abort();
            state.controller.signal.addEventListener('abort', abort, {once: true});
            try {
                const page = await request(api, 'window', anchor, navigation.signal);
                if (navigation.signal.aborted || !state.original.isConnected) return;
                if (!page.items.length) throw Error('Prompt no longer available.');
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
                const template = document.createElement('template'); template.innerHTML = page.html;
                // The existing live transcript owns scripts and stream connections.
                template.content.querySelectorAll('script').forEach(node => node.remove());
                // A snapshot may overlap the live window; never duplicate its IDs.
                template.content.querySelectorAll('[id]').forEach(node => { node.id = 'prompt-history-' + node.id; });
                template.content.querySelectorAll('[hx-preserve]').forEach(node => node.removeAttribute('hx-preserve'));
                viewport.replaceChildren(template.content);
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
            } finally { state.controller.signal.removeEventListener('abort', abort); }
        }
        if (!source) {
            index();
            state.interval = setInterval(index, 30000);
            state.close = close;
        }
        return {
            get items() { return state.items; },
            open, cancel: () => state.navigation?.abort(),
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
                    state.controller.abort(); state.navigation?.abort(); clearInterval(state.interval);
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
