(() => {
  const modal = document.getElementById('x_config_modal');
  if (!modal || modal.openAccount) return;
  const $ = (q) => modal.querySelector(q),
    form = $('[data-x-form]'),
    fields = $('[data-x-fields]');
  const f = form.elements,
    project = f.project,
    account = f.account,
    message = $('[data-x-message]');
  let accounts = [],
    current,
    assignment,
    generation = 0,
    selectedCard;
  const selection = (a) => `channel:x:${a.Connection.Revision}:${a.Connection.ID}`;
  const op = (name) => $(`[data-op="${name}"]`);
  const params = () => '?project_id=' + encodeURIComponent(project.value);
  function notify(text, failed = false) {
    message.textContent = text;
    message.classList.toggle('text-error', failed);
    if (text) message.scrollIntoView({ block: 'nearest' });
  }
  async function api(path, body) {
    const res = await fetch(
      '/channels/x/' + path + params(),
      body
        ? { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }
        : {},
    );
    const result = await res.json();
    if (!res.ok) throw Error(result.message || 'X request failed');
    return result;
  }
  function identity() {
    return current ? { Connection: current.Connection.ID, Revision: current.Connection.Revision } : {};
  }
  function manage(Operation, extra) {
    return api('accounts', { Operation, ...identity(), ...extra });
  }
  async function run(fn) {
    const token = ++generation;
    fields.disabled = true;
    save.disabled = true;
    project.disabled = true;
    op('verify').disabled = true;
    try {
      await fn(() => generation === token && modal.open && modal.isConnected);
    } catch (e) {
      if (token === generation) notify(e.message, true);
    } finally {
      if (token === generation) {
        project.disabled = project.options.length === 1 && !!project.value;
        fields.disabled = !project.value || (!current && !!account.value);
        op('verify').disabled = !current;
        updateSave();
      }
    }
  }
  const save = $('[form="x-consent"]');
  let originalAccount, checkingApp = false;
  function updateSave() {
    save.disabled = fields.disabled || fields.hidden || checkingApp;
    const unchanged = current && f.AppCap.valueAsNumber === current.AppCap &&
      JSON.stringify(accountSettings()) === originalAccount;
    save.textContent = unchanged ? 'Reconnect X' : 'Save';
  }
  form.addEventListener('input', updateSave);
  let appTimer, appRequest = 0;
  function showApp(limit) {
    $('[data-x-secrets]').hidden = !!limit;
    if (limit) f.Secret.value = f.AppBearer.value = '';
    f.AppCap.readOnly = !!limit && (!current || current.Problem === 'disconnected');
    f.AppCap.value = limit || '';
    checkingApp = false;
    updateSave();
  }
  function app() {
    clearTimeout(appTimer);
    const request = ++appRequest;
    const client = f.Client.value.trim();
    const existing = accounts.find((a) => a.Connection.Scope === client);
    if (!client || existing) return showApp(existing?.AppCap);
    // The project account list cannot identify apps used only in other projects.
    checkingApp = true;
    updateSave();
    f.AppCap.value = '';
    f.AppCap.readOnly = true;
    $('[data-x-secrets]').hidden = true;
    notify('');
    appTimer = setTimeout(async () => {
      try {
        const result = await api('accounts', { Operation: 'lookup_app', Client: client });
        if (request === appRequest) showApp(result.AppCap);
      } catch (e) {
        if (request === appRequest) notify(e.message, true);
      }
    }, 250);
  }
  f.Client.oninput = app;
  function configure(a) {
    $('[data-x-authors] [name=project_id]').value = project.value;
    current = a;
    const off = !a || a.Problem === 'disconnected';
    for (const name of ['controls', 'assignment', 'verify', 'authors']) $(`[data-x-${name}]`).hidden = off;
    f.destination.value = '';
    op('assign').disabled = true;
    for (const option of f.destination.options) option.hidden = option.value === project.value;
    $('[data-x-permissions]').href = '/channels/permissions' + params();
    $('[data-x-verify] input').value = '';
    f.Client.readOnly = !!a;
    f.Client.value = a?.Connection.Scope || '';
    f.Secret.value = f.AppBearer.value = '';
    app();
    for (const key of ['Estimate', 'Cap']) f[key].value = a?.[key] || '';
    for (const key of ['DMOptIn', 'ReplyOptIn']) f[key].value = (a?.Options[key] || []).join(', ');
    for (const box of form.querySelectorAll('input[type=checkbox]'))
      box.checked = box.name === 'Scopes' ? !!a?.Options.Scopes?.includes(box.value) : !!a?.Options[box.name];
    f.Default.parentElement.hidden = !!a;
    originalAccount = JSON.stringify(accountSettings());
    updateSave();
    op('toggle').textContent = a?.Connection.Enabled ? 'Disable' : 'Enable';
    op('default').textContent = a?.Assignment.Default ? 'Unset default' : 'Make default';
    $('[data-x-usage]').textContent = a ? `Account ${a.Used} · App ${a.AppUsed}` : '';
    const state = a?.Streaming
      ? 'Streaming'
      : a?.Polling
        ? a.PollHealthy
          ? 'Polling'
          : 'Polling unavailable'
        : '';
    notify(a ? ['@' + a.Connection.DisplayName, state, a.Problem].filter(Boolean).join(' · ') : '');
  }
  account.onchange = () => configure(accounts.find((a) => a.Connection.ID === account.value));
  function load(target, callbackStatus) {
    configure(null);
    account.replaceChildren(new Option('New account', ''));
    accounts = [];
    $('[data-x-account]').hidden = true;
    fields.hidden = true;
    save.disabled = true;
    if (!project.value) return;
    run(async (active) => {
      const rows = await api('accounts');
      if (!active()) return;
      accounts = rows || [];
      const a = accounts.find((a) => (callbackStatus ? a.Connection.ID === target : selection(a) === target));
      if (target && !a) throw Error('X configuration changed. Refresh Channels.');
      const apps = new Set();
      for (const item of accounts) {
        apps.add(item.Connection.Scope);
        if (item.Problem === 'disconnected')
          account.add(new Option('Reconnect @' + item.Connection.DisplayName, item.Connection.ID));
      }
      $('#x-apps').replaceChildren(...Array.from(apps, (id) => new Option(id, id)));
      $('[data-x-account]').hidden = !!a || account.options.length === 1;
      configure(a);
      fields.hidden = false;
      if (callbackStatus === 'reload_failed') {
        notify('Account authorized, but the connection failed to start.', true);
      } else if (callbackStatus === 'connected' && a) {
        notify(a.Connection.Enabled ? 'Connected @' + a.Connection.DisplayName : `Saved @${a.Connection.DisplayName} · Disabled`);
      } else if (callbackStatus) {
        notify('X authorization failed', true);
      }
    });
  }
  project.onchange = () => load(selectedCard);
  modal.openAccount = (target, callbackStatus) => {
    selectedCard = callbackStatus ? undefined : target;
    form.reset();
    modal.showModal();
    load(target, callbackStatus);
  };
  modal.addEventListener('close', () => {
    generation++;
    clearTimeout(appTimer);
    appRequest++;
    form.reset();
    f.Secret.value = f.AppBearer.value = '';
    project.disabled = project.options.length === 1 && !!project.value;
  });
  function accountSettings() {
    const payload = {
      ...identity(),
      Client: f.Client.value.trim(),
      Scopes: Array.from(f.Scopes)
        .filter((b) => b.checked)
        .map((b) => b.value),
    };
    for (const name of ['Secret', 'AppBearer']) if (f[name].value) payload[name] = f[name].value;
    for (const name of ['Estimate', 'Cap']) payload[name] = f[name].valueAsNumber;
    for (const name of ['Intake', 'Responses', 'WrittenApproval', 'AutomationConsent', 'Default'])
      payload[name] = f[name].checked;
    for (const name of ['ReplyOptIn', 'DMOptIn'])
      payload[name] = f[name].value.split(/[\s,]+/).filter(Boolean);
    return payload;
  }
  form.onsubmit = (e) => {
    e.preventDefault();
    if (save.disabled) return;
    const payload = accountSettings();
    const accountChanged = JSON.stringify(payload) !== originalAccount;
    payload.AppCap = f.AppCap.valueAsNumber;
    const limitChanged = current && payload.AppCap !== current.AppCap;
    if (payload.Cap < payload.Estimate || payload.AppCap < payload.Estimate)
      return notify('Limits must cover one request.', true);
    if (!payload.AutomationConsent && (payload.Intake || payload.Scopes.length))
      return notify('Automation consent required.', true);
    if (
      payload.Responses &&
      (!payload.WrittenApproval || !payload.Intake || !payload.Scopes.includes('tweet.write'))
    )
      return notify('Responses require mentions, written approval and tweet.write.', true);
    run(async (active) => {
      if (limitChanged) {
        if (!(await window.openVibelyConfirm('Change the limit for every account using this app?')) || !active()) return;
        if (!accountChanged) {
          const result = await manage('set_app_cap', { AppRevision: current.AppRevision, AppCap: payload.AppCap });
          if (!active()) return;
          for (const a of accounts) {
            if (a.Connection.Scope === current.Connection.Scope) Object.assign(a, result);
          }
          notify('Shared limit saved.');
          return;
        }
        payload.AppRevision = current.AppRevision;
      }
      const result = await api('oauth/start', payload);
      if (!active()) return;
      const redirect = new URL(result.url),
        query = new URLSearchParams(location.search);
      if (redirect.origin !== 'https://x.com' || !redirect.searchParams.get('state'))
        throw Error('Invalid X authorization URL');
      query.set('project_id', project.value);
      sessionStorage.setItem('ov-x:' + redirect.searchParams.get('state'), query.toString());
      f.Secret.value = f.AppBearer.value = '';
      location.assign(redirect.href);
    });
  };
  f.destination.onchange = () => {
    op('assign').disabled = true;
    if (!f.destination.value) return;
    run(async (active) => {
      const result = await manage('assignment', { Project: f.destination.value });
      if (!active()) return;
      assignment = result;
      op('assign').textContent = result.Active ? 'Unassign' : 'Assign';
      op('assign').disabled = false;
    });
  };
  for (const b of modal.querySelectorAll('[data-op]'))
    b.onclick = () =>
      run(async (active) => {
        let operation = b.dataset.op,
          extra = {};
        if (operation === 'toggle') operation = current.Connection.Enabled ? 'disable' : 'enable';
        if (operation === 'default')
          extra = { Default: !current.Assignment.Default, AssignmentRevision: current.Assignment.Revision };
        if (operation === 'assign')
          extra = {
            Project: f.destination.value,
            Active: !assignment.Active,
            AssignmentRevision: assignment.Revision,
          };
        if (operation === 'verify')
          extra = {
            Field: $('[data-x-verify] select').value,
            Handle: $('[data-x-verify] input').value.trim(),
          };
        if (['disable', 'assign'].includes(operation)) {
          const text =
            operation === 'assign'
              ? `${b.textContent} @${current.Connection.DisplayName} · ${f.destination.selectedOptions[0].text}?`
              : `Disable @${current.Connection.DisplayName} for all projects?`;
          if (!(await window.openVibelyConfirm(text)) || !active()) return;
        }
        const result = await manage(operation, extra);
        if (!active()) return;
        if (operation === 'test') return notify('Verified @' + current.Connection.DisplayName);
        if (operation === 'verify')
          return notify(
            result.id +
              (result.run_as
                ? ' · Run as ' + result.run_as
                : extra.Field === 'inbound.sender'
                  ? ' · Bind sender and verify again'
                  : ''),
          );
        location.reload();
      });
  let pending;
  try {
    pending = sessionStorage.getItem('ov-x-result');
  } catch {
    return;
  }
  if (pending) {
    sessionStorage.removeItem('ov-x-result');
    const result = JSON.parse(pending);
    if (new URLSearchParams(result.query).get('project_id') === project.value)
      modal.openAccount(result.id, result.status || 'authorization_failed');
  }
})();
