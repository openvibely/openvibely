// Owns the lifetime of sidebar and explicitly opened task views. Navigation supplies owner
// references; this layer never derives ownership from the browsing project.
(function () {
    'use strict';
    if (window.openVibelyTaskPaneHost) return;
    // The first switch can reuse the static scripts and styles already mounted
    // by a direct task visit. Retain only exact immutable strings per request.
    async function initialBlocks() {
        const blocks = new Map();
        if (!window.crypto?.subtle || !window.TextEncoder) return blocks;
        const encoder = new TextEncoder();
        const sources = new Set();
        let remaining = 1500000;
        for (const node of document.querySelectorAll('script:not([src],[id],[type]),script[type="text/javascript"]:not([src]),style')) {
            if (node.textContent.length < 480) continue;
            // DOM serialization expands the empty attribute emitted by MenuStyles.
            const source = node.outerHTML.replace(/^<style data-ov-menu-styles="">/, '<style data-ov-menu-styles>');
            if (source.length > remaining || sources.has(source)) continue;
            remaining -= source.length;
            sources.add(source);
            if (sources.size === 96) break;
        }
        try {
            await Promise.all(Array.from(sources, async source => {
                const digest = await crypto.subtle.digest('SHA-256', encoder.encode(source));
                blocks.set(btoa(String.fromCharCode(...new Uint8Array(digest))), source);
            }));
            return blocks;
        } catch {
            return new Map();
        }
    }
    const notifications = new Map();
    const taskEvents = ['task_files_changed', 'task_deleted', 'task_board_updated', 'task_status_changed', 'task_category_changed', 'task_thread_execution_started', 'task_thread_execution_running', 'task_lifecycle_execution_changed', 'task_thread_input_applied', 'task_thread_input_queued', 'task_thread_input_steered', 'task_thread_input_edited', 'task_thread_input_cancelled', 'task_reviews_changed', 'task_chain_changed', 'task_schedule_changed', 'task_goal_updated', 'task_goal_paused', 'task_goal_resumed', 'task_goal_cleared', 'task_goal_evaluated', 'task_goal_followup_queued', 'skill_dependency_progress', 'skill_dependency_approval'];
    const chatEvents = ['chat_new_message', 'chat_response_done', 'chat_turn_steered', 'chat_thread_input_applied', 'chat_thread_input_cancelled', 'chat_user_input_requested', 'chat_user_input_resolved', 'mixture_progress'];
    const fileEvents = ['diff_snapshot', 'file_modified', 'file_deleted'];
    const eventTypes = new Set([...taskEvents, ...chatEvents, ...fileEvents, 'task_merged']);
    function executionQuestion(data, type) {
        return !data.task_id && data.project_id && (type === 'chat_user_input_requested' || type === 'chat_user_input_resolved');
    }
    function matches(pane, data, type) {
        if (data.project_id && data.project_id !== pane.ref.project_id) return false;
        if (data.task_id) return data.task_id === pane.ref.task_id;
        // Agent questions can identify only the project and execution.
        if (!executionQuestion(data, type)) return false;
        const exec = data.exec_id || data.input_request?.exec_id;
        return !!exec && !!pane.element.querySelector('[data-execution-pair][data-exec-id="' + CSS.escape(exec) + '"]');
    }
    window.openVibelyTaskPaneHost = {
        handlesLiveEvent(data, type) {
            if (executionQuestion(data, type)) return Array.from(notifications.values()).some(pane => matches(pane, data, type));
            const pane = notifications.get(data.task_id);
            return !!pane && matches(pane, data, type) && eventTypes.has(type);
        },
        initialBlocks,
        create(host, opening) {
            const panes = new Map();
            // At most one set per host. Snapshot by request so concurrent
            // opens can finish out of order without mixing markup.
            let bundle;
            // Only inactive, unpinned panes count against the rendered-page budget.
            const inactive = new Map();
            const expiry = 30 * 60 * 1000;
            function discard(id) {
                inactive.delete(id);
                const pane = panes.get(id);
                if (!pane) return;
                panes.delete(id);
                cleanup(pane);
            }
            function trim() {
                const cutoff = Date.now() - expiry;
                for (const [id, time] of inactive) {
                    if (inactive.size <= 20 && time > cutoff) break;
                    discard(id);
                }
            }
            const sweep = setInterval(trim, 60000);
            function clearInactive() { for (const id of inactive.keys()) discard(id); }
            let disposed = false, focusedTaskID = null, selection = null, viewStates = {};
            host.setAttribute('data-task-pane-group', '');
            host._taskPaneSelectionManaged = true;
            host.style.cssText += ';position:relative;display:flex;height:100%;min-width:0';
            const splitSizes = new WeakMap();
            const divider = document.createElement('div');
            divider.dataset.taskSplitDivider = '';
            divider.tabIndex = 0;
            divider.setAttribute('role', 'separator');
            divider.setAttribute('aria-label', 'Resize conversations');
            divider.setAttribute('aria-orientation', 'vertical');
            // Keep the user's preferred ratio when Details or the window temporarily
            // leaves less space. The host content box already excludes Details.
            let preferredShare = 50;
            function resizeSplit(percent) {
                if (divider.parentNode !== host) return;
                const left = divider.previousElementSibling, right = divider.nextElementSibling;
                const available = left.getBoundingClientRect().width + right.getBoundingClientRect().width;
                if (!available) return;
                const minimum = Math.min(50, Math.max(25, 100 * 320 / available));
                if (percent !== undefined && (minimum < 50 || percent === 50)) {
                    preferredShare = Math.max(minimum, Math.min(100 - minimum, percent));
                }
                const share = Math.max(minimum, Math.min(100 - minimum, preferredShare));
                splitSizes.set(left, {partner: right.dataset.taskPaneSlot, share: preferredShare});
                splitSizes.set(right, {partner: left.dataset.taskPaneSlot, share: 100 - preferredShare});
                left.style.flexGrow = share;
                right.style.flexGrow = 100 - share;
                divider.setAttribute('aria-valuemin', String(Math.round(minimum)));
                divider.setAttribute('aria-valuemax', String(Math.round(100 - minimum)));
                divider.setAttribute('aria-valuenow', String(Math.round(share)));
            }
            const splitObserver = new ResizeObserver(() => resizeSplit());
            splitObserver.observe(host);
            divider.addEventListener('pointerdown', event => {
                if (event.button !== 0 || !event.isPrimary) return;
                event.preventDefault();
                divider.setPointerCapture(event.pointerId);
                divider.dataset.resizing = 'true';
            });
            divider.addEventListener('pointermove', event => {
                if (!divider.hasPointerCapture(event.pointerId)) return;
                const left = divider.previousElementSibling.getBoundingClientRect();
                const right = divider.nextElementSibling.getBoundingClientRect();
                resizeSplit(100 * (event.clientX - left.left - divider.offsetWidth / 2) / (left.width + right.width));
            });
            divider.addEventListener('lostpointercapture', () => delete divider.dataset.resizing);
            divider.addEventListener('dblclick', () => resizeSplit(50));
            divider.addEventListener('keydown', event => {
                if (event.altKey || event.ctrlKey || event.metaKey) return;
                const share = Number(divider.getAttribute('aria-valuenow'));
                const next = {ArrowLeft: share - 5, ArrowRight: share + 5, Home: 25, End: 75, Enter: 50}[event.key];
                if (typeof next !== 'number') return;
                event.preventDefault();
                resizeSplit(next);
            });
            function onFocus(event) {
                const root = event.detail?.root;
                const pane = panes.get(root?.dataset.taskId);
                if (!disposed && pane && !pane.element.hidden && pane.element.contains(root)) focusedTaskID = pane.ref.task_id;
            }
            // Keep pending loads in sync with user intent. Inspector toggles and
            // view navigation also select a task, without firing focusin.
            host.addEventListener('task-workspace-focus', onFocus);
            host.addEventListener('task-pane-history', onFocus);
            function setPaneHidden(pane, hidden) {
                if (pane.element.hidden === hidden) return;
                if (hidden) {
                    if (pane.loaded) pane.request?.abort();
                    window.openVibelyThreadController?.detachWithin(pane.element);
                }
                pane.element.hidden = hidden;
                if (!hidden && pane.loaded) window._initThreadStreaming?.();
                pane.element.querySelector('[data-task-pane]')?.dispatchEvent(new Event('task-pane-visibility'));
            }
            function stopNotifications(pane) {
                if (notifications.get(pane.ref.task_id) === pane) notifications.delete(pane.ref.task_id);
                pane.live?.close();
                pane.live = null;
            }
            function startNotifications(pane) {
                if (disposed || !pane.loaded || pane.element.hidden || pane.live) return;
                const listeners = {task_timing: receive, task_inspector: receive, checklist(event) {
                    // Snapshots belong to this subscription and may precede the lazy checklist script.
                    const id = pane.ref.task_id;
                    const snapshot = JSON.parse(event.data);
                    customElements.whenDefined('ov-task-checklist').then(() => {
                        if (notifications.get(id) === pane) window.ovTaskChecklist.receive(id, snapshot);
                    });
                }};
                function receive(event) {
                    if (disposed || pane.element.hidden || notifications.get(pane.ref.task_id) !== pane) return;
                    let data;
                    try { data = JSON.parse(event.data); } catch (_) { return; }
                    const type = data?.type || event.type;
                    if (!data || !matches(pane, data, type)) return;
                    if (type === 'task_inspector') {
                        if (!window.openVibelyTasks?.tasks.has(data.task_id)) {
                            pane.element.querySelector('[data-task-pane]')?.dispatchEvent(new CustomEvent('task-pane-inspector', {detail: data}));
                        }
                        return;
                    }
                    if (type === 'task_timing') {
                        pane.element.querySelector('[data-task-pane]')?.dispatchEvent(new CustomEvent('task-timing', {detail: data}));
                        return;
                    }
                    data.type = type;
                    const dispatch = name => window._tabVisibility.dispatchSSEEvent(name, data);
                    // Share the sidebar's merge revision and duplicate checks.
                    if (type === 'task_merged') {
                        if (data.project_id === pane.ref.project_id) {
                            document.dispatchEvent(new CustomEvent('openvibelyMerge', {detail: data}));
                        }
                        return;
                    }
                    if (taskEvents.includes(type)) dispatch('sse-task-event');
                    else if (chatEvents.includes(type)) {
                        dispatch('sse-chat-live-event');
                        if (type === 'mixture_progress') dispatch('sse-task-event');
                    } else if (fileEvents.includes(type)) dispatch('sse-file-change-event');
                }
                for (const type of eventTypes) listeners[type] = receive;
                notifications.set(pane.ref.task_id, pane);
                pane.live = window.openVibelyLive.live(pane.ref.project_id, pane.ref.task_id, {
                    timing: true,
                    taskPane: true,
                    listeners,
                    onopen() {
                        if (!disposed && !pane.element.hidden && notifications.get(pane.ref.task_id) === pane) {
                            // Opening a pane is not a page-wide reconnect. Notify only
                            // its mounted workspace, including when a cached tab resumes.
                            pane.element.querySelector('[data-task-pane]')?.dispatchEvent(new CustomEvent('task-pane-connected', {
                                detail: {reconnected: true, task_id: pane.ref.task_id, project_id: pane.ref.project_id}
                            }));
                        }
                    }
                });
            }
            function clearPane(pane) {
                stopNotifications(pane);
                pane.request?.abort();
                // HTMX cleanup releases controllers, subscriptions and uploads
                // before removing their DOM, including hidden cached panes.
                window.htmx.swap(pane.element, '', {swapStyle: 'innerHTML', settleDelay: 0});
            }
            function cleanup(pane) {
                if (pane.parked) {
                    pane.parked.dispose();
                    pane.element.remove();
                    return;
                }
                // HTMX cleanup events cannot cross the parked workspace's shadow
                // boundary. Keep the group hidden and intact during teardown so
                // document listeners can unregister the pane and its inspector.
                const slot = pane.element.closest('[data-retained-thread]');
                const shadow = slot?.parentNode instanceof ShadowRoot ? slot.parentNode : null;
                if (shadow) document.body.append(slot);
                try {
                    clearPane(pane);
                    pane.element.remove();
                } finally {
                    if (shadow) shadow.append(slot);
                }
            }
            function hasConversation(root) {
                const view = root.querySelector('[data-task-thread-view]');
                return !!(root.querySelector('[data-task-pane-complete]') && view?.querySelector('[data-chat-transcript]') && view.querySelector('[name="message"]'));
            }
            function mount(pane, html) {
                window.htmx.swap(pane.element, html, {swapStyle: 'innerHTML', settleDelay: 0});
                pane.loaded = true;
                if (pane.origin) pane.element.querySelector('[data-task-pane]')?.updateTaskBreadcrumb?.(pane.origin);
                startNotifications(pane);
                if (!pane.element.hidden && focusedTaskID === pane.ref.task_id) window.openVibelyTaskWorkspaces.activate(pane.element.querySelector('[data-task-workspace-root]'));
                const controller = window.openVibelyTaskWorkspaces.get(pane.element.querySelector('[data-task-workspace-root]'));
                // A rename received during the fetch supersedes the initial HTML.
                if (pane.pendingTitle) {
                    controller?.applyTabTitle(pane.pendingTitle);
                    pane.pendingTitle = null;
                }
                if (viewStates[pane.ref.task_id]) controller?.applyView(viewStates[pane.ref.task_id], focusedTaskID === pane.ref.task_id);
                window.openVibelyTaskWorkspaces.syncToggle(host);
                host.dispatchEvent(new CustomEvent('task-pane-loaded', {bubbles: true, detail: {task: pane.ref, root: pane.element.querySelector('[data-task-pane]')}}));
                return controller;
            }
            // Keep only server markup, never a serialized live editor or upload state.
            // An absolute URL distinguishes pane markup from standalone page entries.
            function savePane(cache, key, ref, template, html) {
                const messages = template.content.querySelector('[data-chat-transcript]');
                if (!messages || messages.hasAttribute('data-prompt-history')) {
                    cache.pages.delete(key);
                    return;
                }
                if (messages.querySelectorAll(':scope > [data-execution-pair]').length > 5) {
                    if (!window.pruneChatExecutionWindow) return;
                    messages.dataset.windowLimit = '5';
                    window.pruneChatExecutionWindow(messages);
                    html = template.innerHTML;
                }
                const executionIDs = Array.from(messages.querySelectorAll('[data-execution-pair]'), pair => pair.dataset.execId);
                cache.pages.set(key, {html, time:Date.now(), sources:[], virtual:[], executionIDs,
                    threadKey:cache.threadKey(ref.project_id, ref.task_id),
                    runKeys:executionIDs.map(id => cache.runKey(ref.project_id, id))});
                cache.sweep();
            }
            async function load(pane, retryIncomplete = true) {
                pane.request?.abort();
                const request = new AbortController();
                pane.request = request;
                pane.waitingForServer = false;
                pane.pendingTitle = null;
                pane.element.setAttribute('aria-busy', 'true');
                const url = new URL('/tasks/' + encodeURIComponent(pane.ref.task_id), location.origin);
                url.searchParams.set('project_id', pane.workspace || pane.ref.project_id);
                url.searchParams.set('task_pane', '1');
                const key = url.href;
                const cache = window.openVibelyThreadCache;
                if (cache?.pages.has(key)) cache.sweep();
                const cached = cache?.pages.get(key);
                // Retry incomplete refreshes on the next visit, keeping the editor mounted.
                pane.refreshPending = pane.loaded || !!cached;
                let reconcilePanels;
                try {
                    if (pane.loaded) {
                        // Retry an interrupted refresh without remounting the editor.
                        const root = pane.element.querySelector('[data-task-workspace-root]');
                        reconcilePanels = window.openVibelyTaskWorkspaces.get(root)?.preparePanelRefresh();
                    } else if (cached) {
                        cached.time = Date.now();
                        reconcilePanels = mount(pane, cached.html)?.preparePanelRefresh();
                    } else {
                        const loading = document.createElement('div');
                        loading.className = 'task-pane-loading';
                        loading.setAttribute('role', 'status');
                        loading.setAttribute('aria-label', 'Loading conversation');
                        pane.element.replaceChildren(loading);
                    }
                    let response;
                    const previous = bundle;
                    const headers = {'HX-Request': 'true', 'X-Task-Pane': '1', 'X-OV-Pane-Blocks': previous?.key || 'init'};
                    const version = document.querySelector('script[data-chat-version]')?.dataset.chatVersion;
                    if (version && window.ovInitChatComposer && window.cleanAssistantMessages && window.ovModelPicker) {
                        headers['X-OV-Chat-Scripts'] = version;
                    }
                    const initial = !previous && opening ? await opening : null;
                    opening = null;
                    if (disposed || request.signal.aborted || !pane.element.isConnected) return;
                    if (initial?.size) headers['X-OV-Pane-Blocks'] = 'init:' + Array.from(initial.keys()).join(',');
                    try {
                        response = await fetch(url, {signal: request.signal, headers, credentials: 'same-origin'});
                    } catch (error) {
                        // A transport failure need not displace an already usable draft.
                        if (pane.loaded) return;
                        throw error;
                    }
                    if (disposed || request.signal.aborted || !pane.element.isConnected) return;
                    if (!response.ok) {
                        if (pane.loaded && response.status >= 500) return;
                        throw new Error('Conversation unavailable');
                    }
                    // A saved tab may have moved before its first mount. This fetch
                    // has no composer or HTMX afterRequest listener to follow it.
                    const moved = response.headers.get('X-Task-Location');
                    if (moved) {
                        cache?.pages.delete(key);
                        const target = /^\/tasks\/((?:r-[0-9a-f]{16}-)?[0-9a-f]{32})\?/.exec(moved)?.[1];
                        const source = response.headers.get('X-Task-Location-Source');
                        const project = response.headers.get('X-Task-Handoff-Project');
                        if (source === pane.ref.task_id && project && target && target.slice(-32) === source.slice(-32) &&
                            window.openVibelyTaskTabs?.moveTask(source, target, project)) return;
                        throw new Error('Conversation move could not be verified');
                    }
                    let html;
                    try {
                        const key = response.headers.get('X-OV-Pane-Blocks');
                        if (!key) html = await response.text();
                        else {
                            const {parts, blocks} = await response.json();
                            if (blocks && initial) {
                                for (let i = 0; i < blocks.length; i++) {
                                    if (blocks[i].startsWith('<')) continue;
                                    const source = initial.get(blocks[i]);
                                    if (!source) throw new Error('Missing pane script');
                                    blocks[i] = source;
                                }
                            }
                            const shared = blocks || (previous?.key === key && previous.blocks);
                            if (!Array.isArray(shared) || parts.length !== shared.length + 1) throw new Error('Invalid task pane');
                            html = parts.map((part, i) => part + (shared[i] || '')).join('');
                            if (blocks && !request.signal.aborted) bundle = {key, blocks};
                        }
                    } catch (error) {
                        // A download can fail after successful headers. Leave the refresh pending.
                        if (pane.loaded) return;
                        throw error;
                    }
                    if (disposed || request.signal.aborted || !pane.element.isConnected) return;
                    const template = document.createElement('template');
                    template.innerHTML = html;
                    const root = template.content.querySelector('[data-task-pane][data-task-id]');
                    // Offline servers return a waiting page with HTTP 200. Keep the cached editor mounted.
                    if (!root && pane.loaded && template.content.querySelector('[data-server-waiting]')) {
                        pane.waitingForServer = true;
                        return;
                    }
                    if (!root && html.trim()) throw new Error('Invalid conversation response');
                    if (root && (root.dataset.taskId !== pane.ref.task_id || root.dataset.projectId !== pane.ref.project_id)) throw new Error('Conversation owner does not match');
                    // A 200 response may be empty or only partially rendered.
                    if (!root || !hasConversation(root)) {
                        if (retryIncomplete) return load(pane, false);
                        if (pane.loaded) return; // Keep the working editor and retry on the next visit.
                        throw new Error('Incomplete conversation');
                    }
                    // A send or cache clear during the request invalidates this snapshot.
                    if (cached && cache.pages.get(key) !== cached) return;
                    // First mount installs the transcript window helpers used by savePane.
                    const refreshing = pane.loaded;
                    if (!refreshing) mount(pane, html);
                    if (cache) savePane(cache, key, pane.ref, template, html);
                    if (!refreshing || pane.element.hidden) return;
                    reconcilePanels?.(cached?.html || '', root);
                    const current = pane.element.querySelector('[data-task-thread-view]');
                    const fresh = root.querySelector('[data-task-thread-view]');
                    if (fresh?.dataset.threadRevision !== current?.dataset.threadRevision) {
                        // Reconcile in place so the refresh never replaces edits made during the fetch.
                        window.reconcileTaskThreadState?.(pane.ref.task_id);
                    }
                    pane.refreshPending = false;
                } catch (error) {
                    if (disposed || request.signal.aborted || !pane.element.isConnected) return;
                    cache?.pages.delete(key);
                    if (pane.loaded) {
                        clearPane(pane);
                        pane.loaded = false;
                    }
                    const message = document.createElement('p');
                    message.className = 'text-sm p-6';
                    message.setAttribute('role', 'alert');
                    message.textContent = 'This conversation could not be loaded.';
                    const retry = document.createElement('button');
                    retry.className = 'btn btn-sm btn-ghost';
                    retry.textContent = 'Retry';
                    retry.addEventListener('click', () => load(pane));
                    pane.element.replaceChildren(message, retry);
                } finally {
                    if (pane.request === request) {
                        pane.element.removeAttribute('aria-busy');
                        if (pane.loaded && !request.signal.aborted) pane.request = null;
                    }
                }
            }
            function onServersChanged() {
                for (const pane of panes.values()) {
                    // Hidden panes already retry pending refreshes on their next visit.
                    if (pane.waitingForServer && pane.live && !pane.request) load(pane);
                }
            }
            window.addEventListener('openvibely-servers-changed', onServersChanged);
            function destroy() {
                if (disposed) return;
                disposed = true;
                clearInterval(sweep);
                window.removeEventListener('openvibely-servers-changed', onServersChanged);
                inactive.clear();
                host.removeEventListener('task-workspace-focus', onFocus);
                host.removeEventListener('task-pane-history', onFocus);
                document.removeEventListener('htmx:beforeCleanupElement', onCleanup);
                for (const pane of panes.values()) cleanup(pane);
                panes.clear();
                splitObserver.disconnect();
                divider.remove();
                host.querySelector(':scope > [data-task-group-toggle]')?.remove();
            }
            function onCleanup(event) {
                const element = event.detail?.elt;
                if (element === host || element?.contains?.(host)) destroy();
            }
            document.addEventListener('htmx:beforeCleanupElement', onCleanup);
            return {
                clearInactive, discard, reference: id => panes.get(id)?.ref,
                origin: id => panes.get(id)?.origin,
                setOrigin(id, params) {
                    const pane = panes.get(id);
                    if (!pane) return;
                    // A cold pane may finish mounting after navigation has returned.
                    pane.origin = params;
                    pane.element.querySelector('[data-task-pane]')?.updateTaskBreadcrumb?.(params);
                },
                applyTitles(titles) {
                    for (const [id, title] of titles) {
                        const pane = panes.get(id);
                        if (!pane) continue;
                        if (!pane.loaded) pane.pendingTitle = title;
                        else window.taskWorkspaceFor(pane.element.querySelector('[data-task-workspace-root]'))?.applyTabTitle(title);
                    }
                },
                handoff(taskID, ref, tab) {
                    const pane = panes.get(taskID);
                    if (disposed || !pane) return;
                    panes.delete(taskID);
                    discard(ref.task_id);
                    if (pane.element.hidden) { cleanup(pane); return; }
                    // Reuse the slot without hiding or reparenting its neighbor.
                    clearPane(pane);
                    const element = pane.element;
                    element.dataset.taskPaneSlot = ref.task_id;
                    const next = {element, ref: {...ref}, loaded: false};
                    panes.set(ref.task_id, next);
                    selection = JSON.stringify([tab.id, tab.tasks.map(item => item.task_id).sort()]);
                    focusedTaskID = tab.focused_task_id || tab.tasks[0].task_id;
                    viewStates = {...viewStates, [ref.task_id]: 'chat'};
                    window.openVibelyTaskWorkspaces.syncToggle(host);
                    load(next);
                },
                show(tab, views, restoreViews) {
                    if (disposed || !tab?.tasks?.length || tab.tasks.length > 2) return false;
                    // Validate all refs before changing any mounted view.
                    if (new Set(tab.tasks.map(ref => ref.task_id)).size !== tab.tasks.length || tab.tasks.some(ref => !ref.task_id || !ref.project_id)) return false;
                    trim();
                    const nextSelection = JSON.stringify([tab.id || null, tab.tasks.map(ref => ref.task_id).sort()]);
                    const changedSelection = nextSelection !== selection;
                    // Measure both outgoing panes before hiding either one changes the split width.
                    const visibleIDs = new Set(tab.tasks.map(ref => ref.task_id));
                    for (const pane of panes.values()) {
                        if (!pane.element.hidden && !visibleIDs.has(pane.ref.task_id)) {
                            window.openVibelyThreadPositions?.remember(pane.element);
                        }
                    }
                    if (changedSelection || restoreViews) {
                        window.openVibelyTaskWorkspaces.beginSelection(host);
                        selection = nextSelection;
                    }
                    viewStates = views || {};
                    focusedTaskID = tab.focused_task_id || tab.tasks[0].task_id;
                    for (const pane of panes.values()) {
                        if (visibleIDs.has(pane.ref.task_id)) continue;
                        stopNotifications(pane);
                        setPaneHidden(pane, true);
                    }
                    // Sidebar links retain the browsing scope for Details. Live events still use the task owner.
                    const workspace = tab.href && new URL(tab.href, location.href).searchParams.get('project_id');
                    for (const ref of tab.tasks) {
                        inactive.delete(ref.task_id);
                        let pane = panes.get(ref.task_id);
                        if (pane && pane.ref.project_id !== ref.project_id) {
                            cleanup(pane);
                            panes.delete(ref.task_id);
                            pane = null;
                        }
                        if (!pane) {
                            window.releaseStandaloneThread?.(ref.task_id);
                            const element = document.createElement('div');
                            element.className = 'task-pane-slot';
                            element.style.cssText = 'flex:1;min-width:0;height:100%';
                            element.dataset.taskPaneSlot = ref.task_id;
                            pane = {element, ref: {...ref}, workspace, loaded: false};
                            panes.set(ref.task_id, pane);
                            host.append(element);
                        }
                        if (pane.parked) {
                            pane.parked.restore();
                            pane.parked = null;
                            window.initPromptNavigation?.(pane.element);
                        }
                        if (pane.loaded && !hasConversation(pane.element)) {
                            clearPane(pane);
                            pane.loaded = false;
                        }
                        const resumeRefresh = pane.refreshPending && !pane.live;
                        if (pane.request?.signal.aborted || (!pane.request && (!pane.loaded || resumeRefresh))) {
                            load(pane);
                        }
                        setPaneHidden(pane, false);
                        startNotifications(pane);
                    }
                    if (tab.tasks.length === 2) {
                        // Reinserting a mounted pane resets its transcript scroll in WebKit.
                        const left = panes.get(tab.tasks[0].task_id).element;
                        const right = panes.get(tab.tasks[1].task_id).element;
                        if (divider.nextElementSibling !== right) host.insertBefore(divider, right);
                        if (left.nextElementSibling !== divider) {
                            // A swap moves the old right pane. Returning tabs already have saved positions.
                            if (!changedSelection) window.openVibelyThreadPositions?.remember(left);
                            host.insertBefore(left, divider);
                        }
                        // Flex weights divide only the space remaining beside Details.
                        const saved = splitSizes.get(left);
                        preferredShare = saved?.partner === right.dataset.taskPaneSlot ? saved.share : 50;
                        resizeSplit();
                    } else {
                        divider.remove();
                        panes.get(tab.tasks[0].task_id).element.style.flexGrow = '1';
                    }
                    host.dataset.paneCount = String(tab.tasks.length);
                    window.openVibelyTaskWorkspaces.layoutChanged(host);
                    const focused = panes.get(tab.focused_task_id || tab.tasks[0].task_id)?.element.querySelector('[data-task-workspace-root]');
                    if (focused) window.openVibelyTaskWorkspaces.activate(focused);
                    // Restore background views first; only the focused pane owns the shared panel.
                    for (const ref of [...tab.tasks].sort((a,b) => Number(a.task_id === focusedTaskID) - Number(b.task_id === focusedTaskID))) {
                        const root = panes.get(ref.task_id)?.element.querySelector('[data-task-workspace-root]');
                        if (root && (changedSelection || restoreViews) && views?.[ref.task_id]) window.openVibelyTaskWorkspaces.get(root)?.applyView(views[ref.task_id], ref.task_id === focusedTaskID);
                    }
                    window.openVibelyTaskWorkspaces.syncToggle(host);
                    for (const id of visibleIDs) window.openVibelyThreadPositions?.restore(panes.get(id).element);
                    return true;
                },
                refreshVisible() {
                    for (const pane of panes.values()) {
                        if (!pane.element.hidden && pane.loaded && !pane.request) load(pane);
                    }
                },
                suspend() {
                    for (const pane of panes.values()) {
                        stopNotifications(pane);
                        pane.request?.abort();
                    }
                },
                retain(taskIDs, activeSidebarID) {
                    const pinned = new Set(taskIDs);
                    for (const [id, pane] of panes) {
                        if (pinned.has(id) || id === activeSidebarID) {
                            inactive.delete(id);
                            continue;
                        }
                        if (inactive.has(id)) continue;
                        if (!pane.loaded) { discard(id); continue; }
                        if (!pane.element.hidden) window.openVibelyThreadPositions?.remember(pane.element);
                        stopNotifications(pane);
                        setPaneHidden(pane, true);
                        pane.parked = window.parkThreadContent(pane.element);
                        inactive.set(id, Date.now());
                    }
                    trim();
                },
                destroy
            };
        }
    };
})();
