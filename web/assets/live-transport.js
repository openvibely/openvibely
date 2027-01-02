// One transport owner per document (browser tab or native window). View cleanup
// releases subscriptions only. Computer subscriptions deliver authorized state snapshots.
(function () {
    'use strict';
    if (window.openVibelyLive) return;
    // All task surfaces consume a single ordered projection. Remote task IDs
    // already carry the server prefix used by navigation and mutations.
    const views = new WeakMap();
    const taskState = window.openVibelyTasks = {
        enabled: false, scope: '', sequence: 0, tasks: new Map(),
        get connected() { return connected; },
        isLiveView(target) {
            return connected && this.enabled && this.sequence > 0 && views.get(target)?.epoch === this.epoch;
        },
        begin(scope, enabled) {
            if (scope !== this.scope || !enabled) this.tasks.clear();
            this.enabled = enabled;
            this.scope = scope;
            this.sequence = 0;
        },
        accept(patch) {
            if (!this.enabled || patch.scope !== this.scope || patch.sequence <= this.sequence) return;
            if (!patch.snapshot && (!this.sequence || patch.sequence !== this.sequence + 1)) {
                this.refresh();
                return;
            }
            // A restarted owner can reset its read counter. Request a baseline
            // before accepting its new epoch, including its layout and toasts.
            const outdated = ([id, task]) => task.revision && this.tasks.get(id)?.revision > task.revision;
            if (!patch.snapshot && (Object.entries(patch.tasks).some(outdated) ||
                Object.entries(patch.positions || {}).some(entry => !this.tasks.has(entry[0]) || outdated(entry)))) {
                this.refresh();
                return;
            }
            if (patch.snapshot) {
                this.epoch = {};
                this.sorts = {backlog:sortOptions.backlog_sort || patch.backlog_sort,
                    completed:sortOptions.completed_sort || patch.completed_sort};
                for (const id of this.tasks.keys()) if (!Object.hasOwn(patch.tasks,id)) this.tasks.delete(id);
            }
            for (const id of patch.removed || []) this.tasks.delete(id);
            for (const [id, task] of Object.entries(patch.tasks)) {
                const prev = this.tasks.get(id);
                if (prev && Object.keys(prev).length === Object.keys(task).length &&
                    Object.keys(task).every(key => key === 'revision' || prev[key] === task[key])) {
                    prev.revision = task.revision;
                } else this.tasks.set(id, task);
            }
            for (const [id, position] of Object.entries(patch.positions || {})) {
                const task = {...this.tasks.get(id), ...position};
                this.tasks.set(id, task);
                // Category changes also affect the open task's execution label.
                if (position.category) patch.tasks[id] = task;
            }
            this.sequence = patch.sequence;
            window.dispatchEvent(new CustomEvent('live-task-state', {detail:patch}));
        },
        refresh() {
            if (!this.enabled) return;
            const entry = window._sidebarSSE;
            if (entry) send({...entry.command, op:'refresh_tasks'});
        },
        age,
        renderSwarmWorkflow,
        render(root,field) { return renderTasks(this,root,field); }
    };
    // The shell supplies inert controls. Bind IDs only in trusted template
    // attributes. User content always goes through textContent or dataset.
    function blueprint(name, id, owner, scope) {
        const content = document.getElementById('live-' + name).content.cloneNode(true);
        const values = {__task__:id, __owner__:owner, __scope__:scope};
        function bind(root) {
            for (const el of root.querySelectorAll('*')) {
                for (const attr of el.attributes) {
                    if (attr.value.includes('__')) attr.value = attr.value.replace(/__task__|__owner__|__scope__/g, key => values[key]);
                }
                if (el.content instanceof DocumentFragment) bind(el.content);
            }
        }
        bind(content);
        return content;
    }
    function label(parent, tag, text, classes) {
        const el = document.createElement(tag);
        el.className = classes;
        el.textContent = text;
        parent.append(el);
        return el;
    }
    function age(updated) {
        const seconds = (Date.now() - updated / 1000) / 1000;
        for (const [unit, suffix] of [[31536000,'y'],[604800,'w'],[86400,'d'],[3600,'h'],[60,'m']]) {
            if (seconds >= unit) return Math.floor(seconds / unit) + suffix;
        }
        return 'now';
    }
    // Shared project labels include the machine and sometimes a folder suffix.
    // Keep the original boundaries so repeated renames never rewrite a task title.
    const machineTitles = new WeakMap();
    function projectBadges(parent, task, row, scope) {
        if (scope === '__all_projects__' && task.project_name) {
            const suffix = ' · ' + (task.machine || 'Local');
            const name = task.project_name.endsWith(suffix) ? task.project_name.slice(0,-suffix.length) : task.project_name;
            const badge = label(parent, 'span', name, row ? '' : 'badge badge-outline badge-sm');
            if (row) {
                badge.dataset.taskListProject = task.project_id;
                badge.title = name;
                badge.style.cssText = 'max-width:40%;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-size:11px;opacity:.65';
            } else badge.dataset.projectLabel = '';
        }
        if (!task.machine) return;
        const badge = label(parent, 'span', '', row ? 'task-machine-badge' : 'inline-flex items-center self-center shrink-0 [&_svg]:w-3.5 [&_svg]:h-3.5');
        badge.tabIndex = 0;
        badge.dataset.tip = task.machine;
        badge.setAttribute('aria-label', task.machine);
        badge.dataset.taskMachine = task.project_id.split('-')[1];
        if (row && task.project_name) {
            const machineLabel = ' · ' + task.machine;
            const at = task.project_name.lastIndexOf(machineLabel);
            const suffix = task.project_name.slice(at + machineLabel.length);
            if (at >= 0 && (!suffix || suffix.startsWith(' ('))) {
                machineTitles.set(badge, {prefix: task.title + ' ' + task.project_name.slice(0, at) + ' · ', suffix});
            }
        }
        syncMachineBadge(badge);
    }
    function syncMachineBadge(badge) {
        const icons = document.getElementById('live-machine-icons').content;
        const source = icons.querySelector('[data-server="'+CSS.escape(badge.dataset.taskMachine)+'"]') || icons.firstElementChild;
        const name = source.dataset.serverName;
        let titleChanged = false;
        if (name && badge.dataset.tip !== name) {
            badge.dataset.tip = name;
            badge.setAttribute('aria-label', name);
            const title = machineTitles.get(badge);
            if (title) {
                badge.parentElement.dataset.taskListTitle = title.prefix + name + title.suffix;
                titleChanged = true;
            }
        }
        const icon = source.firstElementChild;
        if (!icon.isEqualNode(badge.firstElementChild)) badge.replaceChildren(icon.cloneNode(true));
        return titleChanged;
    }
    function refreshMachineBadges() {
        let changed = false;
        for (const badge of document.querySelectorAll('[data-task-machine]')) {
            if (syncMachineBadge(badge)) changed = true;
        }
        if (changed) window.dispatchEvent(new Event('task-list-titles-changed'));
    }
    window.addEventListener('openvibely-project-catalog-updated', refreshMachineBadges);
    // Name and icon edits can keep the same connection. Reuse the saved Settings response.
    document.addEventListener('servers-saved', () => {
        const icons = document.getElementById('live-machine-icons')?.content;
        if (!icons) return;
        for (const card of document.querySelectorAll('#servers-card-list [data-server-id]')) {
            const source = icons.querySelector('[data-server="'+CSS.escape(card.dataset.serverId)+'"]');
            const icon = card.querySelector('.server-card-icon svg');
            if (!source) continue;
            if (card.dataset.serverName) source.dataset.serverName = card.dataset.serverName;
            if (icon) source.replaceChildren(icon.cloneNode(true));
        }
        refreshMachineBadges();
    });
    // A chained lead has a parent ID but manages its own swarm.
    function isSwarmChild(task) {
        return task.swarm && task.swarm !== 'swarm_parent';
    }
    function swarmSummaryParts(children, dynamic) {
        const countIcon = status => children.filter(([,t]) => t.icon === status).length;
        const countStatus = status => children.filter(([,t]) => t.status === status).length;
        const workers = children.filter(([,t]) => t.swarm === 'worker').length;
        const done = countStatus('completed');
        const running = dynamic ? countIcon('running') : countStatus('running');
        const waiting = dynamic ? countIcon('blocked') + countIcon('queued') + countIcon('pending') : 0;
        const failed = dynamic ? countStatus('failed') : 0;
        const blocked = dynamic ? 0 : countStatus('blocked') + countStatus('failed');
        const parts = [
            {text: `${workers} worker${workers === 1 ? '' : 's'}`},
            {text: `${done}/${children.length} done`},
        ];
        if (running) parts.push({text: `${running} running`, cls: 'task-card-swarm-running'});
        if (waiting) parts.push({text: `${waiting} waiting`});
        if (failed) parts.push({text: `${failed} failed`, cls: 'task-card-swarm-failed'});
        if (blocked) parts.push({text: `${blocked} blocked`, cls: 'task-card-swarm-failed'});
        return parts;
    }
    function swarmProgress(children) {
        return swarmSummaryParts(children, true).map(p => p.text).join(' · ');
    }
    function swarmDetails(card, children) {
        if (!children.length) return;
        const details = document.getElementById('live-swarm').content.firstElementChild.cloneNode(true);
        const dynamic = children.some(([, t]) => t.shared_worker);
        const summaryText = details.querySelector('.task-card-swarm-summary-text');
        summaryText.replaceChildren();
        for (const [i, part] of swarmSummaryParts(children, dynamic).entries()) {
            if (i) {
                const sep = document.createElement('span');
                sep.className = 'task-card-swarm-sep';
                sep.setAttribute('aria-hidden', 'true');
                sep.textContent = ' · ';
                summaryText.append(sep);
            }
            const span = document.createElement('span');
            if (part.cls) span.className = part.cls;
            span.textContent = part.text;
            summaryText.append(span);
        }
        const icons = document.getElementById('live-task-icons').content;
        const list = details.lastElementChild;
        const template = list.firstElementChild;
        list.replaceChildren();
        for (const [id, t] of children) {
            const item = template.cloneNode(true);
            const iconKey = t.icon || 'pending';
            const sourceIcon = icons.querySelector('[data-task-state="' + CSS.escape(iconKey) + '"]') || icons.querySelector('[data-task-state="pending"]');
            if (sourceIcon) {
                const icon = sourceIcon.cloneNode(true);
                if (iconKey === 'queued' && t.status === 'pending' && t.icon === 'queued') icon.setAttribute('aria-label', 'Task state: ' + t.status_label);
                item.querySelector('[data-task-state-icon]').replaceWith(icon);
            }
            const role = t.swarm === 'integrator' ? 'merger' : t.swarm;
            item.querySelector('.task-card-swarm-title ov-task-title').textContent = role === 'worker' ? t.title : role[0].toUpperCase() + role.slice(1);
            const showDiff = !t.shared_worker && t.worktree_branch && ['running', 'completed', 'failed', 'blocked'].includes(t.status);
            if (!showDiff) item.querySelector('.task-card-swarm-actions')?.remove();
            for (const link of item.querySelectorAll('a')) {
                const path = link.getAttribute('href').replace('__task__', encodeURIComponent(id));
                link.setAttribute('href', path);
                link.setAttribute('hx-get', path);
            }
            list.append(item);
        }
        card.querySelector('.card-body').append(details);
    }
    // Live patches can change a child without resending the parent. Match
    // taskstate.swarmIconStatus using the current children in this snapshot.
    function taskIcon(task, children) {
        if (task.swarm !== 'swarm_parent' || !children.length || (task.status === 'running' && !task.worker_queued && children.some(([,child]) => child.shared_worker)) ||
            ['completed','cancelled','failed'].includes(task.status)) return task.icon;
        if (children.some(([,child]) => child.icon === 'running')) return 'running';
        if (children.some(([,child]) => ['running','pending','queued'].includes(child.status))) return 'queued';
        return task.status === 'blocked' ? 'blocked' : task.icon;
    }
    // Reconcile only the relationship links. A follow-up editor can be open
    // while a planner adds children or a sibling changes the parent's state.
    function renderSwarmWorkflow(section, id) {
        if (!this.enabled || !this.sequence || this.scope !== section.dataset.swarmWorkflow) return;
        const task = this.tasks.get(id);
        if (!task) return;
        const progress = section.querySelector('[data-swarm-progress]');
        const parentID = progress ? id : task.parent;
        const parent = this.tasks.get(parentID);
        if (!parent || parent.trashed_at || parent.project_id !== task.project_id || parent.swarm !== 'swarm_parent') return;
        const roles = {swarm_parent:'Swarm parent', planner:'Planner', worker:'Worker', reviewer:'Reviewer', merger:'Merger', integrator:'Merger'};
        const statuses = {running:'In progress', blocked:'Waiting', queued:'Queued', pending:'Pending'};
        const children = [];
        for (const entry of this.tasks) {
            const child = entry[1];
            if (!child.trashed_at && child.parent === parentID && isSwarmChild(child) && Object.hasOwn(roles, child.swarm) && child.project_id === parent.project_id) children.push(entry);
        }
        if (progress) {
            children.sort(swarmOrder);
            progress.textContent = swarmProgress(children);
        }
        const links = Array.from(section.querySelectorAll('a.inspector-summary'));
        const targets = progress ? children : [[parentID, parent]];
        for (const [index, [targetID, target]] of targets.entries()) {
            const href = '/tasks/' + encodeURIComponent(targetID) + '?project_id=' + encodeURIComponent(this.scope) + '&tab=chaining';
            let link = links[index];
            if (link?.getAttribute('href') !== href) {
                link = section.querySelector('template').content.firstElementChild.cloneNode(true);
                link.setAttribute('href', href);
                link.setAttribute('hx-get', href);
                if (links[index]) links[index].replaceWith(link);
                else section.append(link);
                window.htmx?.process(link);
            }
            const status = statuses[taskIcon(target, children)] || target.status_label;
            link.title = target.title;
            link.querySelector('[data-summary-title]').textContent = target.title;
            link.querySelector('[data-summary-timing]').textContent = roles[target.swarm] + ' · ' + status;
        }
        for (const link of links.slice(targets.length)) link.remove();
    }
    function swarmOrder(a,b) {
        return (a[1].swarm_index || 0)-(b[1].swarm_index || 0) || a[1].created-b[1].created;
    }
    function taskNodes(field, id, task, scope, lane, children, iconKey) {
        const row = field === 'row';
        const content = blueprint('task-'+field,id,task.project_id,scope);
        const el = content.firstElementChild;
        const menu = row ? el.nextElementSibling.content : el;
        if ((row ? task.category : lane) === 'active' || !row && ['running','pending'].includes(lane)) menu.querySelector('[hx-post$="/run"]').closest('li').remove();
        menu.querySelector('[data-tab-task]').dataset.tabTitle = task.title;
        if (task.status === 'running') {
            const edit = menu.querySelector('a[hx-get*="tab=details"]');
            const item = edit.closest('li');
            edit.replaceWith(blueprint('task-cancel-'+field,id,task.project_id,scope));
            menu.querySelector('li > [hx-delete]').closest('li').before(item);
        }
        const pin = menu.querySelector('[data-task-pin]');
        if (pin && task.pinned) {
            pin.setAttribute('hx-post','/tasks/'+encodeURIComponent(id)+'/unpin?project_id='+encodeURIComponent(task.project_id));
            pin.textContent = 'Unpin';
        }
        const icons = document.getElementById('live-task-icons').content;
        const icon = icons.querySelector('[data-task-state="'+CSS.escape(iconKey)+'"]').cloneNode(true);
        if (iconKey === 'queued' && task.status === 'pending' && task.icon === 'queued') icon.setAttribute('aria-label','Task state: '+task.status_label);
        el.querySelector('[data-task-state-icon]').replaceWith(icon);
        Object.assign(el.dataset,{taskStatus:task.status,taskCategory:task.category});
        const prompt = el.querySelector(row ? '[data-task-list-prompt]' : '[data-task-prompt]');
        if (task.prompt) (row ? prompt.content : prompt).textContent = task.prompt;
        else prompt.remove();
        if (row) {
            el.dataset.taskListTitle = task.title + (task.project_name ? ' '+task.project_name : '');
            el.dataset.taskUpdated = task.updated;
            el.querySelector('.task-list-title').textContent = task.title;
            if (scope !== task.project_id) {
                const url = '/tasks/'+encodeURIComponent(id)+'?from=tasks&project_id='+encodeURIComponent(scope);
                el.setAttribute('href',url);
                el.setAttribute('hx-get',url);
            }
            projectBadges(el,task,true,scope);
        } else {
            Object.assign(el.dataset,{taskTitle:task.title, taskTag:task.tag || '', taskPriority:task.priority, taskGoalMet:!!task.goal_met,
                taskMerge:task.merge_status, taskBranch:task.worktree_branch, displayOrder:task.order});
            el.querySelector('[data-task-title]').textContent = task.title;
            el.querySelector('[data-kanban-checkbox] input').setAttribute('aria-label','Select '+task.title);
            el.querySelector('[aria-label^="More actions"]').setAttribute('aria-label','More actions for '+task.title);
            const badges = el.querySelector('.task-card-title-link').parentElement.lastElementChild;
            projectBadges(badges,task,false,scope);
            const badge = (text, classes='badge-outline') => { if(text) label(badges,'span',text,'badge badge-sm '+classes); };
            if (task.parent) badge('Chained','badge-secondary');
            if (task.chain) badge('Chain','badge-accent');
            if (task.goal) badge('Goal','badge-primary badge-outline');
            if (task.swarm === 'swarm_parent') label(badges,'span','Swarm','badge badge-sm badge-accent badge-outline hidden').hidden = true;
            badge(task.model); badge(task.agent);
            badge(task.tag,task.tag === 'Bug' ? 'badge-error' : 'badge-primary');
            badge(['','Low','Normal','High','Urgent'][task.priority]);
            swarmDetails(el,children);
        }
        return Array.from(content.children);
    }
    function laneOf(t, row, children) {
        if (t.trashed_at || t.archived_at) return '';
        if (row && t.pinned) return 'pinned';
        if (row && t.parent || !row && isSwarmChild(t)) return '';
        if (t.category === 'scheduled') {
            if (row) return t.capacity || t.worker_queued || ['running','queued'].includes(t.status) ? 'active' : 'scheduled';
            if (!['running','queued'].includes(t.status) && !(t.status === 'pending' && (t.capacity || t.worker_queued))) return '';
        } else if (t.category !== 'active' && t.category !== 'backlog') return t.category;
        const busy = children.some(([,child]) => ['running','pending','queued'].includes(child.status));
        if (t.category === 'backlog') {
            if (t.swarm === 'swarm_parent' && t.status !== 'completed' && busy) return row ? 'active' : 'running';
            return 'backlog';
        }
        if (t.swarm === 'swarm_parent' && t.status === 'blocked' && !busy) return 'backlog';
        if (row) return t.category;
        if (t.restored_active) return 'pending';
        if (!['running','pending','queued','blocked'].includes(t.status)) return '';
        return !t.worker_queued && (busy || t.status === 'running') ? 'running' : 'pending';
    }
    function compareTasks(sort, a, b) {
        const [key,direction] = (sort || '').split('_');
        const sign = direction === 'desc' ? -1 : 1;
        const order = a.order-b.order || a.created-b.created;
        if (key === 'title') {
            const x=a.title.toLowerCase(), y=b.title.toLowerCase();
            return x === y ? order : sign*(x<y ? -1 : 1);
        }
        if (key === 'priority') return sign*(a.priority-b.priority || a.created-b.created || order);
        if (key === 'created' || key === 'completed') return sign*((a[key] || a.updated)-(b[key] || b.updated) || order);
        return order;
    }
    function groupFor(root, lane, scope, count) {
        const title = lane[0].toUpperCase()+lane.slice(1);
        let group = root.querySelector('[data-task-list-group="'+title+'"]');
        if (!count) { group?.remove(); return; }
        if (!group) {
            group = blueprint('task-group','', '',scope).firstElementChild;
            group.dataset.taskListGroup = title;
            group.open = lane === 'pinned' || lane === 'active' || lane === 'completed';
            group.querySelector('.task-list-group-label').textContent = title;
            root.append(group);
        } else if (group.dataset.taskListProjectScope !== scope) {
            // Reused groups must restore and save preferences under the incoming project.
            group.dataset.taskListProjectScope = scope;
        }
        const counter = group.querySelector('.task-list-count');
        if (counter.textContent !== String(count)) counter.textContent = count;
        const more = group.querySelector('[data-task-list-more]');
        more.dataset.taskListMore = count;
        more.hidden = count <= 3;
        return group.querySelector('.task-list-rows');
    }
    function renderTasks(state,root,field) {
        if (!state.enabled || !state.sequence || !root) return false;
        const row = field === 'row';
        const old = views.get(root);
        if (old?.sequence === state.sequence && old.epoch === state.epoch && old.sorts === state.sorts) return false;
        const slots = old?.slots || new Map();
        const lanes = new Map((row ? ['pinned','active','completed','backlog','scheduled'] : ['running','pending','backlog','completed']).map(key=>[key,[]]));
        const children = new Map();
        for (const [id,t] of state.tasks) {
            if (t.trashed_at || t.archived_at || !t.parent || !isSwarmChild(t)) continue;
            if (!children.has(t.parent)) children.set(t.parent,[]);
            children.get(t.parent).push([id,t]);
        }
        const visible = new Set();
        for (const [id,t] of state.tasks) {
            const kids = children.get(id) || [];
            const lane = laneOf(t,row,kids);
            if (!lanes.has(lane)) continue;
            visible.add(id);
            // Rows only need the derived icon. Avoid rebuilding them on child title edits.
            lanes.get(lane).push([id,t,row ? [] : kids,taskIcon(t,kids)]);
        }
        // A snapshot or live update can replace the focused title or swarm control.
        const focused = document.activeElement;
        const focusedTask = !row && root.contains(focused) && focused.matches('.task-card-title-link, .card-body > details summary, .card-body > details a')
            ? focused.closest('.card[data-task-id]')?.dataset.taskId : null;
        let initiallyExpanded;
        if (!old) {
            if (row) root.replaceChildren();
            else {
                // The user may have expanded server-rendered cards before the first snapshot.
                initiallyExpanded = new Set();
                for (const list of root.querySelectorAll('.card[data-task-id] .card-body > details[open]')) {
                    initiallyExpanded.add(list.closest('.card[data-task-id]').dataset.taskId);
                }
                root.querySelectorAll('.card[data-task-id],.category-drop-zone > .opacity-30').forEach(el=>el.remove());
            }
        }
        let changed = !old;
        for (const [id,slot] of slots) if (!visible.has(id)) {
            slot.nodes.forEach(node=>node.remove()); slots.delete(id); changed=true;
        }
        for (const [lane,items] of lanes) {
            const zone = row ? groupFor(root,lane,state.scope,items.length) : root.querySelector('.category-drop-zone[data-status="'+lane+'"],.category-drop-zone[data-category="'+lane+'"]');
            if (!zone) continue;
            items.sort((a,b)=>compareTasks(state.sorts[lane],a[1],b[1]));
            let cursor = zone.querySelector(row ? '.task-list-row' : '.card[data-task-id]');
            for (const [id,task,kids,iconKey] of items) {
                kids.sort(swarmOrder);
                let slot = slots.get(id);
                if (!slot || slot.task !== task || slot.iconKey !== iconKey || slot.lane !== lane || !root.contains(slot.nodes[0]) ||
                    kids.length !== slot.kids.length || kids.some((entry,i)=>entry[1] !== slot.kids[i][1])) {
                    const nodes = taskNodes(field,id,task,state.scope,lane,kids,iconKey);
                    if (kids.length && (initiallyExpanded?.has(id) || slot?.nodes[0].querySelector('.card-body > details[open]'))) {
                        nodes[0].querySelector('.card-body > details').open = true;
                    }
                    if (slot && cursor === slot.nodes[0]) cursor = slot.nodes.at(-1).nextElementSibling;
                    slot?.nodes.forEach(node=>node.remove());
                    slots.set(id,slot={task,lane,kids,nodes,iconKey});
                    zone.insertBefore(nodes[0],cursor);
                    if (row) nodes[0].after(nodes[1]);
                    window.htmx?.process(nodes[0]);
                    changed=true;
                } else if (cursor !== slot.nodes[0]) {
                    for (const node of slot.nodes) zone.insertBefore(node,cursor);
                    changed=true;
                }
                cursor = slot.nodes.at(-1).nextElementSibling;
            }
            if (!row && lane !== 'pending') {
                let hint = zone.querySelector('[data-kanban-drop-hint]');
                if (!items.length && !hint) hint = label(zone,'div','Drop tasks here','text-center py-4 opacity-30 text-sm');
                if (hint && items.length) hint.remove();
                else if (hint) hint.dataset.kanbanDropHint='';
            }
        }
        if (row) {
            if (visible.size) root.querySelector('.task-list-empty')?.remove();
            else if (!root.querySelector('.task-list-empty')) label(root,'div','No tasks yet.','task-list-empty');
            let prev = null;
            for (const lane of lanes.keys()) {
                const group = root.querySelector('[data-task-list-group="'+lane[0].toUpperCase()+lane.slice(1)+'"]');
                if (!group) continue;
                if (group.previousElementSibling !== prev) root.insertBefore(group,prev ? prev.nextElementSibling : root.firstElementChild);
                prev=group;
            }
        } else {
            if (old?.sorts !== state.sorts) {
                for (const lane of ['backlog', 'completed']) {
                    for (const button of root.querySelectorAll('[hx-post^="/tasks/'+lane+'/sort?"]')) {
                        const value = new URL(button.getAttribute('hx-post'), location.href).searchParams.get('sort');
                        const selected = value === state.sorts[lane];
                        button.setAttribute('aria-pressed', String(selected));
                        button.querySelector('[data-filter-check]').textContent = selected ? '✓' : '';
                    }
                }
            }
            const header = root.querySelector('[data-kanban-category="active"] > div:first-child > div:last-child');
            const hasActive = lanes.get('running').length || lanes.get('pending').length;
            if (header && !hasActive && header.childElementCount) header.replaceChildren();
            if (header && hasActive && !header.querySelector('[data-kanban-select]')) {
                header.append(blueprint('active-menu','','',state.scope));
                window.htmx?.process(header);
            }
        }
        if (focusedTask && document.activeElement === document.body) {
            const card = slots.get(focusedTask)?.nodes[0];
            const control = focused.matches('summary') ? card?.querySelector('.card-body > details summary')
                : Array.from(card?.querySelectorAll('.task-card-title-link, .card-body > details a') || [])
                    .find(link => link.href === focused.href);
            control?.focus({preventScroll:true});
        }
        views.set(root,{slots,sequence:state.sequence,epoch:state.epoch,sorts:state.sorts});
        return changed;
    }
    document.addEventListener('htmx:configRequest', event => {
        const cfg = event.detail;
        if (cfg?.verb === 'post' && typeof cfg.elt?.id === 'string' && cfg.elt.id.startsWith('task-thread-form')) {
            const view = cfg.elt.closest('#task-thread-view, [data-task-thread-view]');
            const suffix = view?.dataset.threadIdSuffix || '';
            if (cfg.elt.id !== 'task-thread-form' + suffix || cfg.target?.id !== 'task-thread-messages' + suffix) return;
            // Task panes receive their own queue events, even outside the sidebar project.
            const pane = suffix && window.openVibelyTaskPaneHost?.handlesLiveEvent({
                task_id: view.dataset.taskId, project_id: view.dataset.projectId
            }, 'task_thread_input_queued');
            const project = window._sidebarSSE;
            const scope = project?.command.project_id;
            // The owner decides whether it can publish the row. Connection timing
            // must not switch an in-flight send back to HTML during recovery.
            if (view?.dataset.taskId && (pane || !scope || scope === view.dataset.projectId ||
                scope === '__all_projects__' || scope.startsWith('__repo_'))) {
                cfg.headers['X-OpenVibely-Live-Queue'] = view.dataset.taskId;
                if (!project?.taskQueue || project.readyState !== 1) view._queueNeedsSync = true;
            }
            return;
        }
        if (cfg?.verb === 'get' && cfg.target?.id === 'main-content') {
            // The new board mounts from the same project snapshot as the sidebar.
            const url = new URL(cfg.path, location.href);
            if (url.origin === location.origin && ['/tasks','/tasks/archive'].includes(url.pathname) &&
                url.searchParams.get('project_id') === taskState.scope &&
                taskState.isLiveView(document.getElementById('task-list-groups'))) {
                cfg.headers['X-OpenVibely-Live-Project'] = taskState.scope;
            }
            return;
        }
        if (cfg?.verb === 'post' && cfg.target?.dataset?.archiveShell === taskState.scope &&
            taskState.isLiveView(document.getElementById('task-list-groups'))) {
            cfg.headers['X-OpenVibely-Live-Project'] = taskState.scope;
            return;
        }
        if (!['kanban-board', 'task-list-groups'].includes(cfg?.target?.id)) return;
        const path = cfg.path.split('?')[0];
        const cancel = cfg.verb === 'post' && /^\/tasks\/[^/]+\/cancel$/.test(path);
        const move = cfg.verb === 'patch' && /^\/tasks\/(batch-category|[^/]+\/(category|status|reorder))$/.test(path);
        const sort = cfg.verb === 'post' && /^\/tasks\/(backlog|completed)\/sort$/.test(path);
        if (cfg.verb !== 'delete' && !cancel && !move && !sort) return;
        if (!taskState.isLiveView(cfg.target)) return;
        cfg.headers['X-OpenVibely-Live-Board'] = '1';
    });
    const sortOptions = {};
    document.addEventListener('htmx:afterRequest', event => {
        const cfg = event.detail?.requestConfig;
        if (!event.detail?.successful || !cfg || cfg.verb === 'get') return;
        const url = new URL(cfg.path, location.href);
        const sort = /^\/tasks\/(backlog|completed)\/sort$/.exec(url.pathname);
        if (sort) {
            const name = sort[1] + '_sort';
            sortOptions[name] = url.searchParams.get('sort');
            if (window._sidebarSSE) window._sidebarSSE.command[name] = sortOptions[name];
            if (!taskState.enabled || !taskState.sequence) return;
            // Reorder both views without advancing the server's sequence or replacing task records.
            taskState.sorts = {...taskState.sorts, [sort[1]]:sortOptions[name]};
            window.dispatchEvent(new CustomEvent('live-task-state', {detail:{tasks:{}}}));
        }
    });
    var socket = null, nextID = 0, connected = false;
    let nextLocalRetry = 0;
    var connectionRetry = window.openVibelyRetry(connect, {initialDelay:250, jitter:250});
    // The connection owns these requests. Unlike subscriptions they are never
    // reissued when a connection is lost, even if the reply never arrived.
    let uiCommands = false, gitProperties = false, gitActions = false, gitTargets = false, initialConnection;
    const uiPending = new Map();
    function uiReady() { return connected && uiCommands && socket?.readyState === WebSocket.OPEN; }
    function uiFields(params) {
        const fields = Object.create(null);
        for (const [key,value] of params) (fields[key] ||= []).push(value);
        return fields;
    }
    function uiCommand(command, signal) {
        return new Promise((resolve, reject) => {
            const id = 'ui-' + (++nextID);
            const abort = () => finish(null, new DOMException('Aborted','AbortError'));
            const timer = setTimeout(() => finish(null), 35000);
            function finish(result, error) {
                clearTimeout(timer);
                uiPending.delete(id);
                signal?.removeEventListener('abort',abort);
                if (!result) return reject(error || Error('Connection interrupted. Check the result before trying again.'));
                resolve(result);
            }
            if (signal?.aborted) return abort();
            signal?.addEventListener('abort',abort,{once:true});
            uiPending.set(id,finish);
            try {
                if (!uiReady()) return finish(null);
                socket.send(JSON.stringify({...command, op:'ui', id}));
            } catch (error) { finish(null,error); }
        });
    }
    function waitForInitialConnection() {
        // Page scripts can run just before the initial capability handshake.
        initialConnection ||= new Promise(resolve => {
            const timer = setTimeout(done,1500);
            function done() {
                clearTimeout(timer);
                window.removeEventListener('live-transport-connected',done);
                window.removeEventListener('live-transport-disconnected',done);
                resolve();
            }
            window.addEventListener('live-transport-connected',done);
            window.addEventListener('live-transport-disconnected',done);
        });
        return initialConnection;
    }
    // Keep existing response consumers (including validation and abort guards).
    // Only the named operation and its parameters travel over the socket.
    window.openVibelyJSON = async function(mode, path, options = {}, ids = {}) {
        if (!connected && !options.method) await waitForInitialConnection();
        if (mode === 'property' && !gitProperties && ['git_auto_action','git_auto_trigger','auto_pr_target','merge_target_branch'].includes(options.body.get('field'))) return fetch(path, options);
        if (mode === 'git_targets' && (!gitTargets || !uiReady())) return fetch(path, options);
        if (mode.startsWith('git_')) {
            // Never replay a write on a different transport after a disconnect.
            if (gitActions && !uiReady()) throw Error('Connection interrupted. Reconnect and try again.');
            if (!gitActions) return fetch(path, options);
        }
        if (!uiReady()) return fetch(path, options);
        const query = new URL(path,location.href).searchParams;
        const project_id = query.get('project_id') || '';
        query.delete('project_id');
        const fields = mode === 'git_save' ? {preferences:[options.body]} : uiFields(options.body || query);
        const result = await uiCommand({mode, project_id, ...ids, fields}, options.signal);
        const body = result.status === 204 ? null : JSON.stringify(result.value ?? (result.message ? {message:result.message} : null));
        return new Response(body,{status:result.status,headers:result.headers});
    };

    function uiMutation(cfg,xhr,url) {
        const path = url.pathname;
        const project_id = url.searchParams.get('project_id') || '';
        if (cfg.verb === 'delete' && path === '/chat/history') return {mode:'chat_clear',project_id};
        if (cfg.verb === 'post') {
            if (path === '/chat/steer') return {mode:'chat_steer',project_id};
            const steer = /^\/chat\/queued\/([^/]+)\/steer$/.exec(path);
            if (steer) return {mode:'chat_queued_steer',project_id,input_id:steer[1]};
            const run = /^\/tasks\/([^/]+)\/run$/.exec(path);
            if (run && !url.searchParams.has('from') && cfg.target?.id !== 'schedule-content') return {mode:'run',project_id,task_id:run[1]};
            const task_id = cfg.headers['X-OpenVibely-Live-Queue'];
            if (task_id && xhr._chatSubmittedWasQueued) {
                if (path === '/tasks/'+task_id+'/thread') return {mode:'task_message',project_id,task_id};
                const page = /^\/api\/plugin-pages\/([^/]+)\/chat$/.exec(path);
                if (page) return {mode:'page_message',project_id,task_id,instance_id:page[1]};
            }
        }
        if (cfg.headers['X-OpenVibely-Live-Board'] !== '1') return;
        if (path === '/tasks/batch-category') return {mode:'batch_category',project_id};
        const task = /^\/tasks\/([^/]+)\/(category|status|reorder|cancel)$/.exec(path);
        if (task) return {mode:task[2],project_id,task_id:task[1]};
    }
    // HTMX has already validated the form, acquired its submit lock and captured
    // the draft. Supply the empty acknowledgment to its normal completion path
    // so existing success, error, toast and lock-release handlers run once.
    document.addEventListener('htmx:beforeSend', event => {
        const {requestConfig:cfg,xhr} = event.detail;
        if (!uiReady() || !cfg || !xhr || cfg.verb === 'get') return;
        const url = new URL(cfg.path,location.href);
        if (url.origin !== location.origin) return;
        const command = uiMutation(cfg,xhr,url);
        if (!command) return;
        const httpSend = xhr.send.bind(xhr);
        xhr.send = body => {
            const params = body instanceof FormData ? body : new URLSearchParams(body || '');
            const server = params.get('server_id');
            const owner = /^r-([a-f0-9]{16})-/.exec(command.task_id)?.[1] || 'local';
            // Uploads and cross-server handoffs have their own HTTP lifecycle.
            if ((server && server !== owner) || Array.from(params.values()).some(v => typeof v !== 'string')) return httpSend(body);
            const fields = uiFields(params);
            delete fields.server_id;
            const controller = new AbortController();
            xhr.abort = () => controller.abort();
            uiCommand({...command, fields},controller.signal).then(result => {
                const headers = new Headers(result.headers);
                const text = result.message ? JSON.stringify({message:result.message}) : '';
                Object.defineProperties(xhr, {
                    status:{value:result.status},readyState:{value:4},responseURL:{value:url.href},
                    responseText:{value:text},response:{value:text}
                });
                xhr.getResponseHeader = name => headers.get(name);
                xhr.getAllResponseHeaders = () => Array.from(headers, ([k,v]) => k+': '+v+'\r\n').join('');
                xhr.dispatchEvent(new ProgressEvent('load'));
                if (headers.has('X-OpenVibely-Queue-Resync')) {
                    const view = cfg.elt.closest('#task-thread-view, [data-task-thread-view]');
                    if (view?.isConnected && view.dataset.taskId === command.task_id) {
                        view._queueNeedsSync = true;
                        window._taskThreadReconnectHandlers?.[command.task_id]?.({detail:{task_id:command.task_id}});
                    }
                }
            }, error => {
                xhr.dispatchEvent(new ProgressEvent(error.name === 'AbortError' ? 'abort' : 'error'));
            }).finally(() => xhr.dispatchEvent(new ProgressEvent('loadend')));
        };
    });
    // Send can recover a failed model save, including one whose reply was lost.
    const modelSaves = new Map();
    window.saveTaskModel = function (command, onSaved) {
        return new Promise((resolve, reject) => {
            const id = 'task_model_save-' + (++nextID);
            const fail = () => reject(Error('Could not save model settings. Try again.'));
            if (!connected || socket?.readyState !== WebSocket.OPEN) return fail();
            socket.send(JSON.stringify({...command, op:'task_model_save', id}));
            const timeout = setTimeout(() => modelSaves.get(id)?.(false), 35000);
            modelSaves.set(id, result => {
                clearTimeout(timeout);
                modelSaves.delete(id);
                if (result?.denied) {
                    const error = Error('You do not have permission to change these model settings. Ask the project owner or an organization admin for access.');
                    window.showToast?.(error.message, 'failed');
                    error.toastOnly = true;
                    return reject(error);
                }
                if (result?.ok !== true) return fail();
                try { onSaved?.(); resolve(); } catch (err) { reject(err); }
            });
        });
    };
    var subscriptions = new Map();
    // Hold the first snapshot even when the socket connects before the composer mounts.
    // Keep the page independent. Matching panes share a live watch until the last owner leaves.
    const catalogs = new Map([[null, {server:'local'}]]);
    // One destination snapshot per window, shared across task panes and navigation.
    let serverCatalogID, serverSnapshot, serverCatalogSupported;
    function subscribeServers() {
        serverCatalogID = 'server_catalog-' + (++nextID);
        if (!connected) return;
        if (!serverCatalogSupported) return;
        send({op:'server_catalog', id:serverCatalogID});
    }
    function publishServers(data) {
        serverSnapshot = data;
        document.dispatchEvent(new CustomEvent('openvibely:server-catalog', {detail:data}));
    }
    let serverSaves, preferenceRead = 0;
    async function writeServer({taskID, destination, user}) {
        if (!connected) await waitForInitialConnection();
        const result = await uiCommand({mode:'server_preference', fields:{task_id:[taskID], destination:[destination], user:[user]}});
        if (result.status !== 204) throw Error(result.message);
    }
    window.saveTaskServer = function(taskID, destination) {
        const user = document.documentElement.dataset.preferenceUserId;
        ++preferenceRead; // Discard a refresh started before this edit.
        serverSaves ||= window.ovPreferenceController(writeServer);
        serverSaves.change(taskID, {taskID, destination, user, errorMessage:'Could not remember the selected server.'});
    };
    window.pendingTaskServer = taskID => serverSaves?.pending(taskID)?.destination;
    window.flushTaskServer = taskID => {
        const job = serverSaves?.jobs.get(taskID) || serverSaves?.saving.get(taskID);
        if (!job) return;
        serverSaves.flush();
        // A failed preference save must not prevent a validated transfer.
        return job.promise.catch(() => {});
    };
    async function refreshServerPreferences() {
        const read = ++preferenceRead;
        const roots = Array.from(document.querySelectorAll('[data-task-server-switch]'))
            .filter(root => !serverSaves?.pending(root.dataset.taskId));
        if (!roots.length || !uiReady()) return;
        const ids = [...new Set(roots.map(root => root.dataset.taskId))];
        const result = await uiCommand({mode:'server_preferences', fields:{task_id:ids}}).catch(() => null);
        if (result?.status !== 200 || read !== preferenceRead) return;
        for (const root of roots) {
            const id = root.dataset.taskId;
            if (root.isConnected && !serverSaves?.pending(id) && typeof result.value?.[id] === 'string')
                root._applyServerPreference?.(result.value[id]);
        }
    }
    window.watchServerCatalog = function (retry = false) {
        if (!serverCatalogID || retry) subscribeServers();
        return connected && !serverCatalogSupported ? {legacy:true} : serverSnapshot;
    };
    function subscribeTaskCatalog(catalog, pane) {
        if (!window.taskCatalogEnabled) return;
        catalog.snapshot = null;
        catalog.known = window.ovModelPicker?.knownCatalog?.(catalog.server);
        catalog.id = 'task_catalog-' + (++nextID);
        send({op:'task_catalog', id:catalog.id, server_id:catalog.server === 'local' ? '' : catalog.server,
            catalog_revision:catalog.known?.catalog_revision, task_pane:!!pane, follow_up_ids:[catalog.followUp, catalog.editingFollowUp],
            current_id:catalog.current, default_id:catalog.defaultID, project_id:catalog.project, task_id:catalog.task});
    }
    function releaseCatalog(pane) {
        const catalog = catalogs.get(pane);
        if (!catalog) return;
        catalogs.delete(pane);
        if (Array.from(catalogs.values()).includes(catalog)) return;
        if (pane && connected && catalog.id) send({op:'unsubscribe', id:catalog.id});
        catalog.wait?.reject(Error('Destination changed'));
    }
    document.addEventListener('htmx:beforeCleanupElement', event => {
        const pane = event.detail?.elt;
        if (pane && catalogs.has(pane)) releaseCatalog(pane);
    });
    window.watchTaskCatalog = function (request, pane = null) {
        request = {...request, user:document.documentElement.dataset.preferenceUserId};
        let catalog = catalogs.get(pane);
        const matches = item => item && !item.error && ['user','server','current','defaultID','project','task','followUp','editingFollowUp']
            .every(key => (request[key] || '') === (item[key] || ''));
        if (!matches(catalog)) {
            releaseCatalog(pane);
            const shared = pane && connected && Array.from(catalogs).find(([owner, item]) =>
                owner && owner.dataset.projectId === pane.dataset.projectId && matches(item));
            catalog = shared ? shared[1] : {...request};
            catalogs.set(pane, catalog);
            if (connected && !shared) subscribeTaskCatalog(catalog, pane);
        }
        if (catalog.snapshot) return Promise.resolve(catalog.snapshot);
        if (!catalog.wait) {
            const wait = {};
            wait.promise = new Promise((resolve,reject) => Object.assign(wait,{resolve,reject}));
            catalog.wait = wait;
        }
        return catalog.wait.promise;
    };
    var catalogAnnounced = false, catalogTimer;
    function providerCatalogChanged(revision, reconnect) {
        // Replay on reconnect. Each composer knows which revision it applied.
        if (!revision && !catalogAnnounced) return;
        catalogAnnounced = true;
        // Multiple providers can finish discovery together at startup.
        clearTimeout(catalogTimer);
        catalogTimer = setTimeout(function () {
            document.dispatchEvent(new CustomEvent('openvibely:provider-models-updated', {detail: {background: true, revision: revision, reconnect: reconnect}}));
        }, 100);
    }
    // U+FEFF is output content, including at a replay/frame boundary.
    var encoder = new TextEncoder(), decoder = new TextDecoder('utf-8', {ignoreBOM: true});
    function send(command) {
        if (socket && socket.readyState === WebSocket.OPEN) socket.send(JSON.stringify(command));
    }
    function notify(entry, type, data) {
        var event = {type: type, data: data};
        var callbacks = (entry.listeners[type] || []).slice();
        if (entry['on' + type]) callbacks.push(entry['on' + type]);
        callbacks.forEach(function (fn) { try { fn(event); } catch (error) { console.error('[live] subscriber callback', error); } });
    }
    function chatWindow(projectID) {
        const chat = document.getElementById('chat-page-root');
        return chat?.dataset.projectId === projectID ? Number(chat.querySelector('#chat-messages')?.dataset.windowLimit) || 0 : 0;
    }
    function command(entry) {
        const cmd = Object.assign({}, entry.command, {offset: entry.offset});
        // A reconnect must recover timing changes if Details was opened meanwhile.
        if (cmd.defer_timing) delete entry.command.defer_timing;
        if (cmd.task_state) {
            entry.chatWindow = chatWindow(cmd.project_id);
            if (entry.chatWindow) cmd.chat_window = entry.chatWindow;
        }
        return cmd;
    }
    // Navigation within a project keeps its board subscription and sequence.
    function syncChatWindow() {
        if (!connected) return;
        subscriptions.forEach(entry => {
            if (!entry.command.task_state) return;
            const limit = chatWindow(entry.command.project_id);
            if (limit === entry.chatWindow) return;
            entry.chatWindow = limit;
            send({op:'set_chat_window', id:entry.command.id, chat_window:limit});
        });
    }
    document.addEventListener('htmx:afterSwap', event => {
        if (event.detail?.target?.id === 'main-content') syncChatWindow();
    });
    document.addEventListener('htmx:historyRestore', syncChatWindow);
    async function nativeTicket() {
        var controller = new AbortController();
        var deadline;
        var timeout = new Promise(function (_, reject) {
            deadline = setTimeout(function () {
                controller.abort();
                reject(Error('Native live ticket timed out'));
            }, 10000);
        });
        try {
            // Bound headers and body together. The race also releases connection
            // ownership if a native proxy fails to settle the aborted request.
            return await Promise.race([timeout, (async function () {
                var response = await fetch('/events/native-ticket', {
                    method: 'POST', headers: {'X-OpenVibely-Live': '1'}, signal: controller.signal
                });
                if (!response.ok) throw Error('Native live ticket unavailable');
                return await response.json();
            })()]);
        } finally {
            clearTimeout(deadline);
        }
    }
    async function connect(attempt) {
        if (socket) return;
        var url = (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/events/ws';
        var protocols = [];
        var ws;
        try {
            if (document.documentElement.getAttribute('data-openvibely-native-window') === 'true') {
                var ticket = await nativeTicket();
                url = ticket.url;
                protocols = ['openvibely-live', 'ticket.' + ticket.ticket];
            }
            if (window.openVibelyWorkspaceURL) {
                const target = new URL(url);
                target.searchParams.set('ov_org', document.documentElement.dataset.preferenceOrgId);
                url = target.href;
            }
            ws = new WebSocket(url, protocols);
        } catch (error) {
            attempt.fail();
            return;
        }
        if (!attempt.current()) { ws.close(); return; }
        socket = ws;
        ws.onmessage = function (event) {
            if (socket !== ws) return;
            var frame;
            try { frame = JSON.parse(event.data); } catch (_) { ws.close(); return; }
            if (frame.event === 'ui_result') { uiPending.get(frame.id)?.(frame.data); return; }
            if (frame.event === 'ready') {
                // A different window may have switched this cookie's organization
                // while disconnected. Never replay the old subscriptions there.
                const org = document.documentElement.dataset.preferenceOrgId;
                if (org && frame.data?.org_id && frame.data.org_id !== org) {
                    ws.close();
                    window.refreshAccount?.();
                    return;
                }
                uiCommands = frame.data?.ui_commands === '1';
                gitProperties = frame.data?.git_properties === '1';
                gitActions = frame.data?.git_actions === '1';
                gitTargets = frame.data?.git_targets === '1';
                window.openVibelyLive.executionDiscovery = frame.data?.execution_discovery === '1';
                window.openVibelyLive.executionInputs = frame.data?.execution_inputs === '1';
                window.openVibelyLive.taskPanes = frame.data?.task_panes === '2';
                window.openVibelyLive.chatSnapshots = frame.data?.chat_snapshots === '1';
                window.openVibelyLive.taskQuestions = frame.data?.task_questions === '1';
                // Catch changes between the initial render and connection, or while offline.
                providerCatalogChanged(frame.data?.provider_catalog_revision || '', true);
                attempt.success();
                connected = true;
                window.taskCatalogEnabled = frame.data?.task_catalog === '1';
                serverCatalogSupported = frame.data?.server_catalog === '1';
                if (serverCatalogID) {
                    if (serverCatalogSupported) {
                        subscribeServers();
                        if (serverSnapshot) refreshServerPreferences();
                    }
                    else publishServers({legacy:true});
                }
                const subscribed = new Set();
                catalogs.forEach((catalog, pane) => {
                    if (!subscribed.has(catalog)) subscribeTaskCatalog(catalog, pane);
                    subscribed.add(catalog);
                });
                subscriptions.forEach(function (entry) { entry.retry.cancel(); entry.retry.start(); });
                window.dispatchEvent(new CustomEvent('live-transport-connected'));
                return;
            }
            if (frame.event === 'task_model_saved') {
                modelSaves.get(frame.id)?.(frame.data);
                return;
            }
            if (frame.event === 'server_preferences_changed') {
                if (frame.id === serverCatalogID) refreshServerPreferences();
                return;
            }
            if (frame.event === 'server_catalog') {
                if (frame.id === serverCatalogID && frame.data.user === document.documentElement.dataset.preferenceUserId) publishServers(frame.data);
                return;
            }
            if (frame.event === 'task_catalog') {
                const data = frame.data;
                const entry = Array.from(catalogs).find(([, item]) => item.id === frame.id);
                if (!entry) return;
                const catalog = entry[1];
                if ((data.server || 'local') !== catalog.server || data.user !== document.documentElement.dataset.preferenceUserId) return;
                if (data.error) {
                    catalog.error = true;
                    catalog.snapshot = null;
                    for (const [pane, item] of catalogs) {
                        if (item === catalog) document.dispatchEvent(new CustomEvent('openvibely:task-catalog', {detail:{...data, pane}}));
                    }
                    catalog.wait?.reject(Error('Could not load destination models. Choose the server again to retry.'));
                    catalog.wait = null;
                    return;
                }
                if (data.catalog_revision && !data.models && data.catalog_revision === catalog.known?.catalog_revision) {
                    data.models = catalog.known.models;
                }
                if (!data.models && !data.html && !catalog.snapshot) return;
                if (data.models || data.html) data.checkedFollowUps = [catalog.followUp, catalog.editingFollowUp];
                // A disabled picker may still be awaiting the first result when
                // discovery updates this subscription. Keep its reference current.
                Object.assign(catalog.snapshot ??= {}, data);
                catalog.error = false;
                catalog.wait?.resolve(catalog.snapshot);
                catalog.wait = null;
                for (const [pane, item] of Array.from(catalogs)) {
                    if (item === catalog) document.dispatchEvent(new CustomEvent('openvibely:task-catalog', {detail:{...data, pane}}));
                }
                return;
            }
            if (frame.event === 'provider_models_updated') {
                providerCatalogChanged(frame.data);
                return;
            }
            if (frame.event === 'system_update') {
                window.dispatchEvent(new CustomEvent('live-system-update', {detail: frame.data}));
                return;
            }
            if (frame.event === 'servers_changed') window.dispatchEvent(new CustomEvent('openvibely-servers-changed', {detail:frame.data}));
            if (frame.event === 'reconcile' || frame.event === 'servers_changed') {
                if (frame.event === 'servers_changed' ? !frame.data?.board_refresh : !window._sidebarSSE?.taskRecovery) taskState.refresh();
                // Renew thread access after notification loss so the owner can confirm
                // a missed deletion. Absence from the project snapshot isn't proof.
                if (frame.event === 'reconcile') subscriptions.forEach(function (entry, id) {
                    if (entry.command.op !== 'computer' && entry.command.op !== 'worker_capacity' && !entry.command.task_only && !entry.command.timing) return;
                    entry.retry.cancel();
                    send({op:'unsubscribe', id:id});
                    entry.retry.start();
                });
                window.dispatchEvent(new CustomEvent('sse-live-connected', {detail: {reconnected: true, reconciliation: true}}));
                if (window.htmx) window.htmx.trigger('body', 'alertUpdate');
                return;
            }
            var entry = subscriptions.get(frame.id);
            if (!entry) return; // A late frame from a detached view or old project.
            if (frame.event === 'git_action_changed') {
                window.dispatchEvent(new CustomEvent('git-action-changed', {detail:frame.data}));
                return;
            }
            if (frame.event === 'retry' || (frame.event === 'error' && frame.data === 'subscription limit reached' && ['execution','execution_discovery'].includes(entry.command.op))) {
                entry.taskQueue = false;
                notify(entry, 'retry', frame.data || '');
                entry.retry.fail();
                return;
            }
            if (frame.event === 'task_state') {
                if (entry === window._sidebarSSE) taskState.accept(frame.data);
                return;
            }
            if (frame.event === 'subscribed') {
                if (entry === window._sidebarSSE) {
                    entry.taskQueue = !!frame.data?.task_queue;
                    entry.taskRecovery = !!frame.data?.task_recovery;
                    taskState.begin(entry.command.project_id, !!frame.data?.task_state);
                }
                // Wait for the first successful status read before resetting retry backoff.
                if (entry.command.op !== 'computer' && entry.command.op !== 'worker_capacity') entry.retry.success();
                notify(entry, 'open', ''); return;
            }
            if (frame.event === 'computer_status' || frame.event === 'worker_capacity') entry.retry.success();
            if (frame.event === 'message') {
                entry.retry.success();
                var start = frame.start || 0, end = frame.offset || 0;
                if (end <= entry.offset) return;
                if (start > entry.offset) { ws.close(); return; }
                var bytes = encoder.encode(frame.data);
                var delta = decoder.decode(bytes.subarray(Math.max(0, entry.offset - start)));
                entry.offset = end;
                notify(entry, 'message', delta);
                return;
            }
            if (frame.event === 'reset') {
                entry.retry.success();
                entry.offset = frame.offset || 0;
                notify(entry, 'reset', frame.data || '');
                return;
            }
            if (frame.event === 'done' || frame.event === 'error') {
                if (entry === window._sidebarSSE && taskState.enabled) {
                    taskState.begin('', false);
                    document.querySelectorAll('#task-list-groups, #kanban-board').forEach(el => {
                        // A fallback response may populate the empty list before resubscription.
                        views.delete(el);
                        el.replaceChildren();
                    });
                }
                subscriptions.delete(frame.id);
                entry.retry.dispose();
                entry.readyState = 2;
            }
            if (frame.prompt_reference) frame.data.prompt_reference = frame.prompt_reference;
            if (frame.chat_state) {
                frame.data.chat_state = frame.chat_state;
                frame.data.chat_window = frame.chat_window;
            }
            notify(entry, frame.event, typeof frame.data === 'string' ? frame.data : JSON.stringify(frame.data));
        };
        ws.onclose = function (event) {
            if (socket !== ws) return;
            const dropped = connected && event?.code === 1006;
            socket = null;
            connected = false;
            uiPending.forEach(finish => finish(null));
            modelSaves.forEach(finish => finish(false));
            window.taskCatalogEnabled = false;
            for (const item of catalogs.values()) item.snapshot = null;
            if (window._sidebarSSE) window._sidebarSSE.taskQueue = false;
            window.dispatchEvent(new CustomEvent('live-transport-disconnected'));
            // Connection failures are not execution failures. Keep buffers and
            // offsets and replay only unapplied bytes after the new handshake.
            subscriptions.forEach(function (entry) {
                if (entry.command.op === 'prompt_navigation' || (entry.command.op === 'task_snapshot' && ['open','inspector'].includes(entry.command.mode))) {
                    entry.close();
                    notify(entry, 'error', 'Live connection interrupted');
                } else entry.retry.cancel();
            });
            // A dropped socket to a local app can recover in one round trip.
            // Keep the usual jitter for shared servers, failed handshakes and
            // repeated drops so a flapping connection cannot spin.
            if (dropped && !protocols.length && !document.hidden && navigator.onLine &&
                ['127.0.0.1', 'localhost', '[::1]'].includes(location.hostname) &&
                performance.now() >= nextLocalRetry) {
                nextLocalRetry = performance.now() + 10000;
                if (connectionRetry.start()) return;
            }
            connectionRetry.fail();
        };
        ws.onerror = function () { ws.close(); };
    }
    function subscribe(cmd, handlers) {
        var id = String(++nextID);
        cmd.id = id;
        var entry = {command: cmd, offset: cmd.offset || 0, listeners: {}, readyState: 1};
        entry.retry = window.openVibelyRetry(function () {
            if (connected && subscriptions.get(id) === entry) send(command(entry));
            else entry.retry.cancel();
        });
        if (cmd.prompt_task_ids) entry.setPromptTasks = function (ids) {
            cmd.prompt_task_ids = ids; // Also used on reconnect.
            if (connected && subscriptions.has(id)) send({op:'set_prompt_tasks', id, prompt_task_ids:ids});
        };
        entry.addEventListener = function (name, fn) { (entry.listeners[name] || (entry.listeners[name] = [])).push(fn); };
        entry.close = function () {
            if (!subscriptions.has(id)) return;
            subscriptions.delete(id);
            entry.retry.dispose();
            entry.readyState = 2;
            send({op: 'unsubscribe', id: id});
        };
        if (handlers) {
            entry.onopen = handlers.onopen;
            entry.onmessage = handlers.onmessage;
            Object.keys(handlers.listeners || {}).forEach(function (name) { entry.addEventListener(name, handlers.listeners[name]); });
        }
        subscriptions.set(id, entry);
        if (connected) entry.retry.start();
        if (!socket) connectionRetry.start();
        return entry;
    }
    function requestSnapshot(command, signal) {
        return new Promise(function (resolve, reject) {
            if (signal?.aborted) { reject(new DOMException('Aborted', 'AbortError')); return; }
            var entry, timer;
            function finish(error, data) {
                clearTimeout(timer);
                signal?.removeEventListener('abort', abort);
                entry?.close();
                if (error) reject(error); else resolve(data);
            }
            function abort() { finish(new DOMException('Aborted', 'AbortError')); }
            function unavailable(message) {
                finish(Object.assign(Error(message), {retryable:true}));
            }
            entry = subscribe(command, {
                listeners: {
                    done: function (event) {
                        try { finish(null, JSON.parse(event.data)); }
                        catch (error) { finish(error); }
                    },
                    error: function (event) {
                        var error = Error('Snapshot request failed');
                        error.retryable = event.data === 'task snapshot unavailable';
                        finish(error);
                    },
                    retry: function () { unavailable('Snapshot request unavailable'); }
                }
            });
            signal?.addEventListener('abort', abort, {once:true});
            timer = setTimeout(function () { unavailable('Snapshot request timed out'); }, 35000);
        });
    }
    // Match the server’s FNV-1a hash for locally streamed UTF-8 text.
    function outputHash(text) {
        var hash = 14695981039346656037n;
        for (var byte of new TextEncoder().encode(text)) {
            hash = BigInt.asUintN(64, (hash ^ BigInt(byte)) * 1099511628211n);
        }
        return hash.toString(16);
    }
    function streamMatches(pair, state) {
        if (pair.dataset.execStatus !== state.expectedStatus || !state.outputHash) return false;
        var output = pair.querySelector('[data-raw-content]')?.dataset.rawContent || '';
        if (outputHash(output) !== state.outputHash) return false;
        if (state.expectedStatus !== 'failed') return true;
        var error = pair.querySelector('[data-terminal-error]')?.textContent || '';
        return (error ? outputHash(error) : '') === (state.errorHash || '');
    }
    // History owns the visible rows, but the bundled action still belongs to the live turn.
    function applySnapshotAction(view, button, html) {
        if (!button || !view.contains(button) || !html) return;
        const template = document.createElement('template');
        template.innerHTML = html;
        const action = Array.from(template.content.children).find(node =>
            node.id === button.id && node.hasAttribute('hx-swap-oob'));
        if (action) htmx.swap(button, action.outerHTML, {swapStyle:'outerHTML'});
    }
    window.openVibelyLive = {
        applySnapshotAction: applySnapshotAction,
        streamMatches: streamMatches,
        promptNavigation: function(scope, mode, anchor, signal) {
            return requestSnapshot(Object.assign({}, scope, {op:'prompt_navigation', mode:mode, anchor:anchor || ''}), signal);
        },
        // Navigation has an HTTP fallback. Do not queue it behind socket reconnects.
        paneSnapshot(ref, mode, options, signal) {
            if (!connected || !this.taskPanes || socket?.readyState !== WebSocket.OPEN) return null;
            return requestSnapshot({...options, op:'task_snapshot', mode, task_pane:true,
                project_id:ref.project_id, task_id:ref.task_id}, signal);
        },
        taskSnapshot: function(view, mode, options, signal) {
            const taskID = view.dataset.taskId;
            const command = Object.assign({}, options, {op:'task_snapshot', mode:mode,
                project_id:view.dataset.projectId, task_id:taskID, task_pane:!!(view.dataset.threadIdSuffix || view.dataset.taskPaneSuffix)});
            if (view.id === 'chat-page-root') command.chat = true;
            if (view.dataset.threadInstanceId) command.instance_id = view.dataset.threadInstanceId;
            let retry, abort;
            return new Promise((resolve, reject) => {
                let retries = 0;
                abort = () => reject(new DOMException('Aborted', 'AbortError'));
                retry = window.openVibelyRetry(async attempt => {
                    if (!view.isConnected || view.dataset.taskId !== taskID || view.dataset.projectId !== command.project_id ||
                        (view.dataset.threadInstanceId || undefined) !== command.instance_id || signal?.aborted) return abort();
                    try {
                        resolve(await requestSnapshot({...command}, signal));
                    } catch (error) {
                        if (!error.retryable || signal?.aborted || retries >= 3) return reject(error);
                        retries++;
                        attempt.fail();
                    }
                });
                signal?.addEventListener('abort', abort, {once:true});
                retry.start();
            }).finally(() => {
                // Cancel a scheduled retry even when aborted between attempts.
                retry.dispose();
                signal?.removeEventListener('abort', abort);
            });
        },
        runningExecutions: function (handlers) {
            return subscribe({op:'execution_discovery'}, handlers);
        },
        execution: function (execID, offset, projectID, inputs) {
            var selector = document.getElementById('project-selector');
            projectID = projectID || (selector && selector.value) || new URLSearchParams(location.search).get('project_id');
            return subscribe({op: 'execution', exec_id: execID, project_id: projectID, offset: offset, inputs: inputs || undefined});
        },
        computer: function (projectID, taskID, options, handlers) {
            return subscribe(Object.assign({op:'computer', project_id:projectID, task_id:taskID || '', native:!!options?.viewer_id && document.documentElement.dataset.runtime === 'desktop'}, options || {}), handlers);
        },
        workerCapacity: function (handlers) {
            return subscribe({op: 'worker_capacity'}, handlers);
        },
        organization: function (handlers) {
            return subscribe({op: 'organization'}, handlers);
        },
        accountUsage: function (handlers) {
            return subscribe({op: 'account_usage'}, handlers);
        },
        thread: function (projectID, taskID, handlers) {
            return subscribe({op:'live', project_id:projectID, task_id:taskID, task_only:true, timing:true, checklist:true}, handlers);
        },
        live: function (projectID, taskID, handlers) {
            // Notification scope is independent of execution subscriptions, which
            // may stay live in the thread snapshot owner after navigation.
            return subscribe({op: 'live', project_id: projectID, task_id: taskID || '', ...(handlers?.promptTaskIDs ? {prompt_task_ids:handlers.promptTaskIDs} : {}), ...(handlers?.alertBadge ? {alert_badge:true} : {}), ...(handlers?.taskPane ? {task_pane:true, checklist:true} : {}), ...(handlers?.timing ? {timing:true} : {}), ...(handlers?.deferTiming ? {defer_timing:true} : {}), ...(handlers?.taskState ? {task_state:true, ...sortOptions} : {})}, handlers);
        }
    };
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', function () { connectionRetry.start(); }, {once: true});
    else connectionRetry.start();
    window.addEventListener('online', function () {
        if (!socket && !connectionRetry.active) { connectionRetry.cancel(); connectionRetry.start(); }
    });
})();
