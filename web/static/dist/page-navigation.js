(function () {
    const chatVersion = document.currentScript?.dataset?.chatVersion;
    // One owner for full-page fragment navigation, including sidebar links.
    let currentPageRequest = null;
    // Borrow only the unbound composer from the existing task template. No
    // task owner, action, checklist or inspector should enter the live page.
    let openingChat;
    function openingChatServer(url) {
        const project = url.searchParams.get('project_id');
        const scope = window.openVibelyProjectTab(project);
        const copies = window.openVibelySharedProjectMachines?.[scope];
        if (!copies || copies.length < 2) return;
        let selected = url.searchParams.get('chat_project') || project;
        if (selected === scope) {
            try { selected = localStorage.getItem('ov.composer.destination.' + scope); } catch (_) {}
        }
        const match = copies.find(copy => copy.ID === selected);
        if (match?.Machine) return {name:match.Machine, known:true};
        return {name:copies.find(copy => !copy.ID.startsWith('r-'))?.Machine || 'Select a server'};
    }
    function showChatOpening(main, url) {
        const header = document.getElementById('ov-chat-loading-header')?.content.firstElementChild;
        const source = document.getElementById('ov-task-pane-template')?.content.querySelector('.chat-input-shadow-gutter');
        if (!header || !source) return;
        const frame = document.createElement('div');
        frame.className = 'h-full w-full flex flex-col min-w-0';
        frame.dataset.chatOpening = '';
        frame.setAttribute('hx-disable', '');
        const spinner = document.createElement('div');
        spinner.className = 'task-pane-loading flex-1 min-h-0';
        spinner.setAttribute('role', 'status');
        spinner.setAttribute('aria-label', 'Loading conversation');
        const gutter = source.cloneNode(true);
        gutter.inert = true;
        gutter.dataset.chatOpeningGutter = '';
        gutter.querySelector('form').removeAttribute('data-composer-auto-focus');
        gutter.setAttribute('hx-disable', '');
        gutter.querySelector('[data-task-change-activity]')?.parentElement.remove();
        gutter.querySelectorAll('ov-task-checklist, [data-composer-destination-picker]').forEach(el => el.remove());
        gutter.querySelector('ov-editor').setAttribute('disabled', '');
        // Match the responsive width limits of Chat's project selector on the borrowed task button.
        gutter.querySelector('[data-composer-server]').classList.add('min-w-0', 'max-w-[8rem]', 'sm:max-w-[200px]');
        window.openVibelyTaskPaneHost.showOpeningPickers(gutter, openingChatServer(url));
        gutter.querySelector('[data-task-server-picker]').removeAttribute('data-task-server-picker');
        frame.append(header.cloneNode(true), spinner, gutter);
        main.append(frame);
    }
    // Remove the transient frame before HTMX snapshots or parks the old page.
    // Rebind only uninitialized nodes, never a previous project's live form.
    document.addEventListener('htmx:beforeSwap', function(event) {
        const {target, xhr, shouldSwap} = event.detail;
        if (target?.id !== 'main-content' || xhr !== currentPageRequest || !shouldSwap) return;
        const frame = target.querySelector(':scope > [data-chat-opening]');
        const shared = target.querySelector(':scope > #shared-chat-root');
        if (frame || (shared?.hasAttribute('data-chat-resolving') && xhr._ovResolvingChat)) {
            openingChat = {button: (frame || shared).querySelector('[aria-controls="chat-actions-menu"]'),
                gutter: (frame || shared).querySelector('[data-chat-opening-gutter]')};
            frame?.remove();
        }
    }, true);
    window.ovTakeChatOpening = function(root) {
        if (!openingChat || !root) return;
        const {button, gutter} = openingChat;
        openingChat = null;
        if (button) root.querySelector('[aria-controls="chat-actions-menu"]').replaceWith(button);
        return gutter;
    };
    window.ovBindChatOpening = function(incoming) {
        const gutter = window.ovTakeChatOpening(incoming.closest('#chat-page-root'));
        if (!gutter) return incoming;
        const form = gutter.querySelector('form');
        const editor = form.querySelector('ov-editor');
        function bind(node, next) {
            for (const attr of Array.from(node.attributes)) node.removeAttribute(attr.name);
            for (const attr of next.attributes) node.setAttribute(attr.name, attr.value);
            node.replaceChildren(...next.childNodes);
            next.replaceWith(node);
        }
        bind(editor, incoming.querySelector('ov-editor'));
        bind(form, incoming);
        return form;
    };
    let pageNavigationGeneration = 0;
    window.openVibelyNavigationGeneration = function() { return pageNavigationGeneration; };
    let pendingSelectionURL = null;
    window.openVibelyNavigationSelectionURL = function() { return pendingSelectionURL; };
    function syncNavigationSelection(url) {
        pendingSelectionURL = url;
        document.dispatchEvent(new CustomEvent('openvibely-navigation-selection'));
    }
    ['htmx:pushedIntoHistory', 'htmx:replacedInHistory', 'htmx:historyRestore'].forEach(function(name) {
        document.addEventListener(name, function() { syncNavigationSelection(null); });
    });
    // Capture runs before HTMX restores cached history or starts a
    // cache-miss request. A late response must not replace history.
    function cancelPageNavigation() {
        const previous = currentPageRequest;
        currentPageRequest = null;
        pageNavigationGeneration++;
        syncNavigationSelection(null);
        if (previous && previous.readyState !== 4) previous.abort();
    }
    if (window.addEventListener) window.addEventListener('popstate', cancelPageNavigation, true);
    window.openVibelyCancelPageNavigation = function() {
        cancelPageNavigation();
        clearPageLoading();
    };
    document.addEventListener('htmx:beforeRequest', function(event) {
        const detail = event.detail;
        if (event.defaultPrevented || !detail.target || detail.target.id !== 'main-content') return;
        const previous = currentPageRequest;
        currentPageRequest = detail.xhr;
        pageNavigationGeneration++;
        // Set intent before aborting the previous request or mounting a
        // cached view. Only this request may subsequently settle it.
        if (detail.requestConfig?.verb === 'get') {
            syncNavigationSelection(new URL(detail.pathInfo?.finalRequestPath || detail.requestConfig.path, location.href).href);
        }
        if (previous && previous !== detail.xhr && previous.readyState !== 4) previous.abort();
        clearPageLoading();
        // The shared draft already displays its own loading state. Do not
        // replace it with a cached conversation before checking for a draft.
        if (detail.xhr._ovResolvingChat) return;
        const cached = window.showCachedThreadNavigation && window.showCachedThreadNavigation(detail);
        if (!cached && detail.requestConfig?.verb === 'get') {
            const url = new URL(pendingSelectionURL, location.href);
            if (url.pathname === '/chat') showChatOpening(detail.target, url);
            // Custom pages have a second loading phase inside their iframe.
            // Keep the current view in place until the host is ready to swap.
            if (/^\/p\/[^/]+$/.test(url.pathname)) return;
            // Keep the board visible until the Archive response can replace it.
            if (!archiveBoard(detail.target, detail.requestConfig.path)) detail.target.setAttribute('data-page-loading', '');
        }
    });
    // Only full-page GET requests get an error screen. Automatic moves and
    // workspace restoration have their own recovery and draft handling.
    function pageLoadError(detail) {
        const {target, xhr, requestConfig} = detail;
        if (target?.id !== 'main-content' || xhr !== currentPageRequest || requestConfig?.verb !== 'get' ||
            xhr._ovOwnsRecovery || xhr.status === 401) return;
        const url = new URL(detail.pathInfo?.finalRequestPath || requestConfig.path, location.href);
        if (url.origin !== location.origin) return;
        // HTMX stores the section separately from the GET request path.
        if (detail.pathInfo?.anchor) url.hash = detail.pathInfo.anchor;
        const id = url.pathname.match(/^\/tasks\/([^/]+)$/)?.[1];
        const isTask = id && id !== 'new' && id !== 'sidebar';
        const subject = isTask ? 'task' : 'page';
        const title = isTask
            ? document.querySelector('[data-task-list-row="' + CSS.escape(id) + '"] .task-list-title')?.textContent.trim()
            : Array.from(document.querySelectorAll('a[data-nav-base]'))
                .find(link => link.pathname === url.pathname || link.dataset.navBase === url.pathname)
                ?.querySelector('.sidebar-text')?.textContent.trim()
                || (url.pathname === '/servers' ? 'Servers settings' : '');
        const panel = document.createElement('div');
        panel.className = 'flex h-full flex-col items-center justify-center gap-3 text-center';
        panel.setAttribute('role', 'alert');
        panel.dataset.pageLoadError = url.href;
        panel.innerHTML = `
            <svg class="h-8 w-8 text-warning" aria-hidden="true" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round">
                <path d="M10.3 4a2 2 0 0 1 3.4 0l8 14a2 2 0 0 1-1.7 3H4a2 2 0 0 1-1.7-3ZM12 9v4m0 4h.01"/>
            </svg>
            <p class="font-medium"></p>
            <p class="text-sm opacity-60"></p>
            <button type="button" class="btn btn-ghost btn-sm" title="Retry loading this ${subject}" aria-label="Retry loading this ${subject}" hx-target="#main-content" hx-swap="innerHTML" hx-disabled-elt="this">
                <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" aria-hidden="true">
                    <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15"/>
                </svg>
            </button>
            <span class="text-xs opacity-50"></span>`;
        const heading = panel.querySelector('p');
        heading.textContent = title ? `Couldn’t load “${title}”` : `Couldn’t load this ${subject}`;
        panel.dataset.openvibelyPageTitle = heading.textContent + ' - OpenVibely';
        const retry = panel.querySelector('button');
        const message = panel.querySelector('p + p');
        if (xhr.status === 403 || xhr.status === 404) {
            message.textContent = xhr.status === 403
                ? `You don’t have permission to view this ${subject}.`
                : isTask ? 'This task could not be found. It may have been deleted or moved.' : 'This page could not be found.';
            retry.remove();
        } else {
            message.textContent = xhr.status
                ? `The ${subject} is temporarily unavailable. Try again in a moment.`
                : 'Couldn’t connect. Check your connection and try again.';
            retry.setAttribute('hx-get', url.pathname + url.search + url.hash);
            retry.setAttribute('hx-replace-url', 'true');
        }
        panel.querySelector('span').textContent = xhr.status ? `HTTP ${xhr.status}` : 'Connection failed';
        return {html: panel.outerHTML, url, target: window.workspaceNavigation?.settingsErrorTarget?.(target, url) || target};
    }
    // HTMX 2.0.11 skips its history step on sendError/timeout. Keep its
    // session cache and current path in sync before swapping in the error.
    function commitTransportFailure(url) {
        if (window.openVibelyWorkspaceURL) url = new URL(window.openVibelyWorkspaceURL(url));
        const path = url.pathname + url.search + url.hash;
        const previous = location.pathname + location.search;
        if (path === previous + location.hash || !htmx.config.historyEnabled) return;
        const historyElt = document.querySelector('[hx-history-elt],[data-hx-history-elt]') || document.body;
        if (htmx.config.historyCacheSize > 0 && !document.querySelector('[hx-history="false" i],[data-hx-history="false" i]')) {
            htmx.trigger(document.body, 'htmx:beforeHistorySave', {path: previous, historyElt});
            const clone = historyElt.cloneNode(true);
            clone.querySelectorAll('.' + CSS.escape(htmx.config.requestClass)).forEach(el => el.classList.remove(htmx.config.requestClass));
            clone.querySelectorAll('[data-disabled-by-htmx]').forEach(el => el.removeAttribute('disabled'));
            const key = 'htmx-history-cache';
            try {
                const cache = JSON.parse(sessionStorage.getItem(key) || '[]').filter(item => item.url !== previous);
                cache.push({url: previous, content: clone.innerHTML, title: document.title, scroll: window.scrollY});
                sessionStorage.setItem(key, JSON.stringify(cache.slice(-htmx.config.historyCacheSize)));
            } catch {
                // On a quota failure let Back fetch the page instead of restoring stale content.
                try { sessionStorage.removeItem(key); } catch {}
            }
        }
        history.replaceState({htmx: true}, '', location.href);
        history.pushState({htmx: true}, '', path);
        try { sessionStorage.setItem('htmx-current-path-for-history', path); } catch {}
        htmx.trigger(document.body, 'htmx:pushedIntoHistory', {path});
    }
    function showTransportFailure(event) {
        const failure = pageLoadError(event.detail);
        if (!failure) return;
        commitTransportFailure(failure.url);
        htmx.swap(failure.target, failure.html, {swapStyle: 'innerHTML'});
    }
    document.addEventListener('htmx:sendError', showTransportFailure);
    document.addEventListener('htmx:timeout', showTransportFailure);
    function clearPageLoading() {
        const main = document.getElementById('main-content');
        main?.querySelector(':scope > [data-chat-opening]')?.remove();
        if (main) main.removeAttribute('data-page-loading');
    }
    document.addEventListener('htmx:beforeHistorySave', clearPageLoading);
    document.addEventListener('htmx:afterSwap', function(event) {
        if (event.detail.target && event.detail.target.id === 'main-content') {
            clearPageLoading();
        }
    });
    document.addEventListener('htmx:afterRequest', function(event) {
        if (event.detail.xhr !== currentPageRequest) return;
        openingChat = null;
        // The request no longer owns selection. Follow the displayed page
        // again, including later workspace/history changes. An aborted
        // older request must not clear a newer request's selection.
        syncNavigationSelection(null);
        // Settings can retarget a successful swap to its own pane.
        clearPageLoading();
    });
    document.addEventListener('htmx:sendAbort', function(event) {
        if (event.detail.target && event.detail.target.id === 'main-content' && !currentPageRequest) clearPageLoading();
    });
    function archiveBoard(main, url) {
        if (!url || main?.id !== 'main-content') return;
        const next = new URL(url, location.href);
        if (next.pathname !== '/tasks/archive') return;
        const board = main.querySelector(':scope > [data-tasks-view]:not([inert])');
        if (board && board.querySelector('#tasks-page')?.dataset.projectId === next.searchParams.get('project_id')) return board;
    }
    document.addEventListener('htmx:beforeSwap', function(event) {
        const detail = event.detail;
        if (detail.target && detail.target.id === 'main-content' && detail.xhr !== currentPageRequest) {
            detail.shouldSwap = false;
            event.preventDefault();
            return;
        }
        if (detail.shouldSwap && detail.xhr?.status === 200 && detail.requestConfig?.verb === 'get') {
            const board = archiveBoard(detail.target, detail.xhr.responseURL);
            if (board) {
                // Like Settings, retain the live workspace instead of serializing every card for history.
                const host = document.createElement('div');
                host.dataset.archiveHost = '';
                host.className = 'h-full min-h-0';
                host.setAttribute('hx-history', 'false');
                board.before(host);
                board.inert = true;
                board.style.display = 'none';
                detail.target = host;
            }
        }
        if (detail.xhr?.status >= 400 && !event.defaultPrevented) {
            const failure = pageLoadError(detail);
            if (!failure) return;
            detail.shouldSwap = true;
            // Permission denials normally suppress swaps. A page navigation must
            // replace the previous conversation even with HX-Reswap: none.
            if (detail.xhr.status === 403) detail.swapOverride = 'innerHTML';
            detail.target = failure.target;
            detail.serverResponse = failure.html;
            detail._ovPageLoadError = true;
        }
    });
    window.openVibelyNavigate = function(url, historyURL, signal, restoreWorkspace, options) {
        if (signal?.aborted) return Promise.reject(new DOMException('Navigation cancelled', 'AbortError'));
        // Only ordinary links can reuse a pane. Project restores, redirects and
        // explicit reloads still need the HTTP response from page navigation.
        if (!historyURL && !signal && !restoreWorkspace && !options &&
            window.openVibelyTaskTabs?.openTaskLink?.(url)) return Promise.resolve();
        var source = document.createElement('a');
        source.className = 'hidden';
        source.setAttribute('aria-hidden', 'true');
        source.setAttribute('tabindex', '-1');
        source.setAttribute('href', url);
        source.setAttribute('hx-get', url);
        source.setAttribute('hx-target', '#main-content');
        source.setAttribute('hx-swap', 'innerHTML');
        if (options?.refreshVisibleThread) source.dataset.refreshVisibleThread = 'true';
        source.setAttribute(options?.replaceHistory ? 'hx-replace-url' : 'hx-push-url', historyURL || 'true');
        document.body.appendChild(source);
        let response = null;
        let navigationXHR = null;
        let navigationAborted = false;
        let redirectLocation = null;
        source.addEventListener('htmx:sendAbort', function() { navigationAborted = true; });
        let workspaceUnavailable = false;
        const ownsRecovery = restoreWorkspace || options?.captureLocation || options?.preserveOnError;
        // Restoring a tab must not strand the whole workspace on a
        // sleeping/deleted server's last-opened item. Stop HTMX before
        // it swaps a waiting page or follows the reconnect redirect.
        source.addEventListener('htmx:beforeOnLoad', function(event) {
            const xhr = event.detail.xhr;
            if (options?.resolveChat && (xhr.status < 200 || xhr.status >= 300 || !options.resolveChat(xhr.responseText))) {
                event.preventDefault();
                return;
            }
            // Keep a visible thread on transport and server failures, but replace it on denied or deleted content.
            if (options?.refreshVisibleThread && xhr.status < 500) xhr._ovOwnsRecovery = ownsRecovery;
            // HTMX otherwise follows HX-Location outside this request's promise.
            if (options?.captureLocation && xhr.status === 200) {
                redirectLocation = xhr.getResponseHeader('HX-Location');
                if (redirectLocation) event.preventDefault();
            }
            if (!restoreWorkspace) return;
            const waiting = xhr.status === 200 && xhr.responseText.includes('data-server-waiting') &&
                new DOMParser().parseFromString(xhr.responseText, 'text/html').querySelector('[data-server-waiting]');
            if (waiting || (xhr.status === 401 && xhr.getResponseHeader('HX-Redirect')?.startsWith('/servers?reconnect='))) {
                workspaceUnavailable = true;
                event.preventDefault();
            }
        });
        function cancelNavigation() { navigationXHR?.abort(); }
        function guardNavigation(event) {
            if (signal?.aborted && event.detail.xhr === navigationXHR) {
                event.detail.shouldSwap = false;
                event.preventDefault();
            }
        }
        source.addEventListener('htmx:beforeRequest', function(event) {
            navigationXHR = event.detail.xhr;
            if (options?.resolveChat) navigationXHR._ovResolvingChat = true;
            navigationXHR._ovOwnsRecovery = ownsRecovery || options?.refreshVisibleThread;
            if (signal?.aborted) event.preventDefault();
        });
        signal?.addEventListener('abort', cancelNavigation, {once: true});
        document.body.addEventListener('htmx:beforeSwap', guardNavigation);
        function cleanupNavigation() {
            signal?.removeEventListener('abort', cancelNavigation);
            document.body.removeEventListener('htmx:beforeSwap', guardNavigation);
            source.remove();
        }
        source.addEventListener('htmx:afterRequest', function(event) { response = event.detail.xhr; });
        var request = htmx.ajax('GET', url, {
            headers: chatVersion && window.ovInitChatComposer && window.cleanAssistantMessages && window.ovModelPicker
                ? {'X-OV-Chat-Scripts': chatVersion} : {},
            source: source,
            target: '#main-content',
            swap: 'innerHTML'
        });
        request.then(cleanupNavigation, cleanupNavigation);
        return request.then(function() {
            if (signal?.aborted) throw new DOMException('Navigation cancelled', 'AbortError');
            if (workspaceUnavailable || !response || response.status < 200 || response.status >= 300) {
                const error = new Error('Navigation failed');
                error.workspaceUnavailable = workspaceUnavailable;
                error.status = response ? response.status : 0;
                throw error;
            }
            if (redirectLocation) return {redirectLocation};
        }, function(error) {
            if (navigationAborted || signal?.aborted) throw new DOMException('Navigation cancelled', 'AbortError');
            throw error;
        });
    };

    // Project and conversation pickers roll back to the current page on failure.
    window.openVibelyNavigateProject = function(url, restoreWorkspace = false) {
        // A project's last URL can belong to an editor still mounted in the pane host.
        if (window.openVibelyTaskTabs?.restoreSidebarPage?.(url, true)) return Promise.resolve();
        return window.openVibelyNavigate(url, undefined, undefined, restoreWorkspace, {preserveOnError: true});
    };

    window.syncOpenVibelyPageTitle = function(root) {
        if (!root) return;
        var marker = root.matches && root.matches('[data-openvibely-page-title]')
            ? root
            : root.querySelector && root.querySelector('[data-openvibely-page-title]');
        if (!marker) return;
        // A pane's HTMX swap can finish after another conversation gained focus.
        const pane = marker.closest?.('[data-task-pane]');
        if (pane) {
            const current = window.openVibelyTaskWorkspaces?.current();
            if (!current || current !== window.openVibelyTaskWorkspaces.get(pane)) return;
        }
        document.title = marker.getAttribute('data-openvibely-page-title');
    };

    function syncOpenVibelyTitleFromHTMX(event) {
        var target = event && event.detail && event.detail.target;
        if (!target) target = document.getElementById('main-content');
        window.syncOpenVibelyPageTitle(target);
    }

    document.addEventListener('htmx:afterSwap', syncOpenVibelyTitleFromHTMX);
    document.addEventListener('htmx:historyRestore', function(event) {
        if (typeof resetKanbanInteractionForNavigation === 'function') resetKanbanInteractionForNavigation();
        syncOpenVibelyTitleFromHTMX(event);
    });
    if (window.addEventListener) window.addEventListener('popstate', function() {
        if (typeof resetKanbanInteractionForNavigation === 'function') resetKanbanInteractionForNavigation();
    });

    window.openVibelySubmitNavigate = function(form) {
        if (!form || !window.htmx) return Promise.reject(new Error('HTMX navigation unavailable'));
        var values = {};
        new FormData(form).forEach(function(value, key) { values[key] = value; });
        return htmx.ajax((form.getAttribute('method') || 'POST').toUpperCase(), form.getAttribute('action'), {
            source: form,
            target: '#main-content',
            swap: 'innerHTML',
            values: values
        });
    };
})();
