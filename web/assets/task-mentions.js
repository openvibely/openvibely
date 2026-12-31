// Shared by ov-editor and server moves that arrive before an editor mounts.
// Keep the existing task map and session keys. An empty string records a clear.
window.ovThreadDrafts = {
    task(id) { return id ? 'task-thread-draft-' + id : ''; },
    chat(project) { return project ? 'chat-draft-' + project : ''; },
    storageKey(key) { return (window.openVibelyWorkspacePrefix || '') + 'openvibely-' + key; },
    read(key) {
        if (!key) return;
        const drafts = window._taskThreadDrafts ||= {};
        if (drafts[key] === undefined) {
            try {
                const saved = sessionStorage.getItem(this.storageKey(key));
                if (saved !== null) drafts[key] = saved;
            } catch (_) { /* In-memory edits still work without session storage. */ }
        }
        return drafts[key];
    },
    save(key, text) {
        if (!key) return false;
        const drafts = window._taskThreadDrafts ||= {};
        drafts[key] = text;
        try {
            if (text) sessionStorage.setItem(this.storageKey(key), text);
            else sessionStorage.removeItem(this.storageKey(key));
            return true;
        } catch (_) { return false; }
    },
    // Retire a moved reply only after its destination was persisted.
    removeIfUnchanged(key, ...expected) {
        if (!key || !expected.includes(this.read(key))) return;
        try {
            sessionStorage.removeItem(this.storageKey(key));
            delete window._taskThreadDrafts[key];
        } catch (_) { /* Keep the source if storage is unavailable. */ }
    }
};

