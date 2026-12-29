(() => {
  const modal = document.getElementById('x_config_modal');
  if (!modal || modal.openAccount) return;
  const native = document.documentElement.dataset.openvibelyNativeWindow === 'true';
  const $ = (q) => modal.querySelector(q),
    form = $('[data-x-form]'),
    fields = $('[data-x-fields]');
  const f = form.elements,
    project = f.project,
    account = f.account,
    callback = $('[data-x-callback]'),
    setupError = $('[data-x-setup-error]'),
    message = $('[data-x-message]');
  let accounts = [],
    current,
    setupProblem = '',
    originProblem = '',
    generation = 0,
    selectedCard;
  const assignments = new Map();
  const authors = $('[data-x-authors]'), authorForm = authors.querySelector('form'),
    authorList = $('[data-x-author-list]'), savedAuthors = Array.from(authorList.children);
  const added = new Map(), removed = new Set();
  function drawAuthors() {
    const rows = savedAuthors.filter((row) => row.dataset.xAuthorizedProjectId === project.value &&
      !removed.has(row.dataset.xAuthorizedUserId));
    for (const a of added.values()) {
      const row = document.createElement('div');
      row.className = 'flex flex-wrap items-center justify-between rounded-box bg-base-200 px-3 py-2';
      row.dataset.xUserId = a.XUserID;
      const label = document.createElement('span');
      label.style.overflowWrap = 'anywhere';
      label.textContent = (a.Username ? `@${a.Username} ` : '') + `ID ${a.XUserID}` +
        (a.ApplicationUserID ? ` · Run as ${a.ApplicationUserID}` : '');
      const button = document.createElement('button');
      button.type = 'button';
      button.className = 'btn btn-ghost btn-xs text-error';
      button.textContent = 'Delete';
      row.append(label, button);
      rows.push(row);
    }
    authorList.replaceChildren(...rows);
    authors.querySelector('p').hidden = rows.length > 0;
    updateSave();
  }
  authorForm.onsubmit = (event) => {
    event.preventDefault();
    const fields = authorForm.elements;
    const id = fields.x_user_id.value;
    if (Array.from(authorList.children).some((row) => row.dataset.xUserId === id))
      return notify('This author is already listed.', true);
    added.set(id, { XUserID: id, Username: fields.x_username.value.trim().replace(/^@/, ''),
      ApplicationUserID: fields.application_user_id.value });
    authorForm.reset();
    notify('');
    drawAuthors();
  };
  authorList.onclick = (event) => {
    const row = event.target.closest('button')?.closest('[data-x-user-id]');
    if (!row) return;
    if (row.dataset.xAuthorizedUserId) removed.add(row.dataset.xAuthorizedUserId);
    else added.delete(row.dataset.xUserId);
    drawAuthors();
  };
  const selection = (a) => `channel:x:${a.Connection.Revision}:${a.Connection.ID}:${a.AssignmentSetRevision}`;
  const op = (name) => $(`[data-op="${name}"]`);
  const params = () => '?project_id=' + encodeURIComponent(project.value);
  function notify(text, failed = false) {
    message.textContent = text;
    message.classList.toggle('text-error', failed);
    if (text) window.openVibelyScrollIntoPanel?.(message);
  }
  async function api(path, body, onHeaders) {
    const res = await fetch(
      '/channels/x/' + path + params(),
      body
        ? { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }
        : {},
    );
    const result = await res.json();
    if (!res.ok) throw Error(result.message || 'X request failed');
    onHeaders?.(res.headers);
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
    authors.disabled = true;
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
        op('test').disabled = op('verify').disabled = !current?.Connection.Enabled;
        authors.disabled = !current;
        updateSave();
      }
    }
  }
  const save = $('[form="x-consent"]');
  let originalAccount, checkingApp = false;
  function pendingSettings() {
    if (!current || current.Problem === 'disconnected') return;
    const edits = [];
    if (f.Default.checked !== !!current.Assignment.Default)
      edits.push({ Project: project.value, Revision: current.Assignment.Revision, Active: true, Default: f.Default.checked });
    for (const [Project, a] of assignments) {
      if (a.checked !== a.Active) edits.push({ Project, Revision: a.Revision, Active: a.checked });
    }
    const settings = {};
    if (edits.length) settings.Assignments = edits;
    if (added.size) settings.AddAuthors = Array.from(added.values());
    if (removed.size) settings.RemoveAuthors = Array.from(removed);
    if (f.Enabled.checked !== current.Connection.Enabled) settings.Enabled = f.Enabled.checked;
    if (Object.keys(settings).length) return settings;
  }
  function updateSave() {
    const payload = accountSettings();
    const accountChanged = JSON.stringify(payload) !== originalAccount;
    payload.AppCap = f.AppCap.valueAsNumber;
    const limitChanged = current && payload.AppCap !== current.AppCap;
    const settings = pendingSettings();
    // Only OAuth needs the registered browser origin. A mixed edit still requires consent.
    const settingsOnly = !accountChanged && (settings || limitChanged);
    const problem = setupProblem || (settingsOnly ? '' : originProblem);
    setupError.textContent = problem;
    setupError.hidden = !problem;
    save.disabled = fields.disabled || fields.hidden || checkingApp || !!problem;
    save.textContent = current && !accountChanged && !settings && !limitChanged ? 'Reconnect X' : 'Save';
    return { payload, accountChanged, limitChanged, settings };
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
    added.clear();
    removed.clear();
    authorForm.reset();
    current = a;
    const off = !a || a.Problem === 'disconnected';
    for (const name of ['controls', 'assignment', 'verify', 'authors']) $(`[data-x-${name}]`).hidden = off;
    f.destination.value = '';
    assignments.clear();
    f.Assigned.parentElement.hidden = true;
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
    f.Default.parentElement.hidden = !!a && off;
    f.Default.checked = !!a?.Assignment.Default;
    f.Enabled.checked = !!a?.Connection.Enabled;
    originalAccount = JSON.stringify(accountSettings());
    drawAuthors();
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
    setupProblem = originProblem = '';
    callback.hidden = true;
    configure(null);
    account.replaceChildren(new Option('New account', ''));
    accounts = [];
    $('[data-x-account]').hidden = true;
    fields.hidden = true;
    save.disabled = true;
    if (!project.value) return;
    run(async (active) => {
      const rows = await api('accounts', null, (headers) => {
        if (!active()) return;
        const url = headers.get('X-OV-X-Callback');
        callback.hidden = !url;
        callback.querySelector('input').value = url || '';
        setupProblem = headers.get('X-OV-X-Setup-Error') || '';
        const origin = url && new URL(url).origin;
        if (!native && origin && origin !== location.origin) {
          originProblem = `Open Channels at ${origin} to connect X, or correct APP_BASE_URL or OV_X_REDIRECT_URI and restart.`;
        }
      });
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
    for (const name of ['Intake', 'Responses', 'WrittenApproval', 'AutomationConsent'])
      payload[name] = f[name].checked;
    for (const name of ['ReplyOptIn', 'DMOptIn'])
      payload[name] = f[name].value.split(/[\s,]+/).filter(Boolean);
    if (!current) payload.Default = f.Default.checked;
    return payload;
  }
  form.onsubmit = (e) => {
    e.preventDefault();
    const { payload, accountChanged, limitChanged, settings } = updateSave();
    if (save.disabled) return;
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
      const warnings = [];
      if (removed.size) warnings.push(`Remove ${removed.size} mention author(s) across all X accounts in this project?`);
      if (limitChanged) warnings.push('Change the limit for every account using this app?');
      if (settings?.Enabled === false) warnings.push(`Disable @${current.Connection.DisplayName} for all projects?`);
      for (const edit of settings?.Assignments || []) {
        if (edit.Project === project.value) continue;
        const name = Array.from(f.destination.options).find((o) => o.value === edit.Project).text;
        warnings.push(`${edit.Active ? 'Assign' : 'Unassign'} @${current.Connection.DisplayName} · ${name}?`);
      }
      if (warnings.length && (!(await window.openVibelyConfirm(warnings.join('\n'))) || !active())) return;
      const limit = limitChanged ? { AppRevision: current.AppRevision, AppCap: payload.AppCap } : {};
      if (!accountChanged && settings) {
        const result = await manage('save_settings', { Settings: settings, ...limit });
        if (!active()) return;
        if (result.ReloadFailed) return notify('Settings saved, but connections failed to reload. Refresh Channels.', true);
        location.reload();
        return;
      }
      if (!accountChanged && limitChanged) {
        const result = await manage('set_app_cap', limit);
        if (!active()) return;
        for (const a of accounts) {
          if (a.Connection.Scope === current.Connection.Scope) Object.assign(a, result);
        }
        notify('Shared limit saved.');
        return;
      }
      if (settings) payload.Settings = settings;
      if (limitChanged) payload.AppRevision = current.AppRevision;
      const query = new URLSearchParams(location.search);
      query.set('project_id', project.value);
      if (native) {
        const { state } = await api('oauth/desktop', payload);
        if (!active()) return;
        f.Secret.value = f.AppBearer.value = '';
        notify('Complete X sign-in in your system browser using the same OpenVibely account.');
        while (active()) {
          await new Promise(resolve => setTimeout(resolve, 1500));
          if (!active()) return;
          const { status, id } = await api('oauth/status', { State: state });
          if (!active()) return;
          if (status === 'pending') continue;
          if (!id) return notify('X authorization failed. Please try again.', true);
          sessionStorage.setItem('ov-x-result', JSON.stringify({ id, status, query: query.toString() }));
          location.replace('/channels?' + query);
          return;
        }
        return;
      }
      const result = await api('oauth/start', payload);
      if (!active()) return;
      const redirect = new URL(result.url);
      if (redirect.origin !== 'https://x.com' || !redirect.searchParams.get('state'))
        throw Error('Invalid X authorization URL');
      sessionStorage.setItem('ov-x:' + redirect.searchParams.get('state'), query.toString());
      f.Secret.value = f.AppBearer.value = '';
      location.assign(redirect.href);
    });
  };
  f.Assigned.oninput = () => {
    assignments.get(f.destination.value).checked = f.Assigned.checked;
  };
  f.destination.onchange = () => {
    const Project = f.destination.value;
    f.Assigned.parentElement.hidden = true;
    if (!Project) return;
    run(async (active) => {
      if (!assignments.has(Project)) {
        const a = await manage('assignment', { Project });
        if (!active()) return;
        assignments.set(Project, { ...a, checked: a.Active });
      }
      f.Assigned.checked = assignments.get(Project).checked;
      f.Assigned.parentElement.hidden = false;
    });
  };
  for (const b of modal.querySelectorAll('[data-op]'))
    b.onclick = () =>
      run(async (active) => {
        const operation = b.dataset.op;
        let extra = {};
        if (operation === 'verify')
          extra = {
            Field: $('[data-x-verify] select').value,
            Handle: $('[data-x-verify] input').value.trim(),
          };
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
