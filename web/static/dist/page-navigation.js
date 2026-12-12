(function () {
    // One owner for full-page fragment navigation, including sidebar links.
    let currentPageRequest = null;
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
    if (window.addEventListener) window.addEventListener('popstate', function() {
        const previous = currentPageRequest;
        currentPageRequest = null;
        pageNavigationGeneration++;
        syncNavigationSelection(null);
        if (previous && previous.readyState !== 4) previous.abort();
    }, true);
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
        const cached = window.showCachedThreadNavigation && window.showCachedThreadNavigation(detail);
        const path = new URL(detail.pathInfo?.finalRequestPath || detail.requestConfig?.path || '', location.href).pathname;
        if (!cached && detail.requestConfig?.verb === 'get' && /^\/tasks\/[^/]+$/.test(path)) {
            detail.target.setAttribute('data-page-loading', '');
        }
    });
    function clearPageLoading() {
        const main = document.getElementById('main-content');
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
        // The request no longer owns selection. Follow the displayed page
        // again, including later workspace/history changes. An aborted
        // older request must not clear a newer request's selection.
        syncNavigationSelection(null);
        if (!event.detail.successful) {
            clearPageLoading();
        }
    });
    document.addEventListener('htmx:sendAbort', function(event) {
        if (event.detail.target && event.detail.target.id === 'main-content' && !currentPageRequest) clearPageLoading();
    });
    document.addEventListener('htmx:beforeSwap', function(event) {
        const detail = event.detail;
        if (detail.target && detail.target.id === 'main-content' && detail.xhr !== currentPageRequest) {
            detail.shouldSwap = false;
            event.preventDefault();
        }
    });
    window.openVibelyNavigate = function(url, historyURL, signal, restoreWorkspace, options) {
        if (signal?.aborted) return Promise.reject(new DOMException('Navigation cancelled', 'AbortError'));
        var source = document.createElement('a');
        source.className = 'hidden';
        source.setAttribute('aria-hidden', 'true');
        source.setAttribute('tabindex', '-1');
        source.setAttribute('href', url);
        source.setAttribute('hx-get', url);
        source.setAttribute('hx-target', '#main-content');
        source.setAttribute('hx-swap', 'innerHTML');
        source.setAttribute('hx-push-url', historyURL || 'true');
        document.body.appendChild(source);
        let response = null;
        let navigationXHR = null;
        let navigationAborted = false;
        let redirectLocation = null;
        source.addEventListener('htmx:sendAbort', function() { navigationAborted = true; });
        let workspaceUnavailable = false;
        // Restoring a tab must not strand the whole workspace on a
        // sleeping/deleted server's last-opened item. Stop HTMX before
        // it swaps a waiting page or follows the reconnect redirect.
        source.addEventListener('htmx:beforeOnLoad', function(event) {
            const xhr = event.detail.xhr;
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

    window.syncOpenVibelyPageTitle = function(root) {
        if (!root) return;
        var marker = root.matches && root.matches('[data-openvibely-page-title]')
            ? root
            : root.querySelector && root.querySelector('[data-openvibely-page-title]');
        if (!marker) return;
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
