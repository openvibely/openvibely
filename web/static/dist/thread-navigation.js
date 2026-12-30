// Cached page shells reference the shared execution snapshots. HTMX owns
// requests, history, view cleanup, and authoritative replacements.
(function () {
    'use strict';
    const cache = window.openVibelyThreadCache;
    const entries = cache ? cache.pages : new Map();
    const composerRefreshes = new WeakMap();
    const preservedScrolls = new WeakMap();
    const ttl = 30 * 60 * 1000;
    const maxBytes = 64 * 1024 * 1024;
    const maxEntries = 20;
    let activeURL = location.pathname + location.search;
    let pending = null;
    let historySnapshot = null;
    const sendThreads = new WeakMap();
    const invalidatedViews = new WeakSet();
    let restoringEntry = null;
    let clearRefreshPreview = null;

    // Hold only the already-mounted view during hydration of a changed snapshot.
    // This is a visual handoff, never a source of conversation or streaming state.
    function holdRefreshPreview(messages, xhr) {
        clearRefreshPreview?.();
        if (!messages?.checkVisibility?.({visibilityProperty: true}) || !messages.clientHeight) return;
        const bounds = messages.getBoundingClientRect();
        const style = getComputedStyle(messages);
        // A sanitized clone can have different overflow from the virtualized
        // live transcript. Reserve its actual scrollbar space so classic
        // scrollbars cannot change the width of the frozen conversation.
        const scrollbar = messages.offsetWidth - messages.clientWidth -
            parseFloat(style.borderLeftWidth) - parseFloat(style.borderRightWidth);
        const preview = messages.cloneNode(true);
        preview.removeAttribute('id');
        preview.removeAttribute('data-transcript-hydrating');
        preview.setAttribute('data-thread-refresh-preview', 'true');
        preview.setAttribute('aria-hidden', 'true');
        preview.inert = true;
        preview.querySelectorAll('script, iframe').forEach(el => el.remove());
        [preview, ...preview.querySelectorAll('*')].forEach(el => {
            Array.from(el.attributes).forEach(attr => {
                if (attr.name === 'id' || attr.name.startsWith('hx-') || attr.name.startsWith('on') ||
                    (attr.name.startsWith('data-') && attr.name !== 'data-thread-refresh-preview')) el.removeAttribute(attr.name);
            });
        });
        Object.assign(preview.style, {position: 'fixed', top: bounds.top + 'px', left: bounds.left + 'px',
            width: bounds.width + 'px', height: bounds.height + 'px', boxSizing: 'border-box',
            margin: '0', zIndex: '10', pointerEvents: 'none', visibility: 'visible',
            overflowY: 'hidden', scrollbarGutter: 'auto', paddingTop: style.paddingTop,
            paddingBottom: style.paddingBottom, paddingLeft: style.paddingLeft,
            paddingRight: (parseFloat(style.paddingRight) + scrollbar) + 'px'});
        document.body.appendChild(preview);
        // The header fade belongs to the live transcript's parent, not its
        // children. Carry its painted geometry into the detached preview.
        const fadeStyle = getComputedStyle(messages.parentElement, '::after');
        let fadePreview = null;
        if (fadeStyle.content !== 'none' && fadeStyle.content !== 'normal') {
            const hostBounds = messages.parentElement.getBoundingClientRect();
            fadePreview = document.createElement('div');
            fadePreview.setAttribute('data-thread-refresh-fade', 'true');
            fadePreview.setAttribute('aria-hidden', 'true');
            Object.assign(fadePreview.style, {position: 'fixed', pointerEvents: 'none', zIndex: '11',
                top: (hostBounds.top + (parseFloat(fadeStyle.top) || 0)) + 'px',
                left: (hostBounds.left + (parseFloat(fadeStyle.left) || 0)) + 'px',
                width: fadeStyle.width, height: fadeStyle.height, background: fadeStyle.background});
            document.body.appendChild(fadePreview);
        }
        preview.scrollTop = messages.scrollTop;
        // The rail is outside the transcript. Hold its painted state too, so
        // the same-thread replacement does not expose its hydration gap.
        const nav = messages.parentElement.querySelector(':scope > [data-prompt-navigation]');
        const rail = nav?.querySelector('.ov-prompt-rail');
        let railPreview = null;
        if (nav?.checkVisibility({visibilityProperty: true}) && nav.dataset.rail === 'true' && rail) {
            const rect = rail.getBoundingClientRect();
            railPreview = nav.cloneNode(true);
            railPreview.setAttribute('data-thread-rail-preview', 'true');
            railPreview.removeAttribute('data-prompt-navigation');
            railPreview.setAttribute('aria-hidden', 'true');
            railPreview.inert = true;
            railPreview.querySelector('.ov-prompt-preview')?.remove();
            railPreview.querySelectorAll('[id], [aria-describedby]').forEach(node => {
                node.removeAttribute('id'); node.removeAttribute('aria-describedby');
            });
            Object.assign(railPreview.style, {position: 'fixed', top: rect.top + 'px', left: rect.left + 'px',
                bottom: 'auto', right: 'auto', width: rect.width + 'px', height: rect.height + 'px', zIndex: '25'});
            const frozenRail = railPreview.querySelector('.ov-prompt-rail');
            Object.assign(frozenRail.style, {top: '0', transform: 'none', pointerEvents: 'none'});
            document.body.appendChild(railPreview);
            frozenRail.scrollTop = rail.scrollTop;
        }
        let observer = null, timer = null, handoffFrame = null, replacementHost = null;
        let replacementTranscript = null;
        const handoffStyle = document.createElement('style');
        // Opacity keeps the live transcript measurable (including rail visibility
        // calculations) while ensuring only one copy of the text is painted.
        handoffStyle.textContent = '[data-thread-transcript-handoff] { opacity: 0 !important; } [data-thread-rail-handoff] > [data-prompt-navigation] { visibility: hidden; }';
        preview.appendChild(handoffStyle);
        messages.setAttribute('data-thread-transcript-handoff', '');
        const cleanup = () => {
            observer?.disconnect();
            clearTimeout(timer);
            preview.remove();
            fadePreview?.remove();
            messages.removeAttribute('data-thread-transcript-handoff');
            replacementTranscript?.removeAttribute('data-thread-transcript-handoff');
            railPreview?.remove();
            replacementHost?.removeAttribute('data-thread-rail-handoff');
            cancelAnimationFrame(handoffFrame);
            document.removeEventListener('htmx:afterSwap', swapped, true);
            if (clearRefreshPreview === cleanup) clearRefreshPreview = null;
        };
        const swapped = event => {
            if (event.detail.xhr !== xhr || event.detail.target?.id !== 'main-content') return;
            const next = event.detail.target.querySelector('[data-chat-transcript]');
            replacementTranscript = next;
            next?.setAttribute('data-thread-transcript-handoff', '');
            if (railPreview && next) {
                replacementHost = next.parentElement;
                replacementHost.setAttribute('data-thread-rail-handoff', '');
            }
            const ready = () => {
                if (!next?.isConnected) { cleanup(); return; }
                if (!next.hasAttribute('data-transcript-hydrating') && handoffFrame === null) {
                    // The rail schedules positioning after the hydration mutation.
                    // Let that frame finish before removing the visual handoff.
                    handoffFrame = requestAnimationFrame(() => {
                        handoffFrame = requestAnimationFrame(cleanup);
                    });
                }
            };
            if (next) {
                observer = new MutationObserver(ready);
                observer.observe(next, {attributes: true, attributeFilter: ['data-transcript-hydrating']});
            }
            ready();
        };
        clearRefreshPreview = cleanup;
        document.addEventListener('htmx:afterSwap', swapped, true);
        // A failed/cancelled hydration must never leave an overlay behind.
        timer = setTimeout(cleanup, 10000);
    }
    window.addEventListener('pagehide', () => clearRefreshPreview?.());
    window.addEventListener('resize', () => clearRefreshPreview?.());

    // Keep mounted controllers connected without exposing duplicate document IDs
    // to selectors, forms, shortcuts, or HTMX out-of-band swaps.
    const rendered = new Map();
    // A cache miss hides the outgoing page before the response can park it.
    // Keep its last visible measurements through redirects and superseded requests.
    const readingPositions = new WeakMap();
    function rememberPositions(main) {
        for (const node of main.querySelectorAll('[data-chat-transcript]')) {
            if (!node.clientHeight) continue;
            const top = node.scrollTop;
            readingPositions.set(node, {top, bottom:node.scrollHeight - node.clientHeight - top <= 2});
        }
    }
    function restorePositions(root) {
        for (const node of root.querySelectorAll('[data-chat-transcript]')) {
            const position = readingPositions.get(node);
            // A background tab stays hidden when the workspace returns. Keep its
            // position until the pane host has laid out that tab again.
            if (!position || !node.clientHeight) continue;
            node.scrollTop = position.bottom ? node.scrollHeight : position.top;
            readingPositions.delete(node);
        }
    }
    window.openVibelyThreadPositions = {remember:rememberPositions, restore:restorePositions};
    function park(main) {
        const host = document.createElement('div');
        host.hidden = true;
        const slot = document.createElement('div');
        slot.hidden = slot.inert = true;
        slot.dataset.retainedThread = '';
        slot.addEventListener('htmx:beforeRequest', event => event.preventDefault());
        host.attachShadow({mode:'closed'}).append(slot);
        rememberPositions(main);
        document.body.append(host);
        window.openVibelyThreadController?.detachWithin(main);
        slot.append(...main.childNodes);
        slot.querySelectorAll('[data-task-workspace-root]').forEach(root => root.dispatchEvent(new Event('task-pane-visibility')));
        return {
            restore() {
                main.append(...slot.childNodes);
                host.remove();
                main.querySelector('#chat-page-root, #shared-chat-root')?._resumeChat?.();
                restorePositions(main);
                if (!main.querySelector('#chat-page-root')) window._initThreadStreaming?.();
                main.querySelectorAll('[data-task-workspace-root]').forEach(root => root.dispatchEvent(new Event('task-pane-visibility')));
            },
            dispose() {
                // HTMX cleanup events need to bubble to document-level listeners.
                document.body.append(slot);
                host.remove();
                htmx.swap(slot, '', {swapStyle:'innerHTML', settleDelay:0});
                slot.remove();
            }
        };
    }
    window.parkThreadContent = park;
    function drop(id) {
        const page = rendered.get(id);
        rendered.delete(id);
        page?.dispose();
    }
    function trimRendered() {
        const cutoff = Date.now() - ttl;
        for (const [id, page] of rendered) {
            if (rendered.size <= maxEntries && page.time > cutoff) break;
            drop(id);
        }
    }
    // A shared empty draft belongs to a specific copy, never the unresolved
    // workspace URL. Fresh workspace visits must still follow the latest preference.
    function chatKey(main, destination) {
        const view = main.querySelector(':scope > #chat-page-root, :scope > #shared-chat-root');
        if (!view || (!destination && view.hasAttribute('data-chat-resolving'))) return null;
        const url = new URL('/chat', location.origin);
        url.searchParams.set('project_id', view.dataset.projectId);
        if (view.id === 'shared-chat-root') {
            const project = destination || view.querySelector('#shared-chat-project')?.value;
            if (!project) return null;
            url.searchParams.set('chat_project', project);
        }
        return key(url);
    }
    // The generic Chat URL has no owner until the destination check finishes.
    window.restoreEmptyChat = function(root, destination) {
        const main = root.parentElement;
        if (main?.id !== 'main-content') return false;
        const id = chatKey(main, destination);
        trimRendered();
        const page = rendered.get(id);
        if (!page) return false;
        const resolving = root.hasAttribute('data-chat-resolving');
        if (resolving && page.sharedForm?.dataset.destinationAttachmentsPending !== 'true') {
            // Reuse the owner of a restored upload so clearing it also clears the
            // form Back would restore. Otherwise wait for the conversation lookup.
            const session = root.querySelector('[name=attachment_session_id]')?.value;
            if (!session || page.sharedForm?.elements.attachment_session_id?.value !== session) return false;
        }
        rendered.delete(id);
        if (destination && !resolving) parkOutgoing(main);
        htmx.swap(main, '', {swapStyle:'innerHTML', settleDelay:0});
        page.restore();
        window.openVibelyRequestComposerFocus?.({root:main, reason:'history-restore', force:true});
        return true;
    };
    function parkOutgoing(main, saveHistory = false) {
        if (main.querySelector(':scope > [data-workspace-tab-host]')) {
            if (saveHistory) keepOutgoingHistory(main);
            window.parkWorkspaceTabs?.(main, park);
            return;
        }
        const chat = chatKey(main);
        const view = chat ? main.querySelector('#chat-page-root, #shared-chat-root') : main.querySelector('#task-thread-view');
        const id = chat || key(activeURL);
        if (!view || !id || (!chat && (window.openVibelyTaskTabs?.ownsPane?.(view.dataset.taskId) || new URL(id, location.href).pathname !== '/tasks/' + encodeURIComponent(view.dataset.taskId))) ||
            invalidatedViews.has(view) || view.closest('#settings-retained-workspace') ||
            main.querySelector('[data-transcript-hydrating], [data-prompt-history], dialog[open], [aria-busy=true].chat-input-container')) return;
        if (view.id === 'chat-page-root') {
            window.saveChatTranscriptScrollState?.('chat-scroll-' + view.dataset.projectId, view.querySelector('#chat-messages'), window._chatPageTracker);
            window.saveChatDraftState?.(view);
        } else if (chat) save(main);
        if (saveHistory) keepOutgoingHistory(main);
        drop(id);
        const project = view.querySelector('#shared-chat-project')?.value || view.dataset.projectId;
        const threadKey = cache?.threadKey(project, chat ? 'chat' : view.dataset.taskId) || id;
        const sharedForm = view.querySelector('#shared-chat-form');
        const chatPicker = view.querySelector('#chat-form-project-select');
        rendered.set(id, {...park(main), sharedForm, chatPicker, threadKey, time:Date.now()});
        trimRendered();
    }
    setInterval(trimRendered, 60000);
    // Standalone project URLs still render full pages. Never restore a second
    // editor for a task that has entered the shared pane host.
    window.releaseStandaloneThread = taskID => {
        const path = '/tasks/' + encodeURIComponent(taskID);
        for (const id of rendered.keys()) if (new URL(id, location.href).pathname === path) drop(id);
    };
    window.clearRenderedThreads = () => {
        rendered.forEach((_, id) => drop(id));
        window.openVibelyTaskTabs?.clearInactive?.();
    };
    // A parked form may finish a move after history captured its pending upload.
    // A completed move changes the owner even if the user later removes the file.
    function handoffKey(group, source) {
        return (window.openVibelyWorkspacePrefix || '') + 'chat-handoff-' + JSON.stringify([group, source]);
    }
    window.rememberChatHandoff = function(form, source, project, sessionID) {
        const group = form.closest('#shared-chat-root')?.dataset.projectId;
        const slot = form.closest('[data-retained-thread]');
        if (!group || !source || !sessionID || !slot) return;
        try { sessionStorage.setItem(handoffKey(group, source), JSON.stringify({project, sessionID})); } catch (_) { return; }
        if (source !== project) {
            const id = chatKey(slot, source);
            entries.delete(id);
            drop(id);
        }
    };
    function takeChatHandoff(target) {
        const source = target.searchParams.get('chat_project');
        if (!source) return;
        const key = handoffKey(target.searchParams.get('project_id'), source);
        try {
            const move = JSON.parse(sessionStorage.getItem(key));
            if (!move) return;
            sessionStorage.removeItem(key);
            const prefix = (window.openVibelyWorkspacePrefix || '') + 'openvibely-chat-attachments-';
            if (source !== move.project && (sessionStorage.getItem(prefix + source) ||
                window.ovThreadDrafts?.read(window.ovThreadDrafts.chat(source)))) return source;
            if (source !== move.project) return move.project;
            const saved = JSON.parse(sessionStorage.getItem(prefix + move.project));
            if (saved?.sessionID === move.sessionID) return move.project;
        } catch (_) {}
    }
    // HTMX has saved the outgoing history entry by this point. Prefer its
    // live counterpart even if the session-storage copy has been evicted.
    function restoreChatHistory(event) {
        const {historyElt:main, path} = event.detail;
        if (event.defaultPrevented || main?.id !== 'main-content') return;
        const id = key(path);
        const target = new URL(path, location.href);
        const chat = id && target.pathname === '/chat';
        if (chat) { forgetExpired(); trimRendered(); }
        const owner = chat && takeChatHandoff(target);
        if (owner) target.searchParams.set('chat_project', owner);
        const pageID = owner ? key(target) : id;
        const page = chat && rendered.get(pageID);
        if (owner && !page) {
            // Rebuild from the saved draft, never from the in-flight HTML snapshot.
            event.preventDefault();
            entries.delete(id);
            const next = target.pathname + target.search + location.hash;
            window.openVibelyNavigate(next, next, undefined, undefined, {replaceHistory:true})
                .catch(error => { if (error.name !== 'AbortError') window.showToast?.('Could not restore Chat.', 'error'); });
            return;
        }
        const entry = chat && (target.searchParams.has('chat_project') || event.type === 'htmx:historyCacheMiss') && entries.get(pageID);
        if (!page && !entry) {
            if (event.type !== 'htmx:historyCacheMiss' && chatKey(main)) parkOutgoing(main);
            return;
        }
        event.preventDefault();
        if (page) rendered.delete(pageID);
        if (chatKey(main) || main.querySelector(':scope > [data-workspace-tab-host]')) parkOutgoing(main);
        restoringEntry = entry || page;
        try {
            htmx.swap(main, page ? '' : entry.html, {swapStyle:'innerHTML', settleDelay:0});
            page?.restore();
        } finally { restoringEntry = null; }
        // A transfer can change the draft owner while the live form is parked.
        // Update only the entry being restored, preserving Forward navigation.
        const restored = page && target.searchParams.has('chat_project') && chatKey(main);
        if (restored && restored !== id) {
            history.replaceState(history.state, '', restored + location.hash);
            event.detail.path = restored;
        }
        try { sessionStorage.setItem('htmx-current-path-for-history', event.detail.path); } catch (_) {}
        htmx.trigger(document.body, 'htmx:historyRestore', event.detail);
    }
    document.addEventListener('htmx:historyCacheHit', restoreChatHistory);
    document.addEventListener('htmx:historyCacheMiss', restoreChatHistory);
    document.addEventListener('htmx:historyCacheMissLoad', event => {
        const main = event.detail.historyElt;
        if (main?.id === 'main-content' && chatKey(main)) parkOutgoing(main);
    });
    document.addEventListener('htmx:historyRestore', () => drop(key(location.href)));
    // Scope by task path so project, aggregate, pane and origin URLs all
    // expire together. Keep the mounted editor and its upload session intact.
    function expireTaskPages(task, project) {
        if (!task) return;
        const path = '/tasks/' + encodeURIComponent(task);
        const owner = project && cache?.threadKey(project, task);
        for (const id of new Set([...rendered.keys(), ...entries.keys()])) {
            if (new URL(id, location.href).pathname !== path) continue;
            const saved = entries.get(id) || rendered.get(id);
            if (owner && saved?.threadKey && owner !== saved.threadKey) continue;
            drop(id);
            entries.delete(id);
        }
        const view = document.getElementById('task-thread-view');
        if (view?.dataset.taskId === task && (!project || view.dataset.projectId === project)) {
            invalidatedViews.add(view);
            view.setAttribute('hx-history', 'false');
        }
        if (pending?.cached && (!owner || pending.threadKey === owner) && new URL(pending.url, location.href).pathname === path) pending.superseded = true;
    }
    document.addEventListener('workspace-task-removed', event => expireTaskPages(event.detail?.task_id));
    window.addEventListener('sse-task-event', event => {
        const data = event.detail;
        if (data?.type === 'task_board_updated' || data?.type === 'task_deleted') expireTaskPages(data.task_id, data.project_id);
    });

    window.openVibelyDisplayedURL = function () {
        if (pending?.cached) return new URL(activeURL, location.href).href;
        return document.querySelector('#main-content > [data-page-load-error]')?.dataset.pageLoadError || location.href;
    };
    window.updateCachedThreadNavigationURL = function (url) {
        if (!pending?.cached) return false;
        const next = new URL(url, location.href);
        if (next.origin !== location.origin || next.pathname !== new URL(pending.url, location.href).pathname) return false;
        activeURL = next.pathname + next.search;
        pending.url = activeURL;
        // Workspace scripts read the displayed URL when the refreshed page mounts.
        // Keep the latest tab without fencing out fresh conversation state; only
        // server writes supersede that state.
        if (pending.source) pending.source.setAttribute('hx-push-url', activeURL);
        return true;
    };
    function restoreSource(request) {
        if (!request?.source) return;
        if (request.pushURL === null) request.source.removeAttribute('hx-push-url');
        else request.source.setAttribute('hx-push-url', request.pushURL);
    }

    function key(url) {
        if (window.openVibelyWorkspaceURL) url = window.openVibelyWorkspaceURL(url);
        const parsed = new URL(url, location.href);
        if (parsed.origin !== location.origin || parsed.pathname === '/tasks/archive') return null;
        if (parsed.pathname !== '/chat' && !/^\/tasks\/[^/]+$/.test(parsed.pathname)) return null;
        // Unscoped Chat URLs resolve through server-side current-project state.
        if (parsed.pathname === '/chat' && !parsed.searchParams.get('project_id')) return null;
        parsed.searchParams.sort();
        return parsed.pathname + parsed.search;
    }
    function transcript(root) {
        return root.querySelector('#task-thread-view, #chat-page-root');
    }
    function forgetExpired() {
        if (cache) { cache.sweep(); return; }
        let bytes = 0;
        entries.forEach(function (entry, id) {
            if (Date.now() - entry.time > ttl) entries.delete(id);
            else bytes += entry.bytes;
        });
        while (entries.size > maxEntries || bytes > maxBytes) {
            const id = entries.keys().next().value;
            bytes -= entries.get(id).bytes;
            entries.delete(id);
        }
    }
    function executionKey(pair) {
        const root = pair.closest('[data-thread-project-id], [data-project-id]');
        const project = root?.dataset.threadProjectId || root?.dataset.projectId || document.getElementById('project-selector')?.value;
        return project && pair.dataset.execId ? cache?.runKey(project, pair.dataset.execId) : null;
    }
    window.findCachedChatVirtualData = function (key, source, owner, offset = 0) {
        const pair = owner?.closest('[data-execution-pair]');
        const runKey = pair && executionKey(pair);
        if (cache && owner && !runKey) return null;
        for (const entry of entries.values()) {
            if (!cache && Date.now() - entry.time > ttl) continue;
            const data = entry.virtual?.find(data => data.key === key &&
                (!owner || (data.runKey === runKey && data.revision === pair?.dataset.executionRevision &&
                    data.status === pair?.dataset.execStatus && (data.offset || 0) === offset)) &&
                (data.source === source || data.normalized === source));
            if (data) return data;
        }
        return null;
    };
    // Called by the cached shell before its normal thread initialization scripts.
    // Restore strings directly into DOM properties/attributes, never through HTML.
    window.restoreCachedThreadSources = function (root) {
        if (!restoringEntry) return;
        root.querySelectorAll('[data-cached-thread-source]').forEach(node => {
            const source = restoringEntry.sources[Number(node.getAttribute('data-cached-thread-source'))];
            if (!source) return;
            if (source.kind === 'text') node.textContent = source.text;
            else {
                node.setAttribute('data-raw-content', source.text);
                if (node.hasAttribute('data-initial-byte-length')) node.setAttribute('data-initial-byte-length', String(source.byteLength ?? new TextEncoder().encode(source.text).length));
            }
            node.removeAttribute('data-cached-thread-source');
        });
        root.querySelector('[data-cached-thread-bootstrap]')?.remove();
    };
    // Workspace tabs already retain live panes while their host is mounted.
    // Only bridge the boundary where a project page replaces that host. Never
    // replay pane HTML, controllers, or subscriptions from the page cache.
    window.leaveProjectThreadForWorkspace = function (main) {
        clearRefreshPreview?.();
        if (!pending && !historySnapshot) activeURL = location.pathname + location.search;
        const view = main.querySelector('#task-thread-view');
        if (chatKey(main) || (view && new URL(activeURL, location.href).pathname === '/tasks/' + encodeURIComponent(view.dataset.taskId))) {
            if (transcript(main)) save(main);
            parkOutgoing(main);
        }
        restoreSource(pending);
        pending = null;
        releaseHistorySnapshot();
    };
    function save(main) {
        const shared = main.querySelector(':scope > #shared-chat-root');
        const id = shared ? chatKey(main) : key(activeURL);
        const thread = shared || transcript(main);
        if (!id || !thread || invalidatedViews.has(thread)) return;
        if (thread.querySelector('[data-prompt-history]')) { entries.delete(id); return; }
        // A half-rendered shell has no usable viewport. Keep the last complete
        // snapshot when another navigation interrupts restoration.
        if (entries.has(id) && thread.querySelector('[data-chat-transcript][data-transcript-hydrating]')) return;
        // Attachment selections and unresolved input controls have independent
        // lifetimes. Let their normal server/draft restoration handle navigation.
        if (Array.from(main.querySelectorAll('input[type="file"]')).some(input => input.files?.length)) return;
        if (Array.from(main.querySelectorAll('input[name="attachment_session_id"]')).some(input => input.value)) return;
        window.initChatOutputWindows?.(main);
        const outputSeeds = new Map();
        main.querySelectorAll('[data-execution-pair]').forEach(pair => {
            const seed = pair.querySelector('.chat-stream-content')?._outputWindowSeed;
            if (seed) outputSeeds.set(pair.dataset.execId, seed);
        });
        const clone = main.cloneNode(true);
        clone.querySelectorAll('[data-execution-pair]').forEach(pair => {
            const seed = outputSeeds.get(pair.dataset.execId);
            const node = pair.querySelector('.chat-stream-content');
            if (!seed || !node) return;
            node.setAttribute('data-raw-content', seed.text);
            node.setAttribute('data-raw-revision', seed.revision);
            node.dataset.outputWindow = seed.cursor;
            if (seed.offset != null) node.setAttribute('data-initial-byte-length', String(seed.offset));
            if (seed.context != null) node.dataset.outputContext = seed.context;
            // The retained seed predates any live bytes received since opening.
            // Restore its matching absolute cursor, not the current view's cursor.
            if (seed.offset == null && Number.isSafeInteger(seed.byteLength) && seed.byteLength >= 0) {
                node.setAttribute('data-initial-byte-length', String(seed.byteLength));
            }
            if (seed.contextOffsets != null) node.dataset.outputContextOffsets = seed.contextOffsets;
        });
        // A cached composer is a new DOM instance and needs its own focus attempt.
        clone.querySelectorAll('[data-composer-focus-initialized]').forEach(input => {
            input.removeAttribute('data-composer-focus-initialized');
        });
        clone.querySelectorAll('[data-chat-transcript]').forEach(messages => {
            // Older pages belong to the current reading session, not the shared
            // navigation cache. Rebuild the paging cursor for the retained window.
            const pairs = Array.from(messages.querySelectorAll(':scope > [data-execution-pair]'));
            const first = pairs.findIndex(pair => pair.dataset.execId === messages.dataset.outputCacheFirst);
            // A byte-bounded initial view can have fewer than five executions.
            // Browsing older turns must not expand the cached initial window.
            const count = first >= 0 ? Math.min(5, pairs.length - first) : 5;
            messages.setAttribute('data-window-limit', String(count));
            if (window.pruneChatExecutionWindow) window.pruneChatExecutionWindow(messages);
            delete messages.dataset.earlierLoaderBound;
            messages.dataset.earlierRequestLoading = 'false';
            messages.dataset.earlierAnchorRestoring = 'false';
            messages.dataset.earlierGestureLocked = 'false';
            messages.querySelectorAll('[data-earlier-loader]').forEach(loader => {
                loader.dataset.loading = 'false';
                loader.querySelector('[data-earlier-loader-idle]')?.classList.remove('hidden');
                loader.querySelector('[data-earlier-loader-busy]')?.classList.add('hidden');
            });
        });
        if (window.cloneVirtualChatRows) window.cloneVirtualChatRows(main, clone);
        clone.querySelectorAll('.htmx-request').forEach(el => el.classList.remove('htmx-request'));
        clone.querySelectorAll('[data-disabled-by-htmx]').forEach(el => {
            el.removeAttribute('disabled');
            el.removeAttribute('data-disabled-by-htmx');
        });
        // Never replay stale preserve instructions across two different threads.
        clone.querySelectorAll('[hx-preserve]').forEach(el => el.removeAttribute('hx-preserve'));
        const retained = new Set(Array.from(clone.querySelectorAll('[data-execution-pair]'), pair => pair.getAttribute('data-exec-id')));
        const virtual = Array.from(main.querySelectorAll('[data-execution-pair]'))
            .filter(pair => retained.has(pair.getAttribute('data-exec-id')))
            .flatMap(pair => {
                const seed = outputSeeds.get(pair.dataset.execId);
                const parsed = window.captureChatVirtualData?.(pair) || [];
                const runKey = executionKey(pair);
                return parsed.filter(data => !seed || data.source === seed.text).map(data => ({
                    ...data, runKey, revision: pair.dataset.executionRevision, status: pair.dataset.execStatus
                }));
            });
        const sources = [];
        clone.querySelectorAll('[data-execution-pair] [data-raw-content], [data-execution-pair] .chat-bubble-user-msg .whitespace-pre-wrap').forEach(node => {
            // A live response can contain raw-content attributes on its stable
            // sections. The outer source already owns the complete response.
            if (!clone.contains(node) || node.parentElement.closest('[data-raw-content]')) return;
            const kind = node.hasAttribute('data-raw-content') ? 'output' : 'text';
            const liveKey = node.getAttribute('data-live-snapshot-key');
            const live = liveKey && cache?.source(liveKey);
            if (kind === 'output' && live) {
                // Discovery may still be replaying older bytes behind this HTTP
                // seed. Never replace the saved view with that shorter prefix.
                let seed = node.getAttribute('data-raw-content');
                const seedOffset = Number(node.getAttribute('data-initial-byte-length')) || new TextEncoder().encode(seed).length;
                function caughtUp() {
                    if (live.offset >= seedOffset || live.terminal) seed = null;
                    return seed === null;
                }
                sources.push({kind, liveKey,
                    get text() { return caughtUp() ? live.output : seed; },
                    get byteLength() { return caughtUp() ? live.offset : seedOffset; }});
            } else {
                // Keep the rendered buttons and any enclosing quote markup in the cached shell.
                if (kind === 'text' && node.querySelector('[data-task-mention],[data-user-mention]')) return;
                const source = {kind, text: kind === 'output' ? node.getAttribute('data-raw-content') : node.textContent};
                if (kind === 'output' && node.hasAttribute('data-initial-byte-length')) {
                    const offset = Number(node.getAttribute('data-initial-byte-length'));
                    if (Number.isSafeInteger(offset) && offset >= 0) source.byteLength = offset;
                }
                sources.push(source);
            }
            node.replaceChildren();
            node.removeAttribute('data-raw-content');
            node.removeAttribute('data-rendered-revision');
            node.removeAttribute('data-chat-virtual-owner');
            node.setAttribute('data-cached-thread-source', String(sources.length - 1));
        });
        if (sources.length) {
            // This shell no longer contains rendered messages. Reveal it only
            // after the visible rows and scroll position are ready, just like a
            // cold transcript; otherwise readers see its height grow in stages.
            clone.querySelectorAll('[data-chat-transcript]').forEach(messages => {
                messages.setAttribute('data-transcript-hydrating', 'true');
            });
            const bootstrap = document.createElement('script');
            bootstrap.setAttribute('data-cached-thread-bootstrap', '');
            bootstrap.textContent = 'window.restoreCachedThreadSources(document.currentScript.parentElement);';
            transcript(clone).prepend(bootstrap);
        }
        const html = clone.innerHTML;
        // Count each distinct retained string once. Sources and parsed models can
        // share strings in the data cache.
        const strings = new Set([html]);
        sources.forEach(source => strings.add(source.text));
        let overhead = sources.length * 128;
        virtual.forEach(data => {
            strings.add(data.source); strings.add(data.normalized);
            data.models.forEach(model => model.segments.forEach(seg => {
                strings.add(seg.content || ''); strings.add(seg.resultOutput || ''); strings.add(seg.secondary || '');
                overhead += 128;
            }));
        });
        let bytes = overhead;
        strings.forEach(text => { bytes += text.length * 2; });
        entries.delete(id);
        const project = shared?.querySelector('#shared-chat-project')?.value || thread.getAttribute('data-project-id') || main.querySelector('[data-project-id]')?.getAttribute('data-project-id') || document.getElementById('project-selector')?.value || '';
        const task = shared || thread.id === 'chat-page-root' ? 'chat' : thread.getAttribute('data-task-id');
        if (cache || bytes <= maxBytes) entries.set(id, { html: html, sources: sources, virtual: virtual, bytes: bytes, time: Date.now(),
            threadKey: cache && task ? cache.threadKey(project, task) : id, executionIDs: Array.from(retained),
            runKeys: sources.filter(source => source.liveKey).map(source => source.liveKey) });
        forgetExpired();
    }
    // The earlier-messages loader records its idle/busy state on the live node.
    function withoutRuntimeState(node) {
        if (!node.matches('[data-earlier-loader]') || !node.hasAttribute('data-loading')) return node.outerHTML;
        const clone = node.cloneNode(true);
        clone.removeAttribute('data-loading');
        return clone.outerHTML;
    }
    function releaseHistorySnapshot() {
        if (historySnapshot) historySnapshot.remove();
        historySnapshot = null;
        document.getElementById('main-content')?.setAttribute('hx-history-elt', '');
    }
    function keepOutgoingHistory(main) {
        if (historySnapshot) return;
        // A cached preview is displayed before HTMX receives the response. Keep
        // the outgoing page in an inert template so HTMX saves the correct page
        // under the old URL when it commits history. Template IDs/scripts are inert.
        historySnapshot = document.createElement('template');
        historySnapshot.setAttribute('hx-history-elt', '');
        if (main.matches('[hx-history="false" i], [data-hx-history="false" i]') ||
            main.querySelector('[hx-history="false" i], [data-hx-history="false" i]')) {
            historySnapshot.setAttribute('hx-history', 'false');
        }
        const clone = main.cloneNode(true);
        if (window.cloneVirtualChatRows) window.cloneVirtualChatRows(main, clone);
        historySnapshot.innerHTML = clone.innerHTML;
        main.removeAttribute('hx-history-elt');
        main.before(historySnapshot);
    }
    function noReplacement(detail) {
        // HTMX must still commit the navigation URL, even when the refreshed
        // transcript is unchanged or a local send superseded this response.
        const target = document.createElement('div');
        document.body.appendChild(target);
        detail.target = target;
        detail.swapOverride = 'none';
        // swap:none still processes hx-preserve and out-of-band elements. Drop
        // the stale markup too, or HTMX can detach live execution rows while
        // preparing a response that will never be inserted.
        detail.serverResponse = '';
        detail.shouldSwap = true;
        setTimeout(() => target.remove(), 0);
    }
    // The sidebar links to the workspace, while live conversations belong to
    // individual copies. Resolve a warm link before HTMX chooses its request URL.
    document.addEventListener('htmx:configRequest', ({detail}) => {
        if (detail.verb !== 'get' || detail.elt?.dataset.navBase !== '/chat' || detail.target?.id !== 'main-content') return;
        const url = new URL(detail.path, location.href);
        const scope = url.searchParams.get('project_id');
        const copies = window.openVibelySharedProjects?.[scope];
        if (!copies || url.searchParams.has('chat_project')) return;
        let selected;
        try { selected = localStorage.getItem('ov.composer.destination.' + scope); } catch (_) { return; }
        trimRendered();
        for (const copy of copies) {
            url.searchParams.set('project_id', copy);
            const picker = rendered.get(key(url))?.chatPicker;
            if (!picker || picker.dataset.destinationScope !== scope || (selected || picker.dataset.defaultDestination) !== copy) continue;
            if (picker.form.dataset.destinationOffline === 'true') return;
            detail.path = url.pathname + url.search;
            return;
        }
    });
    window.showCachedThreadNavigation = function (detail) {
        if (detail.requestConfig?.verb !== 'get') return;
        const main = detail.target;
        if (!pending && !historySnapshot) activeURL = location.pathname + location.search;
        const url = detail.pathInfo?.finalRequestPath || detail.requestConfig.path;
        const id = key(url);
        // Settings already revealed the live thread. Reconcile it like a cache hit
        // without saving or mounting another copy of the conversation.
        if (detail.elt?.dataset?.refreshVisibleThread) {
            const view = transcript(main);
            const threadKey = view?.dataset.taskId && cache?.threadKey(view.dataset.projectId, view.dataset.taskId);
            pending = {xhr: detail.xhr, url, threadKey, cached: true, source: detail.elt, pushURL: detail.elt.getAttribute('hx-push-url')};
            activeURL = url;
            if (view?.id === 'task-thread-view') detail.xhr.setRequestHeader('X-OpenVibely-Thread-Refresh', 'true');
            return true;
        }
        if (!main.querySelector(':scope > [data-workspace-tab-host], :scope > #shared-chat-root')) save(main);
        forgetExpired();
        trimRendered();
        const entry = id && entries.get(id);
        const page = rendered.get(id);
        pending = { xhr: detail.xhr, url, threadKey: page?.threadKey || entry?.threadKey, cached: false, source: detail.elt, pushURL: detail.elt?.getAttribute('hx-push-url') ?? null };
        if (detail.elt?.dataset?.settingsReturn || (!entry && !page) || key(activeURL) === id) {
            rememberPositions(main);
            return;
        }
        // Non-thread tabs return a lazy shell; ask for the embedded transcript so
        // the refresh never replaces the preview with a loading placeholder.
        if (new URL(url, location.href).pathname.startsWith('/tasks/')) {
            detail.xhr.setRequestHeader('X-OpenVibely-Thread-Refresh', 'true');
        }
        keepOutgoingHistory(main);
        const swap = {...detail, serverResponse: entry?.html || '', shouldSwap: true, _ovCachedPreview: true};
        if (page) rendered.delete(id);
        parkOutgoing(main);
        if (!htmx.trigger(main, 'htmx:beforeSwap', swap) || !swap.shouldSwap) {
            page?.dispose();
            return;
        }
        pending.cached = true;
        activeURL = url;
        if (entry) {
            entries.delete(id);
            entries.set(id, entry);
        }
        restoringEntry = entry || page;
        try {
            if (page) {
                if (main.childNodes.length) htmx.swap(main, '', {swapStyle:'innerHTML', settleDelay:0});
                page.restore();
                const workspace = main.querySelector('[data-task-workspace-root]');
                if (workspace) window.openVibelyTaskWorkspaces?.activate(workspace);
                // An existing transcript has already been positioned. Skip fresh-open pinning.
                swap._ovThreadRefresh = true;
                htmx.trigger(main, 'htmx:afterSwap', swap);
                const chat = main.querySelector('#chat-page-root');
                const editor = chat?.querySelector('#chat-form [name=message]');
                if (editor) {
                    // A fast refresh can cancel this request and preserve the editor.
                    // Let afterSettle retry until focus or a user action consumes it.
                    delete editor.dataset.composerFocusInitialized;
                    window.openVibelyRequestComposerFocus?.({
                        root: chat, reason: 'cached-chat',
                        trigger: document.activeElement?.closest('[data-nav-base="/chat"]')
                    });
                } else {
                    main.querySelector('#task-thread-form [name=message]')?.focus({preventScroll:true});
                }
            } else {
                htmx.swap(main, entry.html, {swapStyle:'innerHTML', settleDelay:0}, {eventInfo:swap});
            }
        } finally { restoringEntry = null; }
        return true;
    };

    document.addEventListener('htmx:beforeSend', function (event) {
        const detail = event.detail;
        const verb = detail.requestConfig?.verb;
        const target = detail.target;
        const threadKey = sendThreads.get(detail.xhr);
        if (threadKey) {
            // A form removed before the XHR finishes has no connected ancestor
            // for HTMX to notify. Catch that completion on the source itself.
            const source = detail.elt;
            // Even a detached target can apply out-of-band composer buttons
            // to the next thread. Keep the XHR result but skip that swap.
            function guardSwap(response) {
                if (response.detail.xhr === detail.xhr && (!target.isConnected || target.closest('[data-retained-thread]'))) response.detail.shouldSwap = false;
            }
            function sent(response) {
                if (response.detail.xhr !== detail.xhr) return;
                target.removeEventListener('htmx:beforeSwap', guardSwap, true);
                source.removeEventListener('htmx:afterRequest', sent, true);
                if (!source.isConnected) invalidatePages(threadKey);
            }
            target.addEventListener('htmx:beforeSwap', guardSwap, true);
            source.addEventListener('htmx:afterRequest', sent, true);
        }
        const owner = target?.closest(':is(#task-detail-content,[id^=task-detail-content--]), #chat-page-root');
        if (verb === 'get' && owner) {
            // A late fragment/poll can outlive its view. Even a swap into a
            // detached target processes hx-preserve against the live document,
            // stealing matching executions from a subsequently reopened thread.
            // Fence by DOM ownership, not task ID: reopening the same task is a
            // different view. Listen on the source so detached sources work too.
            const source = detail.elt;
            const xhr = detail.xhr;
            const discardDetachedResponse = response => {
                if (response.detail.xhr === xhr &&
                    (!owner.isConnected || owner.closest('[data-retained-thread]') || !target.isConnected || !owner.contains(target))) {
                    response.preventDefault();
                }
            };
            const cleanup = response => {
                if (response.detail.xhr !== xhr) return;
                source.removeEventListener('htmx:beforeOnLoad', discardDetachedResponse);
                source.removeEventListener('htmx:afterRequest', cleanup);
            };
            source.addEventListener('htmx:beforeOnLoad', discardDetachedResponse);
            source.addEventListener('htmx:afterRequest', cleanup);
        }
    }, true);
    // Only a task follow-up has known single-thread scope. Never infer scope
    // from the current URL or project picker: the user can navigate mid-send.
    function followupThread(detail) {
        if (!cache || !detail.xhr || detail.requestConfig.verb !== 'post') return null;
        const path = detail.pathInfo?.finalRequestPath || detail.requestConfig.path;
        const view = detail.elt?.closest?.('#task-thread-view, [data-task-thread-view]');
        if (!path || !view?.dataset.taskId || !view.dataset.projectId) return null;
        try {
            const url = new URL(path, location.href);
            const task = url.pathname.match(/^\/tasks\/([^/]+)\/thread$/);
            const projects = url.searchParams.getAll('project_id');
            if (url.origin !== location.origin || !task || decodeURIComponent(task[1]) !== view.dataset.taskId ||
                projects.length > 1 || (projects.length && projects[0] !== view.dataset.projectId)) return null;
        } catch (_) { return null; }
        // Leaving before the response would otherwise save the pre-send DOM
        // right back into pages and HTMX history. A fresh view can be saved.
        invalidatedViews.add(view);
        view.setAttribute('hx-history', 'false');
        return cache.threadKey(view.dataset.projectId, view.dataset.taskId);
    }
    window.releaseChatThread = project => invalidatePages(cache.threadKey(project, 'chat'));
    function invalidatePages(threadKey) {
        rendered.forEach((page, id) => { if (!threadKey || page.threadKey === threadKey) drop(id); });
        if (!threadKey) entries.clear();
        else entries.forEach((page, id) => {
            if (page.threadKey === threadKey) entries.delete(id);
        });
        // Only the outstanding refresh can race this write. Keep its original
        // identity even if the displayed tab changes or its entry was evicted.
        if (pending?.cached && (!threadKey || pending.threadKey === threadKey)) pending.superseded = true;
    }
    document.addEventListener('htmx:beforeRequest', function (event) {
        const detail = event.detail;
        const verb = detail.requestConfig?.verb;
        if (verb && verb !== 'get') {
            const threadKey = followupThread(detail);
            if (threadKey) sendThreads.set(detail.xhr, threadKey);
            invalidatePages(threadKey);
        }
    }, true);
    function preserveComposers(detail, next, root) {
        // Keep the live draft, attachment controls and their handlers. Queue and
        // active-turn controls belong to the server and must still be refreshed.
        const composers = [];
        composerRefreshes.set(detail.xhr, composers);
        next.content.querySelectorAll('form[id][data-attachment-state-key], #chat-form, #task-thread-form').forEach(form => {
            const id = form.id;
            const live = document.getElementById(id);
            if (form.dataset.attachmentStateKey === '') return;
            if (!live || !root.contains(live) || live.dataset.attachmentStateKey !== form.dataset.attachmentStateKey ||
                live.getAttribute('hx-post') !== form.getAttribute('hx-post')) return;
            form.setAttribute('hx-preserve', 'true');
            // Preserve the composer as one subtree. Preserving a child as well
            // makes HTMX pull it out of the retained form and lose its slot.
            form.querySelectorAll('[hx-preserve], [data-hx-preserve]').forEach(el => {
                el.removeAttribute('hx-preserve');
                el.removeAttribute('data-hx-preserve');
            });
            const focusedEditor = live.querySelector('ov-editor[name=message]:focus');
            const selection = window.getSelection();
            const range = selection?.rangeCount ? selection.getRangeAt(0) : null;
            composers.push({
                form: live,
                focusedEditor,
                selection: focusedEditor ? [focusedEditor.selectionStart, focusedEditor.selectionEnd,
                    !!range && !selection.isCollapsed && selection.focusNode === range.startContainer &&
                    selection.focusOffset === range.startOffset] : null,
                regions: ['pending-thread-inputs', id + '-primary-action'].map(regionID => ({
                    id: regionID, html: form.querySelector('#' + regionID)?.outerHTML
                })),
                turn: form.querySelector('input[name="expected_turn_id"]')?.cloneNode(true)
            });
        });
    }
    // Park before the outgoing page's bubbling beforeSwap handlers tear down
    // its controllers. Settings owns a separate retained workspace.
    document.addEventListener('htmx:beforeSwap', event => {
        const detail = event.detail;
        if (detail.xhr?._ovResolvingChat && detail.shouldSwap && !event.defaultPrevented && chatKey(detail.target)) {
            parkOutgoing(detail.target, true);
            return;
        }
        if (!pending || pending.cached || pending.xhr !== detail.xhr || detail._ovCachedPreview ||
            detail.target?.id !== 'main-content' || !detail.shouldSwap || detail.xhr.status !== 200 ||
            event.defaultPrevented ||
            // Workspace URLs and the task list both have no thread cache key.
            (key(activeURL) === key(pending.url) && !detail.target.querySelector(':scope > [data-workspace-tab-host]')) ||
            window.isSettingsWorkspaceURL?.(detail.xhr.responseURL || pending.url)) return;
        parkOutgoing(detail.target, true);
    }, true);
    document.addEventListener('htmx:beforeSwap', function (event) {
        const detail = event.detail;
        if (detail.target?.matches?.('#main-content, :is(#thread-content,[id^=thread-content--]), #task-thread-view, #chat-page-root, [data-chat-transcript]')) {
            clearRefreshPreview?.();
        }
        if (detail._ovCachedPreview || detail.target?.id !== 'main-content') return;
        if (!pending || pending.xhr !== detail.xhr) return;
        if (pending.source?.dataset?.settingsReturn && detail.shouldSwap && detail.xhr.status === 200) {
            const retained = detail.target.querySelector('#settings-retained-workspace');
            if (!retained?.querySelector('form[data-attachment-state-key], [data-execution-pair]')) return;
            const next = document.createElement('template');
            next.innerHTML = detail.serverResponse;
            // Completed rows can have changed while the page was hidden.
            next.content.querySelectorAll('[data-execution-pair][hx-preserve]').forEach(row => row.removeAttribute('hx-preserve'));
            preserveComposers(detail, next, retained);
            detail.serverResponse = next.innerHTML;
            return;
        }
        if (!pending.cached) return;
        if (detail.xhr.status < 200 || detail.xhr.status >= 300) {
            entries.delete(key(pending.url));
            if (detail._ovPageLoadError || detail.xhr._ovOwnsRecovery) return;
            // A deleted/inaccessible thread must not stay visible from cache.
            detail.shouldSwap = true;
            detail.serverResponse = '<p role="alert">This thread could not be refreshed. Please reload or choose another thread.</p>';
            return;
        }
        if (pending.superseded) {
            noReplacement(detail);
            return;
        }
        const next = document.createElement('template');
        next.innerHTML = detail.serverResponse;
        const currentRoot = transcript(detail.target);
        const nextRoot = transcript(next.content);
        if (!currentRoot || !nextRoot || currentRoot.id !== nextRoot.id) return;
        const scope = currentRoot.id === 'task-thread-view' ? 'data-task-id' : 'data-project-id';
        if (currentRoot.getAttribute(scope) !== nextRoot.getAttribute(scope)) return;
        // Live question events can supersede this snapshot without an HTMX
        // write. Keep the current Chat state, but finish the navigation just as
        // we do for a local write; cancelling the swap would strand the old URL.
        if (currentRoot.id === 'chat-page-root' && typeof detail.xhr._chatInputRevision === 'number' &&
            detail.xhr._chatInputRevision !== (window._chatInputRevision || 0)) {
            noReplacement(detail);
            return;
        }
        detail._ovThreadRefresh = true;
        // Preserve unchanged execution DOM during an authoritative full-page swap.
        const pairs = new Map(Array.from(currentRoot.querySelectorAll('[data-exec-id][data-execution-revision]'), el => [el.id, el]));
        nextRoot.querySelectorAll('[data-exec-id][data-execution-revision]').forEach(el => {
            // Full thread markup marks terminal pairs preserved by default.
            // A cached pair can be older, so preserve only after comparing it.
            el.removeAttribute('hx-preserve');
            const old = pairs.get(el.id);
            // A fast response can arrive while cached output is still hydrating.
            // Swapping cancels that work; preserving its placeholders would leave
            // a transcript with neither rendered rows nor a renderer to fill them.
            const hydrated = old && Array.from(old.querySelectorAll('[data-raw-content]')).every(source => {
                const raw = source.getAttribute('data-raw-content') || '';
                return !raw.trim() || source._renderedRevision === (source.getAttribute('data-raw-revision') || raw);
            });
            if (hydrated && !old.querySelector('[data-chat-input-request-id]') && !el.querySelector('[data-chat-input-request-id]') && old.getAttribute('data-execution-revision') === el.getAttribute('data-execution-revision') &&
                /^(completed|failed|cancelled)$/.test(old.getAttribute('data-exec-status'))) {
                el.setAttribute('hx-preserve', 'true');
            }
        });
        // A warm refresh can contain the exact terminal transcript already on
        // screen. Preserve its scroll container as well as its execution rows:
        // replacing it briefly hides the page and resets scrollTop before the
        // new page scripts run. Compare the surrounding rows too so paging,
        // agent banners and queued inputs still receive server updates.
        const messagesSelector = currentRoot.id === 'task-thread-view' ? '#task-thread-messages' : '#chat-messages';
        const revisionAttribute = currentRoot.id === 'task-thread-view' ? 'data-thread-revision' : 'data-chat-revision';
        const currentMessages = currentRoot.querySelector(messagesSelector);
        const nextMessages = nextRoot.querySelector(messagesSelector);
        if (currentMessages && nextMessages &&
            !currentMessages.hasAttribute('data-transcript-hydrating') &&
            currentRoot.getAttribute(revisionAttribute) &&
            currentRoot.getAttribute(revisionAttribute) === nextRoot.getAttribute(revisionAttribute)) {
            const oldChildren = Array.from(currentMessages.children);
            const newChildren = Array.from(nextMessages.children);
            const unchanged = newChildren.length === oldChildren.length && newChildren.every((child, i) => {
                const old = oldChildren[i];
                if (child.matches('[data-execution-pair]')) {
                    return child.id === old.id && child.getAttribute('hx-preserve') === 'true';
                }
                return child.outerHTML === withoutRuntimeState(old);
            });
            if (unchanged) {
                preservedScrolls.set(detail.xhr, {messages: currentMessages, top: currentMessages.scrollTop});
                nextMessages.setAttribute('hx-preserve', 'true');
                nextMessages.querySelectorAll('[hx-preserve]').forEach(el => el.removeAttribute('hx-preserve'));
            }
        }
        if (nextMessages?.hasAttribute('data-transcript-hydrating') && nextMessages.getAttribute('hx-preserve') !== 'true') {
            holdRefreshPreview(currentMessages, detail.xhr);
        }
        preserveComposers(detail, next, currentRoot);
        detail.serverResponse = next.innerHTML;
    }, true);
    document.addEventListener('htmx:afterSwap', function (event) {
        const scroll = preservedScrolls.get(event.detail.xhr);
        if (scroll && event.detail.target?.id === 'main-content') {
            // HTMX temporarily parks preserved nodes outside their layout. That
            // move can clamp scrollTop; restore it synchronously before paint.
            if (scroll.messages.isConnected) scroll.messages.scrollTop = scroll.top;
            preservedScrolls.delete(event.detail.xhr);
        }
        // Direct cached swaps do not carry eventInfo into afterSwap detail.
        // Mark them while restoration is synchronous, before page handlers run.
        if (restoringEntry && event.detail.target?.id === 'main-content') {
            event.detail._ovCachedPreview = true;
        }
        // HTMX does not carry custom beforeSwap fields into afterSwap. Restore
        // the refresh marker before task handlers decide whether to reset scroll.
        if (event.detail.target?.id === 'main-content' && composerRefreshes.has(event.detail.xhr)) {
            event.detail._ovThreadRefresh = true;
        }
    }, true);
    document.addEventListener('htmx:afterSwap', function (event) {
        if (event.detail._ovCachedPreview) return;
        if (event.detail.target?.id === 'main-content') {
            activeURL = pending?.url || location.pathname + location.search;
            // HTMX copies only selected beforeSwap fields into afterSwap detail.
            // Carry the reconciliation data by request identity instead.
            const composers = composerRefreshes.get(event.detail.xhr) || [];
            composerRefreshes.delete(event.detail.xhr);
            composers.forEach(update => {
                if (!update.form.isConnected) return;
                // WebKit can blur the editor when HTMX temporarily detaches
                // the preserved form. Never steal focus from another control.
                if (update.focusedEditor && document.activeElement === document.body) {
                    update.focusedEditor.focus({preventScroll:true});
                }
                // Moving a preserved contenteditable can collapse its native
                // selection even when Chrome retains focus on the same node.
                if (update.focusedEditor && document.activeElement === update.focusedEditor) {
                    update.focusedEditor.setSelectionRange(...update.selection);
                }
                const handoff = update.form.querySelector('[data-task-server-switch]');
                if (handoff) handoff._followingMove = false;
                update.regions.forEach(region => {
                    const target = update.form.querySelector('#' + region.id);
                    if (target && region.html) {
                        // Use HTMX so fresh queue buttons receive request handlers
                        // and replaced controls get their usual cleanup.
                        htmx.swap(target, region.html, { swapStyle: 'outerHTML', settleDelay: 0 });
                    }
                });
                update.form.querySelector('input[name="expected_turn_id"]')?.remove();
                if (update.turn) update.form.appendChild(update.turn);
            });
        }
    });
    document.addEventListener('htmx:pushedIntoHistory', releaseHistorySnapshot);
    document.addEventListener('htmx:replacedInHistory', releaseHistorySnapshot);
    document.addEventListener('htmx:afterRequest', function (event) {
        if (event.detail.requestConfig?.verb && event.detail.requestConfig.verb !== 'get') {
            invalidatePages(sendThreads.get(event.detail.xhr));
        }
        if (pending?.xhr !== event.detail.xhr) return;
        const snapshot = historySnapshot;
        const xhr = pending.xhr;
        restoreSource(pending);
        pending = null;
        // A failed picker switch must also undo any cached destination preview.
        if (xhr.status !== 0 && !(xhr._ovOwnsRecovery && xhr.status >= 400)) {
            releaseHistorySnapshot();
            return;
        }
        // Aborting A in favor of B must retain the original history owner until
        // B commits. A genuine network failure restores that outgoing page.
        setTimeout(function () {
            if (pending || !snapshot || historySnapshot !== snapshot) return;
            const main = document.getElementById('main-content');
            if (main.querySelector('[data-page-load-error]')) {
                releaseHistorySnapshot();
                return;
            }
            const rollback = { target: main, xhr: xhr, serverResponse: snapshot.innerHTML, shouldSwap: true, _ovCachedPreview: true };
            if (htmx.trigger(main, 'htmx:beforeSwap', rollback) && rollback.shouldSwap) {
                htmx.swap(main, snapshot.innerHTML, { swapStyle: 'innerHTML', settleDelay: 0 }, { eventInfo: rollback });
            }
            activeURL = location.pathname + location.search;
            releaseHistorySnapshot();
        }, 0);
    });
    window.addEventListener('popstate', function () {
        restoreSource(pending);
        pending = null;
        activeURL = location.pathname + location.search;
        // Let HTMX save the outgoing snapshot before releasing the temporary owner.
        setTimeout(releaseHistorySnapshot, 0);
    }, true);
    document.addEventListener('htmx:historyRestore', function () {
        activeURL = location.pathname + location.search;
        releaseHistorySnapshot();
    });
    window.addEventListener('pagehide', () => entries.clear());
})();
