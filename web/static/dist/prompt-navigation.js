// Shared task/chat prompt navigation. The existing thread controller owns
// transcript rendering, history requests and scroll intent.
(function () {
    'use strict';
    const views = new Map();
    let serial = 0;
    const reduced = () => matchMedia('(prefers-reduced-motion: reduce)').matches;
    const userSelector = '.chat-bubble-user-msg';
    function element(tag, className, text) {
        const node = document.createElement(tag);
        node.className = className;
        if (text) node.textContent = text;
        return node;
    }
    function button(className, text) {
        const node = element('button', className, text);
        node.type = 'button';
        return node;
    }
    function mount(messages) {
        const lifetime = new AbortController();
        const listen = (node, type, fn, options = {}) => node.addEventListener(type, fn, {...options, signal: lifetime.signal});
        const host = messages.parentElement;
        // Cached HTML can contain controls, but never their original listeners.
        host.querySelectorAll(':scope > [data-prompt-navigation]').forEach(node => node.remove());
        const nav = element('nav', 'ov-prompt-navigation');
        nav.dataset.promptNavigation = '';
        nav.hidden = true;
        nav.setAttribute('aria-label', 'User prompts');
        const toggle = button('ov-prompt-toggle', 'Prompts');
        toggle.setAttribute('aria-expanded', 'false');
        const rail = element('div', 'ov-prompt-rail');
        rail.setAttribute('aria-label', 'Jump to a prompt');
        const panel = element('div', 'ov-prompt-panel');
        panel.id = 'prompt-list-' + ++serial;
        panel.hidden = true;
        toggle.setAttribute('aria-controls', panel.id);
        const heading = element('div', 'ov-prompt-panel-heading', 'Prompts');
        const close = button('ov-prompt-close', '×');
        close.setAttribute('aria-label', 'Close prompts');
        heading.append(close);
        const search = element('input', 'ov-prompt-search');
        search.type = 'search';
        search.placeholder = 'Filter prompts';
        search.setAttribute('aria-label', 'Filter prompts');
        const older = button('ov-prompt-older', 'Load earlier prompts');
        const newer = button('ov-prompt-older', 'Newer messages');
        newer.hidden = true;
        const latest = button('ov-prompt-latest', 'Return to latest');
        latest.hidden = !messages.hasAttribute('data-prompt-history');
        const status = element('div', 'ov-prompt-status');
        status.setAttribute('role', 'status');
        const list = element('div', 'ov-prompt-list');
        panel.append(heading, search, older, newer, status, list);
        const preview = element('div', 'ov-prompt-preview');
        preview.id = 'prompt-preview-' + serial;
        preview.setAttribute('role', 'tooltip');
        preview.hidden = true;
        const title = element('div', 'ov-prompt-preview-title');
        const excerpt = element('div', 'ov-prompt-preview-excerpt');
        preview.append(title, excerpt);
        nav.append(toggle, latest, rail, panel, preview);
        host.append(nav);
        let entries = [], hover = null, timer = null, frame = null, drag = null, suppressClick = false;
        let disposed = false, loading = false, loadError = '', requestTimer = null, current = null, highlighted = null, widthTarget = null;
        const history = window.createPromptHistory?.(messages, () => refresh());
        const identities = new WeakMap();
        const visibleTargets = new Set(), observedTargets = new Set();
        const intersection = new IntersectionObserver(records => {
            records.forEach(record => {
                if (record.isIntersecting) visibleTargets.add(record.target);
                else visibleTargets.delete(record.target);
            });
            schedule();
        }, {root: messages, rootMargin: '-16px 0px 0px 0px'});
        const observer = new MutationObserver(records => {
            // Output tokens and virtual assistant rows do not change the index.
            if (records.some(record => record.type === 'attributes' || record.target.parentElement?.closest(userSelector) || record.target.closest?.(userSelector) ||
                [...record.addedNodes, ...record.removedNodes].some(node => node.nodeType === 1 &&
                    (node.matches('[data-execution-pair], [data-earlier-loader], ' + userSelector) || node.querySelector(userSelector))))) refresh();
        });
        observer.observe(messages, {childList: true, subtree: true, characterData: true, attributes: true, attributeFilter: ['data-transcript-hydrating']});
        const resize = new ResizeObserver(() => schedule());
        resize.observe(messages);
        resize.observe(host);
        function label(bubble) {
            return (bubble.querySelector('.chat-bubble-inner .whitespace-pre-wrap')?.textContent ||
                bubble.querySelector('.chat-bubble-inner')?.textContent || '').trim().slice(0, 2000) || 'Attachment';
        }
        function hidePreview() {
            clearTimeout(timer);
            timer = null;
            preview.hidden = true;
            hover = null;
            entries.forEach(entry => {
                entry.marker.style.removeProperty('--prompt-progress');
                entry.marker.removeAttribute('data-hovered');
                entry.marker.removeAttribute('aria-describedby');
            });
        }
        function showPreview(entry) {
            if (disposed || !panel.hidden) return;
            if (!entry.target?.isConnected && history && entry.execID) {
                title.textContent = entry.label;
                excerpt.textContent = entry.preview || 'Loading preview…';
                excerpt.hidden = false;
                if (!entry.previewPending && entry.preview === undefined) {
                    entry.previewPending = true;
                    history.preview(entry.execID).then(data => {
                        entry.preview = data.response || ''; entry.previewPending = false;
                        if (hover === entry) showPreview(entry);
                    }).catch(error => {
                        entry.previewPending = false;
                        if (hover === entry) excerpt.textContent = 'Preview unavailable. Hover again to retry.';
                    });
                }
                preview.hidden = false;
                entry.marker.setAttribute('aria-describedby', preview.id);
                positionPreview(entry);
                return;
            }
            title.textContent = entry.label;
            const pair = entry.target?.closest('[data-execution-pair]');
            const response = pair?.querySelector('.chat-bubble-assistant-msg .chat-bubble-inner');
            excerpt.textContent = (response ? (window.getChatPromptPreview?.(response) || response.querySelector('.chat-markdown')?.innerText ||
                (response.querySelector('.chat-stream-content') ? '' : response.innerText)) : '').trim().slice(0, 500);
            excerpt.hidden = !excerpt.textContent;
            preview.hidden = false;
            entry.marker.setAttribute('aria-describedby', preview.id);
            positionPreview(entry);
        }
        function positionPreview(entry) {
            const bounds = entry.marker.getBoundingClientRect();
            const owner = nav.getBoundingClientRect();
            preview.style.top = Math.max(8 - owner.top, Math.min(bounds.top - owner.top - preview.offsetHeight / 2,
                innerHeight - owner.top - preview.offsetHeight - 8)) + 'px';
        }
        function point(entry, immediate = false) {
            if (hover === entry) return;
            hidePreview();
            hover = entry;
            const index = entries.indexOf(entry);
            entries.forEach((item, i) => {
                const distance = Math.abs(i - index);
                item.marker.style.setProperty('--prompt-progress', String([1, .7, .4, .2][distance] || 0));
            });
            entry.marker.dataset.hovered = '';
            if (immediate) showPreview(entry);
            else timer = setTimeout(() => showPreview(entry), 150);
        }
        function park() {
            const tracker = window.resolveScrollTracker?.('scrollTracker_' + messages.id, messages);
            if (tracker) {
                tracker._userInteracting = false;
                tracker.userScrolledUp = true;
                window._chatScrollIntentRevision = (window._chatScrollIntentRevision || 0) + 1;
                window.advanceChatSendIntentScopeRevision?.(messages);
                tracker.intentRevision = window._chatScrollIntentRevision;
                tracker.onIntentChange?.();
            }
        }
        function jump(entry, scrub = false) {
            if (!entry.target?.isConnected || !messages.contains(entry.target)) {
                if (!scrub && history && entry.execID) {
                    loadError = '';
                    park();
                    history.open(entry.execID).catch(error => {
                        if (error.name !== 'AbortError') { loadError = error.message; setPanel(true); }
                    });
                }
                return;
            }
            history?.cancel();
            loadError = '';
            park();
            entry.bubble = entry.reveal();
            entry.target = entry.bubble;
            const offset = entry.bubble.getBoundingClientRect().top - messages.getBoundingClientRect().top - messages.clientTop;
            messages.scrollTo({top: messages.scrollTop + offset,
                behavior: scrub || reduced() || Math.abs(offset) > messages.clientHeight ? 'instant' : 'smooth'});
            if (!scrub && !reduced()) {
                highlighted?.cancel();
                highlighted = entry.bubble.animate([{backgroundColor: 'color-mix(in srgb, currentColor 14%, transparent)'},
                    {backgroundColor: 'color-mix(in srgb, currentColor 14%, transparent)', offset: .35},
                    {backgroundColor: getComputedStyle(entry.bubble).backgroundColor}], {duration: 1400, easing: 'ease-out'});
            }
            schedule();
        }
        function setPanel(open, restoreFocus = false) {
            hidePreview();
            panel.hidden = !open;
            toggle.setAttribute('aria-expanded', String(open));
            if (open) { renderList(); search.focus(); }
            else if (restoreFocus) toggle.focus();
        }
        function renderList() {
            const query = search.value.trim().toLocaleLowerCase();
            const focusedID = list.contains(document.activeElement) ? document.activeElement.dataset.promptId : null;
            let focusedRow;
            list.replaceChildren();
            entries.forEach(entry => {
                if (!entry.label.toLocaleLowerCase().includes(query)) return;
                const row = button('ov-prompt-list-item', entry.label);
                row.dataset.promptId = entry.id;
                if (entry.id === focusedID) focusedRow = row;
                if (entry === current) row.setAttribute('aria-current', 'true');
                row.addEventListener('click', () => { jump(entry); setPanel(false, true); });
                list.append(row);
            });
            if (focusedID) (focusedRow || search).focus({preventScroll: true});
            older.hidden = history?.page ? !history.page.has_earlier : !history?.error && !messages.querySelector('[data-earlier-loader]');
            newer.hidden = !history?.page?.has_newer;
            older.disabled = loading;
            older.textContent = loading ? 'Loading…' : history?.error ? 'Retry prompt index' : history?.page ? 'Older messages' : 'Load earlier prompts';
            status.textContent = loadError || history?.error || (list.children.length ? '' : 'No matching prompts');
        }
        function refresh() {
            if (disposed) return;
            const previous = new Map(entries.map(entry => [entry.id, entry]));
            const rows = window.getChatPromptRows?.(messages) || Array.from(messages.querySelectorAll(userSelector), bubble => ({bubble, target: bubble, reveal: () => bubble}));
            const ordinals = new Map();
            const next = rows.map(({bubble, target, reveal}) => {
                const pair = target.closest('[data-execution-pair]');
                const ordinal = ordinals.get(pair) || 0;
                ordinals.set(pair, ordinal + 1);
                let id = identities.get(bubble);
                if (!id) {
                    id = pair?.dataset.execId ? pair.dataset.execId + ':' + ordinal : 'bubble-' + ++serial;
                    identities.set(bubble, id);
                }
                const entry = previous.get(id) || {id, marker: button('ov-prompt-marker')};
                entry.execID = pair?.dataset.execId;
                entry.bubble = bubble;
                entry.target = target;
                entry.reveal = reveal;
                entry.region = pair || target;
                entry.label = label(bubble);
                return entry;
            });
            if (history?.items.length) {
                const live = new Map(next.filter(entry => entry.execID).map(entry => [entry.execID, entry]));
                const indexed = history.items.map(item => {
                    const mounted = live.get(item.id);
                    if (mounted) { live.delete(item.id); return mounted; }
                    const id = item.id + ':0';
                    const entry = previous.get(id) || {id, marker: button('ov-prompt-marker')};
                    Object.assign(entry, {execID: item.id, label: item.label, target: null, region: null, bubble: null});
                    return entry;
                });
                next.splice(0, next.length, ...indexed, ...next.filter(entry => !entry.execID || live.has(entry.execID)));
            }
            const changed = next.length !== entries.length || next.some((entry, i) => entry !== entries[i]);
            entries = next;
            const firstRegion = entries.find(entry => entry.region)?.region;
            if (widthTarget !== firstRegion) {
                if (widthTarget) resize.unobserve(widthTarget);
                widthTarget = firstRegion;
                if (widthTarget) resize.observe(widthTarget);
            }
            const targets = new Set(entries.map(entry => entry.region).filter(Boolean));
            observedTargets.forEach(target => {
                if (!targets.has(target)) { intersection.unobserve(target); observedTargets.delete(target); visibleTargets.delete(target); }
            });
            targets.forEach(target => {
                if (!observedTargets.has(target)) { observedTargets.add(target); intersection.observe(target); }
            });
            if (changed) {
                const focusedMarker = rail.contains(document.activeElement) ? document.activeElement : null;
                hidePreview();
                rail.replaceChildren(...entries.map(entry => entry.marker));
                if (focusedMarker) {
                    (rail.contains(focusedMarker) ? focusedMarker : toggle).focus({preventScroll: true});
                }
            }
            entries.forEach((entry, index) => {
                entry.marker.setAttribute('aria-label', 'Jump to prompt ' + (index + 1) + ': ' + entry.label.slice(0, 160));
                entry.marker.dataset.promptId = entry.id;
            });
            if (!panel.hidden) renderList();
            schedule();
        }
        function schedule() {
            if (disposed || frame !== null) return;
            frame = requestAnimationFrame(() => { frame = null; position(); });
        }
        function position() {
            if (!messages.isConnected) return;
            const bounds = messages.getBoundingClientRect();
            const available = messages.getClientRects().length && bounds.width && bounds.height &&
                !messages.closest('[data-workspace-hidden="true"]') && !messages.hasAttribute('data-transcript-hydrating');
            nav.hidden = !available || (!entries.length && !history?.error && !history?.page && !messages.querySelector('[data-earlier-loader]'));
            if (nav.hidden) { hidePreview(); return; }
            // Use the transcript gutter when it exists; otherwise offer the list.
            const first = entries.find(entry => entry.region)?.region.getBoundingClientRect();
            const hostBounds = host.getBoundingClientRect();
            const gutter = first ? first.left - hostBounds.left : 0;
            nav.dataset.rail = String(entries.length >= 4 && gutter >= 48 && bounds.width >= 480);
            nav.style.left = Math.max(4, bounds.left - hostBounds.left + 8) + 'px';
            rail.style.maxHeight = Math.min(bounds.height * .7, 640) + 'px';
            const visible = entries.filter(entry => visibleTargets.has(entry.region));
            const active = visible[0] || (entries.includes(current) ? current : null);
            entries.forEach(entry => entry.marker.setAttribute('aria-current', String(visible.includes(entry))));
            if (active !== current) {
                current = active;
                if (!drag && !hover && current) {
                    const marker = current.marker;
                    if (marker.offsetTop < rail.scrollTop) rail.scrollTop = marker.offsetTop;
                    else if (marker.offsetTop + marker.offsetHeight > rail.scrollTop + rail.clientHeight)
                        rail.scrollTop = marker.offsetTop + marker.offsetHeight - rail.clientHeight;
                }
            }
        }
        const entryAt = target => {
            const marker = target?.closest?.('.ov-prompt-marker');
            return marker && entries.find(entry => entry.marker === marker);
        };
        listen(toggle, 'click', () => setPanel(panel.hidden));
        listen(close, 'click', () => setPanel(false, true));
        listen(search, 'input', renderList);
        listen(rail, 'pointerover', event => { const entry = entryAt(event.target); if (entry && !drag) point(entry); });
        listen(rail, 'focusin', event => { const entry = entryAt(event.target); if (entry) point(entry, true); });
        listen(nav, 'focusout', event => { if (!nav.contains(event.relatedTarget)) hidePreview(); });
        listen(nav, 'pointerleave', () => { if (!drag && !rail.contains(document.activeElement)) hidePreview(); });
        listen(rail, 'scroll', () => {
            const focused = entryAt(document.activeElement);
            const bounds = rail.getBoundingClientRect();
            const marker = focused?.marker.getBoundingClientRect();
            if (marker && marker.bottom > bounds.top && marker.top < bounds.bottom) {
                point(focused, true);
                showPreview(focused);
            } else hidePreview();
        }, {passive: true});
        listen(rail, 'click', event => {
            if (suppressClick) { suppressClick = false; return; }
            const entry = entryAt(event.target);
            if (entry) jump(entry);
        });
        listen(rail, 'pointerdown', event => {
            const entry = entryAt(event.target);
            if (event.button !== 0 || !entry || event.pointerType === 'touch') return;
            drag = {id: event.pointerId, entry};
            suppressClick = false;
            rail.setPointerCapture(event.pointerId);
            rail.dataset.scrubbing = '';
            point(entry, true);
        });
        listen(rail, 'pointermove', event => {
            if (!drag || drag.id !== event.pointerId) return;
            const bounds = rail.getBoundingClientRect();
            const y = Math.max(bounds.top, Math.min(event.clientY, bounds.bottom - 1));
            const entry = entryAt(document.elementFromPoint(bounds.left + 10, y));
            if (entry && entry !== drag.entry) {
                drag.entry = entry;
                suppressClick = true;
                point(entry, true);
                jump(entry, true);
            }
        });
        function stopDrag() {
            if (!drag) return;
            const id = drag.id;
            drag = null;
            delete rail.dataset.scrubbing;
            if (rail.hasPointerCapture(id)) rail.releasePointerCapture(id);
        }
        listen(rail, 'pointerup', event => {
            if (!drag || drag.id !== event.pointerId) return;
            // Capture retargets the click to the rail. Resolve a stationary press
            // from the saved marker before releasing capture instead.
            if (!suppressClick) jump(drag.entry);
            suppressClick = true;
            stopDrag();
        });
        ['pointercancel', 'lostpointercapture'].forEach(type => listen(rail, type, stopDrag));
        listen(nav, 'keydown', event => {
            if (event.key === 'Escape') {
                event.preventDefault(); event.stopPropagation();
                stopDrag(); setPanel(false); hidePreview(); toggle.focus();
                return;
            }
            const entry = entryAt(event.target);
            if (!entry || !['ArrowUp', 'ArrowDown', 'Home', 'End'].includes(event.key)) return;
            event.preventDefault(); event.stopPropagation();
            const index = entries.indexOf(entry);
            const next = event.key === 'Home' ? 0 : event.key === 'End' ? entries.length - 1 : index + (event.key === 'ArrowDown' ? 1 : -1);
            entries[Math.max(0, Math.min(entries.length - 1, next))].marker.focus();
        });
        listen(document, 'pointerdown', event => { if (!nav.contains(event.target)) { setPanel(false); hidePreview(); } });
        listen(messages, 'scroll', schedule, {passive: true});
        listen(window, 'resize', schedule, {passive: true});
        function finishLoad(failed) {
            if (!loading || disposed) return;
            loading = false;
            clearTimeout(requestTimer);
            loadError = failed ? 'Could not load earlier prompts. Try again.' : '';
            refresh();
        }
        listen(latest, 'click', () => history?.close());
        async function pageHistory(mode) {
            const item = mode === 'older' ? history.page.items[0] : history.page.items.at(-1);
            if (loading || !item) return;
            loading = true; loadError = ''; renderList();
            try { await history.open(item.id, mode); setPanel(false); }
            catch (error) { if (error.name !== 'AbortError') loadError = error.message; }
            finally { loading = false; renderList(); }
        }
        listen(newer, 'click', () => pageHistory('newer'));
        listen(older, 'click', () => {
            if (history?.error) { history.retry(); return; }
            if (history?.page) { pageHistory('older'); return; }
            const loader = messages.querySelector('[data-earlier-loader]');
            if (!loader || loading || messages.dataset.earlierRequestLoading === 'true' || messages.dataset.earlierAnchorRestoring === 'true') return;
            park();
            loading = true;
            loadError = '';
            renderList();
            // Reuse the authorized, cursor-based HTMX request and its scroll-anchor
            // restoration. Do not fetch a second copy or expand all history at once.
            const completed = event => {
                const ok = event.detail?.successful;
                Promise.resolve(messages._chatEarlierHydrationPromise).then(() => finishLoad(!ok));
            };
            loader.addEventListener('htmx:afterRequest', completed, {once: true, signal: lifetime.signal});
            requestTimer = setTimeout(() => finishLoad(true), 30000);
            loader.dispatchEvent(new CustomEvent('ov:load-earlier', {bubbles: true}));
        });
        refresh();
        return {
            refresh,
            isMounted: () => nav.isConnected && messages.parentElement === host,
            destroy() {
                disposed = true;
                history?.destroy();
                stopDrag(); lifetime.abort(); observer.disconnect(); resize.disconnect(); intersection.disconnect();
                clearTimeout(timer); clearTimeout(requestTimer); cancelAnimationFrame(frame);
                highlighted?.cancel(); nav.remove();
            }
        };
    }
    window.initPromptNavigation = function (root = document) {
        views.forEach((view, messages) => {
            if (!messages.isConnected || !view.isMounted()) { view.destroy(); views.delete(messages); }
        });
        const nodes = root.matches?.('[data-chat-transcript]') ? [root] : root.querySelectorAll('[data-chat-transcript]');
        nodes.forEach(messages => {
            if (messages.closest('[data-thread-refresh-preview]') || messages.hasAttribute('data-new-task-transcript')) return;
            if (!views.has(messages)) views.set(messages, mount(messages));
            else views.get(messages).refresh();
        });
    };
    document.addEventListener('DOMContentLoaded', () => window.initPromptNavigation());
    document.addEventListener('htmx:afterSwap', () => window.initPromptNavigation());
    document.addEventListener('htmx:historyRestore', () => window.initPromptNavigation());
    document.addEventListener('htmx:beforeCleanupElement', event => {
        const root = event.detail.elt;
        views.forEach((view, messages) => {
            if (root === messages || root.contains(messages)) { view.destroy(); views.delete(messages); }
        });
    });
    window.addEventListener('pagehide', () => { views.forEach(view => view.destroy()); views.clear(); });
    window.addEventListener('pageshow', () => window.initPromptNavigation());
    if (document.readyState !== 'loading') window.initPromptNavigation();
})();
