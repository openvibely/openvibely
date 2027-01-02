(() => {
  const root = document.querySelector("[data-permissions]");
  if (!root || root.initialized) return;
  root.initialized = true;
  const $ = (s) => root.querySelector(s),
    popup = $(".cp-popup"),
    project = $("[data-project]"),
    routing = root.dataset.view === "Routing",
    table = $("[data-table]"),
    save = $("[data-save]") || $(".settings-footer .btn-primary"),
    cancel = $("[data-cancel]"),
    error = $("[role=alert]"),
    status = $("[role=status]"),
    search = $("[type=search]"),
    sort = $("[data-sort]"),
    bulk = $("[data-bulk]");
  function el(tag, text, cls) {
    const node = document.createElement(tag);
    if (text != null) node.textContent = text;
    if (cls) node.className = cls;
    return node;
  }
  function button(text, click, cls = "btn btn-sm btn-ghost") {
    const b = el("button", text, cls);
    b.type = "button";
    b.onclick = click;
    return b;
  }
  // Keep growing lists and validation messages inside the viewport.
  const popupSize = new ResizeObserver(() => {
    if (!popup.matches(":popover-open")) return;
    const rect = popup.getBoundingClientRect();
    if (rect.bottom > innerHeight - 8)
      popup.style.top = Math.max(6, innerHeight - rect.height - 8) + "px";
    if (rect.right > innerWidth - 8)
      popup.style.left = Math.max(6, innerWidth - rect.width - 8) + "px";
  });
  popupSize.observe(popup);
  function show(anchor, ...nodes) {
    popup.trigger = anchor;
    popup.replaceChildren(...nodes);
    if (!popup.matches(":popover-open")) popup.showPopover();
    const rect = anchor.getBoundingClientRect();
    popup.style.left =
      Math.max(6, Math.min(rect.left, innerWidth - popup.offsetWidth - 8)) +
      "px";
    const height = popup.offsetHeight;
    popup.style.top =
      Math.max(
        6,
        Math.min(
          innerHeight - height - 8,
          rect.bottom + height > innerHeight && rect.top > height
            ? rect.top - height
            : rect.bottom + 4,
        ),
      ) + "px";
    popup.querySelector("button,input,select")?.focus({ preventScroll: true });
    popup.scrollTop = 0;
    popup.onkeydown = (e) => {
      if (e.key === "Escape") {
        e.preventDefault();
        popup.hidePopover();
        anchor.focus({ preventScroll: true });
      }
    };
  }
  const url =
    "/channels/access?project_id=" +
    encodeURIComponent(project.value) +
    (routing ? "&view=routing" : "");
  const original = new Map(),
    selected = new Set();
  let accounts = [],
    provider = "",
    catalog = {},
    policies = [],
    busy = false;
  const names = {
    github: "GitHub",
    x: "X",
    email: "Email",
    slack: "Slack",
    telegram: "Telegram",
    discord: "Discord",
    webhook: "Webhook",
  };
  const actions = { off: "Off", merge: "Auto-merge", create_pr: "Create PR" },
    dest = { off: "Off", chat: "Chat", task: "Task" },
    priorities = { 1: "Low", 2: "Normal", 3: "High", 4: "Urgent" };
  const changes = () =>
    accounts.filter((a) => JSON.stringify(a) !== original.get(a.ID));
  const close = () => popup.hidePopover();
  function page(view, id = project.value) {
    return (
      (view === "routing" ? "/channels/routing" : "/channels/permissions") +
      "?project_id=" +
      encodeURIComponent(id) +
      (view === "access"
        ? "&view=access"
        : view === "routing"
          ? ""
          : "&tab=" + view)
    );
  }
  function leave(url) {
    if (!changes().length || confirm("Discard unsaved changes?")) {
      original.clear();
      accounts = [];
      location.assign(url);
      return true;
    }
    return false;
  }
  const initial = project.value;
  project.onchange = () => {
    if (!leave(page(routing ? "routing" : "access"))) project.value = initial;
  };
  for (const b of root.querySelectorAll(".cp-tabs button")) {
    const key = b.textContent.toLowerCase();
    b.setAttribute("aria-pressed", key === "access");
    if (key !== "access") b.onclick = () => leave(page(key));
  }
  const join = $(".join");
  join.hidden = true;
  search.placeholder = routing ? "Search rules..." : "Search accounts...";
  function select(values, current, update, missingLabel) {
    const s = el("select", null, "select select-sm select-bordered");
    for (const [key, label] of Object.entries(values))
      s.add(new Option(label, key));
    if (current && !Object.hasOwn(values, current)) {
      const missing = new Option(missingLabel ?? current, current);
      missing.disabled = !!missingLabel;
      s.add(missing);
    }
    if (current === undefined) {
      const mixed = new Option("Mixed");
      mixed.disabled = true;
      s.prepend(mixed);
      s.selectedIndex = 0;
    } else s.value = current;
    s.onchange = () => update(s.value);
    return s;
  }
  function check(value, fn, label) {
    const c = el("input", null, "checkbox checkbox-sm cp-check");
    c.type = "checkbox";
    c.checked = value;
    c.setAttribute("aria-label", label);
    c.onchange = () => {
      fn(c.checked);
      draw();
    };
    return c;
  }
  function menu(anchor, items, current, fn) {
    show(
      anchor,
      ...Object.entries(items).map(([key, value]) =>
        button(
          value,
          () => {
            close();
            fn(key);
            draw();
          },
          "btn btn-sm btn-ghost w-full " +
            (current === key ? "btn-active" : ""),
        ),
      ),
    );
  }
  function line(label, control) {
    const l = el("label", null, "cp-line");
    l.append(el("span", label), control);
    return l;
  }
  function field(label, value, fn) {
    const b = fn
      ? button("", () => fn(b), "cp-field")
      : el("div", null, "text-xs");
    b.append(
      el("small", label, "block opacity-70 mb-1 text-xs"),
      el("span", value),
    );
    return b;
  }
  function stage(fn) {
    return button(
      "Done",
      () => {
        fn();
        close();
        draw();
      },
      "btn btn-sm btn-primary",
    );
  }
  function sources(a) {
    const acc = policies
      .find((p) => p.provider === a.Provider)
      ?.accounts?.find((x) => x.id === a.ID);
    const choices = {};
    for (const key of ["inbound.channel", "inbound.chat", "inbound.user"]) {
      const value = acc?.values[key];
      for (const { id } of value?.members || []) {
        const name = value.destination_names?.[id];
        choices[id] = name ? (key === "inbound.channel" ? "#" : "") + name + " · " + id : id;
      }
    }
    return choices;
  }
  function sourceName(a, r) {
    return (
      (r.Source && (sources(a)[r.Source] || r.Source)) ||
      { webhook: "All requests", email: "Inbox", x: "Mentions" }[a.Provider] ||
      (a.Routes.length > 1 ? "All other messages" : "All messages")
    );
  }
  const specific = (a) => ["discord", "telegram", "slack"].includes(a.Provider);
  function sourceError(provider, value) {
    if (provider === "slack" && !/^[CGU][A-Z0-9]+$/.test(value))
      return "Enter a Slack channel ID (C or G) or a user ID (U) for direct messages.";
    // Compare as integers without rounding long IDs through JavaScript Number.
    if (
      provider === "discord" &&
      (!/^[1-9]\d{0,19}$/.test(value) ||
        BigInt.asUintN(64, BigInt(value)).toString() !== value)
    )
      return "Enter a numeric Discord channel or user ID.";
    if (provider === "telegram") {
      const [chat, topic] = value.split(":");
      if (
        !/^-?[1-9]\d{0,18}$/.test(chat) ||
        BigInt.asIntN(64, BigInt(chat)).toString() !== chat ||
        (topic !== undefined &&
          (!/^-[0-9]+:[1-9]\d{0,9}$/.test(value) || Number(topic) >= 2 ** 31))
      )
        return "Enter a numeric Telegram chat ID, optionally followed by a topic ID (e.g. -1001234567890:42).";
    }
    return "";
  }
  function sourceEditor(b, a, r) {
    const choices = sources(a);
    if (r && !r.Source) choices[""] = "All other messages";
    choices["*"] = "Enter ID";
    const id = el("input", null, "input input-sm input-bordered w-full");
    id.placeholder = "Channel or chat ID";
    id.value = r?.Source || "";
    const msg = el("div", "", "text-error text-xs");
    msg.role = "alert";
    id.oninput = () => (msg.textContent = "");
    const mode = select(
      choices,
      Object.hasOwn(choices, id.value) ? id.value : "*",
      (k) => {
        id.hidden = k !== "*";
        msg.textContent = "";
      },
    );
    id.hidden = mode.value !== "*";
    const nodes = [line("Source", mode), id, msg, stage(() => {})];
    nodes.at(-1).onclick = () => {
      const value = mode.value === "*" ? id.value.trim() : mode.value;
      if (mode.value === "*") {
        msg.textContent = sourceError(a.Provider, value);
        if (msg.textContent) return;
      }
      if (a.Routes.some((x) => x !== r && x.Source === value)) {
        msg.textContent = "Choose a unique source.";
        return;
      }
      if (r) {
        // A specific source never replaces the default for other conversations.
        if (!r.Source && value) a.Routes.unshift(structuredClone(r));
        // A different source is a new rule on the server. Submit the choice,
        // never a URL, so a copied upstream is checked against the current fork.
        if (value !== r.Source && r.Auto === "create_pr" && !r.AutoPRTarget) {
          const saved = r.Defaults.auto_pr_target_url;
          r.AutoPRTarget = saved ? "upstream:" + saved.split("/").slice(-2).join("/") : repositoryChoice(r);
        }
        r.Source = value;
      } else a.Routes.push(newRule(a, value));
      close();
      draw();
    };
    if (r && r.Source)
      nodes.push(
        button(
          "Remove rule",
          () => {
            a.Routes.splice(a.Routes.indexOf(r), 1);
            close();
            draw();
          },
          "btn btn-sm btn-ghost text-error",
        ),
      );
    show(b, ...nodes);
  }
  function agentLabel(id) {
    if (!id) return "Default";
    return Object.hasOwn(catalog.agents, id) ? catalog.agents[id] : "Unavailable";
  }
  function taskEditor(b, rules, webhook) {
    if (
      rules.length > 1 &&
      !confirm(
        "Start from the first selected rule? Done will replace task settings on all selected rules.",
      )
    )
      return;
    const r = structuredClone(rules[0]),
      d = r.Defaults,
      nodes = [];
    function input(title, obj, key, placeholder = "", multi = false) {
      const i = el(
        multi ? "textarea" : "input",
        null,
        multi
          ? "textarea textarea-bordered w-full text-xs"
          : "input input-sm input-bordered w-full",
      );
      i.value = obj[key] || "";
      i.placeholder = placeholder;
      i.oninput = () => (obj[key] = i.value);
      nodes.push(line(title, i));
    }
    input("Task name", r, "Title", webhook ? "{{summary}}" : "{{message}}");
    input("Prompt", r, "Prompt", webhook ? "{{summary}}" : "{{message}}", true);
    if (webhook) input("Instructions", r, "Instructions", "Optional", true);
    input("Goal", d, "goal", "Optional", true);
    nodes.push(
      line(
        "Category",
        select(
          { active: "Active", backlog: "Backlog" },
          d.category || "active",
          (v) => (d.category = v),
        ),
      ),
      line(
        "Priority",
        select(priorities, r.Priority || 2, (v) => (r.Priority = +v)),
      ),
      line(
        "Agent",
        select(
          { "": "Default", ...catalog.agents },
          r.Agent,
          (v) => (r.Agent = v),
          agentLabel(r.Agent),
        ),
      ),
      line(
        "Model",
        select(
          { "": "Default", auto: "Auto", ...catalog.models },
          d.agent_id === "default" ? "" : d.agent_id || "",
          (v) => (d.agent_id = v),
          catalog.saved_models?.[d.agent_id] || "Unavailable",
        ),
      ),
    );
    input("Tag", d, "tag");
    if (webhook && !d.swarm)
      nodes.push(
        line(
          "Delegate workers",
          check(
            !!d.delegate_workers,
            (v) => (d.delegate_workers = v),
            "Delegate workers",
          ),
        ),
      );
    nodes.push(
      stage(() => {
        for (const x of rules) {
          const { git_auto_trigger, auto_pr_target_url } = x.Defaults;
          for (const key of [
            "Title",
            "Prompt",
            "Agent",
            "Priority",
            "Instructions",
            "Defaults",
          ])
            x[key] = structuredClone(r[key]);
          x.Defaults.git_auto_trigger = git_auto_trigger;
          x.Defaults.auto_pr_target_url = auto_pr_target_url;
        }
      }),
    );
    show(b, ...nodes);
  }
  function repositoryChoice(rule) {
    if (rule.AutoPRTarget) return rule.AutoPRTarget;
    const saved = rule.Defaults.auto_pr_target_url;
    return saved == null ? "inherit" : saved === "" ? "project" : "upstream";
  }
  function gitEditor(b, rules) {
    // Undefined means mixed. An empty branch explicitly selects the project default.
    function shared(read) {
      const first = read(rules[0]);
      return rules.every((r) => read(r) === first) ? first : undefined;
    }
    const getAction = (r) => r.Auto || "off",
      getTrigger = (r) => r.Defaults.git_auto_trigger || "completion";
    const pinned = shared((r) => r.Defaults.auto_pr_target_url || "");
    let repository = shared(repositoryChoice);
    if (repository === "upstream" && !pinned) repository = undefined;
    let action = shared(getAction),
      branch = shared((r) => r.Branch),
      trigger = shared(getTrigger);
    function render() {
      const nodes = Object.entries(actions).map(([k, v]) =>
        button(
          v,
          () => {
            action = k;
            render();
          },
          "btn btn-sm btn-ghost w-full " + (action === k ? "btn-active" : ""),
        ),
      );
      if (action === undefined)
        nodes.unshift(el("small", "Mixed actions", "opacity-70"));
      if (action !== "off") {
        nodes.push(
          line(
            "Trigger",
            select(
              {
                completion: "Successful completion",
                goal_achieved: "Goal achieved",
              },
              trigger,
              (v) => (trigger = v),
            ),
          ),
        );
        if (action === "create_pr") {
          const choices = {
            inherit: "Project default",
            project: "Project repository",
            upstream: "Upstream parent",
          };
          if (repository?.startsWith("upstream:"))
            choices[repository] = repository.slice("upstream:".length);
          const picker = select(choices, repository, (v) => (repository = v));
          nodes.push(line("Repository", picker));
          window.ovGitTargets({
            project: () => project.value,
            select: picker,
            saved: () => pinned,
            signal: controller.signal,
          })();
        }
        const branches = catalog.branches || [];
        if (branches.length)
          nodes.push(
            line(
              "Branch",
              select(
                {
                  "": "Project default",
                  ...Object.fromEntries(branches.map((x) => [x, x])),
                },
                branch,
                (v) => (branch = v),
              ),
            ),
          );
        else {
          const i = el("input", null, "input input-sm input-bordered");
          i.value = branch ?? "";
          i.placeholder =
            branch === undefined ? "Mixed targets" : "Project default";
          i.oninput = () => {
            branch = i.value.trim();
            i.placeholder = "Project default";
          };
          nodes.push(line("Branch", i));
          if (branch === undefined)
            nodes.push(
              button("Use project default", () => {
                branch = "";
                render();
              }),
            );
        }
      }
      nodes.push(
        stage(() => {
          for (const r of rules) {
            if (action !== undefined && action !== getAction(r)) {
              r.Auto = action;
              if (action === "off") r.Branch = "";
              if (action !== "create_pr") {
                delete r.AutoPRTarget;
                delete r.Defaults.auto_pr_target_url;
              } else r.AutoPRTarget = repository ?? "inherit";
            }
            if (getAction(r) === "off") continue;
            if (action === "create_pr" && repository !== undefined && repository !== repositoryChoice(r))
              r.AutoPRTarget = repository;
            if (branch !== undefined) r.Branch = branch;
            if (trigger !== undefined && trigger !== getTrigger(r))
              r.Defaults.git_auto_trigger = trigger;
          }
        }),
      );
      show(b, ...nodes);
    }
    render();
  }
  function newRule(a, source = "") {
    return {
      Source: source,
      Destination: source ? "off" : a.Provider === "webhook" ? "task" : "chat",
      Title: "",
      Prompt: "",
      Instructions: "",
      Priority: 2,
      Agent: "",
      Defaults: {},
      Auto: "off",
      Branch: "",
    };
  }
  function reset(rows) {
    selected.clear();
    original.clear();
    accounts = rows;
    for (const a of accounts) {
      a.Routes ??= [];
      if (routing && !a.Routes.some((x) => !x.Source))
        a.Routes.unshift(newRule(a));
      original.set(a.ID, JSON.stringify(a));
    }
    draw();
  }
  function accessMenu(b, list) {
    menu(
      b,
      list.every((a) => a.Enabled)
        ? { yes: "Enabled", no: "Disabled" }
        : { no: "Disabled" },
      list.length === 1 ? (list[0].Active ? "yes" : "no") : "",
      (v) => {
        for (const a of list) {
          a.Active = v === "yes";
          if (!a.Active) a.Default = false;
        }
      },
    );
  }
  function destination(b, list) {
    const modes = { ...dest };
    if (list.some(({ a }) => a.Provider === "webhook")) delete modes.chat;
    menu(b, modes, list.length === 1 ? list[0].r.Destination : "", (v) => {
      for (const { r } of list) r.Destination = v;
    });
  }
  function canEditAccess(a) {
    return a.Provider !== "github" && (a.Enabled || a.Active);
  }
  function draw() {
    const rows = accounts
      .flatMap((a) =>
        (routing ? a.Routes : [null]).map((r) => ({ a, r, key: r || a })),
      )
      .filter(
        ({ a, r }) =>
          (!provider || provider === a.Provider) &&
          [a.Name, a.Provider, r?.Source, r?.Destination, r?.Branch]
            .join(" ")
            .toLowerCase()
            .includes(search.value.toLowerCase()),
      )
      .sort(
        (x, y) =>
          (sort.selectedIndex === 2 &&
            x.a.Provider.localeCompare(y.a.Provider)) ||
          (sort.selectedIndex === 1 ? -1 : 1) *
            x.a.Name.localeCompare(y.a.Name),
      );
    const editable = rows.filter(({ a }) => canEditAccess(a)),
      picked = editable.filter((x) => selected.has(x.key));
    table.replaceChildren();
    const header = el("div", null, "cp-row");
    header.append(
      check(
        !!editable.length && editable.length === picked.length,
        (v) => {
          for (const x of editable)
            v ? selected.add(x.key) : selected.delete(x.key);
        },
        "Select all",
      ),
      el("span", "Account"),
    );
    table.append(header);
    for (const { a, r, key } of rows) {
      const row = el("div", null, "cp-row"),
        name = el("div"),
        cells = el("div", null, "cp-fields"),
        locked = a.Provider === "github";
      name.append(
        el("strong", a.Name || a.Provider),
        el(
          "div",
          names[a.Provider] + (a.Enabled ? "" : " · Disabled globally"),
          "text-xs opacity-70",
        ),
      );
      const warning = catalog.warnings?.[a.ID];
      if (warning?.connection_status)
        name.append(el("div", warning.connection_status, warning.unavailable ? "text-xs text-error" : "text-xs text-warning"));
      row.append(
        !canEditAccess(a)
          ? el("span")
          : check(
              selected.has(key),
              (v) => (v ? selected.add(key) : selected.delete(key)),
              a.Name,
            ),
        name,
        cells,
      );
      table.append(row);
      if (!routing) {
        cells.append(
          field(
            "Project access",
            a.Active ? "Enabled" : "Disabled",
            canEditAccess(a) ? (b) => accessMenu(b, [a]) : null,
          ),
        );
        if (locked) {
          cells.append(field("Project default", a.Active ? "✓" : "—"));
          name.append(
            el("div", "Linked in Project Settings", "text-xs opacity-70"),
          );
        } else if (a.Provider === "webhook")
          cells.append(field("Project default", "—"));
        else {
          const box = check(
            a.Default,
            (v) => {
              if (v)
                for (const x of accounts)
                  if (x.Provider === a.Provider) x.Default = false;
              a.Default = v;
            },
            a.Name + " project default",
          );
          box.disabled = !a.Active || !a.Enabled;
          const block = field("Project default", "");
          block.append(box);
          cells.append(block);
        }
        continue;
      }
      const task = r.Destination === "task";
      cells.append(
        field(
          "Source",
          sourceName(a, r),
          specific(a) ? (b) => sourceEditor(b, a, r) : null,
        ),
        field("Destination", dest[r.Destination], (b) =>
          destination(b, [{ a, r }]),
        ),
        field(
          "Task",
          task
            ? `${agentLabel(r.Agent)} · ${priorities[r.Priority] || "Normal"}`
            : "—",
          task ? (b) => taskEditor(b, [r], a.Provider === "webhook") : null,
        ),
        field(
          "Git",
          task
            ? actions[r.Auto || "off"] + (r.Branch ? " → " + r.Branch : "")
            : "—",
          task ? (b) => gitEditor(b, [r]) : null,
        ),
      );
    }
    if (!rows.length)
      table.append(
        el(
          "p",
          project.value
            ? routing
              ? "No matching accounts. Enable project access in Permissions."
              : "No matching accounts."
            : "Choose a project.",
          "py-4 opacity-70",
        ),
      );
    $("[data-count]").textContent =
      rows.length +
      " of " +
      accounts.reduce((n, a) => n + (routing ? a.Routes.length : 1), 0);
    bulk.replaceChildren();
    bulk.hidden = !picked.length;
    $("[data-normal]").hidden = !!picked.length;
    if (picked.length) {
      bulk.append(el("span", picked.length + " selected"));
      if (routing) {
        bulk.append(
          button("Destination", (e) => destination(e.currentTarget, picked)),
        );
        if (picked.every((x) => x.r.Destination === "task")) {
          const webhook = picked[0].a.Provider === "webhook";
          if (
            picked.every(
              (x) =>
                (x.a.Provider === "webhook") === webhook && !x.r.Defaults.swarm,
            )
          ) {
            bulk.append(
              button("Task", (e) =>
                taskEditor(
                  e.currentTarget,
                  picked.map((x) => x.r),
                  webhook,
                ),
              ),
            );
          }
          bulk.append(
            button("Git", (e) =>
              gitEditor(
                e.currentTarget,
                picked.map((x) => x.r),
              ),
            ),
          );
        }
      } else
        bulk.append(
          button("Project access", (e) =>
            accessMenu(
              e.currentTarget,
              picked.map((x) => x.a),
            ),
          ),
        );
      bulk.append(
        button("Clear", () => {
          selected.clear();
          draw();
        }),
      );
    }
    save.hidden = cancel.hidden = !changes().length;
    save.disabled = busy;
  }
  if (routing) {
    const add = button(
      "Add rule",
      () => {
        const eligible = accounts.filter(specific);
        if (!eligible.length) {
          status.textContent =
            "Enable a Slack, Discord or Telegram account to add a source.";
          return;
        }
        show(
          add,
          ...eligible.map((a) =>
            button(a.Name, (b) => sourceEditor(add, a, null)),
          ),
        );
      },
      "btn btn-sm",
    );
    join.after(add);
  }
  search.oninput = sort.onchange = draw;
  const filters = $("[data-filters]");
  filters.onclick = () =>
    menu(filters, { "": "All providers", ...names }, provider, (v) => {
      provider = v;
      filters.classList.toggle("btn-active", !!v);
    });
  cancel.onclick = () => {
    error.textContent = status.textContent = "";
    reset([...original.values()].map((s) => JSON.parse(s)));
  };
  async function request(payload) {
    const res = await fetch(
      url,
      payload
        ? {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(payload),
          }
        : {},
    );
    const data = await res.json();
    if (!res.ok) throw Error(data.message || "Unable to load accounts");
    return data;
  }
  save.onclick = async () => {
    busy = true;
    root.inert = true;
    error.textContent = "";
    status.textContent = "Saving…";
    try {
      const result = await request(changes());
      status.textContent = result.warning || "Changes saved";
      catalog.warnings = result.warnings;
      reset(result.accounts);
    } catch (e) {
      error.textContent = e.message;
      status.textContent = "";
    } finally {
      root.inert = busy = false;
      save.disabled = false;
    }
  };
  const dirty = () => root.isConnected && (busy || changes().length > 0);
  root.permissionDraftForCopy = () =>
    dirty() ? JSON.stringify(changes(), null, 2) : "";
  root.confirmLeave = async () => {
    if (!dirty()) return true;
    if (busy || !(await window.openVibelyConfirm("Discard unsaved changes?")))
      return false;
    cancel.click();
    return true;
  };
  const controller = new AbortController(),
    options = { capture: true, signal: controller.signal };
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
    "beforeunload",
    (e) => {
      if (dirty()) {
        e.preventDefault();
        e.returnValue = "";
      }
    },
    options,
  );
  window.addEventListener(
    "htmx:beforeRequest",
    (e) => {
      if (
        e.detail.target?.id === "main-content" &&
        dirty() &&
        (busy || !confirm("Discard unsaved changes?"))
      ) {
        e.preventDefault();
        e.stopImmediatePropagation();
      }
    },
    options,
  );
  async function load() {
    if (!project.value) {
      draw();
      return;
    }
    catalog = await request();
    if (routing) {
      const resp = await fetch(
        "/channels/permissions?provider=available&project_id=" +
          encodeURIComponent(project.value),
      );
      if (resp.ok) policies = await resp.json();
    }
    reset(catalog.accounts);
  }
  load().catch((e) => (error.textContent = e.message));
})();
