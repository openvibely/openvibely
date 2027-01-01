(() => {
  const root = document.querySelector('[data-permissions]');
  if (!root || root.initialized) return;
  root.initialized = true;
  const $ = (selector) => root.querySelector(selector);
  const project = $('[data-project]'),
    popup = $('.cp-popup'),
    search = $('[type=search]');
  const table = $('[data-table]'),
    bulk = $('[data-bulk]'),
    sort = $('[data-sort]');
  const error = $('[role=alert]'),
    status = $('[role=status]');
  const url = '/channels/permissions?project_id=' + encodeURIComponent(project.value);
  const labels = {
    x: 'X',
    github: 'GitHub',
    publish_pr: 'Publish PR',
    repository: 'Repositories',
    replace_branch: 'Replace history',
    dm: 'DMs',
    list: 'Access list',
    all: 'Allow all',
    sender: 'Senders',
    account: 'Account',
    user: 'Users',
    public: 'Public interactions',
  };
  const label = (key) => labels[key] || key.replaceAll('_', ' ').replace(/^./, (c) => c.toUpperCase());
  const fieldName = (field) => (field === 'outbound.email' ? 'Recipients' : field === 'inbound.channel' ? 'Channels' : label(field.split('.')[1]));
  const size = 20;
  let selected = new Map();
  let category = 'actions',
    defaults = false,
    page = 0,
    provider = '',
    source = 'All',
    listSource = '';
  const activeSource = () => (category === 'actions' ? source : listSource || source);
  const queries = ['', ''],
    orders = [0, 0],
    fields = {},
    access = {};
  let bulkKey = '',
    listOp = '',
    defaultProvider = '';
  let botDraft;
  function botDraftID() {
    return (botDraft ??= crypto.getRandomValues(new Uint32Array(4)).join('-'));
  }
  let saved = [],
    data = [],
    changes = [],
    pendingChanges = null,
    busy = false,
    dirty = false;
  function el(tag, text, cls) {
    const node = document.createElement(tag);
    if (text != null) node.textContent = text;
    if (cls) node.className = cls;
    return node;
  }
  function button(text, click, cls = 'btn btn-sm btn-ghost') {
    const b = el('button', text, cls);
    b.type = 'button';
    b.onclick = click;
    return b;
  }
  function check(name, checked, change) {
    const input = el('input', null, 'checkbox checkbox-sm cp-check');
    input.type = 'checkbox';
    input.checked = checked;
    input.setAttribute('aria-label', name);
    input.onchange = () => {
      change(input.checked);
      render();
      Array.from(table.querySelectorAll('input'))
        .find((n) => n.getAttribute('aria-label') === name)
        ?.focus({ preventScroll: true });
    };
    return input;
  }
  function hint(b, text) {
    b.title = text;
    b.setAttribute('aria-description', text);
    b.onfocus = () => {
      if (b.matches(':focus-visible')) b.setAttribute('data-source-focus', '');
    };
    b.onblur = () => b.removeAttribute('data-source-focus');
  }
  // Keep growing lists and validation messages inside the viewport.
  const popupSize = new ResizeObserver(() => {
    if (!popup.matches(':popover-open')) return;
    const rect = popup.getBoundingClientRect();
    if (rect.bottom > innerHeight - 8) popup.style.top = Math.max(6, innerHeight - rect.height - 8) + 'px';
    if (rect.right > innerWidth - 8) popup.style.left = Math.max(6, innerWidth - rect.width - 8) + 'px';
  });
  popupSize.observe(popup);
  function show(anchor, ...nodes) {
    popup.trigger = anchor;
    popup.replaceChildren(...nodes);
    if (!popup.matches(':popover-open')) popup.showPopover();
    const rect = anchor.getBoundingClientRect();
    popup.style.left = Math.max(6, Math.min(rect.left, innerWidth - popup.offsetWidth - 8)) + 'px';
    const height = popup.offsetHeight;
    popup.style.top =
      Math.max(
        6,
        Math.min(
          innerHeight - height - 8,
          rect.bottom + height > innerHeight && rect.top > height ? rect.top - height : rect.bottom + 4,
        ),
      ) + 'px';
    popup.querySelector('button,input,select')?.focus({ preventScroll: true });
    popup.scrollTop = 0;
    popup.onkeydown = (e) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        popup.hidePopover();
        anchor.focus({ preventScroll: true });
      }
    };
  }
  function counts() {
    const accounts = data.reduce((n, p) => n + p.changed_accounts, 0),
      providers = data.filter((p) => p.changed_provider).length;
    dirty = accounts + providers > 0;
    status.textContent = dirty
      ? `${accounts} account${accounts === 1 ? '' : 's'}, ${providers} provider${providers === 1 ? '' : 's'} modified`
      : '';
    $('[data-cancel]').hidden = $('[data-save]').hidden = !dirty;
  }
  async function request(payload) {
    const res = await fetch(
      url + (payload ? '' : '&provider=available'),
      payload
        ? { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload) }
        : {},
    );
    const result = await res.json();
    if (!res.ok) throw Error(result.message || `Permissions unavailable (${res.status})`);
    return result;
  }
  // Replay the complete operation sequence against the original versions. Only
  // the server resolves inheritance, verified bindings and net modifications.
  async function update(edits, save = false) {
    if (busy) return;
    const priorField = popup.trigger?.dataset.fieldId;
    busy = true;
    root.inert = true;
    error.textContent = '';
    const next = structuredClone(changes);
    for (const { p, edit } of edits) {
      let change = next.find((c) => c.provider === p.provider);
      if (!change) {
        change = { provider: p.provider, version: p.version, edits: [] };
        next.push(change);
      }
      if (isBot(p)) change.draft = botDraftID();
      change.edits.push(edit);
    }
    pendingChanges = next;
    try {
      const result = await request({ changes: next, preview: !save });
      data = saved.map((p) => result.find((r) => r.provider === p.provider) || p);
      if (save) {
        for (const p of result) {
          p.changed_accounts = 0;
          p.changed_provider = false;
        }
        saved = data;
        botDraft = undefined;
        changes = [];
        selected.clear();
      } else {
        changes = next;
        listOp = '';
      }
      popup.hidePopover();
      render();
      if (!dirty) changes = [];
    } catch (e) {
      if (popup.matches(':popover-open')) {
        popup.querySelector('[role=alert]')?.remove();
        const msg = el('div', e.message, 'text-error');
        msg.role = 'alert';
        popup.append(msg);
        window.openVibelyScrollIntoPanel?.(msg, { container: popup });
      } else error.textContent = e.message;
    } finally {
      pendingChanges = null;
      busy = false;
      root.inert = false;
      if (popup.matches(':popover-open'))
        popup.querySelector('input,button,select')?.focus({ preventScroll: true });
      else if (!save) {
        const focus = selected.size
          ? bulk.querySelector('select')
          : Array.from(table.querySelectorAll('[data-field-id]')).find(
              (n) => n.dataset.fieldId === priorField,
            );
        focus?.focus({ preventScroll: true });
      }
    }
  }
  function resetView() {
    bulkKey = listOp = '';
    page = 0;
    selected.clear();
    popup.hidePopover();
    render();
  }
  function rows() {
    return data
      .flatMap((p) =>
        (defaults ? [{ id: '', name: label(p.provider), values: p.defaults }] : p.accounts || []).map(
          (a) => ({ p, a, keys: Object.keys(p.fields).filter((k) => k.startsWith(category + '.')) }),
        ),
      )
      .filter((r) => r.keys.length);
  }
  function matches({ p, a }, k) {
    if (defaults) return true;
    if (access[category] && access[category] !== a.values[k].mode) return false;
    if (fields[category] && k !== fields[category]) return false;
    const v = a.values[k],
      mode = !v.inherits_mode,
      list = p.fields[k].list && !v.inherits_list;
    switch (activeSource()) {
      case 'Using defaults':
        return !mode && !list;
      case 'Any override':
        return mode || list;
      case 'Mode overridden':
        return mode;
      case 'List overridden':
        return list;
      default:
        return true;
    }
  }
  function filters(anchor) {
    const nodes = [];
    function group(name, options, value, set) {
      const select = el('select', null, 'select select-bordered select-sm w-full');
      select.setAttribute('aria-label', name);
      for (const [key, text] of options) select.add(new Option(text, key, false, value === key));
      select.onchange = () => {
        set(select.value);
        resetView();
        anchor.focus();
      };
      nodes.push(el('label', name), select);
    }
    group(
      'Provider',
      [['', 'All providers'], ...data.map((p) => [p.provider, label(p.provider)])],
      defaults ? defaultProvider : provider,
      (v) => {
        if (defaults) defaultProvider = v;
        else provider = v;
      },
    );
    if (defaults) {
      show(anchor, ...nodes);
      return;
    }
    const sources = ['All', 'Using defaults', 'Any override'];
    if (category !== 'actions') sources.push('Mode overridden', 'List overridden');
    group(
      'Setting source',
      sources.map((s) => [s, s]),
      activeSource(),
      (v) => {
        if (sources.indexOf(v) < 3) {
          source = v;
          listSource = '';
        } else listSource = v;
      },
    );
    if (category !== 'actions')
      group(
        category === 'inbound' ? 'Inbound access' : 'Target access',
        [
          ['', 'All'],
          ...Array.from(new Set(rows().flatMap((r) => r.keys.flatMap((k) => r.p.fields[k].modes))), (k) => [
            k,
            label(k),
          ]),
        ],
        access[category] || '',
        (v) => (access[category] = v),
      );
    group(
      'Field',
      [['', 'All fields'], ...Array.from(new Set(rows().flatMap((r) => r.keys)), (k) => [k, fieldName(k)])],
      fields[category] || '',
      (v) => (fields[category] = v),
    );
    show(anchor, ...nodes);
  }
  function sourceText({ p, a }, k) {
    const f = p.fields[k],
      v = a.values[k],
      counts = p.filters[k];
    if (defaults)
      return (
        `${p.total - counts.custom_mode} inherit mode` +
        (f.list ? `, ${p.total - counts.custom_list} inherit list` : '')
      );
    return (
      (v.inherits_mode ? 'Default mode' : 'Mode overridden') +
      (f.list ? `, ${v.inherits_list ? 'Default list' : 'List overridden'} (${v.count})` : '')
    );
  }
  function fieldButton(row, k) {
    const { p, a } = row,
      v = a.values[k];
    const b = button('', () => editField(b, [row], k, false), 'cp-field');
    b.dataset.fieldId = JSON.stringify([p.provider, a.id, k]);
    b.disabled = defaults && (!p.can_edit_defaults || (p.own_senders_only && k === 'inbound.sender'));
    b.append(
      el('small', fieldName(k)),
      el('span', label(v.mode), a.id && !v.inherits_mode ? 'cp-custom' : ''),
    );
    if (v.mode === 'list') b.append(el('span', ` (${v.count})`, a.id && !v.inherits_list ? 'cp-custom' : ''));
    hint(b, sourceText(row, k));
    return b;
  }
  function render() {
    const all = rows(),
      q = queries[+defaults].trim().toLowerCase();
    const visible = all.filter(
      (r) =>
        (defaults
          ? !defaultProvider || r.p.provider === defaultProvider
          : !provider || r.p.provider === provider) &&
        `${r.a.name || r.a.id} ${label(r.p.provider)}`.toLowerCase().includes(q),
    );
    for (const r of visible) r.keys = r.keys.filter((k) => matches(r, k));
    const list = visible
      .filter((r) => r.keys.length)
      .sort((x, y) => {
        const order = orders[+defaults];
        return (
          (order === 2 && x.p.provider.localeCompare(y.p.provider)) ||
          (order === 1 ? -1 : 1) * (x.a.name || x.a.id).localeCompare(y.a.name || y.a.id)
        );
      });
    // A preview can remove individual fields or entire accounts from the filter.
    // Keep only selected matches across all pages, with their current eligible keys.
    if (selected.size) selected = new Map(list.filter((r) => selected.has(r.a.id)).map((r) => [r.a.id, r]));
    $('.cp-tabs')
      .querySelectorAll('button')
      .forEach((b) => b.setAttribute('aria-pressed', b.textContent.toLowerCase() === category));
    $('.join')
      .querySelectorAll('button')
      .forEach((b, i) => {
        b.classList.toggle('btn-active', i === +defaults);
        b.setAttribute('aria-pressed', i === +defaults);
      });
    search.placeholder = defaults ? 'Search providers…' : 'Search accounts…';
    search.setAttribute('aria-label', defaults ? 'Search providers' : 'Search accounts');
    search.value = queries[+defaults];
    sort.selectedIndex = orders[+defaults];

    $('[data-filters]').classList.toggle(
      'btn-active',
      defaults
        ? !!defaultProvider
        : !!(provider || access[category] || fields[category] || activeSource() !== 'All'),
    );
    $('[data-count]').textContent = `${list.length} of ${all.length}`;
    $('[data-normal]').hidden = !!selected.size;
    bulk.hidden = !selected.size;
    if (selected.size) renderBulk();
    else {
      bulk.replaceChildren();
      bulkKey = listOp = '';
    }
    const rowClass = 'cp-row' + (defaults ? ' cp-provider' : '');
    const head = el('div', null, rowClass);
    head.role = 'row';
    if (!defaults) {
      const n = selected.size;
      const box = check('Select all matching accounts', n > 0 && n === list.length, (on) =>
        list.forEach((r) => (on ? selected.set(r.a.id, r) : selected.delete(r.a.id))),
      );
      box.indeterminate = n > 0 && n < list.length;
      box.disabled = !list.length;
      head.append(box);
    }
    const title = el('span', defaults ? 'Provider' : 'Account');
    title.role = 'columnheader';
    head.append(title);
    table.replaceChildren(head);
    page = Math.min(page, Math.max(0, Math.ceil(list.length / size) - 1));
    for (const r of list.slice(page * size, (page + 1) * size)) {
      const row = el('div', null, rowClass),
        name = r.a.name || r.a.id;
      row.role = 'row';
      if (!defaults)
        row.append(
          check(`Select ${name} (${r.a.id})`, selected.has(r.a.id), (on) =>
            on ? selected.set(r.a.id, r) : selected.delete(r.a.id),
          ),
        );
      const who = el('div');
      who.role = 'rowheader';
      who.append(el('strong', name));
      if (!defaults) who.append(el('div', label(r.p.provider), 'opacity-70 text-xs'));
      const warning = !defaults && r.p.warnings?.[r.a.id];
      if (warning?.connection_status)
        who.append(el('div', warning.connection_status, warning.unavailable ? 'text-xs text-error' : 'text-xs text-warning'));
      const cells = el('div', null, 'cp-fields');
      cells.role = 'cell';
      cells.append(...r.keys.map((k) => fieldButton(r, k)));
      row.append(who, cells);
      table.append(row);
    }
    if (!list.length) table.append(el('p', project.value ? 'No matches' : 'Choose a project', 'py-4'));
    const pages = $('[data-pages]');
    pages.replaceChildren();
    if (list.length > size) {
      const prev = button('Previous', () => {
          page--;
          render();
        }),
        next = button('Next', () => {
          page++;
          render();
        });
      prev.disabled = !page;
      next.disabled = (page + 1) * size >= list.length;
      pages.append(prev, `${page + 1} / ${Math.ceil(list.length / size)}`, next);
    }
    counts();
  }
  function renderBulk() {
    const targets = Array.from(selected.values());
    const keys = Array.from(new Set(targets.flatMap((r) => r.keys)));
    if (!keys.includes(bulkKey)) {
      bulkKey = keys[0];
      listOp = '';
    }
    const eligible = targets.filter((r) => r.keys.includes(bulkKey));
    const count = el('span', `${targets.length} selected`);
    if (targets.length !== eligible.length) count.append(el('small', `${eligible.length} eligible`, 'block'));
    function pick(title, values, current, onchange) {
      const select = el('select', null, 'select select-bordered select-sm');
      select.setAttribute('aria-label', title);
      for (const [key, name] of values) select.add(new Option(name, key, false, key === current));
      select.onchange = () => {
        const v = select.value;
        select.value = current;
        onchange(v);
      };
      return select;
    }
    const field = pick(
      'Permission',
      keys.map((k) => [k, fieldName(k)]),
      bulkKey,
      (v) => {
        bulkKey = v;
        listOp = '';
        renderBulk();
        bulk.querySelector('select').focus();
      },
    );
    bulk.replaceChildren(count, field);
    editField(null, eligible, bulkKey, true, pick);
    bulk.append(
      button('Clear', () => {
        selected.clear();
        render();
        search.focus();
      }),
    );
  }
  const isBot = p => p.direct_members && ['slack', 'discord', 'telegram'].includes(p.provider);
  function editField(anchor, targets, key, multi, pick) {
    const { p, a } = targets[0],
      f = p.fields[key],
      v = a.values[key],
      base = p.defaults[key];
    const items = [],
      wide = 'btn btn-sm btn-ghost w-full';
    function stage(op, extra, eligible) {
      const groups = new Map();
      for (const row of eligible) {
        if (!groups.has(row.p)) groups.set(row.p, []);
        groups.get(row.p).push(row.a.id);
      }
      update(Array.from(groups, ([p, ids]) => ({ p, edit: { ids, field: key, op, ...extra } })));
    }
    function operation(text, eligible, run, active = false) {
      if (!eligible.length) return;
      const b = button(text, () => run(eligible), wide + (active ? ' btn-active' : ''));
      if (active) b.setAttribute('aria-pressed', 'true');
      items.push(b);
      return b;
    }
    const custom = targets.filter(
      ({ a }) => a.id && (!a.values[key].inherits_mode || (f.list && !a.values[key].inherits_list)),
    );
    const customLists = targets.filter((r) => r.a.id && f.list && !r.a.values[key].inherits_list);
    const senderActors = key === 'inbound.sender' && targets.some((r) => r.p.require_run_as);
    const githubSenders = p.provider === 'github' && key === 'inbound.sender';
    const managedX = p.provider === 'x' && p.direct_members;
    const xAccount = managedX && (key === 'inbound.account' || key === 'outbound.account');
    // X and GitHub require individual identities even under Allow all.
    const usesSharedActor = (r) => r.p.require_run_as && !['github', 'x'].includes(r.p.provider);
    const sharedActor = senderActors && targets.some(usesSharedActor);
    function actorPicker(name, current) {
      const select = el('select', null, 'select select-bordered select-sm');
      select.setAttribute('aria-label', name);
      select.add(new Option('Choose user', ''));
      const directory = managedX && !sharedActor ? $('[data-x-users]') : $('[data-users]');
      for (const user of directory.content.querySelectorAll('[data-user]')) {
        select.add(new Option(user.textContent, user.dataset.user));
      }
      if (current) select.value = current;
      select.required = true;
      return select;
    }
    const defaultActor = sharedActor && actorPicker('Run as for Allow all', multi ? '' : v.run_as);
    const original = multi ? [] : v.members || [];
    const members = original.map((m) => ({ ...m }));
    const rebind = new Set();
    const refresh = new Map();
    function validXActors() {
      if (!managedX || !senderActors) return true;
      for (const select of popup.querySelectorAll('select[aria-label^="Run as for "]')) {
        if (!select.reportValidity()) return false;
      }
      return true;
    }
    function listEdits() {
      // Leave unchanged members and their verified assignments untouched.
      const before = new Map(original.map((m) => [m.id, m]));
      const after = new Map(members.map((m) => [m.id, m]));
      const edits = [];
      for (const [operation, from, to] of [['remove', before, after], ['add', after, before]]) {
        const delta = [...from.keys()].filter((id) => {
          if (!to.has(id)) return true;
          const saved = before.get(id);
          const current = after.get(id);
          // Compare the final selection independently of explicit sender rechecks.
          if (senderActors && (saved.run_as || '') !== (current.run_as || '')) return true;
          if (!rebind.has(id)) return false;
          // GitHub already verified the login on Add. Replacing an identical
          // binding would turn an inherited sender list into an account override.
          if (githubSenders)
            return saved.github_id !== current.github_id || saved.github_scope !== current.github_scope;
          return !refresh.has(id) || operation === 'add';
        }).map((id) =>
          operation === 'add' && (senderActors || githubSenders) ? after.get(id) : { id },
        );
        if (delta.length) {
          const edit = { ids: [a.id], field: key, op: operation, members: delta };
          if (operation === 'add' && refresh.size) {
            const ids = delta.map(m => m.id).filter(id => refresh.has(id));
            // Reuse live Add lookups. Only cached IDs still need a provider refresh.
            if (ids.some(id => refresh.get(id) === 'add')) edit.rebind = true;
            edit.refresh_ids = ids.filter(id => refresh.get(id) === 'save');
          }
          edits.push({ p, edit });
        }
      }
      return edits;
    }
    if (multi) {
      const title = (text, rows) => text + (rows.length < targets.length ? ` (${rows.length} eligible)` : '');
      const sameProvider = targets.every((r) => r.p === p);
      if (f.list) {
        const ops = [['', 'Set access']];
        if (sameProvider)
          ops.push(['add', 'Add to list'], ['remove', 'Remove from list'], ['replace', 'Replace list']);
        if (customLists.length) ops.push(['reset_list', title('Reset list to default', customLists)]);
        if (custom.length) ops.push(['defaults', title('Use defaults', custom)]);
        if (!sameProvider) listOp = '';
        bulk.append(
          pick('Operation', ops, listOp, (v) => {
            if (v === 'defaults' || v === 'reset_list')
              return stage(v, {}, v === 'defaults' ? custom : customLists);
            listOp = v;
            renderBulk();
            bulk.children[3]?.focus();
          }),
        );
      }
      if (listOp && f.list) {
        const edit = button(
          'Edit list',
          () => {
            anchor = edit;
            listEditor(listOp, targets, []);
          },
          'btn btn-sm',
        );
        bulk.append(edit);
      } else {
        const modes = new Set(targets.flatMap((r) => r.p.fields[key].modes));
        const allowed = (m) => targets.filter((r) => r.p.fields[key].modes.includes(m));
        const options = [
          ['', f.list ? 'Mode' : 'Choose setting'],
          ...Array.from(modes, (m) => [m, title(label(m), allowed(m))]),
        ];
        if (!f.list && custom.length) options.push(['defaults', title('Use default', custom)]);
        bulk.append(
          pick('Setting', options, '', (m) => {
            if (m === 'defaults') stage(m, {}, custom);
            else if (m === 'all' && sharedActor) {
              if (!defaultActor.reportValidity()) return;
              const groups = allowed(m);
              update(groups.map((r) => ({ p:r.p, edit:{ ids:[r.a.id], field:key, op:'mode', mode:m,
                ...(usesSharedActor(r) ? {run_as:defaultActor.value} : {}) } })));
            } else if (m) stage('mode', { mode: m }, allowed(m));
          }),
        );
      }
      if (sharedActor && !listOp) {
        defaultActor.title = 'Run as for Allow all';
        defaultActor.options[0].text = 'Run as';
        bulk.append(el('span', defaultActor.title, 'cp-actor-label'), defaultActor);
      }
      return;
    }
    operation(f.list ? 'Use defaults' : `Use default (${label(base.mode)})`, custom, (t) =>
      stage('defaults', {}, t),
    );
    for (const mode of f.modes) {
      const b = operation(label(mode), targets, () => {
        if (!validXActors()) return;
        const edits = listEdits();
        if (sharedActor && mode === 'all' && !defaultActor.reportValidity()) return;
        edits.push({ p, edit: { ids: [a.id], field: key, op: 'mode', mode,
          ...(sharedActor && mode === 'all' ? {run_as:defaultActor.value} : {}) } });
        update(edits);
      }, mode === v.mode);
      if (mode === v.mode && a.id && !v.inherits_mode) b.classList.add('cp-custom');
    }
    if (sharedActor) {
      items.push(el('small', 'Run as for Allow all'), defaultActor,
        el('small', p.provider === 'email' ? 'Requires signed email (DKIM). Any verified sender can trigger work under this user with Allow all.' : 'Any eligible sender can trigger work under this user with Allow all.', 'block'));
    }
    if (f.list) {
      operation(`Reset list to default (${base.count})`, customLists, (t) => stage('reset_list', {}, t));
      listEditor(null, targets, items, members);
    } else show(anchor, ...items);
    function listEditor(op, subset, prefix, members = []) {
      const input = el('input', null, 'input input-sm input-bordered');
      input.placeholder = p.provider === 'email' ? 'name@example.com' : key === 'outbound.repository' ? 'host/owner/repository' : 'External ID';
      input.setAttribute('aria-label', 'External ID');
      const receivers = a.id ? subset.map((r) => r.a) : p.accounts;
      // Labels never enter the submitted permission edits. Defaults may span workspaces.
      const addedNames = new Map();
      function destinationLabel(id) {
        const names = new Set(receivers.filter(r => a.id || r.values[key]?.inherits_list)
          .map(r => r.values[key]?.destination_names?.[id]).filter(Boolean));
        const name = addedNames.has(id) ? addedNames.get(id) : names.size === 1 ? [...names][0] : '';
        if (!name) return id;
        return (key.endsWith('.channel') ? '#' : '') + name + ' · ' + id;
      }
      if (xAccount) {
        input.readOnly = true;
        input.value = key === 'outbound.account' ? 'me' : receivers.map((r) => r.x_account).join(', ');
      }
      const line = el('div', null, 'cp-line'),
        entries = el('div');
      const heading = el(
        'strong',
        multi ? `${label(op)} · ${subset.length} eligible` : null,
        !multi && a.id && !v.inherits_list ? 'cp-custom' : '',
      );
      const header = [...prefix, heading];
      if (p.provider === 'github' && key === 'outbound.repository') {
        header.push(el('small', 'In Access list mode, GitHub channel actions are limited to these repositories. Project cloning and syncing are unaffected.', 'block'));
      }
      // Add preserves existing bindings. Replace resolves each sender again.
      const bindings = new Map();
      function userLabel(id) {
        return Array.from($('[data-users]').content.querySelectorAll('[data-user]')).find(
          (user) => user.dataset.user === id,
        )?.textContent || id;
      }
      async function resolveBinding(id) {
        const ids = new Set(subset.map((r) => r.a.id));
        const edits = changes.find((c) => c.provider === p.provider)?.edits || [];
        const edit = { ids: [...ids], field: key, op: op || 'add', members: [{ id }] };
        const previewEdits = [...edits];
        if (rebind.has(id)) previewEdits.push({ ...edit, op: 'remove' });
        // Simulate the confirmed replacement only in this read-only preview.
        // Done still requires confirmation before staging a destructive edit.
        if (op === 'replace') edit.confirm = true;
        const [preview] = await request({
          preview: true,
          changes: [{ provider: p.provider, version: p.version, edits: [...previewEdits, edit] }],
        });
        const values = a.id
          ? preview.accounts.filter((account) => ids.has(account.id)).map((account) => account.values)
          : [preview.defaults];
        if (values.some((v) => v[key].unverified_ids?.includes(id))) return 'Unverified';
        const users = new Set(values.map((v) => v[key].members.find((m) => m.id === id).run_as));
        return users.size === 1 ? userLabel([...users][0]) : 'Varies by account';
      }
      async function showBinding(id, output) {
        try {
          if (!bindings.has(id)) bindings.set(id, resolveBinding(id));
          output.value = await bindings.get(id);
        } catch (e) {
          bindings.delete(id);
          output.value = e.message;
          output.classList.add('text-error');
        }
      }
      function draw() {
        if (!multi) heading.textContent = `Access list (${members.length})`;
        entries.replaceChildren();
        members.forEach((m, i) => {
          const row = el('div', null, 'cp-line');
          row.append(el('span', destinationLabel(m.id)));
          if (p.direct_members && !multi && !rebind.has(m.id) && v.unverified_ids?.includes(m.id)) {
            row.append(el('span', a.id ? 'Unverified · inactive' : 'Unverified on some accounts', 'text-warning'));
          }
          if (senderActors && op !== 'remove') {
            const name = 'Run as for ' + m.id;
            const actor = actorPicker(name, m.run_as);
            if (githubSenders && p.own_senders_only && m.run_as && !actor.value) {
              const binding = el('output', p.read_only_run_as?.[m.run_as] || 'Unavailable user');
              binding.setAttribute('aria-label', name);
              row.append('Run as', binding);
            } else {
              const savedX = managedX && !rebind.has(m.id) && original.find(old => old.id === m.id);
              if (githubSenders || savedX) actor.required = false;
              actor.onchange = () => {
                if (managedX) actor.required = !savedX || !!savedX.run_as;
                m.run_as = actor.value;
              };
              row.append('Run as', actor);
            }
          }
          if (p.provider !== 'email' && !p.direct_members && key === 'inbound.sender' && op !== 'remove') {
            const unverified = !multi && !rebind.has(m.id) && v.unverified_ids?.includes(m.id);
            const binding = el('output', unverified ? 'Unverified' : m.run_as ? userLabel(m.run_as) : 'Checking…');
            binding.setAttribute('aria-label', 'Run as for ' + m.id);
            row.append('Run as', binding);
            if (!unverified && !m.run_as) showBinding(m.id, binding);
          }
          const remove = button('×', () => {
            members.splice(i, 1);
            draw();
            input.focus();
          });
          remove.setAttribute('aria-label', 'Remove ' + m.id);
          row.append(remove);
          entries.append(row);
        });
        filterEntries();
      }
      async function lookupX(id) {
        const account = receivers.find((r) => r.enabled);
        if (!account) throw Error('Enable the X connection before verifying users.');
        const response = await fetch('/channels/x/accounts?project_id=' + encodeURIComponent(project.value), {
          method: 'POST', headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ Operation: 'lookup_member', Connection: account.id, Revision: account.revision, Field: key, Handle: id }),
        });
        const result = await response.json();
        if (!response.ok || !result.id) throw Error(result.message || 'Could not verify this X user.');
        return result;
      }
      async function add() {
        if (input.disabled) return;
        let id = input.value.trim();
        if (githubSenders && id) id = '@' + id.replace(/^@/, '').trim().toLowerCase();
        if (p.provider === 'email' && key === 'inbound.sender') id = id.toLowerCase();
        if (!id) return;
        if (xAccount) {
          const ids = key === 'outbound.account' ? ['me'] : receivers.map((r) => r.x_account);
          for (const account of ids) {
            if (!multi && v.unverified_ids?.includes(account)) rebind.add(account);
            if (!members.some((m) => m.id === account)) members.push({ id: account });
          }
          draw();
          return;
        }
        if (!members.some((m) => m.id === id)) {
          // A legacy GitHub login may lack a numeric ID without being marked unverified.
          const verifyBot = op !== 'remove' && isBot(p);
          const previous = (githubSenders || verifyBot) && original.find((m) => m.id === id);
          if (previous || (!multi && v.unverified_ids?.includes(id))) rebind.add(id);
          const entry = { id };
          if (verifyBot || (githubSenders && op !== 'remove') || (managedX && (op !== 'remove' || !/^\d+$/.test(id)))) {
            popup.querySelector('[role=alert]')?.remove();
            const controls = popup.querySelectorAll('button:not(:disabled), input:not(:disabled), select:not(:disabled)');
            controls.forEach((control) => control.disabled = true);
            try {
              if (verifyBot) {
                const affected = a.id ? receivers : receivers.filter(r => r.values[key].inherits_list);
                if (!affected.length) throw Error('At least one enabled connection must inherit this list.');
                const connections = affected.map(r => r.id);
                const verified = await request({ verify_user: { provider: p.provider, version: p.version, connections,
                  draft: botDraftID(), field: key, id, refresh: !!previous } });
                addedNames.set(id, verified.destination_name);
                if (previous?.run_as) entry.run_as = previous.run_as;
              } else if (managedX) {
                const result = await lookupX(id);
                if (!input.isConnected || !popup.matches(':popover-open')) return;
                entry.id = result.id;
                if (members.some((m) => m.id === entry.id)) {
                  input.value = '';
                  filterEntries();
                  return;
                }
                if (senderActors && op !== 'remove' && result.run_as) entry.run_as = result.run_as;
              } else if (githubSenders) {
                const connections = subset.map(r => r.a.id);
                const verified = await request({ verify_user: { provider: p.provider, version: p.version, connections, field: key, id } });
                if (verified.id !== id || !verified.github_id || !verified.github_scope) throw Error('Check the GitHub username and account selection.');
                entry.github_id = verified.github_id;
                entry.github_scope = verified.github_scope;
                if (previous?.github_id === entry.github_id && previous.github_scope === entry.github_scope && previous.run_as) entry.run_as = previous.run_as;
              }
              if (!input.isConnected || !popup.matches(':popover-open')) return;
            } catch (e) {
              if (!input.isConnected) return;
              if (previous) {
                // A failed refresh must not turn into a removal when Done is clicked.
                rebind.delete(id);
                members.splice(original.indexOf(previous), 0, { ...previous });
                input.value = '';
                draw();
              }
              const msg = el('div', e.message, 'text-error');
              msg.role = 'alert';
              line.after(msg);
              return;
            } finally {
              controls.forEach((control) => control.disabled = false);
              if (input.isConnected && popup.matches(':popover-open')) input.focus();
            }
          }
          // Removing and re-adding a saved ID explicitly refreshes it. Editing Run as alone does not.
          if (!multi && p.direct_members && !githubSenders && original.some((m) => m.id === entry.id)) {
            rebind.add(entry.id);
            const resolvedHandle = managedX && entry.id !== id;
            refresh.set(entry.id, verifyBot || resolvedHandle ? 'add' : 'save');
          }
          members.push(entry);
        }
        input.value = '';
        draw();
        input.focus();
      }
      function filterEntries() {
        const term = xAccount ? '' : input.value.trim().toLowerCase();
        Array.from(entries.children).forEach((row) => {
          row.hidden = !row.firstChild.textContent.toLowerCase().includes(term);
        });
      }
      input.oninput = filterEntries;
      input.onkeydown = (e) => {
        if (e.key === 'Enter') {
          e.preventDefault();
          add();
        }
      };
      line.append(input, button('Add', add));
      draw();
      const done = button(
        'Done',
        async () => {
          if (!validXActors()) return;
          if (!multi) {
            const edits = listEdits();
            if (sharedActor && v.mode === 'all' && defaultActor.value && defaultActor.value !== v.run_as) {
              edits.push({p, edit:{ids:[a.id],field:key,op:'mode',mode:'all',run_as:defaultActor.value}});
            }
            if (edits.length) return update(edits);
          }
          if (!multi || (op !== 'replace' && !members.length)) {
            popup.hidePopover();
            anchor.focus();
            return;
          }
          const confirmReplace =
            op === 'replace' && subset.length > 1 && subset.some((r) => r.a.values[key].count);
          if (confirmReplace) {
            const confirmed = await window.openVibelyConfirm(
              `Replace access lists for ${subset.length} accounts?`,
            );
            if (!root.isConnected) return;
            show(anchor, ...header, line, entries, done);
            if (!confirmed) return;
          }
          if (xAccount && key === 'inbound.account') {
            return update(subset.map(({a}) => ({p, edit: {ids: [a.id], field:key, op,
              members: members.filter((m) => m.id === a.x_account), confirm:confirmReplace}})));
          }
          stage(op, { members, confirm: confirmReplace }, subset);
        },
        'btn btn-sm btn-primary',
      );
      show(anchor, ...header, line, entries, done);
    }
  }
  const requested=new URLSearchParams(location.search).get('tab');
  if(['inbound','outbound','actions'].includes(requested))category=requested;
  for (const b of $('.cp-tabs').children)
    b.onclick = () => {
      if(b.textContent==='Access'){location.assign(url+'&view=access');return;}
      category = b.textContent.toLowerCase();
      resetView();
    };
  for (const b of $('.join').children)
    b.onclick = () => {
      defaults = b.textContent === 'Defaults';
      resetView();
    };
  search.oninput = () => {
    queries[+defaults] = search.value;
    resetView();
  };
  sort.onchange = () => {
    orders[+defaults] = sort.selectedIndex;
    resetView();
  };
  $('[data-filters]').onclick = (e) => filters(e.currentTarget);
  $('[data-cancel]').onclick = () => {
    botDraft = undefined;
    changes = [];
    data = saved;
    error.textContent = '';
    resetView();
  };
  $('[data-save]').onclick = () => update([], true);
  const mounted = () => root.isConnected && (dirty || busy);
  root.permissionDraftForCopy = () => {
    if (!mounted()) return '';
    const lines = ['Channel permissions · ' + project.selectedOptions[0].textContent.trim()];
    if (busy) lines.push('A request is still in progress. Check the saved permissions before reapplying changes.');
    for (const { provider, edits } of pendingChanges || changes) {
      for (const { ids, field, op, mode, members, run_as } of edits) {
        const accounts = ids.map((id) => id || 'Defaults').join(', ');
        const values = run_as || members?.map((m) => m.run_as ? `${m.id} (Run as ${m.run_as})` : m.id).join(', ');
        lines.push([label(provider), accounts, field, label(mode || op), values].filter(Boolean).join(' · '));
      }
    }
    return lines.join('\n');
  };
  const leave = () => !mounted() || (!busy && window.confirm('Discard unsaved permission changes?'));
  project.onchange = async () => {
    if (!(await root.confirmLeave())) {
      project.value = new URL(url, location.origin).searchParams.get('project_id');
      return;
    }
    dirty = false;
    location.assign('/channels/permissions?project_id=' + encodeURIComponent(project.value));
  };
  const controller = new AbortController(),
    options = { capture: true, signal: controller.signal };
  // The workspace dialog already confirmed leaving this editor.
  root.discardForWorkspaceChange = () => controller.abort();
  const observer = new MutationObserver(() => {
    if (!root.isConnected) {
      controller.abort();
      popupSize.disconnect();
      observer.disconnect();
    }
  });
  observer.observe(document.body, { childList: true, subtree: true });
  window.addEventListener(
    'beforeunload',
    (e) => {
      if (mounted()) {
        e.preventDefault();
        e.returnValue = '';
      }
    },
    options,
  );
  window.addEventListener(
    'htmx:beforeRequest',
    (e) => {
      if (e.detail.target?.id === 'main-content' && !leave()) {
        e.preventDefault();
        e.stopImmediatePropagation();
      }
    },
    options,
  );
  window.addEventListener(
    'click',
    (e) => {
      if (
        !mounted() ||
        e.button !== 0 ||
        e.metaKey ||
        e.ctrlKey ||
        e.shiftKey ||
        e.altKey ||
        !e.target.closest('a[hx-target="#main-content"],a[data-settings-back]')
      )
        return;
      if (e.target.closest('a').getAttribute('aria-current') === 'page') return;
      e.preventDefault();
      e.stopImmediatePropagation();
      const link = e.target.closest('a');
      root.confirmLeave().then((ok) => {
        if (ok && root.isConnected) link.click();
      });
    },
    options,
  );
  root.confirmLeave = async () => {
    if (!mounted()) return true;
    if (busy || !(await window.openVibelyConfirm('Discard unsaved permission changes?'))) return false;
    $('[data-cancel]').click();
    return true;
  };
  const current = new URL(url, location.origin).href;
  window.addEventListener(
    'popstate',
    (e) => {
      if (!leave()) {
        e.stopImmediatePropagation();
        history.pushState(null, '', current);
      }
    },
    options,
  );
  render();
  if (project.value)
    request()
      .then((result) => {
        saved = data = result;
        render();
      })
      .catch((e) => (error.textContent = e.message));
})();
