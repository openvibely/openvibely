// The textarea remains the form and draft value. Only messages with references
// need a rich editing surface. Keep the grammar in sync with internal/taskmention.
(() => {
    const source = 'textarea[data-mention-project]';
    const badge = '[data-task-mention]';
    const clipboardType = 'application/x-openvibely-task-mentions';
    // Drafts carry the picker project. Stored peer links pair the source project
    // with the task ID qualified by the execution host.
    const token = /\[([^\[\]\r\n]{1,512})\]\(ov:\/\/task\/(?:([a-zA-Z0-9_-]{1,128})\/)?([a-zA-Z0-9_-]{1,128})\)/gu;
    function link(title, id, project) {
        // Match taskmention.Label, counting Unicode code points rather than UTF-16 units.
        const label = title.replace(/[\[\]\\\p{Cc}\u2028\u2029]/gu, ' ').replace(/\p{White_Space}+/gu, ' ').replace(/^ | $/g, '') || 'Untitled task';
        const chars = Array.from(label);
        return `[${chars.length > 256 ? chars.slice(0, 255).join('') + '…' : label}](ov://task/${project ? project + '/' : ''}${id})`;
    }

    function parse(text) {
        return Array.from(text.matchAll(token), match => {
            const [raw, title, project, id] = match;
            return {start: match.index, end: match.index + raw.length, title, project, id};
        });
    }

    // WebKit needs a line box for the caret after a terminal non-editable badge.
    function needsPlaceholder(text, refs) {
        return text.endsWith('\n') || refs.at(-1)?.end === text.length;
    }

    function render(node, text = node.textContent, refs = parse(text)) {
        if (!refs.length) return;
        const fragment = document.createDocumentFragment();
        let start = 0;
        for (const ref of refs) {
            const button = document.createElement('button');
            button.type = 'button';
            button.contentEditable = 'false';
            button.dataset.taskMention = ref.id;
            if (ref.project) button.dataset.originProject = ref.project;
            button.textContent = ref.title;
            fragment.append(text.slice(start, ref.start), button);
            start = ref.end;
        }
        fragment.append(text.slice(start));
        if (node.classList.contains('ov-mention-editor') && needsPlaceholder(text, refs)) {
            const end = document.createElement('br');
            end.dataset.mentionPlaceholder = '';
            fragment.append(end);
        }
        node.replaceChildren(fragment);
    }

    function serialize(node) {
        if (node.nodeType === Node.TEXT_NODE) return node.data;
        if (node.matches?.(badge)) return link(node.textContent, node.dataset.taskMention, node.dataset.originProject);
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

    function focus(input, offset) {
        const editor = input.mentionEditor;
        if (!editor) {
            input.focus({preventScroll:true});
            input.setSelectionRange(offset, offset);
            return;
        }
        editor.focus({preventScroll:true});
        const range = document.createRange();
        range.selectNodeContents(editor);
        range.collapse(false);
        for (const child of editor.childNodes) {
            const length = serialize(child).length;
            if (offset <= length) {
                if (child.nodeType === Node.TEXT_NODE) range.setStart(child, offset);
                else if (offset) range.setStartAfter(child);
                else range.setStartBefore(child);
                range.collapse(true);
                break;
            }
            offset -= length;
        }
        getSelection().removeAllRanges();
        getSelection().addRange(range);
        const rect = range.getBoundingClientRect(), box = editor.getBoundingClientRect();
        if (rect.height && rect.bottom > box.bottom) editor.scrollTop += rect.bottom - box.bottom;
    }

    // The browser's undo stack belongs to one editing surface. Keep a bounded
    // history for this draft once a mention crosses that boundary.
    const histories = new WeakMap();
    function remember(input, type, caret) {
        let history = histories.get(input);
        if (!history) {
            history = {undo: [], redo: []};
            histories.set(input, history);
        }
        const merge = type === 'insertText' && history.typingAt === caret && input.selectionStart === input.selectionEnd;
        if (!merge) {
            history.undo.push({value:input.value, caret});
            if (history.undo.length > 100) history.undo.shift();
        }
        history.redo.length = 0;
        history.typingAt = null;
        history.editing = true;
    }

    function editorInput(target) {
        return target.matches?.(source) ? target : target.closest?.('.ov-mention-editor')?.previousElementSibling;
    }

    function restore(event, input, redo) {
        const history = histories.get(input);
        if (!history || input.disabled || input.readOnly) return;
        const from = redo ? history.redo : history.undo;
        if (!from.length && !input.mentionEditor && !redo) return;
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
        if (!input || event.defaultPrevented || input.disabled || input.readOnly) return;
        if (event.inputType === 'historyUndo' || event.inputType === 'historyRedo') {
            restore(event, input, event.inputType === 'historyRedo');
        } else if (input.mentionEditor || histories.has(input)) {
            remember(input, event.inputType, input.selectionStart);
        }
    });
    document.addEventListener('input', event => {
        const input = event.target;
        const history = histories.get(input);
        if (!history) return;
        // Sends, history recall and draft replacement start a new editing session.
        if (!history.editing) histories.delete(input);
        else {
            history.editing = false;
            history.typingAt = event.inputType === 'insertText' ? input.selectionStart : null;
        }
    }, true);

    document.addEventListener('selectionchange', () => {
        const editor = document.activeElement;
        if (!editor?.matches('.ov-mention-editor')) return;
        const input = editor.previousElementSibling;
        const cursor = selection(editor);
        if (cursor && (cursor[0] !== input.selectionStart || cursor[1] !== input.selectionEnd)) {
            input.setSelectionRange(...cursor);
        }
    });

    function replace(input, start, end, text) {
        if (input.mentionEditor || histories.has(input) || text.includes('](ov://task/')) {
            remember(input, 'replace', input.selectionStart);
        }
        input.setRangeText(text, start, end, 'end');
        input.dispatchEvent(new Event('input', {bubbles:true}));
        focus(input, start + text.length);
    }

    function createEditor(input) {
        const editor = document.createElement('div');
        editor.className = 'ov-mention-editor ' + input.className;
        editor.contentEditable = 'true';
        editor.setAttribute('role', 'textbox');
        editor.setAttribute('aria-label', input.getAttribute('aria-label') || 'Message');
        editor.setAttribute('aria-multiline', 'true');
        input.after(editor);
        input.dataset.mentionSource = '';
        input.mentionEditor = editor;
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
                if (spaces === undefined || (spaces === tail.data && tail.nextSibling?.matches?.(badge))) return false;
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
            if (candidate?.parentNode === editor && candidate.matches?.(badge) && placeAfter(candidate)) return;
            for (const button of editor.querySelectorAll(badge)) {
                if (button !== candidate && placeAfter(button)) break;
            }
        });
        editor.addEventListener('beforeinput', event => {
            if (input.disabled || input.readOnly || event.inputType.startsWith('format')) {
                event.preventDefault();
                return;
            }
            if (['insertParagraph','insertLineBreak'].includes(event.inputType)) {
                event.preventDefault();
                replace(input, ...selection(editor), '\n');
            }
        });
        editor.addEventListener('input', event => {
            event.stopPropagation();
            // Enter inserts literal newlines. Chrome may add a trailing caret
            // placeholder when deleting text, even if earlier lines remain.
            const last = editor.lastChild;
            if (last?.nodeName === 'BR') last.dataset.mentionPlaceholder = '';
            const cursor = selection(editor);
            input.value = serialize(editor);
            if (cursor) input.setSelectionRange(...cursor);
            input.dispatchEvent(new InputEvent('input', {bubbles:true, data:event.data, inputType:event.inputType, isComposing:event.isComposing}));
        });
        editor.addEventListener('keydown', event => {
            if (event.isComposing || event.keyCode === 229) return;
            const cursor = selection(editor);
            if (!cursor || input.disabled || input.readOnly) return;
            input.setSelectionRange(...cursor);
            if (cursor[0] === cursor[1] && ['Backspace','Delete'].includes(event.key)) {
                const back = event.key === 'Backspace';
                const ref = parse(input.value).find(r => back ? r.end === cursor[0] : r.start === cursor[0]);
                if (ref) { event.preventDefault(); replace(input, ref.start, ref.end, ''); return; }
            }
            if (input.form?.classList.contains('chat-input-container') && ['Enter','ArrowUp','ArrowDown','Escape'].includes(event.key)) {
                const forwarded = new KeyboardEvent('keydown', {key:event.key, metaKey:event.metaKey, ctrlKey:event.ctrlKey, shiftKey:event.shiftKey, altKey:event.altKey, cancelable:true});
                if (!input.dispatchEvent(forwarded)) event.preventDefault();
            }
        });
        editor.addEventListener('paste', event => {
            event.preventDefault();
            const cursor = selection(editor);
            if (!cursor || !event.clipboardData || input.disabled) return;
            input.setSelectionRange(...cursor);
            const paste = new ClipboardEvent('paste', {clipboardData:event.clipboardData, cancelable:true, bubbles:true});
            event.stopPropagation();
            if (input.dispatchEvent(paste) && !event.clipboardData.files.length) {
                replace(input, ...cursor, event.clipboardData.getData('text/plain').replace(/\r\n?/g, '\n'));
            }
        });
        editor.addEventListener('drop', e => e.preventDefault());
        return editor;
    }

    function sync(input) {
        if (!input?.matches(source)) return;
        // Cached HTML contains the old editor markup without its listeners.
        if (input.hasAttribute('data-mention-source') && !input.mentionEditor?.isConnected && input.isConnected) {
            if (input.nextElementSibling?.classList.contains('ov-mention-editor')) input.nextElementSibling.remove();
            delete input.mentionEditor;
            delete input.dataset.mentionSource;
        }
        const editor = input.mentionEditor;
        if (!editor && !input.value.includes('](ov://task/')) return;
        const active = document.activeElement === input || document.activeElement === editor;
        const refs = parse(input.value);
        if (!refs.length) {
            if (!editor) return;
            editor.remove();
            delete input.mentionEditor;
            delete input.dataset.mentionSource;
        } else {
            const placeholder = editor?.querySelector('[data-mention-placeholder]');
            const needsEnd = needsPlaceholder(input.value, refs);
            if (!needsEnd) placeholder?.remove();
            if (editor && (!needsEnd || placeholder === editor.lastChild) && serialize(editor) === input.value && editor.querySelectorAll(badge).length === refs.length) return;
            render(editor || createEditor(input), input.value, refs);
        }
        if (active) focus(input, input.selectionStart);
    }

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

    function openPicker(input) {
        const root = document.getElementById('task-mention-picker');
        const picker = window.openVibelySearchableSelector;
        const project = mentionProject(input);
        if (!root || !picker || !input.form || !project || project.endsWith('__all_projects__')) return;
        const dialog = root.querySelector('dialog');
        const search = root.querySelector('[data-searchable-selector-search]');
        const results = root.querySelector('[data-searchable-selector-results]');
        const start = input.selectionStart - 1;
        const initial = input.value;
        if (dialog.open || !/(^|\s)@$/.test(initial.slice(0,start+1))) return;
        root.mentionAnchor = input.form;
        const scope = searchScope(project);
        root.mentionScopeCurrent = () => input.isConnected && mentionProject(input) === project && searchScope(project) === scope;
        root.querySelector('[name=project_id]').value = scope;
        search.value = '';
        results.replaceChildren();
        const events = new AbortController();
        const observer = new ResizeObserver(() => {
            if (!input.isConnected) picker.close(root, false);
            else picker.position(root);
        });
        observer.observe(input.form);
        function finish(insertion) {
            if (events.signal.aborted) return;
            events.abort();
            observer.disconnect();
            window.htmx?.trigger(search, 'htmx:abort');
            picker.close(root, false);
            delete root.mentionAnchor;
            delete root.mentionScopeCurrent;
            if (!input.isConnected || input.value !== initial || mentionProject(input) !== project) return;
            if (insertion) {
                const next = initial.charAt(start + 1);
                // Reuse an existing space and keep punctuation against the badge.
                const space = next !== ' ' && /[\s.,!?;:…)\]}]/.test(next) ? '' : ' ';
                replace(input, start, start + 1 + (next === ' ' ? 1 : 0), insertion + space);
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
        }, {signal:events.signal});
        root.addEventListener('htmx:configRequest', event => {
            event.detail.parameters.mention_project = project;
        }, {signal:events.signal});
        root.addEventListener('htmx:afterSwap', () => {
            results.inert = false;
            if (!dialog.open) return;
            const rows = Array.from(results.querySelectorAll('[data-searchable-selector-option]'));
            const query = search.value.trim().toLowerCase();
            const exact = query && rows.find(row => row.querySelector('.truncate')?.textContent.trim().toLowerCase() === query);
            if (pendingKey) (exact || rows[0])?.click();
            else if (pasted && exact && rows.length === 1) exact.click();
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
            let id = row.dataset.searchableSelectorId;
            // Raw message fields travel to the owning server unchanged.
            const owner = row.dataset.selectorProject || project;
            const prefix = owner.match(/^r-[0-9a-f]{16}-/)?.[0];
            if (prefix && id.startsWith(prefix)) id = id.slice(prefix.length);
            finish(link(row.querySelector('.truncate').textContent, id, input.dataset.mentionProject === owner ? null : owner));
        }, {signal:events.signal});
        search.addEventListener('keydown', event => {
            if (event.isComposing) return;
            if ((event.key === 'Enter' || event.key === 'Tab') && (results.inert || !results.childElementCount)) {
                event.preventDefault(); pendingKey = true;
            }
            if (event.key === 'Backspace' && !search.value) {
                event.preventDefault(); finish('');
            }
        }, {signal:events.signal});
        dialog.addEventListener('close', () => {
            if (!dialog.open) finish();
        }, {signal:events.signal});
        root.querySelector('[data-searchable-selector-trigger]').click();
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
        return text.replace(token, (raw, title, origin, id) => {
            const owner = sourceProject(project, origin, id);
            return owner ? link(title, rawID(id), owner === project ? null : owner) : raw;
        });
    }

    function forDestination(text, project, moveServer, taskID) {
        const destination = destinationProject(project, moveServer);
        let invalid;
        const message = text.replace(token, (raw, title, origin, id) => {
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
    document.addEventListener('htmx:responseError', event => {
        const xhr = event.detail.xhr;
        if (xhr?.status !== 400 || !window.showToast) return;
        let message;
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
        sync(input);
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
        if (!fragment.querySelector(badge)) return;
        const input = event.type === 'cut' ? editorInput(event.target) : null;
        if (event.type === 'cut' && (!input?.mentionEditor || input.disabled || input.readOnly)) return;
        const cursor = input && selection(input.mentionEditor);
        if (input && !cursor) return;
        event.preventDefault();
        event.clipboardData.setData('text/plain', sel.toString());
        // The copy event can target the body. Resolve the selection before losing its pane context.
        const project = originProject(range.commonAncestorContainer);
        if (project) {
            for (const button of fragment.querySelectorAll(badge)) {
                const owner = sourceProject(project, button.dataset.originProject, button.dataset.taskMention);
                if (!owner) return;
                button.dataset.originProject = owner;
                button.dataset.taskMention = rawID(button.dataset.taskMention);
            }
        }
        event.clipboardData.setData(clipboardType, serialize(fragment));
        if (cursor) replace(input, ...cursor, '');
    }
    document.addEventListener('copy', copyMentions);
    document.addEventListener('cut', copyMentions);
    document.addEventListener('paste', event => {
        const input = event.target;
        if (!input.matches(source) || input.disabled || input.readOnly) return;
        const text = event.clipboardData?.getData(clipboardType);
        if (!text) return;
        event.preventDefault();
        event.stopPropagation();
        const project = mentionProject(input);
        let pasted;
        if (!input.dataset.mentionProject) {
            pasted = text.replace(token, (raw, title, origin, id) => origin ? raw : link(title, id, project));
        } else if (input.form?.querySelector('[data-task-server-switch]') &&
            parse(text).every(ref => !ref.project || destinationProject(project, projectServer(ref.project)) === ref.project)) {
            // Match picker insertion. Keep sibling copies qualified until Send checks the destination.
            pasted = historyKey(input, text);
        } else {
            pasted = forDestination(text, project) === null ? null : historyKey(input, text);
        }
        if (pasted !== null) replace(input, input.selectionStart, input.selectionEnd, pasted);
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
    window.ovTaskMentions = {render, sync, serialize, focus, historyKey, forDestination};
})();