// The editable DOM is the draft. Serialize badges only at text boundaries.
// Keep the grammar in sync with internal/taskmention.
(() => {
    if (customElements.get('ov-editor')) return;
    const source = 'ov-editor[data-mention-project]';
    const badge = '[data-task-mention]';
    const editorBadge = badge + ',[data-user-mention]';
    const clipboardType = 'application/x-openvibely-task-mentions';
    // Drafts carry the picker project. Stored peer links pair the source project
    // with the task ID qualified by the execution host.
    const token = /\[([^\[\]\r\n]{1,512})\]\(ov:\/\/(?:task\/(?:([a-zA-Z0-9_-]{1,128})\/)?([a-zA-Z0-9_-]{1,128})|user\/([a-zA-Z0-9_.-]{1,128}))\)/gu;
    function link(title, id, project, userID) {
        if (userID) return `[${title}](ov://user/${userID})`;
        // Match taskmention.Label, counting Unicode code points rather than UTF-16 units.
        const label = title.replace(/[\[\]\\\p{Cc}\u2028\u2029]/gu, ' ').replace(/\p{White_Space}+/gu, ' ').replace(/^ | $/g, '') || 'Untitled task';
        const chars = Array.from(label);
        return `[${chars.length > 256 ? chars.slice(0, 255).join('') + '…' : label}](ov://task/${project ? project + '/' : ''}${id})`;
    }

    function parse(text) {
        return Array.from(text.matchAll(token), match => {
            const [raw, title, project, id, userID] = match;
            return {start: match.index, end: match.index + raw.length, title, project, id, userID};
        });
    }

    // Only task links need to be remapped between project checkouts.
    function rewriteTasks(text, rewrite) {
        return text.replace(token, (raw, title, origin, id, userID) =>
            userID ? raw : rewrite(raw, title, origin, id));
    }

    function editorRefs(editor, text) {
        return editor.matches(source) ? parse(text) : [];
    }

    // WebKit needs a line box for the caret after a terminal non-editable badge.
    function needsPlaceholder(text, refs) {
        return text.endsWith('\n') || refs.at(-1)?.end === text.length;
    }

    function render(node, text = node.textContent, refs = parse(text)) {
        if (!refs.length && !node.matches('ov-editor')) return;
        const fragment = document.createDocumentFragment();
        let start = 0;
        for (const ref of refs) {
            const chip = document.createElement(ref.userID ? 'span' : 'button');
            chip.contentEditable = 'false';
            if (ref.userID) chip.dataset.userMention = ref.userID;
            else {
                chip.type = 'button';
                chip.title = ref.title;
                chip.dataset.taskMention = ref.id;
                if (ref.project) chip.dataset.originProject = ref.project;
            }
            chip.textContent = ref.title;
            fragment.append(text.slice(start, ref.start), chip);
            start = ref.end;
        }
        if (text) fragment.append(text.slice(start));
        if (node.matches('ov-editor') && needsPlaceholder(text, refs)) {
            const end = document.createElement('br');
            end.dataset.mentionPlaceholder = '';
            fragment.append(end);
        }
        node.replaceChildren(fragment);
    }

    function serialize(node) {
        if (node.nodeType === Node.TEXT_NODE) return node.data;
        if (node.matches?.(editorBadge)) return link(node.textContent, node.dataset.taskMention, node.dataset.originProject, node.dataset.userMention);
        if (node.nodeName === 'BR') return node.hasAttribute('data-mention-placeholder') ? '' : '\n';
        return Array.from(node.childNodes, serialize).join('');
    }

    function selection(editor) {
        const sel = getSelection();
        if (!sel.rangeCount || !editor.contains(sel.anchorNode) || !editor.contains(sel.focusNode)) return null;
        const range = sel.getRangeAt(0);
        const before = range.cloneRange();
        before.selectNodeContents(editor);
        before.setEnd(range.startContainer, range.startOffset);
        const start = serialize(before.cloneContents()).length;
        return [start, start + serialize(range.cloneContents()).length];
    }

    function boundary(editor, offset) {
        for (const child of editor.childNodes) {
            const length = serialize(child).length;
            if (offset <= length) {
                if (child.nodeType === Node.TEXT_NODE) return [child, Math.max(0, offset)];
                return [editor, Array.prototype.indexOf.call(editor.childNodes, child) + (offset > 0 ? 1 : 0)];
            }
            offset -= length;
        }
        return [editor, editor.childNodes.length];
    }

    function focus(editor, offset) {
        editor.focus({preventScroll:true});
        editor.setSelectionRange(offset, offset);
        const sel = getSelection();
        if (!sel.rangeCount) return;
        const rect = sel.getRangeAt(0).getBoundingClientRect(), box = editor.getBoundingClientRect();
        if (rect.height && rect.bottom > box.bottom) editor.scrollTop += rect.bottom - box.bottom;
        if (rect.height && rect.top < box.top) editor.scrollTop += rect.top - box.top;
    }

    // Native undo cannot replay DOM replacements such as inserting a badge.
    const histories = new WeakMap();
    const pendingEdits = new WeakMap();
    function snapshot(input, type) {
        const caret = input.selectionStart;
        const merge = type === 'insertText' && histories.get(input)?.typingAt === caret && caret === input.selectionEnd;
        return {value:input.value, caret, type, merge};
    }
    function remember(input, state) {
        pendingEdits.delete(input);
        let history = histories.get(input);
        if (!history) {
            history = {undo: [], redo: []};
            histories.set(input, history);
        }
        if (!state.merge) {
            history.undo.push({value:state.value, caret:state.caret});
            if (history.undo.length > 100) history.undo.shift();
        }
        history.redo.length = 0;
        history.typingAt = null;
        history.editing = true;
    }

    function editorInput(target) {
        return target.closest?.('ov-editor');
    }

    function restore(event, input, redo) {
        const history = histories.get(input);
        if (!input) return;
        pendingEdits.delete(input);
        if (!history || input.disabled) { event.preventDefault(); return; }
        const from = redo ? history.redo : history.undo;
        event.preventDefault();
        if (!from.length) return;
        const state = from.pop();
        (redo ? history.undo : history.redo).push({value:input.value, caret:input.selectionStart});
        history.typingAt = null;
        history.editing = true;
        input.value = state.value;
        input.setSelectionRange(state.caret, state.caret);
        input.dispatchEvent(new Event('input', {bubbles:true}));
        focus(input, state.caret);
    }

    document.addEventListener('keydown', event => {
        if (event.isComposing || event.altKey || !(event.metaKey || event.ctrlKey)) return;
        const key = event.key.toLowerCase();
        if (key === 'z' || (key === 'y' && event.ctrlKey)) restore(event, editorInput(event.target), key === 'y' || event.shiftKey);
    }, true);
    document.addEventListener('beforeinput', event => {
        const input = editorInput(event.target);
        if (!input || event.defaultPrevented || input.disabled) return;
        if (event.inputType === 'historyUndo' || event.inputType === 'historyRedo') {
            restore(event, input, event.inputType === 'historyRedo');
        } else {
            // Boundary deletions can emit beforeinput without any input.
            // Keep redo and typing history intact until the value actually changes.
            pendingEdits.set(input, snapshot(input, event.inputType));
        }
    });
    document.addEventListener('input', event => {
        const input = event.target;
        const pending = pendingEdits.get(input);
        pendingEdits.delete(input);
        if (pending && pending.type === event.inputType) {
            if (pending.value === input.value) return;
            remember(input, pending);
        }
        const history = histories.get(input);
        if (!history) return;
        // Sends, history recall and draft replacement start a new editing session.
        if (!history.editing) histories.delete(input);
        else {
            history.editing = false;
            history.typingAt = event.inputType === 'insertText' ? input.selectionStart : null;
        }
    }, true);

    function replace(input, start, end, text) {
        remember(input, snapshot(input, 'replace'));
        input.setRangeText(text, start, end);
        input.dispatchEvent(new Event('input', {bubbles:true}));
        focus(input, start + text.length);
    }

    // Expose the standard text-control operations used by drafts, history and
    // dictation. Selection offsets count the serialized length of each badge.
    class ComposerEditor extends HTMLElement {
        static formAssociated = true;
        #internals = this.attachInternals();
        #cursor = [0, 0];
        #backward = false;
        static {
            // WebKit can clear the selection before blur reaches the editor.
            document.addEventListener('selectionchange', () => {
                const editor = document.activeElement;
                if (editor instanceof ComposerEditor) editor.#saveSelection();
            });
        }
        #saveSelection() {
            const cursor = selection(this);
            if (!cursor) return;
            this.#cursor = cursor;
            const sel = getSelection();
            const range = sel.getRangeAt(0);
            this.#backward = !sel.isCollapsed && sel.focusNode === range.startContainer && sel.focusOffset === range.startOffset;
        }
        constructor() {
            super();
            bindEditor(this);
            this.addEventListener('blur', this.#saveSelection);
            this.addEventListener('focus', () => this.setSelectionRange(...this.#cursor, this.#backward));
        }
        connectedCallback() {
            this.setAttribute('role', 'textbox');
            this.setAttribute('aria-multiline', 'true');
            this.contentEditable = String(!this.disabled);
            this.classList.add('ov-mention-editor');
            // A fragment script can restore a draft before custom element upgrade.
            // Replay that assignment through the prototype setter exactly once.
            if (Object.hasOwn(this, 'value')) {
                const draft = this.value;
                delete this.value;
                this.value = draft;
            } else if (this.matches('ov-editor[name=prompt]')) {
                // Initial server text may still be parsing on first connection.
                queueMicrotask(() => {
                    if (this.isConnected && !this.querySelector(editorBadge) && this.textContent.includes('](ov://')) {
                        render(this, this.textContent);
                    }
                });
            }
        }
        get form() { return this.#internals.form; }
        get placeholder() { return this.getAttribute('placeholder') || ''; }
        get required() { return this.hasAttribute('required'); }
        get name() { return this.getAttribute('name'); }
        get disabled() { return this.hasAttribute('disabled'); }
        set disabled(flag) { this.toggleAttribute('disabled', flag); }
        formDisabledCallback(disabled) { this.contentEditable = String(!disabled); }
        formResetCallback() { this.clear(); }
        get value() { return serialize(this); }
        set value(text) {
            text = String(text).replace(/\r\n?/g, '\n');
            pendingEdits.delete(this);
            if (!histories.get(this)?.editing) histories.delete(this);
            render(this, text, editorRefs(this, text));
            this.setSelectionRange(text.length, text.length);
        }
        getSelection() { return (document.activeElement === this && selection(this)) || this.#cursor; }
        get selectionStart() { return this.getSelection()[0]; }
        get selectionEnd() { return this.getSelection()[1]; }
        setSelectionRange(start, end, backward = false) {
            this.#cursor = [start, end];
            this.#backward = backward;
            if (document.activeElement !== this) return;
            // Keep offsets ordered for editing, but restore the original anchor and focus.
            getSelection().setBaseAndExtent(...boundary(this, backward ? end : start), ...boundary(this, backward ? start : end));
        }
        setRangeText(text, start, end) {
            const value = this.value;
            this.value = value.slice(0, start) + text + value.slice(end);
            this.setSelectionRange(start + text.length, start + text.length);
        }
        insertText(text) { replace(this, ...this.getSelection(), text); }
        clear() { this.value = ''; }
    }

    // FormData (including HTMX) reads the current DOM at submission time.
    document.addEventListener('formdata', event => {
        for (const editor of event.target.querySelectorAll('ov-editor[name]:enabled')) {
            event.formData.set(editor.name, editor.value);
        }
    }, true);

    function bindEditor(editor) {
        // A click in the empty part of a badge-only line can land on the
        // preceding line in WebKit. Keep native selection for drags and modifiers.
        editor.addEventListener('click', event => {
            const selection = getSelection();
            if (event.target !== editor || event.detail !== 1 || event.shiftKey || event.metaKey || event.ctrlKey || event.altKey || !selection.isCollapsed) return;
            const {clientX: x, clientY: y} = event;
            function placeAfter(button) {
                const tail = button.nextSibling;
                if (tail?.nodeType !== Node.TEXT_NODE) return false;
                const spaces = tail.data.match(/^ *(?=\n|$)/)?.[0];
                if (spaces === undefined || (spaces === tail.data && tail.nextSibling?.matches?.(editorBadge))) return false;
                const rect = button.getBoundingClientRect();
                if (x < rect.right || y < rect.top || y >= rect.bottom) return false;
                // Preserve the browser's caret when it already landed in the trailing spaces.
                if (selection.focusNode === tail && selection.focusOffset <= spaces.length) return true;
                selection.collapse(tail, spaces.length);
                return true;
            }
            // Engines can report either a text offset or a boundary between children.
            const caret = document.caretPositionFromPoint?.(x, y);
            const node = caret?.offsetNode;
            const candidate = node === editor ? editor.childNodes[caret.offset - 1] : node?.previousSibling;
            if (candidate?.parentNode === editor && candidate.matches?.(editorBadge) && placeAfter(candidate)) return;
            for (const button of editor.querySelectorAll(editorBadge)) {
                if (button !== candidate && placeAfter(button)) break;
            }
        });
        editor.addEventListener('beforeinput', event => {
            if (editor.disabled || event.inputType.startsWith('format')) event.preventDefault();
            else if (['insertParagraph','insertLineBreak'].includes(event.inputType)) {
                event.preventDefault();
                editor.insertText('\n');
            }
        });
        editor.addEventListener('input', event => {
            // Browsers leave a caret BR behind when deleting the last character.
            if (editor.lastChild?.nodeName === 'BR') editor.lastChild.dataset.mentionPlaceholder = '';
            if (event.isComposing) return;
            const text = editor.value;
            if (!text) { editor.replaceChildren(); return; }
            const refs = editorRefs(editor, text);
            const placeholder = editor.querySelector('[data-mention-placeholder]');
            const needsEnd = needsPlaceholder(text, refs);
            if (!needsEnd) placeholder?.remove();
            if ((!needsEnd || placeholder === editor.lastChild) && editor.querySelectorAll(editorBadge).length === refs.length) return;
            const cursor = editor.getSelection();
            render(editor, text, refs);
            editor.setSelectionRange(...cursor);
        });
        editor.addEventListener('keydown', event => {
            if (event.isComposing || event.keyCode === 229 || editor.disabled) return;
            if (!['Backspace','Delete'].includes(event.key) || !editor.querySelector(editorBadge)) return;
            const [start, end] = editor.getSelection();
            if (start !== end) return;
            const back = event.key === 'Backspace';
            const text = editor.value;
            // Deleting the picker's trailing space natively can move WebKit's
            // caret to the start of the editor. Remove it with the badge.
            const trailingSpace = back && text[start - 1] === ' ' && (start === text.length || text[start] === '\n');
            const edge = trailingSpace ? start - 1 : start;
            const ref = editorRefs(editor, text).find(r => back ? r.end === edge : r.start === edge);
            if (ref) { event.preventDefault(); replace(editor, ref.start, back ? start : ref.end, ''); }
        });
        editor.addEventListener('drop', e => e.preventDefault());
    }
    // Let file uploads, paste cards and mention transfers handle the event first.
    document.addEventListener('paste', event => {
        const editor = editorInput(event.target);
        if (!editor || event.defaultPrevented || !event.clipboardData) return;
        event.preventDefault();
        if (!editor.disabled && !event.clipboardData.files.length) {
            const text = event.clipboardData.getData('text/plain');
            if (text) editor.insertText(text.replace(/\r\n?/g, '\n'));
        }
    });

    function mentionProject(input) {
        // Shared Chat and New Task can switch projects without replacing the composer.
        if (input.dataset.mentionProject) return input.dataset.mentionProject;
        const field = input.form?.querySelector('[data-project-input]')?.dataset.projectInput;
        return field && document.getElementById(field)?.value;
    }

    function searchScope(project) {
        const tab = window.openVibelyProjectTab?.(project) || project;
        return window.openVibelyProjectPage?.(tab) || tab;
    }

    function projectServer(project) {
        return project?.match(/^r-([0-9a-f]{16})-/)?.[1] || 'local';
    }

    function destinationProject(project, server) {
        if (!server || projectServer(project) === server) return project;
        return window.openVibelySharedProjects?.[searchScope(project)]?.find(id => projectServer(id) === server);
    }

    document.addEventListener('click', event => {
        const trigger = event.target.closest('[data-mention-trigger]');
        const editor = trigger?.closest('.ov-mini')?.querySelector(source) || trigger?.form?.querySelector(source);
        if (!editor || editor.disabled || !mentionProject(editor)) return;
        openPicker(editor, editor.getSelection());
    });

    function supportsPeople(input) {
        return input.dataset.mentionPeople === 'true' || !!input.form?.querySelector('[data-mention-trigger][data-mention-people]');
    }

    function openPicker(input, toolbarSelection) {
        const root = document.getElementById('task-mention-picker');
        const picker = window.openVibelySearchableSelector;
        const project = mentionProject(input);
        if (!root || !picker || !input.form || !project || project.endsWith('__all_projects__')) return;
        const dialog = root.querySelector('dialog');
        const search = root.querySelector('[data-searchable-selector-search]');
        const results = root.querySelector('[data-searchable-selector-results]');
        // The toolbar has no typed @ to replace. Keep its selection intact until a pick.
        const [start, end] = toolbarSelection ?? [input.selectionStart - 1, input.selectionStart];
        const initial = input.value;
        if (dialog.open || (!toolbarSelection && !/(^|\s)@$/.test(initial.slice(0, end)))) return;
        root.mentionAnchor = input.closest('.ov-mini') || input.form;
        const scope = searchScope(project);
        root.mentionScopeCurrent = () => input.isConnected && mentionProject(input) === project && searchScope(project) === scope;
        root.querySelector('[name=project_id]').value = scope;
        const server = input.form.querySelector('[data-task-server-switch] [name=server_id]')?.value;
        const target = destinationProject(project, server);
        const people = target && supportsPeople(input);
        search.placeholder = people ? 'Search people and tasks' : 'Search Tasks';
        root.querySelector('label').textContent = search.placeholder;
        dialog.setAttribute('aria-label', people ? 'Mention a person or link a task' : 'Select Task');
        const ui = picker.searchable(root);
        results.replaceChildren();
        const events = new AbortController();
        const observer = new ResizeObserver(() => {
            if (!input.isConnected) picker.close(root, false);
            else picker.position(root);
        });
        observer.observe(root.mentionAnchor);
        window.addEventListener('focus', () => {
            if (!dialog.open) return;
            results.scrollTo(0, Math.max(0, results.scrollTop));
        }, {signal:events.signal});
        let searchTimer;
        function finish(insertion) {
            if (events.signal.aborted) return;
            clearTimeout(searchTimer);
            events.abort();
            observer.disconnect();
            visibility.disconnect();
            window.htmx?.trigger(search, 'htmx:abort');
            picker.close(root, false);
            delete root.mentionAnchor;
            delete root.mentionScopeCurrent;
            if (!input.isConnected || input.value !== initial || mentionProject(input) !== project) return;
            if (insertion) {
                const prefix = start && !/\s/.test(initial[start - 1]) ? ' ' : '';
                const next = initial.charAt(end);
                // Reuse an existing space and keep punctuation against the badge.
                const space = next !== ' ' && /[\s.,!?;:…)\]}]/.test(next) ? '' : ' ';
                replace(input, start, end + (next === ' ' ? 1 : 0), prefix + insertion + space);
            } else if (toolbarSelection) {
                input.focus({preventScroll:true});
                input.setSelectionRange(start, end);
            } else if (insertion === '') replace(input, start, start+1, '');
            else if (search.value) replace(input, start, start+1, '@' + search.value);
            else focus(input, start+1);
        }
        // A result from the previous query must never win a quick Enter.
        let pendingKey = false;
        let pasted = false;
        search.addEventListener('input', event => {
            pasted = event.inputType === 'insertFromPaste';
            pendingKey = false;
            results.inert = true;
            window.htmx.trigger(search, 'htmx:abort');
            clearTimeout(searchTimer);
            searchTimer = setTimeout(() => {
                searchTimer = null;
                if (dialog.open && root.mentionScopeCurrent()) window.htmx.trigger(search, 'search');
            }, 200);
        }, {signal:events.signal});
        root.addEventListener('htmx:configRequest', event => {
            event.detail.parameters.mention_project = target || project;
            if (people) event.detail.parameters.people = '1';
        }, {signal:events.signal});
        root.addEventListener('htmx:afterSwap', () => {
            results.inert = false;
            if (!dialog.open) return;
            results.scrollTo(0, 0);
            const rows = ui.items();
            const query = search.value.trim();
            const username = window.ovMenuController.searchPattern(query.replace(/^@/, ''), true);
            const title = window.ovMenuController.searchPattern(query, true);
            const exact = query && (rows.find(row => row.dataset.mentionUsername && username.test(row.dataset.mentionUsername)) ||
                rows.find(row => title.test(row.querySelector('.truncate')?.textContent.trim() ?? '')));
            if (pendingKey) (exact || rows[0])?.click();
            else if (pasted && exact && !exact.dataset.mentionUsername && rows.length === 1) exact.click();
            else if (exact) {
                picker.highlight(root, exact);
                window.openVibelyScrollIntoPanel?.(exact);
            }
            pasted = false;
            pendingKey = false;
        }, {signal:events.signal});
        root.addEventListener('click', event => {
            const row = event.target.closest('[data-searchable-selector-option]');
            if (!row) return;
            event.preventDefault();
            event.stopPropagation();
            const username = row.dataset.mentionUsername;
            if (username) {
                finish(link(username, null, null, row.dataset.mentionUserId));
                return;
            }
            let id = row.dataset.searchableSelectorId;
            // Raw message fields travel to the owning server unchanged.
            const owner = row.dataset.selectorProject || project;
            const prefix = owner.match(/^r-[0-9a-f]{16}-/)?.[0];
            if (prefix && id.startsWith(prefix)) id = id.slice(prefix.length);
            finish(link(row.querySelector('.truncate').textContent, id, input.dataset.mentionProject === owner ? null : owner));
        }, {signal:events.signal});
        search.addEventListener('keydown', event => {
            if (event.defaultPrevented || event.isComposing || event.keyCode === 229) return;
            if ((event.key === 'Enter' || event.key === 'Tab') && (results.inert || !results.childElementCount)) {
                event.preventDefault();
                // A single matching row in the complete task menu can be picked
                // directly during the debounce. Never guess across people,
                // shared checkouts, filtered responses or in-flight searches.
                const query = search.value.trim().toLowerCase();
                if (searchTimer && !people && scope === project && root.mentionScopeCurrent() &&
                    query && /^[ -~]+$/.test(query)) {
                    const rows = results.querySelectorAll('[data-complete-task-list] [data-searchable-selector-option]');
                    const matches = Array.from(rows).filter(row => row.dataset.selectorProject === project &&
                        row.querySelector('[data-selector-title]').textContent.replace(/[A-Z]/g, c => c.toLowerCase()).includes(query));
                    if (matches.length === 1) {
                        results.inert = false;
                        matches[0].click();
                        return;
                    }
                }
                pendingKey = true;
            }
            if (event.key === 'Backspace' && !search.value) {
                event.preventDefault(); finish('');
            }
        }, {signal:events.signal});
        // A native close event can arrive a frame later, after the picker has reopened.
        const visibility = new MutationObserver(() => {
            if (!dialog.open) finish();
        });
        visibility.observe(dialog, {attributes:true, attributeFilter:['open']});
        picker.open(root);
    }

    const rawID = id => id.replace(/^r-[0-9a-f]{16}-/, '');

    // Server aliases are local to each installation. When viewing another
    // computer's history, find the source by project, never by its alias there.
    function sourceProject(project, origin, id) {
        const pending = origin?.startsWith('pending-');
        if (pending) origin = origin.slice('pending-'.length);
        else if (projectServer(id) === 'local') return origin || project;
        const copies = window.openVibelySharedProjects?.[searchScope(project)] || [];
        const matches = copies.filter(copy => projectServer(copy) !== projectServer(project) &&
            rawID(copy) === origin && (pending || projectServer(project) !== 'local' || projectServer(copy) === projectServer(id)));
        return matches.length === 1 ? matches[0] : null;
    }

    function historyKey(input, text) {
        if (!text.includes('](ov://task/')) return text;
        const project = mentionProject(input);
        return rewriteTasks(text, (raw, title, origin, id) => {
            const owner = sourceProject(project, origin, id);
            return owner ? link(title, rawID(id), owner === project ? null : owner) : raw;
        });
    }

    function forDestination(text, project, moveServer, taskID) {
        const destination = destinationProject(project, moveServer);
        let invalid;
        const message = rewriteTasks(text, (raw, title, origin, id) => {
            const owner = sourceProject(project, origin, id);
            // Only the moving task follows the composer. Sibling tasks stay on the source.
            const self = taskID && owner === project && rawID(id) === rawID(taskID);
            if (self || (owner && owner === destination)) return link(title, rawID(id));
            if (!owner || !destination || projectServer(owner) === projectServer(destination) ||
                destinationProject(project, projectServer(owner)) !== owner) {
                invalid = title;
                return raw;
            }
            // Let a remote execution host resolve its own authenticated connection.
            const prefix = projectServer(destination) === 'local' ? `r-${projectServer(owner)}-` : '';
            return link(title, prefix + rawID(id), rawID(owner));
        });
        if (!invalid) return message;
        window.showToast?.(`@${invalid} is unavailable in this project. Check the computer connection or remove the mention.`, 'error');
        return null;
    }
    document.addEventListener('htmx:configRequest', event => {
        const {elt, parameters} = event.detail;
        const input = elt?.querySelector?.(source);
        if (!input || event.defaultPrevented) return;
        const field = input.name;
        if (!parameters[field]?.includes('](ov://task/')) return;
        const server = elt.querySelector('[data-task-server-switch] [name="server_id"]')?.value;
        const text = forDestination(parameters[field], mentionProject(input), server, elt.dataset.conversationTaskId);
        if (text === null) event.preventDefault();
        else parameters[field] = text;
    });
    function showUnavailablePerson(message) {
        if (typeof message !== 'string' || !message.startsWith('@') ||
            !message.endsWith(' is no longer available in this project. Remove the mention or select another person.')) return false;
        window.showToast?.(message, 'error');
        return true;
    }
    document.addEventListener('htmx:responseError', event => {
        const xhr = event.detail.xhr;
        if (xhr?.status !== 400 || !window.showToast) return;
        let message;
        if (xhr.responseText.includes(' is no longer available in this project.')) {
            let reason = xhr.responseText.trim();
            try { reason = JSON.parse(reason).message; } catch (_) {}
            if (showUnavailablePerson(reason)) xhr._mentionErrorHandled = true;
            return;
        }
        if (xhr.responseText.includes('Remote task unavailable in this project')) {
            message = 'A remote task is unavailable. Check the connection and project permissions on the sending computer.';
        } else if (xhr.responseText.includes('Task unavailable in this project')) {
            message = 'A mentioned task is unavailable in this project. Remove it or select another task.';
        } else if (xhr.responseText.includes('Too many distinct task references')) {
            message = 'You can mention up to 100 different tasks per message.';
        } else if (xhr.responseText.includes('Invalid task reference')) {
            message = 'A task reference is invalid. Select the task again using @.';
        }
        if (message) {
            window.showToast(message, 'error');
            xhr._mentionErrorHandled = true;
        }
    });
    document.addEventListener('input', event => {
        const input = event.target;
        if (!input.matches(source)) return;
        if (!event.isComposing && event.data?.endsWith('@')) openPicker(input);
    });
    function originProject(node) {
        const input = editorInput(node);
        if (input) return mentionProject(input);
        const scope = node.closest('[data-task-thread-view],#task-thread-view,#chat-page-root,#pending-input-editor');
        return scope?.querySelector(source)?.dataset.mentionProject || scope?.dataset.projectId || document.getElementById('project-selector')?.value;
    }
    function copyMentions(event) {
        const sel = getSelection();
        if (!event.clipboardData || !sel.rangeCount || event.defaultPrevented || sel.isCollapsed) return;
        if (event.target.matches?.('textarea,input')) return;
        const range = sel.getRangeAt(0);
        const fragment = range.cloneContents();
        if (!fragment.querySelector(editorBadge)) return;
        const input = event.type === 'cut' ? editorInput(event.target) : null;
        if (event.type === 'cut' && (!input || input.disabled)) return;
        const cursor = input && selection(input);
        if (input && !cursor) return;
        event.preventDefault();
        // Keep the handle when copying either a sent badge or a draft badge.
        const plain = fragment.querySelector('[data-user-mention]') ? fragment.cloneNode(true) : null;
        if (plain) {
            for (const person of plain.querySelectorAll('[data-user-mention]')) person.replaceWith('@' + person.textContent);
        }
        event.clipboardData.setData('text/plain', plain ? plain.textContent : sel.toString());
        // The copy event can target the body. Resolve the selection before losing its pane context.
        const project = originProject(range.commonAncestorContainer);
        const unavailable = [];
        if (project) {
            for (const button of fragment.querySelectorAll(badge)) {
                const owner = sourceProject(project, button.dataset.originProject, button.dataset.taskMention);
                if (!owner) {
                    // Only this badge loses its link. Its text stays and the other badges keep theirs.
                    unavailable.push(button.textContent);
                    button.replaceWith(button.textContent);
                    continue;
                }
                button.dataset.originProject = owner;
                button.dataset.taskMention = rawID(button.dataset.taskMention);
            }
        }
        if (unavailable.length) window.showToast?.(`${unavailable.map(name => '@' + name).join(', ')} could not be kept in the clipboard because its computer is unavailable.`, 'error');
        event.clipboardData.setData(clipboardType, serialize(fragment));
        if (cursor) replace(input, ...cursor, '');
    }
    document.addEventListener('copy', copyMentions);
    document.addEventListener('cut', copyMentions);
    document.addEventListener('paste', event => {
        const input = event.target;
        if (!input.matches(source) || input.disabled) return;
        let text = event.clipboardData?.getData(clipboardType);
        if (!text) return;
        event.preventDefault();
        event.stopPropagation();
        const project = mentionProject(input);
        // Keep task links intact in mixed selections pasted into task-only composers.
        if (!supportsPeople(input)) {
            text = text.replace(token, (raw, title, origin, id, userID) => userID ? '@' + title : raw);
        }
        let pasted;
        if (!input.dataset.mentionProject) {
            pasted = rewriteTasks(text, (raw, title, origin, id) => origin ? raw : link(title, id, project));
        } else if (input.form?.querySelector('[data-task-server-switch]') &&
            parse(text).every(ref => !ref.project || destinationProject(project, projectServer(ref.project)) === ref.project)) {
            // Match picker insertion. Keep sibling copies qualified until Send checks the destination.
            pasted = historyKey(input, text);
        } else {
            pasted = forDestination(text, project) === null ? null : historyKey(input, text);
        }
        if (pasted !== null) {
            replace(input, input.selectionStart, input.selectionEnd, pasted);
        }
    }, true);
    document.addEventListener('click', event => {
        const button = event.target.closest(badge);
        if (!button || event.defaultPrevented) return;
        const project = sourceProject(originProject(button), button.dataset.originProject, button.dataset.taskMention);
        if (!project) {
            window.showToast?.('The computer hosting this task is unavailable.', 'error');
            return;
        }
        event.preventDefault();
        const prefix = project.match(/^r-[0-9a-f]{16}-/)?.[0] || '';
        const id = rawID(button.dataset.taskMention);
        window.openVibelyNavigate('/tasks/' + encodeURIComponent(id.startsWith(prefix) ? id : prefix + id) + '?project_id=' + encodeURIComponent(project));
    });
    window.ovTaskMentions = {render, serialize, focus, historyKey, forDestination, showUnavailablePerson};
    customElements.define('ov-editor', ComposerEditor);
})();
