(() => {
  const root = document.getElementById('providers-container');
  if (!root) return;
  const actionURL = path => window.cardCollectionActionURL ? window.cardCollectionActionURL(root, path) : path;
  const status = (form, message) => { form.querySelector('[data-provider-status]').textContent = message; };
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
  window.ovProviderCancel = function(form) {
    form._oauthGeneration = (form._oauthGeneration || 0) + 1;
    const key = form.elements.oauth_setup_session?.value;
    if (key) fetch(actionURL('/models/oauth/setup'), {method:'DELETE', headers:{'X-Model-OAuth-Setup':key}}).catch(() => {});
    if (form.elements.oauth_setup_session) form.elements.oauth_setup_session.value = '';
    if (form.elements.oauth_connection_id) form.elements.oauth_connection_id.value = 'new';
    unlock(form);
    form.querySelector('[data-provider-callback]')?.classList.add('hidden');
    const callback = form.querySelector('[data-provider-callback-url]');
    if (callback) callback.value = '';
    if (form.querySelector('[data-provider-status]')) status(form, 'Connect your account before saving.');
    if (form.querySelector('[data-provider-save]')) form.querySelector('[data-provider-save]').disabled = true;
  };
  window.ovProviderForm = function(form) {
    const kind = form.elements.provider.value;
    const local = ['ollama','lmstudio','vllm','sglang','litellm','local'].includes(kind);
    const managed = kind === 'openvibely';
    const auth = form.elements.auth_method;
    if (local) auth.value = 'api_key';
    if (managed) auth.value = 'oauth';
    const signature = kind + ':' + auth.value;
    if (form._oauthSignature && form._oauthSignature !== signature) window.ovProviderCancel(form);
    form._oauthSignature = signature;
    const needsOAuth = auth.value === 'oauth' && !(managed && root.dataset.hosted === 'true');
    form.querySelector('[data-provider-auth]').classList.toggle('hidden', local || managed);
    form.querySelector('[data-provider-key]').classList.toggle('hidden', auth.value !== 'api_key' || managed);
    form.elements.api_key.required = !local && !managed && auth.value === 'api_key';
    form.querySelector('[data-provider-endpoint]').classList.toggle('hidden', !local);
    form.querySelector('[data-provider-oauth]').classList.toggle('hidden', !needsOAuth);
    form.querySelector('[data-provider-google]').classList.toggle('hidden', kind !== 'gemini');
    form.querySelector('[data-provider-save]').disabled = needsOAuth && !form.elements.oauth_setup_session.value;
  };
  window.ovProviderConnect = async function(form) {
    window.ovProviderCancel(form);
    const generation = form._oauthGeneration;
    const dialog = form.closest('dialog');
    const popup = root.dataset.desktop === 'true' ? null : window.open('about:blank', '_blank');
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
          form.querySelector('[data-provider-save]').disabled = false;
          form.querySelector('[data-provider-callback]').classList.add('hidden');
          status(form, 'Connected. Save to apply.');
          return;
        }
        if (state.progress) status(form, state.progress);
        if (Date.now() >= deadline) throw Error('Sign-in timed out. Connect again to retry.');
        await new Promise(resolve => setTimeout(resolve, 1000));
      }
    } catch (error) {
      if (popup) popup.close();
      if (current()) { window.ovProviderCancel(form); status(form, error.message); }
    }
  };
  window.ovProviderCallback = async function(form) {
    try {
      await request('/models/oauth/manual-complete', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({callback_url:form.querySelector('[data-provider-callback-url]').value})});
      status(form, 'Sign-in completed. Checking connection…');
    } catch (error) { status(form, error.message); }
  };
  window.ovProviderEdit = function(id, reconnect) {
    const dialog = document.getElementById('provider-edit-' + id);
    if (!dialog) return;
    dialog.showModal();
    const form = dialog.querySelector('[data-provider-reconnect]');
    if (reconnect && form) window.ovProviderConnect(form);
  };
  window.ovProviderSave = async function(event) {
    event.preventDefault();
    const form = event.target;
    const dialog = form.closest('dialog');
    if (dialog._providerSaving) return;
    const body = new URLSearchParams(new FormData(form));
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
          throw Error(message);
        }
        form._providerSaved = true;
        if (form.elements.oauth_setup_session) form.elements.oauth_setup_session.value = '';
      }
      if (window.htmx && document.getElementById('main-content')) await window.htmx.ajax('GET', actionURL('/providers'), {target:'#main-content', swap:'innerHTML'});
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
      }
    }
  };
  root.querySelectorAll('dialog').forEach(dialog => {
    dialog.addEventListener('cancel', event => {
      if (dialog._providerSaving) event.preventDefault();
    });
    dialog.addEventListener('close', () => {
      if (dialog.open) return;
      dialog.querySelectorAll('form').forEach(form => {
        if (form._providerSaved || !form.elements.oauth_setup_session) return;
        window.ovProviderCancel(form);
        if (form.matches('[data-provider-create]')) window.ovProviderForm(form);
      });
    });
  });
  root.querySelectorAll('[name="gemini_account_type"]').forEach(select => select.addEventListener('change', () => { window.ovProviderCancel(select.form); if (select.form.matches('[data-provider-create]')) window.ovProviderForm(select.form); }));
  root.querySelectorAll('[data-provider-reconnect]').forEach(form => {
    form.querySelector('[data-provider-google]').classList.toggle('hidden', form.dataset.providerKind !== 'gemini');
  });
  window.ovProviderForm(root.querySelector('[data-provider-create]'));
})();
