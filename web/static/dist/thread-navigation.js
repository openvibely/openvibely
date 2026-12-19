// Cached page shells reference the shared execution snapshots. HTMX owns
// requests, history, view cleanup, and authoritative replacements.
(function () {
    'use strict';
    const cache = window.openVibelyThreadCache;
    const entries = cache ? cache.pages : new Map();
    const composerRefreshes = new WeakMap();
    const preservedScrolls = new WeakMap();
    const ttl = 30 * 60 * 1000;
    const maxBytes = 64 * 1024 * 1024;
    const maxEntries = 20;
    let activeURL = location.pathname + location.search;
    let pending = null;
    let historySnapshot = null;
    const sendThreads = new WeakMap();
    const invalidatedViews = new WeakSet();
    let restoringEntry = null;
    // Each split pane can finish hydration independently.
    const refreshPreviews = new Map();
    function clearRefreshPreview() {
        refreshPreviews.forEach(cleanup => cleanup());
    }
    window.clearTaskPanePreview = slot => refreshPreviews.get(slot)?.();

    const viewportLimit = 256 * 1024;

    // Keep a bounded, display-only copy of the viewport, never the live DOM.
    // Rebuild from presentation attributes only; no raw sources, IDs, listeners,
    // form values, resource URLs or custom element constructors survive.
    function captureViewport(messages) {
        if (!messages?.checkVisibility?.({visibilityProperty:true}) || !messages.clientHeight ||
            messages.hasAttribute('data-thread-transcript-handoff')) return;
        const bounds = messages.getBoundingClientRect();
        const root = document.createElement('div');
        const posters = [];
        let bytes = 0, nodes = 0;
        const limit = viewportLimit;
        function copy(node, depth = 0) {
            if (depth > 100 || ++nodes > 1200 || bytes > limit) return null;
            if (node.nodeType === 3) {
                bytes += 2 * node.length;
                return bytes <= limit ? document.createTextNode(node.data) : null;
            }
            // Freeze only visible, decoded video posters. Never retain an image
            // URL or start a media request from a cached preview.
            if (node.localName === 'img' && node.matches('.attachment-video-thumbnail > img') &&
                node.complete && node.naturalWidth && node.naturalHeight && posters.length < 4) {
                const rect = node.getBoundingClientRect();
                if (rect.height && rect.bottom > bounds.top && rect.top < bounds.bottom && node.checkVisibility({visibilityProperty:true})) {
                    const marker = document.createElement('span');
                    posters.push({image:node, marker});
                    return marker;
                }
            }
            if (node.nodeType !== 1 || node.hidden || node.namespaceURI !== 'http://www.w3.org/1999/xhtml' || node.localName.includes('-') ||
                node.matches('script,style,iframe,object,embed,link,meta,template,form,input,textarea,select,img,audio,video,canvas,svg,math,[data-chat-preview-pool]')) return null;
            const el = document.createElement(node.localName);
            el.className = node.className;
            if (node.hasAttribute('data-task-mention')) el.classList.add('ov-preview-mention');
            if (node.hasAttribute('style') && !/url\s*\(/i.test(node.style.cssText)) el.style.cssText = node.style.cssText;
            if (node.hasAttribute('aria-current')) el.setAttribute('aria-current', node.getAttribute('aria-current'));
            if (node.matches('.stream-activity-summary[aria-expanded]')) el.setAttribute('aria-expanded', node.getAttribute('aria-expanded'));
            if (node.matches('details[open]')) el.open = true;
            bytes += 160 + 2 * (el.className.length + el.style.cssText.length);
            // A virtualized prompt still occupies space above its answer. Keep
            // its empty box. Virtual owners below already position rows absolutely.
            if (node.hasAttribute('data-virtual-chat-row')) return el;
            if (node.matches('.tool-disclosure-caret') && node.querySelector(':scope > svg')) {
                // Recreate fixed OV icons without copying arbitrary SVG.
                el.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M9 5l7 7-7 7"/></svg>';
                nodes += 2;
                bytes += 320;
            } else if (node.hasAttribute('data-chat-virtual-owner')) {
                // Absolute positions replace the potentially thousands of spacers.
                const rect = node.getBoundingClientRect();
                Object.assign(el.style, {position:'relative', height:rect.height+'px'});
                for (const row of node.querySelectorAll(':scope > :not([data-virtual-chat-row])')) place(row, el, rect);
            } else {
                for (const child of node.childNodes) {
                    if (nodes > 1200 || bytes > limit) break;
                    if (node.matches('details:not([open])') && child.nodeName !== 'SUMMARY') continue;
                    if (child.namespaceURI === 'http://www.w3.org/2000/svg' && node.matches('.stream-tool-summary') &&
                        child.matches('svg.tool-status-icon:is(.tool-status-done,.tool-status-error)')) {
                        const done = child.classList.contains('tool-status-done');
                        const path = done ? 'M5 13l4 4L19 7' : 'M6 18L18 6M6 6l12 12';
                        el.insertAdjacentHTML('beforeend', `<svg class="tool-status-icon ${done ? 'tool-status-done' : 'tool-status-error'}" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2.5"><path stroke-linecap="round" stroke-linejoin="round" d="${path}"/></svg>`);
                        nodes += 2;
                        bytes += 480;
                        continue;
                    }
                    const part = copy(child, depth + 1);
                    if (part) el.appendChild(part);
                }
            }
            return el;
        }
        function place(node, parent, origin) {
            const rect = node.getBoundingClientRect();
            if (!rect.height || rect.bottom <= bounds.top || rect.top >= bounds.bottom) return;
            const el = copy(node);
            if (!el) return;
            Object.assign(el.style, {position:'absolute', left:(rect.left-origin.left)+'px',
                top:(rect.top-origin.top)+'px', width:rect.width+'px', margin:'0'});
            parent.appendChild(el);
        }
        for (const pair of messages.querySelectorAll(':scope > [data-execution-pair]')) place(pair, root, bounds);
        const earlier = messages.querySelector(':scope > [data-earlier-loader]');
        if (earlier?.querySelector('[data-earlier-loader-idle]')?.getClientRects().length) place(earlier, root, bounds);
        if (nodes > 1200 || bytes > limit || !root.textContent.trim()) return;
        const snapshot = {root, bytes, width:bounds.width, height:bounds.height,
            pinned: messages.scrollHeight - messages.scrollTop - messages.clientHeight < 3};
        const rail = messages.parentElement.querySelector(':scope > [data-prompt-navigation][data-rail="true"] .ov-prompt-rail');
        if (rail?.clientHeight) {
            // Keep the same centering transform as the live rail. Flattening it
            // to an absolute top can shift thin ticks by half a device pixel.
            const rect = rail.parentElement.getBoundingClientRect();
            const ticks = copy(rail);
            if (ticks && nodes <= 1200 && bytes <= limit) {
                // The scroll mask is driven by the live rail's scroll listener.
                for (const edge of ['data-fade-top', 'data-fade-bottom']) ticks.toggleAttribute(edge, rail.hasAttribute(edge));
                ticks.style.color = getComputedStyle(rail).color;
                snapshot.rail = {ticks, top:rect.top - bounds.top, left:rect.left - bounds.left,
                    height:rect.height, width:rail.offsetWidth, scrollTop:rail.scrollTop};
                snapshot.bytes = bytes;
            }
        }
        // Spend only the remaining viewport budget on 48px thumbnails at 2x.
        const size = 96, cost = size * size * 4 + 160;
        for (const {image, marker} of posters) {
            if (snapshot.bytes + cost > limit) break;
            const canvas = document.createElement('canvas');
            canvas.width = canvas.height = size;
            canvas.style.cssText = 'position:absolute;inset:0;width:100%;height:100%';
            const ctx = canvas.getContext('2d');
            if (!ctx) continue;
            const w = image.naturalWidth, h = image.naturalHeight, side = Math.min(w, h);
            ctx.drawImage(image, (w-side)/2, (h-side)/2, side, side, 0, 0, size, size);
            marker.replaceWith(canvas);
            snapshot.bytes += cost;
        }
        return snapshot;
    }

    function cloneViewport(snapshot) {
        const preview = snapshot.root.cloneNode(true);
        // cloneNode copies the canvas element but leaves its bitmap blank.
        const originals = snapshot.root.querySelectorAll('canvas');
        preview.querySelectorAll('canvas').forEach((canvas, i) => canvas.getContext('2d')?.drawImage(originals[i], 0, 0));
        return preview;
    }

    // Yield through a paint opportunity without stalling background windows.
    function previewPaint() {
        return new Promise(resolve => {
            const timer = setTimeout(resolve, 100);
            requestAnimationFrame(() => {
                clearTimeout(timer);
                setTimeout(resolve, 0);
            });
        });
    }

    // Hidden transcripts and inert frames don't receive wheel events. Match
    // the painted bounds and carry input with this navigation, never the cache.
    function bufferPreviewScroll(viewport, state, host = document) {
        function wheel(event) {
            if (event.defaultPrevented || event.target.closest?.('dialog,[role=dialog]') || event.ctrlKey || event.metaKey || event.shiftKey ||
                !event.deltaY || Math.abs(event.deltaX) > Math.abs(event.deltaY)) return;
            const box = viewport.getBoundingClientRect();
            if (!box.height || event.clientX < box.left || event.clientX >= box.right ||
                event.clientY < box.top || event.clientY >= box.bottom) return;
            event.preventDefault();
            const unit = event.deltaMode === 1 ? (parseFloat(getComputedStyle(viewport).lineHeight) || 16) :
                event.deltaMode === 2 ? box.height : 1;
            state.scrollDelta = (state.scrollDelta || 0) + event.deltaY * unit;
        }
        host.addEventListener('wheel', wheel, {capture:true, passive:false});
        return () => host.removeEventListener('wheel', wheel, true);
    }
    function applyPreviewScroll(messages, state, fromBottom = null) {
        let deltaY = state.scrollDelta || 0;
        if (fromBottom !== null) deltaY += messages.scrollHeight - messages.clientHeight - messages.scrollTop - fromBottom;
        if (!deltaY || !messages?.isConnected) return;
        state.scrollDelta = 0;
        state.scrolledPreview = true;
        // Let the live scroll tracker and earlier-message loader see the gesture.
        // Synthetic wheel events don't perform the browser's default scroll.
        messages.dispatchEvent(new WheelEvent('wheel', {deltaY}));
        messages.scrollTop += deltaY;
        window.resolveScrollTracker?.('scrollTracker_' + messages.id, messages)?.flushPendingScrollIntent();
    }

    // Hold only the already-mounted view during hydration of a changed snapshot.
    // This is a visual handoff, never a source of conversation or streaming state.
    function holdRefreshPreview(messages, xhr, snapshot, mounted = false, slot = null, scroll = pending) {
        if (slot) refreshPreviews.get(slot)?.();
        else clearRefreshPreview();
        if (!messages?.clientHeight || (!snapshot && !messages.checkVisibility?.({visibilityProperty: true}))) return;
        const bounds = messages.getBoundingClientRect();
        if (snapshot && Math.abs(bounds.width - snapshot.width) > 1) return;
        const style = getComputedStyle(messages);
        // A sanitized clone can have different overflow from the virtualized
        // live transcript. Reserve its actual scrollbar space so classic
        // scrollbars cannot change the width of the frozen conversation.
        const scrollbar = messages.offsetWidth - messages.clientWidth -
            parseFloat(style.borderLeftWidth) - parseFloat(style.borderRightWidth);
        const preview = snapshot ? cloneViewport(snapshot) : messages.cloneNode(true);
        preview.removeAttribute('id');
        preview.removeAttribute('data-transcript-hydrating');
        preview.setAttribute('data-thread-refresh-preview', 'true');
        preview.setAttribute('aria-hidden', 'true');
        preview.inert = true;
        if (!snapshot) {
            preview.querySelectorAll('script, iframe').forEach(el => el.remove());
            [preview, ...preview.querySelectorAll('*')].forEach(el => {
                if (el.hasAttribute('data-task-mention')) el.classList.add('ov-preview-mention');
                Array.from(el.attributes).forEach(attr => {
                    if (attr.name === 'id' || attr.name.startsWith('hx-') || attr.name.startsWith('on') ||
                        (attr.name.startsWith('data-') && attr.name !== 'data-thread-refresh-preview')) el.removeAttribute(attr.name);
                });
            });
        }
        Object.assign(preview.style, {position: 'fixed', top: bounds.top + 'px', left: bounds.left + 'px',
            width: bounds.width + 'px', height: bounds.height + 'px', boxSizing: 'border-box',
            margin: '0', zIndex: '10', pointerEvents: 'none', visibility: 'visible',
            overflowY: 'hidden', scrollbarGutter: 'auto', paddingTop: style.paddingTop,
            paddingBottom: style.paddingBottom, paddingLeft: style.paddingLeft,
            paddingRight: (parseFloat(style.paddingRight) + scrollbar) + 'px'});
        document.body.appendChild(preview);
        // The header fade belongs to the live transcript's parent, not its
        // children. Carry its painted geometry into the detached preview.
        const fadeStyle = getComputedStyle(messages.parentElement, '::after');
        let fadePreview = null;
        if (fadeStyle.content !== 'none' && fadeStyle.content !== 'normal') {
            const hostBounds = messages.parentElement.getBoundingClientRect();
            fadePreview = document.createElement('div');
            fadePreview.setAttribute('data-thread-refresh-fade', 'true');
            fadePreview.setAttribute('aria-hidden', 'true');
            Object.assign(fadePreview.style, {position: 'fixed', pointerEvents: 'none', zIndex: '11',
                top: (hostBounds.top + (parseFloat(fadeStyle.top) || 0)) + 'px',
                left: (hostBounds.left + (parseFloat(fadeStyle.left) || 0)) + 'px',
                width: fadeStyle.width, height: fadeStyle.height, background: fadeStyle.background});
            document.body.appendChild(fadePreview);
        }
        if (snapshot) {
            preview.setAttribute('data-thread-cached-preview', '');
            if (snapshot.pinned && snapshot.height !== bounds.height) {
                for (const row of preview.children) row.style.top = parseFloat(row.style.top) + bounds.height - snapshot.height + 'px';
            }
        } else preview.scrollTop = messages.scrollTop;
        // The rail is outside the transcript. Hold its painted state too, so
        // the same-thread replacement does not expose its hydration gap.
        const nav = messages.parentElement.querySelector(':scope > [data-prompt-navigation]');
        const rail = nav?.querySelector('.ov-prompt-rail');
        let railPreview = null;
        const savedRail = snapshot?.rail;
        if (savedRail || (nav?.checkVisibility({visibilityProperty: true}) && nav.dataset.rail === 'true' && rail)) {
            const rect = savedRail ? {top:bounds.top + savedRail.top, left:bounds.left + savedRail.left,
                height:savedRail.height} : nav.getBoundingClientRect();
            if (savedRail) {
                railPreview = document.createElement('nav');
                railPreview.className = 'ov-prompt-navigation';
                railPreview.dataset.rail = 'true';
                railPreview.appendChild(savedRail.ticks.cloneNode(true));
            } else railPreview = nav.cloneNode(true);
            railPreview.setAttribute('data-thread-rail-preview', 'true');
            railPreview.removeAttribute('data-prompt-navigation');
            railPreview.setAttribute('aria-hidden', 'true');
            railPreview.inert = true;
            railPreview.querySelector('.ov-prompt-preview')?.remove();
            railPreview.querySelectorAll('[id], [aria-describedby]').forEach(node => {
                node.removeAttribute('id'); node.removeAttribute('aria-describedby');
            });
            Object.assign(railPreview.style, {position: 'fixed', top: rect.top + 'px', left: rect.left + 'px',
                bottom: 'auto', right: 'auto', width: (savedRail?.width ?? rail.offsetWidth) + 'px', height: rect.height + 'px', zIndex: '25'});
            const frozenRail = railPreview.querySelector('.ov-prompt-rail');
            frozenRail.style.pointerEvents = 'none';
            document.body.appendChild(railPreview);
            frozenRail.scrollTop = savedRail?.scrollTop ?? rail.scrollTop;
        }
        let observer = null, timer = null, handoffFrame = null, replacementHost = null;
        let replacementTranscript = null;
        const handoffStyle = document.createElement('style');
        // Opacity keeps the live transcript measurable (including rail visibility
        // calculations) while ensuring only one copy of the text is painted.
        handoffStyle.textContent = '[data-thread-transcript-handoff] { opacity: 0 !important; } [data-thread-rail-handoff] > [data-prompt-navigation] { visibility: hidden; }';
        preview.appendChild(handoffStyle);
        messages.setAttribute('data-thread-transcript-handoff', '');
        // A server refresh can remeasure virtual rows after the cached page
        // has accepted the scroll. Carry the current offset across that swap.
        const fromBottom = !snapshot && scroll.scrolledPreview ?
            messages.scrollHeight - messages.clientHeight - messages.scrollTop : null;
        const stopScroll = bufferPreviewScroll(preview, scroll);
        const cleanup = () => {
            stopScroll();
            observer?.disconnect();
            clearTimeout(timer);
            preview.remove();
            fadePreview?.remove();
            messages.removeAttribute('data-thread-transcript-handoff');
            replacementTranscript?.removeAttribute('data-thread-transcript-handoff');
            railPreview?.remove();
            replacementHost?.removeAttribute('data-thread-rail-handoff');
            cancelAnimationFrame(handoffFrame);
            document.removeEventListener('htmx:afterSwap', swapped, true);
            refreshPreviews.delete(slot);
        };
        const reveal = () => {
            cleanup();
            applyPreviewScroll(replacementTranscript, scroll, fromBottom);
        };
        const swapped = event => {
            if (event.detail.xhr !== xhr || event.detail.target?.id !== 'main-content') return;
            watch(event.detail.target.querySelector('[data-chat-transcript]'));
        };
        const watch = next => {
            replacementTranscript = next;
            next?.setAttribute('data-thread-transcript-handoff', '');
            if (railPreview && next) {
                replacementHost = next.parentElement;
                replacementHost.setAttribute('data-thread-rail-handoff', '');
            }
            const ready = () => {
                if (!next?.isConnected) { cleanup(); return; }
                if (!next.hasAttribute('data-transcript-hydrating') && handoffFrame === null) {
                    // Let virtual rows settle at the intended reading position
                    // before the rail frames and final adjustment.
                    if (fromBottom !== null) next.scrollTop = next.scrollHeight - next.clientHeight - fromBottom;
                    if (snapshot && !railPreview) { reveal(); return; }
                    // The rail schedules positioning after the hydration mutation.
                    // Let that frame finish before removing the visual handoff.
                    handoffFrame = requestAnimationFrame(() => {
                        handoffFrame = requestAnimationFrame(reveal);
                    });
                }
            };
            if (next) {
                observer = new MutationObserver(ready);
                observer.observe(next, {attributes: true, attributeFilter: ['data-transcript-hydrating']});
            }
            ready();
        };
        refreshPreviews.set(slot, cleanup);
        // A failed/cancelled hydration must never leave an overlay behind.
        timer = setTimeout(cleanup, 10000);
        if (mounted) watch(messages);
        else document.addEventListener('htmx:afterSwap', swapped, true);
        return true;
    }
    window.addEventListener('pagehide', () => clearRefreshPreview());
    window.addEventListener('resize', () => clearRefreshPreview());
    // Clicks and keys still need immediate access to the live controls.
    ['pointerdown', 'keydown'].forEach(type => {
        document.addEventListener(type, () => clearRefreshPreview(), {capture: true, passive: true});
    });


    window.openVibelyDisplayedURL = function () {
        if (pending?.cached) return new URL(activeURL, location.href).href;
        return document.querySelector('#main-content > [data-page-load-error]')?.dataset.pageLoadError || location.href;
    };
    window.updateCachedThreadNavigationURL = function (url) {
        if (!pending?.cached) return false;
        const next = new URL(url, location.href);
        if (next.origin !== location.origin || next.pathname !== new URL(pending.url, location.href).pathname) return false;
        activeURL = next.pathname + next.search;
        pending.url = activeURL;
        // Workspace scripts read the displayed URL when the refreshed page mounts.
        // Keep the latest tab without fencing out fresh conversation state; only
        // server writes supersede that state.
        if (pending.source) pending.source.setAttribute('hx-push-url', activeURL);
        return true;
    };
    function restoreSource(request) {
        if (!request?.source) return;
        if (request.pushURL === null) request.source.removeAttribute('hx-push-url');
        else request.source.setAttribute('hx-push-url', request.pushURL);
    }

    function key(url) {
        const parsed = new URL(url, location.href);
        if (parsed.origin !== location.origin) return null;
        if (parsed.pathname !== '/chat' && !/^\/tasks\/[^/]+$/.test(parsed.pathname)) return null;
        // Unscoped Chat URLs resolve through server-side current-project state.
        if (parsed.pathname === '/chat' && !parsed.searchParams.get('project_id')) return null;
        parsed.searchParams.sort();
        return parsed.pathname + parsed.search;
    }
    function transcript(root) {
        return root.querySelector('#task-thread-view, #chat-page-root');
    }
    function forgetExpired() {
        if (cache) { cache.sweep(); return; }
        let bytes = 0;
        entries.forEach(function (entry, id) {
            if (Date.now() - entry.time > ttl) entries.delete(id);
            else bytes += entry.bytes;
        });
        while (entries.size > maxEntries || bytes > maxBytes) {
            const id = entries.keys().next().value;
            bytes -= entries.get(id).bytes;
            entries.delete(id);
        }
    }
    function executionKey(pair) {
        const root = pair.closest('[data-thread-project-id], [data-project-id]');
        const project = root?.dataset.threadProjectId || root?.dataset.projectId || document.getElementById('project-selector')?.value;
        return project && pair.dataset.execId ? cache?.runKey(project, pair.dataset.execId) : null;
    }
    window.findCachedChatVirtualData = function (key, source, owner, offset = 0) {
        const pair = owner?.closest('[data-execution-pair]');
        const runKey = pair && executionKey(pair);
        if (cache && owner && !runKey) return null;
        for (const entry of entries.values()) {
            if (!cache && Date.now() - entry.time > ttl) continue;
            const data = entry.virtual?.find(data => data.key === key &&
                (!owner || (data.runKey === runKey && data.revision === pair?.dataset.executionRevision &&
                    data.status === pair?.dataset.execStatus && (data.offset || 0) === offset)) &&
                (data.source === source || data.normalized === source));
            if (data) return data;
        }
        return null;
    };
    // Called by the cached shell before its normal thread initialization scripts.
    // Restore strings directly into DOM properties/attributes, never through HTML.
    window.restoreCachedThreadSources = function (root) {
        if (!restoringEntry) return;
        root.querySelectorAll('[data-cached-thread-source]').forEach(node => {
            const source = restoringEntry.sources[Number(node.getAttribute('data-cached-thread-source'))];
            if (!source) return;
            if (source.kind === 'text') node.textContent = source.text;
            else {
                node.setAttribute('data-raw-content', source.text);
                if (node.hasAttribute('data-initial-byte-length')) node.setAttribute('data-initial-byte-length', String(source.byteLength ?? new TextEncoder().encode(source.text).length));
            }
            node.removeAttribute('data-cached-thread-source');
        });
        root.querySelector('[data-cached-thread-bootstrap]')?.remove();
    };
    // Workspace tabs already retain live panes while their host is mounted.
    // Only bridge the boundary where a project page replaces that host. Never
    // replay pane HTML, controllers, or subscriptions from the page cache.
    window.leaveProjectThreadForWorkspace = function (main) {
        clearRefreshPreview();
        if (!pending && !historySnapshot) activeURL = location.pathname + location.search;
        const view = main.querySelector('#task-thread-view');
        if (view && new URL(activeURL, location.href).pathname === '/tasks/' + encodeURIComponent(view.dataset.taskId)) save(main);
        restoreSource(pending);
        pending = null;
        releaseHistorySnapshot();
    };
    // Only reproduce the geometry of known toolbar icons. Never clone SVG
    // attributes that could load resources or attach behavior to the preview.
    function paneIcon(source) {
        const svg = document.createElementNS(source.namespaceURI, 'svg');
        svg.setAttribute('viewBox', source.getAttribute('viewBox'));
        svg.style.cssText = 'display:block;width:100%;height:100%';
        svg.setAttribute('fill', source.getAttribute('fill') === 'none' ? 'none' : 'currentColor');
        if (source.hasAttribute('stroke')) svg.setAttribute('stroke', 'currentColor');
        for (const node of [source, ...source.children]) {
            if (node !== source && !node.matches('path,polyline,rect,line')) continue;
            const shape = node === source ? svg : document.createElementNS(svg.namespaceURI, node.localName);
            for (const name of ['d','points','x','y','rx','x1','y1','x2','y2','stroke-linecap','stroke-linejoin','stroke-width','fill-rule']) {
                if (node.hasAttribute(name)) shape.setAttribute(name, node.getAttribute(name));
            }
            if (shape !== svg) {
                if (node.matches('.panel-toggle-fill') && source.parentElement.getAttribute('aria-expanded') === 'true') shape.setAttribute('fill', 'currentColor');
                if (node.getAttribute('stroke') === 'none') shape.setAttribute('stroke', 'none');
                if (node.matches('rect')) {
                    shape.setAttribute('width', node.getAttribute('width'));
                    shape.setAttribute('height', node.getAttribute('height'));
                }
                svg.appendChild(shape);
            }
        }
        return svg;
    }

    // Preserve the visible frame around the messages while the pane request
    // runs. Copy only fixed labels and boxes, never editor contents or menus.
    function capturePaneFrame(slot, bounds, preview) {
        const frame = document.createElement('div');
        const selectors = '[data-page-header] > a, [data-page-header] > span, [data-breadcrumb-title], ' +
            '.chat-input-container, [data-change-files], [data-change-additions], [data-change-deletions], ' +
            '[data-breadcrumb-selector-caret], :is(#task-details-opener,[id^="task-details-opener--"]) > svg, .task-change-icon, .chat-input-container textarea[name=message]:placeholder-shown, ' +
            '[data-composer-changes-action] :is([data-changes-primary],[data-linked-pr-action]), ' +
            '[data-composer-changes-action] > button:first-child, [data-composer-changes-action] [aria-label="Action settings"] > svg, ' +
            ':is(.chat-model-select,[data-composer-server]) > :is(.chat-custom-select-label,svg), .chat-input-container label[aria-label="Attach files"] > svg, ' +
            '.stt-btn > .stt-mic-icon, .chat-send-button';
        for (const node of slot.querySelectorAll(selectors)) {
            if (!node.checkVisibility({visibilityProperty:true})) continue;
            const rect = node.getBoundingClientRect();
            if (!rect.width || !rect.height) continue;
            const style = getComputedStyle(node);
            const part = document.createElement('div');
            const hint = node.matches('textarea') && getComputedStyle(node, '::placeholder');
            if (node.matches('.chat-input-container')) part.dataset.previewComposer = '';
            if (hint) part.textContent = node.placeholder;
            else if (node instanceof SVGSVGElement) part.appendChild(paneIcon(node));
            else if (!node.matches('.chat-input-container, .chat-send-button')) part.textContent = node.textContent.trim();
            const button = node.parentElement.closest('button, label');
            const opacity = Number(hint ? hint.opacity : style.opacity) * (button ? Number(getComputedStyle(button).opacity) : 1);
            Object.assign(part.style, {position:'absolute', left:(rect.left-bounds.left)+'px', top:(rect.top-bounds.top)+'px',
                width:rect.width+'px', height:rect.height+'px', overflow:'hidden', whiteSpace:'nowrap', textOverflow:'ellipsis',
                // The font shorthand can be empty for tabular diff counts.
                color:hint ? hint.color : style.color, fontFamily:style.fontFamily, fontSize:style.fontSize, fontWeight:style.fontWeight,
                fontVariantNumeric:style.fontVariantNumeric, letterSpacing:style.letterSpacing,
                lineHeight:style.lineHeight, opacity,
                backgroundColor:style.backgroundColor, borderRadius:style.borderRadius});
            if (node.matches('button, [data-linked-pr-action]')) {
                // Split Git actions have unequal inline padding and borders.
                Object.assign(part.style, {display:'grid', placeItems:'center', boxSizing:'border-box',
                    padding:style.padding, borderStyle:'solid', borderWidth:style.borderWidth, borderColor:'transparent'});
            }
            if (node.matches('.chat-send-button')) {
                part.innerHTML = '<svg width="16" height="16" viewBox="0 0 24 24" fill="currentColor"><path d="M2 3l20 9-20 9 5-9-5-9z"/></svg>';
            }
            const bytes = 160 + 2 * (part.innerHTML.length + part.style.cssText.length);
            if (preview.bytes + bytes > viewportLimit) break;
            preview.bytes += bytes;
            frame.appendChild(part);
        }
        return frame;
    }
    function captureFrame(slot, messages, preview) {
        const bounds = slot.getBoundingClientRect(), rect = messages.getBoundingClientRect();
        preview.frame = capturePaneFrame(slot, bounds, preview);
        preview.slotWidth = bounds.width;
        preview.windowHeight = window.innerHeight;
        preview.left = rect.left - bounds.left;
        preview.top = rect.top - bounds.top;
    }
    function savePanePreview(slot) {
        const view = slot.querySelector('[data-task-thread-view]');
        if (!view?.dataset.projectId || view.dataset.taskId !== slot.dataset.taskPaneSlot || invalidatedViews.has(view)) return;
        const threadKey = cache.threadKey(view.dataset.projectId, view.dataset.taskId);
        const id = 'pane:' + threadKey;
        const messages = view.querySelector('[data-chat-transcript]');
        if (messages?.hasAttribute('data-transcript-hydrating')) return;
        entries.delete(id);
        const preview = captureViewport(messages);
        if (!preview) return;
        captureFrame(slot, messages, preview);
        entries.set(id, {threadKey, preview, html: '', sources: [], time: Date.now(), bytes: preview.bytes});
        forgetExpired();
    }
    function mountFrame(slot, snapshot, scroll) {
        // A second shortcut can tear down this pane before its fetch finishes.
        // Keep the saved frame intact until we can capture a replacement.
        const frame = snapshot.frame.cloneNode(true);
        frame.inert = true;
        frame.setAttribute('aria-hidden', 'true');
        frame.setAttribute('data-task-pane-preview', '');
        frame.style.cssText = 'position:relative;overflow:hidden;height:100%';
        const preview = cloneViewport(snapshot);
        preview.setAttribute('data-pane-transcript', '');
        Object.assign(preview.style, {position:'absolute', overflow:'hidden', top:snapshot.top+'px', left:snapshot.left+'px',
            width:snapshot.width+'px', height:snapshot.height+'px'});
        frame.appendChild(preview);
        const rail = snapshot.rail;
        const ticks = rail?.ticks.cloneNode(true);
        if (rail) {
            const nav = document.createElement('nav');
            nav.className = 'ov-prompt-navigation';
            nav.dataset.rail = 'true';
            Object.assign(nav.style, {position:'absolute', top:(snapshot.top + rail.top)+'px',
                left:(snapshot.left + rail.left)+'px', width:rail.width+'px', height:rail.height+'px', bottom:'auto'});
            nav.appendChild(ticks);
            frame.appendChild(nav);
        }
        slot.replaceChildren(frame);
        const stopScroll = bufferPreviewScroll(preview, scroll, slot);
        const observer = new MutationObserver(() => {
            if (frame.parentElement === slot) return;
            observer.disconnect();
            stopScroll();
        });
        observer.observe(slot, {childList:true});
        if (ticks) ticks.scrollTop = rail.scrollTop;
        return frame;
    }
    if (cache) window.saveTaskPanePreview = savePanePreview;
    window.showTaskPanePreview = function (slot, ref) {
        if (!cache) return;
        const id = 'pane:' + cache.threadKey(ref.project_id, ref.task_id);
        if (!entries.has(id)) return;
        forgetExpired();
        const entry = entries.get(id);
        const snapshot = entry?.preview;
        if (!snapshot) return;
        const bounds = slot.getBoundingClientRect();
        if (Math.abs(bounds.width - snapshot.slotWidth) > 1 || window.innerHeight !== snapshot.windowHeight) return;
        const scroll = {};
        mountFrame(slot, snapshot, scroll);
        return {
            paint: previewPaint(),
            discard() { if (entries.get(id) === entry) entries.delete(id); },
            handoff() {
                const messages = slot.querySelector('[data-chat-transcript]');
                if (!messages || slot.hidden) return;
                if (messages.hasAttribute('data-transcript-hydrating') &&
                    holdRefreshPreview(messages, null, snapshot, true, slot, scroll)) return;
                applyPreviewScroll(messages, scroll);
            }
        };
    };
    function save(main) {
        const id = key(activeURL);
        const thread = transcript(main);
        if (!id || !thread || invalidatedViews.has(thread)) return;
        if (thread.querySelector('[data-prompt-history]')) { entries.delete(id); return; }
        // A half-rendered shell has no usable viewport. Keep the last complete
        // snapshot when another navigation interrupts restoration.
        if (entries.get(id)?.preview && thread.querySelector('[data-chat-transcript][data-transcript-hydrating]')) return;
        // Attachment selections and unresolved input controls have independent
        // lifetimes. Let their normal server/draft restoration handle navigation.
        if (Array.from(main.querySelectorAll('input[type="file"]')).some(input => input.files?.length)) return;
        if (Array.from(main.querySelectorAll('input[name="attachment_session_id"]')).some(input => input.value)) return;
        window.initChatOutputWindows?.(main);
        const outputSeeds = new Map();
        main.querySelectorAll('[data-execution-pair]').forEach(pair => {
            const seed = pair.querySelector('.chat-stream-content')?._outputWindowSeed;
            if (seed) outputSeeds.set(pair.dataset.execId, seed);
        });
        const clone = main.cloneNode(true);
        clone.querySelectorAll('[data-execution-pair]').forEach(pair => {
            const seed = outputSeeds.get(pair.dataset.execId);
            const node = pair.querySelector('.chat-stream-content');
            if (!seed || !node) return;
            node.setAttribute('data-raw-content', seed.text);
            node.setAttribute('data-raw-revision', seed.revision);
            node.dataset.outputWindow = seed.cursor;
            if (seed.offset != null) node.setAttribute('data-initial-byte-length', String(seed.offset));
            if (seed.context != null) node.dataset.outputContext = seed.context;
            // The retained seed predates any live bytes received since opening.
            // Restore its matching absolute cursor, not the current view's cursor.
            if (seed.offset == null && Number.isSafeInteger(seed.byteLength) && seed.byteLength >= 0) {
                node.setAttribute('data-initial-byte-length', String(seed.byteLength));
            }
            if (seed.contextOffsets != null) node.dataset.outputContextOffsets = seed.contextOffsets;
        });
        // A cached composer is a new DOM instance and needs its own focus attempt.
        clone.querySelectorAll('[data-composer-focus-initialized]').forEach(input => {
            input.removeAttribute('data-composer-focus-initialized');
        });
        clone.querySelectorAll('[data-chat-transcript]').forEach(messages => {
            // Older pages belong to the current reading session, not the shared
            // navigation cache. Rebuild the paging cursor for the retained window.
            const pairs = Array.from(messages.querySelectorAll(':scope > [data-execution-pair]'));
            const first = pairs.findIndex(pair => pair.dataset.execId === messages.dataset.outputCacheFirst);
            // A byte-bounded initial view can have fewer than five executions.
            // Browsing older turns must not expand the cached initial window.
            const count = first >= 0 ? Math.min(5, pairs.length - first) : 5;
            messages.setAttribute('data-window-limit', String(count));
            if (window.pruneChatExecutionWindow) window.pruneChatExecutionWindow(messages);
            delete messages.dataset.earlierLoaderBound;
            messages.dataset.earlierRequestLoading = 'false';
            messages.dataset.earlierAnchorRestoring = 'false';
            messages.dataset.earlierGestureLocked = 'false';
            messages.querySelectorAll('[data-earlier-loader]').forEach(loader => {
                loader.dataset.loading = 'false';
                loader.querySelector('[data-earlier-loader-idle]')?.classList.remove('hidden');
                loader.querySelector('[data-earlier-loader-busy]')?.classList.add('hidden');
            });
        });
        if (window.cloneVirtualChatRows) window.cloneVirtualChatRows(main, clone);
        clone.querySelectorAll('.htmx-request').forEach(el => el.classList.remove('htmx-request'));
        clone.querySelectorAll('[data-disabled-by-htmx]').forEach(el => {
            el.removeAttribute('disabled');
            el.removeAttribute('data-disabled-by-htmx');
        });
        // Never replay stale preserve instructions across two different threads.
        clone.querySelectorAll('[hx-preserve]').forEach(el => el.removeAttribute('hx-preserve'));
        const retained = new Set(Array.from(clone.querySelectorAll('[data-execution-pair]'), pair => pair.getAttribute('data-exec-id')));
        const virtual = Array.from(main.querySelectorAll('[data-execution-pair]'))
            .filter(pair => retained.has(pair.getAttribute('data-exec-id')))
            .flatMap(pair => {
                const seed = outputSeeds.get(pair.dataset.execId);
                const parsed = window.captureChatVirtualData?.(pair) || [];
                const runKey = executionKey(pair);
                return parsed.filter(data => !seed || data.source === seed.text).map(data => ({
                    ...data, runKey, revision: pair.dataset.executionRevision, status: pair.dataset.execStatus
                }));
            });
        const sources = [];
        clone.querySelectorAll('[data-execution-pair] [data-raw-content], [data-execution-pair] .chat-bubble-user-msg .whitespace-pre-wrap').forEach(node => {
            // A live response can contain raw-content attributes on its stable
            // sections. The outer source already owns the complete response.
            if (!clone.contains(node) || node.parentElement.closest('[data-raw-content]')) return;
            const kind = node.hasAttribute('data-raw-content') ? 'output' : 'text';
            const liveKey = node.getAttribute('data-live-snapshot-key');
            const live = liveKey && cache?.source(liveKey);
            if (kind === 'output' && live) {
                // Discovery may still be replaying older bytes behind this HTTP
                // seed. Never replace the saved view with that shorter prefix.
                let seed = node.getAttribute('data-raw-content');
                const seedOffset = Number(node.getAttribute('data-initial-byte-length')) || new TextEncoder().encode(seed).length;
                function caughtUp() {
                    if (live.offset >= seedOffset || live.terminal) seed = null;
                    return seed === null;
                }
                sources.push({kind, liveKey,
                    get text() { return caughtUp() ? live.output : seed; },
                    get byteLength() { return caughtUp() ? live.offset : seedOffset; }});
            } else {
                // Keep the rendered buttons and any enclosing quote markup in the cached shell.
                if (kind === 'text' && node.querySelector('[data-task-mention]')) return;
                const source = {kind, text: kind === 'output' ? node.getAttribute('data-raw-content') : node.textContent};
                if (kind === 'output' && node.hasAttribute('data-initial-byte-length')) {
                    const offset = Number(node.getAttribute('data-initial-byte-length'));
                    if (Number.isSafeInteger(offset) && offset >= 0) source.byteLength = offset;
                }
                sources.push(source);
            }
            node.replaceChildren();
            node.removeAttribute('data-raw-content');
            node.removeAttribute('data-rendered-revision');
            node.removeAttribute('data-chat-virtual-owner');
            node.setAttribute('data-cached-thread-source', String(sources.length - 1));
        });
        if (sources.length) {
            // This shell no longer contains rendered messages. Reveal it only
            // after the visible rows and scroll position are ready, just like a
            // cold transcript; otherwise readers see its height grow in stages.
            clone.querySelectorAll('[data-chat-transcript]').forEach(messages => {
                messages.setAttribute('data-transcript-hydrating', 'true');
            });
            const bootstrap = document.createElement('script');
            bootstrap.setAttribute('data-cached-thread-bootstrap', '');
            bootstrap.textContent = 'window.restoreCachedThreadSources(document.currentScript.parentElement);';
            transcript(clone).prepend(bootstrap);
        }
        const html = clone.innerHTML;
        // Count each distinct retained string once. Sources and parsed models can
        // share strings; the viewport copy is charged separately.
        const strings = new Set([html]);
        sources.forEach(source => strings.add(source.text));
        let overhead = sources.length * 128;
        virtual.forEach(data => {
            strings.add(data.source); strings.add(data.normalized);
            data.models.forEach(model => model.segments.forEach(seg => {
                strings.add(seg.content || ''); strings.add(seg.resultOutput || ''); strings.add(seg.secondary || '');
                overhead += 128;
            }));
        });
        const preview = sources.length && thread.id === 'task-thread-view' ? captureViewport(thread.querySelector('[data-chat-transcript]')) : null;
        if (preview) captureFrame(main, thread.querySelector('[data-chat-transcript]'), preview);
        let bytes = overhead + (preview?.bytes || 0);
        strings.forEach(text => { bytes += text.length * 2; });
        entries.delete(id);
        const project = thread.getAttribute('data-project-id') || main.querySelector('[data-project-id]')?.getAttribute('data-project-id') || document.getElementById('project-selector')?.value || '';
        const task = thread.id === 'chat-page-root' ? 'chat' : thread.getAttribute('data-task-id');
        if (cache || bytes <= maxBytes) entries.set(id, { preview, html: html, sources: sources, virtual: virtual, bytes: bytes, time: Date.now(),
            threadKey: cache && task ? cache.threadKey(project, task) : id, executionIDs: Array.from(retained),
            runKeys: sources.filter(source => source.liveKey).map(source => source.liveKey) });
        forgetExpired();
    }
    // The earlier-messages loader records its idle/busy state on the live node.
    function withoutRuntimeState(node) {
        if (!node.matches('[data-earlier-loader]') || !node.hasAttribute('data-loading')) return node.outerHTML;
        const clone = node.cloneNode(true);
        clone.removeAttribute('data-loading');
        return clone.outerHTML;
    }
    function releaseHistorySnapshot() {
        if (historySnapshot) historySnapshot.remove();
        historySnapshot = null;
        document.getElementById('main-content')?.setAttribute('hx-history-elt', '');
    }
    function keepOutgoingHistory(main) {
        if (historySnapshot) return;
        // A cached preview is displayed before HTMX receives the response. Keep
        // the outgoing page in an inert template so HTMX saves the correct page
        // under the old URL when it commits history. Template IDs/scripts are inert.
        historySnapshot = document.createElement('template');
        historySnapshot.setAttribute('hx-history-elt', '');
        if (main.matches('[hx-history="false" i], [data-hx-history="false" i]') ||
            main.querySelector('[hx-history="false" i], [data-hx-history="false" i]')) {
            historySnapshot.setAttribute('hx-history', 'false');
        }
        const clone = main.cloneNode(true);
        if (window.cloneVirtualChatRows) window.cloneVirtualChatRows(main, clone);
        historySnapshot.innerHTML = clone.innerHTML;
        main.removeAttribute('hx-history-elt');
        main.before(historySnapshot);
    }
    function noReplacement(detail) {
        // HTMX must still commit the navigation URL, even when the refreshed
        // transcript is unchanged or a local send superseded this response.
        const target = document.createElement('div');
        document.body.appendChild(target);
        detail.target = target;
        detail.swapOverride = 'none';
        // swap:none still processes hx-preserve and out-of-band elements. Drop
        // the stale markup too, or HTMX can detach live execution rows while
        // preparing a response that will never be inserted.
        detail.serverResponse = '';
        detail.shouldSwap = true;
        setTimeout(() => target.remove(), 0);
    }
    function mountCachedPage(main, entry, preview, detail) {
        restoringEntry = entry;
        try {
            htmx.swap(main, entry.html, { swapStyle: 'innerHTML', settleDelay: 0 }, { eventInfo: preview });
            const messages = transcript(main)?.querySelector('[data-chat-transcript]');
            if (entry.preview && messages?.hasAttribute('data-transcript-hydrating')) {
                pending.preview = entry.preview;
                if (holdRefreshPreview(messages, detail.xhr, entry.preview, true)) return previewPaint();
            }
            if (pending?.scrollDelta) applyPreviewScroll(messages, pending);
        } finally {
            restoringEntry = null;
        }
    }
    function focusStepComposer(main, event) {
        const input = main.querySelector('#task-thread-form [name="message"]');
        if (!input || input.disabled || input.readOnly || !(input.mentionEditor || input).getClientRects().length) return;
        event.preventDefault();
        if (event.type === 'keydown') {
            // The original key targeted the body. Insert it once into the
            // restored draft, using the same input path as ordinary edits.
            input.setRangeText(event.key, input.value.length, input.value.length, 'end');
            input.dispatchEvent(new InputEvent('input', {bubbles:true, inputType:'insertText', data:event.key}));
        }
        if (input.mentionEditor) window.ovTaskMentions.focus(input, input.value.length);
        else input.focus({preventScroll:true});
    }
    document.addEventListener('keydown', event => {
        if (event.target !== document.body || event.defaultPrevented || event.isComposing ||
            event.ctrlKey || event.metaKey || event.altKey || event.key.length !== 1) return;
        pending?.restoreStep?.(event);
    }, true);
    document.addEventListener('pointerdown', event => {
        if (event.button === 0) pending?.restoreStep?.(event);
    }, true);
    let lastStep = -Infinity;
    window.showCachedThreadNavigation = function (detail) {
        if (detail.requestConfig?.verb !== 'get') return;
        const main = detail.target;
        const now = performance.now();
        const rapid = detail.xhr._ovTaskStep && now - lastStep < 180;
        lastStep = detail.xhr._ovTaskStep ? now : -Infinity;
        if (!pending && !historySnapshot) activeURL = location.pathname + location.search;
        const url = detail.pathInfo?.finalRequestPath || detail.requestConfig.path;
        const id = key(url);
        const host = main.querySelector(':scope > [data-workspace-tab-host]');
        if (!host) save(main);
        else if (cache) host.querySelectorAll(':scope > [data-task-pane-slot]:not([hidden])').forEach(savePanePreview);
        forgetExpired();
        const entry = id && entries.get(id);
        pending = { xhr: detail.xhr, url: url, threadKey: entry?.threadKey, cached: false, source: detail.elt, pushURL: detail.elt?.getAttribute('hx-push-url') ?? null };
        if (detail.elt?.dataset?.settingsReturn || !entry || key(activeURL) === id) return;
        // Non-thread tabs return a lazy shell; ask for the embedded transcript so
        // the refresh never replaces the preview with a loading placeholder.
        if (new URL(url, location.href).pathname.startsWith('/tasks/')) {
            detail.xhr.setRequestHeader('X-OpenVibely-Thread-Refresh', 'true');
        }
        keepOutgoingHistory(main);
        const preview = Object.assign({}, detail, {
            serverResponse: entry.html, shouldSwap: true, _ovCachedPreview: true
        });
        if (!htmx.trigger(main, 'htmx:beforeSwap', preview) || !preview.shouldSwap) return;
        pending.cached = true;
        activeURL = url;
        entries.delete(id);
        entries.set(id, entry);
        // Only the destination needs a live page. Intermediate frames have no
        // HTMX bindings, so clean up the outgoing page just once per burst.
        const snapshot = entry.preview;
        if (rapid && !host && snapshot?.frame && snapshot.windowHeight === window.innerHeight &&
            Math.abs(main.getBoundingClientRect().width - snapshot.slotWidth) <= 1) {
            if (!main.querySelector(':scope > [data-task-pane-preview]')) {
                htmx.swap(main, '', { swapStyle: 'innerHTML', settleDelay: 0 }, { eventInfo: preview });
            }
            const frame = mountFrame(main, snapshot, pending);
            const style = getComputedStyle(main);
            frame.style.marginLeft = '-' + style.paddingLeft;
            frame.style.marginRight = '-' + style.paddingRight;
            const request = pending;
            request.stepFrame = snapshot;
            request.restoreStep = event => {
                if (pending !== request || request.superseded || !frame.isConnected) return;
                if (event?.type === 'pointerdown') {
                    const box = frame.querySelector('[data-preview-composer]')?.getBoundingClientRect();
                    if (!box || !main.contains(event.target) || event.clientX < box.left || event.clientX > box.right ||
                        event.clientY < box.top || event.clientY > box.bottom) return;
                }
                request.restoreStep = request.stepFrame = null;
                const paint = mountCachedPage(main, entry, preview, detail);
                if (event) focusStepComposer(main, event);
                return paint;
            };
            // Fast replies can go straight to the live page. A slow reply must
            // not keep the composer inert after the keyboard burst ends.
            detail.previewPaint = new Promise(resolve => setTimeout(() => {
                resolve(detail.xhr.readyState === 4 ? undefined : request.restoreStep?.());
            }, 110));
        } else {
            detail.previewPaint = mountCachedPage(main, entry, preview, detail);
        }
        return true;
    };

    document.addEventListener('htmx:beforeSend', function (event) {
        const detail = event.detail;
        const verb = detail.requestConfig?.verb;
        const target = detail.target;
        const threadKey = sendThreads.get(detail.xhr);
        if (threadKey) {
            // A form removed before the XHR finishes has no connected ancestor
            // for HTMX to notify. Catch that completion on the source itself.
            const source = detail.elt;
            // Even a detached target can apply out-of-band composer buttons
            // to the next thread. Keep the XHR result but skip that swap.
            function guardSwap(response) {
                if (response.detail.xhr === detail.xhr && !target.isConnected) response.detail.shouldSwap = false;
            }
            function sent(response) {
                if (response.detail.xhr !== detail.xhr) return;
                target.removeEventListener('htmx:beforeSwap', guardSwap, true);
                source.removeEventListener('htmx:afterRequest', sent, true);
                if (!source.isConnected) invalidatePages(threadKey);
            }
            target.addEventListener('htmx:beforeSwap', guardSwap, true);
            source.addEventListener('htmx:afterRequest', sent, true);
        }
        const owner = target?.closest(':is(#task-detail-content,[id^=task-detail-content--]), #chat-page-root');
        if (verb === 'get' && owner) {
            // A late fragment/poll can outlive its view. Even a swap into a
            // detached target processes hx-preserve against the live document,
            // stealing matching executions from a subsequently reopened thread.
            // Fence by DOM ownership, not task ID: reopening the same task is a
            // different view. Listen on the source so detached sources work too.
            const source = detail.elt;
            const xhr = detail.xhr;
            const discardDetachedResponse = response => {
                if (response.detail.xhr === xhr &&
                    (!owner.isConnected || !target.isConnected || !owner.contains(target))) {
                    response.preventDefault();
                }
            };
            const cleanup = response => {
                if (response.detail.xhr !== xhr) return;
                source.removeEventListener('htmx:beforeOnLoad', discardDetachedResponse);
                source.removeEventListener('htmx:afterRequest', cleanup);
            };
            source.addEventListener('htmx:beforeOnLoad', discardDetachedResponse);
            source.addEventListener('htmx:afterRequest', cleanup);
        }
    }, true);
    // Only a task follow-up has known single-thread scope. Never infer scope
    // from the current URL or project picker: the user can navigate mid-send.
    function followupThread(detail) {
        if (!cache || !detail.xhr || detail.requestConfig.verb !== 'post') return null;
        const path = detail.pathInfo?.finalRequestPath || detail.requestConfig.path;
        const view = detail.elt?.closest?.('#task-thread-view, [data-task-thread-view]');
        if (!path || !view?.dataset.taskId || !view.dataset.projectId) return null;
        try {
            const url = new URL(path, location.href);
            const task = url.pathname.match(/^\/tasks\/([^/]+)\/thread$/);
            const projects = url.searchParams.getAll('project_id');
            if (url.origin !== location.origin || !task || decodeURIComponent(task[1]) !== view.dataset.taskId ||
                projects.length > 1 || (projects.length && projects[0] !== view.dataset.projectId)) return null;
        } catch (_) { return null; }
        // Leaving before the response would otherwise save the pre-send DOM
        // right back into pages and HTMX history. A fresh view can be saved.
        invalidatedViews.add(view);
        view.setAttribute('hx-history', 'false');
        return cache.threadKey(view.dataset.projectId, view.dataset.taskId);
    }
    function invalidatePages(threadKey) {
        if (!threadKey) entries.clear();
        else entries.forEach((page, id) => {
            if (page.threadKey === threadKey) entries.delete(id);
        });
        // Only the outstanding refresh can race this write. Keep its original
        // identity even if the displayed tab changes or its entry was evicted.
        if (pending?.cached && (!threadKey || pending.threadKey === threadKey)) pending.superseded = true;
    }
    document.addEventListener('htmx:beforeRequest', function (event) {
        const detail = event.detail;
        const verb = detail.requestConfig?.verb;
        if (verb && verb !== 'get') {
            const threadKey = followupThread(detail);
            if (threadKey) sendThreads.set(detail.xhr, threadKey);
            invalidatePages(threadKey);
        }
    }, true);
    function preserveComposers(detail, next, root) {
        // Keep the live draft, attachment controls and their handlers. Queue and
        // active-turn controls belong to the server and must still be refreshed.
        const composers = [];
        composerRefreshes.set(detail.xhr, composers);
        next.content.querySelectorAll('form[id][data-attachment-state-key], #chat-form, #task-thread-form').forEach(form => {
            const id = form.id;
            const live = document.getElementById(id);
            if (form.dataset.attachmentStateKey === '') return;
            if (!live || !root.contains(live) || live.dataset.attachmentStateKey !== form.dataset.attachmentStateKey ||
                live.getAttribute('hx-post') !== form.getAttribute('hx-post')) return;
            form.setAttribute('hx-preserve', 'true');
            // Preserve the composer as one subtree. Preserving a child as well
            // makes HTMX pull it out of the retained form and lose its slot.
            form.querySelectorAll('[hx-preserve], [data-hx-preserve]').forEach(el => {
                el.removeAttribute('hx-preserve');
                el.removeAttribute('data-hx-preserve');
            });
            composers.push({
                form: live,
                focusedEditor: live.querySelector('[name=message]:focus, .ov-mention-editor:focus'),
                regions: ['pending-thread-inputs', id + '-primary-action'].map(regionID => ({
                    id: regionID, html: form.querySelector('#' + regionID)?.outerHTML
                })),
                turn: form.querySelector('input[name="expected_turn_id"]')?.cloneNode(true)
            });
        });
    }
    document.addEventListener('htmx:beforeSwap', function (event) {
        const detail = event.detail;
        if (detail.target?.matches?.('#main-content, :is(#thread-content,[id^=thread-content--]), #task-thread-view, #chat-page-root, [data-chat-transcript]')) {
            const slot = detail.target.closest('[data-task-pane-slot]');
            if (slot) window.clearTaskPanePreview(slot);
            else clearRefreshPreview();
        }
        if (detail._ovCachedPreview || detail.target?.id !== 'main-content') return;
        if (!pending || pending.xhr !== detail.xhr) return;
        if (pending.source?.dataset?.settingsReturn && detail.shouldSwap && detail.xhr.status === 200) {
            const retained = detail.target.querySelector('#settings-retained-workspace');
            if (!retained?.querySelector('form[data-attachment-state-key], [data-execution-pair]')) return;
            const next = document.createElement('template');
            next.innerHTML = detail.serverResponse;
            // Completed rows can have changed while the page was hidden.
            next.content.querySelectorAll('[data-execution-pair][hx-preserve]').forEach(row => row.removeAttribute('hx-preserve'));
            preserveComposers(detail, next, retained);
            detail.serverResponse = next.innerHTML;
            return;
        }
        if (!pending.cached) return;
        if (detail.xhr.status < 200 || detail.xhr.status >= 300) {
            entries.delete(key(pending.url));
            if (detail._ovPageLoadError || detail.xhr._ovOwnsRecovery) return;
            // A deleted/inaccessible thread must not stay visible from cache.
            detail.shouldSwap = true;
            detail.serverResponse = '<p role="alert">This thread could not be refreshed. Please reload or choose another thread.</p>';
            return;
        }
        if (pending.stepFrame) return;
        if (pending.superseded) {
            noReplacement(detail);
            return;
        }
        const next = document.createElement('template');
        next.innerHTML = detail.serverResponse;
        const currentRoot = transcript(detail.target);
        const nextRoot = transcript(next.content);
        if (!currentRoot || !nextRoot || currentRoot.id !== nextRoot.id) return;
        const scope = currentRoot.id === 'task-thread-view' ? 'data-task-id' : 'data-project-id';
        if (currentRoot.getAttribute(scope) !== nextRoot.getAttribute(scope)) return;
        // Live question events can supersede this snapshot without an HTMX
        // write. Keep the current Chat state, but finish the navigation just as
        // we do for a local write; cancelling the swap would strand the old URL.
        if (currentRoot.id === 'chat-page-root' && typeof detail.xhr._chatInputRevision === 'number' &&
            detail.xhr._chatInputRevision !== (window._chatInputRevision || 0)) {
            noReplacement(detail);
            return;
        }
        detail._ovThreadRefresh = true;
        // Preserve unchanged execution DOM during an authoritative full-page swap.
        const pairs = new Map(Array.from(currentRoot.querySelectorAll('[data-exec-id][data-execution-revision]'), el => [el.id, el]));
        nextRoot.querySelectorAll('[data-exec-id][data-execution-revision]').forEach(el => {
            // Full thread markup marks terminal pairs preserved by default.
            // A cached pair can be older, so preserve only after comparing it.
            el.removeAttribute('hx-preserve');
            const old = pairs.get(el.id);
            // A fast response can arrive while cached output is still hydrating.
            // Swapping cancels that work; preserving its placeholders would leave
            // a transcript with neither rendered rows nor a renderer to fill them.
            const hydrated = old && Array.from(old.querySelectorAll('[data-raw-content]')).every(source => {
                const raw = source.getAttribute('data-raw-content') || '';
                return !raw.trim() || source._renderedRevision === (source.getAttribute('data-raw-revision') || raw);
            });
            if (hydrated && !old.querySelector('[data-chat-input-request-id]') && !el.querySelector('[data-chat-input-request-id]') && old.getAttribute('data-execution-revision') === el.getAttribute('data-execution-revision') &&
                /^(completed|failed|cancelled)$/.test(old.getAttribute('data-exec-status'))) {
                el.setAttribute('hx-preserve', 'true');
            }
        });
        // A warm refresh can contain the exact terminal transcript already on
        // screen. Preserve its scroll container as well as its execution rows:
        // replacing it briefly hides the page and resets scrollTop before the
        // new page scripts run. Compare the surrounding rows too so paging,
        // agent banners and queued inputs still receive server updates.
        const messagesSelector = currentRoot.id === 'task-thread-view' ? '#task-thread-messages' : '#chat-messages';
        const revisionAttribute = currentRoot.id === 'task-thread-view' ? 'data-thread-revision' : 'data-chat-revision';
        const currentMessages = currentRoot.querySelector(messagesSelector);
        const nextMessages = nextRoot.querySelector(messagesSelector);
        if (currentMessages && nextMessages &&
            !currentMessages.hasAttribute('data-transcript-hydrating') &&
            currentRoot.getAttribute(revisionAttribute) &&
            currentRoot.getAttribute(revisionAttribute) === nextRoot.getAttribute(revisionAttribute)) {
            const oldChildren = Array.from(currentMessages.children);
            const newChildren = Array.from(nextMessages.children);
            const unchanged = newChildren.length === oldChildren.length && newChildren.every((child, i) => {
                const old = oldChildren[i];
                if (child.matches('[data-execution-pair]')) {
                    return child.id === old.id && child.getAttribute('hx-preserve') === 'true';
                }
                return child.outerHTML === withoutRuntimeState(old);
            });
            if (unchanged) {
                preservedScrolls.set(detail.xhr, {messages: currentMessages, top: currentMessages.scrollTop});
                nextMessages.setAttribute('hx-preserve', 'true');
                nextMessages.querySelectorAll('[hx-preserve]').forEach(el => el.removeAttribute('hx-preserve'));
            }
        }
        if (nextMessages?.hasAttribute('data-transcript-hydrating') && nextMessages.getAttribute('hx-preserve') !== 'true') {
            // A local response can beat the cached render. Bridge that second
            // swap with the same viewport instead of cloning hidden placeholders.
            holdRefreshPreview(currentMessages, detail.xhr,
                currentMessages?.hasAttribute('data-transcript-hydrating') ? pending.preview : null);
        }
        preserveComposers(detail, next, currentRoot);
        detail.serverResponse = next.innerHTML;
    }, true);
    document.addEventListener('htmx:afterSwap', function (event) {
        const scroll = preservedScrolls.get(event.detail.xhr);
        if (scroll && event.detail.target?.id === 'main-content') {
            // HTMX temporarily parks preserved nodes outside their layout. That
            // move can clamp scrollTop; restore it synchronously before paint.
            if (scroll.messages.isConnected) scroll.messages.scrollTop = scroll.top;
            preservedScrolls.delete(event.detail.xhr);
        }
        // Direct cached swaps do not carry eventInfo into afterSwap detail.
        // Mark them while restoration is synchronous, before page handlers run.
        if (restoringEntry && event.detail.target?.id === 'main-content') {
            event.detail._ovCachedPreview = true;
        }
        // HTMX does not carry custom beforeSwap fields into afterSwap. Restore
        // the refresh marker before task handlers decide whether to reset scroll.
        if (event.detail.target?.id === 'main-content' && composerRefreshes.has(event.detail.xhr)) {
            event.detail._ovThreadRefresh = true;
        }
    }, true);
    document.addEventListener('htmx:afterSwap', function (event) {
        if (event.detail._ovCachedPreview) return;
        if (event.detail.target?.id === 'main-content') {
            activeURL = pending?.url || location.pathname + location.search;
            if (pending?.stepFrame && pending.xhr === event.detail.xhr && !pending.superseded) {
                const root = transcript(event.detail.target);
                const messages = root?.querySelector('[data-chat-transcript]');
                if (messages && cache?.threadKey(root.dataset.projectId, root.dataset.taskId) === pending.threadKey) {
                    if (!messages.hasAttribute('data-transcript-hydrating') || !holdRefreshPreview(messages, null, pending.stepFrame, true)) {
                        applyPreviewScroll(messages, pending);
                    }
                }
            }
            // HTMX copies only selected beforeSwap fields into afterSwap detail.
            // Carry the reconciliation data by request identity instead.
            const composers = composerRefreshes.get(event.detail.xhr) || [];
            composerRefreshes.delete(event.detail.xhr);
            composers.forEach(update => {
                if (!update.form.isConnected) return;
                // WebKit can blur the editor when HTMX temporarily detaches
                // the preserved form. Never steal focus from another control.
                if (update.focusedEditor && document.activeElement === document.body) {
                    update.focusedEditor.focus({preventScroll:true});
                }
                const handoff = update.form.querySelector('[data-task-server-switch]');
                if (handoff) handoff._followingMove = false;
                update.regions.forEach(region => {
                    const target = update.form.querySelector('#' + region.id);
                    if (target && region.html) {
                        // Use HTMX so fresh queue buttons receive request handlers
                        // and replaced controls get their usual cleanup.
                        htmx.swap(target, region.html, { swapStyle: 'outerHTML', settleDelay: 0 });
                    }
                });
                update.form.querySelector('input[name="expected_turn_id"]')?.remove();
                if (update.turn) update.form.appendChild(update.turn);
            });
        }
    });
    document.addEventListener('htmx:pushedIntoHistory', releaseHistorySnapshot);
    document.addEventListener('htmx:replacedInHistory', releaseHistorySnapshot);
    document.addEventListener('htmx:afterRequest', function (event) {
        if (event.detail.requestConfig?.verb && event.detail.requestConfig.verb !== 'get') {
            invalidatePages(sendThreads.get(event.detail.xhr));
        }
        if (pending?.xhr !== event.detail.xhr) return;
        const snapshot = historySnapshot;
        const xhr = pending.xhr;
        restoreSource(pending);
        pending = null;
        // A failed picker switch must also undo any cached destination preview.
        if (xhr.status !== 0 && !(xhr._ovOwnsRecovery && xhr.status >= 400)) {
            releaseHistorySnapshot();
            return;
        }
        // Aborting A in favor of B must retain the original history owner until
        // B commits. A genuine network failure restores that outgoing page.
        setTimeout(function () {
            if (pending || !snapshot || historySnapshot !== snapshot) return;
            const main = document.getElementById('main-content');
            if (main.querySelector('[data-page-load-error]')) {
                releaseHistorySnapshot();
                return;
            }
            const rollback = { target: main, xhr: xhr, serverResponse: snapshot.innerHTML, shouldSwap: true, _ovCachedPreview: true };
            if (htmx.trigger(main, 'htmx:beforeSwap', rollback) && rollback.shouldSwap) {
                htmx.swap(main, snapshot.innerHTML, { swapStyle: 'innerHTML', settleDelay: 0 }, { eventInfo: rollback });
            }
            activeURL = location.pathname + location.search;
            releaseHistorySnapshot();
        }, 0);
    });
    window.addEventListener('popstate', function () {
        restoreSource(pending);
        pending = null;
        activeURL = location.pathname + location.search;
        // Let HTMX save the outgoing snapshot before releasing the temporary owner.
        setTimeout(releaseHistorySnapshot, 0);
    }, true);
    document.addEventListener('htmx:historyRestore', function () {
        activeURL = location.pathname + location.search;
        releaseHistorySnapshot();
    });
    window.addEventListener('pagehide', () => entries.clear());
})();
