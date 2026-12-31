// Owns the lifetime of sidebar and explicitly opened task views. Navigation supplies owner
// references; this layer never derives ownership from the browsing project.
(function () {
    'use strict';
    if (window.openVibelyTaskPaneHost) return;
    const notifications = new Map();
    let paneTemplate;
    const bindings = [];
    const token = /OV_(TASK|PROJECT|WORKSPACE|SUFFIX|TITLE)/g;
    // Compile owner bindings once, before any task data enters the tree.
    function prepare(template) {
        if (paneTemplate || !template) return;
        const root = template.content.firstElementChild;
        [root, ...root.querySelectorAll('*')].forEach((el, index) => {
            // Cold opens display this tree before the server verifies its owner.
            // Strip placeholder IDs and action URLs once, before cloning it.
            for (const {name,value} of Array.from(el.attributes)) {
                if (!value.includes('OV_')) continue;
                bindings.push({index,name,value});
                el.removeAttribute(name);
            }
        });
        // The stream binder renders the seed, so the inline resume script is unnecessary.
        document.getElementById('ov-task-stream').content.querySelector('script')?.remove();
        paneTemplate = root;
    }
    function showInspectorLayout(section) {
        if (section.querySelector(':scope > [inert]')) return;
        const template = document.getElementById('ov-inspector-' + section.dataset.deferredPanel);
        if (template) section.replaceChildren(template.content.cloneNode(true));
        else section.textContent = 'Loading…';
    }
    function control(name) {
        return document.getElementById('ov-task-' + name).content.firstElementChild.cloneNode(true);
    }
    function appendMessage(view, messages, m) {
        const pair = document.createElement('div');
        pair.id = 'chat-execution-' + m.id;
        pair.className = 'chat-execution-pair space-y-4';
        Object.assign(pair.dataset, {executionPair:'true', execId:m.id, execStatus:m.status,
            executionRevision:m.revision, startedAt:m.started, historyOrder:m.order});
        if (m.checked) pair.dataset.skillApprovalsLoaded = view.dataset.projectId;
        if (m.richPrompt) pair.insertAdjacentHTML('beforeend', m.richPrompt);
        else if (m.prompt != null) {
            const user = control('user');
            user.querySelector('.chat-bubble-inner > div').textContent = m.prompt;
            pair.append(user);
        }
        let bubble;
        if (m.status === 'running') {
            bubble = control('stream');
            for (const el of bubble.querySelectorAll('[id]')) el.id = el.id.replace('OV_EXEC', m.id);
            for (const el of bubble.querySelectorAll('[data-exec-id]')) el.dataset.execId = m.id;
            const content = bubble.querySelector('.chat-stream-content');
            Object.assign(content.dataset, {messagesContainer:messages.id, pausePollingTarget:view.id,
                initialByteLength:m.offset, outputContext:m.context || '', outputContextOffsets:m.offsets || '{}'});
            if (m.output) {
                bubble.querySelector('[id^=streaming-thinking-]')?.remove();
                content.classList.remove('hidden');
                bubble.querySelector('[id^=streaming-dots-]')?.classList.remove('hidden');
            }
        } else if (['completed','failed','cancelled'].includes(m.status)) {
            pair.setAttribute('hx-preserve', 'true');
            bubble = control(m.status === 'completed' ? 'answer' : 'error');
            const alert = bubble.querySelector('[data-terminal-error]');
            if (alert) {
                const text = m.status === 'cancelled' ? 'Cancelled' : m.error;
                if (text) alert.textContent = 'Error: ' + text;
                else alert.remove();
                if (!m.output) bubble.querySelector('.chat-stream-content').remove();
            }
        }
        if (bubble) {
            const content = bubble.querySelector('.chat-stream-content');
            if (content) Object.assign(content.dataset, {rawContent:m.output, rawRevision:m.rawRevision, outputWindow:m.window || ''});
            pair.append(bubble);
        }
        if (m.plan) {
            const plan = control('plan');
            Object.assign(plan.querySelector('.chat-stream-content').dataset, {rawContent:m.plan, rawRevision:m.planRevision});
            pair.append(plan);
        }
        if (m.cards) pair.insertAdjacentHTML('beforeend', m.cards);
        messages.append(pair);
    }
    function clonePane(server, model) {
        const root = paneTemplate.cloneNode(true);
        // Even a memory hit can paint before the model picker script loads.
        showOpeningPickers(root, server, model);
        return {root, nodes:[root, ...root.querySelectorAll('*')]};
    }
    function blockSubmit(event) {
        event.preventDefault();
        event.stopImmediatePropagation();
    }
    // Preview labels only. The inert form never owns a selection or submits it.
    function showOpeningPickers(root, destination, model) {
        const picker = root.querySelector('.chat-model-select');
        picker.toggleAttribute('data-picker-skeleton', !model);
        if (model) picker.querySelector('.chat-custom-select-label').textContent = model;
        const server = root.querySelector('[data-composer-server]');
        server.parentElement.hidden = !destination?.name;
        if (destination?.name) {
            server.toggleAttribute('data-picker-skeleton', !destination.known);
            server.querySelector('.chat-custom-select-label').textContent = destination.name;
        }
    }
    function taskRow(id) {
        return document.querySelector('[data-task-list-row="' + CSS.escape(id) + '"]');
    }
    function openingTaskServer(ref, row, task) {
        // A direct link can precede its sidebar metadata. Leave the generic
        // placeholder in that case until the owner confirms move eligibility.
        if ((!row && !task) || row?.hasAttribute('data-task-fixed-server') || task?.swarm || task?.parent) return;
        const owner = /^r-([0-9a-f]{16})-/.exec(ref.project_id)?.[1];
        const server = window.pendingTaskServer?.(ref.task_id) || row?._ovTaskServerHint;
        const machines = Array.from(document.querySelectorAll('[data-project-catalog-servers] option'));
        const name = id => machines.find(el => el.value === id)?.textContent;
        const selectedName = server === 'local' ? 'Local' : server && name(server);
        const remoteAvailable = window._taskHasRemoteServers ?? machines.length > 0;
        if (selectedName && (owner || remoteAvailable || server !== 'local')) {
            return {name:selectedName, known:true, isOwner:server === (owner || 'local')};
        }
        // The owner sizes the placeholder but may differ from the saved destination.
        if (owner) return {name:name(owner) || task?.machine};
        if (remoteAvailable) return {name:'Local'};
        // An offline saved destination can still override the owner's model.
        if (server !== 'local' && document.querySelector('[data-project-catalog-servers][data-has-saved-servers]')) return {};
    }
    // The board badge alone may just be the default. Only trust a matching assignment.
    function taskModelLabel(task, id) {
        if (!id || id === 'default' || id === 'auto') return;
        if (task?.model_id === id && task.model && task.model !== 'No Model') return task.model;
        return window.ovModelPicker?.cachedModelLabel(task?.project_id, id);
    }
    function showLoading(pane, task) {
        const spinner = document.createElement('div');
        spinner.className = 'task-pane-loading';
        // The opening shell is inert, so announce loading from its slot.
        const status = paneTemplate ? pane.element : spinner;
        status.setAttribute('role', 'status');
        status.setAttribute('aria-label', 'Loading conversation');
        if (!paneTemplate) {
            pane.element.replaceChildren(spinner);
            return;
        }
        const row = taskRow(pane.ref.task_id);
        const destination = openingTaskServer(pane.ref, row, task);
        // The task model applies only to a fixed or confirmed owner destination.
        const model = (!destination || destination.isOwner) && taskModelLabel(task, task?.model_id);
        const shell = clonePane(destination, model);
        const {root} = shell;
        // Document handlers must not treat the opening pane as a live thread.
        root.removeAttribute('data-task-pane');
        root.inert = true;
        root.setAttribute('hx-disable', '');
        root.addEventListener('submit', blockSubmit, true);
        root.querySelector('[data-breadcrumb-title]').textContent = task?.title || pane.ref.title || row?.querySelector('.task-list-title')?.textContent || 'Task';
        const view = root.querySelector('[data-task-thread-view]');
        view.removeAttribute('data-task-thread-view');
        const messages = view.querySelector('[data-chat-transcript]');
        const editor = view.querySelector('[name=message]');
        editor.setAttribute('disabled', '');
        // The checklist subscribes to its task in connectedCallback.
        const checklist = view.querySelector('ov-task-checklist');
        checklist?.remove();
        messages.replaceWith(spinner);
        pane.element.replaceChildren(root);
        shell.finish = () => {
            spinner.replaceWith(messages);
            editor.removeAttribute('disabled');
            if (checklist) view.querySelector('form.chat-input-container').before(checklist);
            view.setAttribute('data-task-thread-view', '');
            root.setAttribute('data-task-pane', '');
            root.inert = false;
            root.removeAttribute('hx-disable');
            root.removeEventListener('submit', blockSubmit, true);
        };
        return shell;
    }
    function instantiate(pane, p, shell = clonePane()) {
        const {root, nodes} = shell;
        const values = {OV_TASK:p.task, OV_PROJECT:p.project, OV_WORKSPACE:pane.workspace || p.project,
            OV_SUFFIX:p.suffix, OV_TITLE:p.title};
        for (const {index,name,value} of bindings) nodes[index].setAttribute(name, value.replace(token, key => values[key]));
        shell.finish?.();
        root.dataset.paneClone = 'true';
        root.querySelector('[data-breadcrumb-title]').textContent = p.title;
        const view = root.querySelector('[data-task-thread-view]');
        Object.assign(view.dataset, {taskStatus:p.status, taskCategory:p.category, taskAgent:p.model,
            taskAgentDefinition:p.agent, threadRevision:p.revision});
        const messages = view.querySelector('[data-chat-transcript]');
        view.querySelector('[data-goal-progress]').textContent = p.goalProgress || '';
        if (p.messages.length || p.pending || p.indicator) {
            messages.innerHTML = p.header || '';
            for (const m of p.messages) appendMessage(view, messages, m);
            if (p.indicator) messages.insertAdjacentHTML('beforeend', p.indicator);
        }
        else if (p.header) messages.insertAdjacentHTML('afterbegin', p.header);
        if (!p.messages.length) delete messages.dataset.transcriptHydrating;
        if (p.pending) view.querySelector('[data-pending-thread-inputs]').outerHTML = p.pending;
        const form = view.querySelector('form.chat-input-container');
        const picker = form.querySelector('.chat-model-select');
        picker.dataset.currentValue = form.querySelector('[name=agent_id]').value = p.model || p.selection?.agent_id || 'auto';
        picker.dataset.paneCatalog = 'true';
        if (p.selection) Object.assign(picker.dataset, {savedAgent:p.selection.agent_id,
            savedEffort:p.selection.reasoning_effort, savedTier:p.selection.service_tier});
        else delete picker.dataset.rememberTaskModel;
        const server = root.querySelector('[data-task-server-switch]');
        if (!p.movable) {
            server?.remove();
            form.querySelector('[data-task-server-picker]')?.remove();
        } else if (server) {
            server.dataset.currentServer = p.server || 'local';
            if (p.preferredServer) {
                server.dataset.preferredServer = p.preferredServer;
                form.querySelector('[data-composer-server]').dataset.placeholder = p.preferredName;
                form.querySelector('[data-task-server-picker]').hidden = false;
            }
            if (p.server) {
                form.querySelector('[data-task-server-picker]').hidden = false;
                const machines = document.querySelectorAll('[data-project-catalog-servers] option');
                server.dataset.currentServerName = Array.from(machines).find(el => el.value === p.server)?.textContent || '';
            }
        }
        if (p.stop) {
            const action = form.querySelector('[data-composer-running]');
            const stop = control('stop');
            stop.setAttribute('hx-post', p.stop);
            action.replaceChildren(stop);
            Object.assign(action.dataset, {composerRunning:'true', activeTurnId:p.turn, composerStopEndpoint:p.stop});
            if (p.turn) {
                const input = document.createElement('input');
                Object.assign(input, {type:'hidden', name:'expected_turn_id', value:p.turn});
                form.append(input);
            }
        }
        return root;
    }
    function connect(element, root) {
        if (root.parentNode !== element) element.replaceChildren(root);
        const runtime = root.querySelector('[id^=task-thread-runtime-]');
        const server = root.querySelector('[data-task-server-switch]');
        window.ovBindTaskBreadcrumb(root);
        if (server) window.ovBindTaskServer(server);
        window.ovInitChatComposer(root.querySelector('form.chat-input-container'));
        window.ovBindTaskEvents(runtime);
        window.ovBindTaskTranscript(runtime);
        window.ovBindTaskPage(root);
        window.ovBindTaskWorkspace(root);
        const detail = {target:element, elt:root};
        window.htmx.trigger(element, 'htmx:afterSwap', detail);
        window.htmx.process(root);
        window.htmx.trigger(root, 'htmx:load', detail);
        window.htmx.trigger(element, 'htmx:afterSettle', detail);
    }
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
        prepare, showInspectorLayout, showOpeningPickers, taskModelLabel,
        handlesLiveEvent(data, type) {
            if (executionQuestion(data, type)) return Array.from(notifications.values()).some(pane => matches(pane, data, type));
            const pane = notifications.get(data.task_id);
            return !!pane && matches(pane, data, type) && eventTypes.has(type);
        },
        create(host) {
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
            let disposed = false, suspended = false, focusedTaskID = null, selection = null, viewStates = {};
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
            // Only the focused pane reserves inspector space. Keep its shell inert and
            // defer panel requests until the task controller has verified the owner.
            function clearLoadingPanel(pane) {
                pane.releasePanel?.();
                pane.releasePanel = null;
            }
            function layoutLoadingPanel(pane) {
                clearLoadingPanel(pane);
                const id = pane.ref.task_id;
                if (pane.loaded || pane.element.hidden || id !== focusedTaskID) return;
                const root = pane.element.querySelector(':scope > [inert]');
                const panel = root?.querySelector('[data-side-panel]');
                if (!panel) return;
                const tabs = Array.from(panel.querySelectorAll('[role="tab"]'));
                let tab = tabs.find(el => el.dataset.tab === viewStates[id]);
                if (!tab) {
                    try {
                        if (localStorage.getItem('task-inspector-open-' + id) !== 'true') return;
                        const saved = localStorage.getItem('task-inspector-tab-' + id);
                        tab = tabs.find(el => el.dataset.tab === saved) || tabs[0];
                    } catch (_) { return; }
                }
                const section = panel.querySelector('[data-deferred-panel="' + tab.dataset.tab + '"]');
                tab.setAttribute('aria-selected', 'true');
                tab.classList.add('tab-active');
                section.classList.remove('hidden');
                showInspectorLayout(section);
                panel.hidden = false;
                const layout = window.createSidePanel({root, panel, storageKey:'task-inspector-width'});
                pane.releasePanel = () => {
                    layout.destroy();
                    panel.hidden = true;
                    section.textContent = '';
                    section.classList.add('hidden');
                    tab.setAttribute('aria-selected', 'false');
                    tab.classList.remove('tab-active');
                };
            }
            function onFocus(event) {
                const root = event.detail?.root;
                const pane = panes.get(root?.dataset.taskId);
                if (!disposed && pane && !pane.element.hidden && pane.element.contains(root)) {
                    const previous = panes.get(focusedTaskID);
                    if (previous && previous !== pane) clearLoadingPanel(previous);
                    focusedTaskID = pane.ref.task_id;
                }
            }
            // Keep pending loads in sync with user intent. Inspector toggles and
            // view navigation also select a task, without firing focusin.
            host.addEventListener('task-workspace-focus', onFocus);
            host.addEventListener('task-pane-history', onFocus);
            function setPaneHidden(pane, hidden) {
                if (pane.element.hidden === hidden) return;
                if (hidden) {
                    clearLoadingPanel(pane);
                    // An explicitly open tab still owns its initial request. retain()
                    // immediately discards and aborts incomplete sidebar panes.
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
                    deferTiming: !!pane.element.querySelector('[data-deferred-panel="details"]'),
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
                clearLoadingPanel(pane);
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
            function mount(pane, html, cloned = false) {
                if (typeof html !== 'string') connect(pane.element, html);
                else if (cloned) {
                    const template = document.createElement('template');
                    template.innerHTML = html;
                    connect(pane.element, template.content.firstElementChild);
                } else window.htmx.swap(pane.element, html, {swapStyle: 'innerHTML', settleDelay: 0});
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
                const messages = (template.content || template).querySelector('[data-chat-transcript]');
                if (!messages || messages.hasAttribute('data-prompt-history')) {
                    cache.pages.delete(key);
                    return;
                }
                if (messages.querySelectorAll(':scope > [data-execution-pair]').length > 5) {
                    if (!template.content) return;
                    if (!window.pruneChatExecutionWindow) return;
                    messages.dataset.windowLimit = '5';
                    window.pruneChatExecutionWindow(messages);
                    html = template.innerHTML;
                }
                const executionIDs = Array.from(messages.querySelectorAll('[data-execution-pair]'), pair => pair.dataset.execId);
                cache.pages.set(key, {html, cloned:!!template.dataset?.paneClone, time:Date.now(), sources:[], virtual:[], executionIDs,
                    threadKey:cache.threadKey(ref.project_id, ref.task_id),
                    runKeys:executionIDs.map(id => cache.runKey(ref.project_id, id))});
                cache.sweep();
            }
            async function load(pane, retryIncomplete = true, onLoadFailure = null) {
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
                let cached = cache?.pages.get(key);
                if (cache && cached && cached.threadKey !== cache.threadKey(pane.ref.project_id, pane.ref.task_id)) {
                    cache.pages.delete(key);
                    cached = null;
                }
                // Retry incomplete refreshes on the next visit, keeping the editor mounted.
                pane.refreshPending = pane.loaded || !!cached;
                const memory = !pane.loaded && !cached && paneTemplate && cache?.restorePane?.(pane.ref);
                const boardTask = () => window.openVibelyTasks?.tasks.get(pane.ref.task_id);
                const initialTask = boardTask();
                let reconcilePanels;
                try {
                    if (pane.loaded) {
                        // Retry an interrupted refresh without remounting the editor.
                        const root = pane.element.querySelector('[data-task-workspace-root]');
                        reconcilePanels = window.openVibelyTaskWorkspaces.get(root)?.preparePanelRefresh();
                    } else if (cached) {
                        cached.time = Date.now();
                        reconcilePanels = mount(pane, cached.html, cached.cloned)?.preparePanelRefresh();
                    } else if (memory) {
                        pane.refreshPending = true;
                        reconcilePanels = mount(pane, instantiate(pane, memory))?.preparePanelRefresh();
                    }
                    let shell;
                    const showPending = () => {
                        if (!pane.loaded && !shell) shell = showLoading(pane, initialTask);
                    };
                    const preview = pane.element.querySelector('[data-task-thread-view]');
                    const previewModel = cached || memory
                        ? preview?.querySelector('.chat-model-select')?.dataset.currentValue
                        : preview?.dataset.taskAgent || 'auto';
                    let html, snapshot;
                    if (document.readyState === 'loading' && !window.ovInitChatComposer) {
                        showPending();
                        await new Promise(resolve => document.addEventListener('DOMContentLoaded', resolve, {once:true}));
                        if (disposed || request.signal.aborted) return;
                    }
                    const scripts = window.ovInitChatComposer && window.cleanAssistantMessages && window.ovModelPicker
                        ? document.querySelector('script[data-chat-version]')?.dataset.chatVersion : '';
                    const bootstrap = paneTemplate && window.ovInitChatComposer && (!pane.loaded || pane.element.querySelector('[data-pane-clone]'));
                    if (bootstrap) {
                        try {
                            const reply = window.openVibelyLive?.paneSnapshot?.(pane.ref, 'open', {}, request.signal);
                            if (reply) {
                                showPending();
                                snapshot = await reply;
                            }
                        }
                        catch (_) { /* Retry through the task route, including move handoffs. */ }
                        if (disposed || request.signal.aborted || !pane.element.isConnected) return;
                    }
                    if (!snapshot) {
                        let response;
                        const previous = bundle;
                        try {
                            const headers = {'HX-Request':'true', 'X-Task-Pane':'1', 'X-OV-Pane-Blocks':previous?.key || 'init'};
                            if (bootstrap) headers['X-OV-Pane-Version'] = '2';
                            if (scripts) headers['X-OV-Chat-Scripts'] = scripts;
                            const pending = fetch(url, {signal: request.signal, headers, credentials:'same-origin'});
                            showPending();
                            response = await pending;
                        } catch (error) {
                            // A transport failure need not displace an already usable draft.
                            if (pane.loaded) return;
                            throw error;
                        }
                        if (disposed || request.signal.aborted || !pane.element.isConnected) return;
                        if (!response.ok) {
                            if (pane.loaded && response.status >= 500) return;
                            throw Object.assign(new Error('Conversation unavailable'), {status: response.status});
                        }
                        // A saved tab may have moved before its first mount. This fetch
                        // has no composer or HTMX afterRequest listener to follow it.
                        const moved = response.headers.get('X-Task-Location');
                        if (moved) {
                            cache?.pages.delete(key);
                            cache?.invalidatePane?.(cache.threadKey(pane.ref.project_id, pane.ref.task_id));
                            const target = /^\/tasks\/((?:r-[0-9a-f]{16}-)?[0-9a-f]{32})\?/.exec(moved)?.[1];
                            const source = response.headers.get('X-Task-Location-Source');
                            const project = response.headers.get('X-Task-Handoff-Project');
                            if (source === pane.ref.task_id && project && target && target.slice(-32) === source.slice(-32) &&
                                window.openVibelyTaskTabs?.moveTask(source, target, project)) return;
                            throw new Error('Conversation move could not be verified');
                        }
                        try {
                            const key = response.headers.get('X-OV-Pane-Blocks');
                            if (response.headers.get('X-OV-Pane-Version') === '2') snapshot = await response.json();
                            else if (!key) html = await response.text();
                            else {
                                const {parts, blocks} = await response.json();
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
                    }
                    if (disposed || request.signal.aborted || !pane.element.isConnected) return;
                    // Never serialize the temporary panel into the HTML cache.
                    clearLoadingPanel(pane);
                    if (snapshot) {
                        // A send, disconnect or live event can invalidate the preview
                        // while this request is in flight. Keep the active editor.
                        if ((cached && cache.pages.get(key) !== cached) || (memory && !memory.current())) return;
                        let p = snapshot.pane;
                        if (p?.task !== pane.ref.task_id || p.project !== pane.ref.project_id || !Array.isArray(p.messages)) throw Error('Invalid pane owner');
                        // A live edit can arrive after the server captured this window. Keep the
                        // newer assignment in both the composer and the remembered snapshot.
                        const latest = boardTask();
                        if (initialTask && latest) {
                            const changedModel = initialTask.model_id !== latest.model_id;
                            if (p.selection && (changedModel || initialTask.reasoning_effort !== latest.reasoning_effort ||
                                initialTask.service_tier !== latest.service_tier)) {
                                const agent = latest.model_id || 'auto';
                                p = {...p, model:agent === p.selection.agent_id ? p.model : latest.model_id || '',
                                    selection:{agent_id:agent, reasoning_effort:latest.reasoning_effort || '', service_tier:latest.service_tier || ''}};
                            } else if (!p.selection && (changedModel || (latest.model_auto && !initialTask.model_auto))) {
                                // An unchanged empty swarm assignment can still inherit a project default.
                                p = {...p, model:latest.model_id || ''};
                            }
                        }
                        if (!pane.loaded) {
                            const root = instantiate(pane, p, shell);
                            if (cache) savePane(cache, key, pane.ref, root, root.outerHTML);
                            mount(pane, root);
                        } else {
                            const view = pane.element.querySelector('[data-task-thread-view]');
                            if (view.dataset.threadRevision !== p.revision) {
                                cache?.pages.delete(key);
                                window.reconcileTaskThreadState?.(p.task);
                            }
                            const controller = window.openVibelyTaskWorkspaces.get(pane.element.querySelector('[data-task-workspace-root]'));
                            if (!pane.pendingTitle) controller?.applyTabTitle(p.title);
                            const picker = view.querySelector('.chat-model-select');
                            const choice = p.selection;
                            // Only replace the original preview, never a local choice made during the read.
                            if (picker && !choice && picker.dataset.currentValue === previewModel && previewModel !== (p.model || 'auto')) {
                                window.ovModelPicker?.applyTaskModel(picker, p.model || 'auto', '');
                            }
                            if (picker && choice && (picker.dataset.savedAgent !== choice.agent_id ||
                                picker.dataset.savedEffort !== choice.reasoning_effort || picker.dataset.savedTier !== choice.service_tier)) {
                                window.ovModelPicker?.applyTaskModel(picker, choice.agent_id, '', choice.reasoning_effort, choice.service_tier);
                            }
                        }
                        cache?.rememberPane?.(p);
                        pane.refreshPending = false;
                        return;
                    }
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
                        if (retryIncomplete) {
                            const retry = load(pane, false, onLoadFailure);
                            layoutLoadingPanel(pane);
                            return retry;
                        }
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
                    cache?.invalidatePane?.(cache.threadKey(pane.ref.project_id, pane.ref.task_id));
                    if (pane.loaded) {
                        clearPane(pane);
                        pane.loaded = false;
                    }
                    clearLoadingPanel(pane);
                    onLoadFailure?.(error?.status);
                    const message = document.createElement('p');
                    message.className = 'text-sm p-6';
                    message.setAttribute('role', 'alert');
                    message.textContent = 'This conversation could not be loaded.';
                    const retry = document.createElement('button');
                    retry.className = 'btn btn-sm btn-ghost';
                    retry.textContent = 'Retry';
                    retry.addEventListener('click', () => { load(pane); layoutLoadingPanel(pane); });
                    pane.element.replaceChildren(message, retry);
                } finally {
                    if (pane.request === request) {
                        pane.element.removeAttribute('role');
                        pane.element.removeAttribute('aria-label');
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
                        if (!pane.loaded || pane.request) pane.pendingTitle = title;
                        if (pane.loaded) window.taskWorkspaceFor(pane.element.querySelector('[data-task-workspace-root]'))?.applyTabTitle(title);
                    }
                },
                handoff(taskID, ref, tab) {
                    const pane = panes.get(taskID);
                    if (disposed || !pane) return;
                    panes.delete(taskID);
                    const cache = window.openVibelyThreadCache;
                    cache?.invalidatePane?.(cache.threadKey(pane.ref.project_id, taskID));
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
                    layoutLoadingPanel(next);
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
                            // Keep the last selection only for the lifetime of the sidebar row.
                            // The next pane response still owns the actual destination.
                            const selected = pane.element.querySelector('[data-composer-server]')?.dataset.currentValue;
                            const row = selected && taskRow(pane.ref.task_id);
                            if (row) row._ovTaskServerHint = selected;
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
                            const pending = load(pane, true, tab.onLoadFailure);
                            if (tab.onLoadEnd) pending.finally(tab.onLoadEnd);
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
                        const pane = panes.get(ref.task_id);
                        if (!pane.loaded) layoutLoadingPanel(pane);
                        const root = pane.element.querySelector('[data-task-workspace-root]');
                        if (root && (changedSelection || restoreViews) && views?.[ref.task_id]) window.openVibelyTaskWorkspaces.get(root)?.applyView(views[ref.task_id], ref.task_id === focusedTaskID);
                    }
                    window.openVibelyTaskWorkspaces.syncToggle(host);
                    for (const id of visibleIDs) window.openVibelyThreadPositions?.restore(panes.get(id).element);
                    // Returning to a mounted thread skips the composer's fragment initialization.
                    const rowSelected = document.activeElement?.dataset.taskListRow === focusedTaskID;
                    if (focused && (changedSelection || suspended || rowSelected)) {
                        window.openVibelyRequestComposerFocus?.({
                            root: focused, reason: 'workspace-tab', force: true,
                            trigger: document.activeElement?.closest('[data-workspace-tab]')
                        });
                    }
                    suspended = false;
                    return true;
                },
                reconnectTask(id) {
                    const pane = panes.get(id);
                    if (!pane) return;
                    if (suspended || pane.element.hidden) {
                        if (!pane.loaded) return discard(id);
                        pane.refreshPending = true;
                    } else if (!pane.loaded) {
                        // A cold launch offline has no editor yet. Retry just that pane.
                        load(pane);
                        layoutLoadingPanel(pane);
                    }
                },
                refreshVisible() {
                    for (const pane of panes.values()) {
                        if (!pane.element.hidden && pane.loaded && !pane.request) load(pane);
                    }
                },
                suspend() {
                    // Returning from a project page can select the same tab again.
                    suspended = true;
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
