// Task controllers belong to mounted roots, not to the last script executed.
// The legacy active-controller getter remains for shell commands (for example
// the Changes explorer). Controls inside a pane must resolve their own root.
(function () {
    'use strict';
    if (window.openVibelyTaskWorkspaces) return;
    const views = new Map();
    const inspectors = new WeakMap();
    let focused = null;
    function visible(root) {
        return root.isConnected && !root.closest('[hidden], [inert]');
    }
    function rootFor(element) {
        return element && element.closest ? element.closest('[data-task-workspace-root]') : null;
    }
    function current() {
        if (focused && visible(focused) && views.has(focused)) return views.get(focused);
        for (const [root, controller] of views) if (visible(root)) return controller;
        return null;
    }
    function groupState(root) {
        const group = root.closest('[data-task-pane-group]');
        if (!group) return null;
        let state = inspectors.get(group);
        if (!state) {
            state = {owner: null, open: false};
            inspectors.set(group, state);
        }
        return state;
    }
    function slotsFor(group) {
        return Array.from(group.children).filter(slot => !slot.matches('[data-task-group-toggle],[data-task-split-divider]') && !slot.hidden);
    }
    function selectedRoot(group) {
        if (focused && views.has(focused) && visible(focused) && focused.closest('[data-task-pane-group]') === group) return focused;
        return Array.from(views.keys()).find(root => visible(root) && root.closest('[data-task-pane-group]') === group) || null;
    }
    function openerFor(root) {
        const group = root.closest('[data-task-pane-group]');
        return group && slotsFor(group).length > 1 ? group.querySelector(':scope > [data-task-group-toggle]') : root.querySelector(':is(#task-details-opener,[id^=task-details-opener--])');
    }
    function syncToggle(group) {
        if (!group) return;
        const slots = slotsFor(group);
        const shared = slots.length > 1;
        const target = selectedRoot(group);
        const state = inspectors.get(group);
        let toggle = group.querySelector(':scope > [data-task-group-toggle]');
        if (!toggle && shared) {
            toggle = document.createElement('button');
            toggle.type = 'button';
            toggle.setAttribute('data-task-group-toggle', '');
            toggle.className = 'sidebar-toggle-btn btn btn-ghost btn-sm btn-square';
            toggle.title = 'Toggle task details';
            toggle.style.cssText = 'position:absolute;top:8px;right:var(--task-group-inspector-width,0px);z-index:61';
            toggle.innerHTML = '<svg xmlns="http://www.w3.org/2000/svg" width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path class="panel-toggle-fill" d="M15 3h4a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2h-4Z" stroke="none"/><rect x="3" y="3" width="18" height="18" rx="2"/><line x1="15" y1="3" x2="15" y2="21"/></svg>';
            toggle.addEventListener('click', () => {
                const root = selectedRoot(group);
                if (root) window.openVibelyTaskWorkspaces.toggle(root);
            });
            group.append(toggle);
        }
        if (toggle) {
            toggle.hidden = !shared;
            toggle.style.display = shared ? '' : 'none';
            toggle.disabled = !target;
            const panel = target?.querySelector(':is(#task-details-panel,[id^=task-details-panel--])');
            if (panel) toggle.setAttribute('aria-controls', panel.id);
            else toggle.removeAttribute('aria-controls');
            toggle.setAttribute('aria-expanded', String(!!state?.open));
            toggle.setAttribute('aria-label', state?.open ? 'Collapse details panel' : 'Open details panel');
        }
        for (const slot of slots) {
            const root = slot.querySelector('[data-task-workspace-root]');
            const opener = root?.querySelector(':is(#task-details-opener,[id^=task-details-opener--])');
            if (!opener) continue;
            opener.hidden = shared;
            opener.style.display = shared ? 'none' : '';
            const header = root.querySelector('[data-page-header]');
            if (header) header.style.paddingRight = shared && slot === slots[slots.length - 1] ? '40px' : '';
        }
    }
    function displayInspector(root, state) {
        state.changing = true;
        const previous = views.get(state.owner);
        state.owner = root;
        const controller = views.get(root);
        // Claim the shared width before closing the old inspector. Even a synchronous
        // expansion can rewrap messages and clamp the transcript's scroll position.
        if (controller && state.open) controller.openPanel(undefined, false, false);
        if (previous && previous !== controller) previous.closePanel(false, false);
        state.changing = false;
        syncToggle(root.closest('[data-task-pane-group]'));
    }
    function beginSelection(group) {
        // A shared inspector belongs to the displayed pair, not every cached tab.
        const state = inspectors.get(group);
        if (state) state.changing = true;
        for (const [root, controller] of views) {
            if (root.closest('[data-task-pane-group]') === group) controller.closePanel(false, false);
        }
        for (const slot of group.children) slot.inert = false;
        inspectors.set(group, {owner: null, open: false, restorePreference: true});
        if (focused?.closest('[data-task-pane-group]') === group) focused = null;
    }
    function activate(root) {
        if (!views.has(root) || !visible(root)) return;
        focused = root;
        window.syncOpenVibelyPageTitle?.(root);
        const state = groupState(root);
        if (state?.restorePreference) {
            state.restorePreference = false;
            state.open = views.get(root).panelPreference?.() === true;
            displayInspector(root, state);
        } else if (state && state.open && state.owner !== root) displayInspector(root, state);
        syncToggle(root.closest('[data-task-pane-group]'));
        root.dispatchEvent(new CustomEvent('task-workspace-focus', {bubbles: true, detail: {root}}));
    }
    window.openVibelyTaskWorkspaces = {
        register(root, controller) {
            const old = views.get(root);
            if (old) old.destroy();
            root.setAttribute('data-task-workspace-root', '');
            views.set(root, controller);
            if (!focused || !visible(focused)) focused = root;
            const events = new AbortController();
            function focus(event) {
                // The shared right-hand toggle controls the last focused task;
                // pressing it must not select the pane containing the button.
                if (event.target.closest(':is(#task-details-opener,[id^=task-details-opener--])')) return;
                activate(root);
            }
            root.addEventListener('pointerdown', focus, {signal: events.signal});
            root.addEventListener('focusin', focus, {signal: events.signal});
            // Wheel and trackpad scrolling can enter a diff without a click.
            // Ignore scroll restoration and leave keyboard focus in place.
            controller.changesView?.addEventListener('wheel', event => {
                if (focused !== root && !event.ctrlKey && (event.deltaY || event.deltaX)) activate(root);
            }, {capture: true, passive: true, signal: events.signal});
            return function unregister() {
                events.abort();
                if (views.get(root) !== controller) return;
                views.delete(root);
                if (focused === root) focused = null;
                const state = groupState(root);
                if (state && state.owner === root) {
                    state.owner = null;
                    // Retain the user's open/closed choice when a pane closes.
                    const replacement = Array.from(views.keys()).find(candidate => visible(candidate) && groupState(candidate) === state);
                    if (replacement) displayInspector(replacement, state);
                }
            };
        },
        activate, beginSelection, syncToggle, openerFor,
        layoutChanged(group) {
            // Reordering slots changes which toggle must remain reachable in an
            // overlay, even when neither pane's size or inspector owner changes.
            const state = inspectors.get(group);
            if (state?.owner) views.get(state.owner)?.refreshPanelLayout();
            syncToggle(group);
        },
        get: root => views.get(root) || null,
        panelChanged(root, open) {
            const state = groupState(root);
            if (!state || state.changing) return;
            if (open) {
                state.changing = true;
                const previous = views.get(state.owner);
                if (previous && state.owner !== root) previous.closePanel(false, false);
                state.owner = root;
                state.open = true;
                state.changing = false;
            } else if (state.owner === root) {
                state.open = false;
            }
            syncToggle(root.closest('[data-task-pane-group]'));
        },
        toggle(root, options) {
            const group = root.closest('[data-task-pane-group]');
            if (group && slotsFor(group).length > 1 &&
                focused && focused.closest('[data-task-pane-group]') === group && !focused.closest('[hidden]')) root = focused;
            const controller = views.get(root);
            if (!controller) return;
            const state = groupState(root);
            focused = root;
            if (!state) {
                if (controller.isPanelOpen()) controller.closePanel(undefined, options?.focus);
                else controller.openPanel(undefined, undefined, options?.focus);
                return;
            }
            if (state.open && state.owner === root) {
                controller.savePanelPreference?.(false);
                state.open = false;
                controller.closePanel(false, false);
            } else {
                controller.savePanelPreference?.(true);
                state.open = true;
                displayInspector(root, state);
            }
            syncToggle(group);
            controller.recordView?.();
        },
        current
    };
    window.taskWorkspaceFor = element => views.get(rootFor(element)) || null;
    Object.defineProperty(window, 'taskWorkspace', {configurable: true, get: current});
})();
