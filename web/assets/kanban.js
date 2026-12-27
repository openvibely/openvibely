/* Column interactions share the board's existing selection and move pipeline. */
(function () {
    'use strict';
    const filters = new Map(), results = new Map();
    let pendingDelete = null;
    const column = name => document.querySelector('#kanban-board [data-kanban-category="' + name + '"]');
    const key = col => col.dataset.projectId + ':' + col.dataset.kanbanCategory;
    // Repository tabs stay stable when connecting a copy changes the board's page ID.
    const filterKey = col => (window.openVibelyProjectTab?.(col.dataset.projectId) || col.dataset.projectId) + ':' + col.dataset.kanbanCategory;
    const projectServer = id => id?.match(/^r-([0-9a-f]{16})-/)?.[1] || 'local';
    function boardServers(scope) {
        const members = window.openVibelySharedProjects?.[scope] || [scope];
        const ids = new Set(members.map(projectServer));
        const servers = new Map();
        const icons = document.getElementById('live-machine-icons')?.content;
        icons?.querySelectorAll('[data-server]').forEach(source => {
            const id = source.dataset.server;
            if (scope === '__all_projects__' || ids.has(id)) servers.set(id, source);
        });
        return servers;
    }
    const cards = col => Array.from(col.querySelectorAll('.card[data-task-id]'));
    const selection = () => window.kanbanSelection || new Set();
    const selectionModifier = /Mac|iPhone|iPad|iPod/.test(navigator.platform) ? 'Command' : 'Ctrl';
    function matches(data, filter) {
        if (filter.status && !filter.status.has(data.taskStatus) &&
            !(filter.status.has('goal-met') && data.taskGoalMet === 'true')) return false;
        if (filter.priority && !filter.priority.has(data.taskPriority)) return false;
        if (filter.tag && !filter.tag.has((data.taskTag || '').toLowerCase())) return false;
        if (filter.server && !filter.server.has(projectServer(data.taskOwnerProject))) return false;
        const merge = filter.merge;
        // Worktree cleanup clears the branch but preserves the merge status.
        if (!merge || merge.has(data.taskMerge)) return true;
        if (!data.taskBranch) return merge.has('none');
        return merge.has('unmerged') && data.taskMerge !== 'merged';
    }
    function syncFilterChoices(root, col, filter) {
        const category = col.dataset.kanbanCategory;
        root.querySelectorAll('[data-kanban-filter][data-value][data-column="' + category + '"]').forEach(button => {
            const selected = filter[button.dataset.kanbanFilter];
            button.setAttribute('aria-pressed', String(!!selected?.has(button.dataset.value)));
        });
        root.querySelectorAll('[data-filter-count][data-column="' + category + '"]').forEach(label => {
            const count = filter[label.dataset.filterCount]?.size;
            label.textContent = count || '';
            if (label.dataset.filterCount === 'server') {
                label.closest('li').hidden = boardServers(col.dataset.projectId).size < 2;
            }
        });
    }
    // Populate only the visible portal. Board tags remain usable offline and
    // selected tags stay removable even after the last matching card moves.
    document.addEventListener('ov-submenu-open', event => {
        const panel = event.target;
        const kind = panel.dataset.filterPanel;
        if (kind !== 'tag' && kind !== 'server') return;
        const col = column(panel.dataset.column);
        const input = panel.querySelector('[data-filter-search]');
        const list = panel.querySelector('[data-filter-options]');
        const empty = panel.querySelector('[data-filter-empty]');
        const options = new Map();
        const stateKey = filterKey(col);
        function addOption(label, value) {
            if (!value || options.has(value)) return;
            const button = textElement('button', label);
            button.className = 'ov-menu-option ov-menu-choice w-full';
            button.type = 'button';
            Object.assign(button.dataset, {column: panel.dataset.column, kanbanFilter: kind, value});
            button.setAttribute('aria-pressed', String(!!filters.get(stateKey)?.[kind]?.has(value)));
            button.onclick = () => window.kanbanSetFilter(button);
            list.appendChild(button);
            options.set(value, {button, label: label.toLowerCase()});
            return button;
        }
        function search() {
            const term = input.value.trim().toLowerCase();
            let found = false;
            for (const {button, label} of options.values()) {
                button.hidden = !label.includes(term);
                if (!button.hidden) found = true;
            }
            empty.hidden = found;
            panel.dispatchEvent(new Event('ov-submenu-content-change'));
        }
        input.oninput = search;
        input.onkeydown = e => {
            if (e.isComposing) return;
            const first = list.querySelector('button:not([hidden])');
            if (e.key === 'ArrowDown') { e.preventDefault(); first?.focus(); }
            if (e.key === 'Enter') { e.preventDefault(); first?.click(); }
        };
        if (kind === 'server') {
            panel.refreshServers = () => {
                const available = boardServers(col.dataset.projectId);
                if (available.size < 2) return closeChoiceMenu(panel);
                const focusedID = list.contains(document.activeElement) ? document.activeElement.dataset.value : null;
                options.clear();
                list.replaceChildren();
                for (const [id, source] of available) {
                    const button = addOption(source.dataset.serverName, id);
                    button.prepend(source.firstElementChild.cloneNode(true));
                }
                search();
                if (focusedID && document.activeElement === document.body) {
                    const row = options.get(focusedID)?.button;
                    (row && !row.hidden ? row : input).focus({preventScroll: true});
                }
            };
            panel.refreshServers();
            return;
        }
        const addTag = label => addOption(label, label.toLowerCase());
        addTag('Bug');
        addTag('Feature');
        const tags = cards(col.closest('#kanban-board')).map(card => card.dataset.taskTag).filter(Boolean);
        tags.sort((a, b) => a.localeCompare(b)).forEach(addTag);
        filters.get(stateKey)?.tag?.forEach(addTag);
        fetch('/api/tasks/tags?project_id=' + encodeURIComponent(col.dataset.projectId))
            .then(response => response.ok ? response.json() : [])
            .then(tags => {
                if (!panel.isConnected || !Array.isArray(tags)) return;
                tags.forEach(addTag);
                search();
            }).catch(() => { /* The board already supplied the available card tags. */ });
    });
    function reconcileServers(stateKey, scope) {
        const filter = filters.get(stateKey);
        if (!filter?.server) return;
        const available = boardServers(scope);
        for (const id of filter.server) {
            if (!available.has(id)) filter.server.delete(id);
        }
        if (available.size < 2 || !filter.server.size) delete filter.server;
        if (!Object.keys(filter).length) filters.delete(stateKey);
    }
    function catalogChanged() {
        const menu = document.querySelector('#kanban-board [data-kanban-menu-key^="column-"][data-kanban-menu-open="true"]');
        const openKey = menu && filterKey(menu.closest('[data-kanban-category]'));
        const selected = filters.get(openKey)?.server?.size;
        // Include saved filters on other tabs so reconnecting never revives a stale selection.
        for (const stateKey of filters.keys()) {
            reconcileServers(stateKey, stateKey.slice(0, stateKey.lastIndexOf(':')));
        }
        // Don't leave bulk actions open with a different set of targets.
        if (selected && selected !== filters.get(openKey)?.server?.size) closeChoiceMenu(menu);
        refresh();
        document.querySelector('[data-menu-submenu-portaled][data-filter-panel="server"]')?.refreshServers?.();
    }
    window.addEventListener('openvibely-project-catalog-updated', catalogChanged);
    document.addEventListener('servers-saved', catalogChanged);
    window.addEventListener('openvibely-task-scope-changed', () => queueMicrotask(catalogChanged));
    function searchTerm() {
        const input = document.querySelector('[data-kanban-search-input]');
        return input ? input.value.trim().toLowerCase() : '';
    }
    function matchesSearch(card, term) {
        if (!term) return true;
        const prompt = card.querySelector('[data-task-prompt]');
        return ((card.dataset.taskTitle || '') + ' ' + (prompt ? prompt.textContent : '')).toLowerCase().includes(term);
    }
    function scope(col) {
        const visible = cards(col).filter(card => !card.hidden);
        const selected = visible.filter(card => selection().has(card.dataset.taskId));
        return selected.length ? selected : visible;
    }
    function textElement(tag, text) {
        const el = document.createElement(tag); el.textContent = text; return el;
    }
    function currentColumn(batchKey) {
        return Array.from(document.querySelectorAll('#kanban-board [data-kanban-category]')).find(col => key(col) === batchKey);
    }
    function renderProgress(col) {
        if (!col) return;
        const host = col.querySelector('[data-kanban-progress]');
        if (!host) return;
        const batchKey = key(col), batch = results.get(batchKey);
        let view = host.kanbanProgressView;
        // Regrouping servers reuses the column under a different project ID.
        if (view && view.batchKey !== batchKey) {
            view.clear();
            view = null;
        }
        if (!batch) return;
        if (!view || view.batch !== batch) {
            const status = textElement('span', '');
            const progress = document.createElement('progress');
            const button = textElement('button', '');
            button.className = 'btn btn-xs btn-ghost';
            const clear = () => {
                if (!batch.running && results.get(batchKey) === batch) results.delete(batchKey);
                if (host.kanbanProgressView !== view) return;
                host.replaceChildren();
                host.kanbanProgressView = null;
            };
            button.onclick = () => {
                if (batch.running) { batch.stop = true; button.disabled = true; }
                else clear();
            };
            host.replaceChildren(button, status, progress);
            view = host.kanbanProgressView = { batchKey, batch, status, progress, button, clear };
        }
        view.status.textContent = (batch.stop && !batch.running ? 'Stopped · ' : '') + batch.label + ': ' + batch.done + '/' + batch.total + ' · ' + batch.success + ' succeeded · ' + batch.skipped + ' skipped · ' + batch.failed + ' failed';
        view.progress.hidden = !batch.running;
        view.progress.max = batch.total; view.progress.value = batch.done;
        view.button.textContent = batch.running ? 'Stop' : '×';
        view.button.disabled = batch.running && batch.stop;
        view.button.setAttribute('aria-label', batch.running ? 'Stop batch' : 'Dismiss results');
    }
    function refresh() {
        const term = searchTerm();
        const search = document.querySelector('[data-kanban-search]');
        let matched = 0;
        document.querySelectorAll('#kanban-board [data-kanban-category]').forEach(col => {
            const filter = filters.get(filterKey(col)) || {};
            const all = cards(col);
            all.forEach(card => {
                card.title = 'Select tasks (' + selectionModifier + '+click)';
                card.hidden = !matchesSearch(card, term) || col.dataset.kanbanCategory !== 'active' && !matches(card.dataset, filter);
                if (card.hidden) selection().delete(card.dataset.taskId);
            });
            const visible = all.filter(card => !card.hidden), selected = visible.filter(card => selection().has(card.dataset.taskId));
            all.forEach(card => {
                const chosen = selection().has(card.dataset.taskId);
                card.classList.toggle('task-selected', chosen);
                const label = card.querySelector('[data-kanban-checkbox]');
                if (label) { label.classList.toggle('hidden', !chosen); label.querySelector('input').checked = chosen; }
            });
            col.querySelectorAll('[data-kanban-select]').forEach(button => { button.textContent = selected.length ? 'Clear selection' : 'Select all'; button.disabled = !visible.length; });
            const noResults = col.querySelector('[data-kanban-no-results]');
            const zone = col.dataset.kanbanCategory === 'active' ? col.querySelector('[data-status="running"]') : col;
            const zoneCards = zone ? cards(zone) : [];
            const noMatch = zoneCards.every(card => card.hidden) && (zoneCards.length > 0 || all.length > 0 && !visible.length);
            if (noResults) noResults.hidden = !noMatch;
            col.querySelectorAll('[data-kanban-drop-hint]').forEach(hint => { hint.hidden = noMatch; });
            matched += visible.length;
            const count = col.querySelector('[data-kanban-count]');
            if (count) count.textContent = String(visible.length);
            const clear = col.querySelector('[data-kanban-clear]');
            if (clear) clear.classList.toggle('hidden', !Object.keys(filter).length);
            col.querySelectorAll('[data-kanban-action]').forEach(el => { el.disabled = !!window.kanbanBatchRunning || !visible.length; });
            syncFilterChoices(document, col, filter);
            renderProgress(col);
        });
        const status = search && search.querySelector('[data-kanban-search-status]');
        if (status) {
            const text = !term ? '' : matched ? matched + (matched === 1 ? ' task matches' : ' tasks match') : 'No matching tasks';
            if (status.textContent !== text) status.textContent = text;
        }
        // Checkbox, select-all and filter/search changes share this reconciliation.
        if (window.kanbanSyncSelection) window.kanbanSyncSelection();
    }
    window.kanbanRefresh = refresh;
    function closeChoiceMenu(button) {
        const dropdown = window.kanbanDropdownForTarget(button);
        window.closeKanbanMenu(dropdown, true);
    }
    window.kanbanSelectAll = button => {
        if (!button || button.disabled) return;
        const col = column(button.dataset.column); if (!col) return;
        const clear = cards(col).some(card => selection().has(card.dataset.taskId));
        window.kanbanClearSelection();
        if (!clear) cards(col).filter(card => !card.hidden).forEach(card => selection().add(card.dataset.taskId));
        refresh();
        closeChoiceMenu(button);
    };
    window.kanbanToggleCard = input => {
        const card = input.closest('.card[data-task-id]'), col = card.closest('[data-kanban-category]');
        if (Array.from(selection()).some(id => { const other = document.getElementById('task-' + id); return other && !col.contains(other); })) window.kanbanClearSelection();
        if (input.checked) selection().add(card.dataset.taskId); else selection().delete(card.dataset.taskId);
        refresh();
    };
    window.kanbanSetFilter = button => {
        const col = column(button.dataset.column); if (!col || col.dataset.kanbanCategory === 'active') return;
        const stateKey = filterKey(col);
        const filter = filters.get(stateKey) || {}, name = button.dataset.kanbanFilter;
        if (name === 'clear') filters.delete(stateKey);
        else {
            const selected = filter[name] || new Set();
            const value = button.dataset.value;
            if (value === undefined) {
                selected.clear();
                const input = button.closest('[data-filter-panel]')?.querySelector('[data-filter-search]');
                if (input) { input.value = ''; input.dispatchEvent(new Event('input')); input.focus(); }
            } else if (!selected.delete(value)) selected.add(value);
            if (selected.size) filter[name] = selected;
            else delete filter[name];
            if (Object.keys(filter).length) filters.set(stateKey, filter);
            else filters.delete(stateKey);
        }
        window.kanbanClearSelection(); refresh();
    };
    async function request(path, options, mode, taskID) {
        const response = await (mode && window.openVibelyJSON ? window.openVibelyJSON(mode,path,options,{task_id:taskID}) : fetch(path, options));
        if (response.redirected) throw new Error('Session changed. Reload the page.');
        if (await window.openVibelyPermissionErrors?.fetch(response)) { const error = new Error('Permission denied'); error.toastOnly = true; throw error; }
        const html = await response.text();
        let toast;
        try { toast = JSON.parse(response.headers.get('HX-Trigger') || '{}').openvibelyToast; } catch (_) {}
        if (!response.ok || toast && ['failed', 'error'].includes(toast.status)) throw new Error(toast && toast.message || 'Request failed (' + response.status + ')');
        return { html, toast, status: response.status };
    }
    window.confirmDeleteAllTasks = () => {
        const pending = pendingDelete; pendingDelete = null;
        const modal = document.getElementById('delete_all_tasks_confirm_modal');
        modal.__openVibelyDestructiveTrigger = null;
        modal.close();
        if (document.activeElement && document.activeElement.closest('.dropdown')) document.activeElement.blur();
        if (pending) window.kanbanBatch(pending.button, pending.targets);
    };
    window.kanbanBatch = async (button, confirmedTargets) => {
        if (window.kanbanBatchRunning || window._taskCardActionRequest) return;
        const col = column(button.dataset.column); if (!col) return;
        const action = button.dataset.kanbanAction, project = col.dataset.projectId;
        const targets = confirmedTargets || scope(col).map(card => ({ id: card.dataset.taskId, title: card.dataset.taskTitle, status: card.dataset.taskStatus, merge: card.dataset.taskMerge }));
        if (!targets.length) return;
        if (action === 'delete' && !confirmedTargets) {
            pendingDelete = { button, targets };
            window.openDestructiveConfirmDialog('delete_all_tasks_confirm_modal', 'delete_all_tasks_confirm_name', targets.length + ' tasks');
            return;
        }
        const batch = { label: button.textContent.trim(), total: targets.length, done: 0, success: 0, skipped: 0, failed: 0, lines: [], running: true, stop: false };
        const batchKey = key(col);
        // Batch fetches bypass the HTMX live-board request hook.
        const useLiveBoard = () => ['delete', 'cancel', 'run'].includes(action) &&
            window.openVibelyTasks?.scope === project &&
            window.openVibelyTasks?.isLiveView?.(col.closest('#kanban-board'));
        let acknowledged = true;
        results.set(batchKey, batch); window.kanbanBatchRunning = true;
        if (window.closeKanbanMenu) window.closeKanbanMenu(null, false);
        refresh();
        try {
            for (const task of targets) {
                if (batch.stop) break;
                try {
                    let path = '/tasks/' + encodeURIComponent(task.id), values = { project_id: project };
                    const git = ['merge', 'ff', 'squash', 'rebase', 'pr'].includes(action);
                    let skip = '';
                    if (git) {
                        const options = await request(path + '/card/merge-options?project_id=' + encodeURIComponent(project));
                        const doc = new DOMParser().parseFromString(options.html, 'text/html');
                        const control = doc.querySelector('[data-merge-type="' + action + '"]');
                        if (action === 'pr' && doc.querySelector('[data-has-pull-request="true"]')) skip = 'PR already exists';
                        else if (action !== 'pr' && task.merge === 'merged') skip = 'Already merged';
                        else if (!control || control.disabled) skip = 'Not eligible';
                        else {
                            path += '/worktree/' + control.dataset.mergeEndpoint;
                            values = { ...values, merge_source: 'task_card', merge_type: action, target_branch: control.dataset.targetBranch || '' };
                        }
                    } else if (action === 'run' && !['pending', 'failed', 'cancelled'].includes(task.status)) skip = 'Not runnable';
                    else if (action === 'cancel' && !['pending', 'queued', 'running', 'blocked'].includes(task.status)) skip = 'Already stopped';
                    if (skip) { batch.skipped++; batch.lines.push(task.title + ': ' + skip); }
                    else {
                        if (!git && action !== 'delete') path += '/' + action;
                        const headers = { 'HX-Request': 'true', 'Content-Type': 'application/x-www-form-urlencoded' };
                        const live = useLiveBoard();
                        if (live) {
                            headers['HX-Target'] = 'kanban-board';
                            headers['X-OpenVibely-Live-Board'] = '1';
                        }
                        const result = await request(path + '?project_id=' + encodeURIComponent(project), { method: action === 'delete' ? 'DELETE' : 'POST', headers, body: new URLSearchParams(values) }, live && ['run','cancel'].includes(action) && action, task.id);
                        if (!live || result.status !== 204) acknowledged = false;
                        batch.success++; batch.lines.push(task.title + ': ' + (result.toast ? result.toast.message : 'Done'));
                    }
                } catch (error) { batch.failed++; if (!error.toastOnly) batch.lines.push(task.title + ': ' + error.message); if (['merge', 'squash', 'rebase'].includes(action)) batch.stop = true; }
                batch.done++; renderProgress(currentColumn(batchKey));
            }
        } finally {
            batch.running = false; window.kanbanBatchRunning = false;
            window.kanbanClearSelection(); refresh();
            // The HTML board can satisfy Run's refresh with a deferred task event.
            const needsRefresh = window.dispatchEvent(new CustomEvent('kanban-refresh-unblocked', { cancelable: action === 'run' }));
            if (needsRefresh && batch.skipped !== batch.total && currentColumn(batchKey) && window.htmx &&
                (batch.failed || !acknowledged || !useLiveBoard())) refreshBoard(project);
        }
    };
    // HTMX queues overlapping requests with their target already resolved, so a refresh queued
    // behind another board swap would land on the replaced, detached board.
    let boardRefresh = null, queuedBoardRefresh = null;
    function refreshBoard(project) {
        if (boardRefresh) { queuedBoardRefresh = project; return; }
        boardRefresh = Promise.resolve(window.htmx.ajax('GET', '/tasks?project_id=' + encodeURIComponent(project), { target: '#kanban-board', select: '#kanban-board', swap: 'outerHTML' }))
            .catch(() => {})
            .then(() => {
                boardRefresh = null;
                if (queuedBoardRefresh === null) return;
                const next = queuedBoardRefresh; queuedBoardRefresh = null;
                refreshBoard(next);
            });
    }
    let searchTimer = 0;
    function applySearch() {
        window.kanbanClearSelection();
        refresh();
    }
    function setSearchOpen(search, open, focus = true) {
        const input = search.querySelector('[data-kanban-search-input]');
        if (!open && input.value.trim()) return false;
        search.dataset.open = String(open);
        search.querySelector('[data-kanban-search-toggle]').setAttribute('aria-expanded', String(open));
        input.tabIndex = open ? 0 : -1;
        if (open && focus) input.focus();
        return true;
    }
    document.addEventListener('openvibely:workspace-restored', event => {
        const saved = event.detail?.boardSearch;
        if (!saved || document.getElementById('tasks-page')?.dataset.projectId !== saved.projectID) return;
        const search = document.querySelector('[data-kanban-search]');
        if (!search) return;
        search.querySelector('[data-kanban-search-input]').value = saved.query;
        setSearchOpen(search, true, false);
        refresh();
    });
    document.addEventListener('mousedown', event => {
        const toggle = event.target.closest && event.target.closest('[data-kanban-search-toggle], [data-kanban-search-clear]');
        // Keep focus in the open input so the click handler, not focusout, decides whether to collapse.
        if (toggle && toggle.closest('[data-kanban-search]').dataset.open === 'true') event.preventDefault();
    });
    document.addEventListener('click', event => {
        const clear = event.target.closest && event.target.closest('[data-kanban-search-clear]');
        if (!clear) return;
        const input = clear.closest('[data-kanban-search]').querySelector('[data-kanban-search-input]');
        clearTimeout(searchTimer);
        input.value = '';
        refresh();
        input.focus();
    });
    document.addEventListener('click', event => {
        const toggle = event.target.closest && event.target.closest('[data-kanban-search-toggle]');
        if (!toggle) return;
        const search = toggle.closest('[data-kanban-search]');
        const open = search.dataset.open !== 'true';
        if (!setSearchOpen(search, open)) search.querySelector('[data-kanban-search-input]').focus();
        else if (!open) toggle.focus();
    });
    // iOS Safari keeps inputs focused when tapping blank space, so close on any outside press too.
    document.addEventListener('pointerdown', event => {
        const search = document.querySelector('[data-kanban-search][data-open="true"]');
        if (!search || search.contains(event.target)) return;
        const input = search.querySelector('[data-kanban-search-input]');
        if (setSearchOpen(search, false) && document.activeElement === input) input.blur();
    });
    document.addEventListener('focusout', event => {
        const search = event.target.closest && event.target.closest('[data-kanban-search]');
        if (search && !search.contains(event.relatedTarget)) setSearchOpen(search, false);
    });
    document.addEventListener('input', event => {
        if (!event.target.matches || !event.target.matches('[data-kanban-search-input]')) return;
        clearTimeout(searchTimer);
        // Search is local. Only coalesce edits when composition is in progress
        // or a large board makes updating every card on each key expensive.
        const board = document.getElementById('kanban-board');
        if (!event.isComposing && board && !board.getElementsByClassName('card').item(50)) applySearch();
        else searchTimer = setTimeout(applySearch, 150);
    });
    document.addEventListener('keydown', event => {
        if (event.key !== 'Escape' || !event.target.matches || !event.target.matches('[data-kanban-search-input]')) return;
        const search = event.target.closest('[data-kanban-search]');
        clearTimeout(searchTimer);
        event.target.value = '';
        refresh();
        setSearchOpen(search, false);
        search.querySelector('[data-kanban-search-toggle]').focus();
    });
    document.addEventListener('DOMContentLoaded', refresh);
    document.addEventListener('htmx:afterSwap', refresh);
    document.addEventListener('htmx:afterSettle', refresh);
    // History snapshots keep cards' hidden attributes but not the typed term, so resync from the restored (empty) input.
    document.addEventListener('htmx:historyRestore', () => {
        const search = document.querySelector('[data-kanban-search]');
        if (search) setSearchOpen(search, false);
        // A restored board can cover just one copy of a shared repository tab.
        document.querySelectorAll('#kanban-board [data-kanban-category]').forEach(col => {
            reconcileServers(filterKey(col), col.dataset.projectId);
        });
        refresh();
    });
    document.addEventListener('task-pointer-dragend', refresh);
    document.addEventListener('click', event => {
        if (!window.kanbanBatchRunning) return;
        const dropdown = window.kanbanDropdownForTarget && window.kanbanDropdownForTarget(event.target);
        if (dropdown && dropdown.closest('#kanban-board')) {
            event.preventDefault(); event.stopImmediatePropagation();
        }
    }, true);
})();
