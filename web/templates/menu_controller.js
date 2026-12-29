// Shared popup lifecycle. Adapters own rendering, positioning and selection only.
(function () {
  if (window.ovMenuController) return;
  // Loading gates the menu. Transfers and Git execution can lock it independently.
  function updatePickerLoading(button, {loading, known = true, locked = false}) {
    button.disabled = loading || locked;
    if (loading) button.setAttribute('aria-busy', 'true');
    else button.removeAttribute('aria-busy');
    button.toggleAttribute('data-picker-skeleton', loading && !known);
  }
  const active = new Set();
  const value = source => typeof source === 'function' ? source() : source;
  function create(config) {
    let opened = false;
    const handle = {
      trigger: () => value(config.trigger),
      panels: () => (value(config.panels) || []).filter(Boolean),
      isOpen: () => config.isOpen ? !!config.isOpen() : opened,
      contains(target) {
        return !!(handle.trigger()?.contains(target) || handle.panels().some(panel => panel.contains(target)) || config.contains?.(target));
      },
      sync() {
        if (handle.isOpen()) active.add(handle); else active.delete(handle);
      },
      open(event) {
        if (handle.isOpen()) { handle.sync(); return; }
        const trigger = handle.trigger();
        if (trigger && (!trigger.isConnected || trigger.disabled || trigger.getAttribute('aria-disabled') === 'true')) return;
        window.syncOpenDropdownMenus?.();
        for (const other of Array.from(active)) if (other !== handle) other.close(false);
        opened = true;
        active.add(handle);
        try { config.open(event); } catch (error) { opened = false; active.delete(handle); throw error; }
        if (trigger) trigger.setAttribute('aria-expanded', 'true');
        handle.sync();
      },
      close(restoreFocus = false) {
        const trigger = handle.trigger();
        const wasOpen = handle.isOpen();
        opened = false;
        active.delete(handle);
        if (wasOpen) config.close();
        if (trigger) trigger.setAttribute('aria-expanded', 'false');
        if (restoreFocus && trigger?.isConnected) {
          if (config.restoreFocus) config.restoreFocus(trigger);
          else trigger.focus({preventScroll: true});
        }
      },
      dismiss(event) { config.dismiss?.(event); handle.close(false); },
      beforeSwap() {
        // Kanban captures the open menu and focus before cleanup calls detach.
        if (!config.detach) handle.close(false);
      },
      toggle(event) { if (handle.isOpen()) handle.close(true); else handle.open(event); },
      escape(event) {
        if (config.escape && config.escape(event) === false) return;
        handle.close(true);
      },
      destroy() {
        if (config.detach) { opened = false; active.delete(handle); config.detach(); }
        else handle.close(false);
      },
    };
    return handle;
  }
  function menus() {
    window.syncOpenDropdownMenus?.();
    return Array.from(active).filter(menu => {
      if (!menu.isOpen()) { active.delete(menu); return false; }
      const trigger = menu.trigger();
      if ((trigger && !trigger.isConnected) || !menu.panels().some(panel => panel.isConnected)) {
        menu.destroy(); return false;
      }
      const modal = document.querySelector('dialog:modal');
      return !modal || modal.contains(trigger) || menu.panels().some(panel => modal === panel || modal.contains(panel));
    });
  }
  function outside(event) {
    if (event.type === 'pointerdown' && event.button !== 0) return;
    const outsideMenus = menus().filter(menu => !menu.contains(event.target));
    if (!outsideMenus.length) return;
    // Leave the layer in place through release; consume both halves of dismissal.
    event.preventDefault();
    event.stopImmediatePropagation();
    if (event.type === 'click') outsideMenus.forEach(menu => menu.dismiss(event));
  }
  window.addEventListener('pointerdown', outside, true);
  window.addEventListener('click', outside, true);
  // Menu Escape takes precedence over page shortcuts; adapters can dismiss a nested panel first.
  window.addEventListener('keydown', event => {
    if (event.defaultPrevented || event.isComposing || event.keyCode === 229 || event.key !== 'Escape') return;
    const menu = menus().at(-1);
    if (!menu) return;
    event.preventDefault(); event.stopImmediatePropagation(); menu.escape(event);
  }, true);
  document.addEventListener('cancel', event => {
    const menu = menus().find(menu => menu.panels().some(panel => panel === event.target || event.target.contains(panel)));
    if (!menu) return;
    event.preventDefault(); menu.close(true);
  }, true);
  document.addEventListener('htmx:beforeSwap', event => {
    const target = event.detail?.target;
    if (!target || event.detail.shouldSwap === false) return;
    for (const menu of Array.from(active)) {
      if (target.contains(menu.trigger()) || menu.panels().some(panel => target.contains(panel))) menu.beforeSwap();
    }
  }, true);
  document.addEventListener('htmx:beforeCleanupElement', event => {
    const node = event.detail?.elt || event.target;
    for (const menu of Array.from(active)) {
      if (node === menu.trigger() || node.contains(menu.trigger()) || menu.panels().some(panel => node === panel || node.contains(panel))) menu.destroy();
    }
  });
  document.addEventListener('htmx:beforeHistorySave', () => {
    menus().forEach(menu => menu.close(false));
  });
  new MutationObserver(() => {
    for (const menu of Array.from(active)) {
      if ((menu.trigger() && !menu.trigger().isConnected) || !menu.panels().some(panel => panel.isConnected)) menu.destroy();
      else if (!menu.isOpen()) active.delete(menu);
    }
  }).observe(document.documentElement, {childList: true, subtree: true});
  // Callers supply visible, enabled options in display order. Some pickers
  // keep focus in the search field while moving a separate highlight.
  function arrowOption(event, items, current = document.activeElement) {
    if (!items.length || (event.key !== 'ArrowDown' && event.key !== 'ArrowUp')) return null;
    event.preventDefault();
    const index = items.indexOf(current);
    if (event.key === 'ArrowDown') return items[(index + 1) % items.length];
    return items[index <= 0 ? items.length - 1 : index - 1];
  }
  function searchPattern(text, exact) {
    const literal = text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    return new RegExp(exact ? '^' + literal + '$' : literal, 'iu');
  }
  // Only opted-in groups participate, so actions like “Add tag” cannot win.
  function exactOption(items, query) {
    if (!query) return null;
    const equals = searchPattern(query, true);
    for (const item of items) {
      const mode = item.parentElement.dataset.preferExactValue;
      if (mode === undefined || item.disabled || item.hidden) continue;
      const value = item.dataset.value ?? item.value;
      if (mode === 'case-sensitive' ? value === query : equals.test(value)) return item;
    }
    return null;
  }
  // Adapters supply rows in display order. Read them on demand because both
  // local filtering and server responses can replace the available options.
  function searchable({search, list, options, key = el => el.dataset.value ?? el.value ?? el.id, empty, fallback}) {
    const visible = el => el && !el.closest('[hidden], .hidden, [inert]');
    const enabled = el => !el.matches(':disabled, [aria-disabled="true"]');
    const items = () => Array.from(options()).filter(el => visible(el) && enabled(el));
    function focusSearch() {
      const target = visible(search) && enabled(search) ? search : value(fallback);
      target?.focus({preventScroll: true});
    }
    function open({reset = true} = {}) {
      if (reset && search) search.value = '';
      if (list) list.scrollTop = 0;
      focusSearch();
    }
    function filter(text = el => el.textContent, available = () => true) {
      const matches = searchPattern(search.value.trim());
      const results = [];
      for (const row of options()) {
        const hidden = !available(row) || !matches.test(text(row));
        if (row.hidden !== hidden) row.hidden = hidden;
        if (!hidden && visible(row)) results.push(row);
      }
      if (empty) empty.hidden = results.length > 0;
      return results.filter(enabled);
    }
    // A virtual highlight can move while focus stays in the search input.
    // Tab and Shift+Tab retain the browser's normal focus order.
    function keydown(event, config = {}) {
      if (event.defaultPrevented || event.isComposing || event.keyCode === 229 || event.altKey || event.metaKey || event.ctrlKey || event.shiftKey) return false;
      if (!['ArrowUp', 'ArrowDown', 'Enter'].includes(event.key)) return false;
      const {items: rows = items(), current = event.target, move, activate} = config;
      if (event.key === 'Enter') {
        if (activate === false) return false;
        const row = rows.includes(current) ? current : event.target === search ? rows[0] : null;
        if (!row && event.target !== search) return false;
        // Keep Enter in the search field from submitting the enclosing form.
        event.preventDefault();
        if (!row) return true;
        if (activate) activate(row); else row.click();
      } else {
        const next = arrowOption(event, rows, current);
        if (!next) return false;
        if (move) move(next); else next.focus({preventScroll: true});
        window.openVibelyScrollIntoPanel?.(next);
      }
      return true;
    }
    // Snapshot just before replacing results, never when a request starts.
    // The user may have typed more or moved focus while waiting for a response.
    function snapshot() {
      const active = document.activeElement;
      const row = Array.from(options()).find(el => el === active || el.contains(active));
      return {query: search?.value, scrollTop: list?.scrollTop, searchFocused: active === search, key: row && key(row)};
    }
    function restore(state) {
      if (search && state.query != null && search.value !== state.query) search.value = state.query;
      if (list) list.scrollTop = state.scrollTop;
      if (state.key != null) {
        const row = items().find(el => key(el) === state.key);
        if (row) {
          row.focus({preventScroll: true});
          return;
        }
      }
      if (state.searchFocused || state.key != null) focusSearch();
    }
    function refresh(render) {
      const state = snapshot();
      render();
      restore(state);
    }
    return {open, items, filter, keydown, snapshot, restore, refresh};
  }
  window.ovMenuController = {create, searchable, arrowOption, searchPattern, exactOption, updatePickerLoading};
})();
