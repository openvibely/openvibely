// Shared task/chat prompt navigation. The existing thread controller owns
// transcript rendering, history requests and scroll intent.
(function () {
    'use strict';
    const views = new Map();
    let serial = 0;
    const reduced = () => matchMedia('(prefers-reduced-motion: reduce)').matches;
    const userSelector = '.chat-bubble-user-msg';
    function element(tag, className) {
        const node = document.createElement(tag);
        node.className = className;
        return node;
    }
    function button(className) {
        const node = element('button', className);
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
        const rail = element('div', 'ov-prompt-rail');
        rail.setAttribute('aria-label', 'Jump to a prompt');
        rail.tabIndex = -1;
        const preview = element('div', 'ov-prompt-preview');
        preview.id = 'prompt-preview-' + ++serial;
        preview.setAttribute('role', 'tooltip');
        preview.hidden = true;
        const title = element('div', 'ov-prompt-preview-title');
        const excerpt = element('div', 'ov-prompt-preview-excerpt');
        const loading = element('div', 'ov-prompt-preview-loading');
        loading.setAttribute('role', 'status');
        loading.setAttribute('aria-label', 'Loading preview');
        for (let i = 0; i < 4; i++) loading.append(element('span', 'composer-action-skeleton'));
        loading.hidden = true;
        preview.append(loading, title, excerpt);
        nav.append(rail, preview);
        host.append(nav);
        let entries = [], hover = null, timer = null, dismissTimer = null, frame = null, waveFrame = null, waveTime = 0, drag = null, suppressClick = false;
        let alignRail = true, railHeight = 0, wasAtLatest = false;
        let disposed = false, current = null, highlighted = null, widthTarget = null, pointerY = null, pointerInRail = false;
        const history = window.createPromptHistory?.(messages, () => refresh());
        const identities = new WeakMap();
        const observedTargets = new Set();
        // Observer notifications wake the rail when content moves, but their
        // geometry can predate scroll restoration or a cached pane reopening.
        const intersection = new IntersectionObserver(() => schedule(),
            {root: messages, rootMargin: '-16px 0px 0px 0px'});
        const observer = new MutationObserver(records => {
            // Output tokens and virtual assistant rows do not change the index.
            if (records.some(record => record.type === 'attributes' || record.target.parentElement?.closest(userSelector) || record.target.closest?.(userSelector) ||
                [...record.addedNodes, ...record.removedNodes].some(node => node.nodeType === 1 &&
                    (node.matches('[data-execution-pair], [data-earlier-loader], ' + userSelector) || node.querySelector(userSelector))))) refresh();
        });
        observer.observe(messages, {childList: true, subtree: true, characterData: true, attributes: true, attributeFilter: ['data-transcript-hydrating']});
        const resize = new ResizeObserver(changes => {
            if (changes.some(change => change.target === preview)) updatePreviewFade();
            if (changes.some(change => change.target !== preview)) schedule();
        });
        resize.observe(preview);
        resize.observe(messages);
        resize.observe(host);
        if (host.parentElement) resize.observe(host.parentElement);
        resize.observe(rail);
        function label(bubble) {
            return (bubble.querySelector('.chat-bubble-inner .whitespace-pre-wrap')?.textContent ||
                bubble.querySelector('.chat-bubble-inner')?.textContent || '').trim().slice(0, 2000) || 'Attachment';
        }
        function stopWave() {
            cancelAnimationFrame(waveFrame);
            waveFrame = null;
            waveTime = 0;
            pointerInRail = false;
            pointerY = null;
            delete rail.dataset.wave;
            entries.forEach(entry => {
                if (entry.progress > 0) entry.marker.style.removeProperty('--prompt-progress');
                entry.progress = 0;
            });
        }
        function tickWave(now) {
            waveFrame = null;
            if (disposed || reduced() || !entries.length) {
                waveTime = 0;
                delete rail.dataset.wave;
                return;
            }
            const dt = waveTime ? Math.max(1, Math.min(50, now - waveTime)) : 16.667;
            waveTime = now;
            const step = dt / 16.667;
            const attack = 1 - Math.pow(1 - 0.46, step);
            const decay = 1 - Math.pow(1 - 0.085, step);
            // Read geometry once before any style writes to avoid layout thrashing.
            let centers = null;
            if (pointerInRail && pointerY !== null) {
                const railTop = rail.getBoundingClientRect().top - rail.scrollTop;
                centers = entries.map(entry => railTop + entry.marker.offsetTop + entry.marker.offsetHeight / 2);
            }
            rail.dataset.wave = 'liquid';
            const sigma = 18;
            let needsMore = false;
            for (let i = 0; i < entries.length; i++) {
                const entry = entries[i];
                let target = 0;
                if (centers) {
                    const dy = centers[i] - pointerY;
                    const g = Math.exp(-(dy * dy) / (2 * sigma * sigma));
                    target = g < 0.012 ? 0 : g;
                }
                const prev = entry.progress || 0;
                if (prev === 0 && target === 0) continue;
                const next = prev + (target - prev) * (target > prev ? attack : decay);
                if (Math.abs(target - next) < 0.003) entry.progress = target;
                else { entry.progress = next; needsMore = true; }
                if (entry.progress > 0) entry.marker.style.setProperty('--prompt-progress', entry.progress.toFixed(4));
                else entry.marker.style.removeProperty('--prompt-progress');
            }
            if (needsMore) waveFrame = requestAnimationFrame(tickWave);
            else {
                waveTime = 0;
                if (!pointerInRail) delete rail.dataset.wave;
            }
        }
        function startWave() {
            if (disposed || reduced() || waveFrame !== null) return;
            waveFrame = requestAnimationFrame(tickWave);
        }
        function dismissPreview() {
            clearTimeout(dismissTimer);
            dismissTimer = null;
            clearTimeout(timer);
            timer = null;
            preview.hidden = true;
            delete nav.dataset.previewGlide;
            hover = null;
            entries.forEach(entry => {
                entry.marker.removeAttribute('data-hovered');
                entry.marker.removeAttribute('aria-describedby');
            });
        }
        function hidePreview() {
            stopWave();
            dismissPreview();
            entries.forEach(entry => entry.marker.style.removeProperty('--prompt-progress'));
        }
        function showPreview(entry, glide = false, deferFetch = false) {
            clearTimeout(timer);
            timer = null;
            if (disposed) return;
            const canGlide = glide && !preview.hidden && !reduced();
            if (canGlide) nav.dataset.previewGlide = 'true';
            else delete nav.dataset.previewGlide;
            if (!entry.target?.isConnected && history && entry.execID) {
                const item = history.items.find(item => item.id === entry.execID);
                const cached = item?.preview;
                renderPreview(entry, cached);
                if (!cached) {
                    if (deferFetch && !item?.pending) timer = setTimeout(() => loadPreview(entry), 150);
                    else loadPreview(entry);
                }
                return;
            }
            const pair = entry.target?.closest('[data-execution-pair]');
            const response = pair?.querySelector('.chat-bubble-assistant-msg .chat-bubble-inner');
            const text = (response ? (window.getChatPromptPreview?.(response) || response.querySelector('.chat-markdown')?.innerText ||
                (response.querySelector('.chat-stream-content') ? '' : response.innerText)) : '').trim().slice(0, 240);
            history?.remember?.(entry.execID, entry.label, text);
            renderPreview(entry, {prompt: entry.label, response: text});
        }
        function renderPreview(entry, data) {
            if (disposed || hover !== entry) return;
            loading.hidden = !!data;
            title.hidden = !data;
            title.textContent = data?.prompt || entry.label;
            excerpt.textContent = data?.response || '';
            excerpt.hidden = !excerpt.textContent;
            preview.hidden = false;
            entry.marker.setAttribute('aria-describedby', preview.id);
            updatePreviewFade();
            positionPreview(entry);
        }
        function loadPreview(entry) {
            timer = null;
            history.preview(entry.execID).then(data => renderPreview(entry, data)).catch(() => {
                renderPreview(entry, {response: 'Preview unavailable. Hover again to retry.'});
            });
        }
        function updatePreviewFade() {
            if (preview.hidden) return;
            title.toggleAttribute('data-overflow', title.scrollWidth > title.clientWidth);
            const clipped = excerpt.scrollHeight > excerpt.clientHeight;
            excerpt.toggleAttribute('data-overflow', clipped);
            if (clipped) {
                // A wrapped line can end well before the card edge. Fade the text itself.
                const range = document.createRange();
                range.selectNodeContents(excerpt);
                const box = excerpt.getBoundingClientRect();
                const last = Array.from(range.getClientRects()).findLast(rect => rect.top < box.bottom);
                excerpt.style.setProperty('--line-end', last ? (last.right - box.left) + 'px' : '100%');
            }
        }
        function positionPreview(entry) {
            const bounds = entry.marker.getBoundingClientRect();
            const owner = nav.getBoundingClientRect();
            preview.style.top = Math.max(8 - owner.top, Math.min(bounds.top - owner.top - preview.offsetHeight / 2,
                innerHeight - owner.top - preview.offsetHeight - 8)) + 'px';
        }
        function point(entry, immediate = false, options = {}) {
            if (hover === entry) {
                if (immediate && !options.deferFetch && timer !== null) showPreview(entry);
                return;
            }
            const wasOpen = !preview.hidden;
            const keepWave = Boolean(options.liquid);
            if (keepWave) {
                clearTimeout(timer);
                timer = null;
                entries.forEach(item => {
                    item.marker.removeAttribute('data-hovered');
                    item.marker.removeAttribute('aria-describedby');
                });
            } else {
                stopWave();
                dismissPreview();
            }
            hover = entry;
            if (!keepWave) {
                const index = entries.indexOf(entry);
                entries.forEach((item, i) => {
                    const distance = Math.abs(i - index);
                    const value = [1, .7, .4, .2][distance] || 0;
                    const prev = item.progress || 0;
                    item.progress = value;
                    if (value > 0) item.marker.style.setProperty('--prompt-progress', String(value));
                    else if (prev > 0) item.marker.style.removeProperty('--prompt-progress');
                });
            }
            entry.marker.dataset.hovered = '';
            const glide = Boolean(options.glide) && wasOpen;
            if (immediate || (options.glide && wasOpen)) showPreview(entry, glide, options.deferFetch);
            else timer = setTimeout(() => showPreview(entry, false), 150);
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
                    park();
                    history.open(entry.execID).catch(() => { /* Keep the current transcript; the server logs failed requests. */ });
                }
                return;
            }
            history?.cancel();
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
                    Object.assign(entry, {execID: item.id, label: item.preview?.prompt || item.label || 'Prompt', target: null, region: null, bubble: null, reveal: null});
                    return entry;
                });
                next.splice(0, next.length, ...indexed, ...next.filter(entry => !entry.execID || live.has(entry.execID)));
            }
            if (history && history.ready === false) next.length = 0;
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
                if (!targets.has(target)) { intersection.unobserve(target); observedTargets.delete(target); }
            });
            targets.forEach(target => {
                if (!observedTargets.has(target)) { observedTargets.add(target); intersection.observe(target); }
            });
            if (changed) {
                alignRail = true;
                const focusedMarker = rail.contains(document.activeElement) ? document.activeElement : null;
                hidePreview();
                rail.replaceChildren(...entries.map(entry => entry.marker));
                if (focusedMarker) {
                    (rail.contains(focusedMarker) ? focusedMarker : rail).focus({preventScroll: true});
                }
            }
            entries.forEach((entry, index) => {
                entry.marker.setAttribute('aria-label', 'Jump to prompt ' + (index + 1) + ': ' + entry.label.slice(0, 160));
                entry.marker.dataset.promptId = entry.id;
            });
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
            if (!available || !entries.length) { nav.hidden = true; hidePreview(); return; }
            const visible = entries.filter(entry => {
                const rect = entry.region?.getBoundingClientRect();
                return rect && rect.bottom > bounds.top + 16 && rect.top < bounds.bottom && rect.height > 0;
            });
            // Set before revealing: the layout reads below would otherwise animate markers from idle.
            entries.forEach(entry => entry.marker.setAttribute('aria-current', String(visible.includes(entry))));
            nav.hidden = false;
            // Show markers only when the transcript has room for a gutter.
            const first = entries.find(entry => entry.region)?.region.getBoundingClientRect();
            const hostBounds = host.getBoundingClientRect();
            const gutter = first ? first.left - hostBounds.left : 0;
            nav.dataset.rail = String(entries.length >= 4 && gutter >= 48 && bounds.width >= 480);
            nav.style.left = Math.max(4, bounds.left - hostBounds.left + 8) + 'px';
            // Center on the transcript plus the composer below it, not just the transcript.
            let paneBottom = hostBounds.bottom;
            for (let node = host.nextElementSibling; node; node = node.nextElementSibling) {
                const box = node.getBoundingClientRect();
                if (box.height) paneBottom = Math.max(paneBottom, box.bottom);
            }
            // Keep the measured full-pane height independent of the host's
            // height. A bottom offset shrinks with the host immediately, before
            // the resize observer can update it, causing a one-frame jump.
            nav.style.bottom = 'auto';
            nav.style.height = (paneBottom - hostBounds.top) + 'px';
            // Composer controls can load later and shrink the transcript. Size
            // the rail from the same full pane used for its center so it stays put.
            rail.style.maxHeight = Math.min((paneBottom - hostBounds.top) * .7, 640) + 'px';
            // A smaller viewport can hide the current ticks without changing
            // which prompt is active. Recheck alignment after layout changes.
            const nextRailHeight = rail.clientHeight;
            if (nextRailHeight !== railHeight) alignRail = true;
            railHeight = nextRailHeight;
            const active = visible[0] || (entries.includes(current) ? current : null);
            if (active !== current) alignRail = true;
            current = active;
            // Composer growth and transcript bottom restoration can happen in
            // separate frames while the same prompt remains visible.
            const atLatest = !messages.hasAttribute('data-prompt-history') &&
                messages.scrollHeight - messages.scrollTop - messages.clientHeight <= 2;
            if (atLatest !== wasAtLatest) alignRail = true;
            wasAtLatest = atLatest;
            if (alignRail && nav.dataset.rail === 'true' && !drag && !hover && current) {
                alignRail = false;
                if (atLatest) rail.scrollTop = rail.scrollHeight;
                else {
                    const marker = current.marker;
                    if (marker.offsetTop < rail.scrollTop) rail.scrollTop = marker.offsetTop;
                    else if (marker.offsetTop + marker.offsetHeight > rail.scrollTop + rail.clientHeight)
                        rail.scrollTop = marker.offsetTop + marker.offsetHeight - rail.clientHeight;
                }
            }
            updateRailFades();
        }
        function updateRailFades() {
            rail.toggleAttribute('data-fade-top', rail.scrollTop > 1);
            rail.toggleAttribute('data-fade-bottom', rail.scrollHeight - rail.clientHeight - rail.scrollTop > 1);
        }
        const entryAt = target => {
            const marker = target?.closest?.('.ov-prompt-marker');
            return marker && entries.find(entry => entry.marker === marker);
        };
        function leaveRail() {
            if (drag) return;
            if (!reduced() && (pointerInRail || waveFrame !== null)) {
                dismissPreview();
                pointerInRail = false;
                pointerY = null;
                startWave();
                return;
            }
            hidePreview();
        }
        function pointerInsideNav(event) {
            if (!event || (!event.clientX && !event.clientY)) return true;
            const inBox = rect => event.clientX >= rect.left && event.clientX <= rect.right && event.clientY >= rect.top && event.clientY <= rect.bottom;
            return inBox(rail.getBoundingClientRect()) || (!preview.hidden && inBox(preview.getBoundingClientRect()));
        }
        listen(rail, 'pointerover', event => {
            const entry = entryAt(event.target);
            if (!entry || drag) return;
            clearTimeout(dismissTimer);
            const livePointer = event.pointerType !== 'touch' && !reduced() && Boolean(event.clientX || event.clientY);
            if (livePointer) {
                pointerInRail = true;
                pointerY = event.clientY;
                point(entry, true, {liquid: true, glide: true, deferFetch: true});
                startWave();
                return;
            }
            const hoverPointer = event.pointerType !== 'touch';
            point(entry, hoverPointer, {glide: true, deferFetch: hoverPointer});
        });
        listen(rail, 'focusin', event => { const entry = entryAt(event.target); if (entry) point(entry, true); });
        listen(nav, 'focusout', event => { if (!nav.contains(event.relatedTarget)) hidePreview(); });
        // The navigation wrapper spans the transcript; dismiss from the actual
        // hover surfaces, allowing time to cross the gap into the preview.
        const deferDismiss = () => {
            clearTimeout(dismissTimer);
            if (drag) return;
            // Pause a queued fetch while crossing the gap to the preview.
            if (!preview.hidden) clearTimeout(timer);
            dismissTimer = setTimeout(leaveRail, 100);
        };
        [rail, preview].forEach(surface => {
            listen(surface, 'pointerenter', () => {
                if (dismissTimer === null) return;
                clearTimeout(dismissTimer);
                dismissTimer = null;
                if (hover && !preview.hidden && timer !== null) showPreview(hover, false, true);
            });
            listen(surface, 'pointerleave', deferDismiss);
        });
        listen(nav, 'pointerleave', leaveRail);
        listen(rail, 'scroll', () => {
            updateRailFades();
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
            const livePointer = !reduced() && Boolean(event.clientX || event.clientY);
            point(entry, true, {liquid: livePointer, glide: true});
            if (livePointer) {
                pointerInRail = true;
                pointerY = event.clientY;
                startWave();
            }
        });
        listen(rail, 'pointermove', event => {
            if (drag) {
                if (drag.id !== event.pointerId) return;
                const bounds = rail.getBoundingClientRect();
                const y = Math.max(bounds.top, Math.min(event.clientY, bounds.bottom - 1));
                const entry = entryAt(document.elementFromPoint(bounds.left + 10, y));
                if (!reduced()) {
                    pointerInRail = true;
                    pointerY = y;
                    startWave();
                }
                if (entry && entry !== drag.entry) {
                    drag.entry = entry;
                    suppressClick = true;
                    point(entry, true, {liquid: !reduced(), glide: true});
                    jump(entry, true);
                }
                return;
            }
            if (event.pointerType === 'touch' || reduced() || (!event.clientX && !event.clientY)) return;
            pointerInRail = true;
            pointerY = event.clientY;
            const entry = entryAt(event.target);
            if (entry && entry !== hover) point(entry, true, {liquid: true, glide: true, deferFetch: true});
            startWave();
        });
        function stopDrag(event) {
            if (!drag) return;
            const id = drag.id;
            drag = null;
            delete rail.dataset.scrubbing;
            if (rail.hasPointerCapture(id)) rail.releasePointerCapture(id);
            if (!disposed && (event ? !pointerInsideNav(event) : (!rail.matches(':hover') && !preview.matches(':hover')))) leaveRail();
        }
        listen(rail, 'pointerup', event => {
            if (!drag || drag.id !== event.pointerId) return;
            // Capture retargets the click to the rail. Resolve a stationary press
            // from the saved marker before releasing capture instead.
            if (!suppressClick) jump(drag.entry);
            suppressClick = true;
            stopDrag(event);
        });
        ['pointercancel', 'lostpointercapture'].forEach(type => listen(rail, type, () => stopDrag()));
        listen(nav, 'keydown', event => {
            if (event.key === 'Escape') {
                event.preventDefault(); event.stopPropagation();
                stopDrag(); hidePreview(); rail.focus({preventScroll: true});
                return;
            }
            const entry = entryAt(event.target);
            if (!entry || !['ArrowUp', 'ArrowDown', 'Home', 'End'].includes(event.key)) return;
            event.preventDefault(); event.stopPropagation();
            const index = entries.indexOf(entry);
            const next = event.key === 'Home' ? 0 : event.key === 'End' ? entries.length - 1 : index + (event.key === 'ArrowDown' ? 1 : -1);
            entries[Math.max(0, Math.min(entries.length - 1, next))].marker.focus();
        });
        listen(document, 'pointerdown', event => { if (!nav.contains(event.target)) hidePreview(); });
        listen(messages, 'scroll', schedule, {passive: true});
        listen(window, 'resize', schedule, {passive: true});
        refresh();
        // A restored rail must be fully positioned before its first paint.
        if (history?.ready) position();
        return {
            refresh,
            isMounted: () => nav.isConnected && messages.parentElement === host,
            destroy() {
                disposed = true;
                history?.destroy();
                stopWave();
                stopDrag(); lifetime.abort(); observer.disconnect(); resize.disconnect(); intersection.disconnect();
                clearTimeout(timer); clearTimeout(dismissTimer); cancelAnimationFrame(frame);
                highlighted?.cancel(); nav.remove();
            }
        };
    }
    window.initPromptNavigation = function (root = document) {
        views.forEach((view, messages) => {
            if (!messages.isConnected || messages.closest('[data-retained-thread]') || !view.isMounted()) { view.destroy(); views.delete(messages); }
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
