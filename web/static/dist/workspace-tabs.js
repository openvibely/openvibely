// Ordered workspace references. Rendering and task lifetimes are deliberately
// separate: selecting/closing a tab must never run or cancel a task.
(function () {
    'use strict';
    function reference(value) {
        return typeof value === 'string' && value.length > 0 && new TextEncoder().encode(value).length <= 512 && !/[\s\p{Cc}/\\?#]/u.test(value);
    }
    function validate(state) {
        if (!state || state.version !== 1 || !Array.isArray(state.tabs) || !state.tabs.length) return false;
        const ids = new Set(), projects = new Set(), tasks = new Set();
        for (const tab of state.tabs) {
            if (!tab || !reference(tab.id) || ids.has(tab.id)) return false;
            ids.add(tab.id);
            if (tab.kind === 'project') {
                if (!reference(tab.project_id) || projects.has(tab.project_id) || (tab.tasks && (!Array.isArray(tab.tasks) || tab.tasks.length)) || tab.focused_task_id) return false;
                projects.add(tab.project_id);
            } else if (tab.kind === 'task' || tab.kind === 'split') {
                if (tab.project_id || !Array.isArray(tab.tasks) || tab.tasks.length !== (tab.kind === 'task' ? 1 : 2)) return false;
                for (const task of tab.tasks) {
                    if (!task || !reference(task.task_id) || !reference(task.project_id) || tasks.has(task.task_id)) return false;
                    if (task.title !== undefined && typeof task.title !== 'string') return false;
                    tasks.add(task.task_id);
                }
                if (tab.focused_task_id && !tab.tasks.some(task => task.task_id === tab.focused_task_id)) return false;
            } else return false;
        }
        return projects.size > 0 && ids.has(state.selected);
    }
    function clone(value) { return JSON.parse(JSON.stringify(value)); }
    function owner(state, taskID) { return state.tabs.find(tab => tab.tasks && tab.tasks.some(task => task.task_id === taskID)); }
    function create(initial, changed) {
        if (!validate(initial)) throw new TypeError('Invalid workspace tabs');
        let state = clone(initial);
        function commit(edit) {
            const next = clone(state);
            const result = edit(next);
            if (result === false || !validate(next)) return false;
            if (JSON.stringify(next) !== JSON.stringify(state)) {
                state = next;
                if (changed) changed(clone(state));
            }
            return true;
        }
        function id(next, base) {
            let value = base, suffix = 0;
            while (next.tabs.some(tab => tab.id === value)) value = base + ':' + (++suffix);
            return value;
        }
        function removeTask(next, tab, taskID) {
            tab.tasks = tab.tasks.filter(task => task.task_id !== taskID);
            if (!tab.tasks.length) next.tabs.splice(next.tabs.indexOf(tab), 1);
            else {
                tab.kind = 'task';
                tab.focused_task_id = tab.tasks[0].task_id;
            }
        }
        return {
            snapshot: () => clone(state),
            owner: taskID => { const tab = owner(state, taskID); return tab ? clone(tab) : null; },
            moveTask(taskID, targetID, projectID) {
                return commit(next => {
                    const tab = owner(next, taskID);
                    if (!tab || taskID === targetID) return false;
                    const destination = owner(next, targetID);
                    if (destination) {
                        if (!destination.tasks.some(ref => ref.task_id === targetID && ref.project_id === projectID)) return false;
                        // Keep the destination's slot and any partners on either side.
                        const follow = next.selected === tab.id && (tab.focused_task_id || tab.tasks[0].task_id) === taskID;
                        removeTask(next, tab, taskID);
                        if (follow) {
                            next.selected = destination.id;
                            destination.focused_task_id = targetID;
                        }
                        return;
                    }
                    const ref = tab.tasks.find(task => task.task_id === taskID);
                    ref.task_id = targetID;
                    ref.project_id = projectID;
                    if (tab.focused_task_id === taskID) tab.focused_task_id = targetID;
                });
            },
            setTitles(titles) {
                return commit(next => {
                    for (const tab of next.tabs) for (const ref of tab.tasks || []) {
                        if (titles.has(ref.task_id)) ref.title = titles.get(ref.task_id);
                    }
                });
            },
            select(tabID, taskID) {
                return commit(next => {
                    const tab = next.tabs.find(tab => tab.id === tabID);
                    if (!tab || (taskID && !tab.tasks?.some(task => task.task_id === taskID))) return false;
                    next.selected = tabID;
                    if (taskID) tab.focused_task_id = taskID;
                });
            },
            openProject(projectID) {
                if (!reference(projectID)) return false;
                return commit(next => {
                    let tab = next.tabs.find(tab => tab.kind === 'project' && tab.project_id === projectID);
                    if (!tab) {
                        tab = {id: id(next, 'project:' + projectID), kind: 'project', project_id: projectID};
                        next.tabs.push(tab);
                    }
                    next.selected = tab.id;
                });
            },
            openTask(task, at, background = false) {
                if (!task || !reference(task.task_id) || !reference(task.project_id)) return false;
                return commit(next => {
                    let tab = owner(next, task.task_id);
                    if (!tab) {
                        tab = {id: id(next, 'task:' + task.task_id), kind: 'task', tasks: [clone(task)]};
                        const position = Number.isInteger(at) ? Math.max(0, Math.min(at, next.tabs.length)) : next.tabs.length;
                        next.tabs.splice(position, 0, tab);
                    }
                    if (!background) {
                        tab.focused_task_id = task.task_id;
                        next.selected = tab.id;
                    }
                });
            },
            // Destination may be an ordinary project task with no explicit tab.
            // Reject a third pane rather than silently replacing an open thread.
            combine(source, destination, side = 'right') {
                if (!source || !destination || source.task_id === destination.task_id) return false;
                if (![source, destination].every(task => reference(task.task_id) && reference(task.project_id))) return false;
                return commit(next => {
                    let target = owner(next, destination.task_id);
                    if (target?.kind === 'split') return false;
                    const from = owner(next, source.task_id);
                    const sourceRef = from ? from.tasks.find(task => task.task_id === source.task_id) : source;
                    if (from) removeTask(next, from, source.task_id);
                    if (!target) {
                        target = {id: id(next, 'task:' + destination.task_id), kind: 'task', tasks: [clone(destination)]};
                        next.tabs.push(target);
                    }
                    target.kind = 'split';
                    if (side === 'left') target.tasks.unshift(clone(sourceRef));
                    else target.tasks.push(clone(sourceRef));
                    target.focused_task_id = source.task_id;
                    next.selected = target.id;
                });
            },
            close(tabID, taskID, neighbor) {
                return commit(next => {
                    const tab = next.tabs.find(tab => tab.id === tabID);
                    if (!tab) return false;
                    if (tab.kind === 'project' && next.tabs.filter(tab => tab.kind === 'project').length === 1) return false;
                    const index = next.tabs.indexOf(tab);
                    if (taskID) {
                        if (!tab.tasks?.some(task => task.task_id === taskID)) return false;
                        removeTask(next, tab, taskID);
                    } else next.tabs.splice(index, 1);
                    if (!next.tabs.some(tab => tab.id === next.selected)) {
                        const target = neighbor && next.tabs.find(tab => tab.id === neighbor.id);
                        if (target && neighbor.focused_task_id) target.focused_task_id = neighbor.focused_task_id;
                        next.selected = (target || next.tabs[Math.min(index, next.tabs.length - 1)]).id;
                    }
                });
            },
            separate(tabID) {
                return commit(next => {
                    const tab = next.tabs.find(tab => tab.id === tabID);
                    if (tab?.kind !== 'split') return false;
                    const index = next.tabs.indexOf(tab), focused = tab.focused_task_id || tab.tasks[0].task_id;
                    const second = {id: id(next, 'task:' + tab.tasks[1].task_id), kind: 'task', tasks: [tab.tasks[1]], focused_task_id: tab.tasks[1].task_id};
                    tab.kind = 'task'; tab.tasks = [tab.tasks[0]]; tab.focused_task_id = tab.tasks[0].task_id;
                    next.tabs.splice(index + 1, 0, second);
                    if (next.selected === tabID && second.focused_task_id === focused) next.selected = second.id;
                });
            },
            swap(tabID) {
                return commit(next => {
                    const tab = next.tabs.find(tab => tab.id === tabID);
                    if (tab?.kind !== 'split') return false;
                    tab.tasks.reverse();
                });
            },
            reorder(orderedIDs) {
                if (!Array.isArray(orderedIDs) || orderedIDs.length !== state.tabs.length || new Set(orderedIDs).size !== state.tabs.length) return false;
                return commit(next => {
                    const byID = new Map(next.tabs.map(tab => [tab.id, tab]));
                    if (orderedIDs.some(id => !byID.has(id))) return false;
                    next.tabs = orderedIDs.map(id => byID.get(id));
                });
            }
        };
    }
    window.openVibelyWorkspaceTabs = {create, validate};
})();
