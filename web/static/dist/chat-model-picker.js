// Bounded HTTP requests for small, non-streaming responses. Consume the body in
// read() so the same deadline covers connection, headers and body delivery.
(function () {
  if (window.openVibelyHTTP) return;
  const transient = new Set([408, 500, 502, 503, 504, 529]);
  const timeout = () => new DOMException("Request timed out", "TimeoutError");

  function retryDelay(index, header) {
    const local = Math.min(30000, 1000 * 2 ** index) * (0.9 + Math.random() * 0.2);
    if (!header) return local;
    const minimum = /^\d+$/.test(header) ? Number(header) * 1000 : Date.parse(header) - Date.now();
    return Math.max(local, minimum || 0);
  }

  function wait(ms, signal) {
    return new Promise((resolve, reject) => {
      signal?.throwIfAborted();
      const timer = setTimeout(() => {
        signal?.removeEventListener("abort", abort);
        resolve();
      }, ms);
      function abort() {
        clearTimeout(timer);
        reject(signal.reason);
      }
      signal?.addEventListener("abort", abort, {once: true});
    });
  }

  // Pass a URL and fetch options. Only opt into replay for operations that are
  // safe to repeat with the same body. Never replay a streaming request body.
  window.openVibelyHTTP = async function (url, {
    signal, timeoutMs = 10000, deadlineMs = 45000, maxRetries = 6,
    allowReplay = false, read = response => response.text(), readError, ...init
  } = {}) {
    // Request objects can carry a method or body hidden from the replay check.
    if (typeof url !== "string" && !(url instanceof URL)) throw new TypeError("Expected a URL");
    const method = (init.method || "GET").toUpperCase();
    const replay = (method === "GET" || method === "HEAD" || allowReplay) && !init.body?.getReader;
    const deadline = performance.now() + deadlineMs;
    for (let index = 0; ; index++) {
      signal?.throwIfAborted();
      const remaining = deadline - performance.now();
      if (remaining <= 0) throw timeout();
      const controller = new AbortController();
      const cancel = () => controller.abort(signal.reason);
      signal?.addEventListener("abort", cancel, {once: true});
      const timer = setTimeout(() => controller.abort(timeout()), Math.min(remaining, timeoutMs));
      let response, delay;
      try {
        // Some desktop transports don't settle fetch immediately after abort.
        const aborted = new Promise((_, reject) => {
          controller.signal.addEventListener("abort", () => reject(controller.signal.reason), {once: true});
        });
        response = await Promise.race([fetch(url, {...init, signal: controller.signal}), aborted]);
        if (!response.ok) {
          if (readError) throw await Promise.race([readError(response), aborted]);
          throw Error(`HTTP ${response.status}`);
        }
        return await Promise.race([read(response), aborted]);
      } catch (error) {
        signal?.throwIfAborted();
        const retryable = response && !response.ok ? transient.has(response.status) :
          error instanceof TypeError || error?.name === "TimeoutError" || error?.name === "NetworkError" || error?.retryable === true;
        delay = retryDelay(index, response?.headers?.get("Retry-After"));
        response?.body?.cancel().catch(() => {});
        if (!replay || !retryable || index >= maxRetries || delay > 120000 || delay >= deadline - performance.now()) {
          throw error;
        }
      } finally {
        clearTimeout(timer);
        signal?.removeEventListener("abort", cancel);
      }
      await wait(delay, signal);
    }
  };
})();
(function () {
function modelNameParts(label) {
  const normalized = label.toLowerCase()
    .replace(/[０-９．]/g, character => character.normalize('NFKC'));
  // Claude display names put the family before the version. Compare a
  // version-first key so newer releases precede older ones across families.
  // Also accept model IDs, without treating their date suffix as a version.
  const claude = normalized.replace(
    /^claude[ -]+([a-z]+)[ -]+(\d+(?:\.\d+)*(?:-\d{1,2}(?!\d))?)(.*)$/,
    (_, family, version, suffix) => `claude ${version.replace('-', '.')} ${family}${suffix}`,
  ).replace(
    // Older Claude IDs put the version before the family (claude-3-7-sonnet).
    /^claude[ -]+(\d+(?:\.\d+)*(?:-\d{1,2}(?!\d))?)[ -]+([a-z]+)(.*)$/,
    (_, version, family, suffix) => `claude ${version.replace('-', '.')} ${family}${suffix}`,
  );
  return claude.match(/\d+(?:\.\d+)*|\D+/g) || [];
}

// Sort text alphabetically and numeric portions in descending version order.
function compareModelNames(aLabel, bLabel, aID, bID) {
  const left = modelNameParts(aLabel);
  const right = modelNameParts(bLabel);
  for (let i = 0; i < Math.min(left.length, right.length); i++) {
    if (left[i] === right[i]) continue;
    const aNumeric = /^\d/.test(left[i]);
    const bNumeric = /^\d/.test(right[i]);
    // A fixed order between token types keeps numeric and text comparisons consistent.
    if (aNumeric !== bNumeric) return aNumeric ? -1 : 1;
    if (aNumeric) {
      const aParts = left[i].split('.').map(BigInt);
      const bParts = right[i].split('.').map(BigInt);
      for (let j = 0; j < Math.max(aParts.length, bParts.length); j++) {
        const aPart = aParts[j] ?? 0n;
        const bPart = bParts[j] ?? 0n;
        if (aPart !== bPart) return aPart > bPart ? -1 : 1;
      }
    } else {
      const order = left[i].localeCompare(right[i]);
      if (order) return order;
    }
  }
  return right.length - left.length || aLabel.localeCompare(bLabel) || aID.localeCompare(bID);
}

(function () {
  "use strict";
  if (window.ovModelPicker) return;
  const favoritesKey = "openvibely-model-favorites";
  const providerIcons = () => window._ovModelProviderIcons || {};
  let iconsLoaded = false;
  const read = (key) => {
    try {
      return JSON.parse(localStorage.getItem(key) || "{}");
    } catch (_) {
      return {};
    }
  };
  const el = (tag, cls, text) => {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  };
  const panel = el("div", "ov-menu ov-model-picker");
  panel.id = "conversation-model-picker";
  panel.hidden = true;
  panel.setAttribute("role", "dialog");
  panel.setAttribute("aria-label", "Choose model");

  const rail = el("div", "ov-mp-rail"),
    railInner = el("div", "ov-mp-rail-inner"),
    railTabs = el("div", "ov-mp-rail-tabs"),
    railFooter = el("div", "ov-mp-rail-footer"),
    manageBtn = el("button", "ov-mp-rail-btn ov-mp-rail-action");
  railTabs.setAttribute("role", "tablist");
  railTabs.setAttribute("aria-orientation", "vertical");
  railTabs.setAttribute("aria-label", "Favorites and providers");
  manageBtn.type = "button";
  manageBtn.setAttribute("aria-label", "Manage providers");
  manageBtn.title = "Manage providers";
  railFooter.append(manageBtn);
  railInner.append(railTabs, railFooter);
  rail.append(railInner);

  const pane = el("div", "ov-mp-pane"),
    searchWrap = el("div", "ov-menu-search ov-mp-search"),
    search = el("input"),
    clear = el("button", "ov-mp-clear", "×");
  search.placeholder = "Search models…";
  search.setAttribute("aria-label", "Search models");
  clear.type = "button";
  clear.setAttribute("aria-label", "Clear search");
  searchWrap.append(search, clear);

  const list = el("div", "ov-menu-list ov-menu-scroll ov-mp-list"),
    effortBox = el("div", "ov-mp-effort"),
    speedBox = el("div", "ov-mp-speed"),
    status = el("div", "ov-mp-status");
  list.setAttribute("role", "tabpanel");
  speedBox.hidden = true;
  status.setAttribute("role", "status");

  // WebKit can miss native wheel scrolling in floating menus. Keep vertical
  // gestures inside both the model list and the icon rail, including at ends.
  for (const scrollList of [list, railTabs]) {
    scrollList.addEventListener(
      "wheel",
      (event) => {
        if (
          event.ctrlKey ||
          event.metaKey ||
          !event.deltaY ||
          Math.abs(event.deltaX) > Math.abs(event.deltaY)
        )
          return;
        const unit =
          event.deltaMode === 1
            ? 16
            : event.deltaMode === 2
              ? scrollList.clientHeight
              : 1;
        scrollList.scrollTop += event.deltaY * unit;
        event.preventDefault();
      },
      { passive: false },
    );
  }

  pane.append(searchWrap, list, effortBox, speedBox, status);
  panel.append(rail, pane);
  document.body.append(panel);

  let active = null,
    activeTab = "pins",
    userSwitchedTab = false,
    favorites = {},
    favoritesLoading = false,
    favoritesError = "",
    favoritesLoadToken = 0,
    favoriteWrites = Promise.resolve();

  const favoritesEndpoint = "/ui/model-favorites";
  function modelProject(btn) {
    const form = btn?.closest("form");
    const destination = form?.querySelector("[data-project-input]");
    const project =
      form?.elements.namedItem("destination_project")?.value ||
      form?.dataset.modelProject ||
      (destination &&
        document.getElementById(destination.dataset.projectInput)?.value) ||
      form?.querySelector('[name="_project_id"]')?.value ||
      btn?.closest("[data-project-id]")?.dataset.projectId ||
      "";
    return project;
  }
  function favoritesURL() {
    const url = new URL(favoritesEndpoint, location.href);
    const project = modelProject(active);
    if (/^r-[a-f0-9]{16}-/.test(project))
      url.searchParams.set("project_id", project);
    return url.pathname + url.search;
  }
  async function requestFavorites(payload, endpoint = favoritesURL()) {
    return window.openVibelyHTTP(endpoint, {
      ...(payload && {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      }),
      read: response => response.json(),
    }).catch(() => { throw Error("Could not save favorites. Reopen the picker to retry."); });
  }
  async function loadFavorites() {
    const token = ++favoritesLoadToken;
    favoritesLoading = true;
    favoritesError = "";
    panel.setAttribute("aria-busy", "true");
    render();
    try {
      await favoriteWrites.catch(() => {});
      let saved = await requestFavorites();
      const legacy = favoritesURL().includes("project_id=r-")
        ? {}
        : read(favoritesKey);
      const importIDs = Object.keys(legacy || {}).filter((id) => legacy[id]);
      if (importIDs.length)
        saved = await requestFavorites({ import_ids: importIDs });
      try {
        if (!favoritesURL().includes("project_id=r-"))
          localStorage.removeItem(favoritesKey);
      } catch (_) {}
      if (token !== favoritesLoadToken) return;
      favorites = saved;
      favoritesError = "";
    } catch (_) {
      if (token === favoritesLoadToken)
        favoritesError =
          "Could not load favorites. Reopen the picker to retry.";
    } finally {
      if (token === favoritesLoadToken) {
        favoritesLoading = false;
        panel.removeAttribute("aria-busy");
        if (active && !userSwitchedTab && !search.value.trim()) {
          const nextTab = initialTabForCurrentModel();
          const changed = nextTab !== activeTab;
          activeTab = nextTab;
          render();
          if (changed) scrollSelectedIntoView();
        } else {
          render();
        }
      }
    }
  }
  function options(btn) {
    if (btn._ovModels) return btn._ovModels;
    const all = [...btn.parentElement.querySelectorAll("li[data-value]")].map(
      (li) => ({
        id: li.dataset.value,
        name: li.dataset.pickerName || li.textContent.trim(),
        displayName: li.dataset.pickerDisplayName || li.dataset.pickerModel || li.dataset.pickerName || li.textContent.trim(),
        model: li.dataset.pickerModel || "",
        provider: li.dataset.pickerProvider || "",
        connection: li.dataset.pickerConnection || li.dataset.pickerProvider || "",
        account: li.dataset.pickerAccount || "",
        hidden: li.dataset.pickerHidden === "true",
        levels: (li.dataset.pickerEfforts || "").split(",").filter(Boolean),
        defaultEffort: li.dataset.pickerDefault || "",
        fast: li.dataset.pickerFast === "true",
        defaultTier: li.dataset.pickerTier || "",
        globalDefault: li.dataset.pickerGlobal === "true",
        effectiveID: li.dataset.pickerEffectiveId || "",
        detail: li.dataset.pickerDetail || "",
      }),
    );
    const fallback = all.find((m) => m.id === "default");
    const resolved = all.find((m) => m.id === fallback?.effectiveID);
    if (resolved) {
      fallback.model = resolved.model;
      fallback.levels = resolved.levels;
      fallback.defaultEffort = resolved.defaultEffort;
      fallback.fast = resolved.fast;
      fallback.defaultTier = resolved.defaultTier;
    }
    return all;
  }
  function compareModelDisplayNames(a, b) {
    return compareModelNames(a.displayName, b.displayName, a.id, b.id);
  }
  function state(btn) {
    return btn._ovModelState;
  }
  function key(m) {
    return (m.effectiveID || m.id) + ":" + m.model;
  }
  function current(btn) {
    return options(btn).find((m) => m.id === btn.dataset.currentValue);
  }
  function field(btn) {
    return btn.closest("form").querySelector('[name="reasoning_effort"]');
  }
  function tierField(btn) {
    return btn.closest("form").querySelector('[name="service_tier"]');
  }
  function sync(btn) {
    const s = state(btn),
      m = current(btn);
    if (!s || !m) return;
    s.currentKey = key(m);
    const value = s.efforts[s.currentKey] || "";
    field(btn).value = m.levels.includes(value) ? value : "";
    const tier = s.tiers[s.currentKey] || "";
    if (tierField(btn))
      tierField(btn).value =
        m.fast && ["priority", "default"].includes(tier) ? tier : "";
    btn.title = usesAppleShortcuts() ? "Models (⌘M)" : "Models (Ctrl+M)";
  }
  function label(v) {
    return (
      {
        none: "None",
        minimal: "Minimal",
        low: "Low",
        medium: "Medium",
        high: "High",
        xhigh: "Extra high",
        max: "Max",
        ultra: "Ultra",
      }[v] || v
    );
  }
  function settingsEndpoint(btn) {
    const form = btn.closest("form");
    // Destination settings are a draft until this task is handed over.
    if (form.dataset.handoffDestination === "true") return "";
    const destination = form.querySelector(
      '[data-project-send-url]:not([data-project-send-url=""])[data-project-input]',
    );
    const project =
      destination &&
      document.getElementById(destination.dataset.projectInput)?.value;
    const endpoint = destination
      ? project
        ? "/conversation/model-settings?project_id=" +
          encodeURIComponent(project)
        : ""
      : form.getAttribute("data-model-select-endpoint");
    if (!endpoint) return endpoint;
    const url = new URL(endpoint, window.location.href);
    if (form.dataset.conversationTaskId)
      url.searchParams.set("task_id", form.dataset.conversationTaskId);
    return url.pathname + url.search;
  }

  async function settingsError(response, fallback) {
    let message = fallback;
    const permissionDenied =
      response.status === 403 &&
      response.headers.get("X-OpenVibely-Permission-Denied") === "true";
    if (permissionDenied) {
      message =
        "You do not have permission to change these model settings. Ask the project owner or an organization admin for access.";
      let toast;
      try {
        toast = JSON.parse(
          response.headers.get("HX-Trigger") || "{}",
        ).openvibelyToast;
      } catch (_) {}
      if (typeof toast?.message === "string" && toast.message) {
        message = toast.message;
      } else {
        try {
          const body = await response.json();
          if (typeof body.message === "string" && body.message)
            message = body.message;
        } catch (_) {}
      }
      if (window.showToast) window.showToast(message, "failed");
    }
    const error = Error(message);
    error.toastOnly = permissionDenied;
    return error;
  }
  function inlineSettingsError(s) {
    return s.permissionError || s.failedSave ? "" : s.error;
  }

  async function importLegacyPreferences(btn) {
    const form = btn.closest("form");
    if (form.dataset.conversationTaskId) return;
    const project = form.querySelector('[name="_project_id"]')?.value;
    if (!project) return;
    const keys = ["chat-model-", "chat-effort-", "chat-service-tier-"].map(
      (k) => k + project,
    );
    let selected, efforts, tiers;
    try {
      if (!keys.some((k) => localStorage.getItem(k) !== null)) return;
      selected = localStorage.getItem(keys[0]);
      efforts = read(keys[1]);
      tiers = read(keys[2]);
    } catch (_) {
      return;
    }
    if (!options(btn).some((m) => m.id === selected))
      selected = btn.dataset.currentValue;
    const overrides = {};
    for (const model of options(btn)) {
      const id = key(model);
      if (efforts[id] !== undefined || tiers[id] !== undefined)
        overrides[id] = {
          reasoning_effort: efforts[id] || "",
          service_tier: tiers[id] || "",
        };
    }
    await writeSettings(settingsEndpoint(btn), {
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ agent_id: selected, import_only: true, overrides }),
    }, "Could not migrate model settings. Reopen the picker to retry.");
    try {
      keys.forEach((k) => localStorage.removeItem(k));
    } catch (_) {}
  }
  async function writeSettings(endpoint, options, fallback) {
    try {
      await window.openVibelyHTTP(endpoint, {
        ...options,
        method: "POST",
        redirect: "error",
        headers: {
          ...options.headers,
          "HX-Request": "true",
          "HX-Current-URL": window.location.href.split("#")[0],
        },
        read: () => undefined,
        readError: response => {
          if (response.status === 401) {
            const target = response.headers.get("HX-Redirect");
            if (/^\/(?:login|auth\/sso\/start)(?:\?|$)/.test(target))
              window.location.assign(target);
          }
          return settingsError(response, fallback);
        },
      });
    } catch (error) {
      throw error.toastOnly ? error : Error(fallback);
    }
  }
  async function readSettings(url, fallback) {
    try {
      return await window.openVibelyHTTP(url, {read: response => response.json()});
    } catch {
      throw Error(fallback);
    }
  }
  // Retain choices across server switches and order writes across HTMX replacements.
  const taskChoices = new Map();
  const preferenceUser = () => document.documentElement.dataset.preferenceUserId || '';
  const taskServer = project => /^r-([a-f0-9]{16})-/.exec(project)?.[1] || 'local';
  const cacheKey = project => JSON.stringify([preferenceUser(), taskServer(project)]);

  function taskScope(project) {
    return serverScope(taskServer(project));
  }
  function serverScope(server) {
    const id = JSON.stringify([preferenceUser(), server]);
    if (!taskChoices.has(id)) {
      const scope = {server, user: preferenceUser(), options: {}, edits: new Map()};
      scope.saves = window.ovPreferenceController(async job => {
        try {
          await writeTaskChange(scope, job);
        } catch (err) {
          for (const edit of [job.model, job.effort, job.tier]) discardFailedChange(edit);
          throw err;
        }
      });
      taskChoices.set(id, scope);
    }
    return taskChoices.get(id);
  }

  // Existing panes use these rows directly. Drafts and transfers also have
  // native list consumers, so materialize their DOM only when requested.
  function catalogRows(data) {
    const models = data.models;
    const selected = models.find(m => m.id === data.project_default) || models.find(m => m.globalDefault) || models[0];
    const special = (id, name) => ({id, name, displayName:name, model:'', provider:'', connection:'', account:'', levels:[], defaultEffort:'', defaultTier:''});
    const fallback = special('default', 'Default');
    if (selected) Object.assign(fallback, {effectiveID:selected.id, model:selected.model,
      levels:selected.levels, defaultEffort:selected.defaultEffort, fast:selected.fast, defaultTier:selected.defaultTier,
      detail:selected.displayName + ' · ' + (selected.account?.trim() || selected.provider)});
    return [special('auto','Auto'), fallback, ...models];
  }
  function catalogHTML(data) {
    if (!data.models) return data.html;
    const list = document.createElement('ul');
    for (const m of catalogRows(data)) {
      const li = document.createElement('li');
      li.textContent = m.displayName;
      li.dataset.value = m.id;
      if (m.id === 'default') Object.assign(li.dataset, {projectDefault:data.project_default || '',
        pickerEffectiveId:m.effectiveID || '', pickerDetail:m.detail || ''});
      else if (m.id !== 'auto') Object.assign(li.dataset, {pickerName:m.name, pickerDisplayName:m.displayName,
        pickerConnection:m.connection, pickerAccount:m.account, pickerHidden:!!m.hidden, pickerModel:m.model,
        pickerProvider:m.provider, pickerEfforts:m.levels.join(','), pickerDefault:m.defaultEffort,
        pickerFast:!!m.fast, pickerTier:m.defaultTier, pickerGlobal:!!m.globalDefault});
      list.append(li);
    }
    return list.innerHTML;
  }
  function catalogContent(btn, data) {
    if (data.models && btn.dataset.paneCatalog && btn.form.dataset.handoffDestination !== 'true') return data;
    const template = document.createElement('template');
    template.innerHTML = catalogHTML(data);
    return template.content;
  }
  function acceptCatalog(detail) {
    const scope = serverScope(detail.server || 'local');
    scope.options = JSON.parse(detail.options);
    const pending = scope.edits.get('model');
    if (pending?.agent_id === detail.selected) scope.label = {text: pending.label};
    else if (scope.selected !== detail.selected) scope.label = null;
    scope.selected = detail.selected;
    // A catalog is shared across windows. Only a matching save reply may
    // retire an edit initiated by this window.
    if (detail.models) {
      if (scope.catalog?.models !== detail.models) {
        for (const m of detail.models) {
          m.connection ||= m.provider;
          m.account ||= '';
          m.levels ||= [];
          m.defaultEffort ||= '';
          m.defaultTier ||= '';
        }
        scope.visible = new Set(detail.models.filter(m => !m.hidden).map(m => m.id));
      }
      scope.catalog = {models:detail.models, project_default:detail.project_default, catalog_revision:detail.catalog_revision};
    } else if (detail.html) {
      scope.catalog = {html:detail.html};
      const template = document.createElement('template');
      template.innerHTML = detail.html;
      scope.visible = new Set([...template.content.children].filter(li => !li.hidden && li.dataset.pickerHidden !== 'true').map(li => li.dataset.value));
    }
    return scope;
  }
  function followUpModels(draft) {
    return [draft?.querySelector('[data-chain-draft="chain_child_agent_id"]')?.value,
      draft?.querySelector('#task-chain-editor[open] select[name="chain_child_agent_id"]')?.value];
  }
  function cachedTaskOptions(btn, server, home) {
    const scope = serverScope(server);
    if (!scope.catalog) return;
    // A different task's catalog may omit an explicitly saved, retired model.
    const saved = btn.dataset.savedAgent;
    if (home && saved && !['default', 'auto'].includes(saved) && !scope.visible.has(saved)) return;
    const template = document.createElement('template');
    template.innerHTML = catalogHTML(scope.catalog);
    const fallback = template.content.querySelector('[data-value="default"]');
    const global = template.content.querySelector('[data-picker-global="true"]');
    if (home && saved === 'default' && !(btn._ovProjectDefault ? scope.visible.has(btn._ovProjectDefault) : global)) return;
    // A transfer starts with the server default, never another project's override.
    if (!home && fallback?.dataset.projectDefault) {
      fallback.dataset.pickerEffectiveId = global?.dataset.value || '';
    }
    return template.innerHTML;
  }
  function offerModelRetry(btn, retry) {
    endTaskLoading(btn);
    btn._ovRetryModels = () => {
      btn._ovRetryModels = null;
      btn.title = '';
      retry();
    };
    btn.title = 'Could not load models';
    btn.querySelector('.chat-custom-select-label').textContent = 'Retry loading models';
  }
  async function taskCatalogOptions(btn, project, selected, server) {
    return catalogHTML(await taskCatalogSnapshot(btn, project, selected, server));
  }
  async function taskCatalogSnapshot(btn, project, selected, server = taskServer(project)) {
    const scope = serverScope(server);
    const pane = btn.closest('[data-task-pane]');
    const owner = (pane || btn.closest('#task-detail-content'))?.dataset.projectId;
    const localProject = project.replace(/^r-[a-f0-9]{16}-/, '');
    const request = {server};
    if (btn.dataset.savedAgent === 'default' && btn.form.dataset.conversationTaskId && btn.form.dataset.handoffDestination !== 'true') {
      request.project = new URL(settingsEndpoint(btn), location.href).searchParams.get('project_id') || project;
      request.task = btn.form.dataset.conversationTaskId;
    } else if (btn.dataset.paneCatalog && owner === project) request.project = project;
    else if (owner === project || (btn.form.dataset.handoffDestination === 'false' && !btn.closest('#task-detail-content[data-task-id=""]'))) request.defaultID = btn._ovProjectDefault;
    else if (localProject && !localProject.startsWith('__')) request.project = project;
    // A warm catalog can predate retirement of an explicitly saved model.
    if (selected && !['auto','default'].includes(selected) &&
        ((btn.dataset.paneCatalog && selected === btn.dataset.savedAgent) || !scope.visible?.has(selected))) request.current = selected;
    const draft = btn.closest('#task-detail-content[data-task-id=""]');
    // Discovery can retire a visible model while the destination picker is
    // disabled. Keep both draft choices on the subscription across updates.
    const [saved, editing] = followUpModels(draft);
    if (saved && saved !== request.current) request.followUp = saved;
    if (editing && editing !== saved && editing !== request.current) request.editingFollowUp = editing;
    const live = window.watchTaskCatalog(request, pane);
    let snapshot;
    if (pane) {
      // Leave the subscription active for reconnect and discovery. A socket
      // that drops after subscribing must not leave Send locked indefinitely.
      let timer;
      const timeout = new Promise(resolve => { timer = setTimeout(resolve, window.taskCatalogEnabled ? 3000 : 200); });
      try { snapshot = await Promise.race([live, timeout]); }
      finally { clearTimeout(timer); }
      if (!snapshot) {
        const params = catalogParams(btn, request.project || project);
        params.set('format','json');
        if (request.task) params.set('task_id',request.task);
        if (request.current) params.set('current_id',request.current);
        const known = scope.catalog;
        if (known?.catalog_revision) params.set('catalog_revision',known.catalog_revision);
        const fallback = async () => {
          const response = await fetch('/conversation/model-options?' + params, {redirect:'error'});
          if (!response.ok) throw Error('Models unavailable');
          const data = await response.json();
          if (!data.models && known?.catalog_revision === data.catalog_revision) data.models = known?.models;
          return data;
        };
        snapshot = await Promise.race([live, fallback()]);
      }
    } else snapshot = await live;
    if (snapshot.user !== preferenceUser() || (snapshot.server || 'local') !== server) throw Error('Destination changed');
    // The first socket event may have preceded this script. Later events update
    // the shared scope synchronously, including while a picker is disabled.
    if (snapshot.models || !scope.catalog) acceptCatalog(snapshot);
    return snapshot;
  }

  function remembered(scope, m) {
    const id = key(m), saved = scope.options[id];
    return {
      effort: scope.edits.get('effort:' + id)?.reasoning_effort ?? saved?.reasoning_effort ?? '',
      tier: scope.edits.get('tier:' + id)?.service_tier ?? saved?.service_tier ?? '',
    };
  }

  function applyRememberedSettings(btn, m, scope) {
    const s = state(btn), id = key(m), saved = remembered(scope, m);
    const draft = btn.closest('#task-detail-content[data-task-id=""]');
    const overrides = draft?._modelOverrides?.[id];
    s.efforts[id] = overrides?.effort ?? saved.effort;
    s.tiers[id] = overrides?.tier ?? saved.tier;
  }

  // Existing tasks inherit only a configured default. Drafts can also pick
  // the first available model. Keep the saved choice for conflict checks.
  function inheritedTaskID(btn) {
    const all = options(btn);
    return all.find(m => m.id === btn._ovProjectDefault && m.provider)?.id ||
      all.find(m => m.globalDefault)?.id || 'default';
  }

  // Only a fresh task snapshot carries the project's current default and overrides.
  function restoreInheritedModel(btn, controls, previousID) {
    if (controls && !btn._ovModels) btn._ovProjectDefault = btn.parentElement.querySelector('li[data-value="default"]')?.dataset.projectDefault;
    const selected = inheritedTaskID(btn);
    const s = state(btn);
    if (controls?.agent_id === selected && (selected !== previousID || s.awaitingTaskControls)) {
      const id = key(options(btn).find(m => m.id === selected));
      s.savedControlsKey = id;
      s.efforts[id] = btn.dataset.savedEffort = controls.reasoning_effort;
      s.tiers[id] = btn.dataset.savedTier = controls.service_tier;
    }
    if (controls) s.awaitingTaskControls = false;
    return selected;
  }

  // Keep the shared catalog's Default row as resolution metadata only.
  function initialTaskModel(btn) {
    const all = options(btn);
    const id = all.find(m => m.id === 'default')?.effectiveID;
    const model = all.find(m => m.id && m.id === id) || all.find(m => m.provider && !m.hidden);
    if (model) return model;
    if (!btn.closest('#task-detail-content[data-task-id=""]')) return all.find(m => m.id === 'auto');
    // An empty catalog must not turn an unassigned draft into an explicit Auto choice.
    const existing = all.find(m => m.id === '');
    if (existing) return existing;
    const placeholder = el('li', '', 'No model available');
    placeholder.dataset.value = '';
    placeholder.dataset.pickerHidden = 'true';
    placeholder.hidden = true;
    btn.parentElement.querySelector('.chat-custom-select-options').append(placeholder);
    return options(btn).find(m => m.id === '');
  }

  function pickerChoices(btn) {
    return options(btn).filter(m => m.id !== 'default' || !btn.hasAttribute('data-remember-task-model'));
  }

  function taskChange(btn, kind) {
    const project = modelProject(btn), m = current(btn);
    if (!btn.hasAttribute('data-remember-task-model') || !project || !m) return;
    const scope = taskScope(project);
    const change = {scope, kind, agent_id: m.id,
      model_key: key(m), reasoning_effort: field(btn).value, service_tier: tierField(btn)?.value || ''};
    change.slot = kind === 'model' ? 'model' : kind + ':' + change.model_key;
    scope.edits.set(change.slot, change);
    if (kind === 'model') change.label = m.displayName;
    return change;
  }

  function discardFailedChange(change) {
    if (!change) return;
    const {scope, kind, slot} = change;
    if (scope.edits.get(slot) !== change) return;
    scope.edits.delete(slot);
    if (kind === 'model') scope.label = null;
  }

  // Watch only while a write is in flight. A later edit can undo the write,
  // leaving the final settings identical to the ones at the start.
  function watchTaskSettings(taskID, pending, owner) {
    if (!taskID) return;
    let previous = window.openVibelyTasks?.tasks.get(taskID);
    owner.liveSettings = null;
    function changed({detail}) {
      const task = detail.tasks[taskID];
      if (!task) return;
      if (['model_id', 'model_auto', 'reasoning_effort', 'service_tier'].some(key => task[key] !== previous?.[key]))
        owner.liveSettings = task;
      previous = task;
    }
    window.addEventListener('live-task-state', changed);
    const stop = () => window.removeEventListener('live-task-state', changed);
    pending.then(stop, () => {
      stop();
      // A later Send may recover a failed job with a new write.
      delete owner.liveSettings;
    });
  }

  async function writeTaskChange(scope, job) {
    const latest = change => change && scope.edits.get(change.slot) === change && change;
    const model = latest(job.model), effort = latest(job.effort), tier = latest(job.tier);
    const change = model || effort || tier;
    if (!job.endpoint && !change) return;
    const params = job.endpoint && new URL(job.endpoint, location.href).searchParams;
    // Editing effort or Fast mode alone must not pin the inherited model.
    job.inherited = !job.model && job.confirmed?.previous_agent_id === 'default';
    const save = {
      user: scope.user, model_key: job.key,
      agent_id: job.inherited ? 'default' : job.body?.get('agent_id') ?? change.agent_id,
      reasoning_effort: job.body?.get('reasoning_effort') ?? effort?.reasoning_effort ?? '',
      service_tier: job.body?.get('service_tier') ?? tier?.service_tier ?? '',
      remember_model: !!model, remember_effort: !!effort, remember_tier: !!tier,
    };
    if (params) watchTaskSettings(params.get('task_id'), job.promise, job);
    await window.saveTaskModel({server_id: scope.server === 'local' ? '' : scope.server,
      project_id: params && params.get('project_id'), task_id: params && params.get('task_id'), model_save: save}, () => {
      // The reply confirms just this command. Keep any newer edits on top and
      // leave unrelated fields from other windows intact.
      if (model) {
        scope.selected = model.agent_id;
        scope.label = {text: model.label};
      }
      if (job.key && (effort || tier) && save.agent_id !== 'auto') {
        const options = scope.options[job.key] ??= {};
        if (effort) options.reasoning_effort = save.reasoning_effort;
        if (tier) options.service_tier = save.service_tier;
      }
      for (const edit of [model, effort, tier]) if (latest(edit)) scope.edits.delete(edit.slot);
    });
  }

  function scheduleTaskChange(change, endpoint, body) {
    const {scope, kind} = change;
    let job = scope.saves.jobs.get(endpoint);
    if (job && job.key !== change.model_key) {
      // Save explicit controls for the previous model before switching away.
      if (job.effort || job.tier) {
        scope.saves.flush();
        job = null;
      } else delete job.model;
    }
    if (!job) {
      // Overlapping writes to this task share the last confirmed settings,
      // including when HTMX replaces the picker before the first reply arrives.
      job = {endpoint, confirmed: scope.saves.saving.get(endpoint)?.confirmed};
    }
    job.key = change.model_key;
    job.body = body;
    job[kind] = change;
    job.errorMessage = job.model?.fromInspector ? false : endpoint ? '' : 'Could not remember the model for new tasks.';
    return scope.saves.change(endpoint, job);
  }

  function applyTaskPreference(btn, draft = {}) {
    const project = modelProject(btn), scope = taskScope(project);
    const selected = scope.edits.get('model')?.agent_id || scope.selected;
    const m = draft._explicitModel ? current(btn) :
      pickerChoices(btn).find(item => item.id === selected && !item.hidden) || initialTaskModel(btn);
    if (!m) return;
    if (!draft._explicitModel && !scope.edits.has('model')) {
      // A remembered choice is server-wide. A resolved default belongs to this project.
      scope.label = {text: m.displayName, project: m.id === selected ? undefined : project};
    }
    return applyInitialModel(btn, m, scope);
  }

  function applyInitialModel(btn, m, scope) {
    applyRememberedSettings(btn, m, scope);
    window._setChatCustomSelectValue(btn, m.id);
    btn.form.elements.agent_id.value = m.id;
    sync(btn);
    return m.id;
  }

  function pendingTaskModel(btn, project) {
    const scope = project ? taskChoices.get(cacheKey(project)) : undefined;
    const label = scope?.label;
    const cached = scope?.edits.get('model')?.label ||
      (label?.project === undefined || label.project === project ? label?.text : '');
    window.ovMenuController.updatePickerLoading(btn, {loading: true, known: !!cached});
    if (!cached) btn.setAttribute('aria-label', 'Loading models');
    else btn.removeAttribute('aria-label');
    btn.querySelector('.chat-custom-select-label').textContent = cached || '';
  }
  function endTaskLoading(btn, locked = false) {
    window.ovMenuController.updatePickerLoading(btn, {loading: false, locked});
    btn.removeAttribute('aria-label');
  }
  function save(btn, kind, fromInspector = false) {
    const s = state(btn);
    sync(btn);
    const endpoint = settingsEndpoint(btn);
    const change = kind && taskChange(btn, kind);
    if (change && fromInspector) change.fromInspector = true;
    if (!endpoint) {
      if (change) {
        scheduleTaskChange(change, '', null);
        btn.dispatchEvent(new CustomEvent('task-model-settings-changed', {bubbles: true, detail: {kind}}));
      }
      return Promise.resolve();
    }
    const body = new URLSearchParams({
      agent_id: btn.dataset.currentValue,
      reasoning_effort: field(btn).value,
      service_tier: tierField(btn)?.value || "",
    });
    const request = () => {
      const write = writeSettings(endpoint, {body}, "Could not save model settings. Try again.");
      watchTaskSettings(btn.form.dataset.conversationTaskId, write, s);
      return write;
    };
    const job = change && scheduleTaskChange(change, endpoint, body);
    // A control edit can follow a failed model switch or overlap its save.
    // Carry the task choice forward without replaying a personal preference.
    if (job && !job.model) {
      const prior = s.failedSave ? s.failedJob : change.scope.saves.saving.get(endpoint);
      if (prior?.endpoint === endpoint && prior.key === job.key && !prior.model?.fromInspector)
        job.model = prior.model;
    }
    s.pending = job ? job.promise : s.pending.catch(() => {}).then(request);
    if (s.flushOnReady && change) change.scope.saves.flush();
    s.flushOnReady = false;
    return observeSave(btn, job, body);
  }
  // A replacement picker must observe both outcomes of the in-flight save.
  function observeSave(btn, job, body) {
    const s = state(btn);
    s.awaitingTaskControls = false;
    const saved = s.pending;
    // Swarm controls save directly, outside the personal preference queue.
    if (!job) s.directSavePending = true;
    if (job) {
      job.confirmed ??= {
        previous_agent_id: btn.dataset.savedAgent || 'auto',
        previous_effort: btn.dataset.savedEffort || '',
        previous_tier: btn.dataset.savedTier || '',
      };
    }
    saved.then(
      () => {
        // Advance the recovery baseline even when a newer edit owns the UI.
        // Coalesced edits share one promise, so read the final request body.
        // An inherited edit can finish after a different default took over.
        if (job && !(job.inherited && job.body.get('agent_id') !== btn.dataset.currentValue)) {
          const id = job.inherited ? 'default' : job.body.get('agent_id');
          job.confirmed.previous_agent_id = id;
          job.confirmed.previous_effort = job.body.get('reasoning_effort');
          job.confirmed.previous_tier = job.body.get('service_tier');
          s.savedControlsKey = job.key;
          btn.dataset.savedAgent = job.confirmed.previous_agent_id;
          btn.dataset.savedEffort = job.confirmed.previous_effort;
          btn.dataset.savedTier = job.confirmed.previous_tier;
        }
        if (s.pending !== saved) return;
        s.directSavePending = false;
        s.error = "";
        s.permissionError = false;
        s.failedSave = false;
        s.failedJob = null;
        if (s.selectionPending === body.get("agent_id"))
          s.selectionPending = null;
        // Only the last pending write gets here. Reconcile without saving again.
        const latest = (job || s).liveSettings;
        delete s.liveSettings;
        if (latest && btn.isConnected) {
          const model = latest.model_id || (job || latest.model_auto ? 'auto' : btn.dataset.currentValue);
          window.ovModelPicker.applyTaskModel(btn, model, latest.model, latest.reasoning_effort, latest.service_tier);
        }
        if (active === btn) {
          status.textContent = "";
          renderEffort();
        }
      },
      (err) => {
        if (s.pending !== saved) return;
        s.directSavePending = false;
        // Every picker observing a Details save, including a reopened one,
        // must accept the inspector's rollback instead of retrying on Send.
        if (job?.model?.fromInspector) {
          s.failedSave = false;
          s.failedJob = null;
          s.error = '';
          s.permissionError = false;
          s.pending = Promise.resolve();
          return;
        }
        if (!job && !err.toastOnly) window.showToast?.(err.message, 'failed');
        s.error = err.message;
        s.permissionError = !!err.toastOnly;
        s.failedSave = true;
        s.failedJob = job;
        if (active === btn) {
          status.textContent = inlineSettingsError(s);
          renderEffort();
        }
      },
    );
    return s.pending;
  }
  async function load(btn, initial = false) {
    const s = state(btn),
      endpoint = settingsEndpoint(btn);
    initial = initial || s.initialLoad;
    let m = current(btn);
    if (!endpoint || !m) return;
    const token = ++s.loadToken;
    s.loading = true;
    sync(btn);
    if (active === btn) renderEffort();
    try {
      // A failed write must not poison subsequent refreshes or selections.
      const scope = taskChoices.get(cacheKey(modelProject(btn)));
      const queued = scope?.saves.jobs.get(endpoint);
      if (initial && btn.hasAttribute('data-remember-task-model') && btn.hasAttribute('data-saved-agent')) {
        const job = queued || scope?.saves.saving.get(endpoint);
        const body = job?.body;
        const saved = body?.get('agent_id') ?? (btn.dataset.savedAgent || 'auto');
        const id = saved === 'default' ? inheritedTaskID(btn) : saved;
        const selected = options(btn).find(item => item.id === id);
        if (selected) {
          if (id === 'default') {
            btn.dataset.currentValue = id;
            requireReplacement(btn);
          } else window._setChatCustomSelectValue(btn, id);
          btn.form.elements.agent_id.value = id;
          // A cached default may have changed before this task's controls arrive.
          // Empty overrides let the selected model use its configured defaults.
          const modelKey = key(selected);
          const useSaved = saved !== 'default' || s.savedControlsKey === modelKey;
          s.efforts[modelKey] = body?.get('reasoning_effort') ?? (useSaved ? btn.dataset.savedEffort : '');
          s.tiers[modelKey] = body?.get('service_tier') ?? (useSaved ? btn.dataset.savedTier : '');
          s.initialLoad = false;
          if (body) {
            s.pending = job.promise;
            observeSave(btn, job, body);
          }
          return;
        }
      }
      // A new model can replace a pending selection. Flush edits to the old
      // model first so its own effort and Fast mode survive a switch back.
      if (queued && (initial || queued.effort || queued.tier)) scope.saves.flush();
      if (scope?.saves.saving.has(endpoint)) await scope.saves.saving.get(endpoint).promise.catch(() => {});
      else if (!queued) await s.pending.catch(() => {});
      if (initial) await importLegacyPreferences(btn);
      const url = new URL(endpoint, window.location.href);
      if (!initial) url.searchParams.set("agent_id", m.id);
      const data = await readSettings(url.pathname + url.search, "Could not load effort. Reopen the picker to retry.");
      if (initial && data.agent_id !== undefined) {
        let selected = options(btn).find((item) => item.id === data.agent_id);
        if (!selected && data.agent_id && data.agent_id !== "auto" && data.agent_id !== "default") {
          // A saved account/model can disappear from discovery without being
          // deleted. Retrieve that exact identity rather than choosing a peer.
          const params = catalogParams(btn, modelProject(btn));
          params.set("current_id", data.agent_id);
          const fragment = document.createElement('template');
          if (btn.hasAttribute('data-remember-task-model')) {
            fragment.innerHTML = await taskCatalogOptions(btn, modelProject(btn), data.agent_id);
          } else fragment.content.append(await fetchModelOptions(params, "Could not restore the saved model. Retry before sending."));
          const entry = [...fragment.content.querySelectorAll("li")].find(li => li.dataset.value === data.agent_id);
          if (token !== s.loadToken) return;
          if (entry) btn.parentElement.querySelector(".chat-custom-select-options").append(entry);
          selected = options(btn).find(item => item.id === data.agent_id);
          if (!selected) throw Error("Saved model is unavailable. Choose a model before sending.");
        }
        if (selected) {
          m = selected;
          if (token === s.loadToken) {
            window._setChatCustomSelectValue(btn, selected.id);
            btn.closest("form").querySelector('[name="agent_id"]').value =
              selected.id;
          }
        }
      }
      const effort = data.reasoning_effort || "";
      const tier = data.service_tier || "";
      // A send started before another model was selected still needs this
      // result, even though the stale lookup must not update the current UI.
      if (token !== s.loadToken) return { effort, tier, modelID: m.id };
      if (initial && btn.hasAttribute('data-remember-task-model')) {
        btn.dataset.savedAgent = m.effectiveID || m.id;
        btn.dataset.savedEffort = effort;
        btn.dataset.savedTier = tier;
      }
      s.initialLoad = false;
      s.efforts[key(m)] = effort;
      s.tiers[key(m)] = tier;
      s.error = "";
      s.permissionError = false;
      return { effort, tier, modelID: m.id };
    } catch (e) {
      if (token === s.loadToken) {
        s.error = e.message;
        s.permissionError = !!e.toastOnly;
      }
    } finally {
      if (token === s.loadToken) {
        s.loading = false;
        sync(btn);
        if (active === btn) {
          renderEffort();
          status.textContent = inlineSettingsError(s);
        }
      }
    }
  }
  function ownerVisible(btn) {
    return (
      btn.isConnected &&
      !btn.closest("[hidden],[inert]") &&
      btn.getClientRects().length > 0 &&
      getComputedStyle(btn).visibility === "visible"
    );
  }
  // Body-level panels must not outlive their visible owner. Navigation can
  // retain a hidden composer without firing HTMX cleanup or outside clicks.
  const ownerObserver = new MutationObserver(() => {
    if (!active) return;
    if (!ownerVisible(active)) close(false);
    else observeOwner();
  });
  function observeOwner() {
    ownerObserver.disconnect();
    for (let node = active; node; node = node.parentElement) {
      ownerObserver.observe(node, {
        childList: true,
        attributes: true,
        attributeFilter: ["hidden", "inert", "class", "style"],
      });
    }
  }
  const modelMenus = new WeakMap();
  function modelMenu(btn) {
    let menu = modelMenus.get(btn);
    if (!menu) {
      menu = window.ovMenuController.create({
        trigger: btn,
        panels: () => [panel],
        isOpen: () => active === btn && !panel.hidden,
        open: () => showModelPicker(btn),
        close: hideModelPicker,
      });
      modelMenus.set(btn, menu);
    }
    return menu;
  }
  function close(focus) {
    if (active) modelMenu(active).close(focus);
  }
  function hideModelPicker() {
    ownerObserver.disconnect();
    const btn = active;
    panel.hidden = true;
    active = null;
    if (btn) {
      btn.setAttribute("aria-expanded", "false");
    }
  }
  function choose(m) {
    const btn = active;
    if (!btn) return;
    state(btn).loadToken++;
    state(btn).loading = false;
    window._setChatCustomSelectValue(btn, m.id);
    sync(btn);
    btn.dispatchEvent(
      new CustomEvent("chat-select-change", {
        detail: { value: m.id },
        bubbles: true,
      }),
    );
    render();
    const picked = list.querySelector('[data-model="' + CSS.escape(m.id) + '"]');
    if (picked) picked.focus({ preventScroll: true });
    else search.focus({ preventScroll: true });
  }
  function activateRow(row, target) {
    if (row.hasAttribute("data-picker-active")) return;
    target
      .querySelectorAll("[data-picker-active]")
      .forEach((item) => item.removeAttribute("data-picker-active"));
    row.setAttribute("data-picker-active", "");
  }
  function providers(all) {
    const accounts = new Map();
    all.filter((m) => m.provider && !m.hidden).forEach((m) => {
      if (!accounts.has(m.connection)) accounts.set(m.connection, m);
    });
    return [...accounts.keys()].sort((a, b) => {
      const left = accounts.get(a);
      const right = accounts.get(b);
      return (
        left.provider.localeCompare(right.provider, "en", { sensitivity: "base" }) ||
        (left.account || left.provider + " account").localeCompare(
          right.account || right.provider + " account",
          "en",
          { sensitivity: "base", numeric: true },
        ) ||
        a.localeCompare(b, "en")
      );
    });
  }
  function initialTabForCurrentModel() {
    if (!active) return "pins";
    const all = pickerChoices(active);
    const m = current(active);
    if (!m || !m.provider || favorites[m.id]) return "pins";
    return providers(all).includes(m.connection) ? m.connection : "pins";
  }
  function scrollSelectedIntoView() {
    window.openVibelyScrollIntoPanel?.(railTabs.querySelector('.ov-mp-rail-btn[aria-selected="true"]'));
    const selectedRow = list.querySelector('.ov-mp-row[data-selected="true"]');
    if (selectedRow) window.openVibelyScrollIntoPanel?.(selectedRow);
    else list.scrollTop = 0;
  }
  function switchTab(tab, clearSearch = false) {
    userSwitchedTab = true;
    if (clearSearch && search.value) search.value = "";
    if (activeTab === tab && !clearSearch) return;
    activeTab = tab;
    list.scrollTop = 0;
    renderRail();
    renderList();
  }
  function row(m, target) {
    const r = el("div", "ov-menu-row ov-mp-row");
    r.onpointermove = () => activateRow(r, target);
    r.onfocusin = () => activateRow(r, target);
    r.dataset.selected = String(m.id === active.dataset.currentValue);
    if (m.provider) {
      const star = el("button", "ov-mp-star", favorites[m.id] ? "★" : "☆");
      star.type = "button";
      star.setAttribute(
        "aria-label",
        (favorites[m.id] ? "Unfavorite " : "Favorite ") + m.name,
      );
      star.setAttribute("aria-pressed", String(!!favorites[m.id]));
      star.disabled = favoritesLoading || !!favoritesError;
      star.onclick = () => {
        const endpoint = favoritesURL();
        const prevStars = [...panel.querySelectorAll(".ov-mp-star")];
        const prevIndex = prevStars.indexOf(star);
        const desired = !favorites[m.id];
        if (desired) favorites[m.id] = true;
        else delete favorites[m.id];
        renderRail();
        renderList();
        position();
        const nextStars = [...panel.querySelectorAll(".ov-mp-star")];
        const focusTarget =
          nextStars.find((b) => b.dataset.id === m.id) ||
          nextStars[Math.min(prevIndex, nextStars.length - 1)] ||
          list.querySelector(".ov-mp-pick") ||
          search;
        focusTarget?.focus({ preventScroll: true });
        favoriteWrites = favoriteWrites
          .catch(() => {})
          .then(() =>
            requestFavorites({ model_id: m.id, favorite: desired }, endpoint),
          );
        favoriteWrites.catch(() => {
          favoritesError =
            "Could not save favorites. Reopen the picker to retry.";
          if (active) {
            status.textContent = favoritesError;
            renderRail();
            renderList();
          }
        });
      };
      star.dataset.id = m.id;
      r.append(star);
    }
    const pick = el("button", "ov-menu-option ov-mp-pick");
    pick.type = "button";
    pick.dataset.model = m.id;
    pick.setAttribute(
      "aria-pressed",
      String(m.id === active.dataset.currentValue),
    );
    const copy = el("span", "ov-mp-copy");
    copy.append(el("span", "ov-mp-name", m.displayName || m.name));
    if (m.account || m.provider || m.detail)
      copy.append(
        el(
          "span",
          "ov-mp-detail",
          m.detail || m.account || m.provider,
        ),
      );
    pick.append(copy);
    pick.onclick = () => choose(m);
    r.prepend(pick);
    target.append(r);
  }
  function syncRailSelection() {
    const searching = search.value.trim().length > 0;
    let selectedTabID = "";
    railTabs.querySelectorAll(".ov-mp-rail-btn").forEach((b) => {
      const selected = !searching && activeTab === b.dataset.tab;
      b.setAttribute("aria-selected", String(selected));
      if (selected) selectedTabID = b.id;
    });
    if (selectedTabID) list.setAttribute("aria-labelledby", selectedTabID);
    else list.removeAttribute("aria-labelledby");
  }
  function renderRail() {
    if (!active) return;
    const icons = providerIcons();
    const hasIcons = !!window._ovModelProviderIcons;
    if (!manageBtn.innerHTML && icons.__manage) {
      manageBtn.innerHTML = icons.__manage;
    }
    const scroll = railTabs.scrollTop;
    const all = pickerChoices(active);
    const listProviders = providers(all);
    if (activeTab !== "pins" && !listProviders.includes(activeTab)) {
      activeTab = "pins";
    }
    const existing = [...railTabs.querySelectorAll(".ov-mp-provider")].map(
      (b) => b.dataset.provider,
    );
    const sameProviders =
      iconsLoaded === hasIcons &&
      railTabs.children.length === listProviders.length + 1 &&
      existing.length === listProviders.length &&
      existing.every((p, i) => {
        // Switching servers can replace every connection while keeping the
        // same provider count. Only inspect accounts still in this catalog.
        if (p !== listProviders[i]) return false;
        const account = all.find((m) => m.connection === p);
        if (!account) return false;
        const title = account.account
          ? account.provider + " · " + account.account
          : account.provider;
        return railTabs.querySelectorAll(".ov-mp-provider")[i].title === title;
      });
    if (sameProviders) {
      syncRailSelection();
      return;
    }
    iconsLoaded = hasIcons;
    railTabs.replaceChildren();

    const pinsBtn = el("button", "ov-mp-rail-btn");
    pinsBtn.id = "ov-mp-tab-pins";
    pinsBtn.type = "button";
    pinsBtn.setAttribute("role", "tab");
    pinsBtn.dataset.tab = "pins";
    pinsBtn.setAttribute("aria-label", "Favorites");
    pinsBtn.innerHTML = icons.__pins || "★";
    pinsBtn.onpointerenter = (e) => {
      if (e.pointerType !== "touch" && !search.value.trim()) switchTab("pins");
    };
    pinsBtn.onclick = () => switchTab("pins", true);
    railTabs.append(pinsBtn);

    listProviders.forEach((p, idx) => {
      const b = el("button", "ov-mp-rail-btn ov-mp-provider");
      b.id = "ov-mp-tab-" + idx;
      b.type = "button";
      b.setAttribute("role", "tab");
      b.dataset.tab = p;
      b.dataset.provider = p;
      const account = all.find((m) => m.connection === p);
      b.title = account.account ? account.provider + " · " + account.account : account.provider;
      b.setAttribute("aria-label", b.title);
      b.innerHTML = icons[account.provider] || icons.__fallback || "";
      b.onpointerenter = (e) => {
        if (e.pointerType !== "touch" && !search.value.trim()) switchTab(p);
      };
      b.onclick = () => switchTab(p, true);
      railTabs.append(b);
    });
    syncRailSelection();
    railTabs.scrollTop = scroll;
  }
  function renderList() {
    if (!active) return;
    const scroll = list.scrollTop,
      all = pickerChoices(active).filter((m) => !m.hidden),
      q = search.value.trim().toLowerCase();
    const focused = list.contains(document.activeElement)
      ? document.activeElement
      : null;
    function restoreListPosition() {
      list.scrollTop = scroll;
      if (!focused) return;
      const pick = focused.matches(".ov-mp-pick");
      const id = pick ? focused.dataset.model : focused.dataset.id;
      const replacement = [
        ...list.querySelectorAll(pick ? ".ov-mp-pick" : ".ov-mp-star"),
      ].find(
        (button) =>
          (pick ? button.dataset.model : button.dataset.id) === id &&
          !button.disabled,
      );
      // Preserve the same action on the same model. If it disappeared, return
      // to search rather than leaving keyboard focus on the page body.
      (replacement || search).focus({ preventScroll: true });
    }
    list.replaceChildren();
    clear.hidden = !q;
    if (q) {
      const matches = all.filter((m) =>
        (m.name + " " + m.displayName + " " + m.account + " " + m.provider + " " + m.model + " " + m.detail)
          .toLowerCase()
          .includes(q),
      );
      matches.sort((a, b) => {
        if (a.provider && b.provider) return compareModelDisplayNames(a, b);
        return Number(!a.provider) - Number(!b.provider);
      });
      matches.forEach((m) => row(m, list));
      if (!matches.length)
        list.append(el("div", "ov-mp-empty", "No matching models"));
      restoreListPosition();
      return;
    }
    if (activeTab === "pins") {
      const fav = all
        .filter((m) => m.provider && favorites[m.id])
        .sort(compareModelDisplayNames);
      fav.forEach((m) => row(m, list));
      const defaults = all.filter((m) => !m.provider);
      if (defaults.length) {
        if (fav.length) list.append(el("div", "ov-menu-rule ov-mp-rule"));
        defaults.forEach((m) => row(m, list));
      }
      if (!list.children.length)
        list.append(el("div", "ov-mp-empty", "No pinned models yet"));
    } else {
      const group = all
        .filter((m) => m.connection === activeTab)
        .sort(compareModelDisplayNames);
      group.forEach((m) => row(m, list));
      if (!group.length)
        list.append(el("div", "ov-mp-empty", "No models for this provider"));
    }
    restoreListPosition();
  }
  function preserveControlFocus(container) {
    const focused = container.contains(document.activeElement)
      ? document.activeElement
      : null;
    const selector =
      focused &&
      ['input[type="range"]', ".ov-mp-reset", ".ov-mp-fast-toggle"].find(
        (selector) => focused.matches(selector),
      );
    return () => {
      if (!selector || panel.hidden) return;
      const replacement = container.querySelector(selector);
      const target =
        replacement && !replacement.disabled && replacement.getClientRects().length
          ? replacement
          : search;
      target.focus({ preventScroll: true });
    };
  }
  function renderEffort() {
    const restoreFocus = preserveControlFocus(effortBox);
    renderSpeed();
    effortBox.replaceChildren();
    const m = active && current(active);
    effortBox.hidden = !m?.levels.length;
    if (effortBox.hidden) {
      restoreFocus();
      if (!panel.hidden) position();
      return;
    }
    const s = state(active),
      override = field(active).value,
      value = override || m.defaultEffort;
    const levels = m.defaultEffort ? m.levels : ["", ...m.levels];
    const head = el("div", "ov-mp-effort-head");
    head.hidden = !override;
    const reset = el("button", "ov-mp-reset", "Use default");
    reset.type = "button";
    reset.hidden = !override;
    reset.disabled = s.loading;
    reset.onclick = () => {
      delete s.efforts[key(m)];
      save(active, 'effort');
      renderEffort();
    };
    head.append(reset);
    const slider = el("input");
    slider.type = "range";
    slider.min = "0";
    slider.max = String(levels.length - 1);
    slider.step = "1";
    slider.value = String(Math.max(0, levels.indexOf(value)));
    const updateTrack = () =>
      slider.style.setProperty(
        "--ov-mp-progress",
        (Number(slider.value) / Math.max(1, levels.length - 1)) * 100 + "%",
      );
    updateTrack();
    slider.disabled = s.loading || (!s.failedSave && !!inlineSettingsError(s));
    slider.setAttribute("aria-label", "Reasoning effort");
    slider.setAttribute(
      "aria-valuetext",
      value ? label(value) : "Model default",
    );
    slider.oninput = () => {
      updateTrack();
      const chosen = levels[Number(slider.value)];
      s.efforts[key(m)] = chosen;
      sync(active);
      const hasOverride = !!field(active).value;
      reset.hidden = !hasOverride;
      head.hidden = !hasOverride;
      position();
      slider.setAttribute(
        "aria-valuetext",
        chosen ? label(chosen) : "Model default",
      );
    };
    slider.onchange = () => {
      save(active, 'effort');
      renderEffort();
    };
    const ticks = el("div", "ov-mp-ticks");
    levels.forEach((v) =>
      ticks.append(el("span", "", v ? label(v) : "Default")),
    );
    effortBox.append(head, slider, ticks);
    restoreFocus();
    if (!panel.hidden) position();
  }
  function renderSpeed() {
    const restoreFocus = preserveControlFocus(speedBox);
    speedBox.replaceChildren();
    const m = active && current(active);
    speedBox.hidden = !m?.fast;
    if (speedBox.hidden) {
      restoreFocus();
      return;
    }
    const s = state(active),
      override = s.tiers[key(m)] || "";
    const rowEl = el("div", "ov-mp-speed-row"),
      title = el("span", "", "Fast mode");
    title.id = "ov-mp-fast-label";
    const actions = el("div", "ov-mp-speed-actions");
    const reset = el("button", "ov-mp-reset", "Use default");
    reset.type = "button";
    reset.hidden = !override;
    reset.disabled = s.loading || (!s.failedSave && !!inlineSettingsError(s));
    reset.onclick = () => {
      delete s.tiers[key(m)];
      save(active, 'tier');
      renderEffort();
    };
    const toggle = el("button", "ov-mp-fast-toggle");
    toggle.type = "button";
    toggle.setAttribute("role", "switch");
    toggle.setAttribute("aria-labelledby", title.id);
    toggle.setAttribute(
      "aria-checked",
      String((override || m.defaultTier) === "priority"),
    );
    toggle.disabled = s.loading || (!s.failedSave && !!inlineSettingsError(s));
    toggle.onclick = () => {
      s.tiers[key(m)] =
        (override || m.defaultTier) === "priority" ? "default" : "priority";
      save(active, 'tier');
      renderEffort();
    };
    actions.append(reset, toggle);
    rowEl.append(title, actions);
    speedBox.append(rowEl);
    restoreFocus();
  }
  function render() {
    if (!active) return;
    renderRail();
    renderList();
    renderEffort();
    status.textContent =
      state(active).catalogError || inlineSettingsError(state(active)) || favoritesError || "";
    position();
  }
  function position() {
    if (!active) return;
    if (!active.isConnected) {
      close(false);
      return;
    }
    // The button scales when pressed; its wrapper keeps a stable layout box
    // while opening the menu and when a selection updates the button label.
    const r = active.parentElement.getBoundingClientRect(),
      height = window.innerHeight,
      width = window.innerWidth;
    const above = r.top - 8,
      below = height - r.bottom - 8,
      up = above >= below;
    panel.style.maxHeight =
      Math.max(120, Math.min(height - 16, Math.max(above, below))) + "px";
    panel.style.left =
      Math.max(8, Math.min(r.left, width - panel.offsetWidth - 8)) + "px";
    panel.style.top =
      (up ? Math.max(8, r.top - panel.offsetHeight - 6) : r.bottom + 6) + "px";
  }
  function usesAppleShortcuts() {
    return /Mac|iPhone|iPad|iPod|iOS/i.test(
      navigator.userAgentData?.platform ||
        navigator.platform ||
        navigator.userAgent ||
        "",
    );
  }
  function init(btn) {
    const apple = usesAppleShortcuts();
    btn.setAttribute("aria-keyshortcuts", apple ? "Meta+M" : "Control+M");
    btn.title = apple ? "Models (⌘M)" : "Models (Ctrl+M)";
    if (state(btn)) return;
    btn._ovModelState = {
      efforts: {},
      tiers: {},
      pending: Promise.resolve(),
      loading: false,
      loadToken: 0,
      error: "",
      initialLoad: true,
    };
    btn.setAttribute("aria-haspopup", "dialog");
    btn.setAttribute("aria-controls", panel.id);
    sync(btn);

    if (btn.hasAttribute('data-remember-task-model')) {
      btn._ovProjectDefault = btn.parentElement.querySelector('li[data-value="default"]')?.dataset.projectDefault;
      if (btn.dataset.savedAgent === 'default') {
        const inherited = inheritedTaskID(btn);
        const model = options(btn).find(m => m.id === inherited);
        if (model) state(btn).savedControlsKey = key(model);
      }
    }
    if (settingsEndpoint(btn)) {
      if (btn.dataset.paneCatalog) {
        btn._ovModelState.ready = refreshModels(btn);
      } else {
        btn._ovModelState.ready = load(btn, true);
        if (btn.hasAttribute('data-remember-task-model')) refreshModels(btn);
      }
    } else btn._ovModelState.ready = Promise.resolve();
  }
  function loadSelection(btn, manual = true) {
    const s = state(btn),
      chosen = btn.dataset.currentValue;
    const promise = load(btn),
      token = s.loadToken;
    return promise
      .then((effort) => {
        if (
          token !== s.loadToken ||
          chosen !== btn.dataset.currentValue ||
          s.error
        ) {
          return effort;
        }
        return save(btn, manual && 'model').then(() => effort);
      })
      .catch(() => {});
  }
  // Settings retains the composer DOM, including its original model options.
  // Refresh only the catalog so drafts and per-model preferences survive.
  function refreshBackgroundCatalog(btn, {revision}) {
    const project = modelProject(btn);
    // The socket describes this server only. A remote destination owns its catalog.
    if (!project || /^r-[a-f0-9]{16}-/.test(project)) return;
    const previous = btn._ovCatalogUpdate;
    if (revision !== undefined && previous?.project === project &&
        previous.revision === revision && previous.applied) return;
    previous?.observer?.disconnect();
    const update = {project, revision, running: true};
    btn._ovCatalogUpdate = update;
    const currentUpdate = () => btn._ovCatalogUpdate === update &&
      btn.isConnected && project === modelProject(btn);
    function waitForEnable() {
      update.observer = new MutationObserver(() => {
        if (btn.disabled && currentUpdate()) return;
        update.observer.disconnect();
        if (currentUpdate()) attempt();
      });
      update.observer.observe(btn, {attributeFilter: ["disabled"]});
    }
    async function attempt() {
      const pending = state(btn);
      if (pending?.catalogLoading) await pending.catalogReady;
      if (!currentUpdate()) return;
      if (btn.disabled) return waitForEnable();
      init(btn);
      const loaded = state(btn).catalogError
        ? await refreshModels(btn, true)
        : await refreshModelCatalog(btn, project, true);
      if (!currentUpdate()) return;
      if (btn.disabled) return waitForEnable();
      update.applied = !!loaded;
      update.running = false;
    }
    attempt();
  }
  document.addEventListener('openvibely:task-catalog', ({detail}) => {
    const server = detail.server || 'local';
    if (detail.user !== preferenceUser()) return;
    // Preferences seed the next draft. Only a catalog change affects an open picker.
    if (detail.error) {
      const scope = serverScope(server);
      scope.catalog = scope.visible = null;
      const btn = detail.pane?.querySelector('.chat-model-select');
      if (btn && state(btn) && taskServer(modelProject(btn)) === server && !state(btn).catalogLoading) {
        btn._ovModelsStale = true;
        state(btn).catalogError = 'Models unavailable';
        updateCatalogSendLock(btn, true);
        offerModelRetry(btn, () => refreshModels(btn, true));
      }
      return;
    }
    acceptCatalog(detail);
    if (!detail.models && !detail.html) return;
    // Swarm panes receive catalog updates without saving personal preferences.
    document.querySelectorAll('.chat-model-select[data-remember-task-model], .chat-model-select[data-pane-catalog="true"]').forEach(btn => {
      const project = modelProject(btn);
      if (btn.closest('[data-task-pane]') !== (detail.pane || null)) return;
      if (!project || taskServer(project) !== server || !state(btn)) return;
      if (btn.disabled) return;
      if (btn.dataset.catalogFailed) {
        btn.form.dispatchEvent(new Event('composer-destination-catalog-updated'));
        return;
      }
      const draft = btn.closest('#task-detail-content[data-task-id=""]');
      const incoming = catalogContent(btn, detail);
      const selected = btn.dataset.currentValue;
      // Discovery may omit a configured model. Ask the socket to retain
      // the exact selection before treating it as deleted.
      const missing = id => id && id !== detail.current_id &&
        !(detail.models ? detail.models.some(m => m.id === id) : [...incoming.children].some(li => li.dataset.value === id));
      const checkParent = (!draft || draft._explicitModel || draft._pendingDraftModel) &&
        !['auto', 'default'].includes(selected) && missing(selected);
      if (checkParent || followUpModels(draft).some(id => missing(id) && !detail.checkedFollowUps?.includes(id))) {
        refreshModelCatalog(btn, project, true);
        return;
      }
      refreshModelCatalog(btn, project, true, incoming, detail.inherited);
    });
  });
  // A restored socket has just resubscribed. Join that request and hold Send
  // until the owner confirms the catalog and inherited controls again.
  window.addEventListener('live-transport-connected', () => {
    document.querySelectorAll('.chat-model-select[data-pane-catalog]').forEach(btn => {
      if (state(btn) && btn.form.dataset.handoffDestination !== 'true') refreshModels(btn);
    });
  });
  function refreshComposerModels(event) {
    document.querySelectorAll(".chat-model-select").forEach((btn) => {
      if (event.detail?.background) {
        if (btn.hasAttribute('data-remember-task-model')) return;
        refreshBackgroundCatalog(btn, event.detail);
        return;
      }
      // A task draft refreshes both pickers using its saved model and destination.
      const refresh = new CustomEvent("composer-destination-catalog-updated", {
        cancelable: true,
        detail: { requireFresh: event.type === "openvibely:workspace-restored" || event.type === "openvibely:provider-models-updated" },
      });
      if (!btn.closest("form").dispatchEvent(refresh)) return;
      btn._ovModelsStale = true;
      refreshModels(btn, refresh.detail.requireFresh);
    });
  }
  document.addEventListener("openvibely:workspace-restored", refreshComposerModels);
  document.addEventListener("openvibely:guest-ready", refreshComposerModels);
  document.addEventListener("openvibely:provider-models-updated", refreshComposerModels);
  // For an existing regular task, an unassigned model is not Auto. The
  // catalog's Default row is metadata and cannot be sent as a replacement.
  function needsReplacement(btn) {
    return btn.dataset.currentValue === 'default' && btn.dataset.savedAgent === 'default' &&
      btn.form.dataset.handoffDestination !== 'true';
  }
  function requireReplacement(btn) {
    btn.querySelector('.chat-custom-select-label').textContent = 'Saved model unavailable — choose a model';
    state(btn).catalogError = 'Selected model is missing from the refreshed list.';
    updateCatalogSendLock(btn, true);
  }
  function updateCatalogSendLock(btn, locked) {
    const form = btn.closest("form");
    const s = state(btn);
    const send = form.querySelector('[id$="-primary-action"] button[type="submit"]');
    const destinationBlocked = ["destinationModelsPending", "destinationAttachmentsPending", "destinationCatalogPending", "destinationOffline"]
      .some(key => form.dataset[key] === "true") || !!form._checklistUploadPending?.();
    if (locked) {
      if (!form.dataset.modelCatalogPending)
        s.sendDisabledBeforeRefresh = !!send?.disabled && !destinationBlocked;
      form.dataset.modelCatalogPending = "true";
    } else {
      delete form.dataset.modelCatalogPending;
    }
    if (send) send.disabled = locked || destinationBlocked || s.sendDisabledBeforeRefresh;
    if (!locked) delete s.sendDisabledBeforeRefresh;
  }
  function refreshModels(btn, requireFresh = false) {
    const project = modelProject(btn);
    const existing = state(btn);
    if (existing?.catalogLoading && !requireFresh) return existing.catalogReady;
    if (!project || (btn.disabled && !existing?.catalogLoading)) return;
    init(btn);
    const s = state(btn);
    updateCatalogSendLock(btn, true);
    if (active === btn) close(false);
    window.ovMenuController.updatePickerLoading(btn, {loading: true});
    if (!btn.form.dataset.conversationTaskId)
      btn.querySelector(".chat-custom-select-label").textContent = "Loading models…";
    s.catalogLoading = true;
    s.catalogError = "";
    btn._ovRetryModels = null;
    const ready = refreshModelCatalog(btn, project).finally(() => {
      if (s.catalogReady !== ready) return;
      s.catalogLoading = false;
      if (!btn.isConnected) return;
      const sameDestination = project === modelProject(btn);
      // Release this request's Send lock even if its destination is obsolete.
      // The new destination owns its picker and any remaining loading flags.
      if (!sameDestination) delete s.sendDisabledBeforeRefresh;
      updateCatalogSendLock(btn, sameDestination && !!s.catalogError);
      if (!sameDestination) return;
      window.ovMenuController.updatePickerLoading(btn, {loading: false});
      if (!btn._ovRetryModels) sync(btn);
    });
    s.catalogReady = ready;
    return ready;
  }
  function catalogParams(btn, project) {
    const remote = project.match(/^r-([a-f0-9]{16})-(.*)$/);
    const owner = remote ? remote[2] : project;
    const params = new URLSearchParams({server_id: remote ? remote[1] : "local"});
    // The server owns the catalog. Only a concrete project has a project default.
    if (owner !== "__all_projects__" && !/^__repo_[a-f0-9]{16}$/.test(owner))
      params.set("project_id", project);
    if (btn.dataset.currentValue) params.set("current_id", btn.dataset.currentValue);
    return params;
  }
  async function fetchModelOptions(params, errorMessage, signal) {
    try {
      return await window.openVibelyHTTP("/conversation/model-options?" + params, {
        signal, redirect: "error",
        async read(response) {
          // Even an empty catalog includes Auto and Default. Validate before replacing cached options.
          const template = document.createElement("template");
          template.innerHTML = await response.text();
          const items = template.content.children;
          if (response.redirected || items[0]?.dataset.value !== "auto" || items[1]?.dataset.value !== "default" ||
              !Array.from(items).every(item => item.matches("li[data-value]"))) {
            throw Object.assign(Error(errorMessage), {retryable: true});
          }
          return template.content;
        },
      });
    } catch {
      throw Error(errorMessage);
    }
  }
  async function refreshModelCatalog(btn, project, background = false, snapshot = null, controls = null) {
    const s = state(btn);
    btn._ovCatalogController?.abort();
    const controller = new AbortController();
    btn._ovCatalogController = controller;
    const token = (btn._ovCatalogToken || 0) + 1;
    btn._ovCatalogToken = token;
    const container = btn.parentElement.querySelector(
      ".chat-custom-select-options",
    );
    try {
      const requested = btn.dataset.currentValue;
      const params = catalogParams(btn, project);
      let incoming = snapshot;
      if (!incoming && (btn.dataset.paneCatalog || btn.hasAttribute('data-remember-task-model'))) {
        const catalog = await taskCatalogSnapshot(btn, project, requested);
        controls = catalog.inherited;
        incoming = catalogContent(btn, catalog);
      }
      if (!incoming) incoming = await fetchModelOptions(params, "Could not refresh models. Reopen the picker to retry.", controller.signal);
      if (
        !btn.isConnected ||
        token !== btn._ovCatalogToken ||
        project !== modelProject(btn)
      ) return;
      let selected = btn.dataset.currentValue;
      if (background && btn.disabled) return;
      // A selection made during the fetch may need a retained, retired option.
      if (background && selected !== requested) return refreshModelCatalog(btn, project, true);
      const previousModel = current(btn);
      const inherited = !s.initialLoad && btn.dataset.savedAgent === 'default' && btn.form.dataset.handoffDestination !== 'true' &&
        !s.selectionPending && !s.failedSave && selected === inheritedTaskID(btn);
      if (incoming.models) {
        btn._ovModels = catalogRows(incoming);
        btn._ovProjectDefault = incoming.project_default;
        if (s.initialLoad) {
          if (btn.dataset.savedAgent === 'default') {
            const inherited = inheritedTaskID(btn);
            if (controls?.agent_id === inherited) {
              btn.dataset.savedEffort = controls.reasoning_effort;
              btn.dataset.savedTier = controls.service_tier;
            }
            const model = options(btn).find(m => m.id === inherited);
            if (model && (selected === inherited || controls?.agent_id === inherited)) s.savedControlsKey = key(model);
            selected = btn.dataset.currentValue = inherited;
          }
          if (btn.hasAttribute('data-remember-task-model')) {
            s.ready = load(btn, true);
            await s.ready;
            if (!btn.isConnected || token !== btn._ovCatalogToken) return;
            selected = btn.dataset.currentValue;
          } else s.initialLoad = false;
        }
      } else {
        delete btn._ovModels;
        container.replaceChildren(incoming);
      }
      if (s.followHandoffDefault) {
        const model = initialTaskModel(btn);
        if (model && model.id !== selected) {
          selected = model.id;
          applyRememberedSettings(btn, model, taskScope(project));
          window._setChatCustomSelectValue(btn, selected);
        }
      } else if (inherited) {
        selected = restoreInheritedModel(btn, controls, previousModel?.id);
        btn.dataset.currentValue = selected;
        btn.form.elements.agent_id.value = selected;
      }
      if (snapshot && s.catalogError) {
        btn._ovRetryModels = null;
        s.catalogError = '';
        updateCatalogSendLock(btn, false);
      }
      // Only an inherited choice can fall back silently. A draft or existing
      // task needs its exact saved identity or an explicit replacement.
      const draft = btn.closest('#task-detail-content[data-task-id=""]');
      if (draft && !draft._explicitModel && !draft._pendingDraftModel &&
          !options(btn).some(m => m.id === selected && !m.hidden)) {
        const fallback = initialTaskModel(btn);
        if (fallback) {
          selected = fallback.id;
          applyRememberedSettings(btn, fallback, taskScope(project));
          window._setChatCustomSelectValue(btn, selected);
        }
        taskScope(project).label = null;
      }
      btn.dispatchEvent(new CustomEvent("composer-model-options-updated", {
        bubbles: true,
        detail: pickerChoices(btn).filter(model => !model.hidden),
      }));
      btn._ovModelsStale = false;
      if (!current(btn) || needsReplacement(btn)) {
        requireReplacement(btn);
        if (background) {
          if (active === btn) render();
          // The catalog loaded. Retrying cannot restore a deleted selection.
          return true;
        }
        return;
      }
      const value = selected;
      window._setChatCustomSelectValue(btn, value);
      btn.closest("form").querySelector('[name="agent_id"]').value = value;
      sync(btn);
      const selectedModel = current(btn);
      if (
        !btn.hasAttribute('data-remember-task-model') && selectedModel &&
        (!previousModel || key(previousModel) !== key(selectedModel))
      ) {
        // Default can now resolve to another model, or the old selection may
        // have been deleted. Load its overrides without changing the selection
        // or saving empty defaults. The submit handler waits on this promise.
        init(btn);
        const s = state(btn);
        s.initialLoad = false;
        s.selectionPending = null;
        s.failedSave = false;
        s.ready = load(btn);
      }
      if (active === btn) render();
      btn._ovRefreshModels = null;
      if (background) return true;
      const loaded = s.loading ? await s.ready : null;
      if (s.error || (settingsEndpoint(btn) && loaded === undefined)) return;
      return loaded || {
        effort: field(btn)?.value || "",
        tier: tierField(btn)?.value || "",
        modelID: value,
      };
    } catch (error) {
      if (token !== btn._ovCatalogToken || project !== modelProject(btn)) return;
      const task = btn.hasAttribute('data-remember-task-model') && btn.form.dataset.conversationTaskId;
      if (task && !btn.dataset.paneCatalog && !s.catalogError && taskScope(project).catalog && current(btn) && !needsReplacement(btn)) {
        // Keep the current selection and controls when only the refresh failed.
        btn._ovRefreshModels = () => refreshModelCatalog(btn, project, true);
        return;
      }
      if (background) return;
      s.catalogError = error.message;
      // Swarm panes also need a retry, even though they don't update personal preferences.
      if (task || btn.dataset.paneCatalog === 'true') return offerModelRetry(btn, () => refreshModels(btn, true));
      btn.querySelector(".chat-custom-select-label").textContent = "Models unavailable";
      if (active === btn) status.textContent = error.message;
    }
  }
  function showModelPicker(btn) {
    if (!ownerVisible(btn) || btn.disabled) return;
    init(btn);
    active = btn;
    userSwitchedTab = false;
    activeTab = initialTabForCurrentModel();
    search.value = "";
    panel.hidden = false;
    btn.setAttribute("aria-expanded", "true");
    render();
    scrollSelectedIntoView();
    loadFavorites();
    if (btn._ovRefreshModels) btn._ovRefreshModels();
    else if (btn._ovModelsStale) refreshModels(btn);
    search.focus({ preventScroll: true });
    observeOwner();
    const s = state(btn);
    // Keep failed writes for Send recovery. Opening the menu only retries failed reads.
    if (s.error && !s.failedSave) {
      s.ready = s.selectionPending ? loadSelection(btn) : load(btn);
    }
  }
  window.ovModelPicker = {
    knownCatalog:server => serverScope(server).catalog, catalogHTML,
    applyTaskPreference, initialTaskModel, pendingTaskModel, endTaskLoading, taskCatalogOptions, taskCatalogSnapshot, cachedTaskOptions, offerModelRetry,
    applyHandoffModel(btn, server) {
      // A handoff starts with the destination default, independent of its last draft.
      const model = initialTaskModel(btn);
      if (!model) throw Error('No destination model available.');
      state(btn).initialLoad = false;
      state(btn).followHandoffDefault = true;
      applyInitialModel(btn, model, serverScope(server));
    },
    draftControls(btn) {
      const id = state(btn)?.currentKey;
      if (id) return {id, effort: field(btn).value, tier: tierField(btn)?.value || ''};
    },
    restoreDraftSettings(btn, controls) {
      const m = current(btn);
      if (!m) return;
      if (controls?.id === key(m)) {
        state(btn).efforts[controls.id] = controls.effort;
        state(btn).tiers[controls.id] = controls.tier;
      } else applyRememberedSettings(btn, m, taskScope(modelProject(btn)));
      sync(btn);
    },
    preferencesReady(btn) {
      const s = btn && state(btn);
      // A catalog request alone does not invalidate loaded overrides; the
      // captured model key detects any changed Default resolution separately.
      return !!s && !s.initialLoad && !s.loading && !s.error;
    },
    modelKey(btn, modelID) {
      const model = btn && options(btn).find((item) => item.id === modelID);
      return model ? key(model) : "";
    },
    init,
    save,
    close,
    open(btn) {
      if (!ownerVisible(btn) || btn.disabled) return;
      if (btn._ovRetryModels) return btn._ovRetryModels();
      modelMenu(btn).open();
    },
    toggle(btn, event) {
      if (btn._ovRetryModels) return window.ovModelPicker.open(btn);
      if (ownerVisible(btn)) modelMenu(btn).toggle(event);
    },
    destinationLoading(btn) {
      delete btn._ovModels;
      btn._ovRetryModels = btn._ovRefreshModels = null;
      btn._ovModelsStale = false;
      init(btn);
      const s = state(btn);
      s.followHandoffDefault = false;
      s.awaitingTaskControls = false;
      if (s.catalogError && !s.catalogLoading) updateCatalogSendLock(btn, false);
      s.catalogError = "";
      s.loadToken++;
      s.selectionPending = null;
      s.error = "";
      s.permissionError = false;
      s.failedSave = false;
      s.initialLoad = true;
    },
    restore(btn, controls) {
      init(btn);
      const s = state(btn);
      // A cached server list knows the model, but not this task's overrides.
      if (btn.dataset.savedAgent === 'default') {
        if (controls) restoreInheritedModel(btn, controls);
        else s.awaitingTaskControls = true;
      }
      s.ready = load(btn, true);
      return s.ready;
    },
    // A task update already persisted this selection. Do not invoke changed(),
    // which loads preferences and writes the selection back to the server.
    applyTaskModel(btn, value, label, effort = "", tier = "") {
      const s = state(btn), form = btn.closest("form");
      if (!s || s.selectionPending || s.directSavePending || s.failedSave || form.dataset.handoffDestination === "true") return;
      const restoringSavedModel = btn.dataset.savedAgent === value;
      if (btn.hasAttribute('data-remember-task-model')) {
        // A board update can arrive while a newer local edit is debouncing or saving.
        const scope = taskChoices.get(cacheKey(modelProject(btn)));
        const endpoint = settingsEndpoint(btn);
        if (scope?.saves.jobs.has(endpoint) || scope?.saves.saving.has(endpoint)) return;
        if (btn.dataset.savedAgent === value && btn.dataset.savedEffort === effort &&
            btn.dataset.savedTier === tier && btn.dataset.currentValue === value) return;
        // Send recovery compares against the last persisted task, not the user's preference.
        btn.dataset.savedAgent = value;
        btn.dataset.savedEffort = effort;
        btn.dataset.savedTier = tier;
      }
      if (value === 'default' && btn.dataset.savedAgent === 'default') value = inheritedTaskID(btn);
      // An earlier settings response must not restore the old model.
      s.loadToken++;
      s.initialLoad = false;
      s.loading = false;
      s.ready = Promise.resolve();
      s.error = "";
      s.permissionError = false;
      btn.dataset.currentValue = value;
      form.querySelector('[name="agent_id"]').value = value;
      const model = current(btn);
      // Rolling back a rejected replacement must block Send again.
      if (needsReplacement(btn) || (restoringSavedModel && !model)) {
        requireReplacement(btn);
      } else if (model) {
        if (s.catalogError && !s.catalogLoading && !btn._ovModelsStale) {
          s.catalogError = '';
          updateCatalogSendLock(btn, false);
        }
        if (btn.hasAttribute('data-remember-task-model')) s.savedControlsKey = key(model);
        s.efforts[key(model)] = effort;
        s.tiers[key(model)] = tier;
        window._setChatCustomSelectValue(btn, value);
        sync(btn);
      } else {
        // A newly assigned model may not be in this window's catalog yet.
        btn.querySelector(".chat-custom-select-label").textContent = label;
        field(btn).value = "";
        if (tierField(btn)) tierField(btn).value = "";
      }
      if (active === btn) render();
    },
    // Details and the composer share one debounce, including remembered effort and tier.
    selectFromInspector(btn, value) {
      if (!btn?.hasAttribute('data-remember-task-model') || !settingsEndpoint(btn) ||
          !options(btn).some(model => model.id === value)) return;
      window._setChatCustomSelectValue(btn, value);
      btn.closest('form').querySelector('[name="agent_id"]').value = value;
      this.changed(btn, true, true);
      return state(btn).pending;
    },
    changed(btn, manual = false, fromInspector = false) {
      init(btn);
      const s = state(btn);
      if (manual) s.followHandoffDefault = false;
      if (s.catalogError && !s.catalogLoading && !btn._ovModelsStale && current(btn)) {
        s.catalogError = "";
        updateCatalogSendLock(btn, false);
      }
      s.loadToken++;
      s.initialLoad = false;
      s.loading = false;
      s.error = "";
      s.permissionError = false;
      s.failedSave = false;
      sync(btn);

      if (manual && btn.hasAttribute('data-remember-task-model') && current(btn)) {
        applyRememberedSettings(btn, current(btn), taskScope(modelProject(btn)));
        s.ready = save(btn, 'model', fromInspector).catch(() => {});
      } else if (settingsEndpoint(btn)) {
        s.selectionPending = btn.dataset.currentValue;
        s.ready = loadSelection(btn, manual);
      } else save(btn, manual && 'model');
      // Refresh an open menu in place without resetting its search or tab.
      if (active === btn) render();
    },
  };
  manageBtn.onclick = () => {
    const btn = active;
    close(false);
    const navLink = document.querySelector(
      '#appearance-settings-nav [data-nav-base="/providers"], [data-nav-base="/providers"]',
    );
    if (navLink) {
      navLink.click();
      return;
    }
    const project =
      btn?.closest("form")?.querySelector('[name="_project_id"]')?.value ||
      document.getElementById("project-selector")?.value ||
      "";
    const url = project
      ? "/providers?project_id=" + encodeURIComponent(project)
      : "/providers";
    window.location.assign(url);
  };
  panel.onpointerover = (e) => {
    if (e.pointerType === "touch") return;
    if (!e.target.closest(".ov-mp-row"))
      list
        .querySelectorAll("[data-picker-active]")
        .forEach((rowEl) => rowEl.removeAttribute("data-picker-active"));
  };
  search.oninput = () => {
    list.scrollTop = 0;
    render();
  };
  clear.onclick = () => {
    search.value = "";
    render();
    search.focus();
  };
  document.addEventListener(
    "keydown",
    (e) => {
      if (
        !e.defaultPrevented &&
        !e.isComposing &&
        !e.repeat &&
        (usesAppleShortcuts()
          ? e.metaKey && !e.ctrlKey
          : e.ctrlKey && !e.metaKey) &&
        !e.shiftKey &&
        !e.altKey &&
        e.key.toLowerCase() === "m"
      ) {
        const buttons = [
          ...document.querySelectorAll(
            "form.chat-input-container .chat-model-select",
          ),
        ];
        const visible = (btn) =>
          !btn.disabled &&
          btn.getClientRects().length > 0 &&
          getComputedStyle(btn).visibility !== "hidden" &&
          !btn.closest("[inert]");
        const focusedForm = document.activeElement?.closest(
          "form.chat-input-container",
        );
        const workspace = window.taskWorkspace;
        const btn =
          buttons.find(
            (btn) => visible(btn) && btn.closest("form") === focusedForm,
          ) || buttons.find((btn) => visible(btn) && (
            !workspace || !btn.closest('[data-task-pane]') || window.taskWorkspaceFor(btn) === workspace
          ));
        if (
          !btn ||
          (document.querySelector("dialog[open]") &&
            !btn.closest("dialog[open]"))
        )
          return;
        e.preventDefault();
        e.stopPropagation();
        if (active) close(true);
        else window.ovModelPicker.open(btn);
        return;
      }
      if (!active || e.defaultPrevented || e.isComposing || e.keyCode === 229)
        return;
      if (
        e.key === "ArrowRight" &&
        document.activeElement?.closest(".ov-mp-rail")
      ) {
        const firstPick = list.querySelector(".ov-mp-pick");
        if (firstPick) {
          e.preventDefault();
          firstPick.focus({ preventScroll: true });
          window.openVibelyScrollIntoPanel?.(firstPick);
        }
        return;
      }
      if (
        e.key === "ArrowLeft" &&
        document.activeElement?.closest(".ov-mp-list")
      ) {
        const tab =
          railTabs.querySelector('.ov-mp-rail-btn[aria-selected="true"]') ||
          railTabs.querySelector(".ov-mp-rail-btn");
        if (tab) {
          e.preventDefault();
          tab.focus({ preventScroll: true });
        }
        return;
      }
      if (
        e.target.type === "range" ||
        !["ArrowDown", "ArrowUp"].includes(e.key)
      )
        return;
      if (document.activeElement === manageBtn) {
        const tabs = [...railTabs.querySelectorAll(".ov-mp-rail-btn")];
        if (!tabs.length) return;
        e.preventDefault();
        const targetTab = e.key === "ArrowUp" ? tabs[tabs.length - 1] : tabs[0];
        targetTab.focus({ preventScroll: true });
        switchTab(targetTab.dataset.tab, true);
        window.openVibelyScrollIntoPanel?.(targetTab);
        return;
      }
      if (document.activeElement?.closest(".ov-mp-rail-tabs")) {
        const tabs = [...railTabs.querySelectorAll(".ov-mp-rail-btn")];
        if (!tabs.length) return;
        e.preventDefault();
        const i = tabs.indexOf(document.activeElement),
          next =
            e.key === "ArrowDown"
              ? (i + 1) % tabs.length
              : i <= 0
                ? tabs.length - 1
                : i - 1;
        tabs[next].focus({ preventScroll: true });
        switchTab(tabs[next].dataset.tab, true);
        window.openVibelyScrollIntoPanel?.(tabs[next]);
        return;
      }
      const rows = [...list.querySelectorAll(".ov-mp-pick")];
      if (!rows.length) return;
      e.preventDefault();
      const i = rows.indexOf(document.activeElement),
        next =
          e.key === "ArrowDown"
            ? (i + 1) % rows.length
            : i <= 0
              ? rows.length - 1
              : i - 1;
      rows[next].focus({ preventScroll: true });
      if (window.openVibelyScrollIntoPanel)
        window.openVibelyScrollIntoPanel(rows[next]);

    },
    true,
  );
  window.addEventListener("resize", position);
  document.addEventListener(
    "scroll",
    (e) => {
      if (active && !panel.contains(e.target)) position();
    },
    true,
  );
  document.addEventListener("htmx:beforeCleanupElement", (e) => {
    if (active && e.detail?.elt?.contains(active)) close(false);
  });
  // Only the matching successful message can clear the failed picker write.
  document.addEventListener('htmx:afterRequest', ({detail}) => {
    const pending = detail?.requestConfig?.triggeringEvent?._chatSubmissionPayload?.recoverModelSave;
    if (!pending || !detail.successful || detail.xhr?.getResponseHeader('X-Task-Model-Save-Failed') === '1') return;
    const btn = detail.elt.querySelector('.chat-model-select');
    const s = btn && state(btn);
    const failed = s?.failedJob;
    if (!failed || s.pending !== pending) return;
    s.pending = Promise.resolve();
    observeSave(btn, failed, failed.body);
  });
  document.addEventListener(
    "submit",
    (e) => {
      if (e.target.dataset.destinationModelsPending === "true" || e.target.dataset.destinationAttachmentsPending === "true" ||
          e.target._checklistUploadPending?.(e.target._chatNextSubmissionPayload)) {
        e.preventDefault();
        e.stopImmediatePropagation();
        return;
      }
      const btn = e.target.querySelector(".chat-model-select");
      if (!btn || !state(btn)) return;
      if (btn._ovResubmit) {
        // The event owns this snapshot until HTMX starts (or drops) this send.
        e._chatSubmissionPayload = e.target._chatNextSubmissionPayload;
        return;
      }
      const s = state(btn);
      if (btn.hasAttribute('data-remember-task-model')) {
        taskChoices.get(cacheKey(modelProject(btn)))?.saves.flush();
        s.flushOnReady = s.loading && !!s.selectionPending;
      }
      // Wait for the destination write before a successful transfer clears it.
      const server = e.target.querySelector('[data-task-server-switch]');
      const serverSave = server && window.flushTaskServer?.(server.dataset.taskId);
      if (!serverSave && !settingsEndpoint(btn) && !s.catalogLoading && !s.catalogError) return;
      e.preventDefault();
      e.stopImmediatePropagation();
      const submitter = e.submitter;
      const form = e.target;
      const message = form.querySelector('[name="message"]');
      const attachment = form.querySelector('[name="attachment_session_id"]');
      const model = form.querySelector('[name="agent_id"]');
      const effort = form.querySelector('[name="reasoning_effort"]');
      const tier = tierField(btn);
      // The composer temporarily installs a steering fallback payload, then
      // restores the newer draft synchronously. Preserve the selected model
      // and effort too, since either can change while the save completes.
      const capturedEffort =
        form._chatNextSubmissionPayload?.reasoningEffort !== undefined;
      const capturedTier =
        form._chatNextSubmissionPayload?.serviceTier !== undefined;
      const payload = form._captureChatSubmission(
        form._chatNextSubmissionPayload,
      );
      payload.managedModelSelection = !!form.dataset.conversationTaskId;
      // This attempt owns the captured snapshot while settings load. Do not
      // leave it on the form for a later Send if loading or saving fails.
      form._chatNextSubmissionPayload = null;
      const catalogReady = s.catalogLoading ? s.catalogReady : null;
      const catalogAtSubmit = s.catalogReady;
      const catalogSelection = btn.dataset.currentValue;
      const catalogProject = modelProject(btn);
      const snapshotEndpoint = settingsEndpoint(btn);
      const waitingForEffort = (s.loading || !!catalogReady) && !capturedEffort;
      const waitingForTier = (s.loading || !!catalogReady) && !capturedTier;
      const ready = catalogReady || s.ready;
      const pending = s.pending;
      Promise.all([ready, serverSave])
        .then(([loadedEffort]) => {
          if (s.catalogError) throw Error(s.catalogError);
          if (
            catalogReady && (
              !loadedEffort || catalogReady !== s.catalogReady ||
              catalogProject !== modelProject(btn) ||
              (loadedEffort.modelID !== catalogSelection &&
                options(btn).some((m) => m.id === catalogSelection))
            )
          ) throw Error("Model selection changed or could not refresh. Please retry sending.");
          if (waitingForEffort) {
            if (loadedEffort === undefined)
              throw Error("Could not load effort for the selected model.");
            payload.reasoningEffort = loadedEffort.effort;
            if (loadedEffort.modelID) payload.modelID = loadedEffort.modelID;
          }
          if (waitingForTier && loadedEffort)
            payload.serviceTier = loadedEffort.tier;
          return pending.catch(error => {
            // The message owns its captured selection. A failed task autosave
            // must not permanently block Send or replay a stale preference.
            if (!payload.managedModelSelection || !btn.hasAttribute('data-remember-task-model') || error.toastOnly) throw error;
            const failed = s.failedJob;
            if (pending === s.pending && s.failedSave && failed && !payload.fallbackFromSteer &&
                failed.endpoint === snapshotEndpoint && failed.body.get('agent_id') === payload.modelID &&
                failed.body.get('reasoning_effort') === payload.reasoningEffort &&
                failed.body.get('service_tier') === payload.serviceTier) {
              Object.assign(payload.parameters, failed.confirmed);
              if (failed.inherited) payload.parameters.preserve_default = '1';
              payload.recoverModelSave = pending;
            }
          });
        })
        .then(async () => {
          // A steering fallback keeps its original message and model choice.
          // Captures made during loading contain incomplete overrides, even
          // if the catalog already identifies the new model. Default can also
          // resolve to a different model after the capture.
          const effectiveKey = window.ovModelPicker.modelKey(btn, payload.modelID);
          if (
            payload.fallbackFromSteer && (
              payload.modelPreferencesReady === false ||
              (payload.modelID === "default" && payload.effectiveModelKey !== effectiveKey)
            )
          ) {
            if (!snapshotEndpoint || !effectiveKey)
              throw Error("Could not resolve the selected model. Please retry sending.");
            const url = new URL(snapshotEndpoint, window.location.href);
            url.searchParams.set("agent_id", payload.modelID);
            const preferences = await readSettings(url.pathname + url.search, "Could not load preferences for the selected model. Please retry sending.");
            if (
              catalogProject !== modelProject(btn) ||
              effectiveKey !== window.ovModelPicker.modelKey(btn, payload.modelID) ||
              s.catalogLoading || s.catalogError
            ) throw Error("Model changed while loading preferences. Please retry sending.");
            payload.reasoningEffort = preferences.reasoning_effort || "";
            payload.serviceTier = preferences.service_tier || "";
            payload.effectiveModelKey = effectiveKey;
            payload.modelPreferencesReady = true;
          }
          if (btn.dataset.currentValue === payload.modelID && s.error &&
              !(s.failedSave && s.failedJob && !s.permissionError && payload.managedModelSelection)) {
            const error = Error(s.error);
            error.toastOnly = s.permissionError;
            throw error;
          }
          if (server && server.querySelector('[name="server_id"]')?.value !== payload.parameters.server_id)
            throw Error("Server changed. Please retry sending.");
          if (s.catalogError || s.catalogLoading || catalogAtSubmit !== s.catalogReady)
            throw Error("Model selection changed or could not refresh. Please retry sending.");
          if (!form.isConnected) return;
          // A drop can start an upload while model settings are being saved.
          // The submit guard would cancel before HTMX could release this popup.
          if (payload.mini && form._composerSendBlocked?.()) {
            form._chatSubmissionFailed?.(payload);
            return;
          }
          const draft = message?.value;
          const draftAttachments = attachment?.value;
          const draftModel = model?.value;
          const draftEffort = effort?.value;
          const draftTier = tier?.value;
          form._chatNextSubmissionPayload = payload;
          if (message) message.value = payload.message;
          if (attachment) attachment.value = payload.attachmentSessionID;
          if (model) model.value = payload.modelID;
          if (effort) effort.value = payload.reasoningEffort;
          if (tier) tier.value = payload.serviceTier || "";
          const managedSelection = el("input");
          managedSelection.type = "hidden";
          managedSelection.name = "model_selection_managed";
          managedSelection.value = "1";
          form.append(managedSelection);
          btn._ovResubmit = true;
          try {
            // Model settings may finish loading after polling replaces the
            // send button. Only reuse a submitter still owned by this form.
            // Older desktop WebViews use the composer's synthetic-submit path.
            if (typeof form.requestSubmit === "function") {
              const liveSubmitter =
                submitter?.form === form && submitter.type === "submit"
                  ? submitter
                  : form.querySelector(
                      'button[type="submit"],input[type="submit"]',
                    );
              form.requestSubmit(liveSubmitter || undefined);
            } else {
              form.dispatchEvent(
                new Event("submit", { bubbles: true, cancelable: true }),
              );
            }
          } finally {
            // Queued sends retain the snapshot on their triggering event.
            // Clear the temporary handoff even when submission fails or is
            // cancelled, without clearing a newer submission's snapshot.
            if (form._chatNextSubmissionPayload === payload)
              form._chatNextSubmissionPayload = null;
            btn._ovResubmit = false;
            managedSelection.remove();
            if (message) message.value = draft;
            if (attachment) attachment.value = draftAttachments;
            if (model) model.value = draftModel;
            if (effort) effort.value = draftEffort;
            if (tier) tier.value = draftTier;
          }
        })
        .catch((err) => {
          if (!err.toastOnly && !(s.failedSave && pending === s.pending && err.message === s.error)) {
            window.ovModelPicker.open(btn);
            status.textContent = err.message;
          }
          form._chatSubmissionFailed?.(payload);
        });
    },
    true,
  );
})();

})();
