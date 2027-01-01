(() => {
  const root = document.currentScript?.closest('[data-provider-settings-root]') || document.querySelector('[data-provider-modal-host]:not([data-provider-initialized])') || document.getElementById('providers-container');
  if (!root || root._providerUI) return;
  root.dataset.providerInitialized = 'true';
  const api = root._providerUI = {};
  // Inline modal handlers dispatch to their own root, including editors mounted
  // over Chat/task pages while a Providers page editor may also exist.
  for (const name of ['Action', 'Reconnect', 'Cancel', 'Form', 'Connect', 'Callback', 'Tab', 'EditAuth', 'Thinking', 'Default', 'SelectModel', 'Edit', 'Save']) {
    window['ovProvider' + name] = (...args) => {
      const element = name === 'Edit' ? document.getElementById('provider-edit-' + args[0]) : (args[0]?.target || args[0]);
      return element?.closest?.('[data-provider-settings-root]')?._providerUI?.[name](...args);
    };
  }
  root.querySelectorAll('[data-provider-icon]').forEach(icon => {
    const svg = window._ovModelProviderIcons?.[icon.dataset.providerIcon];
    if (svg) {
      icon.innerHTML = svg;
      icon.querySelector('svg')?.setAttribute('class', 'h-5 w-5');
    }
  });
  // One document listener follows the current cards across HTMX replacements.
  window.ovUpdateProviderIdentityBadges ||= function() {
    const identities = window.openVibelyAccountRail?.providerIdentities;
    if (!identities) return;
    document.querySelectorAll('[data-provider-card]').forEach(card => {
      const identity = identities.get(card.dataset.providerCard);
      const badges = card.querySelector('[data-provider-badges]');
      if (!identities.has(card.dataset.providerCard) || !badges) return;
      let badge = badges.querySelector('[data-provider-account-identity]');
      if (!identity) { badge?.remove(); return; }
      if (!badge) {
        badge = document.createElement('span');
        badge.className = 'badge badge-outline badge-sm max-w-full';
        badge.setAttribute('data-provider-account-identity', '');
        const text = document.createElement('span');
        text.className = 'truncate';
        badge.append(text);
        badges.prepend(badge);
      }
      badge.title = identity;
      badge.firstElementChild.textContent = identity;
    });
  };
  if (!window.ovProviderIdentityListener) {
    window.ovProviderIdentityListener = true;
    document.addEventListener('openvibely:account-identities-updated', window.ovUpdateProviderIdentityBadges);
  }
  queueMicrotask(window.ovUpdateProviderIdentityBadges);
  const actionURL = path => {
    if (root.hasAttribute('data-provider-modal-host')) {
      const url = new URL(path, window.location.origin);
      if (root.dataset.projectId) url.searchParams.set('project_id', root.dataset.projectId);
      return url.pathname + url.search;
    }
    return window.cardCollectionActionURL ? window.cardCollectionActionURL(root, path) : path;
  };
  function accountsChanged() {
    document.body.dispatchEvent(new CustomEvent('accountUsageChanged'));
    document.dispatchEvent(new CustomEvent('openvibely:provider-models-updated'));
    // A pending sign-in can outlive a card refresh. Refresh the currently mounted
    // cards on completion, not the disconnected root that started the sign-in.
    const cards = root.id === 'providers-container' && document.getElementById('providers-container');
    if (cards) {
      const refreshURL = window.cardCollectionActionURL ? window.cardCollectionActionURL(cards, '/providers') : '/providers';
      Promise.resolve().then(() => window.htmx.ajax('GET', refreshURL, {
        source:cards, target:cards, select:'#providers-container', swap:'outerHTML', push:'false',
      })).catch(() => {});
    }
  }
  async function saveAction(path, body) {
    const result = await request(path, {method:'POST', body, headers:{'Accept':'application/json'}});
    if (result.saved !== true) throw Error('Could not complete the action. Try again.');
    accountsChanged();
  }
  api.Action = async function(event) {
    event.preventDefault();
    const form = event.target;
    if (form._providerBusy) return;
    form._providerBusy = true;
    const button = form.querySelector('button');
    button.disabled = true;
    try { await saveAction(new URL(form.action).pathname, new URLSearchParams(new FormData(form))); }
    catch (error) { window.showToast?.(error.message, 'error'); }
    finally { form._providerBusy = false; button.disabled = false; }
  };
  api.AccountsChanged = accountsChanged;
  api.Reconnect = function(button) {
    return window.ovDirectReconnect.start({
      id: button.dataset.providerId, url: actionURL, desktop: root.dataset.desktop === 'true',
      changed: entry => {
        button.disabled = !!entry;
        if (entry?.row && button.isConnected) button.closest('.card-body')?.append(entry.row);
      },
      saved: accountsChanged,
    });
  };
  // Restore pending sign-in controls after HTMX replaces the provider cards.
  // Keep a callback already displayed in the rail there; only adopt detached rows.
  // HTMX executes replacement scripts before detaching the old cards.
  queueMicrotask(() => {
    if (!root.isConnected) return;
    root.querySelectorAll('[data-provider-card] button[onclick*="ovProviderReconnect"]').forEach(button => {
      window.ovDirectReconnect?.observe(button.dataset.providerId, entry => {
        if (!button.isConnected) return;
        button.disabled = !!entry;
        if (entry?.row && !entry.row.isConnected && !entry.cancelled) button.closest('.card-body')?.append(entry.row);
      });
    });
  });
  const status = (form, message) => {
    const connected = message === 'Connected' || message === 'Connected. Save to apply.' || (form._existingConnection && form._connected);
    const identity = form.querySelector('[data-provider-account]');
    if (identity) identity.textContent = connected ? (message === 'Connected. Save to apply.' ? 'Newly connected account' : (form._accountLabel || form.elements.name?.value || 'Connected account')) : 'No account connected';
    form.querySelector('[data-provider-connected]')?.classList.toggle('hidden', !connected);
    form.querySelector('[data-provider-status]').textContent = message === 'Connected' || (message === 'Using saved connection.' && connected) ? '' : message;
  };
  async function request(path, options) {
    const response = await fetch(actionURL(path), options);
    const data = await response.json();
    if (!response.ok) throw Error(data.message || data.error || 'Could not connect account.');
    return data;
  }
  function unlock(form) {
    (form._oauthLocked || []).forEach(el => { el.disabled = false; });
    form._oauthLocked = null;
    form.querySelector('[data-provider-cancel]')?.classList.add('hidden');
  }
  const usesWorkspace = form => root.dataset.hosted === 'true' && form.elements.provider.value === 'openvibely';
  const connectToPreview = 'Connect your account on the Provider tab to see its models.';
  function resetModelDraft(form) {
    form._models = form._selectedModel = null;
    form._originalDefault = '';
    // form.reset() retains values assigned to hidden inputs.
    form.elements.default_id.value = form.elements.model_settings.value = '';
  }
  function releasePreview(id) {
    if (id) fetch(actionURL('/providers/preview'), {method:'DELETE', headers:{'X-Provider-Preview':id}}).catch(() => {});
  }
  function resetPreview(form) {
    releasePreview(form._previewID);
    form.querySelector('[data-provider-error]').textContent = '';
    form._previewID = '';
    form._previewRequest?.abort();
    form._previewRequest = null;
    resetModelDraft(form);
    form.querySelector('[data-provider-model]').replaceChildren();
    const fields = form.querySelector('[data-preview-fields]');
    fields.hidden = fields.disabled = true;
    validateModelNumbers(form);
    const retry = form.querySelector('[data-preview-retry]');
    retry.hidden = true;
    retry.textContent = 'Retry';
    form.querySelector('[data-preview-status]').textContent = form.elements.auth_method.value === 'api_key'
      ? 'Enter your API key on the Provider tab to see available models.' : connectToPreview;
  }
  api.Cancel = function(form) {
    form._oauthGeneration = (form._oauthGeneration || 0) + 1;
    const key = form.elements.oauth_setup_session?.value;
    if (key) fetch(actionURL('/models/oauth/setup'), {method:'DELETE', headers:{'X-Model-OAuth-Setup':key}}).catch(() => {});
    if (form.elements.oauth_setup_session) form.elements.oauth_setup_session.value = '';
    if (form.elements.oauth_connection_id) form.elements.oauth_connection_id.value = form._savedOAuthID ?? 'new';
    unlock(form);
    if (form.matches('[data-provider-create]')) resetPreview(form);
    form.querySelector('[data-provider-callback]')?.classList.add('hidden');
    const callback = form.querySelector('[data-provider-callback-url]');
    if (callback) callback.value = '';
    if (form.querySelector('[data-provider-status]')) status(form, form._existingConnection ? 'Using saved connection.' : 'Connect your account before saving.');
    updateSave(form, !!form._existingConnection);
  };
  api.Form = function(form) {
    const kind = form.elements.provider.value;
    const local = ['ollama','lmstudio','vllm','sglang','litellm','local'].includes(kind);
    const compatible = ['openvibely','lmstudio','vllm','sglang','litellm','local'].includes(kind);
    const names = Array.from(root.querySelectorAll('[data-provider-card]')).filter(card =>
      compatible ? card.dataset.providerType === 'openai_compatible' && card.dataset.providerPreset === kind : card.dataset.providerType === kind
    ).map(card => card.dataset.providerName.trim().toLowerCase());
    const name = form.elements.name;
    name.required = names.length > 0;
    name.placeholder = names.length ? '' : form.elements.provider.selectedOptions[0].textContent;
    form.querySelector('[data-provider-name-label]').textContent = names.length ? 'Name' : 'Name (optional)';
    name.oninput = () => name.setCustomValidity(names.includes(name.value.trim().toLowerCase()) ? 'Choose a distinct connection name' : '');
    name.oninput();
    const managed = kind === 'openvibely';
    const auth = form.elements.auth_method;
    if (local) auth.value = 'api_key';
    if (managed) auth.value = 'oauth';
    if (form._providerKind && form._providerKind !== kind) {
      // Never send the previous provider's key to a new server.
      form.elements.api_key.value = '';
      form.elements.base_url.value = '';
      window.resetSecretInputVisibility?.(form.elements.api_key.id);
    }
    form._providerKind = kind;
    const signature = kind + ':' + auth.value;
    if (form._oauthSignature && form._oauthSignature !== signature) api.Cancel(form);
    form._oauthSignature = signature;
    const needsOAuth = auth.value === 'oauth' && !usesWorkspace(form);
    form.querySelector('[data-provider-auth]').classList.toggle('hidden', local || managed);
    form.querySelector('[data-provider-key]').classList.toggle('hidden', auth.value !== 'api_key' || managed);
    form.elements.api_key.required = !local && !managed && auth.value === 'api_key';
    form.querySelector('[data-provider-endpoint]').classList.toggle('hidden', !local);
    form.querySelector('[data-provider-oauth]').classList.toggle('hidden', !needsOAuth);
    form.querySelector('[data-provider-google]')?.classList.toggle('hidden', kind !== 'gemini');
    updateSave(form, !needsOAuth || !!form.elements.oauth_setup_session.value);
    if (!form._models && auth.value === 'oauth') form.querySelector('[data-preview-status]').textContent = needsOAuth ? connectToPreview : '';
    syncFormSelects(form);
  };
  api.Connect = async function(form, reservedPopup) {
    api.Cancel(form);
    const generation = form._oauthGeneration;
    const dialog = form.closest('dialog');
    const popup = root.dataset.desktop === 'true' ? null : (reservedPopup || window.open('about:blank', '_blank'));
    if (popup) popup.opener = null;
    const body = new URLSearchParams(new FormData(form));
    for (const provider of ['openai', 'anthropic', 'gemini']) body.set(provider + '_auth_type', 'oauth');
    if (body.get('provider') === 'openvibely') { body.set('provider', 'openai_compatible'); body.set('preset_slug', 'openvibely'); }
    const locked = [...form.querySelectorAll('input, select, textarea, button')].filter(el => !el.disabled && !el.matches('[data-provider-cancel], [data-provider-callback-url], [data-provider-callback] button'));
    form._oauthLocked = locked;
    locked.forEach(el => { el.disabled = true; });
    form.querySelector('[data-provider-cancel]').classList.remove('hidden');
    status(form, 'Opening sign-in…');
    const current = () => form.isConnected && dialog.open && form._oauthGeneration === generation;
    try {
      const flow = await request('/models/oauth/setup', {method:'POST', body});
      if (!current()) {
        fetch(actionURL('/models/oauth/setup'), {method:'DELETE', headers:{'X-Model-OAuth-Setup':flow.session_id}}).catch(() => {});
        if (popup) popup.close();
        return;
      }
      form.elements.oauth_setup_session.value = flow.session_id;
      form.elements.oauth_connection_id.value = flow.connection_id || '';
      if (flow.opened) { if (popup) popup.close(); }
      else {
        if (!popup) throw Error('Allow pop-ups, then connect again.');
        popup.location.href = flow.authorization_url;
      }
      form.querySelector('[data-provider-callback]').classList.remove('hidden');
      status(form, 'Finish sign-in in your browser, then return here.');
      const deadline = Date.now() + 10 * 60 * 1000;
      while (current()) {
        const state = await request('/models/oauth/setup/status', {headers:{'X-Model-OAuth-Setup':flow.session_id}});
        if (!current()) return;
        if (state.connected) {
          unlock(form);
          updateSave(form, true);
          form.querySelector('[data-provider-callback]').classList.add('hidden');
          status(form, 'Connected. Save to apply.');
          if (form._guest) form.requestSubmit(form.querySelector('[data-provider-save]'));
          return;
        }
        if (state.progress) status(form, state.progress);
        if (Date.now() >= deadline) throw Error('Sign-in timed out. Connect again to retry.');
        await new Promise(resolve => setTimeout(resolve, 1000));
      }
    } catch (error) {
      if (popup) popup.close();
      if (current()) { api.Cancel(form); status(form, error.message); }
    }
  };
  api.Callback = async function(form) {
    try {
      await request('/models/oauth/manual-complete', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({callback_url:form.querySelector('[data-provider-callback-url]').value})});
      status(form, 'Sign-in completed. Checking connection…');
    } catch (error) { status(form, error.message); }
  };
  api.Tab = function(button, name) {
    const form = button.closest('form');
    if (name === 'models' && form.matches('[data-provider-create]')) previewModels(form);
    form.querySelectorAll('[data-provider-section]').forEach(section => { section.hidden = section.dataset.providerSection !== name; });
    button.parentElement.querySelectorAll('button').forEach(tab => { tab.classList.toggle('tab-active', tab === button); tab.setAttribute('aria-selected', String(tab === button)); tab.tabIndex = tab === button ? 0 : -1; });
  };

  async function previewModels(form) {
    const session = form.elements.oauth_setup_session.value;
    const workspace = usesWorkspace(form);
    const byKey = workspace || form.elements.auth_method.value === 'api_key';
    if (form._oauthLocked || form._models || form._previewRequest) return;
    if (!byKey && !session) return;
    if (byKey && form.elements.api_key.required && !form.elements.api_key.value.trim()) {
      resetPreview(form);
      return;
    }
    const message = form.querySelector('[data-preview-status]');
    const retry = form.querySelector('[data-preview-retry]');
    const controller = form._previewRequest = new AbortController();
    const current = () => !controller.signal.aborted && form.isConnected && form.closest('dialog').open;
    message.textContent = 'Loading models…';
    retry.hidden = true;
    try {
      const signal = controller.signal;
      let result;
      if (byKey) {
        const provider = form.elements.provider.value;
        const body = new URLSearchParams({provider, auth_method:'api_key'});
        if (!workspace) {
          body.set('api_key', form.elements.api_key.value);
          body.set('base_url', form.elements.base_url.value);
        }
        result = await request('/providers/preview', {method:'POST', signal, body});
      } else {
        result = await request('/models/oauth/setup/models', {headers:{'X-Model-OAuth-Setup':session}, signal});
      }
      if (!current()) {
        releasePreview(result.preview_id);
        return;
      }
      if (!result.models?.length) throw Error('No models available for this account.');
      form._previewID = result.preview_id || '';
      const fields = form.querySelector('[data-preview-fields]');
      fields.disabled = false;
      populateModels(form, result.models);
      fields.hidden = false;
      message.textContent = '';
    } catch (error) {
      if (!current()) return;
      message.textContent = error.message || 'Couldn’t load models.';
      retry.hidden = false;
    } finally {
      if (form._previewRequest === controller) form._previewRequest = null;
    }
  }

  function syncSelect(select) {
    if (!select) return;
    let wrapper = select.closest('[data-searchable-selector]');
    if (!wrapper) {
      wrapper = root.querySelector('#provider-select-template').content.firstElementChild.cloneNode(true);
      const id = 'provider-field-' + (window._ovProviderSelectorID = (window._ovProviderSelectorID || 0) + 1);
      select.before(wrapper); wrapper.prepend(select);
      select.hidden = true; select.setAttribute('data-searchable-selector-value','');
      const dialog = wrapper.querySelector('dialog'), search = wrapper.querySelector('[data-searchable-selector-search]'), results = wrapper.querySelector('[data-searchable-selector-results]');
      dialog.id = id + '-dialog'; search.id = id + '-search'; results.id = id + '-results';
      wrapper.querySelector('label').htmlFor = search.id;
      search.setAttribute('aria-controls', results.id);
      wrapper.querySelector('[data-searchable-selector-trigger]').setAttribute('aria-controls',dialog.id);
      select.addEventListener('change', () => syncSelect(select));
    }
    const results = wrapper.querySelector('[data-searchable-selector-results]');
    const rows = Array.from(select.options, option => {
      const button = document.createElement('button'); button.type = 'button';
      button.className = wrapper.querySelector('dialog').dataset.searchableSelectorOptionClass;
      button.setAttribute('data-searchable-selector-option','');
      button.dataset.searchableSelectorId = option.value; button.dataset.searchableSelectorName = option.textContent;
      const label = document.createElement('span'); label.textContent = option.textContent; button.append(label);
      if (option.dataset.default === 'true') { const badge = document.createElement('span'); badge.className = 'badge badge-sm ov-badge-default'; badge.textContent = 'Default'; button.append(badge); }
      button.disabled = option.disabled;
      return button;
    });
    const picker = window.openVibelySearchableSelector;
    picker.refresh(wrapper, () => {
      results.replaceChildren(...rows);
      wrapper.querySelector('[data-searchable-selector-trigger]').disabled = select.disabled;
      picker.sync(wrapper, select.value);
    });
  }
  function syncFormSelects(form) { form.querySelectorAll('select').forEach(syncSelect); }
  api.EditAuth = function(form) {
    const auth = form.elements.auth_method?.value || form._initialAuth;
    if (form._editAuth && form._editAuth !== auth) api.Cancel(form);
    form._editAuth = auth;
    form._existingConnection = auth === form._initialAuth;
    const oauth = form.querySelector('[data-provider-oauth]'), key = form.querySelector('[data-provider-key]');
    if (oauth) oauth.classList.toggle('hidden', auth !== 'oauth');
    if (key) key.classList.toggle('hidden', auth !== 'api_key');
    if (form.elements.api_key) form.elements.api_key.required = auth === 'api_key' && ['openai', 'anthropic', 'gemini'].includes(form.dataset.providerKind);
    updateSave(form, auth !== 'oauth' || form._existingConnection || !!form.elements.oauth_setup_session.value);
    if (oauth && !form.elements.oauth_setup_session.value) {
      status(form, form._existingConnection ? (form._connected ? 'Connected' : 'Sign-in needs attention. Reconnect to continue.') : 'Connect your account before saving.');
      form.querySelector('[data-provider-connect]').textContent = form._guest ? 'Sign in' : form._existingConnection ? 'Reconnect' : 'Connect OAuth';
      if (form._guest) status(form, 'Free guest access');
    }
    syncFormSelects(form);
  };
  function updateSave(form, connectionReady = form._connectionReady) {
    form._connectionReady = connectionReady;
    form.querySelector('[data-provider-save]').disabled = !connectionReady || form.querySelector('[data-provider-model]').disabled;
  }
  function settingValue(input) {
    return input.type === 'checkbox' ? input.checked : input.type === 'number' ? Number(input.value) : input.value;
  }
  function validateModelNumbers(form) {
    const workers = form.querySelector('[data-setting="max_workers"]');
    workers.toggleAttribute('data-unlimited', !workers.validity.badInput && Number(workers.value) === 0);
    // The server checks the global limit only for models included in the edits.
    const ceiling = Number(workers.dataset.ceiling);
    const modelEdited = () => [...form.querySelectorAll('[data-setting]:enabled')].some(input =>
      String(settingValue(input)) !== input.dataset.displayValue);
    const applyCeiling = ceiling > 0 && ceiling < Number.MAX_SAFE_INTEGER &&
      (Number(workers.dataset.displayValue) <= ceiling || modelEdited());
    workers.max = applyCeiling ? ceiling : Number.MAX_SAFE_INTEGER;
    const invalid = form._selectedModel && form.querySelector('input[data-setting]:invalid');
    const picker = form.querySelector('[data-provider-model]');
    const error = form.querySelector('[data-provider-error]');
    if (invalid) {
      const label = invalid.closest('label').querySelector('.label-text').textContent;
      if (invalid.dataset.setting === 'temperature') {
        error.textContent = 'Enter a temperature from 0 to 2.';
      } else if (invalid === workers && applyCeiling && workers.validity.rangeOverflow) {
        error.textContent = 'Max workers cannot exceed the global worker limit of ' + workers.max + '.';
      } else if (invalid.validity.rangeOverflow) {
        error.textContent = label + ' cannot exceed ' + invalid.max + '.';
      } else {
        error.textContent = label + ' must be a whole number of 0 or more.';
      }
    } else if (picker.disabled) {
      error.textContent = '';
    }
    if (picker.disabled !== !!invalid) {
      picker.disabled = !!invalid;
      syncSelect(picker);
      updateSave(form);
    }
    return !invalid;
  }
  function captureModel(form) {
    const model = form._models?.find(m => m.id === form._selectedModel);
    if (!model) return;
    form.querySelectorAll('[data-setting]').forEach(input => {
      if (input.disabled) return;
      const value = settingValue(input);
      if (String(value) === input.dataset.displayValue) return;
      const key = input.dataset.setting;
      model[key] = value;
      model.dirty = true;
      input.dataset.displayValue = String(value);
      if (input.type !== 'number' || !model.effective || !model.defaults) return;
      if (value === 0) model.effective[key] = model.defaults[key];
      // Only the server knows the automatic limits for a custom window.
      for (const limit of ['default_max_tokens', 'compaction_threshold']) {
        if (key === 'context_window' || (key === limit && value === 0)) {
          model.effective[limit] = model.context_window ? null : model.defaults[limit];
        }
      }
    });
  }
  api.Thinking = function(form) {
    const model = form._models?.find(m => m.id === form._selectedModel);
    if (!model) return;
    const mode = form.querySelector('[data-setting="thinking"]').value;
    const thinking = mode === 'enabled' || (mode === '' && model.thinking_enabled);
    const temp = form.querySelector('[data-setting="temperature"]');
    temp.disabled = !model.supports_temperature || (model.temperature_needs_thinking_off && thinking);
    validateModelNumbers(form);
  };
  function syncDefaultCheckbox(form) {
    const checkbox = form.querySelector('[data-model-default]');
    const pending = form.elements.default_id.value;
    checkbox.checked = form._selectedModel === (pending || form._originalDefault);
    checkbox.disabled = checkbox.checked && !pending;
  }
  api.Default = function(form) {
    const checked = form.querySelector('[data-model-default]').checked;
    form.elements.default_id.value = checked && form._selectedModel !== form._originalDefault ? form._selectedModel : '';
    syncDefaultCheckbox(form);
    const picker = form.querySelector('[data-provider-model]');
    const selectedDefault = form.elements.default_id.value || form._originalDefault;
    [...picker.options].forEach(option => { option.dataset.default = String(option.value === selectedDefault); });
    syncSelect(picker);
  };
  api.SelectModel = function(form) {
    const picker = form.querySelector('[data-provider-model]');
    if (form._selectedModel && !validateModelNumbers(form)) {
      picker.value = form._selectedModel;
      syncSelect(picker);
      return;
    }
    captureModel(form);
    form._selectedModel = picker.value;
    const model = form._models?.find(m => m.id === form._selectedModel);
    form.querySelector('[data-provider-model-fields]').hidden = !model;
    form.querySelector('[data-provider-no-models]').hidden = !!model;
    if (!model) return;
    const effort = form.querySelector('[data-setting="reasoning_effort"]');
    effort.replaceChildren(...(model.efforts || []).map(e => new Option(e,e)));
    if (model.efforts?.length && !model.reasoning_effort && !model.effective?.reasoning_effort) { const unknown = new Option('Not specified by provider', ''); unknown.disabled = true; effort.prepend(unknown); }
    if (model.reasoning_effort && !(model.efforts || []).includes(model.reasoning_effort)) effort.add(new Option(model.reasoning_effort,model.reasoning_effort));
    form.querySelector('[data-model-thinking]').hidden = !model.can_disable_thinking;
    form.querySelector('[data-model-temperature]').hidden = !model.supports_temperature;
    form.querySelector('[data-model-reasoning]').hidden = !model.efforts?.length;
    form.querySelector('[data-model-speed]').hidden = !model.supports_fast;
    form.querySelector('[data-model-output-limit]').hidden = !model.supports_output_limit;
    form.querySelectorAll('[data-setting]').forEach(input => {
      input.disabled = input.closest('label').hidden;
      if (input.type === 'checkbox') input.checked = !!model[input.dataset.setting];
      else if (input.dataset.setting === 'max_workers') {
        // The global ceiling is separate from the per-model limit.
        input.value = model.max_workers || '';
        input.dataset.ceiling = model.defaults?.max_workers || 0;
      } else input.value = model[input.dataset.setting] || model.effective?.[input.dataset.setting] || (input.dataset.setting === 'temperature' ? 0 : '');
      if (input.type === 'number') input.placeholder = model.effective?.[input.dataset.setting] === null ? 'Automatic' : '';
      input.dataset.displayValue = String(settingValue(input));
      if (input.tagName === 'SELECT') [...input.options].forEach(option => { option.dataset.default = String(option.value === model.defaults?.[input.dataset.setting]); });
    });
    api.Thinking(form);
    syncFormSelects(form);
    syncDefaultCheckbox(form);
  };
  function populateModels(form, models) {
    models.sort((a, b) => compareModelNames(a.label, b.label, a.id, b.id));
    form._models = models;
    form._originalDefault = models.find(m => m.is_default)?.id || '';
    const picker = form.querySelector('[data-provider-model]');
    picker.replaceChildren(...models.map(m => { const option = new Option(m.label, m.id); option.dataset.default = String(m.is_default); return option; }));
    api.SelectModel(form);
  }
  api.Edit = async function(id, reconnect, signInWindow) {
    const dialog = document.getElementById('provider-edit-' + id);
    if (!dialog || dialog.open) { if (signInWindow) signInWindow.close(); return; }
    const form = dialog.querySelector('[data-provider-edit]');
    form.reset();
    resetModelDraft(form);
    delete form._providerSaved; delete form._providerSaveControls; delete form._providerSaveLabel;
    form.querySelector('[data-provider-error]').textContent = '';
    form.querySelector('[data-provider-save]').textContent = 'Save';
    api.Tab(form.querySelector('[role="tab"]'), 'connection');
    const generation = (form._loadGeneration || 0) + 1;
    form._loadGeneration = generation;
    dialog.showModal();
    const controls = [...form.querySelectorAll('input, select, textarea, button')];
    controls.forEach(el => { el.disabled = true; });
    try {
      const details = await request('/providers/' + encodeURIComponent(id) + '/settings');
      if (!dialog.open || form._loadGeneration !== generation) { if (signInWindow) signInWindow.close(); return; }
      controls.forEach(el => { el.disabled = false; });
      form.elements.name.value = details.name;
      form._guest = !!details.guest;
      form._accountLabel = details.account_label || details.name;
      form._initialAuth = details.auth_method || (form.elements.oauth_connection_id ? 'oauth' : 'api_key'); form._connected = details.connected; form._editAuth = form._initialAuth;
      if (form.elements.auth_method) form.elements.auth_method.value = form._initialAuth;
      if (form.elements.gemini_account_type) form.elements.gemini_account_type.value = details.gemini_account_type || 'personal';
      form._initialKey = details.api_key;
      form._initialEndpoint = details.base_url;
      if (form.elements.api_key) { form.elements.api_key.value = details.api_key; form.elements.api_key.type = 'password'; }
      if (form.elements.base_url) form.elements.base_url.value = details.base_url;
      if (form.elements.oauth_connection_id) {
        form._savedOAuthID = details.oauth_connection_id;
        form.elements.oauth_connection_id.value = details.oauth_connection_id;
        form._existingConnection = true;
        status(form, details.connected ? 'Connected' : 'Sign-in needs attention. Reconnect to continue.');
        form.querySelector('[data-provider-connect]').textContent = 'Reconnect';
      }
      populateModels(form, details.models);
      api.EditAuth(form);
      if (reconnect && form.elements.oauth_setup_session) api.Connect(form, signInWindow);
    } catch (error) {
      if (signInWindow) signInWindow.close();
      if (dialog.open && form._loadGeneration === generation) form.querySelector('[data-provider-error]').textContent = error.message;
    }
  };
  api.Save = async function(event) {
    event.preventDefault();
    const form = event.target;
    const dialog = form.closest('dialog');
    if (dialog._providerSaving) return;
    if (form._previewRequest) {
      form._previewRequest.abort();
      form._previewRequest = null;
      form.querySelector('[data-preview-status]').textContent = 'Model discovery stopped.';
      form.querySelector('[data-preview-retry]').hidden = false;
    }
    if (form._models && !form._providerSaved) {
      if (!validateModelNumbers(form)) return;
      captureModel(form);
      form.elements.model_settings.value = JSON.stringify(form._models.filter(m => m.dirty));
    }
    const body = new URLSearchParams(new FormData(form));
    if (form._previewID) body.set('preview_id', form._previewID);
    if (form.matches('[data-provider-edit]')) {
      body.set('api_key_changed', String(!!form.elements.api_key && form.elements.api_key.value !== form._initialKey));
      body.set('endpoint_changed', String(!!form.elements.base_url && form.elements.base_url.value !== form._initialEndpoint));
    }
    const error = form.querySelector('[data-provider-error]');
    error.textContent = '';
    const submit = event.submitter;
    const label = form._providerSaveLabel || submit?.textContent;
    form._providerSaveLabel = label;
    const controls = form._providerSaveControls || [...dialog.querySelectorAll('input, select, textarea, button')].filter(el => !el.disabled);
    form._providerSaveControls = controls;
    dialog._providerSaving = true;
    dialog.setAttribute('aria-busy', 'true');
    controls.forEach(el => { el.disabled = true; });
    if (submit) submit.textContent = form._providerSaved ? 'Refreshing…' : 'Saving…';
    try {
      if (!form._providerSaved) {
        // Do not follow the success redirect: loading the cards is a separate step.
        const response = await fetch(actionURL(new URL(form.action).pathname), {method:'POST', body, redirect:'manual', headers:{'Accept':'application/json', 'HX-Request':'true'}});
        if (response.status === 401 || response.type === 'opaqueredirect') {
          throw Error('Your app session expired. Sign in again, then retry saving.');
        }
        const result = await response.json();
        if (!response.ok || result.saved !== true) {
          let message = 'Could not save. Please retry.';
          message = result.message || result.error || message;
          if (result.code === 'preview_expired' || result.code === 'preview_model_unavailable') {
            // Keep the draft in the form. A second Save must submit the same settings.
            api.Tab(form.querySelectorAll('[role="tab"]')[1], 'models');
            const retry = form.querySelector('[data-preview-retry]');
            retry.textContent = 'Discard model edits and reload';
            retry.hidden = false;
          }
          if (result.code === 'model_worker_limit') window.showToast?.(message, 'error');
          throw Error(message);
        }
        form._providerSaved = true;
        form._previewID = '';
        if (form.elements.oauth_setup_session) form.elements.oauth_setup_session.value = '';
      }
      if (root.hasAttribute('data-provider-modal-host') || dialog._providerStayOnPage) {
        const cards = document.querySelector('#main-content #providers-container');
        const refreshURL = cards && actionURL('/providers');
        form._providerSaved = false;
        dialog.close();
        document.body.dispatchEvent(new CustomEvent('accountUsageChanged'));
        document.dispatchEvent(new CustomEvent('openvibely:provider-models-updated'));
        // Saving is complete. A failed card refresh can wait for a page reload.
        // Target the original cards so a late response cannot replace another page.
        if (cards) Promise.resolve().then(() => window.htmx.ajax('GET', refreshURL, {
          source:cards, target:cards, select:'#providers-container', swap:'outerHTML', push:'false',
        })).catch(() => {});
        return;
      } else if (window.htmx && document.getElementById('main-content')) await window.htmx.ajax('GET', actionURL('/providers'), {target:'#main-content', swap:'innerHTML'});
      else window.location.assign(actionURL('/providers'));
      form._providerSaved = false;
      dialog.close();
    } catch (e) { error.textContent = form._providerSaved ? 'Account saved; couldn’t refresh the page. Retry the page refresh.' : e.message; }
    finally {
      dialog._providerSaving = false;
      dialog.removeAttribute('aria-busy');
      controls.forEach(el => { el.disabled = false; });
      if (form._providerSaved) {
        form.querySelectorAll('input, select, textarea, button').forEach(el => { el.disabled = true; });
        if (submit) { submit.disabled = false; submit.textContent = 'Refresh page'; }
      } else {
        delete form._providerSaveControls;
        delete form._providerSaveLabel;
        if (submit) submit.textContent = label;
        if (form._models) api.SelectModel(form);
      }
    }
  };
  root.querySelectorAll('[role="tablist"]').forEach(list => {
    const tabs = [...list.querySelectorAll('[role="tab"]')];
    const panels = [...list.closest('form').querySelectorAll('[data-provider-section]')];
    tabs.forEach((tab,index) => {
      tab.id = list.closest('dialog').id + '-tab-' + index;
      tab.tabIndex = index === 0 ? 0 : -1;
      if (panels[index]) {
        panels[index].id = tab.id + '-panel';
        panels[index].setAttribute('role','tabpanel');
        panels[index].setAttribute('aria-labelledby',tab.id);
        tab.setAttribute('aria-controls',panels[index].id);
      }
    });
    list.addEventListener('keydown', event => {
      const index = tabs.indexOf(document.activeElement);
      if (index < 0 || !['ArrowLeft','ArrowRight','Home','End'].includes(event.key)) return;
      event.preventDefault();
      const next = event.key === 'Home' ? 0 : event.key === 'End' ? tabs.length-1 : (index + (event.key === 'ArrowRight' ? 1 : tabs.length-1)) % tabs.length;
      if (!tabs[next].disabled) { tabs[next].click(); tabs[next].focus(); }
    });
  });
  root.querySelectorAll('dialog.modal').forEach(dialog => {
    dialog.addEventListener('cancel', event => {
      if (dialog._providerSaving) event.preventDefault();
    });
    dialog.addEventListener('close', event => {
      if (event.target !== dialog || dialog.open) return;
      const edit = dialog.querySelector('[data-provider-edit]');
      if (edit) edit._loadGeneration = (edit._loadGeneration || 0) + 1;
      dialog.querySelectorAll('form').forEach(form => {
        if (form._providerSaved) return;
        if (form.elements.oauth_setup_session) api.Cancel(form);
        if (form.matches('[data-provider-create], [data-provider-edit]')) {
          form.reset();
          if (form.elements.api_key) { form.elements.api_key.value = ''; window.resetSecretInputVisibility?.(form.elements.api_key.id); }
          resetModelDraft(form);
          const tab = form.querySelector('[role="tab"]');
          if (tab) api.Tab(tab, 'connection');
        }
        if (form.matches('[data-provider-create]')) {
          form.elements.provider.dispatchEvent(new Event('change', {bubbles:true}));
          api.Form(form);
        }
      });
    });
  });
  root.querySelectorAll('[name="gemini_account_type"]').forEach(select => select.addEventListener('change', () => { api.Cancel(select.form); if (select.form.matches('[data-provider-create]')) api.Form(select.form); }));
  const guestSignIn = new URLSearchParams(window.location.search).get('guest_sign_in');
  if (!root.hasAttribute('data-provider-modal-host') && guestSignIn && document.getElementById('provider-edit-' + guestSignIn)) api.Edit(guestSignIn);
  root.querySelectorAll('[data-provider-edit]').forEach(form => {
    form.querySelector('[data-provider-google]')?.classList.toggle('hidden', form.dataset.providerKind !== 'gemini');
  });
  root.querySelectorAll('form[data-provider-create],form[data-provider-edit]').forEach(form => {
    syncFormSelects(form);
    form.querySelectorAll('input[type="number"][data-setting]:not([max])').forEach(input => {
      input.max = Number.MAX_SAFE_INTEGER;
    });
    // Reveal the tab before the browser focuses the first invalid field.
    form.addEventListener('invalid', event => {
      const field = event.target;
      const panel = field.closest('[data-provider-section]');
      if (!panel?.hidden) return;
      api.Tab(form.querySelector('[aria-controls="' + panel.id + '"]'), panel.dataset.providerSection);
      const label = {name:'Provider name', api_key:'API key', base_url:'Server URL'}[field.name];
      if (field.validity.valueMissing && label) window.showToast?.(label + ' is required.', 'error');
    }, true);
    form.addEventListener('input', event => {
      if (event.target.matches('input[data-setting]')) validateModelNumbers(form);
    });
    form.addEventListener('change', event => {
      if (event.target.matches('select[data-setting]')) validateModelNumbers(form);
    });
  });
  const createForm = root.querySelector('[data-provider-create]');
  if (createForm) {
    for (const field of [createForm.elements.api_key, createForm.elements.base_url]) {
      field.addEventListener('input', () => resetPreview(createForm));
    }
    createForm.querySelector('[data-preview-retry]').addEventListener('click', () => {
      createForm.querySelector('[data-provider-error]').textContent = '';
      if (createForm._models) resetPreview(createForm);
      previewModels(createForm);
    });
    api.Form(createForm);
  }
})();
