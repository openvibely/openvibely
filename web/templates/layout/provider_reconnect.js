(() => {
  if (window.ovDirectReconnect) return;
  const active = new Map();
  window.ovDirectReconnect = {
    get: id => active.get(id),
    observe(id, changed) {
      const entry = active.get(id);
      if (!entry) return;
      entry.listeners.add(changed);
      changed(entry);
    },
    async start(options) {
      const {id, url, desktop, changed, saved} = options;
      if (active.has(id)) {
        const entry = active.get(id);
        if (changed) entry.listeners.add(changed);
        changed?.(entry);
        return;
      }
      const browser = desktop ? null : window.open('about:blank', '_blank');
      if (browser) browser.opener = null;
      // All surfaces joining this attempt must release their busy controls.
      // Saving and refreshing remain owned by the original caller, once per attempt.
      const entry = {row:null, manual:false, cancelled:false, listeners:new Set(changed ? [changed] : [])};
      active.set(id, entry);
      let session;
      const request = async (path, init) => {
        const response = await fetch(url(path), init);
        const data = await response.json();
        if (!response.ok) throw Error(data.message || data.error || 'Could not connect account.');
        return data;
      };
      const notify = value => {
        entry.listeners.forEach(listener => listener(value));
        document.dispatchEvent(new CustomEvent('openvibely:reconnect-progress'));
      };
      try {
        notify(entry);
        const flow = await request('/models/oauth/setup', {method:'POST', body:new URLSearchParams({provider_connection_id:id})});
        session = flow.session_id;
        entry.manual = flow.manual_callback === true;
        if (flow.opened) browser?.close();
        else {
          if (!browser) throw Error('Allow pop-ups, then reconnect again.');
          browser.location.href = flow.authorization_url;
        }
        if (entry.manual) {
          const row = document.createElement('form');
          row.className = 'mt-3';
          row.style.maxWidth = '640px';
          row.dataset.reconnectCallback = '';
          row.innerHTML = '<div class="flex items-center gap-2"><input class="input input-bordered input-sm min-w-0 w-full" type="url" aria-label="Callback URL" placeholder="Paste callback URL…" autocomplete="off" spellcheck="false"><button class="btn btn-primary btn-sm shrink-0" type="submit">Finish</button><button class="btn btn-ghost btn-sm shrink-0" type="button" aria-label="Cancel sign-in">×</button></div><p class="text-sm text-error mt-2" role="status" hidden></p>';
          row.addEventListener('click', event => event.stopPropagation());
          const input = row.querySelector('input'), finish = row.querySelector('[type=submit]'), error = row.querySelector('p');
          row.querySelector('[type=button]').onclick = () => { entry.cancelled = true; row.remove(); browser?.close(); };
          row.onsubmit = async event => {
            event.preventDefault(); event.stopPropagation();
            if (finish.disabled) return;
            finish.disabled = true; error.hidden = true;
            try {
              await request('/models/oauth/manual-complete', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({callback_url:input.value})});
              input.value = '';
            } catch (failure) {
              if (!entry.cancelled && active.get(id) === entry) { error.textContent = failure.message; error.hidden = false; }
            } finally { finish.disabled = false; }
          };
          entry.row = row;
        }
        entry.ready = true;
        notify(entry);
        const deadline = Date.now() + 10 * 60 * 1000;
        while (!entry.cancelled) {
          const result = await request('/models/oauth/setup/status', {headers:{'X-Model-OAuth-Setup':session}});
          if (entry.cancelled) break;
          if (result.connected) {
            const result = await request('/providers/' + encodeURIComponent(id) + '/oauth', {method:'POST', headers:{Accept:'application/json'}, body:new URLSearchParams({oauth_setup_session:session, oauth_connection_id:flow.connection_id || ''})});
            if (result.saved !== true) throw Error('Could not save account. Reconnect to try again.');
            session = null;
            entry.row?.remove();
            saved?.();
            return;
          }
          // Closing the external tab must not cancel a manual callback waiting to be pasted.
          if (!entry.manual && !flow.opened && browser?.closed) break;
          if (Date.now() >= deadline) throw Error('Sign-in timed out. Reconnect to try again.');
          await new Promise(resolve => setTimeout(resolve, 1000));
        }
      } catch (error) { if (!entry.cancelled) window.showToast?.(error.message, 'error'); }
      finally {
        browser?.close();
        if (session) fetch(url('/models/oauth/setup'), {method:'DELETE', headers:{'X-Model-OAuth-Setup':session}}).catch(() => {});
        entry.row?.remove();
        active.delete(id);
        notify(null);
        entry.listeners.clear();
      }
    }
  };
})();
