// Typed task tabs extend the existing project strip; the strip remains the
// owner of pointer movement, animations, scrolling and project close guards.
(function () {
    'use strict';
    // Capture bare launch routes before the sidebar adds project_id. Explicit
    // Tasks links must retain their requested project, search and filters.
    const launch = new URLSearchParams(location.search);
    launch.delete('ov_org');
    const resumingOrganization = ['/tasks', '/organization'].includes(location.pathname) && launch.toString() === 'resume=organization';
    if (resumingOrganization) history.replaceState(history.state, '', location.pathname);
    const bareTasksLaunch = (resumingOrganization || !launch.size) && (location.pathname === '/tasks' || location.pathname === '/');
    const desktopLaunch = location.pathname === '/tasks/new' && !launch.size &&
        !document.referrer && document.documentElement.dataset.openvibelyRuntime === 'desktop';
    window.openVibelyInstallWorkspaceTabs = function (options) {
        const list = options.list, select = options.select;
        const projectPages = new Map();
        let suppressClick = false;
        let historyRequest = null;
        let parkedTabs = null;
        let boardRollback = null;
        function canRestoreBoard(board) {
            return board?.href === location.href && hostElement?.parentElement?.id === 'main-content';
        }
        // HTMX can handle Back before our popstate listener. Don't replace the parked board.
        function onHistoryLoad(event) {
            if (canRestoreBoard(boardRollback)) event.preventDefault();
            else if (event.type === 'htmx:historyCacheMiss') historyRequest = event.detail.xhr;
        }
        document.addEventListener('htmx:historyCacheMiss', onHistoryLoad);
        document.addEventListener('htmx:historyCacheHit', onHistoryLoad);
        let sidebarID = null;
        let pendingSidebarProject = null;
        function retainPanes(state = model.snapshot()) {
            host?.retain(state.tabs.flatMap(tab => (tab.tasks || []).map(ref => ref.task_id)), sidebarID);
        }
        let model, host = null, hostElement = null, rendering = false, restoring = false, mounting = false, structure = "";
        // Old browser history entries can still reference the source server.
        const workspaceKey = window.openVibelyWorkspacePrefix || '';
        const moves = new Map();
        try { for (const [id, target] of JSON.parse(sessionStorage.getItem(workspaceKey + 'workspace-task-moves') || '[]')) moves.set(id, target); } catch (_) {}
        const deletedTasks = new Set();
        try { for (const id of JSON.parse(sessionStorage.getItem(workspaceKey + 'workspace-deleted-tasks') || '[]')) if (typeof id === 'string') deletedTasks.add(id); } catch (_) {}
        function withoutDeleted(state) {
            if (!window.openVibelyWorkspaceTabs.validate(state)) return state;
            const clean = window.openVibelyWorkspaceTabs.create(state);
            for (const tab of state.tabs) for (const ref of tab.tasks || []) {
                const target = moves.get(ref.task_id);
                if (target) clean.moveTask(ref.task_id, target.task_id, target.project_id);
            }
            for (const tab of clean.snapshot().tabs) for (const ref of tab.tasks || []) if (deletedTasks.has(ref.task_id)) clean.close(tab.id, ref.task_id);
            return clean.snapshot();
        }
        function availableTabs(saved, available) {
            if (!available) return saved;
            const clean = window.openVibelyWorkspaceTabs.create(saved);
            for (const tab of saved.tabs) for (const ref of tab.tasks || []) {
                if (!available(ref.project_id)) clean.close(tab.id, ref.task_id);
            }
            const remaining = clean.snapshot();
            const removed = remaining.tabs.filter(tab => tab.kind === 'project' && !available(tab.project_id));
            // Open a fallback before closing the last project so valid tasks survive.
            const lostSelection = removed.some(tab => tab.id === remaining.selected);
            if (lostSelection || !remaining.tabs.some(tab => tab.kind === 'project' && available(tab.project_id))) {
                clean.openProject(options.project());
                if (!lostSelection) clean.select(remaining.selected);
            }
            for (const tab of removed) clean.close(tab.id);
            const state = clean.snapshot();
            return JSON.stringify(state) === JSON.stringify(saved) ? saved : state;
        }
        function initial() {
            let saved = window.openVibelyRecoveredProjectPreferences?.workspace_tabs;
            if (!saved) { try { saved = JSON.parse(document.documentElement.dataset.workspaceTabs || 'null'); } catch (_) {} }
            if (window.openVibelyWorkspaceTabs.validate(saved)) {
                const state = availableTabs(saved, options.available);
                if (state !== saved) persist(state);
                return state;
            }
            const ids = options.projects();
            if (!ids.length) ids.push(options.project());
            return {version: 1, selected: 'project:' + options.project(), tabs: ids.map(id => ({id: 'project:' + id, kind: 'project', project_id: id}))};
        }
        function persist(state) {
            document.documentElement.dataset.workspaceTabs = JSON.stringify(state);
            window.openVibelySaveProjectPreferences({workspace_tabs: state});
            queueMicrotask(() => window.openVibelySyncProjectLiveTabs?.());
        }
        function selected() { const state = model.snapshot(); return state.tabs.find(tab => tab.id === state.selected); }
        // A saved task belongs to a concrete project, even when its project tab
        // groups several machines. Keep offline references in the model so that
        // reordering, saving and reconnecting preserve their slots and partners.
        function taskRefs() { return model.snapshot().tabs.flatMap(tab => tab.tasks || []); }
        function missingProjects(catalog, refs) {
            const available = new Set(Array.from(catalog, option => option.value));
            const missing = new Set();
            for (const {project_id} of refs) {
                if (/^r-[0-9a-f]{16}-/.test(project_id) && !available.has(project_id)) missing.add(project_id);
            }
            return missing;
        }
        // As with project tabs, only hide offline tasks once the user leaves
        // the tab. A selected split keeps both editors, regardless of focus.
        function visibleTab(tab, activeID) {
            if (!tab?.tasks || !offline.size || tab.id === (activeID ?? selected().id)) return tab;
            const tasks = tab.tasks.filter(ref => !offline.has(ref.project_id));
            if (tasks.length === tab.tasks.length) return tab;
            if (!tasks.length) return null;
            return {...tab, kind:'task', tasks, focused_task_id:tasks[0].task_id};
        }
        function liveProjects() {
            return new Set(taskRefs().map(ref => ref.project_id).filter(id => !offline.has(id)));
        }
        function tabStructure(state) {
            const tabs = state.tabs.map(tab => [tab.id, tab.kind, tab.project_id, tab.tasks?.map(ref => ref.task_id)]);
            return JSON.stringify([offline.size ? state.selected : null, tabs]);
        }
        function changed(state) {
            if (parkedTabs) retainPanes(state);
            persist(state);
            queueMicrotask(() => window.dispatchEvent(new Event('openvibely-task-tab-selection')));
            const nextStructure = tabStructure(state);
            if (nextStructure !== structure) { structure = nextStructure; if (!rendering) decorate(); }
            else sync();
        }
        const seed = withoutDeleted(initial());
        if (!seed.tabs.some(tab => tab.id === seed.selected)) seed.selected = seed.tabs[0].id;
        model = window.openVibelyWorkspaceTabs.create(seed, changed);
        let offline = missingProjects(select.options, taskRefs());
        structure = tabStructure(seed);
        function label(ref) { return ref.title || 'Task'; }
        function decorate() {
            if (rendering || options.deferRender?.()) return;
            rendering = true;
            // On narrow web layouts the selector lives in the sidebar.
            const anchor = options.add?.parentNode === list ? options.add : null;
            list.querySelectorAll('[data-workspace-wrapper]').forEach(node => node.remove());
            const state = model.snapshot();
            for (const tab of state.tabs) {
                const entry = visibleTab(tab, state.selected);
                if (!entry || entry.kind === 'project') continue;
                const wrapper = document.createElement('div');
                wrapper.className = 'desktop-project-tab'; wrapper.dataset.workspaceWrapper = entry.id;
                const button = document.createElement('button');
                button.type = 'button'; button.setAttribute('role', 'tab'); button.dataset.workspaceTab = entry.id;
                button.dataset.ovTooltip = options.tabTooltip;
                button.setAttribute('aria-label', entry.tasks.map(label).join(' / '));
                if (entry.kind === 'split') button.className = 'workspace-paired-tab';
                for (const [index, task] of entry.tasks.entries()) {
                    const text = document.createElement('span'); text.textContent = label(task); button.append(text);
                    const close = document.createElement('button'); close.type = 'button';
                    close.dataset.closeWorkspaceTask = task.task_id;
                    close.setAttribute('aria-label', 'Close task tab: ' + label(task));
                    close.innerHTML = '<svg width="12" height="12" viewBox="0 0 12 12" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" aria-hidden="true"><path d="m3 3 6 6m0-6-6 6"/></svg>';
                    if (entry.kind === 'split' && index === 0) close.style.right = 'calc(50% + 2px)';
                    close.addEventListener('click', event => { event.stopPropagation(); closeTask(entry.id, task.task_id); });
                    wrapper.append(close);
                }
                wrapper.prepend(button); list.insertBefore(wrapper, anchor);
            }
            for (const tab of state.tabs) {
                const element = tab.kind === 'project'
                    ? Array.from(list.querySelectorAll('[data-project-tab]')).find(node => node.dataset.projectTab === tab.project_id)?.parentElement
                    : Array.from(list.querySelectorAll('[data-workspace-wrapper]')).find(node => node.dataset.workspaceWrapper === tab.id);
                if (element) list.insertBefore(element, anchor);
            }
            rendering = false;
            sync();
        }
        function sync(projectScope) {
            if (projectScope && selected().kind === 'project' && selected().project_id !== options.project()) model.openProject(options.project());
            const entry = selected();
            list.querySelectorAll('[role=tab]').forEach(button => {
                const active = entry.kind === 'project' ? button.dataset.projectTab === entry.project_id : button.dataset.workspaceTab === entry.id;
                button.setAttribute('aria-selected', String(active)); button.tabIndex = active ? 0 : -1;
                button.parentElement.dataset.selected = String(active);
            });
        }
        function rememberProject() {
            if (hostElement?.isConnected && (!sidebarID || pendingSidebarProject)) return;
            let page = new URL(location.href);
            if (window.isSettingsWorkspaceURL?.(page.href)) {
                // Settings already remembers the page underneath it, even on the first tab visit.
                const back = document.querySelector('[data-settings-back]')?.href;
                if (!back || window.isSettingsWorkspaceURL(back)) return;
                page = new URL(back);
                if (page.origin !== location.origin || page.searchParams.get('project_id') !== select.value) return;
            }
            if (page.searchParams.has('workspace_tab')) return;
            // The selector may already point to a project that is still loading.
            const project = window.openVibelyProjectTab(page.searchParams.get('project_id') || select.value);
            projectPages.set(project, page.pathname + page.search + page.hash);
        }
        const paneViews = new Map();
        const viewNames = new Set(['chat', 'changes', 'details', 'schedules', 'chaining', 'attachments', 'lifecycle', 'computer']);
        function viewKey(ref) { return workspaceKey + 'task-pane-view-' + ref.project_id + ':' + ref.task_id; }
        function viewsFor(entry, fromURL) {
            let requested = {};
            if (fromURL) { try { requested = JSON.parse(new URLSearchParams(location.search).get('pane_views') || '{}') || {}; } catch (_) {} }
            const result = {};
            for (const ref of entry.tasks) {
                let view = (fromURL && requested[ref.task_id]) || paneViews.get(viewKey(ref));
                if (!view) { try { view = sessionStorage.getItem(viewKey(ref)); } catch (_) {} }
                result[ref.task_id] = viewNames.has(view) ? view : 'chat';
                paneViews.set(viewKey(ref), result[ref.task_id]);
            }
            return result;
        }
        function rememberView(ref, view) {
            paneViews.set(viewKey(ref), view);
            try { sessionStorage.setItem(viewKey(ref), view); } catch (_) {}
        }
        function rememberSidebarView(root, tab) {
            if (!sidebarID || sidebarID !== root.dataset.taskId || !hostElement?.contains(root) || !viewNames.has(tab)) return;
            rememberView(host.reference(sidebarID), tab);
            return true;
        }
        document.addEventListener('task-pane-history', event => {
            const entry = selected(), root = event.detail.root;
            if (!hostElement?.contains(root) || !viewNames.has(event.detail.tab)) return;
            // Pinned tabs persist the return destination separately from the URL.
            const origin = host.origin(root.dataset.taskId);
            if (origin?.get('from') === 'swarm-diff' && !root.querySelector('[data-swarm-diff-return]')) {
                origin.delete('from');
            }
            if (rememberSidebarView(root, event.detail.tab)) return;
            if (!entry.tasks?.some(ref => ref.task_id === root.dataset.taskId)) return;
            event.preventDefault();
            if (restoring) return;
            const views = viewsFor(entry, false);
            views[root.dataset.taskId] = event.detail.tab;
            for (const ref of entry.tasks) rememberView(ref, views[ref.task_id]);
            model.select(entry.id, root.dataset.taskId);
            writeTabHistory(selected(), views, true);
        });

        window.parkWorkspaceTabs = (main, park) => {
            if (!hostElement || hostElement.parentNode !== main) return;
            host.suspend();
            sidebarID = null;
            retainPanes();
            parkedTabs = {page:park(main), element:hostElement};
            hostElement = null;
        };
        let pendingRefreshHost = null;
        function show(push, {restoreViews = false, followTask = false, sidebar = null, linkView = null, origin = null} = {}) {
            pendingRefreshHost = null;
            const entry = sidebar || selected();
            if (entry.kind === 'project') return false;
            // Updating a hidden split must not interrupt navigation in Settings.
            if (!hostElement?.closest('#settings-retained-workspace')) {
                rememberProject();
                window.openVibelyCancelPageNavigation?.();
                // A prior ordinary Back navigation may still be fetching its page.
                // It must not replace a subsequently restored task tab.
                historyRequest?.abort(); historyRequest = null;
            }
            const main = document.getElementById('main-content');
            if (!hostElement?.isConnected) {
                window.leaveProjectThreadForWorkspace?.(main);
                // A cached DOM copy cannot restore the host's controllers or subscriptions.
                mounting = true;
                try {
                    if (parkedTabs) {
                        if (main.childNodes.length) window.htmx.swap(main, '', {swapStyle:'innerHTML', settleDelay:0});
                        hostElement = parkedTabs.element;
                        parkedTabs.page.restore();
                        parkedTabs = null;
                        window.htmx.trigger(main, 'htmx:afterSwap', {target:main, _ovThreadRefresh:true});
                    } else {
                        window.htmx.swap(main, '<div data-workspace-tab-host hx-history="false"></div>', {swapStyle:'innerHTML', settleDelay:0});
                        hostElement = main.querySelector('[data-workspace-tab-host]');
                        host = window.openVibelyTaskPaneHost.create(hostElement);
                    }
                } finally { mounting = false; }
            }
            pendingSidebarProject = null;
            sidebarID = sidebar?.tasks[0].task_id || null;
            const views = viewsFor(entry, restoreViews);
            if (viewNames.has(linkView)) views[sidebarID || entry.focused_task_id || entry.tasks[0].task_id] = linkView;
            for (const ref of entry.tasks) rememberView(ref, views[ref.task_id]);
            host.show(entry, views, restoreViews || viewNames.has(linkView));
            if (origin) host.setOrigin(sidebarID || entry.focused_task_id || entry.tasks[0].task_id, origin);
            retainPanes();
            if (sidebar) {
                const url = new URL(sidebar.href, location.href);
                if (!url.searchParams.has('project_id')) url.searchParams.set('project_id', select.value);
                if (window.openVibelySharedProjects?.[url.searchParams.get('project_id')]) {
                    url.searchParams.set('task_project', sidebar.tasks[0].project_id);
                }
                const previousProject = new URLSearchParams(location.search).get('project_id');
                const state = {htmx:false, sidebarTask:{...sidebar.tasks[0], view:views[sidebarID]}};
                if (push && url.href !== location.href) {
                    // The initial full document has no HTMX state until its first navigation.
                    if (!history.state) history.replaceState({htmx:true}, '', location.href);
                    history.pushState(state, '', url);
                }
                else history.replaceState(state, '', url);
                syncSidebarProject(url, previousProject);
                window.dispatchEvent(new Event('openvibely-task-tab-selection'));
                return true;
            }
            const shown = writeTabHistory(entry, views, push, followTask);
            // Reveal selections without scrolling the strip on background updates.
            const activeTab = list.querySelector('[data-workspace-tab][aria-selected="true"]');
            if (activeTab) window.openVibelyScrollIntoPanel(activeTab, {container: list});
            return shown;
        }
        function syncSidebarProject(url, previousProject) {
            const project = url.searchParams.get('project_id');
            const resync = project !== select.value;
            if (resync) window.openVibelyRestoreWorkspaceProject();
            // A handoff can precede its catalog entry. Don't save the remote URL under the source project.
            if (!window.openVibelyProjectInScope(project, select.value)) {
                pendingSidebarProject = project;
                return;
            }
            pendingSidebarProject = null;
            if (resync || previousProject !== select.value) {
                window.dispatchEvent(new Event('openvibely-task-tabs-restored'));
            }
            projectPages.set(options.project(), url.pathname + url.search);
            window.openVibelyProjectTabsSync?.(false, true);
            window.syncSidebarActiveNavigation?.();
        }
        function updateTaskVisibility(catalog) {
            const previous = offline;
            const refs = taskRefs();
            offline = missingProjects(catalog, refs);
            const changed = id => previous.has(id) !== offline.has(id);
            if (![...previous, ...offline].some(changed)) return;
            for (const id of offline) {
                if (previous.has(id)) continue;
                validatingProjects.get(id)?.abort();
            }
            for (const ref of refs) {
                if (previous.has(ref.project_id) && !offline.has(ref.project_id)) host?.reconnectTask(ref.task_id);
            }
            // New subscriptions check for missed deletions on open. The active
            // project keeps its subscription while offline, so check it here.
            window.openVibelySyncProjectLiveTabs?.();
            const active = window._sidebarSSE?.command?.project_id;
            if (previous.has(active) && !offline.has(active)) revalidateProject(active);
            decorate();
        }
        window.addEventListener('openvibely-project-catalog-updated', event => {
            // The selector may retain a stale current option. Use the returned catalog.
            if (event.detail?.options) updateTaskVisibility(event.detail.options);
            // Let the catalog finish updating shared project groups first.
            queueMicrotask(() => {
                if (!pendingSidebarProject || !sidebarID || window.openVibelyNavigationSelectionURL?.()) return;
                const url = new URL(location.href);
                if (url.pathname !== '/tasks/' + encodeURIComponent(sidebarID) || url.searchParams.get('project_id') !== pendingSidebarProject) return;
                syncSidebarProject(url, select.value);
            });
        });
        function writeTabHistory(entry, views, push, followTask = false) {
            const focused = entry.tasks.find(ref => ref.task_id === entry.focused_task_id) || entry.tasks[0];
            // Explicit task selection follows its owner. Background changes keep the browsing project.
            let scope = select.value;
            const owner = focused.project_id;
            const followOwner = entry.kind === 'split' ? entry.tasks.every(ref => ref.project_id === owner) : followTask;
            if (followOwner && !window.openVibelyProjectInScope(owner, scope)) {
                const project = window.openVibelyProjectPage(window.openVibelyProjectTab(owner));
                if (Array.from(select.options).some(option => option.value === project)) scope = project;
            }
            const url = new URL('/tasks', location.origin);
            url.searchParams.set('project_id', scope);
            url.searchParams.set('workspace_tab', entry.id);
            url.searchParams.set('workspace_task', focused.task_id);
            url.searchParams.set('task_project', focused.project_id);
            url.searchParams.set('pane_views', JSON.stringify(views));
            if (window.workspaceNavigation?.updateRetainedURL?.(hostElement, url.pathname + url.search)) {
                sync();
                return true;
            }
            // A history entry identifies a destination. Only preferences own the strip layout.
            const historyState = {...history.state, htmx: false};
            delete historyState.workspaceTabs;
            delete historyState.sidebarTask;
            // The same pinned task can be visited from different breadcrumbs.
            const origin = host.origin(focused.task_id);
            if (origin?.has('from')) historyState.taskOrigin = {id: focused.task_id, params: origin.toString()};
            else delete historyState.taskOrigin;
            if (push && !restoring && location.href !== (window.openVibelyWorkspaceURL?.(url) || url.href)) history.pushState(historyState, '', url);
            else history.replaceState(historyState, '', url);
            if (scope !== select.value) {
                window.openVibelyRestoreWorkspaceProject();
                window.dispatchEvent(new CustomEvent('openvibely-task-tabs-restored'));
            }
            sync();
            return true;
        }
        function activate(id, taskID, push = true, linkView = null, origin = null) {
            if (offline.size) {
                const tab = visibleTab(model.snapshot().tabs.find(tab => tab.id === id));
                if (!tab || (taskID && !tab.tasks?.some(ref => ref.task_id === taskID))) return false;
                taskID ||= tab.focused_task_id;
            }
            if (!model.select(id, taskID)) return false;
            // Settings keeps the pane host connected inside a hidden workspace.
            if (hostElement?.isConnected) window.workspaceNavigation?.reveal?.(hostElement);
            return show(push, {followTask: true, linkView, origin});
        }
        function projectReturnPath(path) {
            // A promoted sidebar task already has an owner in the tab strip.
            // Do not open a second, standalone editor under its project tab.
            const task = path && /^\/tasks\/([^/]+)$/.exec(new URL(path, location.href).pathname);
            const id = task && decodeURIComponent(task[1]);
            if (path && !(id && (model.owner(id) || deletedTasks.has(id)))) return path;
            return '/tasks?project_id=' + encodeURIComponent(select.value);
        }
        function projectSelected(id) {
            const wasTask = selected().kind !== 'project';
            // Keep the displayed task selected until the project page replaces
            // its host. Cancelled and failed switches never reach afterSwap.
            if (!wasTask || !hostElement?.isConnected) model.openProject(id);
            else if (options.project() === id) {
                const path = projectReturnPath(projectPages.get(id));
                if (!restoreSidebarPage(path, true)) window.openVibelyNavigate(path);
                return true;
            }
            return false;
        }
        function visibleNeighbor(state) {
            // Check visibility before closing. Selecting a retained offline project
            // would make it appear available again.
            const projects = new Set(options.shown());
            const tabs = state.tabs.filter(tab => tab.kind !== 'project' || projects.has(tab.project_id))
                .map(tab => visibleTab(tab, state.selected)).filter(Boolean);
            const index = tabs.findIndex(tab => tab.id === state.selected);
            return tabs[index + 1] || tabs[index - 1];
        }
        function closeTask(id, taskID) {
            const state = model.snapshot();
            const wasSelected = state.selected === id;
            const neighbor = wasSelected && visibleNeighbor(state);
            if (!model.close(id, taskID, neighbor)) return;
            if (wasSelected && !neighbor && selected().id !== id) model.openProject('__all_projects__');
            if (!wasSelected || window.openVibelyNavigationSelectionURL?.()) {
                retainPanes();
                if (wasSelected) pendingRefreshHost = hostElement;
                return;
            }
            showAfterTabChange(!deletedTasks.has(taskID));
        }
        function availableProject() {
            const current = options.project();
            const shown = options.shown();
            return shown.includes(current) ? current : shown[0] || '__all_projects__';
        }
        function returnToAvailableProject() {
            const project = availableProject();
            model.openProject(project);
            const path = '/tasks?project_id=' + encodeURIComponent(window.openVibelyProjectPage(project));
            if (!window.workspaceNavigation?.updateRetainedURL?.(hostElement, path)) returnToPage(path);
        }
        function showAfterTabChange(explicitClose = false) {
            if (show(false, {followTask: explicitClose})) return;
            sidebarID = null;
            retainPanes();
            const projectID = options.project();
            const next = selected().project_id;
            if (!options.shown().includes(next)) return returnToAvailableProject();
            if (next !== projectID) {
                // Deletions and failed navigation return to the browsing project
                // only while its tab is still open.
                if (explicitClose || !options.projects().includes(projectID)) {
                    const path = projectPages.get(next) || '/tasks?project_id=' + encodeURIComponent(window.openVibelyProjectPage(next));
                    if (!window.workspaceNavigation?.updateRetainedURL?.(hostElement, path)) options.switchProject(next);
                    return;
                }
                model.openProject(projectID);
            }
            if (hostElement?.isConnected) {
                const path = projectReturnPath(projectPages.get(projectID));
                if (!window.workspaceNavigation?.updateRetainedURL?.(hostElement, path)) returnToPage(path);
            }
        }
        document.addEventListener('openvibely-navigation-selection', () => {
            if (!pendingRefreshHost || window.openVibelyNavigationSelectionURL?.()) return;
            // Let the swap or project-selector rollback finish first. Only a
            // retained or failed navigation still needs the old host updated.
            setTimeout(() => {
                if (!pendingRefreshHost || window.openVibelyNavigationSelectionURL?.()) return;
                const previous = pendingRefreshHost;
                pendingRefreshHost = null;
                if (previous === hostElement && previous.isConnected) showAfterTabChange();
            }, 0);
        });
        // A deletion or server move invalidates the identity captured at pointer-down.
        function invalidateDrag(taskID, tabID) {
            document.dispatchEvent(new CustomEvent('workspace-task-removed', {detail: {task_id: taskID, tab_id: tabID}}));
        }
        function staleDragRef(ref) {
            return offline.has(ref.project_id) || deletedTasks.has(ref.task_id) || moves.has(ref.task_id);
        }
        function deleteTask(data) {
            const owner = model.owner(data.task_id);
            const ref = owner?.tasks.find(ref => ref.task_id === data.task_id);
            if (ref && data.project_id && ref.project_id !== data.project_id) return false;
            for (const [projectID, page] of projectPages) {
                if (new URL(page, location.origin).pathname === '/tasks/' + encodeURIComponent(data.task_id)) projectPages.delete(projectID);
            }
            deletedTasks.add(data.task_id);
            invalidateDrag(data.task_id, owner?.id);
            try { sessionStorage.setItem(workspaceKey + 'workspace-deleted-tasks', JSON.stringify([...deletedTasks])); } catch (_) {}
            if (!owner) {
                const fromSchedule = host?.origin(data.task_id)?.get('from') === 'schedule';
                host?.discard(data.task_id);
                if (data.task_id === sidebarID) {
                    sidebarID = null;
                    const path = (fromSchedule ? '/schedule' : '/tasks') + '?project_id=' + encodeURIComponent(select.value);
                    if (!window.openVibelyNavigationSelectionURL?.() && !window.workspaceNavigation?.updateRetainedURL?.(hostElement, path)) returnToPage(path);
                    return true;
                }
                return false;
            }
            paneViews.delete(viewKey(ref));
            try { sessionStorage.removeItem(viewKey(ref)); } catch (_) {}
            closeTask(owner.id, data.task_id);
            host?.discard(data.task_id);
            return true;
        }
        const validatingProjects = new Map();
        async function revalidateProject(projectID) {
            if (offline.has(projectID)) return;
            const refs = taskRefs().filter(ref => ref.project_id === projectID);
            validatingProjects.get(projectID)?.abort();
            if (!refs.length) return;
            const request = new AbortController();
            validatingProjects.set(projectID, request);
            try {
                // TaskTabPresence bounds each lookup, not the number of open tabs.
                const batchSize = 128;
                for (let i = 0; i < refs.length && !request.signal.aborted; i += batchSize) {
                    await checkPresence(projectID, refs.slice(i, i + batchSize), request);
                }
            } catch (_) {
                // Retry on the next connection; retain tasks while unavailable.
            } finally {
                if (validatingProjects.get(projectID) === request) validatingProjects.delete(projectID);
            }
        }
        async function checkPresence(projectID, refs, request) {
            const query = new URLSearchParams({project_id: projectID});
            refs.forEach(ref => query.append('task_id', ref.task_id));
            const response = await (window.openVibelyJSON || ((_,path,options) => fetch(path,options)))('presence','/tasks/presence?' + query, {cache:'no-store', signal:request.signal});
            // Only an authorized, complete project check removes saved tabs.
            // Offline owners, permission errors and route 404s retain them.
            if (!response.ok) return;
            const result = await response.json();
            if (request.signal.aborted || !Array.isArray(result.missing)) return;
            if (result.titles) {
                const requested = new Map(refs.map(ref => [ref.task_id, ref]));
                // A live rename may have arrived while this request was in flight.
                refreshTitles(ref => ref.project_id === projectID && requested.has(ref.task_id) &&
                    requested.get(ref.task_id).title === ref.title && result.titles[ref.task_id]);
            }
            for (const ref of refs) {
                const id = ref.task_id;
                const target = result.moved?.[id];
                if (!target) {
                    if (result.missing.includes(id)) deleteTask(ref);
                    continue;
                }
                const owner = model.owner(id);
                if (!owner?.tasks.some(item => item.task_id === id && item.project_id === projectID)) continue;
                // A saved tab may never have mounted a composer in this session.
                const picker = Array.from(hostElement?.querySelectorAll('[data-task-server-switch]') || []).find(node => node.dataset.taskId === id);
                if (picker?._handoffInFlight) continue;
                picker?.dispatchEvent(new CustomEvent('task-move-recovered', {detail: target}));
                moveTask(id, target.task_id, target.project_id);
            }
        }
        window.addEventListener('sse-live-connected', event => {
            // Notification overflow keeps the socket open, so subscription onopen
            // does not run. Reconcile saved tabs for every owner, including hidden tabs.
            if (!event.detail?.reconciliation) return;
            for (const projectID of liveProjects()) revalidateProject(projectID);
        });
        function currentConversation() {
            const controller = window.openVibelyTaskWorkspaces.current();
            const roots = Array.from(document.querySelectorAll('#main-content :is([data-task-workspace-root], #task-detail-content)'));
            const active = controller ? roots.find(root => window.openVibelyTaskWorkspaces.get(root) === controller) : roots.find(root => !root.closest('[hidden], [inert]'));
            if (!active?.dataset.taskId || !active.dataset.projectId || active.closest('[hidden], [inert]') || !active.querySelector('[id^="tab-chat"]')?.getClientRects().length) return null;
            return {task_id: active.dataset.taskId, project_id: active.dataset.projectId};
        }
        let dropPreview = null;
        function clearDropPreview() { dropPreview?.remove(); dropPreview = null; }
        function splitPlacement(target, x) {
            const root = Array.from(document.querySelectorAll('#main-content [data-task-workspace-root]')).find(node => node.dataset.taskId === target.task_id && !node.closest('[hidden], [inert]'));
            if (!root) return null;
            const main = root.closest('#main-content');
            const bounds = main.getBoundingClientRect();
            const dock = root.querySelector('[data-side-panel]:not([hidden])[data-overlay="false"]');
            const width = ((dock?.getBoundingClientRect().left ?? bounds.right) - bounds.left) / 2;
            const side = x < bounds.left + width ? 'left' : 'right';
            return {main, bounds, side, width};
        }
        function previewDrop(task, x, y, destination) {
            const hit = document.elementFromPoint(x, y);
            const target = destination === undefined ? currentConversation() : destination;
            if (!task || !target || staleDragRef(task) || staleDragRef(target) || task.task_id === target.task_id || !hit?.closest('#main-content') || model.owner(target.task_id)?.kind === 'split') { clearDropPreview(); return; }
            const rect = splitPlacement(target, x);
            if (!rect) { clearDropPreview(); return; }
            if (!dropPreview) {
                dropPreview = document.createElement('div');
                dropPreview.setAttribute('aria-hidden', 'true');
                dropPreview.style.cssText = 'position:fixed;pointer-events:none;z-index:999;overflow:hidden';
                const highlight = document.createElement('div');
                highlight.style.cssText = 'height:100%;background:color-mix(in srgb,var(--color-primary,#818cf8) 16%,transparent)';
                dropPreview.append(highlight);
                document.body.append(dropPreview);
            }
            // Clip at the workspace edges only, keeping the center seam straight.
            const {bounds, side, width} = rect;
            const style = getComputedStyle(rect.main);
            Object.assign(dropPreview.style, {left: bounds.left+'px', top: bounds.top+'px', width: bounds.width+'px', height: bounds.height+'px',
                clipPath: style.clipPath, borderRadius: style.borderRadius});
            const highlight = dropPreview.firstElementChild;
            highlight.dataset.taskSplitPreview = side;
            highlight.style.width = width+'px';
            highlight.style.marginLeft = side === 'left' ? '0' : width+'px';
        }
        function drop(task, x, y, destination) {
            const hit = document.elementFromPoint(x, y);
            if (!task || !hit || staleDragRef(task)) return false;
            task = {task_id:task.task_id, project_id:task.project_id, title:task.title};
            let target = null;
            if (!hit.closest('#desktop-project-titlebar')) {
                if (!hit.closest('#main-content')) return false;
                target = destination === undefined ? currentConversation() : destination;
                if (target && staleDragRef(target)) return false;
            }
            return openTabOrSplit(task, target, target ? splitPlacement(target, x)?.side : undefined);
        }
        function openTabOrSplit(task, target, side) {
            return confirmNavigation(() => {
                // A task may have moved or been deleted while the dialog was open.
                if (staleDragRef(task) || (target && staleDragRef(target))) return false;
                const accepted = target ? model.combine(task, target, side) : model.openTask(task);
                if (accepted) show(false);
                return accepted;
            });
        }
        function openSidebar(row, push = true) {
            return selectSidebar(row.dataset.taskListRow, row.dataset.taskOwnerProject, row.href, push);
        }
        function confirmAutomationDiscard() {
            const builder = document.querySelector('[data-automation-yaml-builder]');
            if (!builder?.hasUnsavedAutomationChanges?.()) return null;
            return window.openVibelyConfirm('Discard unsaved automation changes and leave this page?')
                .then(confirmed => confirmed && builder.isConnected);
        }
        function confirmNavigation(navigate) {
            const confirmation = confirmAutomationDiscard();
            if (!confirmation) return navigate();
            // Claim the click synchronously so HTMX cannot navigate behind the modal.
            confirmation.then(confirmed => { if (confirmed) navigate(); });
            return true;
        }
        function taskLinkID(url) {
            if (url.origin !== location.origin || url.hash || url.pathname === '/tasks/archive') return false;
            const match = /^\/tasks\/([\w-]+)$/.exec(url.pathname);
            const orgs = url.searchParams.getAll('ov_org');
            if (orgs.length && (orgs.length !== 1 || orgs[0] !== document.documentElement.dataset.preferenceOrgId)) return false;
            const allowed = ['project_id', 'from', 'tab', 'ov_org', 'task_project'];
            if (url.searchParams.get('from') === 'automation') allowed.push('automation_id', 'automation_name');
            if (!match || [...url.searchParams.keys()].some(key => !allowed.includes(key))) return false;
            // Kanban child-task Logs links use the legacy name for Chat.
            if (url.searchParams.get('tab') === 'thread') url.searchParams.set('tab', 'chat');
            if (url.searchParams.has('tab') && !viewNames.has(url.searchParams.get('tab'))) return false;
            return match[1];
        }
        function openTaskLink(href, link = null) {
            const url = new URL(href, location.href);
            const id = taskLinkID(url);
            if (!id) return false;
            const ref = host?.reference(id) || model.owner(id)?.tasks.find(task => task.task_id === id);
            // Swarm workers are grouped under their lead and have no sidebar row.
            const live = window.openVibelyTasks;
            const project = ref?.project_id || document.querySelector('[data-task-list-row="' + CSS.escape(id) + '"]')?.dataset.taskOwnerProject ||
                (live?.scope === select.value && live.tasks.get(id)?.project_id) ||
                // A retained Workflow can be clickable before the live list switches projects.
                // Swarm relationships stay within the owning project of this pane.
                link?.closest('[data-swarm-workflow]')?.closest('[data-task-workspace-root]')?.dataset.projectId;
            if (!project) return false;
            const scope = url.searchParams.get('project_id');
            // Mentions name the task's own project even when the sidebar shows a shared project or All Projects.
            if (scope && !window.openVibelyProjectInScope(project, scope)) return false;
            if (scope && scope !== select.value && !(scope === project && model.owner(id))) return false;
            url.searchParams.set('project_id', window.openVibelyProjectInScope(project, select.value) ? select.value : project);
            return confirmNavigation(() => selectSidebar(id, project, url.href, true));
        }
        function selectSidebar(id, project, href, push, historyView = null, {onLoadFailure, onLoadEnd} = {}) {
            const params = new URL(href, location.href).searchParams;
            const linkView = params.get('tab') || historyView;
            const owner = model.owner(id);
            if (owner) return activate(owner.id, id, push, linkView, params);
            if (!project || !id || moves.has(id) || deletedTasks.has(id)) return false;
            if (hostElement?.isConnected) window.workspaceNavigation?.reveal?.(hostElement);
            if (selected().kind !== 'project' || selected().project_id !== options.project()) model.openProject(options.project());
            const ref = {task_id:id, project_id:project};
            return show(push, {linkView, origin:params, sidebar:{id:'sidebar:'+id, tasks:[ref], href, onLoadFailure, onLoadEnd}});
        }
        // Pinned and ordinary rows select the same pane. Only explicit tabs own strip entries.
        document.addEventListener('task-pointer-dragend', () => { suppressClick = true; setTimeout(() => { suppressClick = false; }, 0); });
        window.addEventListener('click', event => {
            if (event.defaultPrevented || event.button || event.ctrlKey || event.metaKey || event.altKey || event.shiftKey || window.isDragging || suppressClick) return;
            const row = event.target.closest('[data-task-list-row]');
            if (row) {
                if (!confirmNavigation(() => openSidebar(row))) return;
            } else {
                const link = event.target.closest('a[hx-get^="/tasks/"][hx-target="#main-content"]:not([target]):not([download])');
                if (!link || link.getAttribute('hx-get') !== link.getAttribute('href') || !openTaskLink(link.href, link)) return;
                // The intercepted click never reaches the menu's normal dismissal handler.
                const menu = window.kanbanDropdownForTarget?.(link);
                if (menu) window.closeKanbanMenu(menu, false);
            }
            event.preventDefault(); event.stopImmediatePropagation();
        }, true);
        document.addEventListener('task-pane-loaded', event => {
            const root = event.detail.root;
            const title = root?.querySelector('[data-openvibely-page-title]')?.dataset.openvibelyPageTitle;
            updateTitle(root, event.detail.task.task_id, title?.replace(/ - OpenVibely$/, ''));
        });
        document.addEventListener('task-workspace-title', event => {
            const {taskID, title} = event.detail || {};
            updateTitle(event.target.closest?.('[data-task-workspace-root]'), taskID, title);
        });
        function updateTitle(root, taskID, title) {
            if (root && root.dataset.taskId === taskID) setTaskTitle(root.dataset.projectId, taskID, title, root);
        }
        function setTaskTitle(projectID, taskID, title, source) {
            refreshTitles(ref => ref.project_id === projectID && ref.task_id === taskID && title, source);
        }
        function refreshTitles(getTitle, source) {
            const titles = new Map(), changedTabs = new Map();
            const state = model.snapshot();
            for (const tab of state.tabs) for (const ref of tab.tasks || []) {
                const title = getTitle(ref);
                if (typeof title !== 'string' || !title || ref.title === title) continue;
                ref.title = title;
                titles.set(ref.task_id, title);
                changedTabs.set(tab.id, tab);
            }
            if (!titles.size || !model.setTitles(titles)) return;
            // Protect both initial pane loads and cached summary requests from stale titles.
            if (!source) host?.applyTitles(titles);
            // Keep focus and pointer reordering intact while updating a whole batch.
            for (const button of list.querySelectorAll('[data-workspace-tab]')) {
                const tab = visibleTab(changedTabs.get(button.dataset.workspaceTab), state.selected);
                if (!tab) continue;
                button.setAttribute('aria-label', tab.tasks.map(label).join(' / '));
                tab.tasks.forEach((ref, index) => {
                    if (!titles.has(ref.task_id)) return;
                    const text = button.children[index];
                    if (text) text.textContent = ref.title;
                });
                for (const close of button.parentElement.querySelectorAll('[data-close-workspace-task]')) {
                    const title = titles.get(close.dataset.closeWorkspaceTask);
                    if (title) close.setAttribute('aria-label', 'Close task tab: ' + title);
                }
            }
        }
        document.addEventListener('task-workspace-focus', event => {
            const root = event.detail.root;
            const entry = selected();
            if (!hostElement?.contains(root) || !entry.tasks?.some(ref => ref.task_id === root.dataset.taskId) || entry.focused_task_id === root.dataset.taskId) return;
            model.select(entry.id, root.dataset.taskId);
            if (!restoring && new URLSearchParams(location.search).get('workspace_tab') === entry.id) {
                writeTabHistory(selected(), viewsFor(entry, false), false);
            }
        });
        document.addEventListener('htmx:afterSwap', event => {
            if (mounting || event.detail.target?.id !== 'main-content' || hostElement?.isConnected) return;
            // A GET of a tab URL returns the Tasks shell. Let the page swap
            // finish before mounting the same destination as a full load.
            const xhr = event.detail.xhr;
            if (xhr?.status === 200 && xhr.responseURL && new URL(xhr.responseURL).searchParams.has('workspace_tab')) {
                const generation = window.openVibelyNavigationGeneration?.();
                queueMicrotask(() => {
                    if (generation !== window.openVibelyNavigationGeneration?.() || hostElement?.isConnected) return;
                    restorePage();
                });
                return;
            }
            model.openProject(options.project());
        });
        function restorePage() {
            if (hostElement?.isConnected) return;
            const params = new URLSearchParams(location.search);
            if (params.has('workspace_tab')) restoreDestination(params);
            else model.openProject(options.project());
        }
        document.addEventListener('htmx:historyRestore', restorePage);
        function restoreDestination(params) {
            const oldID = params.get('workspace_task');
            const move = moves.get(oldID);
            const taskID = move?.task_id || oldID;
            const projectID = move?.project_id || params.get('task_project');
            const saved = history.state?.taskOrigin;
            const origin = new URLSearchParams(saved?.id === oldID ? saved.params : '');
            // A task may have been separated, paired elsewhere or moved since this visit.
            const owner = taskID && model.owner(taskID);
            if (owner) model.select(owner.id, taskID);
            else if (!taskID || deletedTasks.has(taskID)) {
                const tab = model.snapshot().tabs.find(tab => tab.tasks && tab.id === params.get('workspace_tab'));
                if (tab) model.select(tab.id);
                else return returnToPage('/tasks?project_id=' + encodeURIComponent(params.get('project_id') || select.value));
            } else {
                // The tab was closed. Visit the task as an ordinary project page.
                if (!projectID || /[\/?#]/.test(taskID) || /^\.{1,2}$/.test(taskID)) return;
                const url = new URL('/tasks/' + encodeURIComponent(taskID), location.origin);
                url.searchParams.set('project_id', projectID);
                // Restore only breadcrumb fields. The destination owns its project and view.
                for (const key of ['from', 'automation_id', 'automation_name']) {
                    if (origin.has(key)) url.searchParams.set(key, origin.get(key));
                }
                let view;
                try { view = JSON.parse(params.get('pane_views'))?.[oldID]; } catch (_) {}
                if (viewNames.has(view)) url.searchParams.set('tab', view);
                history.replaceState(history.state, '', url);
                window.openVibelyRestoreWorkspaceProject?.();
                if (selectSidebar(taskID, projectID, url.href, false)) {
                    window.dispatchEvent(new Event('openvibely-task-tabs-restored'));
                    return;
                }
                return returnToPage(url.pathname + url.search);
            }
            window.openVibelyRestoreWorkspaceProject?.();
            show(false, {restoreViews: true, origin: owner ? origin : null});
            window.dispatchEvent(new CustomEvent('openvibely-task-tabs-restored'));
        }
        function restoreSidebarPage(path, push) {
            const url = new URL(path, location.href);
            const id = taskLinkID(url);
            const scope = url.searchParams.get('project_id');
            if (!id || !scope || scope !== select.value) return false;
            const ref = host?.reference(id);
            if (ref && window.openVibelyProjectInScope(ref.project_id, scope)) {
                return selectSidebar(id, ref.project_id, url.href, push);
            }
            if (ref || !/^(?:r-[0-9a-f]{16}-)?[0-9a-f]{32}$/.test(id)) return false;
            // Let HTMX restore and refresh an existing standalone thread before
            // creating a cold sidebar pane for the same URL.
            if (!model.owner(id) && window.hasStandaloneThread?.(url.href)) return false;
            let project = scope;
            if (window.openVibelyIsAggregateProject(scope)) {
                // Older locations lack an owner. Only infer it for a unique copy on the task's machine.
                const machine = value => value.match(/^r-[0-9a-f]{16}-/)?.[0] || '';
                const copies = window.openVibelySharedProjects?.[scope]?.filter(copy => machine(copy) === machine(id));
                if (!copies?.length) return false;
                project = url.searchParams.get('task_project') || (copies.length === 1 ? copies[0] : null);
                if (!copies.includes(project)) return false;
            }
            const switchingProject = push && new URLSearchParams(location.search).get('project_id') !== scope;
            // Keep the outgoing board only until the cold task request settles.
            const main = document.getElementById('main-content');
            const board = switchingProject && !model.owner(id) && main.querySelector('#kanban-board')
                ? {href:location.href, page:window.parkThreadContent(main)} : null;
            const shown = selectSidebar(id, project, url.href, push, null, {
                onLoadFailure(status) {
                    if (sidebarID !== id || select.value !== scope || window.openVibelyNavigationSelectionURL?.()) return;
                    if (status === 404 || status === 410) {
                        returnToPage((project === scope ? '/chat' : '/tasks') + '?project_id=' + encodeURIComponent(scope));
                    } else if (switchingProject && history.state?.sidebarTask?.task_id === id) {
                        // Back restores the retained editor or the board in the previous project.
                        boardRollback = board;
                        history.back();
                        window.showToast?.('Could not switch projects. Try again.', 'failed');
                    }
                },
                onLoadEnd() {
                    if (board && boardRollback !== board) board.page.dispose();
                }
            });
            if (!shown) board?.page.restore();
            return shown;
        }
        function returnToPage(path) {
            if (restoreSidebarPage(path, false)) return;
            window.openVibelyNavigate(path, undefined, undefined, false, {replaceHistory:true}).catch(() => {});
        }
        window.addEventListener('popstate', event => {
            const url = new URL(location.href);
            const params = url.searchParams;
            const project = params.get('project_id');
            if (boardRollback) {
                const board = boardRollback;
                boardRollback = null;
                if (canRestoreBoard(board)) {
                    event.stopImmediatePropagation();
                    const main = hostElement.parentElement;
                    window.parkWorkspaceTabs(main, window.parkThreadContent);
                    board.page.restore();
                    window.openVibelyRestoreWorkspaceProject();
                    window.htmx.trigger(main, 'htmx:historyRestore', {path:location.pathname + location.search});
                    return;
                }
                board.page.dispose();
            }
            let ref = event.state?.sidebarTask;
            // HTMX can replace the outgoing sidebar state with {htmx:true} on project switches.
            if (!ref && event.state?.htmx && project) {
                const id = taskLinkID(url);
                const retained = id && host?.reference(id);
                if (id && (moves.has(id) || deletedTasks.has(id))) ref = {task_id:id};
                else if (retained && window.openVibelyProjectInScope(retained.project_id, project)) ref = retained;
            }
            if (ref && project && location.pathname === '/tasks/' + encodeURIComponent(ref.task_id) &&
                !hostElement?.closest('#settings-retained-workspace')) {
                // Resolve older visits before selecting a pane. The original task may no longer exist.
                const move = moves.get(ref.task_id);
                if (deletedTasks.has(move?.task_id || ref.task_id)) {
                    event.stopImmediatePropagation();
                    return returnToPage('/tasks?project_id=' + encodeURIComponent(project));
                }
                if (move) {
                    event.stopImmediatePropagation();
                    url.pathname = '/tasks/' + encodeURIComponent(move.task_id);
                    params.set('project_id', movedProjectScope(move.project_id, project));
                    return selectSidebar(move.task_id, move.project_id, url.href, false, ref.view);
                }
                // Restore the browsing scope before selecting the pane so Back and
                // Forward don't fall through to a second, standalone composer.
                const switching = project !== select.value;
                if (switching) window.openVibelyRestoreWorkspaceProject?.();
                if (project === select.value && selectSidebar(ref.task_id, ref.project_id, url.href, false, ref.view)) {
                    if (switching) window.dispatchEvent(new Event('openvibely-task-tabs-restored'));
                    event.stopImmediatePropagation();
                    return;
                }
            }
            if (!params.has('workspace_tab')) return;
            event.stopImmediatePropagation();
            // A retained workspace must first return through page navigation.
            if (window.workspaceNavigation?.navigate(location.href, false)) {
                // HTMX may already be fetching a history miss. Its response
                // would replace the restored workspace and its unsaved drafts.
                historyRequest?.abort(); historyRequest = null;
                return;
            }
            restoring = true;
            try { restoreDestination(params); } finally { restoring = false; }
        }, true);
        const menu = document.createElement('div');
        menu.className = 'ov-menu ov-menu-actions menu'; menu.setAttribute('role','menu');
        menu.setAttribute('popover','manual'); menu.style.cssText='position:fixed;margin:0;z-index:1000;min-width:180px';
        if (typeof menu.showPopover !== 'function') { menu.removeAttribute('popover'); menu.hidden=true; }
        document.body.append(menu);
        let menuSource=null;
        const menuController=window.ovMenuController.create({trigger:()=>menuSource,panels:[menu],
            isOpen:()=>menu.hasAttribute('data-menu-open'),
            open:point=>{ menu.hidden=false; menu.setAttribute('data-menu-open',''); menu.showPopover?.(); menu.style.left=Math.max(0,Math.min(point.x,innerWidth-menu.offsetWidth))+'px';menu.style.top=Math.max(0,Math.min(point.y,innerHeight-menu.offsetHeight))+'px';menu.querySelector('button')?.focus(); },
            close:()=>{ menu.hidePopover?.();menu.removeAttribute('data-menu-open');menu.hidden=true; }
        });
        function changeSplit(entry, change) {
            confirmNavigation(() => {
                // Either task may have closed while the discard dialog was open.
                const pair = model.owner(entry.tasks[0].task_id);
                if (pair?.id !== entry.id || pair.kind !== 'split' || !pair.tasks.some(task => task.task_id === entry.tasks[1].task_id)) return;
                model.select(entry.id);
                change(entry.id);
                show(false);
            });
        }
        function prepareTaskMenu(dropdown) {
            const marker = dropdown.querySelector('template[data-tab-task]');
            if (!marker) return;
            const menu = marker.parentElement;
            menu.querySelectorAll(':scope > [data-tab-group]').forEach(item => item.remove());
            const {tabTask, tabProject, tabTitle} = marker.dataset;
            const task = {task_id: tabTask, project_id: tabProject, title: tabTitle};
            const entry = visibleTab(model.owner(tabTask));
            if (!list.offsetWidth || !tabProject || staleDragRef(task) || entry?.kind === 'task') return;
            const target = currentConversation();
            const canSplit = !entry && target && target.task_id !== tabTask && !staleDragRef(target) && model.owner(target.task_id)?.kind !== 'split';
            const items = document.getElementById('task-tab-actions').content.cloneNode(true);
            items.querySelectorAll(entry ? '[data-tab-group="open"]' : '[data-tab-group="pair"]').forEach(item => item.remove());
            if (!canSplit) items.querySelector('[data-tab-group="split"]').remove();
            menu.prepend(items);
            dropdown.__runTaskTabAction = action => {
                if (entry) return changeSplit(entry, action === 'swap' ? model.swap : model.separate);
                if (model.owner(tabTask) || staleDragRef(task)) return;
                if (action === 'background') return model.openTask(task, undefined, true);
                if (action === 'open') return openTabOrSplit(task);
                if (canSplit && currentConversation()?.task_id === target.task_id) openTabOrSplit(task, target, action);
            };
        }
        function openMenu(button,x,y) {
            const entry = visibleTab(model.snapshot().tabs.find(tab => tab.id === button.dataset.workspaceTab));
            if (!entry) return;
            menuController.close(false); menuSource=button;menu.replaceChildren();
            function action(text, run) {
                const item = document.createElement('button');
                item.type = 'button';
                item.setAttribute('role', 'menuitem');
                item.textContent = text;
                // Opening a keyboard menu under a stationary pointer also fires pointerenter.
                item.addEventListener('pointermove', event => {
                    if ((event.movementX || event.movementY) && document.activeElement !== item) item.focus({preventScroll: true});
                });
                item.addEventListener('click', () => { menuController.close(false); run(); });
                menu.append(item);
            }
            if (entry.kind === 'split') {
                // The first item receives keyboard focus. Keep the pair intact by default.
                action('Swap sides', () => changeSplit(entry, model.swap));
                action('Separate tabs', () => changeSplit(entry, model.separate));
            }
            action('Close tab', () => closeTask(entry.id, entry.kind === 'task' ? entry.tasks[0].task_id : undefined));
            menuController.open({x,y});
        }
        menu.addEventListener('keydown',event=>{if (!['ArrowDown','ArrowUp'].includes(event.key)) return;event.preventDefault();const items=Array.from(menu.querySelectorAll('button'));items[(items.indexOf(document.activeElement)+(event.key==='ArrowDown'?1:items.length-1))%items.length].focus();});
        window.addEventListener('resize',()=>menuController.close(false));
        list.addEventListener('scroll',()=>menuController.close(false));
        // A normal Settings return reloads the shell. A retained editor instead
        // reveals the same host, which needs to mount any moved conversations.
        document.addEventListener('openvibely:workspace-restored', () => {
            if (hostElement?.isConnected && hostElement.hasAttribute('data-pending-task-move')) {
                hostElement.removeAttribute('data-pending-task-move');
                show(false);
            }
        });
        // A completed handoff also changes old history entries after the tab closes.
        function rememberMove(taskID, targetID, projectID, tabID) {
            const target = {task_id:targetID, project_id:projectID};
            moves.delete(targetID);
            for (const [id, prior] of moves) if (prior.task_id === taskID) moves.set(id, target);
            moves.set(taskID, target);
            invalidateDrag(taskID, tabID);
            try { sessionStorage.setItem(workspaceKey + 'workspace-task-moves', JSON.stringify([...moves])); } catch (_) {}
        }
        window.addEventListener('live-task-state', event => {
            const {tasks, snapshot} = event.detail;
            // Unmounted tabs have no conversation to recover a missed rename on reconnect.
            if (snapshot) refreshTitles(ref => {
                const task = tasks[ref.task_id];
                return task?.project_id === ref.project_id && task.title;
            });
            // A move on another device can happen while neither location has a tab.
            // Only a fresh task list entry can supersede the saved redirect, never a drag.
            if (!moves.size) return;
            for (const [id, previous] of [...moves]) {
                const task = tasks[id];
                if (task?.project_id && !tasks[previous.task_id] && !model.owner(previous.task_id)) {
                    transferStoredDraft(previous.task_id, id);
                    rememberMove(previous.task_id, id, task.project_id);
                }
            }
        });
        function transferStoredDraft(taskID, targetID) {
            // Mounted composers handle their own handoff, including filtering sent content.
            const pickers = Array.from(document.querySelectorAll('[data-task-server-switch]'));
            if (pickers.some(node => node.dataset.taskId === taskID)) return;
            const destination = pickers.find(node => node.dataset.taskId === targetID)?.closest('form');
            const input = destination?.querySelector('[name="message"]');
            const drafts = window._taskThreadDrafts ||= {};
            const from = 'task-thread-draft-' + taskID, to = 'task-thread-draft-' + targetID;
            const draftPrefix = workspaceKey + 'openvibely-';
            // A move notification can arrive after a reload, before either editor mounts.
            for (const key of [from, to]) {
                if (drafts[key] !== undefined) continue;
                try {
                    const saved = sessionStorage.getItem(draftPrefix + key);
                    if (saved !== null) drafts[key] = saved;
                } catch (_) {}
            }
            if (drafts[from] && !(input?.value || drafts[to])) {
                drafts[to] = drafts[from];
                delete drafts[from];
                try {
                    sessionStorage.setItem(draftPrefix + to, drafts[to]);
                    sessionStorage.removeItem(draftPrefix + from);
                } catch (_) {}
                if (input) {
                    input.value = drafts[to];
                    input.dispatchEvent(new Event('input', {bubbles: true}));
                }
            }
            // Pasted text can outlive the page, even before a composer has loaded.
            const pasteKey = id => 'openvibely-task-thread-attachments-' + id + '-pasted-text';
            const oldKey = pasteKey(taskID), newKey = pasteKey(targetID);
            const pastes = window._ovPasteDrafts ||= {};
            function read(key) {
                if (pastes[key]) return pastes[key];
                try { return JSON.parse(sessionStorage.getItem(workspaceKey + key) || '[]'); } catch (_) { return []; }
            }
            const items = read(oldKey), existing = read(newKey);
            if (!Array.isArray(items) || !items.length || !Array.isArray(existing) || existing.length) return;
            pastes[newKey] = items;
            try {
                sessionStorage.setItem(workspaceKey + newKey, JSON.stringify(items));
                sessionStorage.removeItem(workspaceKey + oldKey);
                delete pastes[oldKey];
            } catch (_) { /* In-memory drafts still work when session storage is unavailable. */ }
            destination?._refreshPastedTextDraft?.();
        }
        function movedProjectScope(projectID, scope) {
            return window.openVibelyProjectInScope(projectID, scope)
                ? scope : window.openVibelyProjectPage(window.openVibelyProjectTab(projectID));
        }
        function moveTask(taskID, targetID, projectID) {
            if (!taskID || !targetID || !projectID || taskID === targetID) return false;
            const source = model.owner(taskID);
            if (!source) {
                transferStoredDraft(taskID, targetID);
                rememberMove(taskID, targetID, projectID);
                host?.discard(taskID);
                if (sidebarID !== taskID) return true;
                const scope = movedProjectScope(projectID, select.value);
                return selectSidebar(targetID, projectID, '/tasks/' + encodeURIComponent(targetID) + '?from=tasks&project_id=' + encodeURIComponent(scope), false);
            }
            const alreadyOpen = model.owner(targetID);
            const wasSelected = selected().id === source.id;
            if (!model.moveTask(taskID, targetID, projectID)) return false;
            transferStoredDraft(taskID, targetID);
            rememberMove(taskID, targetID, projectID, source.id);
            const tab = model.owner(targetID);
            const ref = tab.tasks.find(item => item.task_id === targetID);
            if (!alreadyOpen) rememberView(ref, 'chat');
            const retained = hostElement?.closest('#settings-retained-workspace');
            // Recovery can retire the source while a project switch is loading.
            // As with deletion, redraw only if navigation leaves this host in place.
            if (retained || alreadyOpen || window.openVibelyNavigationSelectionURL?.()) host?.discard(taskID);
            if (wasSelected && !retained && hostElement?.isConnected && window.openVibelyNavigationSelectionURL?.()) {
                retainPanes();
                pendingRefreshHost = hostElement;
                return true;
            }
            if (retained || alreadyOpen) {
                // Release only the retired pane. Keep any existing destination intact.
                retainPanes();
                if (retained) hostElement.setAttribute('data-pending-task-move', '');
                else if (wasSelected && hostElement?.isConnected) return show(false);
            } else host?.handoff(taskID, ref, tab);
            if (wasSelected && hostElement?.isConnected) {
                const current = selected();
                writeTabHistory(current, viewsFor(current, false), false);
            }
            return true;
        }
        const api = {
            confirmAutomationDiscard, prepareTaskMenu, liveProjects,
            activateTab(tab) {
                const {workspaceTab, projectTab} = tab.dataset;
                const selectTab = () => workspaceTab ? activate(workspaceTab) : options.switchProject(projectTab);
                if (tab.getAttribute('aria-selected') === 'true') return selectTab();
                return confirmNavigation(selectTab);
            },
            moveTask, setTaskTitle, openSidebar, openTaskLink, restoreSidebarPage, rememberSidebarView,
            ownsPane: id => !!host?.reference(id),
            refreshVisible() { host?.refreshVisible(); },
            clearInactive() { host?.clearInactive(); },
            hasTask: id => !!model.owner(id),
            movedTask: id => moves.get(id),
            activateVisited(id) {
                const taskID = moves.get(id)?.task_id || id;
                const owner = model.owner(taskID);
                if (!owner) {
                    const row = document.querySelector('[data-task-list-row="' + CSS.escape(taskID) + '"]');
                    return !!row && openSidebar(row);
                }
                if (!activate(owner.id, taskID)) return false;
                const slot = Array.from(hostElement.querySelectorAll('[data-task-pane-slot]')).find(el => el.dataset.taskPaneSlot === taskID);
                const input = slot?.querySelector('[name="message"]');
                if (input?.offsetWidth) input.focus({preventScroll:true});
                return true;
            },
            decorate, sync, activate, projectSelected, projectReturnPath, currentConversation, drop, previewDrop, clearDropPreview, openMenu, deleteTask, revalidateProject,
            get selectedProject() { return selected().project_id; },
            get sidebarTaskID() { return sidebarID; },
            snapshot: () => model.snapshot(),
            task: id => model.snapshot().tabs.find(tab => tab.id === id && tab.kind === 'task')?.tasks[0],
            reconcileAvailability(available) {
                const saved = model.snapshot();
                const state = availableTabs(saved, available);
                if (state === saved) return;
                model = window.openVibelyWorkspaceTabs.create(state, changed);
                changed(state);
            },
            reconcileProjects(ids) {
                const state = model.snapshot();
                const old = new Map(state.tabs.filter(tab => tab.kind === 'project').map(tab => [tab.project_id, tab]));
                state.tabs = state.tabs.filter(tab => tab.kind !== 'project' || ids.includes(tab.project_id));
                for (const id of ids) if (!old.has(id)) state.tabs.push({id: 'project:' + id, kind: 'project', project_id: id});
                if (!state.tabs.some(tab => tab.id === state.selected)) state.selected = state.tabs.find(tab => tab.kind === 'project')?.id;
                if (window.openVibelyWorkspaceTabs.validate(state)) { model = window.openVibelyWorkspaceTabs.create(state, changed); persist(state); }
            },
            reorder() {
                const state = model.snapshot();
                const ordered = Array.from(list.querySelectorAll('[role=tab]')).filter(button => button.dataset.workspaceTab || Array.from(select.options).some(option => option.value === button.dataset.projectTab)).map(button => button.dataset.workspaceTab || state.tabs.find(tab => tab.project_id === button.dataset.projectTab)?.id).filter(Boolean);
                // Keep disconnected server projects in their saved slots.
                const visible = new Set(ordered); let index = 0;
                model.reorder(state.tabs.map(tab => visible.has(tab.id) ? ordered[index++] : tab.id));
            },
            restore() {
                const requested = new URLSearchParams(location.search).get('workspace_tab');
                if (!requested) {
                    // Only a fresh launch should substitute the saved tab for the list.
                    // Back/Forward can also cause a reload after a page-cache restore.
                    const navigation = performance.getEntriesByType('navigation')[0];
                    const launchPage = desktopLaunch || bareTasksLaunch;
                    if (launchPage && (!navigation || navigation.type === 'navigate') && show(false)) return;
                    model.openProject(options.project());
                    return;
                }
                restoreDestination(new URLSearchParams(location.search));
            }
        };
        window.openVibelyTaskTabs = api;
        window.openVibelySyncProjectLiveTabs?.();
        return api;
    };
})();
