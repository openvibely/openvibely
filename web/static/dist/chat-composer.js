			// Shared, swap-safe composer focus lifecycle for Chat and task Threads.
			if (!window._openVibelyComposerFocusReady) {
				window._openVibelyComposerFocusReady = true;
				window._openVibelyComposerFocusState = { token: 0, timer: 0, historyTimer: 0, interaction: 0, navigationTrigger: null, pendingEditor: null };
				var _composerFocusState = window._openVibelyComposerFocusState;

				function _cancelComposerFocus(consume) {
					// Retain a live pending composer across swap cancellation so an
					// intervening user action can consume the attempt before settling.
					var pending = _composerFocusState.pendingEditor;
					if (consume === true && pending) pending.dataset.composerFocusInitialized = 'true';
					if (consume === true || (pending && !pending.isConnected)) _composerFocusState.pendingEditor = null;
					_composerFocusState.token++;
					if (_composerFocusState.timer) window.clearTimeout(_composerFocusState.timer);
					if (_composerFocusState.historyTimer) window.clearTimeout(_composerFocusState.historyTimer);
					_composerFocusState.timer = 0;
					_composerFocusState.historyTimer = 0;
				}

				function _composerFocusInteraction() {
					_composerFocusState.navigationTrigger = null;
					_composerFocusState.interaction++;
					_cancelComposerFocus(true);
				}

				function _composerFocusVisible(element) {
					if (!element || !element.isConnected || element.disabled || element.hidden) return false;
					if (element.closest('[hidden], [inert], .hidden, dialog:not([open])')) return false;
					var style = window.getComputedStyle ? window.getComputedStyle(element) : null;
					return !style || (style.display !== 'none' && style.visibility !== 'hidden');
				}

				function _composerFocusOverlayActive() {
					var overlays = document.querySelectorAll('dialog[open], [role="dialog"][aria-modal="true"], [data-chat-actions-open="true"], [aria-haspopup][aria-expanded="true"], [data-openvibely-menu-open="true"]');
					for (var i = 0; i < overlays.length; i++) {
						var overlay = overlays[i];
						if (overlay.tagName === 'DIALOG' && !overlay.open) continue;
						if (_composerFocusVisible(overlay)) return true;
					}
					return false;
				}

				function _composerFocusMeaningful(element) {
					if (!element || element === document.body || element === document.documentElement) return false;
					return _composerFocusVisible(element) && element.matches('input, textarea, select, button, a[href], [contenteditable="true"], [tabindex]:not([tabindex="-1"])');
				}

				function _cancelComposerFocusForSwap(event) {
					var target = event.detail && (event.detail.target || event.detail.elt);
					var composer = target && target.closest && target.closest('form[data-composer-auto-focus="true"]');
					var editor = composer && composer.querySelector('[name="message"]');
					var replacesEditor = editor && target.contains(editor);
					var containsComposer = target && target.querySelector && target.querySelector('form[data-composer-auto-focus="true"]');
					// Control-only refreshes leave the pending editor intact, and
					// their settle target cannot restart the form's focus request.
					if (!target || target.id === 'main-content' || replacesEditor || containsComposer) {
						_cancelComposerFocus();
					}
				}

				function _composerFocusNavigationTrigger(event) {
					var target = event && event.detail && (event.detail.target || event.detail.elt);
					var active = document.activeElement;
					if (!target || target.id !== 'main-content' || !active || !active.matches) return null;
					// HTMX restores matching button IDs across task navigation. That
					// breadcrumb focus belongs to navigation, not a new editing choice.
					if (active.matches('[data-breadcrumb-selector-button]') && active.closest(':is(#task-detail-content,[id^=task-detail-content--])')) return active;
					if (!active.matches('[data-nav-base]')) return null;
					var displayedPath = window.openVibelyDisplayedURL ? new URL(window.openVibelyDisplayedURL(), window.location.href).pathname : window.location.pathname;
					return active.getAttribute('data-nav-base') === displayedPath ? active : null;
				}

				function _rememberComposerFocusNavigationTrigger(event) {
					var target = event.detail && (event.detail.target || event.detail.elt);
					// Keep the page navigation trigger through the lazy thread swap.
					if (target && target.id === 'main-content') _composerFocusState.navigationTrigger = _composerFocusNavigationTrigger(event);
				}

				// A delayed focus request from another pane must not change the
				// task selected by Back/Forward or a subsequent user interaction.
				function _composerOwnsSelection(form) {
					var slot = form.closest('[data-task-pane-slot]');
					if (!slot || !window.openVibelyTaskTabs) return true;
					var state = window.openVibelyTaskTabs.snapshot();
					var tab = state.tabs.find(entry => entry.id === state.selected);
					// Sidebar tasks live under the project tab, which has no task list.
					if (tab?.kind === 'project') return window.openVibelyTaskTabs.sidebarTaskID === slot.dataset.taskPaneSlot;
					return (tab?.focused_task_id || tab?.tasks?.[0]?.task_id) === slot.dataset.taskPaneSlot;
				}

				window.openVibelyCancelComposerFocus = _cancelComposerFocus;
				window.openVibelyRequestComposerFocus = function(options) {
					options = options || {};
					var root = options.root || document;
					var form = root.matches && root.matches('form[data-composer-auto-focus="true"]')
						? root
						: root.querySelector && root.querySelector('form[data-composer-auto-focus="true"]');
					if (!form || !_composerFocusVisible(form) || !_composerOwnsSelection(form)) return false;
					var editor = form.querySelector('[name="message"]');
					if (!editor || !_composerFocusVisible(editor)) return false;
					if (!options.force && editor.dataset.composerFocusInitialized === 'true') return false;

					_cancelComposerFocus();
					_composerFocusState.pendingEditor = editor;
					var token = _composerFocusState.token;
					var interaction = _composerFocusState.interaction;
					var trigger = options.trigger || null;
					var row = document.activeElement?.closest('[data-task-list-row]');
					if (row && row.dataset.taskListRow === form.closest('[data-task-pane-slot]')?.dataset.taskPaneSlot) trigger = row;
					_composerFocusState.timer = window.setTimeout(function() {
						_composerFocusState.timer = window.setTimeout(function() {
							_composerFocusState.timer = 0;
							if (token !== _composerFocusState.token || interaction !== _composerFocusState.interaction) return;
							var liveForm = document.getElementById(form.id);
							var liveEditor = liveForm && liveForm.querySelector('[name="message"]');
							if (liveForm !== form || liveEditor !== editor || !_composerFocusVisible(liveEditor)) return;
							_composerFocusState.pendingEditor = null;
							editor.dataset.composerFocusInitialized = 'true';
							if (!_composerOwnsSelection(liveForm) || _composerFocusOverlayActive()) return;
							var active = document.activeElement;
							var allowedTrigger = trigger || _composerFocusState.navigationTrigger;
							// The selected tab can still hold focus when its composer finishes loading.
							if (active?.matches(':is([data-project-tab], [data-workspace-tab])[aria-selected="true"]') && liveForm.closest('#main-content')) allowedTrigger = active;
							_composerFocusState.navigationTrigger = null;
							if (_composerFocusMeaningful(active) && active !== liveEditor && active !== allowedTrigger) return;
							liveEditor.focus({ preventScroll: true });
						}, 0);
					}, 0);
					return true;
				};

				document.addEventListener('pointerdown', _composerFocusInteraction, true);
				document.addEventListener('keydown', _composerFocusInteraction, true);
				document.addEventListener('focusin', function(event) {
					if (event.target && event.target.matches && event.target.matches('ov-editor[data-composer-focus-initialized="true"]')) return;
					// HTMX can restore the breadcrumb's focus after the composer
					// script runs. This is part of the swap, not user interaction.
					var restoredBreadcrumb = event.target && event.target.closest && event.target.closest(':is(#task-detail-content,[id^=task-detail-content--]) [data-breadcrumb-selector-button]');
					var swappingPage = restoredBreadcrumb && restoredBreadcrumb.closest('#main-content.htmx-swapping, #main-content.htmx-settling');
					if (swappingPage && _composerFocusState.pendingEditor) {
						_composerFocusState.navigationTrigger = restoredBreadcrumb;
						return;
					}
					_composerFocusInteraction();
				}, true);
				document.addEventListener('htmx:beforeSwap', _cancelComposerFocusForSwap);
				document.addEventListener('htmx:afterSwap', _rememberComposerFocusNavigationTrigger);
				document.addEventListener('htmx:beforeHistorySave', function() { _cancelComposerFocus(); });
				document.addEventListener('htmx:afterSettle', function(event) {
					var target = event.detail && (event.detail.target || event.detail.elt);
					window.openVibelyRequestComposerFocus({ root: target || document, reason: 'htmx-settle', trigger: _composerFocusNavigationTrigger(event) });
				});
				document.addEventListener('htmx:historyRestore', function(event) {
					_cancelComposerFocus();
					var token = _composerFocusState.token;
					var interaction = _composerFocusState.interaction;
					var target = event.detail && (event.detail.target || event.detail.elt);
					_composerFocusState.historyTimer = window.setTimeout(function() {
						_composerFocusState.historyTimer = 0;
						if (token !== _composerFocusState.token || interaction !== _composerFocusState.interaction) return;
						window.openVibelyRequestComposerFocus({ root: target || document, reason: 'history-restore', force: true });
					}, 0);
				});
				window.addEventListener('pagehide', function() { _cancelComposerFocus(); });
			}

			// Global portal-style custom select implementation.
			// Positioned with getBoundingClientRect() + position:fixed so it always
		// anchors near the trigger button regardless of scroll within overflow:auto
		// containers — fixing the mobile Chrome popup displacement bug.
		// Guard ensures this runs only once even when multiple ChatInputForms exist.
		if (!window._chatCustomSelectPanelReady) {
			window._chatCustomSelectPanelReady = true;
			var _cspanel = document.createElement('ul');
			_cspanel.id = 'chat-custom-select-panel';
			_cspanel.className = 'ov-menu ov-menu-list ov-menu-scroll';
			_cspanel.setAttribute('role', 'listbox');
			_cspanel.style.cssText = 'position:fixed;z-index:9999;display:none;list-style:none;margin:0;' +
				'min-width:160px;max-height:280px;';
			document.body.appendChild(_cspanel);
            // The top-layer menu backdrop can intercept native compositor scrolling
            // even when wheel events reach this panel through its clipped opening.
            _cspanel.addEventListener('wheel', function(event) {
                if (event.ctrlKey || !event.deltaY || _cspanel.scrollHeight <= _cspanel.clientHeight) return;
                var unit = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? _cspanel.clientHeight : 1;
                _cspanel.scrollTop += event.deltaY * unit;
                event.preventDefault();
            }, { passive: false });

			var _csActiveBtn = null;

            var customSelectMenus = new WeakMap();
            function customSelectMenu(btn) {
                var menu = customSelectMenus.get(btn);
                if (!menu) {
                    menu = window.ovMenuController.create({
                        trigger: btn, panels: [_cspanel],
                        isOpen: function() { return _csActiveBtn === btn && _cspanel.style.display !== 'none'; },
                        open: function() { _csShow(btn); }, close: _csHide,
                    });
                    customSelectMenus.set(btn, menu);
                }
                return menu;
            }
            function _csClose() {
                if (window.ovModelPicker) window.ovModelPicker.close(false);
                if (window._composerDestinationPicker) window._composerDestinationPicker.close();
                if (_csActiveBtn) customSelectMenu(_csActiveBtn).close(false);
            }
            function _csOpen(btn) {
                if (btn.classList.contains('chat-model-select') && window.ovModelPicker) window.ovModelPicker.open(btn);
                else if (btn.matches('[data-composer-server], .chat-project-select')) openDestinationPicker(btn);
                else customSelectMenu(btn).open();
            }
            function openDestinationPicker(btn) {
                if (btn.disabled) return;
                var form = btn.form;
                var panel = form && document.getElementById(form.id + '-destination-picker');
                var source = btn.parentElement.querySelector('.chat-custom-select-options');
                if (!panel || !source) return;
                var picker = form._destinationPicker;
                if (!picker) {
                    picker = form._destinationPicker = window.createInspectorPicker(form, panel);
                }
                renderDestinations(btn, picker, panel, source);
                btn.dataset.pickerAlign = 'auto';
                btn.setAttribute('aria-haspopup', 'dialog');
                panel.setAttribute('aria-label', btn.getAttribute('aria-label') || 'Choose destination');
                picker.open(btn);
                window._composerDestinationPicker = picker;
                btn._refreshDestinations = function () {
                    // The project picker can now own this same panel.
                    if (!picker.isOpen() || btn.getAttribute('aria-expanded') !== 'true') return;
                    if (btn.disabled || btn.parentElement.hidden) return picker.close();
                    picker.refresh(() => renderDestinations(btn, picker, panel, source));
                };
            }
            function renderDestinations(btn, picker, panel, source) {
                var options = panel.querySelector('[data-options]');
                options.replaceChildren();
                source.querySelectorAll('li[data-value]').forEach(function(option) {
                    if (option.hidden) return;
                    var item = document.createElement('button');
                    item.type = 'button';
                    item.className = 'ov-menu-option w-full';
                    item.dataset.value = option.dataset.value;
                    item.disabled = option.getAttribute('aria-disabled') === 'true';
                    var label = document.createElement('span');
                    label.className = 'min-w-0 break-words text-left';
                    label.textContent = option.textContent.trim();
                    item.appendChild(label);
                    var icon = option.querySelector('[data-server-icon]');
                    if (icon && icon.querySelector('svg')) {
                        icon = icon.cloneNode(true);
                        icon.classList.add('ml-auto');
                        item.appendChild(icon);
                    }
                    item.addEventListener('click', function() {
                        picker.close();
                        window._setChatCustomSelectValue(btn, option.dataset.value);
                        btn.dispatchEvent(new CustomEvent('chat-select-change', {detail: {value: option.dataset.value}, bubbles: true}));
                    });
                    options.appendChild(item);
                });
                btn.dataset.value = btn.dataset.currentValue || '';
                if (btn.dataset.serverState === 'error') {
                    const retry = document.createElement('button');
                    retry.type = 'button';
                    retry.className = 'ov-menu-option w-full';
                    retry.textContent = 'Could not load servers. Retry';
                    retry.onkeydown = event => { if (event.key === 'Enter') event.stopPropagation(); };
                    retry.onclick = () => {
                        panel.querySelector('input').focus({preventScroll:true});
                        btn._retryServers();
                    };
                    options.append(retry);
                }
            }

			function _csHide() {
				if (_csActiveBtn) {
					_csActiveBtn.setAttribute('aria-expanded', 'false');
					_csActiveBtn = null;
				}
				_cspanel.style.display = 'none';
				_cspanel.innerHTML = '';
			}

			function _csShow(btn) {
				var optList = btn.parentElement && btn.parentElement.querySelector('.chat-custom-select-options');
				if (!optList) return;
				var currentValue = btn.dataset.currentValue || '';
				_cspanel.innerHTML = '';
				var items = optList.querySelectorAll('li[data-value]');
				items.forEach(function(li) {
                    if (li.hidden) return;
					var val = li.dataset.value;
					var label = li.textContent.trim();
					var item = document.createElement('li');
					item.setAttribute('role', 'option');
					item.setAttribute('aria-selected', val === currentValue ? 'true' : 'false');
					item.dataset.value = val;
					item.className = 'ov-menu-option';
					item.setAttribute('data-project-selector-option', '');
					item.style.whiteSpace = 'nowrap';
                    var serverIcon = li.querySelector('[data-server-icon]');
                    if (serverIcon && serverIcon.querySelector('svg')) item.appendChild(serverIcon.cloneNode(true));
					var textSpan = document.createElement('span');
					textSpan.style.cssText = 'flex:1;min-width:0;';
					textSpan.textContent = label;
					item.appendChild(textSpan);
					item.addEventListener('click', function(e) {
						e.preventDefault();
						e.stopPropagation();
						var prevBtn = _csActiveBtn;
						_csClose();
						if (!prevBtn) return;
						window._setChatCustomSelectValue(prevBtn, val);
						prevBtn.dispatchEvent(new CustomEvent('chat-select-change', { detail: { value: val }, bubbles: true }));
					});
					_cspanel.appendChild(item);
				});

				// Position using getBoundingClientRect() — accurate on mobile regardless of
				// scroll position within overflow:auto ancestor containers.
				var rect = btn.getBoundingClientRect();
				var panelEstH = Math.min(280, items.length * 34 + 10);
				var spaceAbove = rect.top;
				var spaceBelow = window.innerHeight - rect.bottom;
				_cspanel.style.display = 'block';
				_cspanel.style.minWidth = Math.max(rect.width, 160) + 'px';
				if (spaceAbove >= panelEstH || spaceAbove > spaceBelow) {
					// Open upward (preferred when composer is at bottom of screen)
					_cspanel.style.top = 'auto';
					_cspanel.style.bottom = (window.innerHeight - rect.top) + 'px';
				} else {
					// Open downward
					_cspanel.style.top = rect.bottom + 'px';
					_cspanel.style.bottom = 'auto';
				}
				_cspanel.style.left = rect.left + 'px';
				// Correct horizontal overflow after paint
				requestAnimationFrame(function() {
					var pr = _cspanel.getBoundingClientRect();
					if (pr.right > window.innerWidth - 4) {
						_cspanel.style.left = Math.max(4, window.innerWidth - pr.width - 4) + 'px';
					}
				});
				_csActiveBtn = btn;
				btn.setAttribute('aria-expanded', 'true');
			}

			window._openChatCustomSelectPanel = _csOpen;
			window._closeChatCustomSelectPanel = _csClose;

			// Reposition on resize so the panel stays near the trigger
			window.addEventListener('resize', function() {
				if (_csActiveBtn) _csShow(_csActiveBtn);
			});
		}

		// Initialize a custom select button: sets initial label from current value and binds click.
		window._initChatCustomSelect = function(btn) {
			var currentValue = btn.dataset.currentValue;
			var optList = btn.parentElement && btn.parentElement.querySelector('.chat-custom-select-options');
			if (!optList) return;
			var matchingLi = null;
			optList.querySelectorAll('li[data-value]').forEach(function(li) {
				if (li.dataset.value === currentValue) matchingLi = li;
			});
			var firstLi = optList.querySelector('li[data-value]');
			var label = matchingLi ? (matchingLi.dataset.pickerDisplayName || matchingLi.dataset.pickerName || matchingLi.textContent.trim()) : (btn.dataset.placeholder || (firstLi ? firstLi.textContent.trim() : ''));
			var labelEl = btn.querySelector('.chat-custom-select-label');
			if (labelEl && !btn.hasAttribute('data-picker-skeleton')) labelEl.textContent = label;
			if (!btn._chatCustomSelectBound) {
				btn._chatCustomSelectBound = true;
				btn.addEventListener('click', function(e) {
					e.preventDefault();
					e.stopPropagation();
					if (btn.classList.contains('chat-model-select') && window.ovModelPicker) window.ovModelPicker.toggle(btn, e);
                    else if (btn.getAttribute('aria-expanded') === 'true') window._closeChatCustomSelectPanel();
                    else window._openChatCustomSelectPanel(btn);
				});
			}
		};

		// Update a custom select button's displayed label and stored value.
		window._setChatCustomSelectValue = function(btn, value) {
			if (!btn) return;
			if (btn._ovModels) {
				const model = btn._ovModels.find(m => m.id === value);
				if (!model) return;
				btn.querySelector('.chat-custom-select-label').textContent = model.displayName;
				btn.dataset.currentValue = value;
				return;
			}
			var optList = btn.parentElement && btn.parentElement.querySelector('.chat-custom-select-options');
			if (!optList) return;
			var matchingLi = null;
			optList.querySelectorAll('li[data-value]').forEach(function(li) {
				if (li.dataset.value === value) matchingLi = li;
			});
			if (!matchingLi) return;
			var label = (matchingLi.dataset.pickerDisplayName || matchingLi.dataset.pickerName || matchingLi.textContent.trim());
			var labelEl = btn.querySelector('.chat-custom-select-label');
			if (labelEl) labelEl.textContent = label;
			btn.dataset.currentValue = value;
		};

		(function initChatComposer(form) {
			window.ovInitChatComposer = initChatComposer;
			// Find our form by walking up from the script tag
			var script = document.currentScript;
			var wrapper = script ? script.previousElementSibling : null;
			form = form || (wrapper ? wrapper.querySelector('form.chat-input-container') : null);
			if (!form || form.tagName !== 'FORM') return;
			// Fragment scripts can run again while the existing composer survives.
			// Bind once per DOM form so one drop cannot start multiple upload queues.
			// Use a property, not an attribute: restored/cloned forms need fresh handlers.
			if (form._chatInputInitialized) return;
			if (form.id === 'chat-form' && window.ovBindChatOpening) form = window.ovBindChatOpening(form);
			form._chatInputInitialized = true;
			var formId = form.id;
			var messageInput = form.querySelector('ov-editor[name="message"]');
            // Polling returns an empty editor. Keep the live DOM, including its
            // selection and undo history, only for the same conversation.
            if (window.Idiomorph && !window._ovEditorMorphBound) {
                window._ovEditorMorphBound = true;
                const callbacks = Idiomorph.defaults.callbacks;
                const before = callbacks.beforeNodeMorphed;
                callbacks.beforeNodeMorphed = (current, incoming) => {
                    if (current.matches?.('ov-editor[name=message]') && current.id === incoming.id &&
                        current.form?.dataset.attachmentStateKey === incoming.closest('form')?.dataset.attachmentStateKey &&
                        current.dataset.mentionProject === incoming.dataset.mentionProject) return false;
                    return before?.(current, incoming);
                };
            }
			if (!window.syncChatComposerHeight) {
				window.syncChatComposerHeight = function(el) {
					if (!el || !el.isConnected) return;
                    if (el.scrollHeight > el.clientHeight && el.selectionEnd === el.value.length) {
                        el.scrollTop = el.scrollHeight;
                    }
				};
			}
			// Pasted text is draft content, kept separate from uploaded files.
			var workspacePrefix = window.openVibelyWorkspacePrefix || '';
            var projectSelect = form.querySelector('[id$="-project-select"]');
            var projectInput = projectSelect ? document.getElementById(projectSelect.getAttribute('data-project-input')) : null;
            const sharedChat = formId === 'shared-chat-form';
            function chatAttachmentKey(project) {
                return project ? 'openvibely-chat-attachments-' + project : '';
            }
            if (sharedChat) form.dataset.attachmentStateKey = chatAttachmentKey(projectInput?.value);
            var pasteScope = form.getAttribute('data-attachment-state-key');
            var pasteKey = pasteScope ? pasteScope + '-pasted-text' : '';
            window._ovPasteDrafts = window._ovPasteDrafts || {};
            function readPastes(key) {
                if (!key) return [];
                if (window._ovPasteDrafts[key]) return window._ovPasteDrafts[key];
                var items;
                try { items = JSON.parse(sessionStorage.getItem(workspacePrefix + key)); } catch (_) {}
                return Array.isArray(items) ? items.filter(item => item && typeof item.text === 'string' && typeof item.id === 'string') : [];
            }
            var pastedTexts = readPastes(pasteKey);
            if (pasteKey) window._ovPasteDrafts[pasteKey] = pastedTexts;
			var pasteCards = form.querySelector('[data-pasted-text-cards]');
			function composerMessage() {
				return [messageInput.value].concat(pastedTexts.map(function(item) { return item.text; })).filter(function(text) { return text !== ''; }).join('\n\n');
			}
			function savePastes() {
				if (!pasteKey) return;
				window._ovPasteDrafts[pasteKey] = pastedTexts;
				try { sessionStorage.setItem(workspacePrefix + pasteKey, JSON.stringify(pastedTexts)); } catch (_) {}
			}
			form._refreshPastedTextDraft = function() {
				if (pasteKey) pastedTexts = window._ovPasteDrafts[pasteKey] || [];
				renderPastes();
				refreshPrimaryActionForInput();
			};
			function refreshPasteComposers() {
				form._refreshPastedTextDraft();
				if (!pasteKey) return;
				document.querySelectorAll('form[data-attachment-state-key]').forEach(function(current) {
					if (current !== form && current.getAttribute('data-attachment-state-key') === pasteScope && current._refreshPastedTextDraft) current._refreshPastedTextDraft();
				});
			}
			function acceptSubmittedPastes(payload) {
				if (!payload || !payload.pastedTextSnapshot) return;
				// A detached sender must reconcile the latest draft, not its old copy.
				var latest = pasteKey ? (window._ovPasteDrafts[pasteKey] || []) : pastedTexts;
				pastedTexts = latest.filter(function(item) {
					return !payload.pastedTextSnapshot.some(function(sent) { return sent.id === item.id && sent.text === item.text; });
				});
				savePastes();
				refreshPasteComposers();
			}
			function renderPastes() {
				pasteCards.replaceChildren();
				pasteCards.hidden = pastedTexts.length === 0;
				pastedTexts.forEach(function(item) {
					var card = document.createElement('div');
					card.className = 'ov-paste-card bg-base-100';
					var icon = document.createElement('button');
					icon.type = 'button';
					icon.className = 'ov-paste-icon';
					icon.setAttribute('aria-label', 'Open pasted text editor');
					icon.innerHTML = '<svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M8 4H5a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2h3M14 4h2a2 2 0 0 1 2 2v2"/><rect x="8" y="2" width="6" height="4" rx="1"/><rect x="11" y="10" width="10" height="12" rx="1"/><path d="M14 14h4m-4 4h4"/></svg>';
					icon.onclick = function() { editPaste(item, icon); };
					var content = document.createElement('div');
					content.className = 'ov-paste-copy';
					var edit = document.createElement('button');
					edit.type = 'button';
					edit.className = 'ov-paste-title';
					edit.setAttribute('aria-label', 'Edit pasted text');
					edit.textContent = item.text.trim().slice(0, 80) || 'Pasted text';
					edit.onclick = function() { editPaste(item, edit); };
					card.onclick = function(event) {
						if (!event.target.closest('button')) editPaste(item, edit);
					};
					var show = document.createElement('button');
					show.type = 'button';
					show.className = 'ov-paste-show btn btn-ghost btn-xs h-6 min-h-0 rounded-md px-2 text-sm font-normal';
					show.textContent = 'Show in composer';
					show.onclick = function() {
						messageInput.value += (messageInput.value ? '\n\n' : '') + item.text;
						pastedTexts = pastedTexts.filter(function(value) { return value.id !== item.id; });
						pastesChanged();
						messageInput.focus();
						messageInput.setSelectionRange(messageInput.value.length, messageInput.value.length);
						messageInput.scrollTop = messageInput.scrollHeight;
					};
					var remove = document.createElement('button');
					remove.type = 'button';
					remove.className = 'btn btn-circle btn-ghost btn-xs ov-modal-close';
					remove.setAttribute('data-tooltip-disabled', '');
					remove.innerHTML = '<svg xmlns="http://www.w3.org/2000/svg" class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" aria-hidden="true"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M6 18L18 6M6 6l12 12"></path></svg>';
					remove.setAttribute('aria-label', 'Remove pasted text');
					remove.onclick = function() {
						pastedTexts = pastedTexts.filter(function(value) { return value.id !== item.id; });
						pastesChanged();
						messageInput.focus();
					};
					content.append(edit, show);
					card.append(icon, content, remove);
					pasteCards.append(card);
				});
			}
			function pastesChanged() {
				savePastes();
				renderPastes();
				messageInput.dispatchEvent(new Event('input', { bubbles: true }));
			}
			function editPaste(item, trigger) {
				var dialog = document.createElement('dialog');
				dialog.className = 'rounded-xl bg-base-100 text-base-content p-6 shadow-xl';
				dialog.style.cssText = 'width:min(800px,92vw);max-height:85vh';
				dialog.setAttribute('aria-label', 'Edit pasted text');
				var heading = document.createElement('h2');
				heading.className = 'font-semibold text-lg mb-3 pr-10';
				heading.textContent = 'Edit pasted text';
				var close = document.createElement('button');
				close.type = 'button';
				close.className = 'btn btn-circle btn-ghost btn-xs ov-modal-close';
				close.setAttribute('aria-label', 'Close pasted text editor');
				close.setAttribute('data-tooltip-disabled', '');
				close.innerHTML = '<svg xmlns="http://www.w3.org/2000/svg" class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2" aria-hidden="true"><path stroke-linecap="round" stroke-linejoin="round" d="M6 18L18 6M6 6l12 12"></path></svg>';
				close.onclick = function() { closePasteEditor(); };
				var editor = document.createElement('textarea');
				editor.className = 'w-full rounded-lg border border-base-content/20 bg-base-100 p-3 font-mono text-sm';
				editor.style.height = '50vh';
				editor.setAttribute('aria-label', 'Pasted text');
				editor.value = item.text;
				var actions = document.createElement('div');
				actions.className = 'flex justify-end gap-2 mt-3';
				function action(label, callback) {
					var button = document.createElement('button');
					button.type = 'button'; button.className = 'btn btn-sm'; button.textContent = label;
					button.onclick = callback; actions.append(button);
				}
				var disposed = false;
				var lifecycle = new AbortController();
				var observer = new MutationObserver(function() {
					if (!form.isConnected || !dialog.isConnected || !dialog.open) closePasteEditor(false);
				});
				function closePasteEditor(restoreFocus) {
					if (disposed) return;
					disposed = true;
					observer.disconnect();
					lifecycle.abort();
					dialog.close(); dialog.remove();
					if (restoreFocus !== false && form.isConnected) {
						if (trigger.isConnected) trigger.focus(); else if (messageInput.isConnected) messageInput.focus();
					}
				}
				action('Cancel', closePasteEditor);
				action('Save', function() {
					if (disposed || !form.isConnected) { closePasteEditor(false); return; }
					if (!pastedTexts.some(function(value) { return value.id === item.id; }) && editor.value) pastedTexts.push({ id: item.id, text: editor.value });
					pastedTexts = pastedTexts.map(function(value) { return value.id === item.id ? { id: item.id, text: editor.value } : value; }).filter(function(value) { return value.text !== ''; });
					pastesChanged(); closePasteEditor();
				});
				dialog.append(heading, close, editor, actions);
				var outsidePress = false;
				function outsideDialog(event) {
					var bounds = dialog.getBoundingClientRect();
					return event.target === dialog && (event.clientX < bounds.left || event.clientX > bounds.right || event.clientY < bounds.top || event.clientY > bounds.bottom);
				}
				dialog.addEventListener('pointerdown', function(event) { outsidePress = event.button === 0 && outsideDialog(event); });
				dialog.addEventListener('click', function(event) {
					if (outsidePress && outsideDialog(event)) closePasteEditor();
					outsidePress = false;
				});
				dialog.addEventListener('cancel', function(event) { event.preventDefault(); closePasteEditor(); });
				dialog.addEventListener('close', function() { closePasteEditor(false); }, { signal: lifecycle.signal });
				window.addEventListener('popstate', function() { closePasteEditor(false); }, { signal: lifecycle.signal });
				window.addEventListener('pagehide', function() { closePasteEditor(false); }, { signal: lifecycle.signal });
				document.body.addEventListener('htmx:beforeCleanupElement', function(event) {
					var element = event.detail && event.detail.elt;
					if (element && (element === form || element.contains(form))) closePasteEditor(false);
				}, { signal: lifecycle.signal });
				document.body.append(dialog);
				observer.observe(document.body, { childList: true, subtree: true });
				observer.observe(dialog, { attributes: true, attributeFilter: ['open'] });
				dialog.showModal(); editor.focus();
			}
			function pastedTextID() {
				var cryptoAPI = window.crypto;
				if (!cryptoAPI) return null;
				if (typeof cryptoAPI.randomUUID === 'function') return cryptoAPI.randomUUID();
				// getRandomValues is also available on plain HTTP origins.
				if (typeof cryptoAPI.getRandomValues !== 'function') return null;
				var bytes = cryptoAPI.getRandomValues(new Uint8Array(16));
				bytes[6] = (bytes[6] & 15) | 64;
				bytes[8] = (bytes[8] & 63) | 128;
				var hex = Array.from(bytes, function(byte) { return byte.toString(16).padStart(2, '0'); }).join('');
				return hex.slice(0, 8) + '-' + hex.slice(8, 12) + '-' + hex.slice(12, 16) + '-' + hex.slice(16, 20) + '-' + hex.slice(20);
			}
			messageInput.addEventListener('paste', function(event) {
				if (!event.clipboardData || messageInput.disabled) return;
				if (event.clipboardData.files.length) return;
				var text = event.clipboardData.getData('text/plain');
				if (text.length < 5000) return;
				var nextPastes;
				try {
					var id = pastedTextID();
					if (!id) return;
					nextPastes = pastedTexts.concat({ id: id, text: text });
				} catch (_) {
					// The editor falls back to plain-text paste.
					return;
				}
				event.preventDefault();
				messageInput.setRangeText('', messageInput.selectionStart, messageInput.selectionEnd);
				pastedTexts = nextPastes;
				pastesChanged();
			});
			renderPastes();
			if (window.openVibelyRequestComposerFocus) {
				var requestInitialComposerFocus = function() {
					var liveForm = document.getElementById(formId);
					if (liveForm === form) window.openVibelyRequestComposerFocus({ root: form, reason: 'fragment-init' });
				};
				if (document.readyState === 'loading') window.addEventListener('load', requestInitialComposerFocus, { once: true });
				else requestInitialComposerFocus();
			}
            // Let the first task paint before fetching the optional interaction code.
            // The thread subscription can deliver its first snapshot in the meantime.
            if (form.previousElementSibling?.matches('ov-task-checklist') && !window.ovTaskChecklist) {
                const source = form.previousElementSibling.dataset.src;
                requestAnimationFrame(() => requestAnimationFrame(() => {
                    if (window.ovTaskChecklist || document.getElementById('ov-checklist-script')) return;
                    const script = document.createElement('script');
                    script.id = 'ov-checklist-script';
                    script.fetchPriority = 'low';
                    script.src = source;
                    script.onerror = () => script.remove();
                    document.head.append(script);
                }));
            }
			var sessionInput = form.querySelector('input[name="attachment_session_id"]');
			var fileInput = form.querySelector('input[type="file"]');
			var preview = form.querySelector('[id$="-attachments-preview"]');
			var listContainer = form.querySelector('[id$="-attachments-list"]');
			var dropOverlay = form.querySelector('[id$="-drop-overlay"]');
			var clearBtn = form.querySelector('[data-clear-func]');
				var agentSelect = form.querySelector('[id$="-agent-select"]');
				var agentInput = agentSelect ? document.getElementById(agentSelect.getAttribute('data-agent-input')) : null;
					var modeSelect = form.querySelector('[id$="-mode-select"]');
					var modeInput = modeSelect ? document.getElementById(modeSelect.getAttribute('data-mode-input')) : null;
						var normalPostEndpoint = form.getAttribute('hx-post') || form.getAttribute('action') || '';
						var steerEndpoint = form.getAttribute('data-steer-endpoint') || '';
						function chatComposerUsesAppleShortcuts() {
							var platform = '';
							if (navigator.userAgentData && navigator.userAgentData.platform) platform = navigator.userAgentData.platform;
							else platform = navigator.platform || navigator.userAgent || '';
							return /Mac|iPhone|iPad|iPod|iOS/i.test(platform);
						}
							var usesAppleShortcuts = chatComposerUsesAppleShortcuts();
							var shortcutModifierHeld = false;
							var steerRequestInFlight = false;
							var steerRequestSignature = '';
							var steerFallbackPending = false;
							var queuedSteerSubmissions = [];
							function shortcutModifierPressed(event) {
							return usesAppleShortcuts ? event.metaKey : event.ctrlKey;
						}
						function shortcutHint() {
							return usesAppleShortcuts
								? '⏎ sends or queues, ⌘+⏎ steers'
								: 'Enter sends or queues, Ctrl+Enter steers';
						}
						window.refreshChatComposerShortcutHint = function(editor) {
							if (!editor) return;
							var access = editor.closest('form')?.dataset.steeringAccess;
							editor.setAttribute('placeholder', access && access !== 'allowed'
								? (usesAppleShortcuts ? '⏎ queues a follow-up' : 'Enter queues a follow-up') : shortcutHint());
						};
						window.refreshChatComposerShortcutHint(messageInput);
								function currentSubmitButton() {
									return form.querySelector('button[type="submit"]');
								}
								function buildPrimaryActionButton(kind, stopEndpoint) {
									var button = document.createElement('button');
									button.className = 'btn btn-primary btn-sm' + (kind === 'stop' ? '' : ' chat-send-button') + ' rounded-full min-h-0 h-8 w-8 p-0 flex-shrink-0';
									if (kind === 'stop') {
										button.type = 'button';
										button.setAttribute('hx-post', stopEndpoint);
										// Stop must remain independent of the composer's send queue.
										button.setAttribute('hx-sync', 'this:drop');
										button.setAttribute('hx-swap', 'none');
										button.title = 'Stop response';
										button.setAttribute('aria-label', 'Stop response');
										button.innerHTML = '<svg data-composer-stop-icon="true" xmlns="http://www.w3.org/2000/svg" class="h-4 w-4" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><rect x="6" y="6" width="12" height="12" rx="2"></rect></svg><svg data-composer-steer-icon="true" xmlns="http://www.w3.org/2000/svg" class="h-4 w-4 hidden" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M2 3l20 9-20 9 5-9-5-9z"></path></svg>';
										return button;
									}
									button.type = 'submit';
									button.disabled = form._composerSendBlocked?.() || checklistUploadPending();
									button.title = 'Send message';
									button.setAttribute('aria-label', 'Send message');
									button.innerHTML = '<svg xmlns="http://www.w3.org/2000/svg" class="h-4 w-4" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M2 3l20 9-20 9 5-9-5-9z"></path></svg>';
									return button;
								}
								function primaryActionStopEndpoint(action) {
									if (!action) return '';
									var endpoint = action.getAttribute('data-composer-stop-endpoint') || '';
									var stopButton = action.querySelector('button[aria-label="Stop response"][hx-post]');
									if (!endpoint && stopButton) endpoint = stopButton.getAttribute('hx-post') || '';
									if (endpoint) action.setAttribute('data-composer-stop-endpoint', endpoint);
									return endpoint;
								}
								function refreshPrimaryActionForInput() {
									var action = document.getElementById(formId + '-primary-action');
									if (!action) return;
									var running = action.getAttribute('data-composer-running') === 'true';
									var hasContent = !!(messageInput && composerMessage().trim() !== '');
									var stopEndpoint = primaryActionStopEndpoint(action);
									var wantStop = running && !hasContent && !!stopEndpoint;
									var wantLabel = wantStop ? 'Stop response' : 'Send message';
									var currentButton = action.querySelector('button');
									if (currentButton && currentButton.getAttribute('aria-label') === wantLabel) {
										if (!wantStop && checklistUploadPending()) currentButton.disabled = true;
										updatePrimaryActionModifierVisual();
										return;
									}
									action.innerHTML = '';
									action.appendChild(buildPrimaryActionButton(wantStop ? 'stop' : 'send', stopEndpoint));
									if (typeof htmx !== 'undefined') htmx.process(action);
									updatePrimaryActionModifierVisual();
								}
									function updatePrimaryActionModifierVisual() {
										var action = document.getElementById(formId + '-primary-action');
										var showSteer = shortcutModifierHeld && action && action.getAttribute('data-composer-running') === 'true';
                                var button = action?.querySelector('button');
                                if (button && form.dataset.steeringAccessEndpoint) {
                                    // The ordinary Send/Queue action remains available without the modifier.
                                    var blocked = shortcutModifierHeld && (showSteer || steeringTurn) && !maySteer(activeTurnID());
                                    if (blocked) {
                                        showSteer = false;
                                        if (!button.disabled) {
                                            button.dataset.steeringDisabled = 'true';
                                            button.disabled = true;
                                        }
                                        setSteeringHint(button, true);
                                    } else if (button.hasAttribute('data-steering-hint')) {
                                        if (button.dataset.steeringDisabled) {
                                            delete button.dataset.steeringDisabled;
                                            button.disabled = button.type === 'submit' && (form._composerSendBlocked?.() || checklistUploadPending());
                                        }
                                        setSteeringHint(button, false);
                                    }
                                }
								var stopIcon = action ? action.querySelector('[data-composer-stop-icon]') : null;
								var steerIcon = action ? action.querySelector('[data-composer-steer-icon]') : null;
								if (stopIcon) stopIcon.classList.toggle('hidden', !!showSteer);
								if (steerIcon) steerIcon.classList.toggle('hidden', !showSteer);
							}
							function consumeShortcutModifierVisual() {
								shortcutModifierHeld = false;
								updatePrimaryActionModifierVisual();
							}
							function isShortcutModifierKey(event) {
								return usesAppleShortcuts ? event.key === 'Meta' : event.key === 'Control';
							}
                            // Dispose global modifier listeners when this composer is replaced.
                            if (form._modifierAbort) form._modifierAbort.abort();
                            var modifierAbort = new AbortController();
                            form._modifierAbort = modifierAbort;
                            var modifierObserver = new MutationObserver(function() {
                                if (!form.isConnected) modifierAbort.abort();
                            });
                            modifierObserver.observe(document.body, {childList: true, subtree: true});
                            modifierAbort.signal.addEventListener('abort', function() { modifierObserver.disconnect(); }, {once: true});
                            document.addEventListener('keydown', function(event) {
                                if (!form.isConnected || !isShortcutModifierKey(event)) return;
                                shortcutModifierHeld = true;
                                updatePrimaryActionModifierVisual();
                            }, {signal: modifierAbort.signal});
                            document.addEventListener('keyup', function(event) {
                                if (!form.isConnected || !isShortcutModifierKey(event)) return;
                                consumeShortcutModifierVisual();
                            }, {signal: modifierAbort.signal});
                            window.addEventListener('blur', consumeShortcutModifierVisual, {signal: modifierAbort.signal});
						// Steering is specific to this actor and this execution. Queue rows may
                        // be mounted independently of the action by live updates or HTMX.
                        var steeringTurn = '';
                        var steeringRevision = 0;
                        var steeringRows = '';
                        var steerableRows = new Set();
                        var steeringAccessURL = form.dataset.steeringAccessEndpoint;
                        var queuedSteerButton = '[data-input-mode="queued"] button[hx-post*="/steer"]';
                        function maySteer(turn) {
                            return !steeringAccessURL || (!!turn && turn === steeringTurn && form.dataset.steeringAccess === 'allowed');
                        }
                        function setSteeringHint(button, denied) {
                            if (denied === button.hasAttribute('data-steering-hint')) return;
                            button.toggleAttribute('data-steering-hint', denied);
                            // The app tooltip ignores explicitly suppressed controls and their descendants.
                            button.closest('[data-input-mode="queued"]')?.toggleAttribute('data-tooltip-disabled', !denied);
                            button.toggleAttribute('data-tooltip-disabled', !denied);
                            if (denied) {
                                button.dataset.tip = form.dataset.steeringDeniedMessage;
                                button.setAttribute('aria-description', button.dataset.tip);
                                button.style.pointerEvents = 'auto';
                            } else {
                                delete button.dataset.tip;
                                button.removeAttribute('aria-description');
                                button.style.removeProperty('pointer-events');
                            }
                        }
                        function queuedSteerAllowed(button, active) {
                            var turn = new URL(button.getAttribute('hx-post'), document.baseURI).searchParams.get('expected_turn_id');
                            return turn === active && maySteer(turn) && steerableRows.has(button.closest('[data-thread-input-id]')?.dataset.threadInputId);
                        }
                        function refreshQueuedSteering() {
                            form.querySelectorAll(queuedSteerButton).forEach(function(button) {
                                var blocked = !queuedSteerAllowed(button, steeringTurn);
                                if (button.disabled !== blocked) button.disabled = blocked;
                                setSteeringHint(button, blocked && !!steeringTurn && form.dataset.steeringAccess !== 'checking');
                            });
                        }
                        function setSteeringAccess(access) {
                            if (access) form.dataset.steeringAccess = access;
                            else delete form.dataset.steeringAccess;
                            refreshQueuedSteering();
                            updatePrimaryActionModifierVisual();
                            window.refreshChatComposerShortcutHint(messageInput);
                        }
                        async function checkSteeringAccess(force) {
                            if (!steeringAccessURL || !form.isConnected) return;
                            var turn = activeTurnID();
                            var rows = Array.from(form.querySelectorAll(queuedSteerButton), function(button) { return button.getAttribute('hx-post'); }).join(' ');
                            if (!force && turn === steeringTurn && rows === steeringRows) {
                                refreshQueuedSteering();
                                return;
                            }
                            var revision = ++steeringRevision;
                            steeringRows = rows;
                            if (turn !== steeringTurn || force) {
                                steeringTurn = turn;
                                steerableRows.clear();
                                setSteeringAccess(turn ? 'checking' : '');
                            } else refreshQueuedSteering();
                            if (!turn) return;
                            var access;
                            try {
                                var response = await fetch(steeringAccessURL, {cache:'no-store', signal:modifierAbort.signal});
                                if (response.ok) access = await response.json();
                            } catch (_) { /* Unavailable owners cannot grant permission. */ }
                            if (revision !== steeringRevision || modifierAbort.signal.aborted || turn !== activeTurnID()) return;
                            steerableRows = new Set(access?.queued_input_ids || []);
                            setSteeringAccess(access?.execution_id === turn && access.allowed === true ? 'allowed' : 'denied');
                            flushDeferredSteer();
                        }
                        function steeringDenied() {
                            deferredSteer = null;
                            queuedSteerSubmissions = [];
                            window.showToast?.(form.dataset.steeringDeniedMessage, 'warning');
                        }
                        if (steeringAccessURL) {
                            var signal = modifierAbort.signal;
                            var recheckAccess = function() { checkSteeringAccess(true); };
                            window.addEventListener('focus', recheckAccess, {signal:signal});
                            window.addEventListener('sse-live-connected', recheckAccess, {signal:signal});
                            var turnObserver = new MutationObserver(function(records) {
                                if (records.some(function(r) { return r.type !== 'childList' || r.target === transcript; })) checkSteeringAccess(false);
                            });
                            var transcript = document.getElementById((form.getAttribute('hx-target') || '').slice(1));
                            if (transcript) turnObserver.observe(transcript, {subtree:true, childList:true, attributes:true, attributeFilter:['data-exec-id','data-exec-status']});
                            turnObserver.observe(form, {subtree:true, attributes:true, attributeFilter:['data-active-turn-id','data-composer-running','disabled','hx-post']});
                            signal.addEventListener('abort', function() { turnObserver.disconnect(); }, {once:true});
                            form.addEventListener('htmx:beforeRequest', function(event) {
                                var button = event.detail?.elt;
                                if (button?.matches(queuedSteerButton) && !queuedSteerAllowed(button, activeTurnID())) {
                                    event.preventDefault();
                                    steeringDenied();
                                }
                            }, true);
                            form.addEventListener('htmx:afterRequest', function(event) {
                                var request = event.detail?.xhr;
                                if (request?.status !== 403 || !(request._chatSubmittedIntent === 'steer' || event.detail.elt?.matches(queuedSteerButton))) return;
                                if (request._chatSubmittedIntent === 'steer') {
                                    ++steeringRevision;
                                    setSteeringAccess('denied');
                                } else recheckAccess();
                                steeringDenied();
                            });
                            checkSteeringAccess(true);
                        }
                        // Each send owns its values while HTMX waits for the form's queue.
						// The picker uses this same capture before awaiting model settings.
						form._captureChatSubmission = function(payload, intent) {
							var fields = new FormData(form);
							var parameters = Object.create(null);
							fields.forEach(function(value, name) {
								if (Object.prototype.hasOwnProperty.call(parameters, name)) {
									parameters[name] = [].concat(parameters[name], value);
								} else parameters[name] = value;
							});
							var snapshot = Object.assign({
								message: composerMessage(),
								composerText: messageInput.value,
								pastedTextSnapshot: pastedTexts.map(function(item) { return { id: item.id, text: item.text }; }),
								attachmentSessionID: sessionInput ? sessionInput.value : '',
								modelID: fields.has('agent_id') ? fields.get('agent_id') : undefined,
								effectiveModelKey: window.ovModelPicker?.modelKey(form.querySelector('.chat-model-select'), fields.get('agent_id')),
								modelPreferencesReady: window.ovModelPicker?.preferencesReady(form.querySelector('.chat-model-select')),
								reasoningEffort: fields.has('reasoning_effort') ? fields.get('reasoning_effort') : undefined,
 serviceTier: fields.has('service_tier') ? fields.get('service_tier') : undefined,
								submitIntent: form.getAttribute('data-submit-intent') || 'normal'
							}, payload || {});
							snapshot.parameters = Object.assign(parameters, snapshot.parameters || {});
							if (intent) snapshot.submitIntent = intent;
							window.ovTaskChecklist?.capture(form, snapshot);
							return snapshot;
						};
						form.addEventListener('submit', function(event) {
							if (event.target !== form) return;
							const pending = event._chatSubmissionPayload || form._chatNextSubmissionPayload;
							if (checklistUploadPending(pending) || !(pending?.message ?? composerMessage()).trim()) {
								event.preventDefault();
								event.stopImmediatePropagation();
								return;
							}
							event._chatSubmissionPayload = form._captureChatSubmission(event._chatSubmissionPayload || form._chatNextSubmissionPayload);
							form._chatNextSubmissionPayload = null;
						}, true);
						form.addEventListener('htmx:configRequest', function(event) {
							if (event.detail.elt !== form) return;
							event.detail.parameters.schedule_timezone = Intl.DateTimeFormat().resolvedOptions().timeZone || '';
							var sourceEvent = event.detail.triggeringEvent;
							var payload = sourceEvent && sourceEvent._chatSubmissionPayload;
							if (!payload) return;
							if (payload.mini && form._composerSendBlocked()) {
								event.preventDefault();
								form._chatSubmissionFailed(payload);
								return;
							}
							var parameters = event.detail.parameters;
							Object.assign(parameters, payload.parameters || {}, {
								message: payload.message,
								attachment_session_id: payload.attachmentSessionID
							});
							if (payload.modelID !== undefined) parameters.agent_id = payload.modelID;
							if (payload.reasoningEffort !== undefined) parameters.reasoning_effort = payload.reasoningEffort;
 if (payload.serviceTier !== undefined) parameters.service_tier = payload.serviceTier;
							if (payload.expectedTurnID !== undefined) parameters.expected_turn_id = payload.expectedTurnID;
							if (payload.managedModelSelection) parameters.model_selection_managed = '1';
						});
						function safeSubmit() {
							var submitBtn = currentSubmitButton();
									if (typeof form.requestSubmit === 'function') {
										form.requestSubmit(submitBtn || undefined);
										return;
									}
							var submitEvent = new Event('submit', { bubbles: true, cancelable: true });
							form.dispatchEvent(submitEvent);
						}
							function destinationBlocked() {
								return switchingConversation || form.dataset.destinationOffline === 'true' || form.dataset.destinationCatalogPending === 'true' || form.dataset.destinationModelsPending === 'true' || form.dataset.destinationAttachmentsPending === 'true';
							}
							form._composerSendBlocked = function() {
								return destinationBlocked() || form.dataset.modelCatalogPending === 'true';
							};
							// Mini sends and already captured submissions own their own context.
							function checklistUploadPending(payload) {
								return !payload?.mini && !payload?.checklistCaptured && !!form.previousElementSibling?.attachmentPending;
							}
							form._checklistUploadPending = checklistUploadPending;
							form._refreshComposerSend = function() {
								var send = currentSubmitButton();
								if (send) send.disabled = form._composerSendBlocked() || checklistUploadPending();
							};
							if (checklistUploadPending()) form._refreshComposerSend();
							function submitComposer(endpoint, intent, payload) {
								if (!endpoint || destinationBlocked() || checklistUploadPending(payload)) {
									if (payload?.fallbackFromSteer) form._chatSubmissionFailed(payload);
									return;
								}
								if (intent === 'steer') {
                                    var turn = activeTurnID();
                                    if (typeof htmx === 'undefined' || !maySteer(turn) || (steeringAccessURL && payload?.expectedTurnID && payload.expectedTurnID !== turn)) {
                                        steeringDenied();
                                        return;
                                    }
                                }
                                var submittedMessage = payload && typeof payload.message === 'string' ? payload.message : composerMessage();
								if (submittedMessage.trim() === '') return;
								if (intent === 'steer' && typeof htmx !== 'undefined') {
									var expectedTurnInput = form.querySelector('input[name="expected_turn_id"]');
									payload = form._captureChatSubmission(payload || {
										message: composerMessage(),
										attachmentSessionID: sessionInput ? sessionInput.value : '',
										expectedTurnID: expectedTurnInput ? expectedTurnInput.value : ''
									}, 'steer');
									var signature = JSON.stringify([payload.steerChecklist || payload.message, payload.attachmentSessionID, payload.expectedTurnID]);
									if (steerRequestInFlight) {
										if (signature === steerRequestSignature || queuedSteerSubmissions.some(function(submission) { return submission.signature === signature; })) return;
										queuedSteerSubmissions.push({signature: signature, payload: payload});
										return;
									}
									steerRequestSignature = signature;
								}
								var visibleSessionBeforePayload = sessionInput ? sessionInput.value : '';
								var restorePayloadValues = !!payload;
								if (restorePayloadValues) {
									if (sessionInput && typeof payload.attachmentSessionID === 'string') sessionInput.value = payload.attachmentSessionID;
								}
								form.setAttribute('data-submit-intent', intent || 'normal');
								form._chatNextSubmissionPayload = payload || null;
								if (intent === 'steer' && typeof htmx !== 'undefined') {
									steerRequestInFlight = true;
									steerFallbackPending = false;
									var steeringEvent = new Event('chat:steer');
									steeringEvent._chatSubmissionPayload = payload;
									var options = {
									source: form,
									event: steeringEvent,
									target: form.closest(':is(#task-thread-view,[data-task-thread-view])')?.querySelector(':is(#pending-thread-inputs,[data-pending-thread-inputs])') || form.querySelector(':is(#pending-thread-inputs,[data-pending-thread-inputs])'),
									swap: form.getAttribute('hx-swap') || 'beforeend'
								};
										if (payload) {
											options.values = {
												message: payload.message,
												attachment_session_id: payload.attachmentSessionID,
												expected_turn_id: payload.expectedTurnID
											};
										}
									try {
										var steerRequest = htmx.ajax('POST', endpoint, options);
										// HTMX resolves queued ajax promises before sending the request.
										// Release steering only on its actual afterRequest event.
										if (steerRequest && typeof steerRequest.catch === 'function') {
											steerRequest.catch(function() {});
										}
									} catch (error) {
										finishSteerRequest();
										throw error;
									} finally {
										if (form._chatNextSubmissionPayload === payload) form._chatNextSubmissionPayload = null;
										if (restorePayloadValues) {
											if (sessionInput) sessionInput.value = visibleSessionBeforePayload;
										}
									}
								return;
							}
							form.setAttribute('hx-post', endpoint);
							try {
								safeSubmit();
							} finally {
								if (restorePayloadValues) {
									if (sessionInput) sessionInput.value = visibleSessionBeforePayload;
								}
							}
							}
							form._submitQuotedMessage = function(payload, onCaptured) {
                                if (!normalPostEndpoint || form._composerSendBlocked()) return false;
                                var snapshot = form._captureChatSubmission(payload, 'normal');
                                // Capture the unsent draft before submitComposer swaps in the popup's session.
                                if (form.dataset.handoffDestination === 'true' && sessionInput?.value) {
                                    snapshot.parameters.draft_attachment_session_id = sessionInput.value;
                                    snapshot.unsentDraft = window.saveChatPendingAttachmentState(form);
                                }
                                onCaptured?.();
                                submitComposer(normalPostEndpoint, 'normal', snapshot);
                                return true;
                            };
                            // A blocked fallback can end before HTMX creates a request,
							// so no afterRequest event will release the steering queue.
							form._chatSubmissionFailed = function(payload) {
                                window.ovTaskChecklist?.complete(payload, false);
								if (!payload || !payload.fallbackFromSteer || !steerFallbackPending) return;
								steerFallbackPending = false;
								finishSteerRequest();
							};
							function finishSteerRequest() {
								if (steerFallbackPending) return;
								steerRequestInFlight = false;
								steerRequestSignature = '';
								if (!queuedSteerSubmissions.length) return;
								var nextSubmission = queuedSteerSubmissions.shift();
								submitComposer(steerEndpoint, 'steer', nextSubmission.payload);
							}
						function composerHasActiveTurn() {
							var action = document.getElementById(formId + '-primary-action');
							return !!action && action.getAttribute('data-composer-running') === 'true';
						}
						function clearExpectedTurnIDWhenIdle() {
							if (composerHasActiveTurn()) return;
							var guard = form.querySelector('input[name="expected_turn_id"]');
							if (guard) guard.remove();
						}
						function activeTurnID() {
							var targetSelector = form.getAttribute('hx-target') || '';
							var target = targetSelector && targetSelector.charAt(0) === '#' ? document.getElementById(targetSelector.slice(1)) : null;
							var pairs = target ? target.querySelectorAll('[data-execution-pair="true"][data-exec-status="running"], [data-execution-pair="true"][data-exec-status="queued"]') : [];
								if (pairs.length) return pairs[pairs.length - 1].getAttribute('data-exec-id') || '';
								var action = document.getElementById(formId + '-primary-action');
								var actionTurnID = action ? action.getAttribute('data-active-turn-id') || '' : '';
								if (actionTurnID) return actionTurnID;
								if (!composerHasActiveTurn()) {
								clearExpectedTurnIDWhenIdle();
								return '';
							}
							var guard = form.querySelector('input[name="expected_turn_id"]');
							return guard ? guard.value : '';
						}
						function setExpectedTurnID(turnID) {
							var guard = form.querySelector('input[name="expected_turn_id"]');
							if (!guard) {
								guard = document.createElement('input');
								guard.type = 'hidden';
								guard.name = 'expected_turn_id';
								form.appendChild(guard);
							}
							guard.value = turnID;
						}
						function deferSteerWhileSendPending() {
							if (checklistUploadPending() || normalRequestInFlight < 1 || !steerEndpoint || !messageInput || !composerMessage().trim()) return false;
							deferredSteer = form._captureChatSubmission(null, 'steer');
							return true;
						}
						function flushDeferredSteer() {
							if (!deferredSteer || normalRequestInFlight > 0) return;
							var turnID = activeTurnID();
							if (!turnID) return;
                            checkSteeringAccess(false);
                            if (form.dataset.steeringAccess === 'checking') return;
							var payload = deferredSteer;
							deferredSteer = null;
							payload.expectedTurnID = turnID;
							setExpectedTurnID(turnID);
							submitComposer(steerEndpoint, 'steer', payload);
						}
									function handleComposerStateMutation(records) {
                                        // Draft edits already update controls through the input event.
                                        if (records.every(record => messageInput.contains(record.target))) return;
										// Polling keeps the form's listeners but resets server-rendered
										// children. Restore the client-owned draft preview in its stable slot.
										if (pasteCards.children.length !== pastedTexts.length || pasteCards.hidden !== (pastedTexts.length === 0)) renderPastes();
										clearExpectedTurnIDWhenIdle();
										refreshPrimaryActionForInput();
                                        checkSteeringAccess(false);
										flushDeferredSteer();
									}
									if (typeof MutationObserver !== 'undefined') {
										new MutationObserver(handleComposerStateMutation).observe(form, { childList: true, subtree: true });
										var changeActivity = form.querySelector('#task-change-activity, [data-task-change-activity]');
										if (changeActivity) {
											var changeActivityObserver = new MutationObserver(function() {
												if (messageInput && messageInput.value && window.syncChatComposerHeight) window.syncChatComposerHeight(messageInput);
											});
											changeActivityObserver.observe(changeActivity, { attributes: true, attributeFilter: ['hidden'] });
											modifierAbort.signal.addEventListener('abort', function() { changeActivityObserver.disconnect(); }, { once: true });
										}
						}
							if (typeof ResizeObserver !== 'undefined' && messageInput) {
								var lastComposerWidth = messageInput.clientWidth;
								var composerResizeObserver = new ResizeObserver(function() {
									if (!messageInput.isConnected) { composerResizeObserver.disconnect(); return; }
									var width = messageInput.clientWidth;
									if (width === lastComposerWidth) return;
									lastComposerWidth = width;
									if (window.syncChatComposerHeight) window.syncChatComposerHeight(messageInput);
								});
								composerResizeObserver.observe(messageInput);
								modifierAbort.signal.addEventListener('abort', function() { composerResizeObserver.disconnect(); }, { once: true });
							}
							window.addEventListener('resize', function() {
								if (window.syncChatComposerHeight) window.syncChatComposerHeight(messageInput);
							}, { signal: modifierAbort.signal });
							clearExpectedTurnIDWhenIdle();
							refreshPrimaryActionForInput();
							if (window.syncChatComposerHeight) window.syncChatComposerHeight(messageInput);

					var messageHistoryStorageKey = form.getAttribute('data-message-history-key') || '';
					var messageHistoryLimit = 50;
				var messageHistoryEntries = [];
				var messageHistoryIndex = -1;
				var messageHistoryDraft = '';
				var normalRequestInFlight = 0;
				var deferredSteer = null;
				var suppressMessageHistoryInputReset = false;

				// Keep submitted history usable when browser storage is unavailable.
				window._chatMessageHistories = window._chatMessageHistories || Object.create(null);

				function renderedMessageHistory() {
					// Stay inside the submitting thread, including when its form is detached.
					// New-task forms have no transcript history to recover.
					var root = form.closest(':is(#task-thread-view,[data-task-thread-view]), #chat-page-root');
					if (!root) return [];
					if (window.materializeVirtualChatRows) window.materializeVirtualChatRows(root, {renderLazy:false});
					var entries = [];
					root.querySelectorAll('.chat-bubble-user-msg .chat-bubble-inner > div:first-child, :is(#pending-thread-inputs,[data-pending-thread-inputs]) [data-pending-input-content]').forEach(function(node) {
						var message = node.hasAttribute('data-pending-input-original') ? node.getAttribute('data-pending-input-original') : (window.ovTaskMentions?.serialize(node.querySelector('[data-quote-instruction]') || node) ?? node.textContent ?? '');
                        if (message.startsWith('> Quoted context\n> ') && message.includes('\n\n')) message = message.slice(message.indexOf('\n\n') + 2);
						if (message.trim() && entries[entries.length - 1] !== message) entries.push(message);
					});
					return entries.slice(-messageHistoryLimit);
				}

                function messageHistoryKey(message) {
                    var text = message.trim();
                    return window.ovTaskMentions?.historyKey?.(messageInput, text) ?? text;
                }

                function mergeMessageHistory(saved, rendered) {
                    // Align matching occurrences, rather than deduplicating by text: a
                    // user can send the same message again later. Both lists are bounded.
                    // Sends are trimmed by the server. Match that representation but
                    // retain the saved text so recall preserves the user's whitespace.
                    var savedKeys = saved.map(messageHistoryKey);
                    var renderedKeys = rendered.map(messageHistoryKey);
                    var lengths = Array.from({length: saved.length + 1}, function() {
                        return Array(rendered.length + 1).fill(0);
                    });
                    for (var i = saved.length - 1; i >= 0; i--) {
                        for (var j = rendered.length - 1; j >= 0; j--) {
                            lengths[i][j] = savedKeys[i] === renderedKeys[j]
                                ? 1 + lengths[i + 1][j + 1]
                                : Math.max(lengths[i + 1][j], lengths[i][j + 1]);
                        }
                    }
                    var entries = [], i = 0, j = 0;
                    while (i < saved.length && j < rendered.length) {
                        if (savedKeys[i] === renderedKeys[j]) {
                            entries.push(saved[i++]); j++;
                        } else if (lengths[i + 1][j] >= lengths[i][j + 1]) {
                            entries.push(saved[i++]);
                        } else {
                            entries.push(rendered[j++]);
                        }
                    }
                    return entries.concat(saved.slice(i), rendered.slice(j)).slice(-messageHistoryLimit);
                }

                function loadMessageHistory() {
                    if (!messageHistoryStorageKey) return [];
                    var entries = window._chatMessageHistories[messageHistoryStorageKey];
                    if (!entries || !entries.length) {
                        entries = [];
                        try {
                            var raw = localStorage.getItem(workspacePrefix + messageHistoryStorageKey);
                            var parsed = raw ? JSON.parse(raw) : [];
                            if (Array.isArray(parsed)) {
                                entries = parsed.filter(function(entry) { return typeof entry === 'string' && entry.trim() !== ''; }).slice(-messageHistoryLimit);
                            }
                        } catch (e) {
                            // The server-rendered thread remains available without storage.
                        }
                    }
                    return mergeMessageHistory(entries, renderedMessageHistory());
                }

				function saveMessageHistory(entries) {
					if (!messageHistoryStorageKey) return;
					try {
						localStorage.setItem(workspacePrefix + messageHistoryStorageKey, JSON.stringify(entries.slice(-messageHistoryLimit)));
						delete window._chatMessageHistories[messageHistoryStorageKey];
					} catch (e) {
						// Prefer this newer session copy over a stale cache when storage is full.
						window._chatMessageHistories[messageHistoryStorageKey] = entries.slice(-messageHistoryLimit);
					}
				}

				function rememberSubmittedMessage(message) {
					var trimmed = (message || '').trim();
					if (!trimmed) return;
					messageHistoryEntries = loadMessageHistory();
					var lastIndex = messageHistoryEntries.length - 1;
					if (lastIndex >= 0 && messageHistoryKey(messageHistoryEntries[lastIndex]) === messageHistoryKey(trimmed)) {
						// The response may already have rendered the server-trimmed copy.
						// Keep one entry, retaining the exact text the user submitted.
						messageHistoryEntries[lastIndex] = message;
					} else {
						messageHistoryEntries.push(message);
					}
					messageHistoryEntries = messageHistoryEntries.slice(-messageHistoryLimit);
					saveMessageHistory(messageHistoryEntries);
				}

				function resetMessageHistoryNavigation() {
					messageHistoryIndex = -1;
					messageHistoryDraft = '';
				}

				function setMessageInputFromHistory(value) {
					if (!messageInput) return;
					messageInput.value = value;
					suppressMessageHistoryInputReset = true;
					messageInput.dispatchEvent(new Event('input', { bubbles: true }));
					suppressMessageHistoryInputReset = false;
					if (typeof messageInput.setSelectionRange === 'function') {
						messageInput.setSelectionRange(0, 0);
					}
				}

				function isAtMessageHistoryBoundary(editor, key) {
					if (!editor) return false;
					var start = typeof editor.selectionStart === 'number' ? editor.selectionStart : 0;
					var end = typeof editor.selectionEnd === 'number' ? editor.selectionEnd : start;
					if (start !== end) return false;
					return key === 'ArrowUp' ? editor.value.slice(0, start).indexOf('\n') === -1 : editor.value.slice(end).indexOf('\n') === -1;
				}

				function handleMessageHistoryKeydown(e) {
					if (!messageInput || !messageHistoryStorageKey) return false;
					if (e.defaultPrevented || e.isComposing || e.altKey || e.metaKey || e.ctrlKey || e.shiftKey) return false;
					if (e.key !== 'ArrowUp' && e.key !== 'ArrowDown' && e.key !== 'Escape') return false;
					if (e.key === 'Escape') {
						if (messageHistoryIndex === -1) return false;
						e.preventDefault();
						setMessageInputFromHistory(messageHistoryDraft);
						resetMessageHistoryNavigation();
						return true;
					}
					if (messageInput.selectionStart !== messageInput.selectionEnd) return false;
					if (messageHistoryIndex === -1 && messageInput.value !== '' && !isAtMessageHistoryBoundary(messageInput, e.key)) return false;
					if (e.key === 'ArrowDown' && messageHistoryIndex === -1) return false;

					messageHistoryEntries = loadMessageHistory();
					if (messageHistoryEntries.length === 0) return false;
					e.preventDefault();

					if (e.key === 'ArrowUp') {
						if (messageHistoryIndex === -1) messageHistoryDraft = messageInput.value;
						if (messageHistoryIndex < messageHistoryEntries.length - 1) messageHistoryIndex++;
						setMessageInputFromHistory(messageHistoryEntries[messageHistoryEntries.length - 1 - messageHistoryIndex]);
						return true;
					}

					if (messageHistoryIndex > 0) {
						messageHistoryIndex--;
						setMessageInputFromHistory(messageHistoryEntries[messageHistoryEntries.length - 1 - messageHistoryIndex]);
					} else {
						setMessageInputFromHistory(messageHistoryDraft);
						resetMessageHistoryNavigation();
					}
					return true;
				}

			var conversationNavigation = projectSelect?.dataset.projectNavigateUrl || "";
            var retargetableDraft = projectSelect && !conversationNavigation;
            // A conversation may outlive its current form. Only keep files in memory
            // while uploading or awaiting an explicit retry. Never key by form ID.
            var attachmentUploadGeneration = 0;
            var attachmentStateKey = form.getAttribute('data-attachment-state-key') || '';
            var uploads = window._conversationUploads ||= new Map();
            var uploadKey = attachmentStateKey;
            // Discard-on-leave forms must not share or retain files across mounts.
            var uploadJobs = uploadKey ? uploads : new Map();
            // Keep keyed uploads across composer swaps, but release them when the pane closes.
            var uploadPane = form.closest('[data-task-pane]');
            if (!uploadKey || uploadPane) {
                document.body.addEventListener('htmx:beforeCleanupElement', function cleanupUpload(event) {
                    var element = event.detail?.elt;
                    if (!element?.contains(form)) return;
                    document.body.removeEventListener('htmx:beforeCleanupElement', cleanupUpload);
                    if (uploadKey && !element.contains(uploadPane)) return;
                    uploadJobs.get(uploadKey)?.controller?.abort();
                    uploadJobs.delete(uploadKey);
                    destinationAttachmentController?.abort();
                });
            }
			window._chatPendingAttachmentStates = window._chatPendingAttachmentStates || {};

			function appendPendingAttachmentRow(targetList, attachment) {
				if (!targetList || !attachment) return;
				targetList.setAttribute('data-image-gallery-group', '');
				var filename = String(attachment.filename || '');
				var size = parseInt(attachment.size || '0', 10) || 0;
				var div = document.createElement('div');
				div.className = 'flex items-center gap-2 text-sm';
				div.setAttribute('data-pending-attachment', 'true');
				div.setAttribute('data-pending-attachment-filename', filename);
				div.setAttribute('data-pending-attachment-size', String(size));
				div.dataset.pendingAttachmentMediaType = attachment.media_type || '';
				div.dataset.pendingAttachmentSession = attachment.session_id || '';
				div.innerHTML = '<svg class="w-4 h-4 text-base-content/70" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15.172 7l-6.586 6.586a2 2 0 102.828 2.828l6.414-6.586a4 4 0 00-5.656-5.656l-6.415 6.585a6 6 0 108.486 8.486L20.5 13"></path></svg>';
				var name = document.createElement('span');
				name.className = 'font-medium';
				name.textContent = filename;
				if ((attachment.media_type || '').startsWith('image/') && attachment.session_id) {
                    var link = document.createElement('a');
                    link.href = '/chat/attachments/pending/' + encodeURIComponent(attachment.session_id) + '/' + encodeURIComponent(filename);
                    link.dataset.imageGalleryItem = '';
                    link.dataset.imageName = filename;
                    link.className = 'flex items-center gap-2 min-w-0';
                    var thumb = document.createElement('img');
                    thumb.src = link.href;
                    thumb.alt = filename;
                    link.appendChild(thumb);
                    link.appendChild(name);
                    div.replaceChildren(link);
                } else {
                    div.appendChild(name);
                }
                var sizeLabel = document.createElement('span');
				sizeLabel.className = 'text-xs opacity-60';
				sizeLabel.textContent = formatBytes(size);
				div.appendChild(sizeLabel);
				targetList.appendChild(div);
			}

				function readPendingAttachmentState(targetForm) {
					if (!targetForm) return null;
					var targetSession = targetForm.querySelector('input[name="attachment_session_id"]');
					var targetList = targetForm.querySelector('[id$="-attachments-list"]');
					var sessionID = targetSession ? (targetSession.value || targetSession.getAttribute('value') || '') : '';
					if (!sessionID) return null;
					var attachments = [];
					if (targetList) {
						targetList.querySelectorAll('[data-pending-attachment="true"]').forEach(function(row) {
							attachments.push({
								filename: row.getAttribute('data-pending-attachment-filename') || '',
								size: parseInt(row.getAttribute('data-pending-attachment-size') || '0', 10) || 0,
								media_type: row.dataset.pendingAttachmentMediaType || '',
								session_id: row.dataset.pendingAttachmentSession || ''
							});
						});
					}
					return { sessionID: sessionID, attachments: attachments, projectID: targetForm.dataset.attachmentProject || '' };
				}

				function storeAttachments(key, state) {
                    if (!key) return;
                    window._chatPendingAttachmentStates[key] = state;
                    try { sessionStorage.setItem(workspacePrefix + key, JSON.stringify(state)); } catch (_) {}
                }
                window.saveChatPendingAttachmentState = function(formOrID) {
					var targetForm = typeof formOrID === 'string' ? document.getElementById(formOrID) : formOrID;
					if (!targetForm) return null;
					var key = targetForm.getAttribute('data-attachment-state-key') || '';
					if (!key) return null;
					var state = readPendingAttachmentState(targetForm);
					if (!state) return null;
					var targetSession = targetForm.querySelector('input[name="attachment_session_id"]');
					if (targetSession) targetSession.setAttribute('value', state.sessionID);
					storeAttachments(key, state);
					return state;
				};

                function savedAttachments(key) {
                    if (!key) return null;
                    if (window._chatPendingAttachmentStates[key]) return window._chatPendingAttachmentStates[key];
                    try { return JSON.parse(sessionStorage.getItem(workspacePrefix + key)); } catch (_) { return null; }
                }
                function forgetAttachments(key) {
                    delete window._chatPendingAttachmentStates[key];
                    try { sessionStorage.removeItem(workspacePrefix + key); } catch (_) {}
                }
				window.restoreChatPendingAttachmentState = function(formOrID) {
					var targetForm = typeof formOrID === 'string' ? document.getElementById(formOrID) : formOrID;
					if (!targetForm) return false;
					var key = targetForm.getAttribute('data-attachment-state-key') || '';
					if (!key) return false;
					if (uploads.has(key) && targetForm._renderConversationUpload) {
                        targetForm._renderConversationUpload(uploads.get(key));
                        return true;
                    }
                    var state = savedAttachments(key);
                    if (!state || !state.sessionID) return false;
					var targetSession = targetForm.querySelector('input[name="attachment_session_id"]');
					var targetPreview = targetForm.querySelector('[id$="-attachments-preview"]');
					var targetList = targetForm.querySelector('[id$="-attachments-list"]');
					if (!targetSession || !targetList) return false;
					targetForm.dataset.attachmentProject = state.projectID || '';
					targetSession.value = state.sessionID;
					targetSession.setAttribute('value', state.sessionID);
					targetList.innerHTML = '';
					(state.attachments || []).forEach(function(attachment) { appendPendingAttachmentRow(targetList, attachment); });
					if (targetPreview) targetPreview.classList.toggle('hidden', (state.attachments || []).length === 0);
					window._chatPendingAttachmentStates[key] = state;
					return true;
				};

				// Retained Chat forms can share an ID. Clear only this composer's session.
				function resetAttachments() {
					attachmentUploadGeneration++;
                    uploadJobs.get(uploadKey)?.controller?.abort();
                    uploadJobs.delete(uploadKey);
                    if (destinationAttachmentController) destinationAttachmentController.abort();
                    destinationAttachments = [];
                    pendingChatMove = null;
                    attachmentRetry.hidden = true;
                    setAttachmentsPending(false);
					if (preview) preview.classList.add('hidden');
					if (listContainer) listContainer.innerHTML = '';
					if (sessionInput) {
						sessionInput.value = '';
						sessionInput.setAttribute('value', '');
					}
					if (fileInput) fileInput.value = '';
                    delete form.dataset.attachmentProject;
                }
                function clearAttachments() {
                    const move = pendingChatMove;
                    resetAttachments();
                    if (attachmentStateKey) forgetAttachments(attachmentStateKey);
                    // Without files the selected server can take ownership immediately.
                    if (move) move.commit();
                }
                // New Task also resets attachments from outside the composer.
				if (form.dataset.clearFuncName) window[form.dataset.clearFuncName] = clearAttachments;
				var restoredAttachments = window.restoreChatPendingAttachmentState(form);
                function newUploadID() {
                    return Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('');
                }
                var destinationAttachmentController = null;
                var destinationUploadID;
                var pendingChatMove = null;
                var committingMove = false;
                function attachmentRows() {
                    return Array.from(listContainer?.querySelectorAll('[data-pending-attachment]') || [], row => ({
                        filename: row.dataset.pendingAttachmentFilename, size: Number(row.dataset.pendingAttachmentSize),
                        media_type: row.dataset.pendingAttachmentMediaType, session_id: row.dataset.pendingAttachmentSession || sessionInput.value
                    }));
                }
                var destinationAttachments = attachmentRows();
                // History snapshots may contain an inert copy of the old retry button.
                preview?.querySelector('[data-attachment-retry]')?.remove();
                var attachmentRetry = document.createElement('button');
                attachmentRetry.dataset.attachmentRetry = '';
                attachmentRetry.type = 'button';
                attachmentRetry.className = 'btn btn-ghost btn-xs';
                attachmentRetry.hidden = true;
                attachmentRetry.textContent = 'Attachments unavailable — Retry';
                attachmentRetry.addEventListener('click', function() {
                    var job = uploadJobs.get(uploadKey);
                    if (job) uploadFiles(job);
                    else transferDestinationAttachments(true, pendingChatMove?.failed ? pendingChatMove : null);
                });
                if (preview) preview.appendChild(attachmentRetry);
                function setAttachmentsPending(pending) {
                    form.dataset.destinationAttachmentsPending = String(pending);
                    var label = preview?.querySelector('[data-attachment-label]');
                    if (label) label.textContent = pending && attachmentRetry.hidden ? 'Uploading…' : 'Attached Files';
                    form._refreshComposerSend();
                }
                form._renderConversationUpload = function(job) {
                    sessionInput.value = job.files.length ? '' : job.sessionID;
                    sessionInput.setAttribute('value', sessionInput.value);
                    form.dataset.attachmentProject = job.projectID;
                    listContainer.replaceChildren();
                    job.attachments.forEach(function(att) { appendPendingAttachmentRow(listContainer, att); });
                    job.files.forEach(function(file) {
                        appendPendingAttachmentRow(listContainer, {filename:file.name, size:file.size, media_type:file.type});
                    });
                    preview.classList.remove('hidden');
                    attachmentRetry.hidden = !job.failed;
                    setAttachmentsPending(job.files.length > 0);
                };
                if (uploadJobs.has(uploadKey)) {
                    form._renderConversationUpload(uploadJobs.get(uploadKey));
                } else if (sharedChat && !restoredAttachments && (sessionInput.value || destinationAttachments.length)) {
                    // History can still contain a file removed on a later visit.
                    resetAttachments();
                } else if (form.dataset.destinationAttachmentsPending === 'true' && (!retargetableDraft || sharedChat)) {
                    // History can retain upload rows without the File objects needed to retry.
                    setAttachmentsPending(false);
                    if (!sessionInput.value) {
                        destinationAttachments = [];
                        listContainer.replaceChildren();
                        preview.classList.add('hidden');
                    }
                }
                // Settings and live updates can replace the primary button independently.
                form.addEventListener('htmx:afterSwap', function() {
                    if (form.dataset.destinationAttachmentsPending === 'true') setAttachmentsPending(true);
                });
                // This guard also covers task drafts that do not use Chat model preferences.
                form.addEventListener('submit', function(event) {
                    if (form.dataset.destinationAttachmentsPending === 'true') {
                        event.preventDefault(); event.stopImmediatePropagation();
                    } else if (pendingChatMove) {
                        event.preventDefault(); event.stopImmediatePropagation();
                        if (form._composerSendBlocked() || !pendingChatMove.ready()) return;
                        const message = composerMessage();
                        transferDestinationAttachments(false, pendingChatMove).then(transferred => {
                            // Avoid sending edits made while the upload was in flight.
                            if (transferred && form.getClientRects().length && composerMessage() === message && !form._composerSendBlocked()) safeSubmit();
                        });
                    }
                }, true);
                // Mini submissions own a separate upload session and start with zero files.
                form._validateConversationFiles = function(files, existingCount, output) {
                    function reject(message) {
                        if (output) output.textContent = message;
                        else if (window.showToast) window.showToast(message, 'error');
                        else alert(message);
                        return false;
                    }
                    if (existingCount + files.length > 3) return reject('Maximum 3 files allowed');
                    for (var file of files) {
                        var limit = 25 * 1024 * 1024;
                        if (/\.(png|jpe?g|gif|webp)$/i.test(file.name)) limit = 10 * 1024 * 1024;
                        else if (/\.(mp4|m4v|mov|webm|ogv)$/i.test(file.name)) limit = 200 * 1024 * 1024;
                        else if (file.type.startsWith('text/') || /\.(txt|md|csv|json|log|yaml|yml|xml)$/i.test(file.name)) limit = 256 * 1024;
                        if (file.size > limit) {
                            var label = limit < 1024 * 1024 ? '256 KiB' : (limit / (1024 * 1024)) + ' MiB';
                            return reject('File "' + file.name + '" exceeds the ' + label + ' upload limit');
                        }
                    }
                    return true;
                };
                form._validateChecklistSelection = function(count) {
                    var job = uploadJobs.get(uploadKey);
                    var existing = retargetableDraft ? destinationAttachments.length :
                        job ? job.attachments.length + job.files.length : (readPendingAttachmentState(form)?.attachments.length || 0);
                    return form._validateConversationFiles([], existing + count);
                };
                function validateDraftFiles(files, existingCount) {
                    var selectedFiles = form.previousElementSibling?.selectedFileCount || 0;
                    return form._validateConversationFiles(files, existingCount + selectedFiles);
                }
                function addDestinationAttachments(files) {
                    if (pendingChatMove && form.dataset.destinationAttachmentsPending === 'true') {
                        window.showToast?.('Finish or clear the attachment transfer before adding files.', 'warning');
                        return;
                    }
                    if (!validateDraftFiles(files, destinationAttachments.length)) return;
                    files.forEach(function(file) {
                        var attachment = {filename: file.name, size: file.size, media_type: file.type, file: file};
                        destinationAttachments.push(attachment);
                        appendPendingAttachmentRow(listContainer, attachment);
                    });
                    if (preview) preview.classList.remove('hidden');
                    transferDestinationAttachments();
                }
                async function transferDestinationAttachments(retry, move) {
                    if (!destinationAttachments.length) return;
                    var generation = ++attachmentUploadGeneration;
                    if (destinationAttachmentController) destinationAttachmentController.abort();
                    var controller = destinationAttachmentController = new AbortController();
                    if (!retry) destinationUploadID = newUploadID();
                    var entries = destinationAttachments.slice();
                    var destination = move?.project || projectInput.value;
                    const sourceProject = form.dataset.attachmentProject;
                    const sourceKey = sharedChat && chatAttachmentKey(sourceProject);
                    const sourceSession = sessionInput.value || entries[0]?.session_id || (move && savedAttachments(sourceKey)?.sessionID);
                    attachmentRetry.hidden = true;
                    setAttachmentsPending(true);
                    // Never submit the previous server's session, even while a transfer fails.
                    sessionInput.value = '';
                    sessionInput.setAttribute('value', '');
                    if (!destination) { openProjectPicker(); return; }
                    try {
                        var files = await Promise.all(entries.map(async function(entry) {
                            if (entry.file) return entry.file;
                            var source = '/chat/attachments/pending/' + encodeURIComponent(entry.session_id) + '/' + encodeURIComponent(entry.filename);
                            var response = await fetch(source, {signal: controller.signal});
                            if (!response.ok) throw new Error('Could not retrieve attachment');
                            entry.file = new File([await response.blob()], entry.filename, {type: entry.media_type});
                            return entry.file;
                        }));
                        if (generation !== attachmentUploadGeneration) return;
                        var body = new FormData();
                        body.append('upload_id', destinationUploadID);
                        files.forEach(function(file) { body.append('files', file); });
                        var response = await fetch('/chat/attachments?project_id=' + encodeURIComponent(destination), {method: 'POST', body: body, signal: controller.signal});
                        if (!response.ok) throw new Error('Could not upload attachments');
                        var result = await response.json();
                        if (generation !== attachmentUploadGeneration || !form.isConnected) return;
                        if (move) {
                            if (!result.session_id || result.attachments?.length !== entries.length || !move.ready()) {
                                throw new Error('Attachment move could not be confirmed');
                            }
                            pendingChatMove = null;
                            uploadedForProject = destination;
                            move.commit();
                        }
                        destinationAttachments = result.attachments.map(function(attachment, index) {
                            attachment.file = files[index];
                            return attachment;
                        });
                        sessionInput.value = result.session_id;
                        form.dataset.attachmentProject = destination;
                        listContainer.innerHTML = '';
                        destinationAttachments.forEach(function(attachment) { appendPendingAttachmentRow(listContainer, attachment); });
                        window.saveChatPendingAttachmentState(form);
                        if (sourceKey && sourceKey !== attachmentStateKey && sourceSession &&
                            savedAttachments(sourceKey)?.sessionID === sourceSession) {
                            forgetAttachments(sourceKey);
                        }
                        if (move) window.rememberChatHandoff?.(form, sourceProject, destination, result.session_id);
                        setAttachmentsPending(false);
                        return true;
                    } catch (error) {
                        if (generation !== attachmentUploadGeneration || !form.isConnected) return;
                        if (move) {
                            move.failed = true;
                            window.rememberChatHandoff?.(form, sourceProject, sourceProject, sourceSession);
                        }
                        attachmentRetry.textContent = move ? 'Attachment transfer failed — Retry' : 'Attachments unavailable — Retry';
                        attachmentRetry.hidden = false;
                        setAttachmentsPending(true);
                    }
                }

				if (!window._chatPendingAttachmentHistoryBound) {
					window._chatPendingAttachmentHistoryBound = true;
					document.body.addEventListener('htmx:beforeHistorySave', function() {
						document.querySelectorAll('form[data-attachment-state-key]').forEach(function(historyForm) {
							if (window.saveChatPendingAttachmentState) window.saveChatPendingAttachmentState(historyForm);
						});
					});
					document.body.addEventListener('htmx:historyRestore', function() {
						setTimeout(function() {
							document.querySelectorAll('form[data-attachment-state-key]').forEach(function(restoredForm) {
								if (window.restoreChatPendingAttachmentState) window.restoreChatPendingAttachmentState(restoredForm);
							});
						}, 0);
					});
				}
			// Wire up the Clear All button
			if (clearBtn) {
				clearBtn.addEventListener('click', clearAttachments);
			}

						// Keyboard submission and message history navigation
						if (messageInput) {
						messageInput.addEventListener('keydown', function(e) {
							if (e.target !== messageInput || handleMessageHistoryKeydown(e)) return;
							if (e.isComposing || e.keyCode === 229) return;
							if (e.key === 'Enter' && !e.shiftKey) {
								e.preventDefault();
								if (shortcutModifierPressed(e)) {
									consumeShortcutModifierVisual();
									var turnID = activeTurnID();
									if (steerEndpoint && turnID) {
										setExpectedTurnID(turnID);
										submitComposer(steerEndpoint, 'steer');
										return;
									}
									if (deferSteerWhileSendPending()) return;
                                    if (steeringAccessURL && composerHasActiveTurn()) return steeringDenied();
								}
								submitComposer(normalPostEndpoint, 'normal');
							}
							});
								messageInput.addEventListener('input', function() {
									refreshPrimaryActionForInput();
									if (window.syncChatComposerHeight) window.syncChatComposerHeight(messageInput);
									if (!suppressMessageHistoryInputReset) resetMessageHistoryNavigation();
								});
							}

					// Normalize primary-action clicks to the shared submit paths, even after
					// the button is replaced out-of-band between Send and Stop. A platform
					// modifier on the primary control requests guarded steering whenever the
					// transcript already has an active turn, even if the action swap still shows Send;
					// an unavailable/stale steering request leaves the draft untouched.
					form.addEventListener('click', function(e) {
						var primaryAction = e.target && e.target.closest ? e.target.closest('[id="' + formId + '-primary-action"] button') : null;
						if (!primaryAction || !form.contains(primaryAction)) return;
						var isStopAction = primaryAction.getAttribute('aria-label') === 'Stop response';
						if (shortcutModifierPressed(e)) {
							consumeShortcutModifierVisual();
							var turnID = activeTurnID();
							if (steerEndpoint && turnID) {
								e.preventDefault();
								e.stopImmediatePropagation();
								setExpectedTurnID(turnID);
								submitComposer(steerEndpoint, 'steer');
								return;
							}
							if (deferSteerWhileSendPending()) {
								e.preventDefault();
								e.stopImmediatePropagation();
								return;
							}
							if (isStopAction || (steeringAccessURL && composerHasActiveTurn())) {
                                if (steeringAccessURL) steeringDenied();
								e.preventDefault();
								e.stopImmediatePropagation();
								return;
							}
						}
						if (isStopAction) return;
						if (primaryAction.type !== 'submit') return;
						e.preventDefault();
						e.stopImmediatePropagation();
						submitComposer(normalPostEndpoint, 'normal');
					}, true);
			// The shared picker loads and saves model preferences through the API.
			var projectIdInput = form.querySelector('input[name="_project_id"]');
			var projectId = projectIdInput ? projectIdInput.value : '';
			var modeStorageKey = projectId ? 'chat-mode-' + projectId : '';

			if (agentSelect && agentInput) {
				const serverSwitch = form.querySelector('[data-task-server-switch]');
				// A pending return to the task's own server supersedes the saved transfer.
				// Clear its placeholder before initialization so the normal catalog can load.
				if (serverSwitch?.dataset.preferredServer && form.elements.server_id?.value === serverSwitch.dataset.currentServer && agentSelect.hasAttribute('data-picker-skeleton')) {
					window.ovModelPicker?.endTaskLoading(agentSelect);
				}
				if (window._initChatCustomSelect) window._initChatCustomSelect(agentSelect);
				if (window.ovModelPicker) window.ovModelPicker.init(agentSelect);
				serverSwitch?._restoreServerModels?.();
				agentSelect.addEventListener('chat-select-change', function(e) {
					agentInput.value = e.detail.value;
					if (window.ovModelPicker) window.ovModelPicker.changed(agentSelect, true);
				});
			}

			// Chat mode selector -> hidden input sync + localStorage persistence
			if (modeSelect && modeInput) {
				var modeOptList = modeSelect.parentElement ? modeSelect.parentElement.querySelector('.chat-custom-select-options') : null;
				// Initialize the custom select UI (set label from current value, bind click handler)
				if (window._initChatCustomSelect) window._initChatCustomSelect(modeSelect);
				function reevaluatePlanPrompt() {
					setTimeout(function() {
						if (window.evaluatePlanCompletionPrompt) window.evaluatePlanCompletionPrompt();
					}, 0);
				}
				// Mark selector as not hydrated until default + persisted restore is applied.
				modeSelect.dataset.hydrated = 'false';
				// Ensure UI reflects current hidden default first
				if (modeInput.value) {
					if (window._setChatCustomSelectValue) window._setChatCustomSelectValue(modeSelect, modeInput.value);
				}

				// Restore persisted selection
				if (modeStorageKey) {
					var savedMode = localStorage.getItem(modeStorageKey);
					if (savedMode) {
						var modeExists = false;
						if (modeOptList) {
							modeOptList.querySelectorAll('li[data-value]').forEach(function(li) {
								if (li.dataset.value === savedMode) modeExists = true;
							});
						}
						if (modeExists) {
							if (window._setChatCustomSelectValue) window._setChatCustomSelectValue(modeSelect, savedMode);
							modeInput.value = savedMode;
							reevaluatePlanPrompt();
						} else {
							localStorage.removeItem(modeStorageKey);
						}
					}
				}
				modeSelect.dataset.hydrated = 'true';

					modeSelect.addEventListener('chat-select-change', function(e) {
						modeInput.value = e.detail.value;
						if (modeStorageKey) {
							localStorage.setItem(modeStorageKey, e.detail.value);
						}
						modeSelect.dataset.hydrated = 'true';
						reevaluatePlanPrompt();
					});
				}

			// Aggregate workspaces send to one chosen project; Send opens the picker until then.
			var serverSelect = form.querySelector('[data-composer-server]');
            if (serverSelect && form.querySelector('[data-task-server-switch]')) window._initChatCustomSelect(serverSelect);
            var newTask = projectInput?.id === 'new-task-project';
            var preferredServer = newTask ? projectSelect.dataset.preferredServer : '';
            var selectedServer = '';
            var recoveringDestination = false;
            var projectSendPending = false;
			var switchingConversation = false;
			function chosenProject() { return pendingChatMove?.project || projectInput?.value || ''; }
			function openProjectPicker() {
				if (window._closeChatCustomSelectPanel) window._closeChatCustomSelectPanel();
				if (window._openChatCustomSelectPanel) window._openChatCustomSelectPanel(serverSelect && !selectedServer ? serverSelect : projectSelect);
			}
			if (projectSelect && projectInput) {
				if (window._initChatCustomSelect) window._initChatCustomSelect(projectSelect);
                if (preferredServer && serverSelect?.parentElement.querySelector('li[data-value="' + CSS.escape(preferredServer) + '"]')) selectedServer = preferredServer;
                var setupServers = [];
                var setupID = form.dataset.projectSetup;
                var setupEnabled = setupID && setupID !== '__all_projects__';
                function addMissingDestinations() {
                    if (!setupEnabled) return;
                    var projects = projectSelect.parentElement.querySelector('.chat-custom-select-options');
                    var serverOptions = serverSelect?.parentElement.querySelector('.chat-custom-select-options');
                    for (var server of setupServers) {
                        if (serverOptions && !Array.from(serverOptions.children).some(item => item.dataset.value === server.id)) {
                            var item = document.createElement('li'); item.dataset.value = server.id; item.textContent = server.name; serverOptions.appendChild(item);
                        }
                        if (!Array.from(projects.children).some(item => item.dataset.destinationServer === server.id)) {
                            var item = document.createElement('li');
                            item.dataset.value = 'r-' + server.id + '-__all_projects__';
                            item.dataset.destinationServer = server.id; item.dataset.remote = 'true'; item.dataset.needsProject = 'true';
                            item.textContent = server.name; projects.appendChild(item);
                        }
                    }
                }
                function missingDestination() {
                    return Array.from(projectSelect.parentElement.querySelectorAll('li[data-value]')).find(item => item.dataset.value === projectInput.value && item.dataset.needsProject === 'true');
                }
				var syncProjectLabel = function() {
                    addMissingDestinations();
                    if (setupEnabled && !serverSelect) projectSelect.parentElement.hidden = projectSelect.parentElement.querySelectorAll('li[data-value]').length < 2;
                    if (serverSelect) {
                        var options = Array.from(projectSelect.parentElement.querySelectorAll('li[data-value]'));
                        var selected = options.find(function(option) { return option.dataset.value === projectInput.value; });
                        if (selected) selectedServer = selected.dataset.destinationServer;
                        var servers = Array.from(serverSelect.parentElement.querySelectorAll('li[data-value]'));
                        if (selectedServer && !servers.some(function(server) { return server.dataset.value === selectedServer; })) {
                            selectedServer = '';
                            recoveringDestination = true;
                            projectSendPending = false;
                        }
                        if (!selectedServer) {
                            if (!recoveringDestination && projectSelect.dataset.localEnabled !== 'false') selectedServer = 'local';
                            else if (servers.length === 1) selectedServer = servers[0].dataset.value;
                        }
                        // A sole server is selected automatically; only projects still
                        // require a choice in All projects. Recheck after catalog changes.
                        serverSelect.parentElement.hidden = servers.length === 1 && !!selectedServer;
                        options.forEach(function(option) { option.hidden = option.dataset.destinationServer !== selectedServer; });
                        projectSelect.parentElement.hidden = !selectedServer;
                        if (selectedServer) window._setChatCustomSelectValue(serverSelect, selectedServer);
                        else {
                            serverSelect.dataset.currentValue = '';
                            serverSelect.querySelector('.chat-custom-select-label').textContent = serverSelect.dataset.placeholder;
                        }
                    }
					if (chosenProject()) window._setChatCustomSelectValue(projectSelect, chosenProject());
					else {
						projectSelect.dataset.currentValue = '';
						projectSelect.querySelector('.chat-custom-select-label').textContent = projectSelect.dataset.placeholder;
					}
				};
                if (serverSelect) {
                    window._initChatCustomSelect(serverSelect);
                    serverSelect.addEventListener('chat-select-change', function(event) {
                        selectedServer = event.detail.value;
                        if (newTask) window.saveTaskServer?.('', selectedServer);
                        recoveringDestination = false;
                        var current = projectSelect.parentElement.querySelector('li[data-value="' + CSS.escape(projectInput.value) + '"]');
                        if (!current || current.dataset.destinationServer !== selectedServer) {
                            var candidates = Array.from(projectSelect.parentElement.querySelectorAll('li[data-value]')).filter(item => item.dataset.destinationServer === selectedServer);
                            projectInput.value = setupEnabled && candidates.length === 1 ? candidates[0].dataset.value : '';
                            projectInput.dispatchEvent(new Event('change', {bubbles:true}));
                        }
                        syncProjectLabel();
                        // Selecting a server finishes this interaction. Let the user
                        // open Project explicitly, and require a fresh Send afterward.
                        projectSendPending = false;
                    });
                }
                syncProjectLabel();
                form.dataset.destinationOffline = String(destinationUnavailable());
                setCatalogPending(false);
                var modelRequest = 0;
                var retryModels = document.createElement('button');
                retryModels.type = 'button';
                retryModels.className = 'btn btn-ghost btn-xs';
                retryModels.textContent = 'Models unavailable — Retry';
                retryModels.hidden = true;
                retryModels.addEventListener('click', refreshProjectModels);
                projectSelect.parentElement.appendChild(retryModels);
                function setDestinationPending(pending) {
                    form.dataset.destinationModelsPending = String(pending);
                    form._refreshComposerSend();
                }
                async function refreshProjectModels() {
                    var token = ++modelRequest;
                    setDestinationPending(true);
                    retryModels.hidden = true;
                    var picker = form.querySelector('[id$="-agent-select"]');
                    var input = form.querySelector('[name="agent_id"]');
                    if (!picker || !input) return;
                    window.ovModelPicker?.close();
                    window.ovModelPicker?.destinationLoading(picker);
                    input.value = 'default';
                    var options = picker.parentElement.querySelector('.chat-custom-select-options');
                    options.innerHTML = '<li data-value="default">Default</li>';
                    form.querySelectorAll('[name="reasoning_effort"], [name="service_tier"]').forEach(function(field) { field.value = ''; });
                    window.ovModelPicker.pendingTaskModel(picker);
                    try {
                        var response = await fetch('/tasks/new?model_options=1&project_id=' + encodeURIComponent(chosenProject()));
                        if (!response.ok) throw new Error('Models unavailable');
                        var html = await response.text();
                        if (token !== modelRequest || !form.isConnected) return;
                        options.innerHTML = html;
                        window._setChatCustomSelectValue?.(picker, 'default');
                        await window.ovModelPicker.restore(picker);
                        if (token !== modelRequest || !form.isConnected) return;
                        if (picker._ovModelState.error) throw new Error(picker._ovModelState.error);
                        window.ovModelPicker.endTaskLoading(picker);
                        setDestinationPending(false);
                    } catch (_) {
                        if (token === modelRequest && form.isConnected) {
                            window.ovModelPicker.endTaskLoading(picker, true);
                            picker.querySelector('.chat-custom-select-label').textContent = 'Models unavailable';
                            retryModels.hidden = false;
                        }
                    }
                }
                function chatDraftAt(project) {
                    const key = chatAttachmentKey(project);
                    const text = window.ovThreadDrafts.read(window.ovThreadDrafts.chat(project));
                    const pastes = readPastes(key + '-pasted-text');
                    if (text || pastes.length || savedAttachments(key)?.sessionID || uploads.has(key)) return {text, pastes};
                }
                // Empty and established Chat share one attachment key per project copy.
                // Bind before the draft listener decides whether to open a conversation.
                if (sharedChat) projectInput.addEventListener('change', function() {
                    const project = projectInput.value;
                    const key = chatAttachmentKey(project);
                    if (!key || key === attachmentStateKey) return;
                    const oldPasteKey = pasteKey;
                    const independent = chatDraftAt(project);
                    // Reset only the outgoing view, never the destination's pending upload.
                    if (independent) resetAttachments();
                    attachmentStateKey = uploadKey = pasteScope = form.dataset.attachmentStateKey = key;
                    pasteKey = key + '-pasted-text';
                    if (independent) {
                        window.restoreChatPendingAttachmentState(form);
                        destinationAttachments = attachmentRows();
                        uploadedForProject = project;
                        window._ovPasteDrafts[pasteKey] = pastedTexts = independent.pastes;
                        if (messageInput.value && !independent.text) {
                            messageInput.value = '';
                            messageInput.dispatchEvent(new Event('input', {bubbles:true}));
                        }
                    } else if (oldPasteKey && pastedTexts.length) {
                        savePastes();
                        delete window._ovPasteDrafts[oldPasteKey];
                        try { sessionStorage.removeItem(workspacePrefix + oldPasteKey); } catch (_) {}
                    }
                    renderPastes();
                }, true);
				var uploadedForProject = form.dataset.attachmentProject || projectInput.value;
                // An unresolved picker is not a move. Keep the restored session until a destination is selected.
                if (projectInput.value && uploadedForProject !== projectInput.value) transferDestinationAttachments();
				projectInput.addEventListener('change', function() {
                    form.dataset.destinationOffline = String(destinationUnavailable());
                    setCatalogPending(form.dataset.destinationCatalogPending === 'true');
					syncProjectLabel();
                    if (projectSelect.getAttribute('data-project-send-url') && !committingMove) refreshProjectModels();
					// Re-stage attachments on the new owner without discarding the draft.
                    if (projectInput.value && !missingDestination()) {
                        if (uploadedForProject !== projectInput.value) transferDestinationAttachments();
                        uploadedForProject = projectInput.value;
                    }
				});
                var destinationStorageKey = projectSelect.dataset.destinationScope ? 'ov.composer.destination.' + projectSelect.dataset.destinationScope : '';
                function usableDestination(value) {
                    var options = projectSelect.parentElement.querySelector('.chat-custom-select-options');
                    var option = Array.from(options.querySelectorAll('li[data-value]')).find(function(item) { return item.dataset.value === value; });
                    return option && option.dataset.offline !== 'true' && (option.dataset.remote === 'true' || projectSelect.dataset.localEnabled !== 'false');
                }
                function destinationUnavailable() {
                    if (chosenProject()) return !usableDestination(chosenProject());
                    return form.id === 'task-thread-form' && !Array.from(projectSelect.parentElement.querySelectorAll('li[data-value]')).some(function(option) { return usableDestination(option.dataset.value); });
                }
                projectSelect.addEventListener('chat-select-change', async function(e) {
                    if (conversationNavigation) {
                        var destination = e.detail.value;
                        syncProjectLabel();
                        if (switchingConversation || destination === projectInput.value || !usableDestination(destination)) return;
                        switchingConversation = true;
                        try {
                            if (!form.isConnected) return;
                            window.saveChatDraftState?.(form.closest('#chat-page-root'));
                            // Keep the editor usable when history saves the outgoing form.
                            form._refreshComposerSend();
                            await window.openVibelyNavigateProject(conversationNavigation + encodeURIComponent(destination));
                            if (destinationStorageKey) {
                                try { localStorage.setItem(destinationStorageKey, destination); } catch (_) {}
                            }
                        } catch (_) {
                            window.showToast?.('Could not open that server’s conversation. Try again.', 'error');
                        } finally {
                            switchingConversation = false;
                            form._refreshComposerSend();
                        }
                        return;
                    }
                    if (sharedChat && form.dataset.destinationAttachmentsPending === 'true' && (attachmentRetry.hidden || !pendingChatMove?.failed)) {
                        syncProjectLabel();
                        window.showToast?.('Finish or clear the attachment upload before switching drafts.', 'warning');
                        return;
                    }
                    // Keep the outgoing empty conversation intact while resolving a picker change.
                    if (!projectSendPending && usableDestination(e.detail.value) && form._openChatDestination?.(e.detail.value, usableDestination, chatDraftAt)) {
                        syncProjectLabel();
                        return;
                    }
                    const project = e.detail.value;
                    const source = projectInput.value;
                    if (sharedChat && source && destinationAttachments.length) {
                        if (!usableDestination(project) || project === chosenProject()) {
                            syncProjectLabel();
                            return;
                        }
                        if (pendingChatMove) {
                            // Cancelling a failed move reuses the original upload.
                            pendingChatMove = null;
                            attachmentRetry.hidden = true;
                            sessionInput.value = sessionInput.defaultValue = savedAttachments(attachmentStateKey)?.sessionID || '';
                            setAttachmentsPending(false);
                        }
                        if (project !== source && !chatDraftAt(project)) {
                            // The picker and model list follow the intended Send target.
                            // Keep the draft and files on their owner until Send succeeds.
                            pendingChatMove = {
                                project,
                                ready: () => projectInput.value === source && usableDestination(project) && !chatDraftAt(project),
                                commit: () => {
                                    committingMove = true;
                                    try { selectDestination(project); } finally { committingMove = false; }
                                }
                            };
                            syncProjectLabel();
                            form.dataset.destinationOffline = String(destinationUnavailable());
                            refreshProjectModels();
                            return;
                        }
                    }
                    selectDestination(project);
                });
                function selectDestination(project) {
                    if (newTask && !serverSelect) rememberProjectServer(project);
                    if (destinationStorageKey && usableDestination(project)) {
                        try { localStorage.setItem(destinationStorageKey, project); } catch (_) {}
                    }
                    recoveringDestination = false;
                    projectInput.value = project;
					projectInput.dispatchEvent(new Event('change', {bubbles: true}));
					if (!projectSendPending) return;
					projectSendPending = false;
                    var sendDestination = projectInput.value;
                    var readyObserver = new MutationObserver(resumeDestinationSend);
                    function resumeDestinationSend() {
                        if (!form.isConnected || projectInput.value !== sendDestination) { readyObserver.disconnect(); return; }
                        if (form.dataset.destinationOffline === 'true' || form.dataset.destinationCatalogPending === 'true' || form.dataset.destinationModelsPending === 'true' || form.dataset.destinationAttachmentsPending === 'true') return;
                        readyObserver.disconnect();
                        submitComposer(normalPostEndpoint, 'normal');
                    }
                    readyObserver.observe(form, {attributes:true, attributeFilter:['data-destination-catalog-pending', 'data-destination-models-pending', 'data-destination-attachments-pending']});
                    resumeDestinationSend();
                }
                function rememberProjectServer(value) {
                    var server = projectSelect.parentElement.querySelector('li[data-value="' + CSS.escape(value) + '"]')?.dataset.destinationServer;
                    if (server && usableDestination(value)) window.saveTaskServer?.('', server);
                }
                // Run after page-specific destination listeners and draft restoration are installed.
                function applyDefaultDestination() {
                    if (!form.isConnected) return;
                    if (projectInput.value) {
                        // History HTML has no live request to finish a pending model load.
                        if (form.id === 'shared-chat-form' && !modelRequest && form.dataset.destinationModelsPending === 'true') refreshProjectModels();
                        return;
                    }
                    var savedDestination = '';
                    try { if (destinationStorageKey) savedDestination = localStorage.getItem(destinationStorageKey) || ''; } catch (_) {}
                    var destination = usableDestination(savedDestination) ? savedDestination : projectSelect.dataset.defaultDestination;
                    if (form.id === 'shared-chat-form') {
                        var previous = new URLSearchParams(location.search).get('chat_project');
                        if (previous && usableDestination(previous)) destination = previous;
                    }
                    if (newTask && projectSelect.dataset.preferredServer !== preferredServer) {
                        preferredServer = projectSelect.dataset.preferredServer;
                        if (serverSelect && serverSelect.parentElement.querySelector('li[data-value="' + CSS.escape(preferredServer) + '"]')) {
                            selectedServer = preferredServer;
                            syncProjectLabel();
                        }
                    }
                    if (preferredServer) {
                        var matching = Array.from(projectSelect.parentElement.querySelectorAll('li[data-destination-server]')).filter(item => item.dataset.destinationServer === preferredServer && usableDestination(item.dataset.value));
                        // All Projects still requires a project choice. Shared tabs have one copy per server.
                        if (matching.length && !matching.some(item => item.dataset.value === destination)) {
                            destination = serverSelect ? '' : matching[0].dataset.value;
                        }
                    }
                    if (!destination) return;
                    projectInput.value = destination;
                    projectInput.dispatchEvent(new Event('change', {bubbles: true}));
                }
                function scheduleDefaultDestination() { setTimeout(applyDefaultDestination); }
                if (document.readyState === 'loading') {
                    document.addEventListener('DOMContentLoaded', scheduleDefaultDestination, {once: true});
                } else {
                    scheduleDefaultDestination();
                }

                // Catalog updates change draft choices, never an existing conversation's owner.
                var catalogRequest = 0;
                function setCatalogPending(pending) {
                    form.dataset.destinationCatalogPending = String(pending);
                    form._refreshComposerSend();
                }
                var explicitDestination = false;
                projectSelect.addEventListener('chat-select-change', function() { explicitDestination = true; });
                form.querySelector('[id$="-agent-select"]')?.addEventListener('chat-select-change', function() { explicitDestination = true; });
                form.closest(':is(#task-detail-content,[id^=task-detail-content--])')?.querySelector(':is(#task-property-picker,[id^="task-property-picker--"])')?.addEventListener('click', function(event) {
                    var choice = event.target.closest('[data-options="destination_project"] button[data-value]');
                    if (choice) {
                        explicitDestination = true;
                        if (newTask) rememberProjectServer(choice.dataset.value);
                    }
                }, true);
                function clearUnavailableDraftDestination() {
                    projectSendPending = false;
                    window._closeChatCustomSelectPanel?.();
                    if (form.id !== 'task-thread-form') {
                        form.dataset.destinationOffline = 'true';
                        return;
                    }
                    projectSelect.parentElement.querySelector('.chat-custom-select-options').replaceChildren();
                    if (serverSelect) serverSelect.parentElement.querySelector('.chat-custom-select-options').replaceChildren();
                    selectedServer = '';
                    recoveringDestination = true;
                    projectSelect.dataset.localEnabled = 'false';
                    projectSelect.dataset.defaultDestination = '';
                    var root = form.closest(':is(#task-detail-content,[id^=task-detail-content--])');
                    root?._taskDetailEditors?.refreshOptions('destination_project', () => root.querySelector('[data-options="destination_project"]').replaceChildren());
                    projectInput.value = '';
                    projectInput.dispatchEvent(new Event('change', {bubbles:true}));
                }
                // Retained forms stay connected. Coalesce catalog updates until restoration.
                var catalogDeferred = false;
                function catalogHidden() {
                    return form.closest('[data-retained-thread], #settings-retained-workspace');
                }
                async function updateDraftDestinations() {
                    if (!form.isConnected) return;
                    catalogDeferred = !!catalogHidden();
                    if (catalogDeferred) return;
                    var currentScope = projectSelect.dataset.destinationScope;
                    var scope = window.openVibelyProjectTab?.(currentScope) || currentScope;
                    if (!scope) return;
                    var token = ++catalogRequest;
                    setCatalogPending(true);
                    try {
                        if (setupEnabled) {
                            var setupResponse = await fetch('/ui/project-catalog');
                            if (!setupResponse.ok) throw Error('Destinations unavailable');
                            var catalog = new DOMParser().parseFromString(await setupResponse.text(), 'text/html');
                            setupServers = Array.from(catalog.querySelectorAll('[data-project-catalog-servers] option'), item => ({id:item.value, name:item.textContent}));
                        }
                        var response = await fetch('/tasks/new?project_id=' + encodeURIComponent(window.openVibelyProjectPage?.(scope) || scope), {headers: {'HX-Request':'true'}});
                        if (token !== catalogRequest || !form.isConnected) return;
                        if (!response.ok) {
                            if (response.status === 404 || response.status === 410) clearUnavailableDraftDestination();
                            throw new Error('Destinations unavailable');
                        }
                        var doc = new DOMParser().parseFromString(await response.text(), 'text/html');
                        if (token !== catalogRequest || !form.isConnected) return;
                        var source = doc.querySelector('#task-thread-form-project-select');
                        if (!source) { clearUnavailableDraftDestination(); return; }
                        var options = projectSelect.parentElement.querySelector('.chat-custom-select-options');
                        var previous = Array.from(options.children).find(function(item) { return item.dataset.value === projectInput.value; });
                        var wasOffline = form.dataset.destinationOffline === 'true';
                        options.innerHTML = source.parentElement.querySelector('.chat-custom-select-options').innerHTML;
                        if (serverSelect) {
                            var sourceGroup = doc.querySelector('[data-composer-server]');
                            if (sourceGroup) serverSelect.parentElement.querySelector('.chat-custom-select-options').innerHTML = sourceGroup.parentElement.querySelector('.chat-custom-select-options').innerHTML;
                        }
                        addMissingDestinations();
                        var available = Array.from(options.children).some(function(item) { return item.dataset.value === projectInput.value; });
                        var recoverDestination = form.id === 'task-thread-form' && !!projectInput.value && !available;
                        var offline = !!projectInput.value && !available && !recoverDestination;
                        form.dataset.destinationOffline = String(offline);
                        if (offline && previous) {
                            var retained = previous.cloneNode(true);
                            retained.dataset.offline = 'true';
                            retained.setAttribute('aria-disabled', 'true');
                            if (!wasOffline) retained.appendChild(document.createTextNode(' (Offline)'));
                            options.appendChild(retained);
                        }
                        // A conversation only needs navigation when another copy is
                        // available. Keep an offline owner visible for recovery.
                        projectSelect.parentElement.hidden = !offline && (conversationNavigation ? options.querySelectorAll('li[data-value]').length <= 1 : source.parentElement.hidden);
                        ['placeholder','defaultDestination','localEnabled'].forEach(function(key) { projectSelect.dataset[key] = source.dataset[key]; });
                        projectSelect.dataset.destinationScope = scope;
                        destinationStorageKey = 'ov.composer.destination.' + scope;
                        projectSelect.setAttribute('aria-label', source.getAttribute('aria-label'));
                        var root = form.closest(':is(#task-detail-content,[id^=task-detail-content--])');
                        if (root) {
                            var row = root.querySelector('[data-detail-property="destination_project"]');
                            var sourceRow = doc.querySelector('[data-detail-property="destination_project"]');
                            row.hidden = sourceRow.hidden && !offline;
                            row.dataset.placeholder = sourceRow.dataset.placeholder;
                            // Keep the input and its listeners; only update the row's caption.
                            var caption = row.querySelector('span');
                            if (caption) caption.textContent = sourceRow.querySelector('span').textContent;
                            var detailOptions = root.querySelector('[data-options="destination_project"]');
                            var previousDetail = Array.from(detailOptions.querySelectorAll('[data-value]')).find(function(item) { return item.dataset.value === projectInput.value; });
                            const renderProjects = () => {
                                detailOptions.innerHTML = doc.querySelector('[data-options="destination_project"]').innerHTML;
                                if (offline && previousDetail) {
                                    var retainedDetail = previousDetail.cloneNode(true);
                                    retainedDetail.disabled = true;
                                    if (!wasOffline) retainedDetail.appendChild(document.createTextNode(' (Offline)'));
                                    detailOptions.appendChild(retainedDetail);
                                }
                            };
                            if (root._taskDetailEditors) root._taskDetailEditors.refreshOptions('destination_project', renderProjects);
                            else renderProjects();
                            var endpoint = new URL(normalPostEndpoint, location.href);
                            endpoint.searchParams.set('project_id', scope);
                            endpoint.searchParams.delete('destination_project');
                            normalPostEndpoint = endpoint.pathname + endpoint.search;
                            form.setAttribute('hx-post', normalPostEndpoint);
                            htmx.process(form);
                        }
                        // An untouched task already has a concrete initial model.
                        var hasModelEdit = form.id === 'task-thread-form'
                            ? !!root?._explicitModel || !!Object.keys(root?._modelOverrides || {}).length
                            : !['', 'auto', 'default'].includes(form.querySelector('[name="agent_id"]')?.value || '');
                        var hasDraft = !!conversationNavigation || explicitDestination || !!root?.querySelector('[data-draft-property="agent_definition_id"]')?.value || hasModelEdit || !!composerMessage().trim() || !!form.querySelector('[data-pending-attachment]') || !!root?.querySelector('input[name="title"]')?.value.trim();
                        var next = projectInput.value;
                        if (recoverDestination || (recoveringDestination && !projectInput.value)) {
                            // A new task can move to an available copy; persisted conversations
                            // keep their owner. Never carry a pending Send across this change.
                            projectSendPending = false;
                            var candidates = Array.from(options.children).filter(function(item) { return usableDestination(item.dataset.value); });
                            recoveringDestination = true;
                            next = !serverSelect && candidates.length === 1 ? candidates[0].dataset.value : '';
                            if (serverSelect && recoverDestination) selectedServer = '';
                            // A project tab must expose the choice if several copies return.
                            if (!serverSelect && !next && candidates.length > 0) projectSelect.parentElement.hidden = false;
                        } else if (!offline && !hasDraft && scope !== currentScope) {
                            var saved = '';
                            try { saved = localStorage.getItem(destinationStorageKey) || ''; } catch (_) {}
                            // A concrete project page already owns its destination. Its
                            // picker has no aggregate default, even when the catalog maps
                            // that page to a repository tab after it was opened.
                            var sourceDestination = doc.getElementById(source.dataset.projectInput)?.value || '';
                            next = usableDestination(saved) ? saved : (usableDestination(sourceDestination) ? sourceDestination : source.dataset.defaultDestination || '');
                        }
                        if (next !== projectInput.value) {
                            projectInput.value = next;
                            projectInput.dispatchEvent(new Event('change', {bubbles:true}));
                        } else {
                            syncProjectLabel();
                            form.dispatchEvent(new CustomEvent('composer-destination-catalog-updated'));
                            if (root) {
                                var selected = Array.from(root.querySelectorAll('[data-options="destination_project"] button[data-value]')).find(function(item) { return item.dataset.value === next; });
                                root.querySelector('[data-detail-property="destination_project"] [data-property-label]').textContent = selected ? selected.textContent.trim() : source.dataset.placeholder;
                            }
                        }
                        // Refresh the open picker after syncProjectLabel has applied server visibility.
                        serverSelect?._refreshDestinations?.();
                        projectSelect._refreshDestinations?.();
                        form.dataset.destinationOffline = String(destinationUnavailable());
                    } catch (_) {
                        // Preserve the draft during transient failures, but do not send to an
                        // unverified destination. A later successful refresh restores availability.
                        if (token === catalogRequest && form.isConnected) form.dataset.destinationOffline = 'true';
                    }
                    finally {
                        if (token === catalogRequest && form.isConnected) {
                            if (conversationNavigation && projectSelect.getAttribute('aria-busy') === 'true') {
                                window.ovMenuController.updatePickerLoading(projectSelect, {loading:false});
                                syncProjectLabel();
                            }
                            setCatalogPending(false);
                        }
                    }
                }
                window.addEventListener('openvibely-project-catalog-updated', updateDraftDestinations);
                var catalogObserver = new MutationObserver(function() {
                    if (form.isConnected) {
                        if (catalogDeferred && !catalogHidden()) updateDraftDestinations();
                        return;
                    }
                    window.removeEventListener('openvibely-project-catalog-updated', updateDraftDestinations);
                    catalogObserver.disconnect();
                    ++catalogRequest;
                });
                catalogObserver.observe(document.body, {childList:true, subtree:true});
                // A conversation fragment may list only its owner. Keep the server
                // slot from the workspace catalog until the full choices arrive.
                if (conversationNavigation && projectSelect.parentElement.hidden) {
                    const scope = window.openVibelyProjectTab?.(projectInput.value);
                    const copies = window.openVibelySharedProjectMachines?.[scope];
                    const owner = copies?.find(copy => copy.ID === projectInput.value);
                    if (owner?.Machine && copies.length > 1) {
                        projectSelect.parentElement.hidden = false;
                        projectSelect.querySelector('.chat-custom-select-label').textContent = owner.Machine;
                        window.ovMenuController.updatePickerLoading(projectSelect, {loading:true, known:true});
                    }
                }
                setTimeout(updateDraftDestinations);
				// Cancel a waiting Send only after both destination pickers close. Choosing
                // a server opens the project picker synchronously, preserving that handoff.
                var destinationPickerObserver = new MutationObserver(function() {
                    if (projectSelect.getAttribute('aria-expanded') !== 'true' && serverSelect?.getAttribute('aria-expanded') !== 'true') projectSendPending = false;
                });
                [serverSelect, projectSelect].filter(Boolean).forEach(function(picker) {
                    destinationPickerObserver.observe(picker, {attributes: true, attributeFilter: ['aria-expanded']});
                });
				form.addEventListener('htmx:configRequest', function(event) {
					if (event.detail.elt !== form || event.detail.path !== normalPostEndpoint) return;
                    if (pendingChatMove || destinationBlocked()) { event.preventDefault(); return; }
					if (!chosenProject()) {
						event.preventDefault();
						openProjectPicker();
						projectSendPending = true;
						return;
					}
					var sendURL = projectSelect.getAttribute('data-project-send-url');
					if (sendURL) event.detail.path = sendURL + encodeURIComponent(chosenProject());
				});
				form.addEventListener('htmx:afterRequest', function(event) {
					var openURL = projectSelect.getAttribute('data-project-open-url');
					var request = event.detail.xhr;
					if (event.detail.elt !== form || !openURL || !event.detail.successful || !request || !(request.responseText || '').trim()) return;
					window.openVibelyNavigate(openURL + encodeURIComponent(chosenProject()));
				});
			}
			function formatBytes(bytes) {
				if (bytes < 1024) return bytes + ' B';
				var k = 1024;
				var sizes = ['KB', 'MB', 'GB'];
				var i = Math.floor(Math.log(bytes) / Math.log(k));
				return (bytes / Math.pow(k, i)).toFixed(1) + ' ' + sizes[i - 1];
			}

            function renderUpload(job) {
                // A retained composer lives in a closed shadow root while another
                // conversation is visible, so document lookup cannot find it.
                // Update it too, or a completed upload stays pending on return.
                var current = document.getElementById(formId);
                if (!uploadKey || form.dataset.attachmentStateKey === uploadKey) {
                    form._renderConversationUpload?.(job);
                }
                if (current && current !== form && uploadKey && current.dataset.attachmentStateKey === uploadKey) {
                    current._renderConversationUpload?.(job);
                }
            }
            async function uploadConversationBatch(batch, projectID, sessionID, signal) {
                var body = new FormData();
                body.append('upload_id', batch.id);
                if (sessionID) body.append('attachment_session_id', sessionID);
                batch.files.forEach(function(file) { body.append('files', file); });
                var url = '/chat/attachments' + (projectID ? '?project_id=' + encodeURIComponent(projectID) : '');
                var response = await fetch(url, {method:'POST', body:body, signal:signal});
                if (!response.ok) {
                    await window.openVibelyPermissionErrors?.fetch(response);
                    throw Error('Could not upload attachments');
                }
                var result = await response.json();
                if (!result.session_id || !Array.isArray(result.attachments)) throw Error('Invalid upload response');
                return result;
            }
            // Popup uploads share the batch, retry ID and cancellation lifecycle,
            // but never write to the main draft cache or scroll the thread.
            form._startQuotedUpload = function(files, projectID, render) {
                var job = {files:files.slice(), projectID, attachments:[], render};
                return {
                    retry: () => uploadFiles(job),
                    cancel: () => job.controller?.abort()
                };
            };
            async function uploadFiles(job) {
                if (job.controller) return;
                job.controller = new AbortController();
                job.failed = false;
                const render = job.render || renderUpload;
                render(job);
                try {
                    // Serialize drops so each batch appends to the previous batch's session.
                    while (job.files.length) {
                        // Files dropped during this request belong to the next batch,
                        // even when a lost confirmation forces us to retry this one.
                        job.batch ||= {id:newUploadID(), files:job.files.slice()};
                        var files = job.batch.files;
                        var result = await uploadConversationBatch(job.batch, job.projectID, job.sessionID, job.controller.signal);
                        if (job.controller.signal.aborted || (!job.render && uploadJobs.get(uploadKey) !== job)) return;
                        job.sessionID = result.session_id;
                        job.attachments.push(...result.attachments);
                        job.files.splice(0, files.length);
                        job.batch = null;
                        if (!job.render) storeAttachments(uploadKey, {sessionID:job.sessionID, projectID:job.projectID, attachments:job.attachments.slice()});
                    }
                    if (job.render) {
                        job.controller = null;
                        render(job);
                        return;
                    }
                    uploadJobs.delete(uploadKey);
                    requestAnimationFrame(function() {
                        if (!form.isConnected || form.closest('#settings-retained-workspace')) return;
                        var chatMessages = document.querySelector(form.getAttribute('hx-target'));
                        if (chatMessages && window.chatAutoScroll) {
                            // Match prompt jumps: only animate within a single viewport.
                            var remaining = chatMessages.scrollHeight - chatMessages.scrollTop - chatMessages.clientHeight;
                            window.chatAutoScroll.scrollToBottom(chatMessages, remaining <= chatMessages.clientHeight);
                        }
                    });
                } catch (_) {
                    if (job.controller.signal.aborted || (!job.render && uploadJobs.get(uploadKey) !== job)) return;
                    job.failed = true;
                }
                job.controller = null;
                render(job);
            }
            function handleFiles(files) {
                if (!files.length) return;
                if (form.querySelector('[data-task-server-switch]')?._handoffInFlight) {
                    window.showToast?.('Wait for the task to move before adding more files.', 'info');
                    return;
                }
                // New Task and retargetable drafts re-stage files when their owner changes.
                if (retargetableDraft) { addDestinationAttachments(files); return; }
                var project = projectSelect ? chosenProject() : (projectId || form.closest(':is(#task-detail-content,[id^=task-detail-content--])')?.dataset.projectId || '');
                if (projectSelect && !project) { openProjectPicker(); return; }
                var job = uploadJobs.get(uploadKey);
                if (!job) {
                    var saved = readPendingAttachmentState(form);
                    job = {projectID:project, sessionID:saved?.sessionID || '', attachments:saved?.attachments || [], files:[]};
                }
                if (!validateDraftFiles(files, job.attachments.length + job.files.length)) return;
                uploadJobs.set(uploadKey, job);
                job.files.push(...files);
                if (job.controller) renderUpload(job);
                else uploadFiles(job);
            }

			// File input handler
			if (fileInput) {
				fileInput.addEventListener('change', function(e) {
					handleFiles(Array.from(e.target.files));
					e.target.value = '';
				});
			}


			// The Linux native bridge uses WebKit's chooser API for genuine OS drops
			// because affected WebKitGTK versions hide DataTransfer File objects.
			form._ovAcceptNativeFileDrop = function() {
				dragCounter = 0;
				if (dropOverlay) dropOverlay.classList.add('hidden');
				if (fileInput && !fileInput.disabled) fileInput.click();
			};
			window.ovAcceptNativeFileDrop = function(x, y) {
				var target = document.elementFromPoint(x, y);
				var targetForm = target && target.closest('form');
				if (targetForm && targetForm._ovAcceptNativeFileDrop) targetForm._ovAcceptNativeFileDrop();
			};
			// File drags may expose items before the FileList becomes available.
			function isFileDrag(transfer) {
				return transfer && (window._ovNativeFileDrag || Array.from(transfer.types || []).indexOf('Files') !== -1 ||
					Array.from(transfer.items || []).some(function(item) { return item.kind === 'file'; }) ||
					(transfer.files && transfer.files.length > 0));
			}
			// Drag-and-drop
			var dragCounter = 0;
			form.addEventListener('dragenter', function(e) {
				if (!isFileDrag(e.dataTransfer)) return;
				e.preventDefault();
				e.stopPropagation();
				dragCounter++;
				if (dropOverlay) dropOverlay.classList.remove('hidden');
			});
			form.addEventListener('dragover', function(e) {
				if (!isFileDrag(e.dataTransfer)) return;
				e.preventDefault();
				e.stopPropagation();
				// Negotiate a copy with native file managers, including Linux/WebKit.
				e.dataTransfer.dropEffect = 'copy';
			});
			form.addEventListener('dragleave', function(e) {
				e.preventDefault();
				e.stopPropagation();
				dragCounter--;
				if (dragCounter <= 0) {
					dragCounter = 0;
					if (dropOverlay) dropOverlay.classList.add('hidden');
				}
			});
			form.addEventListener('drop', function(e) {
				e.preventDefault();
				e.stopPropagation();
				dragCounter = 0;
				if (dropOverlay) dropOverlay.classList.add('hidden');
				var transfer = e.dataTransfer;
				if (!transfer) return;
				// Snapshot File objects synchronously: the drag data is protected after
				// this event returns, while uploads run on an asynchronous queue.
				var files = Array.from(transfer.files || []);
				if (files.length === 0) {
					files = Array.from(transfer.items || []).filter(function(item) {
						return item.kind === 'file';
					}).map(function(item) { return item.getAsFile(); }).filter(Boolean);
				}
				if (files.length > 0) handleFiles(files);
			});

			// Speech-to-text via macOS Speech or the Web Speech API
			(function() {
				var micBtn = form.querySelector('.stt-btn');
				if (!micBtn || !messageInput) return;

				var micIcon = micBtn.querySelector('.stt-mic-icon');
				var stopIcon = micBtn.querySelector('.stt-stop-icon');
				var recognition = null;
				var isRecording = false;
				var manualStop = false;

				// Audio analysis for silence detection
				var audioContext = null;
				var audioAnalyzer = null;
				var audioStream = null;
				var silenceTimer = null;
				var silenceThreshold = 2000; // 2 seconds like Chrome plugin
				var audioLevel = 0;
				var countdownInterval = null;
				var countdownSeconds = 0;

				// Speech transcription state
				var finalTranscript = '';
				var startPos = 0;
				var existingText = '';
				var voiceSession = null;
				var prefix = '';
				var suffix = '';

				// Check browser support
				var SpeechRecognition = window.SpeechRecognition || window.webkitSpeechRecognition;
				function nativeDictation() { return window.webkit?.messageHandlers?.ovDictation; }
				if (!SpeechRecognition && !nativeDictation() && location.protocol !== 'wails:') {
					micBtn.title = 'Speech-to-text not supported in this browser';
					micBtn.classList.add('opacity-20', 'cursor-not-allowed');
					micBtn.classList.remove('hover:opacity-100', 'hover:bg-base-300');
					micBtn.setAttribute('aria-label', 'Speech-to-text not supported');
					micBtn.onclick = function() {
						window.showToast('Dictation is unavailable here. Try opening OpenVibely in Chrome or Safari.', 'error');
					};
					return;
				}

				function reportSpeechError(code) {
					var message = 'Dictation failed. Please try again.';
					if (code === 'microphone-denied' || code === 'speech-denied') {
						var permission = code === 'microphone-denied' ? 'Microphone' : 'Speech Recognition';
						message = 'Allow OpenVibely in System Settings → Privacy & Security → ' + permission + '.';
					} else if (code === 'missing-bundle') {
						message = 'This build is missing macOS privacy descriptions for dictation. Rebuild or update OpenVibely and restart it.';
					} else if (code === 'speech-unavailable') {
						message = 'macOS speech recognition is unavailable. Check your dictation language and connection.';
					} else if (code === 'not-allowed' || code === 'NotAllowedError' || code === 'service-not-allowed') {
						message = 'Dictation was denied. Check microphone and speech recognition permissions in your system or browser settings.';
					} else if (code === 'audio-capture') {
						message = 'Cannot access the microphone. Check your audio input device and permissions.';
					} else if (code === 'network') {
						message = 'Dictation lost its connection. Check your network and try again.';
					}
					window.showToast(message, 'error');
				}

				function macRecognition(bridge) {
					var id = Array.from(crypto.getRandomValues(new Uint32Array(4))).join('-');
					// Inactive workspace tabs keep their composers mounted.
					function activeComposer() {
						return form.isConnected && micBtn.isConnected && !micBtn.closest('[hidden], [inert]');
					}
					var observer = new MutationObserver(function() {
						if (!activeComposer()) stopListening();
					});
					var hasText = false;
					var finishing = null;
					var pendingDraft = messageInput.value;
					var finalReady = false;
					function complete() {
						var send = !manualStop && messageInput.value === pendingDraft && activeComposer();
						stopListening();
						if (send) safeSubmit();
					}
					function receive(event) {
						var detail = event.detail;
						if (detail?.id !== id || recognition !== adapter || finalReady) return;
						if (!activeComposer() || messageInput.value !== pendingDraft) return stopListening();
						if (detail.kind === 'error') return adapter.onerror({error: detail.value});
						if (detail.kind === 'partial' || detail.kind === 'final') {
							// Apple revises the entire utterance on each update.
							if (detail.kind === 'final' && !detail.value.trim()) return stopListening();
							hasText = !!detail.value.trim();
							adapter.onresult({resultIndex: 0, results: [[{transcript: detail.value}]]});
							pendingDraft = messageInput.value;
						}
						if (detail.kind === 'final') {
							finalReady = true;
							if (finishing) return complete();
							// Speech ended early. Keep the existing silence deadline, or
							// start one if macOS delivered no partial results.
							messageInput.addEventListener('input', stopListening);
							startSilenceTimer();
							return;
						}
						clearSilenceTimer();
						clearCountdown();
						if (hasText && !finishing) startSilenceTimer();
					}
					var adapter = {
						start: function() {
							window.addEventListener('ov-dictation', receive);
							window.addEventListener('pagehide', stopListening);
							observer.observe(document.body, {childList: true, subtree: true, attributeFilter: ['hidden', 'inert']});
							bridge.postMessage({action: 'start', id: id, language: adapter.lang});
						},
						finish: function() {
							if (finalReady) return complete();
							if (!activeComposer() || messageInput.value !== pendingDraft) return stopListening();
							// Stop capture once, even if Stop is clicked during silence finalization.
							if (finishing) return;
							finishing = setTimeout(stopListening, 5000);
							bridge.postMessage({action: 'finish', id: id});
						},
						stop: function() {
							clearTimeout(finishing);
							messageInput.removeEventListener('input', stopListening);
							observer.disconnect();
							window.removeEventListener('ov-dictation', receive);
							window.removeEventListener('pagehide', stopListening);
							bridge.postMessage({action: 'stop', id: id});
						}
					};
					return adapter;
				}

				function startRecording() {
					var bridge = nativeDictation();
					recognition = bridge ? macRecognition(bridge) : new SpeechRecognition();
					recognition.continuous = true;
					recognition.interimResults = true;
					recognition.lang = navigator.language || 'en-US';

					finalTranscript = '';
					startPos = messageInput.selectionStart ?? messageInput.value.length;
					existingText = messageInput.value;
					var session = { draft: null };
					voiceSession = session;
					manualStop = false;

					// Insert at cursor position or append
					prefix = existingText.substring(0, startPos);
					suffix = existingText.substring(startPos);
					if (prefix.length > 0 && !prefix.endsWith(' ') && !prefix.endsWith('\n')) {
						prefix += ' ';
					}

					recognition.onstart = function() {
						if (voiceSession !== session) return;
						console.log('[STT] Recognition started');
						// Start audio analysis for silence detection
						startAudioAnalysis();
					};

					recognition.onresult = function(event) {
						if (voiceSession !== session) return;
						if (!isRecording && messageInput.value !== (session.draft ?? existingText)) return;
						var interimTranscript = '';
						for (var i = event.resultIndex; i < event.results.length; i++) {
							var transcript = event.results[i][0].transcript;
							if (event.results[i].isFinal) {
								finalTranscript += transcript + ' ';
							} else {
								interimTranscript += transcript;
							}
						}
						var speech = finalTranscript + interimTranscript;
						if (!speech.trim()) {
							if (session.draft !== null && messageInput.value === session.draft) {
								messageInput.value = existingText;
								messageInput.dispatchEvent(new Event('input', { bubbles: true }));
							}
							session.draft = null;
							return;
						}
						messageInput.value = prefix + speech + suffix;
						session.draft = messageInput.value;
						// Trigger input event for draft persistence
						messageInput.dispatchEvent(new Event('input', { bubbles: true }));
					};

					recognition.onerror = function(event) {
						if (voiceSession !== session) return;
						if (event.error !== 'no-speech' && event.error !== 'aborted') {
							console.error('Speech recognition error:', event.error);
							reportSpeechError(event.error);
						}
						stopListening();
					};

					recognition.onend = function() {
						if (voiceSession !== session) return;
						console.log('[STT] Recognition ended, manualStop=' + manualStop);
						// If continuous mode, restart unless manually stopped
						if (isRecording && !manualStop) {
							try {
								recognition.start();
							} catch (e) {
								console.error('[STT] Failed to restart recognition:', e);
								stopListening();
								reportSpeechError(e.name);
							}
						}
					};

					recognition.start();
					isRecording = true;
					micBtn.classList.add('stt-recording');
					micBtn.classList.remove('opacity-50');
					micBtn.setAttribute('aria-label', 'Stop recording');
					micBtn.title = 'Stop recording';
					if (micIcon) micIcon.classList.add('hidden');
					if (stopIcon) stopIcon.classList.remove('hidden');
				}

				function startAudioAnalysis() {
					if (audioContext) return;

					navigator.mediaDevices.getUserMedia({ audio: true })
						.then(function(stream) {
							audioStream = stream;
							audioContext = new (window.AudioContext || window.webkitAudioContext)();
							audioAnalyzer = audioContext.createAnalyser();
							audioAnalyzer.fftSize = 2048;

							var source = audioContext.createMediaStreamSource(stream);
							source.connect(audioAnalyzer);

							// Start monitoring audio levels
							monitorAudioLevel();
						})
						.catch(function(err) {
							console.error('[STT] Failed to start audio analysis:', err);
							// Don't stop voice recognition if audio analysis fails
						});
				}

				function monitorAudioLevel() {
					if (!audioAnalyzer || !isRecording) return;

					var bufferLength = audioAnalyzer.frequencyBinCount;
					var dataArray = new Uint8Array(bufferLength);

					var checkLevel = function() {
						if (!isRecording || !audioAnalyzer) return;

						audioAnalyzer.getByteFrequencyData(dataArray);

						// Calculate average volume
						var sum = dataArray.reduce(function(a, b) { return a + b; }, 0);
						audioLevel = sum / bufferLength;

						// Silence threshold: if volume is below 10 (very quiet)
						var isSilent = audioLevel < 10;

						if (isSilent) {
							// Start or continue silence timer
							if (!silenceTimer) {
								startSilenceTimer();
							}
						} else {
							// Reset silence timer if user is speaking
							clearSilenceTimer();
							clearCountdown();
						}

						// Continue monitoring
						requestAnimationFrame(checkLevel);
					};

					checkLevel();
				}

				function startSilenceTimer() {
					if (silenceTimer) return;

					console.log('[STT] Silence detected, starting timer...');

					// Start countdown visual feedback
					startCountdown();

					silenceTimer = setTimeout(function() {
						if (recognition?.finish) recognition.finish();
						else autoSubmitVoiceFeedback();
					}, silenceThreshold);
				}

				function clearSilenceTimer() {
					if (silenceTimer) {
						clearTimeout(silenceTimer);
						silenceTimer = null;
					}
				}

				function startCountdown() {
					clearCountdown();
					countdownSeconds = Math.ceil(silenceThreshold / 1000);
					updateCountdownDisplay();

					countdownInterval = setInterval(function() {
						countdownSeconds--;
						if (countdownSeconds <= 0) {
							clearCountdown();
						} else {
							updateCountdownDisplay();
						}
					}, 1000);
				}

				function updateCountdownDisplay() {
					if (countdownSeconds > 0) {
						micBtn.title = 'Auto-send in ' + countdownSeconds + 's...';
					} else {
						micBtn.title = 'Recording...';
					}
				}

				function clearCountdown() {
					if (countdownInterval) {
						clearInterval(countdownInterval);
						countdownInterval = null;
					}
					countdownSeconds = 0;
					if (isRecording) {
						micBtn.title = 'Recording...';
					}
				}

				function stopAudioAnalysis() {
					if (audioContext) {
						audioContext.close();
						audioContext = null;
					}
					if (audioStream) {
						audioStream.getTracks().forEach(function(track) { track.stop(); });
						audioStream = null;
					}
					audioAnalyzer = null;
					audioLevel = 0;
				}

				function autoSubmitVoiceFeedback() {
					var session = voiceSession;
					stopListening(true);

					// Only send an unchanged draft with speech from this recording.
					setTimeout(function() {
						if (!session || voiceSession !== session) return;
						voiceSession = null;
						if (session.draft === messageInput.value && messageInput.value.trim()) {
							safeSubmit();
						}
					}, 500);
				}

				function resetRecordingUI() {
					isRecording = false;
					clearSilenceTimer();
					clearCountdown();
					stopAudioAnalysis();

					micBtn.classList.remove('stt-recording');
					micBtn.classList.add('opacity-50');
					micBtn.setAttribute('aria-label', 'Start speech to text');
					micBtn.title = 'Speech to text';
					if (micIcon) micIcon.classList.remove('hidden');
					if (stopIcon) stopIcon.classList.add('hidden');
				}

				function stopListening(allowFinalResult) {
					if (allowFinalResult !== true) voiceSession = null;
					resetRecordingUI();
					if (recognition) {
						try { recognition.stop(); } catch (e) { /* ignore */ }
						recognition = null;
					}
				}

				micBtn.addEventListener('click', function(e) {
					e.preventDefault();
					if (isRecording) {
						manualStop = true;
						if (recognition?.finish) {
							resetRecordingUI();
							recognition.finish();
						} else stopListening(true);
					} else {
						if (recognition) stopListening();
						try {
							startRecording();
						} catch (err) {
							console.error('Failed to start speech recognition:', err);
							stopListening();
							reportSpeechError(err.name);
						}
					}
				});

				// Discard pending results when the draft is submitted.
				form.addEventListener('submit', function() {
					voiceSession = null;
					if (recognition) {
						manualStop = true;
						stopListening();
					}
				});
			})();

					// Clear only the draft and attachment session accepted by this request.
					// A user may type or attach a steering update while an earlier send is still in flight.
					form.addEventListener('htmx:beforeRequest', function(event) {
						if (!event.detail || event.detail.elt !== form) return;
						var triggeringEvent = event.detail.requestConfig && event.detail.requestConfig.triggeringEvent;
						var payload = (triggeringEvent && triggeringEvent._chatSubmissionPayload) || form._chatNextSubmissionPayload || form._captureChatSubmission();
						form._chatNextSubmissionPayload = null;
						var request = event.detail.xhr || {};
						request._chatSubmittedPayload = payload;
                        window.ovTaskChecklist?.started(payload);
						request._chatSubmittedIntent = (payload && payload.submitIntent) || form.getAttribute('data-submit-intent') || 'normal';
						request._chatSubmittedWasQueued = request._chatSubmittedIntent === 'normal' && composerHasActiveTurn();
						if (request._chatSubmittedIntent === 'normal') normalRequestInFlight++;
								request._chatSubmittedMessage = payload ? payload.message : composerMessage();
								request._chatSubmittedAttachmentSession = payload ? payload.attachmentSessionID : (sessionInput ? sessionInput.value : '');
								request._chatSubmittedFallbackFromSteer = !!(payload && payload.fallbackFromSteer);					});

					form.addEventListener('htmx:afterRequest', function(event) {
						if (!event.detail || event.detail.elt !== form) return;
						var request = event.detail.xhr || {};
						var completedIntent = request._chatSubmittedIntent || 'normal';
						var submittedMessage = request._chatSubmittedMessage || '';
						var submittedAttachmentSession = request._chatSubmittedAttachmentSession || '';
						var accepted = false;
                        var handoffAccepted = request.getResponseHeader('X-Task-Handoff-Accepted') === 'true';
						var replayAsNormal = false;
						var createdTaskID = request.status >= 200 && request.status < 300 && request.getResponseHeader('X-Created-Task-ID');
						// HX-Location returns before HTMX sets detail.successful.
						if (event.detail.successful || createdTaskID || handoffAccepted) {
							var responseText = request.responseText || '';
							// First-message creation redirects with an empty body, but explicitly
							// acknowledges acceptance and supplies the new task's history scope.
							if (createdTaskID) messageHistoryStorageKey = 'openvibely-task-thread-message-history-' + createdTaskID;
							// Keep user draft intact for empty model-setup guard responses.
							if (responseText.trim() !== '' || createdTaskID || handoffAccepted || (completedIntent === 'steer' && request.status === 204) || request.getResponseHeader('X-OpenVibely-Queued') === '1' || request.getResponseHeader('X-OpenVibely-Accepted') === '1') {
								accepted = true;
                                document.body.dispatchEvent(new Event('taskAttachmentsChanged'));
								if (window.markChatSendScrollIntent) window.markChatSendScrollIntent(form);
								if (request._chatSubmittedPayload?.checklist) {
                                    rememberSubmittedMessage(request._chatSubmittedPayload.checklist.instruction);
                                } else if (!request._chatSubmittedPayload?.mini) {
                                    rememberSubmittedMessage(submittedMessage);
                                }
								resetMessageHistoryNavigation();
									var submittedText = request._chatSubmittedPayload ? request._chatSubmittedPayload.composerText : submittedMessage;
									if (!request._chatSubmittedPayload?.mini && messageInput && (messageInput.value === submittedText || messageInput.value === submittedMessage)) {
										messageInput.value = '';
										messageInput.dispatchEvent(new Event('input', { bubbles: true }));
										refreshPrimaryActionForInput();
									}
									acceptSubmittedPastes(request._chatSubmittedPayload);
									if (!request._chatSubmittedPayload?.mini && sessionInput && sessionInput.value === submittedAttachmentSession) clearAttachments();
								}
						} else if (completedIntent === 'steer' && !request._chatSubmittedFallbackFromSteer && submittedMessage.trim() !== '' && request.status === 409) {
							replayAsNormal = true;
							steerFallbackPending = true;
						}
						if (!replayAsNormal) window.ovTaskChecklist?.complete(request._chatSubmittedPayload, accepted, request);
						if (completedIntent === 'normal') normalRequestInFlight = Math.max(0, normalRequestInFlight - 1);
						if (completedIntent === 'normal' && !accepted) deferredSteer = null;
						form.setAttribute('hx-post', normalPostEndpoint);
						form.removeAttribute('data-submit-intent');
						if (accepted && deferredSteer) setTimeout(flushDeferredSteer, 0);
						if (completedIntent === 'normal' && request._chatSubmittedFallbackFromSteer) {
							steerFallbackPending = false;
							setTimeout(finishSteerRequest, 0);
						}
						if (completedIntent === 'steer' && !replayAsNormal) setTimeout(finishSteerRequest, 0);
						if (replayAsNormal) {
							setTimeout(function() {
								submitComposer(normalPostEndpoint, 'normal', Object.assign({}, request._chatSubmittedPayload || {}, {
									message: submittedMessage,
									attachmentSessionID: submittedAttachmentSession,
									fallbackFromSteer: true,
									submitIntent: 'normal'
								}));
							}, 0);
						}
					});		})();
