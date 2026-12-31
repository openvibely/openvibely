// Task-scoped state outlives a particular HTMX composer. Task IDs include
// their remote server prefix. Each signed-in document owns its own cache.
(() => {
    'use strict';
    const cache = new Map();
    const threadSelector = '#task-thread-view, [data-task-thread-view]';
    const messagesSelector = ':is(#task-thread-messages, [data-thread-role="task-thread-messages"])';
    const empty = {items: [], collapsed: false, revision: 0};
    const uid = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, '0')).join('');
    const checklistEndpoint = s => `/tasks/${encodeURIComponent(s.id)}/checklist?project_id=${encodeURIComponent(s.project)}`;
    function state(id) {
        if (!cache.has(id)) cache.set(id, {id, base: empty, view: empty, edits: [], selected: '', version: 0, hosts: new Set()});
        // Bound retained text when paging through many long audits. Never evict
        // mounted panes, a pending write or the context of an in-flight send.
        if (cache.size > 64) {
            for (const [key, entry] of cache) {
                if (key !== id && !entry.hosts.size && !entry.edits.length && entry.sending === undefined) cache.delete(key);
                if (cache.size <= 64) break;
            }
        }
        return cache.get(id);
    }
    // Upload groups identify immutable files. Legacy items only have attachment names.
    function itemKey(item) {
        return JSON.stringify([item.content, item.note || '', item.file_group || item.attachments || []]);
    }
    // Rebase operations, never an old whole snapshot, on another client's save.
    function apply(view, op) {
        const next = {...view};
        if (op.add) {
            const seen = new Set(view.items.map(itemKey));
            next.items = view.items.slice();
            for (const item of op.add) {
                const key = itemKey(item);
                if (seen.has(key)) continue;
                seen.add(key);
                next.items.push(item);
            }
            next.collapsed = false;
        }
        if (op.remove) next.items = view.items.filter(i => i.id !== op.remove);
        if ('collapsed' in op) next.collapsed = op.collapsed;
        return next;
    }
    // Selection belongs to this document's draft, never the shared snapshot.
    function fileCount(item) {
        // Legacy references already belong to the task and aren't sent as new files.
        return item?.file_group ? item.attachments?.length || 0 : 0;
    }
    function selectItem(s, id) {
        s.selected = id;
        s.version++;
        for (const host of s.hosts) host.render();
    }
    function refresh(s) {
        s.view = s.edits.reduce(apply, s.base);
        if (s.selected && !s.view.items.some(item => item.id === s.selected)) return selectItem(s, '');
        for (const host of s.hosts) host.render();
    }
    function receive(id, snapshot) {
        if (!id) return;
        const s = state(id);
        if (snapshot.revision < s.base.revision) return;
        if (s.ready && snapshot.revision === s.base.revision) return;
        s.ready = true;
        snapshot.items ||= [];
        s.base = snapshot;
        if (s.flight?.mutation === snapshot.mutation) s.flight.committed = true;
        refresh(s);
        if (!s.timer && !s.error) flush(s);
    }
    function edit(s, op, debounce = false) {
        if (op.remove) {
            const group = s.view.items.find(item => item.id === op.remove)?.file_group;
            if (group && !s.view.items.some(item => item.file_group === group && item.id !== op.remove)) {
                // Keep the queue slot until any in-flight prefix is acknowledged.
                // Retain the delete in case the server already committed the upload.
                const pending = s.edits.find(edit => edit.sessionID && edit.add[0].file_group === group);
                if (pending) {
                    delete pending.sessionID;
                    delete pending.add;
                }
            }
        }
        s.edits.push(op);
        s.error = false;
        refresh(s);
        clearTimeout(s.timer);
        s.timer = null;
        if (debounce) s.timer = setTimeout(() => { s.timer = null; flush(s); }, 320);
        else flush(s);
    }
    async function flush(s) {
        if (s.busy || !s.edits.length || s.timer) return;
        s.busy = true;
        s.error = false;
        // Each save can promote one completed upload to private checklist storage.
        let count = 0, upload;
        for (const op of s.edits) {
            if (op.sessionID) {
                if (upload) break;
                upload = op;
            }
            count++;
        }
        const view = count === s.edits.length ? s.view : s.edits.slice(0,count).reduce(apply,s.base);
        const mutation = uid();
        s.flight = {mutation};
        try {
            const group = upload?.add[0].file_group;
            const promote = group && view.items.some(i => i.file_group === group) && !s.base.items.some(i => i.file_group === group);
            const options = {
                method:'POST', allowReplay:true, read:r => r.json(), headers:{'Content-Type':'application/json'},
                body:JSON.stringify({items:view.items, collapsed:view.collapsed, revision:view.revision, mutation,
                    attachment_session_id:promote ? upload.sessionID : undefined})
            };
            if (promote) options.timeoutMs = options.deadlineMs = 120000;
            const reply = await window.openVibelyHTTP(checklistEndpoint(s), options);
            if (reply.mutation === mutation) s.flight.committed = true;
            if (reply.revision >= s.base.revision) s.base = reply;
        } catch {
            // A rejected upload removed during this request no longer needs a retry.
            const discarded = upload && !upload.sessionID;
            s.error = !s.flight.committed && !discarded;
        } finally {
            if (s.flight.committed) s.edits.splice(0,count);
            delete s.flight;
            s.busy = false;
            refresh(s);
            if (!s.error) flush(s);
        }
    }
    function quote(text, message) {
        return '> Quoted context\n> ' + text.trim().replace(/\r?\n/g, '\n> ') + '\n\n' + message;
    }
    function capture(form, snapshot) {
        if (snapshot.mini || snapshot.checklistCaptured || !form.previousElementSibling?.matches('ov-task-checklist')) return;
        snapshot.checklistCaptured = true;
        const s = form.previousElementSibling?.store;
        if (!s?.selected) return;
        const item = s.view.items.find(i => i.id === s.selected);
        if (!item) return;
        // Repeated steering clicks share an identity even while the first send owns the quote.
        if (snapshot.submitIntent === 'steer') snapshot.steerChecklist = [snapshot.message, item.id, item.file_group];
        if (s.sending === s.version) return;
        if (item.file_group) {
            snapshot.parameters.checklist_item = item.id;
            snapshot.parameters.checklist_group = item.file_group;
        }
        const files = !item.file_group && item.attachments?.length ? 'Task attachments: ' + item.attachments.join(', ') : '';
        snapshot.checklist = {task: s.id, item: item.id, version: s.version, instruction: snapshot.message};
        snapshot.message = quote([item.content, item.note, files].filter(Boolean).join('\n'), snapshot.message);
    }
    function started(payload) {
        const c = payload?.checklist;
        if (c) state(c.task).sending = c.version;
    }
    function clearMovedSelection(task) {
        const source = cache.get(task);
        if (source?.selected) selectItem(source, '');
    }
    function complete(payload, success, request) {
        const url = request?.getResponseHeader?.('X-Task-Handoff-URL');
        const moved = url && decodeURIComponent(url.split('/tasks/')[1].split('?')[0]);
        // A popup sends its own quote, so it has no checklist snapshot. Retire
        // the source selection even if the destination rejected the message.
        if (moved && payload?.moveQuote) clearMovedSelection(payload.moveQuote.task);
        if (!success && payload?.moveQuote) {
            const {task: source, ...draft} = payload.moveQuote;
            const task = moved || source;
            const sessionID = moved ? request.getResponseHeader('X-Task-Handoff-Session') : draft.sessionID;
            if (sessionID || !draft.sessionID) {
                state(task).failedQuote = {...draft, sessionID,
                    attachments:draft.attachments.map(file => ({...file, session_id:sessionID}))};
                window.showToast?.('Message not accepted. Reopen the same sparkle to retry.', 'error');
            }
            return;
        }
        if (!success && payload?.mini) miniSendFailed(payload.mini);
        const c = payload?.checklist;
        if (!c) return;
        const s = state(c.task);
        if (s.sending === c.version) delete s.sending;
        if (s.version !== c.version || s.selected !== c.item) return;
        if (moved && !success) {
            // The task moved but the message was rejected. Restore only the ID
            // alongside the recovered draft, using the destination's own files.
            const target = state(moved);
            if (!target.ready || target.view.items.some(item => item.id === c.item)) selectItem(target, c.item);
        }
        if (success || moved) selectItem(s, '');
    }
    window.ovTaskChecklist = {receive, capture, started, complete, clearMovedSelection};
    const css = document.createElement('style');
    css.textContent = `
    ov-task-checklist,.ov-mini {--accent:var(--ov-primary,var(--ov-primary-action-color))}
    ov-task-checklist:empty, .ov-mini [hidden],ov-task-checklist [hidden] {display:none!important}
    ov-task-checklist {display:block;background:var(--shell-card,var(--ov-input-bg,oklch(var(--b1))));padding:4px 8px;margin-bottom:8px;border-radius:17px;clip-path:var(--superellipse-clip);font-size:13px}
    ov-task-checklist:has([aria-expanded=false]) {border-radius:0}
    ov-task-checklist button {color:inherit}
    .ov-list-head,.ov-list-row,.ov-list-toggle {display:flex;align-items:center;gap:9px;min-width:0;text-align:left}
    .ov-list-head,.ov-list-toggle {padding:6px 9px;width:100%;min-height:32px}
    .ov-list-head span {margin-left:auto;opacity:.65}
    .ov-list-items {overflow:auto;max-height:min(23vh,220px);overscroll-behavior:contain}
    .ov-list-row {border-radius:9px}
    .ov-list-row:hover,.ov-list-row:has([aria-pressed=true]) {background:var(--ov-hover-bg,oklch(var(--bc)/.06))}
    .ov-list-toggle:before {content:'';border:1.5px solid currentColor;opacity:.75;width:12px;height:12px;border-radius:50%;flex:none}
    .ov-list-toggle[aria-pressed=true]:before {border-color:var(--accent);background:radial-gradient(var(--accent) 46%,transparent 49%);opacity:1}
    .ov-list-toggle span {overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
    .ov-list-row .btn {opacity:.55}.ov-list-row .btn:hover {opacity:1}
    .ov-spark.btn {position:fixed;z-index:101;width:24px;height:24px;min-height:0;padding:0;transition:none;animation:none}
    ::highlight(ov-passage) {background-color:color-mix(in srgb,var(--ov-primary,var(--ov-primary-action-color)) 26%, transparent)}
    .ov-mini {position:fixed;z-index:102;width:min(360px,calc(100vw - 16px));padding:12px 16px;border-radius:18px;box-shadow:0 8px 32px #0004,0 0 0 1px #8883;font-size:14px;background:var(--shell-card,var(--ov-input-bg,oklch(var(--b1))))}
    .ov-mini ov-editor {min-height:3em;max-height:8em;display:block;width:100%;background:none;border:none;resize:none;outline:none;margin:0 0 8px;padding:0;line-height:1.5}
    .ov-mini .ov-menu {position:absolute;left:10px;width:172px;z-index:1;padding:5px;display:grid;background:var(--ov-input-bg,oklch(var(--b1)));box-shadow:0 4px 20px #0003;border-radius:12px}
    .ov-mini .ov-menu button {text-align:left;padding:6px 10px;border-radius:6px;font-size:13px}
    .ov-mini .ov-menu button:hover,.ov-mini .ov-menu [aria-pressed=true]{background:var(--ov-hover-bg,oklch(var(--bc)/.08))}
    .ov-mini output {display:block;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-size:12px}
    `;
    document.head.append(css);
    const arrow = '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m6 9 6 6 6-6"/></svg>';
    const trash = '<svg width="16" height="16" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M19 7l-.867 12.142A2 2 0 0116.138 21H7.862a2 2 0 01-1.995-1.858L5 7m5 4v6m4-6v6m1-10V4a1 1 0 00-1-1h-4a1 1 0 00-1 1v3M4 7h16"/></svg>';
    let hovered, mini, frame, pointer;
    class TaskChecklist extends HTMLElement {
        attachmentPending = false;
        connectedCallback() {
            const s = this.store = state(this.dataset.task);
            s.project = this.dataset.project;
            s.hosts.add(this);
            this.render();
        }
        disconnectedCallback() {
            this.store?.hosts.delete(this);
            // HTMX temporarily detaches preserved children during a morph.
            queueMicrotask(() => {
                if (hovered?.host === this && (!this.isConnected || this.closest('[data-retained-thread]'))) close();
            });
        }
        render() {
            const s = this.store, {items, collapsed} = s.view, selected = s.selected;
            // Optimistic rows can be selected before their multipart save commits.
            const selection = selected && items.find(item => item.id === selected);
            this.selectedFileCount = fileCount(selection);
            const group = selection?.file_group;
            // A handoff may restore selection before the first socket snapshot.
            const pending = (!!selected && !selection && !s.ready) ||
                (!!group && !s.base.items.some(item => item.id === selected && item.file_group === group));
            if (pending !== this.attachmentPending) {
                this.attachmentPending = pending;
                this.nextElementSibling?._refreshComposerSend?.();
            }
            if (!items.length && !s.error && !this.firstChild) return;
            if (this.head?.isConnected && this.items === items && this.selected === selected && this.fold === collapsed && this.error === s.error) return;
            this.items = items; this.selected = selected;
            const messages = this.closest(threadSelector)?.querySelector(messagesSelector);
            const resize = this.count !== items.length || this.fold !== collapsed || this.error !== s.error;
            const pinned = resize && messages && messages.scrollHeight - messages.scrollTop - messages.clientHeight < 4;
            this.count = items.length; this.fold = collapsed; this.error = s.error;
            if (!items.length && !s.error) this.replaceChildren();
            else {
                if (!this.firstChild || !this.head?.isConnected) {
                    this.innerHTML = `<button class="ov-list-head" type="button"><svg width="15" height="15" viewBox="0 0 20 20" stroke="currentColor" fill="none"><path d="m1 4 2 2 3-4M8 4h11M1 10l2 2 3-4M8 10h11M1 16h4m3 0h11"/></svg>Checklist<span></span>${arrow}</button><div class="ov-list-items"></div><button type="button" class="btn btn-ghost btn-xs">Save failed · Retry</button>`;
                    this.head = this.firstElementChild;
                    this.list = this.head.nextElementSibling;
                    this.head.onclick = () => edit(s, {collapsed: !s.view.collapsed}, true);
                    this.lastElementChild.onclick = () => flush(s);
                    this.rows = new Map();
                }
                this.lastElementChild.hidden = !s.error;
                if (this.head.getAttribute('aria-expanded') !== String(!collapsed)) this.head.setAttribute('aria-expanded', !collapsed);
                if (this.head.querySelector('span').textContent !== String(items.length)) this.head.querySelector('span').textContent = items.length;
                this.head.lastElementChild.style.transform = collapsed ? 'rotate(-90deg)' : '';
                this.list.hidden = collapsed;
                const keep = new Set(items.map(item => item.id));
                for (const [id,row] of this.rows) if (!keep.has(id)) { row.remove(); this.rows.delete(id); }
                items.forEach((item,index) => {
                    let row = this.rows.get(item.id);
                    if (!row) {
                        row = document.createElement('div');
                        row.className = 'ov-list-row';
                        row.innerHTML = `<button type="button" class="ov-list-toggle"><span></span></button><button type="button" class="btn btn-ghost btn-xs h-6 min-h-0 rounded-md px-2 text-error" aria-label="Remove item">${trash}</button>`;
                        row.firstChild.onclick = () => {
                            if (s.selected === item.id) return selectItem(s, '');
                            const count = fileCount(s.view.items.find(entry => entry.id === item.id));
                            if (count && this.nextElementSibling?._validateChecklistSelection?.(count) === false) return;
                            selectItem(s, item.id);
                        };
                        row.lastChild.onclick = () => edit(s,{remove:item.id});
                        this.rows.set(item.id,row);
                    }
                    const toggle = row.firstChild;
                    if (toggle.textContent !== item.title) toggle.firstChild.textContent = item.title;
                    const tooltip = [item.content,item.note,...(item.attachments || [])].filter(Boolean).join('\n');
                    if (toggle.title !== tooltip) toggle.title = tooltip;
                    if (toggle.getAttribute('aria-pressed') !== String(item.id === selected)) toggle.setAttribute('aria-pressed', item.id === selected);
                    if (this.list.children[index] !== row) this.list.insertBefore(row,this.list.children[index] || null);
                });
            }
            if (pinned) messages.scrollTop = messages.scrollHeight;
        }
    }
    customElements.define('ov-task-checklist', TaskChecklist);
    if (window._initialTaskChecklist) {
        receive(...window._initialTaskChecklist);
        delete window._initialTaskChecklist;
    }

    // A single floating control. No transcript walk, block decoration, resize
    // observer per message, or scroll-time hit testing, even while streaming.
    const spark = document.createElement('button');
    spark.type = 'button';
    spark.className = 'ov-spark btn btn-ghost btn-xs btn-square opacity-50 hover:opacity-100';
    const pixieStar = 'M0-10 C1.7-2.9 2.9-1.7 10 0 C2.9 1.7 1.7 2.9 0 10 C-1.7 2.9-2.9 1.7-10 0 C-2.9-1.7-1.7-2.9 0-10Z';
    spark.innerHTML = `<svg width="14" height="14" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true" class="pointer-events-none">
        <path transform="translate(9.5 13) scale(.95)" d="${pixieStar}"/>
        <path transform="translate(18 5) scale(.5)" d="${pixieStar}"/>
        <path transform="translate(19.5 18) scale(.35)" d="${pixieStar}"/>
    </svg>`;
    spark.setAttribute('aria-label','Work with this text');
    const blockSelector = 'p,li,h1,h2,h3,h4,h5,h6,pre,blockquote,ul,ol';
    function close() {
        cancelAnimationFrame(frame);
        frame = 0;
        if (mini) {
            mini.readiness.disconnect();
            mini.upload?.cancel();
            mini.recognition?.abort();
            mini.box.remove();
            CSS.highlights?.delete('ov-passage');
        }
        mini = hovered = pointer = null;
        spark.remove();
    }
    function moving(form) {
        const server = form?.querySelector('[data-task-server-switch]');
        return server?._handoffInFlight || server?._followingMove;
    }
    // The server picker sets the flag on the form before this event bubbles here.
    document.addEventListener('htmx:beforeRequest', event => {
        if (!hovered) return;
        const form = hovered.host.nextElementSibling;
        if (event.detail.elt === form && moving(form)) close();
    });
    function passageBlock(el) {
        const row = el.closest('tr');
        if (row) return row.closest('thead') ? row.closest('table') : row;
        return el.closest('li') || el.closest(blockSelector);
    }
    function reveal(node, range, selectedText) {
        const root = node?.closest(threadSelector);
        const host = root?.querySelector('ov-task-checklist');
        const markdown = node?.closest('.chat-bubble-assistant-msg .chat-markdown');
        if (!host || !markdown) return close();
        if (hovered?.node === node && !range && !hovered.range) return;
        if (moving(host.nextElementSibling)) return close();
        // Center the 24px button on the first text line in either state.
        const text = range || document.createRange();
        if (!range) text.selectNodeContents(node);
        const bounds = root.querySelector(messagesSelector).getBoundingClientRect();
        const rect = (range || node).getBoundingClientRect();
        if (!bounds.height || rect.bottom < bounds.top || rect.top > bounds.bottom) return close();
        hovered = {node, range, selectedText, host};
        positionSpark(markdown,bounds,text,rect);
        if (!spark.isConnected) document.body.append(spark);
    }
    function positionSpark(markdown,bounds,text,rect) {
        const line = text.getClientRects()[0] || rect;
        // Keep the 24px button 10px outside the message, even for indented content.
        const left = markdown.getBoundingClientRect().left - 34;
        spark.style.left = Math.max(bounds.left, left) + 'px';
        const top = left < bounds.left ? line.top - 25 : line.top + (line.height - 24) / 2;
        spark.style.top = Math.max(bounds.top, Math.min(bounds.bottom-24, top)) + 'px';
    }
    function listItemAt(list, y) {
        // Find the first row ending at or below the pointer, including gutter hits.
        const rows = list.children;
        let lo = 0, hi = rows.length;
        while (lo < hi) {
            const mid = (lo + hi) >> 1;
            if (rows[mid].getBoundingClientRect().bottom < y) lo = mid + 1;
            else hi = mid;
        }
        const upper = rows[lo - 1], lower = rows[lo];
        if (!lower) return list;
        const top = lower.getBoundingClientRect().top;
        if (y >= top) return lower;
        if (!upper) return list;
        // Keep the last adjacent bullet throughout the gap, in either direction.
        if (hovered?.node === upper || hovered?.node === lower) return hovered.node;
        return y - upper.getBoundingClientRect().bottom <= top - y ? upper : lower;
    }
    function hitTest() {
        frame = 0;
        const {target, clientX, clientY} = pointer;
        pointer = null;
        if (mini || hovered?.range && !getSelection().isCollapsed) return;
        const log = target.closest(messagesSelector);
        if (!log) return close();
        let el = target;
        // Project the gutter horizontally into the text column at this y.
        if (!el.closest('.chat-markdown')) {
            const bounds = log.getBoundingClientRect();
            const x = bounds.left + bounds.width / 2;
            if (clientX >= x) return close();
            el = document.elementFromPoint(x,clientY);
            if (!log.contains(el)) return close();
        }
        const node = el.matches('ol,ul') ? listItemAt(el, clientY) : passageBlock(el);
        if (node) reveal(node); else close();
    }
    document.addEventListener('pointermove', e => {
        if (mini || e.buttons || e.pointerType === 'touch') return;
        if (e.target === spark) { cancelAnimationFrame(frame); frame = 0; pointer = null; return; }
        if (!hovered && !e.target.closest(messagesSelector)) return;
        if (hovered && !hovered.range && e.target === hovered.node) return;
        pointer = e;
        if (!frame) frame = requestAnimationFrame(hitTest);
    },{passive:true});
    function selection() {
        const sel = getSelection();
        if (!sel.rangeCount || sel.isCollapsed) return false;
        const range = sel.getRangeAt(0).cloneRange();
        const start = range.startContainer.parentElement;
        const end = range.endContainer.parentElement;
        const bubble = start?.closest(messagesSelector + ' .chat-bubble-assistant-msg');
        if (!bubble || !bubble.contains(end)) return false;
        // Selection preserves rendered line breaks. The cloned Range only tracks the highlight.
        const selectedText = sel.toString().trim();
        if (!selectedText) return false;
        reveal(passageBlock(start) || start,range,selectedText);
        return !!hovered;
    }
    document.addEventListener('pointerup', e => {
        if (!mini && e.target !== spark && e.target.closest(messagesSelector)) selection();
    });
    function dismissOutside(e) {
        if (mini && e.target.closest?.('#task-mention-picker')) return;
        if (hovered && e.target !== spark && !mini?.box.contains(e.target)) close();
    }
    document.addEventListener('pointerdown', dismissOutside, true);
    // External drags skip pointerdown. Let the drop target handle the files.
    document.addEventListener('drop', dismissOutside, true);
    document.addEventListener('keydown', e => {
        if (mini && e.target.closest?.('#task-mention-picker')) return;
        if (e.key === 'Escape' && hovered) { close(); return; }
        if (e.altKey && e.key === 'Enter' && !mini && (selection() || hovered)) {
            e.preventDefault(); spark.click();
        }
    });
    document.addEventListener('scroll', e => {
        if (mini || !e.target.matches?.(messagesSelector)) return;
        const anchor = pointer?.target ?? hovered?.node;
        if (anchor && e.target.contains(anchor)) close();
    }, {capture:true,passive:true});
    // The floating control lives on body, outside the tab that owns its text.
    document.addEventListener('task-pane-visibility', e => {
        if (hovered && e.target.contains(hovered.host) && e.target.closest('[data-task-pane-slot][hidden]')) close();
    }, true);
    document.addEventListener('htmx:afterSwap', () => {
        if (hovered && (!hovered.host.isConnected || !hovered.node.isConnected)) close();
    });
    window.addEventListener('resize', () => {
        if (!mini || !hovered.host.isConnected || !hovered.node.isConnected) return close();
        const bounds = hovered.host.closest(threadSelector)?.querySelector(messagesSelector)?.getBoundingClientRect();
        const markdown = hovered.node.closest('.chat-markdown');
        if (!bounds?.height || !markdown) return close();
        positionSpark(markdown,bounds,mini.range,mini.range.getBoundingClientRect());
        positionMini(mini.box);
    });
    function passage({node, range:selected, selectedText}) {
        const range = selected || document.createRange();
        let nodes = [node];
        let heading = '';
        const wholeTable = !selected && node.matches('table');
        if (!selected) {
            // WebKit can paint element-boundary highlights beyond a table or row.
            // Anchor both ends in cell text, skipping whitespace between rows.
            if (node.matches('table,tr')) {
                const text = document.createTreeWalker(node, NodeFilter.SHOW_TEXT, {
                    acceptNode: n => n.data.trim() ? NodeFilter.FILTER_ACCEPT : NodeFilter.FILTER_SKIP
                });
                const first = text.firstChild();
                text.currentNode = node;
                const last = text.lastChild();
                if (first && last) {
                    range.setStart(first, 0);
                    range.setEnd(last, last.length);
                }
            } else {
                range.selectNodeContents(node);
            }
            const list = node.matches('ol,ul') ? node : node.matches('p,h1,h2,h3,h4,h5,h6') && node.nextElementSibling;
            if (wholeTable) {
                nodes = [...node.querySelectorAll(':scope > tbody > tr')];
            } else if (list && list.matches('ol,ul')) {
                if (list !== node) heading = node.innerText.trim();
                nodes = [...list.children].filter(el => el.matches('li'));
                range.setEndAfter(list);
            }
        }
        const items = nodes.map(el => {
            const content = selectedText ?? el.innerText.trim();
            const title = content.split('\n', 1)[0].trim();
            return {id:uid(), title:title.slice(0,200), content};
        }).filter(item => item.content);
        const text = wholeTable ? node.innerText.trim() : [heading,...items.map(item => item.content)].filter(Boolean).join('\n');
        return {range,items,text};
    }
    const prompts = {
        Explain:'Explain this in plain language. Do not make changes.',
        Plan:'Plan the implementation. Wait for approval before making changes.',
        Do:'Implement this and verify the result.',
        'Add to checklist':'',
        Custom:''
    };
    const actionKey = 'openvibely-sparkle-action';
    let lastAction = 'Add to checklist';
    try {
        const saved = sessionStorage.getItem(actionKey);
        if (saved && Object.hasOwn(prompts, saved)) lastAction = saved;
    } catch {}
    const button = 'btn join-item btn-ghost btn-xs h-6 min-h-0 text-xs font-normal px-2';
    function syncMini(m, busy = m.busy) {
        m.busy = busy;
        const saving = m.action.textContent === 'Add to checklist';
        m.send.disabled = m.action.disabled = busy || m.pending || (saving
            ? !m.items.length || m.form.dataset.destinationOffline === 'true' : m.form._composerSendBlocked());
    }
    function positionMini(box) {
        const rect = spark.getBoundingClientRect();
        box.style.left = Math.max(8,Math.min(rect.left,innerWidth-box.offsetWidth-8)) + 'px';
        const above = rect.top > box.offsetHeight + 12;
        box.style.bottom = above ? Math.max(8,innerHeight-rect.top+5) + 'px' : '';
        box.style.top = above ? '' : Math.max(8,Math.min(rect.bottom+5,innerHeight-box.offsetHeight-8)) + 'px';
        positionMenu(box);
    }
    function positionMenu(box) {
        const menu = box.querySelector('.ov-menu');
        if (menu.hidden) return;
        const rect = box.getBoundingClientRect();
        const above = rect.bottom - 48 - 8;
        const below = innerHeight - rect.bottom - 8;
        const menuAbove = below < menu.scrollHeight && above > below;
        menu.style.bottom = menuAbove ? '48px' : '';
        menu.style.top = menuAbove ? '' : 'calc(100% - 2px)';
        menu.style.maxHeight = Math.max(0,menuAbove ? above : below) + 'px';
        menu.style.overflowY = 'auto';
    }
    function openMini() {
        const {host} = hovered;
        const form = host.nextElementSibling;
        if (moving(form)) return close();
        const box = document.createElement('div');
        box.className = 'ov-mini';
        box.setAttribute('role','dialog');
        box.setAttribute('aria-label','Work with this text');
        box.innerHTML = `<ov-editor aria-label="Instruction or checklist note" placeholder="Add a note or instruction…"></ov-editor><output></output>
            <div class="flex items-center justify-between" data-composer-action="true">
            <div class="join ov-changes-split"><button class="${button}" type="button">${lastAction}</button><button type="button" class="${button}" data-changes-settings-toggle aria-label="Choose action" aria-expanded="false">${arrow}</button></div>
            <div class="ov-menu" hidden></div><div class="flex items-center gap-2 flex-shrink-0"></div></div>`;
        const input = box.querySelector('ov-editor'), status = box.querySelector('output');
        // A nameless editor can use the thread's project without contributing
        // a second message to FormData when the main draft is sent.
        const main = form.querySelector('ov-editor[data-mention-project]');
        if (main) {
            input.setAttribute('form', form.id);
            input.dataset.mentionProject = main.dataset.mentionProject;
        }
        const [action, toggle] = box.querySelectorAll('button');
        const menu = box.querySelector('.ov-menu');
        const controls = box.lastElementChild.lastElementChild;
        const cluster = form.querySelector('[id="' + CSS.escape(form.id + '-action-cluster') + '"]');
        const mention = cluster.querySelector('[data-mention-trigger]');
        if (main && mention) controls.append(mention.cloneNode(true));
        const attach = cluster.querySelector('label').cloneNode(true);
        const files = cluster.querySelector('input[type=file]').cloneNode();
        attach.htmlFor = files.id = 'ov-mini-files';
        attach.tabIndex = 0;
        const mic = cluster.querySelector('.stt-btn').cloneNode(true);
        mic.removeAttribute('id');
        const send = document.createElement('button');
        send.type = 'button';
        send.setAttribute('aria-label','Send message');
        send.className = 'btn btn-primary btn-sm chat-send-button rounded-full min-h-0 h-8 w-8 p-0 flex-shrink-0';
        send.innerHTML = '<svg width="16" height="16" viewBox="0 0 24 24" fill="currentColor"><path d="M2 3l20 9-20 9 5-9-5-9z"/></svg>';
        controls.append(attach,files,mic,send);
        const m = mini = {box,form,input,status,action,send,store:host.store,...passage(hovered),id:uid()};
        attach.onclick = e => { if (m.busy) e.preventDefault(); };
        attach.onkeydown = e => {
            if (e.key !== 'Enter' && e.key !== ' ') return;
            e.preventDefault();
            if (!m.busy) files.click();
        };
        m.readiness = new MutationObserver(() => syncMini(m));
        m.readiness.observe(form,{attributeFilter:[
            'data-destination-offline','data-destination-catalog-pending','data-destination-models-pending',
            'data-destination-attachments-pending','data-model-catalog-pending'
        ]});
        syncMini(m,false);
        if (CSS.highlights && !m.range.collapsed) CSS.highlights.set('ov-passage',new Highlight(m.range));
        getSelection().removeAllRanges();
        document.body.append(box);
        positionMini(box);
        function showMenu(open) {
            menu.hidden = !open;
            toggle.setAttribute('aria-expanded',open);
            for (const option of menu.children) option.setAttribute('aria-pressed',option.textContent === action.textContent);
            if (open) { positionMenu(box); menu.querySelector('[aria-pressed=true]').focus(); }
        }
        for (const label of Object.keys(prompts)) {
            const option = document.createElement('button');
            option.textContent = label;
            option.onclick = () => {
                action.textContent = lastAction = label;
                try { sessionStorage.setItem(actionKey, label); } catch {}
                syncMini(m);
                showMenu(false);
                input.focus({preventScroll:true});
            };
            menu.append(option);
        }
        toggle.onclick = () => showMenu(menu.hidden);
        const retry = form.querySelector('[data-attachment-retry]').cloneNode(true);
        const clear = document.createElement('button');
        clear.type = 'button';
        clear.className = retry.className;
        clear.textContent = 'Remove files';
        retry.hidden = clear.hidden = true;
        status.after(retry, clear);
        retry.onclick = () => m.upload.retry();
        function resetFiles() {
            m.upload?.cancel();
            m.upload = null;
            m.sessionID = '';
            m.attachments = [];
            m.pending = false;
            m.names = [];
            retry.hidden = clear.hidden = true;
            files.value = status.textContent = '';
            syncMini(m);
        }
        clear.onclick = resetFiles;
        const saved = m.store.failedQuote;
        if (saved && saved.text === m.text) {
            delete m.store.failedQuote;
            input.value = saved.note;
            action.textContent = saved.action;
            m.sessionID = saved.sessionID;
            m.attachments = saved.attachments;
            m.names = m.attachments.map(file => file.filename);
            status.textContent = m.names.join(', ');
            clear.hidden = !m.names.length;
            syncMini(m);
        }
        files.onchange = () => {
            const batch = [...files.files];
            resetFiles();
            if (!batch.length) return;
            clear.hidden = false;
            m.pending = true;
            syncMini(m);
            status.textContent = batch.map(f => f.name).join(', ');
            const saving = action.textContent === 'Add to checklist';
            if (!form._validateConversationFiles(batch, 0, saving ? status : null)) return;
            m.upload = form._startQuotedUpload(batch, m.store.project, job => {
                m.pending = job.files.length > 0;
                retry.hidden = !job.failed;
                m.sessionID = job.sessionID;
                m.attachments = job.attachments;
                m.names = m.pending ? batch.map(f => f.name) : job.attachments.map(a => a.filename);
                status.textContent = (job.controller ? 'Uploading… ' : '') + m.names.join(', ');
                syncMini(m);
            });
            m.upload.retry();
        };
        mic.onclick = () => {
            if (m.recognition) return m.recognition.stop();
            const Speech = window.SpeechRecognition || window.webkitSpeechRecognition;
            if (!Speech) { status.textContent = 'Speech input unavailable in this browser'; return; }
            const rec = m.recognition = new Speech();
            rec.lang = navigator.language;
            rec.onresult = event => { input.value += (input.value ? ' ' : '') + event.results[0][0].transcript; };
            rec.onerror = () => { status.textContent = 'Speech input unavailable'; };
            rec.onend = () => { m.recognition = null; mic.classList.remove('stt-recording'); };
            rec.start(); mic.classList.add('stt-recording');
        };
        action.onclick = send.onclick = () => perform(m,action.textContent);
        input.onkeydown = e => {
            if (e.target !== input) return;
            if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); send.click(); }
        };
        input.focus({preventScroll:true});
    }
    spark.onpointerdown = e => e.preventDefault();
    spark.onclick = () => mini ? close() : openMini();
    function miniSendFailed(id) {
        if (mini?.id !== id) {
            window.showToast?.('Could not send the quoted message. Please try again.', 'error');
            return;
        }
        syncMini(mini,false);
        mini.status.textContent = 'Could not send. Try again.';
    }
    function checklistTooLarge(view) {
        // Keep the existing headroom for save metadata. Go's json.Marshal
        // encodes these five characters as six ASCII bytes each.
        const limit = 510 * 1024;
        const json = JSON.stringify(view);
        if (json.length > limit) return true;
        let bytes = new Blob([json]).size;
        const escaped = /[<>&\u2028\u2029]/g;
        let match;
        while (bytes <= limit && (match = escaped.exec(json))) {
            bytes += match[0].charCodeAt(0) < 128 ? 5 : 3;
        }
        return bytes > limit;
    }
    async function perform(m,label) {
        const {store:s, form, input} = m;
        const save = label === 'Add to checklist';
        const note = input.value.trim();
        if (label === 'Custom' && !note) return input.focus();
        if (!m.text || !form.isConnected || moving(form)) return close();
        if (form.dataset.destinationOffline === 'true') { m.status.textContent = 'Server unavailable'; return; }
        if (m.busy || m.pending || (!save && form._composerSendBlocked())) return;
        const names = m.names || [];
        syncMini(m,true);
        try {
            if (save) {
                if (new Set(names).size !== names.length || names.some(name => new Blob([name]).size > 240)) {
                    m.status.textContent = 'Choose up to three files with distinct names under 241 bytes.';
                    syncMini(m,false);
                    return;
                }
                const group = m.sessionID ? uid() : undefined;
                const add = m.items.map(i => ({...i,note,attachments:names,file_group:group}));
                const proposed = apply(s.view,{add});
                if (proposed.items.length === s.view.items.length) {
                    if (s.view.collapsed) edit(s,{collapsed:false},true);
                    if (!note && !m.sessionID) return close();
                    m.status.textContent = 'Already on the checklist. No changes saved.';
                    syncMini(m,false);
                    return;
                }
                if (proposed.items.length > 500 || checklistTooLarge(proposed)) {
                    m.status.textContent = 'Checklist is full. Remove items or select less text.';
                    syncMini(m,false);
                    return;
                }
                edit(s,{add,sessionID:m.sessionID});
                close();
            } else {
                const moveQuote = form.dataset.handoffDestination === 'true' ? {
                    task:s.id, text:m.text, note, action:m.action.textContent, sessionID:m.sessionID, attachments:m.attachments || []
                } : null;
                const accepted = await form._submitQuotedMessage({mini:m.id, moveQuote, message:quote(m.text,[prompts[label],note].filter(Boolean).join('\n')),composerText:null,
                    attachmentSessionID:m.sessionID || '',pastedTextSnapshot:[]},() => { if (mini === m) close(); });
                if (!accepted) miniSendFailed(m.id);
            }
        } catch { miniSendFailed(m.id); }
    }
})();
