		// Shared auto-scroll utility
		window.chatAutoScroll = {
			isNearBottom: function(element) {
				if (!element) return false;
				var threshold = 100;
				return element.scrollHeight - element.scrollTop - element.clientHeight <= threshold;
			},
			scrollToBottom: function(element, smooth) {
				if (!element || element.closest('[data-workspace-hidden="true"]')) return;
				element.scrollTo({
					top: element.scrollHeight,
					behavior: smooth ? 'smooth' : 'auto'
				});
			},
			autoScrollIfNearBottom: function(element) {
				if (this.isNearBottom(element)) {
					this.scrollToBottom(element, true);
				}
			}
		};
			// Alias for backward compatibility (task thread used a separate namespace)
			window.threadAutoScroll = window.chatAutoScroll;

			// Large raw tool outputs are inserted cooperatively as adjacent text nodes.
			// Join those nodes before conversion so line matching and Markdown code
			// ranges are evaluated against the complete OUT text across chunk boundaries.
			window.normalizeTaskResultToolOutputTextNodes = function(messageElement) {
				if (!messageElement || !messageElement.querySelectorAll) return;
				var selector = messageElement.matches && messageElement.matches('.stream-tool-body-content')
					? 'pre'
					: '.stream-tool-body-content pre';
				messageElement.querySelectorAll(selector).forEach(function(pre) {
					var text = pre.querySelector ? (pre.querySelector('.stream-tool-text-clip') || pre) : pre;
					if (text.childNodes && text.childNodes.length > 1 && text.normalize) text.normalize();
				});
			};

            // Preserve the rendered workspace on native links and raw fetches too.
            window.chatTaskResultURL = function(encodedTaskId, suffix) {
                var url = new URL('/tasks/' + encodedTaskId + (suffix || ''), window.location.href);
                var scope = new URLSearchParams(window.location.search).get('project_id');
                var selector = document.getElementById('project-selector');
                if (!scope && selector) scope = selector.value;
                if (scope) url.searchParams.set('project_id', scope);
                return url.pathname + url.search;
            };

			// Convert task-creation result metadata to clickable links
			window.convertTaskLinksInMessage = function(messageElement) {
				window.normalizeTaskResultToolOutputTextNodes(messageElement);
				var walker = document.createTreeWalker(messageElement, NodeFilter.SHOW_TEXT, null);
				var nodesToProcess = [];
				var node;
				while (node = walker.nextNode()) {
					var parent = node.parentElement;
					var inCode = !!(parent && parent.closest && parent.closest('code, pre'));
					var inToolOutput = !!(parent && parent.closest && parent.closest('.stream-tool-body-content'));
					if (inCode && !inToolOutput) continue;
					if (node.textContent.includes('[TASK_ID:')) {
						nodesToProcess.push(node);
					}
				}

				nodesToProcess.forEach(function(textNode) {
						var regex = /(?:-[ \t]*)?"([^"\r\n]+)"[ \t]*(?:\(([^)\r\n]+)\)[ \t]*)?\[TASK_ID:([^\]\r\n]+)\]/g;
						var text = textNode.textContent;
						var inToolOutput = !!(textNode.parentElement && textNode.parentElement.closest && textNode.parentElement.closest('.stream-tool-body-content'));
						var inMarkdownFallback = !!(textNode.parentElement && textNode.parentElement.closest && textNode.parentElement.closest('[data-chat-markdown-fallback="true"]'));
						var ranges;
						var matches = [];
						var m;
						while ((m = regex.exec(text)) !== null) {
							if (!m[3] || !m[3].trim()) continue;
							if ((inToolOutput || inMarkdownFallback) && window.isInsideCodeRanges) {
								if (!ranges) ranges = window.codeRanges(text);
								if (window.isInsideCodeRanges(ranges, m.index, m.index + m[0].length)) continue;
							}
							matches.push(m);
						}
						if (matches.length === 0) return;

					var fragment = document.createDocumentFragment();
					var lastIndex = 0;

					matches.forEach(function(match) {
						var fullMatch = match[0], taskTitle = match[1], category = match[2], taskId = match[3];
						var encodedTaskId = encodeURIComponent(taskId.trim());
						var matchStart = match.index;
						if (matchStart > lastIndex) {
							var beforeText = text.substring(lastIndex, matchStart);
							// Strip trailing newline before the task item since the div provides its own line break
							beforeText = beforeText.replace(/\n$/, '');
							if (beforeText) {
								fragment.appendChild(document.createTextNode(beforeText));
							}
						}
						var linkWrapper = document.createElement('div');
						linkWrapper.style.cssText = 'display: flex; align-items: center; flex-wrap: wrap; gap: 0.5rem; padding: 0.25rem 0;';
						// Only add bullet if not already inside a list item (markdown renders - as <li>)
						var insideLi = textNode.parentNode && textNode.parentNode.nodeName === 'LI';
						if (!insideLi) {
							var bullet = document.createElement('span');
							bullet.textContent = '\u2022';
							bullet.style.opacity = '0.5';
							linkWrapper.appendChild(bullet);
						}
							var link = document.createElement('a');
							link.href = window.chatTaskResultURL(encodedTaskId, '?from=chat');
							link.className = inToolOutput
								? 'ov-task-result-link ov-task-result-link--tool cursor-pointer'
								: 'ov-task-result-link cursor-pointer';
							link.textContent = taskTitle;
						link.onclick = function(e) {
                            if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey || e.button !== 0) return;
							e.preventDefault();
							e.stopPropagation();
							window.openVibelyNavigate(link.getAttribute('href')).catch(function(err) { console.error('[chat] Failed to load task detail:', err); });
						};
						linkWrapper.appendChild(link);
						if (category) {
							var catBadge = document.createElement('span');
							catBadge.className = 'badge badge-sm badge-ghost';
							catBadge.textContent = category;
							linkWrapper.appendChild(catBadge);
						}
						if (category && (category === 'backlog' || category === 'pending')) {
							var startBtn = document.createElement('button');
							startBtn.className = 'btn btn-xs ov-task-result-start-btn gap-1';
							startBtn.innerHTML = '<svg xmlns="http://www.w3.org/2000/svg" class="h-3 w-3" viewBox="0 0 20 20" fill="currentColor"><polygon points="6,4 16,10 6,16"/></svg> Start Task';
							startBtn.onclick = function(e) {
								e.preventDefault();
								e.stopPropagation();
								startBtn.disabled = true;
								startBtn.classList.add('btn-disabled');
								startBtn.innerHTML = '<span class="loading loading-spinner loading-xs"></span> Starting...';
								var formData = new URLSearchParams();
								formData.set('category', 'active');
								(window.openVibelyJSON || ((_,path,options) => fetch(path,options)))('category',window.chatTaskResultURL(encodedTaskId, '/category'), {
									method: 'PATCH',
									headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
									body: formData
								},{task_id:taskId.trim()}).then(function(resp) {
									// A rejected start can return 204 with a failure toast.
									var toast = JSON.parse(resp.headers.get('HX-Trigger') || '{}').openvibelyToast;
									if (resp.ok && toast?.status !== 'failed' && toast?.status !== 'error') {
										startBtn.innerHTML = '<svg xmlns="http://www.w3.org/2000/svg" class="h-3 w-3" viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M16.707 5.293a1 1 0 010 1.414l-8 8a1 1 0 01-1.414 0l-4-4a1 1 0 011.414-1.414L8 12.586l7.293-7.293a1 1 0 011.414 0z" clip-rule="evenodd"/></svg> Started';
										startBtn.classList.remove('ov-task-result-start-btn');
										startBtn.classList.add('btn-success');
									} else {
										startBtn.innerHTML = 'Failed';
										startBtn.classList.remove('ov-task-result-start-btn');
										startBtn.classList.add('btn-error');
									}
								}).catch(function() {
									startBtn.innerHTML = 'Failed';
									startBtn.disabled = false;
									startBtn.classList.remove('btn-disabled', 'ov-task-result-start-btn');
									startBtn.classList.add('btn-error');
								});
							};
							linkWrapper.appendChild(startBtn);
						}
						fragment.appendChild(linkWrapper);
						lastIndex = matchStart + fullMatch.length;
					});

					if (lastIndex < text.length) {
						var remaining = text.substring(lastIndex);
						// Style "Attachments copied to tasks:" as a muted info line
						var attMatch = remaining.match(/\n*Attachments copied to tasks:\s*(.*)/);
						if (attMatch) {
							var beforeAtt = remaining.substring(0, remaining.indexOf('Attachments copied to tasks:'));
							if (beforeAtt.trim()) {
								fragment.appendChild(document.createTextNode(beforeAtt));
							}
							var attDiv = document.createElement('div');
							attDiv.className = 'text-xs opacity-60 mt-1';
							attDiv.innerHTML = '<svg xmlns="http://www.w3.org/2000/svg" class="h-3 w-3 inline-block mr-1 -mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15.172 7l-6.586 6.586a2 2 0 102.828 2.828l6.414-6.586a4 4 0 00-5.656-5.656l-6.415 6.585a6 6 0 108.486 8.486L20.5 13"/></svg>';
							attDiv.appendChild(document.createTextNode('Attachments copied: ' + attMatch[1]));
							fragment.appendChild(attDiv);
						} else {
							// Strip leading newline since divs provide their own line breaks
							remaining = remaining.replace(/^\n/, '');
							if (remaining) {
								fragment.appendChild(document.createTextNode(remaining));
							}
						}
					}
					textNode.parentNode.replaceChild(fragment, textNode);
				});
			};

			// Convert task-edit result metadata to clickable links
			window.convertTaskEditLinksInMessage = function(messageElement) {
				window.normalizeTaskResultToolOutputTextNodes(messageElement);
				var walker = document.createTreeWalker(messageElement, NodeFilter.SHOW_TEXT, null);
				var nodesToProcess = [];
				var node;
				while (node = walker.nextNode()) {
					var parent = node.parentElement;
					var inCode = !!(parent && parent.closest && parent.closest('code, pre'));
					var inToolOutput = !!(parent && parent.closest && parent.closest('.stream-tool-body-content'));
					if (inCode && !inToolOutput) continue;
					if (node.textContent.includes('[TASK_EDITED:')) {
						nodesToProcess.push(node);
					}
				}

				nodesToProcess.forEach(function(textNode) {
						var regex = /(?:-[ \t]*)?"([^"\r\n]+)"[ \t]*\(updated:[ \t]*([^)\r\n]+)\)[ \t]*\[TASK_EDITED:([^\]\r\n]+)\]/g;
						var text = textNode.textContent;
						var inToolOutput = !!(textNode.parentElement && textNode.parentElement.closest && textNode.parentElement.closest('.stream-tool-body-content'));
						var inMarkdownFallback = !!(textNode.parentElement && textNode.parentElement.closest && textNode.parentElement.closest('[data-chat-markdown-fallback="true"]'));
						var ranges;
						var matches = [];
						var m;
						while ((m = regex.exec(text)) !== null) {
							if (!m[3] || !m[3].trim()) continue;
							if ((inToolOutput || inMarkdownFallback) && window.isInsideCodeRanges) {
								if (!ranges) ranges = window.codeRanges(text);
								if (window.isInsideCodeRanges(ranges, m.index, m.index + m[0].length)) continue;
							}
							matches.push(m);
						}
						if (matches.length === 0) return;

					var fragment = document.createDocumentFragment();
					var lastIndex = 0;

					matches.forEach(function(match) {
						var fullMatch = match[0], taskTitle = match[1], updatedFields = match[2], taskId = match[3];
						var encodedTaskId = encodeURIComponent(taskId.trim());
						var matchStart = match.index;
						if (matchStart > lastIndex) {
							fragment.appendChild(document.createTextNode(text.substring(lastIndex, matchStart)));
						}
						var linkWrapper = document.createElement('span');
						linkWrapper.innerHTML = '- ';
							var link = document.createElement('a');
							link.href = window.chatTaskResultURL(encodedTaskId, '?from=chat');
							link.className = inToolOutput
								? 'ov-task-result-link ov-task-result-link--tool cursor-pointer'
								: 'ov-task-result-link cursor-pointer';
							link.textContent = '"' + taskTitle + '"';
						link.onclick = function(e) {
                            if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey || e.button !== 0) return;
							e.preventDefault();
							window.openVibelyNavigate(link.getAttribute('href'));
						};
						linkWrapper.appendChild(link);
						linkWrapper.appendChild(document.createTextNode(' (updated: ' + updatedFields + ')'));
						fragment.appendChild(linkWrapper);
						lastIndex = matchStart + fullMatch.length;
					});

					if (lastIndex < text.length) {
						fragment.appendChild(document.createTextNode(text.substring(lastIndex)));
					}
					textNode.parentNode.replaceChild(fragment, textNode);
				});
			};

			window.hideMixtureProgress = function(execId) {
				if (!execId) return;
				var progress = document.getElementById('mixture-progress-' + execId);
				if (progress) progress.classList.add('hidden');
			};

			window.applyMixtureProgress = function(data) {
				if (!data || !data.exec_id) return false;
				var container = document.getElementById('streaming-message-' + data.exec_id);
				if (!container) return false;
				var progress = document.getElementById('mixture-progress-' + data.exec_id);
				if (!progress) {
					progress = document.createElement('div');
					progress.id = 'mixture-progress-' + data.exec_id;
					progress.className = 'mixture-progress hidden mb-2 text-xs opacity-70';
					progress.setAttribute('data-exec-id', data.exec_id);
					progress.setAttribute('role', 'status');
					progress.setAttribute('aria-live', 'polite');
					container.parentNode.insertBefore(progress, container);
				}
				var message = data.message || '';
				if (!message) return false;
				progress.textContent = message;
				progress.classList.remove('hidden');
				return true;
			};

			// ChatScrollTracker tracks whether the user has scrolled away from the bottom
		// using REAL user-interaction signals (wheel/touchmove/keydown/pointerdown).
		// This is critical for very large conversations during streaming because:
		//   - renderStreamingContent() replaces the response DOM as streaming grows.
		//     That can change scrollHeight; the browser clamps scrollTop and
		//     fires a scroll event. A naive "userScrolledUp = !isNearBottom" handler
		//     would interpret the clamp as the user being at the bottom and clear the
		//     scrolled-up flag, undoing the user's scroll-up on every chunk.
		//   - We must only clear userScrolledUp when the user themselves scrolls back
		//     to the bottom. Programmatic / clamp scrolls must not clear the flag.
		//
		// Implementation:
		//   - Interaction signals (wheel, touchmove, keydown of nav keys) mark a
		//     short-lived _userInteracting=true window (250ms).
		//   - Pointer/scrollbar drags stay active from pointerdown until
		//     pointerup/pointercancel/window blur so long scrollbar drags in huge
		//     conversations don't expire mid-drag.
		//   - scroll handler:
		//       user interaction + away from bottom    -> userScrolledUp = true
		//       user interaction + back at bottom      -> userScrolledUp = false
		//       not interacting                        -> preserve flag (don't trust)
		//   - shouldAutoScroll() returns !userScrolledUp. Do NOT AND with
		//     isNearBottom — during innerHTML refresh that creates a clamp-driven
		//     "yes auto-scroll" pulse that yanks the user back down.
			window._chatSendIntentScopeRevisions = window._chatSendIntentScopeRevisions || {};

			function chatSendIntentScopeRevisionKey(scope) {
				return 'scope:' + (scope || '');
			}

			window.getChatSendIntentScopeRevision = function(messagesId, scope) {
				var revisions = window._chatSendIntentScopeRevisions[messagesId] || {};
				return revisions[chatSendIntentScopeRevisionKey(scope)] || 0;
			};

			window.advanceChatSendIntentScopeRevision = function(messagesEl) {
				if (!messagesEl) return 0;
				var messagesId = messagesEl.id || '';
				var scope = messagesEl.getAttribute ? (messagesEl.getAttribute('data-scroll-intent-scope') || '') : '';
				var revisions = window._chatSendIntentScopeRevisions[messagesId] || {};
				var scopeKey = chatSendIntentScopeRevisionKey(scope);
				revisions[scopeKey] = (revisions[scopeKey] || 0) + 1;
				window._chatSendIntentScopeRevisions[messagesId] = revisions;
				return revisions[scopeKey];
			};

			window.ChatScrollTracker = function(element) {
				this.element = element;
				this.userScrolledUp = false;
				this.intentRevision = 0;
				this._userInteracting = false;
				this._pointerInteracting = false;
				this._userInteractTimeout = null;
				this._handlers = {};
				this._init();
			};

		window.ChatScrollTracker.prototype = {
				_init: function() {
					var self = this;
					if (!this.element) return;

					// up is the direction of the user's input when it is known (wheel, touch,
					// navigation keys) and null otherwise (scrollbar drags).
					function markInteracting(event, up) {
						self._userInteracting = true;
						self._interactionUp = up === undefined ? null : up;
						self._interactionScrollTop = self.element.scrollTop;
						self._interactionScrollHeight = self.element.scrollHeight;
						if (self._userInteractTimeout) clearTimeout(self._userInteractTimeout);
						self._userInteractTimeout = setTimeout(function() {
							if (!self._pointerInteracting) self._userInteracting = false;
						}, 250);
					}

				function endPointerInteraction() {
					self._pointerInteracting = false;
					if (self._userInteractTimeout) clearTimeout(self._userInteractTimeout);
					self._userInteractTimeout = setTimeout(function() {
						self._userInteracting = false;
					}, 250);
				}

					this._handlers.wheel = function(event) {
						markInteracting(event, event.deltaY < 0 ? true : (event.deltaY > 0 ? false : null));
					};
					this._handlers.touchstart = function(event) {
						var touch = event.touches && event.touches[0];
						self._touchY = touch ? touch.clientY : null;
					};
					this._handlers.touchmove = function(event) {
						var touch = event.touches && event.touches[0];
						var up = null;
						// A finger moving down the screen scrolls the content up.
						if (touch && self._touchY !== null && self._touchY !== undefined && touch.clientY !== self._touchY) up = touch.clientY > self._touchY;
						if (touch) self._touchY = touch.clientY;
						markInteracting(event, up);
					};
					this._handlers.pointerdown = function(event) {
						self._pointerInteracting = true;
						markInteracting(event);
					};
				this._handlers.pointerup = endPointerInteraction;
				this._handlers.pointercancel = endPointerInteraction;
				this._handlers.blur = endPointerInteraction;
				this._handlers.keydown = function(e) {
					// Treat scroll-navigation keys as user scroll intent.
					// Only count when focus is inside the scroll container or on body
					// (avoids triggering on textarea typing — typing doesn't scroll).
					var k = e.key;
					if (k === 'PageUp' || k === 'PageDown' || k === 'Home' || k === 'End' ||
						k === 'ArrowUp' || k === 'ArrowDown' || k === ' ' || k === 'Spacebar') {
						var t = e.target;
						if (t && (t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.isContentEditable)) return;
						markInteracting(e, k === 'PageUp' || k === 'Home' || k === 'ArrowUp' || (k === ' ' || k === 'Spacebar') && e.shiftKey);
					}
				};

					this._handlers.scroll = function() {
						if (!self.element || !self.element.isConnected) return;
						if (self.element.closest('[data-workspace-hidden="true"], [data-retained-thread]')) return;
						var el = self.element;
						var atBottom = el.scrollHeight - el.scrollTop - el.clientHeight <= 2;
						if (self._userInteracting) {
							// Moving toward newer output never leaves bottom-following: a smooth
							// follow scroll can reach the end after the gesture window expires.
							var followingDown = !self.userScrolledUp && self._interactionUp !== true &&
								el.scrollTop > self._interactionScrollTop;
							// Smooth keyboard/wheel scrolling can outlast the original input
							// event. Extend its lifetime while it is still moving downward,
							// but not for height corrections or a stationary boundary event.
							if (self._interactionUp === false && el.scrollTop > self._interactionScrollTop &&
								el.scrollHeight === self._interactionScrollHeight) {
								if (self._userInteractTimeout) clearTimeout(self._userInteractTimeout);
								self._userInteractTimeout = setTimeout(function() {
									if (!self._pointerInteracting) self._userInteracting = false;
								}, 250);
							}
							self._interactionScrollTop = el.scrollTop;
							self._interactionScrollHeight = el.scrollHeight;
							window._chatScrollIntentRevision = (window._chatScrollIntentRevision || 0) + 1;
							if (window.advanceChatSendIntentScopeRevision) window.advanceChatSendIntentScopeRevision(self.element);
							// Follow again only when the reader reaches the actual end. The wider
							// near-bottom threshold is for UI affordances, not scroll ownership:
							// re-pinning inside it makes layout updates finish the gesture for them.
							self.userScrolledUp = !atBottom && !followingDown;
							self.intentRevision = window._chatScrollIntentRevision;
							if (typeof self.onIntentChange === 'function') self.onIntentChange();
						}
						// Programmatic / clamp scrolls: PRESERVE the flag. Do not clear it
					// just because the viewport happens to be near the bottom after a
					// DOM refresh — that would defeat user scroll-up during streaming.
				};

				this.element.addEventListener('wheel', this._handlers.wheel, { passive: true });
				this.element.addEventListener('touchstart', this._handlers.touchstart, { passive: true });
				this.element.addEventListener('touchmove', this._handlers.touchmove, { passive: true });
				this.element.addEventListener('pointerdown', this._handlers.pointerdown, { passive: true });
				this.element.addEventListener('scroll', this._handlers.scroll, { passive: true });
				// keydown is attached to window so PageUp/PageDown work even when the
				// scroll container isn't focused. pointerup/cancel are also window-level
				// because scrollbar drags can end outside the scroll element.
				window.addEventListener('keydown', this._handlers.keydown);
				window.addEventListener('pointerup', this._handlers.pointerup, { passive: true });
				window.addEventListener('pointercancel', this._handlers.pointercancel, { passive: true });
				window.addEventListener('blur', this._handlers.blur);

				// Initial state based on current viewport position only — no interaction
				// signal yet, so we trust the static layout.
				this.userScrolledUp = !window.chatAutoScroll.isNearBottom(this.element);
			},

			// shouldAutoScroll: only the persisted flag governs auto-scroll. Once the
			// user scrolls up they stay parked there until they themselves scroll back.
				shouldAutoScroll: function() {
					if (this.element && (this.element.hasAttribute('data-prompt-history') || this.element.closest('[data-workspace-hidden="true"]'))) return false;
					if (!this.element) return true;
					// While the user is scrolling up, their scroll event may not have been
					// processed yet; pinning now would undo it. Downward or undirected input
					// still follows new output so a reader returning to the bottom stays pinned.
					return !this.userScrolledUp && !(this._userInteracting && this._interactionUp === true);
				},

				// Re-bind to a new element (e.g. after morph swap replaced :is(#task-thread-messages,[data-thread-role="task-thread-messages"])
			// or #chat-messages). Without this the tracker would hold a detached element
			// whose scrollHeight is 0 -> isNearBottom is always true -> auto-scroll forever.
			rebind: function(newElement) {
				if (!newElement || newElement === this.element) {
					// Same element — but check if it's still attached. If detached, drop it.
					if (this.element && !this.element.isConnected) {
						this.destroy();
						this.element = newElement || null;
						if (this.element) this._init();
					}
					return;
				}
				var prevUserScrolledUp = this.userScrolledUp;
				this.destroy();
				this.element = newElement;
				this._init();
				// Preserve scroll intent across rebind so a morph swap doesn't reset
				// the user's scroll-up.
				this.userScrolledUp = prevUserScrolledUp;
			},

				returnToLatest: function(smooth) {
					this.userScrolledUp = false;
					window._chatScrollIntentRevision = (window._chatScrollIntentRevision || 0) + 1;
					if (window.advanceChatSendIntentScopeRevision) window.advanceChatSendIntentScopeRevision(this.element);
					this.intentRevision = window._chatScrollIntentRevision;
					this._userInteracting = false;
					this._pointerInteracting = false;
					if (this._userInteractTimeout) clearTimeout(this._userInteractTimeout);
					if (typeof this.onIntentChange === 'function') this.onIntentChange();
					if (this.element) window.chatAutoScroll.scrollToBottom(this.element, !!smooth);
				},

				resetOnUserSend: function() {
					this.returnToLatest(false);
				},

			// Rendering promises can settle before the browser dispatches a scroll
			// event. Record movement already made during input before a restore or
			// navigation snapshot can mistake it for a still-pinned viewport. Input
			// inside a nested scroller does not change this element and is ignored.
			flushPendingScrollIntent: function() {
				if (this._userInteracting && this.element &&
					this.element.scrollTop !== this._interactionScrollTop) {
					this._handlers.scroll();
				}
			},

			snapshot: function() {
				this.flushPendingScrollIntent();
				if (!this.element) return { scrollTop: 0, userScrolledUp: false, pinned: true };
				return {
					scrollTop: this.element.scrollTop || 0,
					userScrolledUp: this.userScrolledUp,
					pinned: !this.userScrolledUp
				};
			},

			autoScroll: function() {
				if (this.shouldAutoScroll() && this.element) {
					window.chatAutoScroll.scrollToBottom(this.element, true);
				}
			},

			destroy: function() {
				if (this._userInteractTimeout) clearTimeout(this._userInteractTimeout);
				this._userInteractTimeout = null;
				this._userInteracting = false;
				this._pointerInteracting = false;
				if (this._handlers.keydown) window.removeEventListener('keydown', this._handlers.keydown);
				if (this._handlers.pointerup) window.removeEventListener('pointerup', this._handlers.pointerup);
				if (this._handlers.pointercancel) window.removeEventListener('pointercancel', this._handlers.pointercancel);
				if (this._handlers.blur) window.removeEventListener('blur', this._handlers.blur);
				if (!this.element) return;
				if (this._handlers.scroll) this.element.removeEventListener('scroll', this._handlers.scroll);
				if (this._handlers.wheel) this.element.removeEventListener('wheel', this._handlers.wheel);
				if (this._handlers.touchstart) this.element.removeEventListener('touchstart', this._handlers.touchstart);
				if (this._handlers.touchmove) this.element.removeEventListener('touchmove', this._handlers.touchmove);
				if (this._handlers.pointerdown) this.element.removeEventListener('pointerdown', this._handlers.pointerdown);
			}
		};

			window._chatTranscriptScrollStates = window._chatTranscriptScrollStates || {};

			window.saveChatTranscriptScrollState = function(stateKey, messages, tracker) {
				if (!stateKey || !messages) return null;
				var userScrolledUp = tracker ? !!tracker.userScrolledUp : !window.chatAutoScroll.isNearBottom(messages);
				var intentRevision = tracker ? (tracker.intentRevision || 0) : (window._chatScrollIntentRevision || 0);
				var previous = window._chatTranscriptScrollStates[stateKey] || null;
				if (previous && previous.userScrolledUp && !userScrolledUp && intentRevision <= (previous.intentRevision || 0)) {
					if (tracker) tracker.userScrolledUp = true;
					if (messages.isConnected) messages.scrollTop = Math.max(0, previous.scrollTop || 0);
					return previous;
				}
				var state = tracker && typeof tracker.snapshot === 'function'
					? tracker.snapshot()
					: { scrollTop: messages.scrollTop || 0, userScrolledUp: userScrolledUp, pinned: !userScrolledUp };
				state.intentRevision = intentRevision;
				state.bottomDistance = Math.max(0, (messages.scrollHeight || 0) - (messages.scrollTop || 0) - (messages.clientHeight || 0));
				window._chatTranscriptScrollStates[stateKey] = state;
				return state;
			};

			window.getChatTranscriptScrollState = function(stateKey) {
				return stateKey && window._chatTranscriptScrollStates ? window._chatTranscriptScrollStates[stateKey] || null : null;
			};

			(function() {
				if (window.observeChatTranscriptLayout) return;
				var layouts = new Map();
				// HTMX, cached navigation, and direct DOM replacements all remove views.
				// One document observer releases their layout resources in every path.
				if (window.MutationObserver) {
					new MutationObserver(function(records) {
						if (!records.some(function(record) { return record.removedNodes.length; })) return;
						layouts.forEach(function(cleanup, messages) {
							if (!messages.isConnected) cleanup();
						});
					}).observe(document.documentElement, { childList: true, subtree: true });
				}
				window.observeChatTranscriptLayout = function(options) {
					options = options || {};
					var messages = options.messages;
					if (!messages) return;
					var previous = layouts.get(messages);
					if (previous) previous();
					if (!messages.isConnected) return;
					var reconcileFrame = null, disposed = false;
					var resizeObserver = null, mutationObserver = null;
					var observedChildren = new Set();
					function currentTracker() {
						return typeof options.getTracker === 'function' ? options.getTracker() : options.tracker;
					}
					function reconcilePinnedLayout() {
						if (disposed || reconcileFrame !== null) return;
						reconcileFrame = requestAnimationFrame(function() {
							reconcileFrame = null;
							if (!messages.isConnected || messages.closest('[data-retained-thread]')) return;
							var tracker = currentTracker();
							if (!tracker || !tracker.shouldAutoScroll()) return;
							// Mutations can leave the scroll geometry unchanged. Avoid cancelling
							// an ongoing boundary gesture with a redundant programmatic scroll.
							var bottom = messages.scrollHeight - messages.clientHeight;
							if (bottom - messages.scrollTop > 1) messages.scrollTop = bottom;
							if (options.stateKey) window.saveChatTranscriptScrollState(options.stateKey, messages, tracker);
						});
					}
					function observeTranscriptChildren() {
						var children = new Set(messages.querySelectorAll(':scope > [data-execution-pair="true"], :scope > [data-transcript-layout-root="true"]'));
						observedChildren.forEach(function(child) {
							if (!children.has(child)) resizeObserver.unobserve(child);
						});
						children.forEach(function(child) {
							if (!observedChildren.has(child)) resizeObserver.observe(child);
						});
						observedChildren = children;
					}
					if (window.ResizeObserver) {
						resizeObserver = new ResizeObserver(reconcilePinnedLayout);
						resizeObserver.observe(messages);
						observeTranscriptChildren();
						messages._chatTranscriptResizeObserver = resizeObserver;
					}
					if (window.MutationObserver) {
						mutationObserver = new MutationObserver(function() {
							if (disposed) return;
							if (resizeObserver) observeTranscriptChildren();
							reconcilePinnedLayout();
						});
						mutationObserver.observe(messages, { childList: true, subtree: true });
						messages._chatTranscriptMutationObserver = mutationObserver;
					}
					var tracker = currentTracker();
					function saveIntent() {
						if (options.stateKey) window.saveChatTranscriptScrollState(options.stateKey, messages, tracker);
					}
					if (tracker) tracker.onIntentChange = saveIntent;
					function cleanup() {
						if (disposed) return;
						disposed = true;
						if (reconcileFrame !== null) cancelAnimationFrame(reconcileFrame);
						if (resizeObserver) resizeObserver.disconnect();
						if (mutationObserver) mutationObserver.disconnect();
						observedChildren.clear();
						delete messages._chatTranscriptResizeObserver;
						delete messages._chatTranscriptMutationObserver;
						if (tracker && tracker.onIntentChange === saveIntent) tracker.onIntentChange = null;
						layouts.delete(messages);
					}
					layouts.set(messages, cleanup);
					if (document.fonts && document.fonts.ready) {
						document.fonts.ready.then(reconcilePinnedLayout, reconcilePinnedLayout);
					}
				};
			})();


				function revealPreparedEarlierPairs(container) {
					container.querySelectorAll('[data-earlier-pending-visibility]').forEach(function(pair) {
						pair.style.visibility = pair.dataset.earlierPendingVisibility;
						delete pair.dataset.earlierPendingVisibility;
					});
				}
				window.initChatEarlierLoader = function(containerOrID) {			var container = typeof containerOrID === 'string' ? document.getElementById(containerOrID) : containerOrID;
				if (!container) return;
				// History snapshots can be saved mid-hydration. Their DOM has no
				// live paging transaction to release these temporary overrides.
				if (!container._earlierAnchor) revealPreparedEarlierPairs(container);
				if (container.dataset.earlierLoaderBound === 'true') return;			container.dataset.earlierLoaderBound = 'true';

			function setEarlierLoaderBusy(loader, busy) {
				if (!loader) return;
				loader.dataset.loading = busy ? 'true' : 'false';
				var idle = loader.querySelector('[data-earlier-loader-idle]');
				var busyEl = loader.querySelector('[data-earlier-loader-busy]');
				if (idle) idle.classList.toggle('hidden', busy);
				if (busyEl) busyEl.classList.toggle('hidden', !busy);
			}

			function recoverIdleEarlierRequest() {
				if (container.dataset.earlierAnchorRestoring === 'true') return false;
				if (container.dataset.earlierRequestLoading !== 'true') return true;
				var busyLoader = container.querySelector('[data-earlier-loader="true"][data-loading="true"]');
				if (busyLoader) return false;
				container.dataset.earlierRequestLoading = 'false';
				return true;
			}

			function resetGestureForNewUserIntent() {
				if (!recoverIdleEarlierRequest()) return false;
				container.dataset.earlierGestureLocked = 'false';
				return true;
			}

			function maybeLoadEarlier() {
				var loader = container.querySelector('[data-earlier-loader="true"]');
				if (!loader || loader.dataset.loading === 'true') return;
				if (container.dataset.earlierRequestLoading === 'true') return;
				if (container.dataset.earlierGestureLocked === 'true') return;
				if (container.scrollTop > 12) return;
				container.dataset.earlierGestureLocked = 'true';
				container.dataset.earlierRequestLoading = 'true';
				if (window.prepareChatEarlierSwap) window.prepareChatEarlierSwap(loader);
				setEarlierLoaderBusy(loader, true);
				loader.dispatchEvent(new CustomEvent('ov:load-earlier', { bubbles: true }));
			}

			container.addEventListener('scroll', function() {
				if (container.dataset.earlierAnchorRestoring === 'true') return;
				// Hydration scrolls the hidden transcript; that is not a request for older messages.
				if (container.hasAttribute('data-transcript-hydrating')) return;
				if (container.scrollTop > 12) {
					resetGestureForNewUserIntent();
					return;
				}
				maybeLoadEarlier();
			}, { passive: true });
			container.addEventListener('wheel', function(event) {
				if (event.deltaY < 0) {
					// Continued upward input can request the next page once the previous
					// request and anchor restoration finish; no gesture pause is required.
					if (!resetGestureForNewUserIntent()) return;
					maybeLoadEarlier();
				}
			}, { passive: true });
			container.addEventListener('touchstart', function(event) {
				if (event.touches && event.touches.length > 0) {
					container.dataset.earlierTouchY = String(event.touches[0].clientY);
					resetGestureForNewUserIntent();
				}
			}, { passive: true });
			container.addEventListener('touchmove', function(event) {
				var startY = parseFloat(container.dataset.earlierTouchY || '0') || 0;
				if (event.touches && event.touches.length > 0 && event.touches[0].clientY > startY + 4) {
					if (!resetGestureForNewUserIntent()) return;
					maybeLoadEarlier();
				}
			}, { passive: true });
				if (window.bindChatEarlierKeyboardLoader) window.bindChatEarlierKeyboardLoader();
				if (window.bindChatEarlierHTMXLifecycle) window.bindChatEarlierHTMXLifecycle();
			};
			window.bindChatEarlierKeyboardLoader = function() {
				if (window._chatEarlierKeyboardLoaderBound) return;
				window._chatEarlierKeyboardLoaderBound = true;
				document.addEventListener('keydown', function(event) {
					if (!['ArrowUp', 'PageUp', 'Home'].includes(event.key)) return;
					if (event.repeat) return;
					if (event.defaultPrevented || event.isComposing) return;
					var target = event.target;
					if (target.isContentEditable || target.closest?.('input, textarea, select, form[data-input-id]')) return;
					document.querySelectorAll('[data-earlier-loader-bound="true"]').forEach(function(container) {
						if (target !== document && target !== document.body && target !== document.documentElement && !container.contains(target)) return;
						if (container.closest('[hidden], [inert], [data-workspace-hidden="true"], [data-transcript-hydrating]') || !container.getClientRects().length) return;
						var owner = window.taskWorkspaceFor?.(container);
						if (owner && owner !== window.taskWorkspace) return;
						if (container.dataset.earlierLoaderBound !== 'true' || container.scrollTop > 12 || container.dataset.earlierAnchorRestoring === 'true') return;
						if (container.dataset.earlierRequestLoading === 'true' && container.querySelector('[data-earlier-loader="true"][data-loading="true"]')) return;
						container.dataset.earlierRequestLoading = 'false';
						container.dataset.earlierGestureLocked = 'false';
						var loader = container.querySelector('[data-earlier-loader="true"]');
						if (!loader || loader.dataset.loading === 'true') return;
						if (container.dataset.earlierGestureLocked === 'true') return;
						container.dataset.earlierGestureLocked = 'true';
						container.dataset.earlierRequestLoading = 'true';
						if (window.prepareChatEarlierSwap) window.prepareChatEarlierSwap(loader);
						loader.dataset.loading = 'true';
						var idle = loader.querySelector('[data-earlier-loader-idle]');
						var busyEl = loader.querySelector('[data-earlier-loader-busy]');
						if (idle) idle.classList.add('hidden');
						if (busyEl) busyEl.classList.remove('hidden');
						loader.dispatchEvent(new CustomEvent('ov:load-earlier', { bubbles: true }));
					});
				});
			};
			function getEarlierContainerForElement(element) {
				if (!element || !element.getAttribute) return null;
				var containerID = element.getAttribute('data-container-id') || '';
				var container = containerID ? document.getElementById(containerID) : null;
				if (!container && element.closest) container = element.closest('[data-earlier-loader-bound="true"]');
				return container;
			}

			function getFirstVisibleExecutionPair(container) {
				var pairs = Array.prototype.slice.call(container.querySelectorAll(':scope > [data-execution-pair="true"]'));
				var containerTop = container.getBoundingClientRect().top;
				var containerBottom = container.getBoundingClientRect().bottom;
				for (var i = 0; i < pairs.length; i++) {
					var rect = pairs[i].getBoundingClientRect();
					if (rect.bottom > containerTop + 1 && rect.top < containerBottom - 1) return { pair: pairs[i], offset: rect.top - containerTop };
				}
				return null;
			}

			window.prepareChatEarlierSwap = function(loader) {
				var container = getEarlierContainerForElement(loader);
				if (!container || container._earlierAnchor) return;
				var anchor = getFirstVisibleExecutionPair(container);
				var tracker = container.id ? window['scrollTracker_' + container.id] : null;
				container._earlierAnchor = {
					pair: anchor && anchor.pair,
					position: anchor ? anchor.offset + container.scrollTop : container.scrollHeight,
					intentRevision: tracker ? tracker.intentRevision : 0,
					existingPairs: new Set(container.querySelectorAll(':scope > [data-execution-pair="true"]')),
					overflowAnchor: container.style.overflowAnchor
				};
				// Own compensation for this transaction; native anchoring must not
				// apply the same prepend delta a second time.
				container.style.overflowAnchor = 'none';
				rememberChatEarlierLayout(container);
			};

			function chatEarlierHasViewport(container) {
				return container.isConnected && container.clientHeight > 0 && container.clientWidth > 0 && container.getClientRects().length > 0;
			}

			function rememberChatEarlierLayout(container) {
				var anchor = container._earlierAnchor;
				var top = container.getBoundingClientRect().top;
				anchor.scrollTop = container.scrollTop;
				anchor.rows = Array.prototype.map.call(container.querySelectorAll(':scope > [data-execution-pair="true"]'), function(pair) {
					var rect = pair.getBoundingClientRect();
					return { pair: pair, top: rect.top - top + container.scrollTop, bottom: rect.bottom - top + container.scrollTop };
				});
			}

			// Virtual rows preserve the reader themselves. Rebase the paging transaction
			// after that compensation so its observer does not apply the same delta again.
			window.acknowledgeChatEarlierLayout = function(container) {
				var anchor = container._earlierAnchor;
				if (!anchor || !chatEarlierHasViewport(container)) return;
				anchor.position = anchor.pair && anchor.pair.isConnected
					? anchor.pair.getBoundingClientRect().top - container.getBoundingClientRect().top + container.scrollTop
					: container.scrollHeight;
				rememberChatEarlierLayout(container);
			};

			function compensateChatEarlierLayout(container) {
				var anchor = container._earlierAnchor;
				if (!anchor || !container.isConnected) return;
				if (!chatEarlierHasViewport(container)) { anchor.hidden = true; return; }
				var beforeCompensation = container.scrollTop;
				// display:none can clamp scrollTop to zero. That is not new reader
				// intent: resume from the last visible layout before applying growth.
				if (anchor.hidden) {
					container.scrollTop = anchor.scrollTop;
					anchor.hidden = false;
				}
				// Scroll events are queued: rendering may already have resized the DOM.
				// Select the reader's new row using the last compensated layout, then
				// measure that row's movement. Selecting from the resized DOM loses
				// growth above it; compensating the old row includes growth below it.
				if (container.scrollTop !== anchor.scrollTop) {
					var visibleRows = anchor.rows.filter(function(row) {
						return row.pair.isConnected && row.bottom > container.scrollTop + 1 && row.top < container.scrollTop + container.clientHeight - 1;
					});
					// Do not switch to the just-inserted execution merely because
					// its estimated tail enters the top of the viewport. Keep the
					// execution being read until it actually leaves the viewport.
					var row = visibleRows.find(function(row) { return row.pair === anchor.pair; }) || visibleRows[0];
					if (row) {
						anchor.pair = row.pair;
						anchor.position = row.top;
					}
				}
				var tracker = container.id ? window['scrollTracker_' + container.id] : null;
				var position = anchor.pair && anchor.pair.isConnected
					? anchor.pair.getBoundingClientRect().top - container.getBoundingClientRect().top + container.scrollTop
					: container.scrollHeight;
				// Apply only layout movement above the reader, retaining all wheel,
				// touch and scrollbar movement made while the request was pending.
				// An explicit return to latest (including send) still takes precedence.
				if (tracker && tracker.intentRevision !== anchor.intentRevision && tracker.shouldAutoScroll()) {
					window.chatAutoScroll.scrollToBottom(container, false);
				} else {
					container.scrollTop += position - anchor.position;
				}
				anchor.position = position;
				rememberChatEarlierLayout(container);
				if (container.scrollTop !== beforeCompensation && window.rebaseChatVirtualScroll) window.rebaseChatVirtualScroll(container);
			}

			window.compensateChatEarlierLayout = compensateChatEarlierLayout;

			function setAllEarlierLoadersIdle(container) {
				container.querySelectorAll('[data-earlier-loader="true"]').forEach(function(loader) {
					loader.dataset.loading = 'false';
					var idle = loader.querySelector('[data-earlier-loader-idle]');
					var busyEl = loader.querySelector('[data-earlier-loader-busy]');
					if (idle) idle.classList.remove('hidden');
					if (busyEl) busyEl.classList.add('hidden');
				});
			}

			window.finishChatEarlierRequest = function(swapped) {
				var container = getEarlierContainerForElement(swapped);
				if (!container) return;
				container.dataset.earlierRequestLoading = 'false';
				clearChatEarlierRestoreState(container);
				setAllEarlierLoadersIdle(container);
			};

			window.afterChatEarlierSwap = function(swapped) {
				var container = getEarlierContainerForElement(swapped);
				if (!container) return;
				if (container._earlierAnchor && container._earlierAnchor.started) return;
				if (container._earlierAnchor) {
					container._earlierAnchor.started = true;
					// New executions arrive as empty shells. Keep only those shells
					// hidden until row models and the visible window are ready; the
					// conversation already being read must remain visible throughout.
					Array.from(container.querySelectorAll(':scope > [data-execution-pair="true"]')).filter(function(pair) {
						return !container._earlierAnchor.existingPairs.has(pair);
					}).forEach(function(pair) {
						pair.dataset.earlierPendingVisibility = pair.style.visibility;
						pair.style.visibility = 'hidden';
					});
				}
				container.dataset.earlierAnchorRestoring = 'true';
				compensateChatEarlierLayout(container);
				var anchor = container._earlierAnchor;
				if (anchor && !anchor.onScroll) {
					anchor.onScroll = function() {
						compensateChatEarlierLayout(container);
					};
					container.addEventListener('scroll', anchor.onScroll, { passive: true });
				}
				if (anchor && !anchor.observer && window.ResizeObserver) {
					anchor.observer = new ResizeObserver(function() { compensateChatEarlierLayout(container); });
					Array.prototype.forEach.call(container.children, function(child) { anchor.observer.observe(child); });
				}
				setAllEarlierLoadersIdle(container);
				if (window.htmx) htmx.process(container);
					var hydrationPromise = null;
					if (window.applyChatBubbleTransforms) hydrationPromise = window.applyChatBubbleTransforms(container);
					else if (window.cleanAssistantMessages) hydrationPromise = window.cleanAssistantMessages(container);
					container._chatEarlierHydrationPromise = Promise.resolve(hydrationPromise).catch(function() { return false; });
				if (window._initThreadStreaming) window._initThreadStreaming();
				compensateChatEarlierLayout(container);
			};

			window.bindChatEarlierHTMXLifecycle = function() {
				if (window._chatEarlierHTMXLifecycleBound) return;
				window._chatEarlierHTMXLifecycleBound = true;
				function requestLoader(event) {
					var detail = event.detail || {};
					// outerHTML dispatches swap/settle on the inserted rows. The final
					// page has no new loader, but target still identifies the old one.
					var target = detail.target;
					if (target && target.matches && target.matches('[data-earlier-loader="true"]')) return target;
					var element = detail.elt;
					return element && element.matches && element.matches('[data-earlier-loader="true"]') ? element : null;
				}
				document.body.addEventListener('htmx:beforeRequest', function(event) {
					var loader = event.detail && event.detail.elt;
					if (!loader || !loader.matches || !loader.matches('[data-earlier-loader="true"]')) return;
					loader._earlierSwapHandled = false;
					loader._earlierSettleHandled = false;
					if (window.prepareChatEarlierSwap) window.prepareChatEarlierSwap(loader);
				});
				document.body.addEventListener('htmx:afterSwap', function(event) {
					var loader = requestLoader(event);
					if (!loader || loader._earlierSwapHandled) return;
					loader._earlierSwapHandled = true;
					if (window.afterChatEarlierSwap) window.afterChatEarlierSwap(loader);
				});
				document.body.addEventListener('htmx:afterSettle', function(event) {
					var loader = requestLoader(event);
					if (!loader || loader._earlierSettleHandled) return;
					loader._earlierSettleHandled = true;
					var container = getEarlierContainerForElement(loader);
					if (window.restoreChatEarlierScroll) window.restoreChatEarlierScroll(container);
				});
			};

			function clearChatEarlierRestoreState(container) {
				var anchor = container._earlierAnchor;
				if (anchor) {
					revealPreparedEarlierPairs(container);
					if (anchor.observer) anchor.observer.disconnect();
					if (anchor.onScroll) container.removeEventListener('scroll', anchor.onScroll);
					container.style.overflowAnchor = anchor.overflowAnchor;
					delete container._earlierAnchor;
				}
				container.dataset.earlierAnchorRestoring = 'false';
				container.dataset.earlierRequestLoading = 'false';
			}

			window.restoreChatEarlierScroll = function(container) {
				if (!container || !container._earlierAnchor) return;
				var anchor = container._earlierAnchor;
				if (anchor.restorePromise) return anchor.restorePromise;
				var hydrationPromise = container._chatEarlierHydrationPromise || Promise.resolve();
				anchor.restorePromise = (async function() {
					await hydrationPromise;
					// Older history can arrive while Changes hides the transcript. Retain
					// the anchor until there is real geometry, including if it hides again
					// while visible rows are being rendered.
					while (container.isConnected && container._earlierAnchor === anchor) {
						if (!chatEarlierHasViewport(container)) anchor.hidden = true;
						if (window.waitForChatTranscriptViewport && !await window.waitForChatTranscriptViewport(container)) break;
						if (container._earlierAnchor !== anchor) return;
						if (!chatEarlierHasViewport(container)) break;
						compensateChatEarlierLayout(container);
						if (window.renderVisibleChatRows) await window.renderVisibleChatRows(container);
						await new Promise(function(resolve) { requestAnimationFrame(resolve); });
						if (container._earlierAnchor !== anchor) return;
						if (!chatEarlierHasViewport(container)) continue;
						compensateChatEarlierLayout(container);
						delete container._chatEarlierHydrationPromise;
						clearChatEarlierRestoreState(container);
						return;
					}
					if (!container.isConnected && container._earlierAnchor === anchor) {
						delete container._chatEarlierHydrationPromise;
						clearChatEarlierRestoreState(container);
					}
				})();
				return anchor.restorePromise;
			};

				window.pruneChatExecutionWindow = function(containerOrID) {
				var container = typeof containerOrID === 'string' ? document.getElementById(containerOrID) : containerOrID;
				if (!container || container.hasAttribute('data-prompt-history')) return;
				var limit = parseInt(container.getAttribute('data-window-limit') || '0', 10) || 0;
				if (limit <= 0) return;
				var pairs = Array.prototype.slice.call(container.querySelectorAll(':scope > [data-execution-pair="true"]'));
				var pruned = false;
				while (pairs.length > limit) {
					var removed = pairs.shift();
					if (removed && removed.parentNode === container) {
						removed.remove();
						pruned = true;
					}
				}
				var first = container.querySelector(':scope > [data-execution-pair="true"]');
				var loader = container.querySelector('[data-earlier-loader="true"]');
				if (!loader && pruned && first) {
					var baseURL = container.getAttribute('data-earlier-url-base') || '';
					if (baseURL) {
						loader = document.createElement('div');
						loader.id = container.id + '-earlier-loader';
						loader.className = 'py-2 text-center text-xs opacity-60';
						loader.setAttribute('data-earlier-loader', 'true');
						loader.setAttribute('data-container-id', container.id);
						loader.setAttribute('data-window-limit', String(limit));
						loader.setAttribute('hx-get', baseURL);
						loader.setAttribute('hx-trigger', 'ov:load-earlier');
						loader.setAttribute('hx-target', '#' + container.id + '-earlier-loader');
						loader.setAttribute('hx-swap', 'outerHTML show:none');
						loader.setAttribute('hx-on::before-request', 'window.prepareChatEarlierSwap && window.prepareChatEarlierSwap(this)');
						loader.setAttribute('hx-on::after-swap', 'window.afterChatEarlierSwap && window.afterChatEarlierSwap(this)');
						loader.setAttribute('hx-on::after-request', 'if (event.detail && !event.detail.successful && window.finishChatEarlierRequest) window.finishChatEarlierRequest(this)');
						loader.innerHTML = '<span data-earlier-loader-idle>Scroll up to load earlier messages</span><span data-earlier-loader-busy class="hidden"><span class="loading loading-spinner loading-xs align-middle mr-2"></span>Loading earlier messages...</span>';
						container.insertBefore(loader, container.firstChild);
					}
				}
				if (first && loader) {
					var execID = first.getAttribute('data-exec-id');
					var hxGet = loader.getAttribute('hx-get') || '';
					if (execID && hxGet) {
						try {
							var url = new URL(hxGet, window.location.origin);
							url.searchParams.set('before', execID);
							loader.setAttribute('hx-get', url.pathname + url.search);
							// HTMX captures the URL when processing the element. Register only
							// after setting the cursor, and reprocess when that cursor advances.
							if (window.htmx) htmx.process(loader);
						} catch (e) {}
					}
				}
			};

		// resolveScrollTracker returns a tracker for `messagesEl`, creating one or
		// rebinding the existing keyed tracker if the element changed (e.g. after a
		// morph swap). This is the single entry point streaming code should use to
		// avoid stale-element bugs that "freeze" smart scrolling until refresh.
			window.resolveScrollTracker = function(trackerKey, messagesEl) {
				if (!trackerKey || !messagesEl || !window.ChatScrollTracker) return null;
				var owner = messagesEl.closest && (messagesEl.closest(':is(#task-detail-content,[id^=task-detail-content--])') || messagesEl.closest(':is(#task-thread-view,[data-task-thread-view])'));
                if (owner && messagesEl.matches('[data-thread-role="task-thread-messages"]')) trackerKey = 'scrollTracker_task-thread-messages';
                var registry = owner ? (owner._scrollTrackers || (owner._scrollTrackers = {})) : window;
                var existing = registry[trackerKey];
				if (!existing) {
					registry[trackerKey] = new window.ChatScrollTracker(messagesEl);
                    return registry[trackerKey];
				}
				// Detect stale (detached or replaced) element and rebind.
				if (existing.element !== messagesEl || !existing.element || !existing.element.isConnected) {
					existing.rebind(messagesEl);
				}
				return existing;
			};

			window._chatLatestMessageControllers = window._chatLatestMessageControllers || {};

			window.installChatLatestMessageButtons = function() {
				var mounted = {};
				document.querySelectorAll('[data-chat-latest-message]').forEach(function(button) {
					var messagesID = button.getAttribute('data-messages-id') || '';
					var trackerKey = button.getAttribute('data-tracker-key') || '';
					var owner = button.closest(':is(#task-thread-view,[data-task-thread-view]), #chat-page-root');
                    var messages = messagesID ? (owner ? owner.querySelector('[id="' + CSS.escape(messagesID) + '"]') : document.getElementById(messagesID)) : null;
					if (!messagesID || !messages || !trackerKey) return;
					var controllerID = messagesID + ':' + (messages.getAttribute('data-scroll-intent-scope') || '');
                    mounted[controllerID] = true;
					var existing = window._chatLatestMessageControllers[controllerID];
					if (existing && existing.button === button && existing.messages === messages) {
						existing.update();
						return;
					}
					if (existing) existing.destroy();

					var frame = null;
					var resizeObserver = null;
					var mutationObserver = null;
					function tracker() {
						return window.resolveScrollTracker ? window.resolveScrollTracker(trackerKey, messages) : window[trackerKey];
					}
					function update() {
						if (!button.isConnected || !messages.isConnected || !window.chatAutoScroll) return;
						var currentTracker = tracker();
						var show = messages.hasAttribute('data-prompt-history') || (!window.chatAutoScroll.isNearBottom(messages) && (!currentTracker || !currentTracker.shouldAutoScroll()));
						button.hidden = !show;
						button.classList.toggle('hidden', !show);
					}
					function scheduleUpdate() {
						if (frame !== null) return;
						frame = requestAnimationFrame(function() { frame = null; update(); });
					}
					function onClick() {
						if (window.resumePromptHistoryLatest?.(messages)) return;
						var currentTracker = tracker();
						if (currentTracker && currentTracker.returnToLatest) currentTracker.returnToLatest(false);
						else window.chatAutoScroll.scrollToBottom(messages, false);
						update();
					}
					messages.addEventListener('scroll', scheduleUpdate, {passive: true});
					button.addEventListener('click', onClick);
					if (window.ResizeObserver) {
						resizeObserver = new ResizeObserver(scheduleUpdate);
						resizeObserver.observe(messages);
						for (var row of messages.children) resizeObserver.observe(row);
					}
					if (window.MutationObserver) {
						mutationObserver = new MutationObserver(function(records) {
							if (resizeObserver) for (var record of records) {
								if (record.target !== messages) continue;
								for (var row of record.removedNodes) if (row.nodeType === 1) resizeObserver.unobserve(row);
								for (var row of record.addedNodes) if (row.nodeType === 1) resizeObserver.observe(row);
							}
							scheduleUpdate();
						});
						mutationObserver.observe(messages, {childList: true, subtree: true, characterData: true});
					}
					var controller = {
						button: button,
						messages: messages,
						update: update,
						destroy: function() {
							messages.removeEventListener('scroll', scheduleUpdate);
							button.removeEventListener('click', onClick);
							if (resizeObserver) resizeObserver.disconnect();
							if (mutationObserver) mutationObserver.disconnect();
							if (frame !== null) cancelAnimationFrame(frame);
						}
					};
					window._chatLatestMessageControllers[controllerID] = controller;
					update();
				});
				Object.keys(window._chatLatestMessageControllers).forEach(function(messagesID) {
					if (mounted[messagesID]) return;
					var controller = window._chatLatestMessageControllers[messagesID];
					controller.destroy();
					delete window._chatLatestMessageControllers[messagesID];
				});
			};

			if (!window._chatLatestMessageLifecycleBound) {
				window._chatLatestMessageLifecycleBound = true;
				document.addEventListener('htmx:afterSettle', window.installChatLatestMessageButtons);
				document.addEventListener('htmx:historyRestore', function() { setTimeout(window.installChatLatestMessageButtons, 0); });
			}
			setTimeout(window.installChatLatestMessageButtons, 0);

					window._chatSendScrollIntents = window._chatSendScrollIntents || {};

				function chatSendScrollIntentScopeKey(scope) {
					return 'scope:' + (scope || '');
				}

                function messagesForScrollScope(messagesID, scope) {
                    if (typeof scope !== 'string') return document.getElementById(messagesID);
                    return Array.from(document.querySelectorAll('[id="' + CSS.escape(messagesID) + '"]')).find(function(messages) {
                        return (messages.getAttribute('data-scroll-intent-scope') || '') === scope;
                    }) || null;
                }

				window.markChatSendScrollIntent = function(formOrMessagesId, explicitScope) {
					var messagesId = '';
					var intentScope = typeof explicitScope === 'string' ? explicitScope : '';
					if (typeof formOrMessagesId === 'string') {
						messagesId = formOrMessagesId;
					} else if (formOrMessagesId && formOrMessagesId.getAttribute) {
						var target = formOrMessagesId.getAttribute('hx-target') || '';
						messagesId = target.charAt(0) === '#' ? target.substring(1) : target;
						if (typeof explicitScope !== 'string') intentScope = formOrMessagesId.getAttribute('data-scroll-intent-scope') || '';
					}
					if (!messagesId) return;
					var messagesEl = messagesForScrollScope(messagesId, intentScope || explicitScope);
					var mountedScope = messagesEl && messagesEl.getAttribute
						? (messagesEl.getAttribute('data-scroll-intent-scope') || '')
						: '';
					if (typeof explicitScope !== 'string' && !intentScope && messagesEl) {
						intentScope = mountedScope;
					}
					var scopedIntents = window._chatSendScrollIntents[messagesId] || {};
					var scopeKey = chatSendScrollIntentScopeKey(intentScope);
					if (messagesEl && intentScope !== mountedScope) {
						scopedIntents[scopeKey] = { scopeRevision: null, scope: intentScope };
						window._chatSendScrollIntents[messagesId] = scopedIntents;
						return;
					}
					var trackerKey = 'scrollTracker_' + messagesId;
					var tracker = window.resolveScrollTracker ? window.resolveScrollTracker(trackerKey, messagesEl) : window[trackerKey];
					if (tracker && tracker.resetOnUserSend) tracker.resetOnUserSend();
					scopedIntents[scopeKey] = {
						scopeRevision: window.getChatSendIntentScopeRevision ? window.getChatSendIntentScopeRevision(messagesId, intentScope) : 0,
						scope: intentScope
					};
					window._chatSendScrollIntents[messagesId] = scopedIntents;
				};

				window.hasChatSendScrollIntent = function(messagesId, explicitScope) {
					if (!messagesId || !window._chatSendScrollIntents) return false;
					var messagesEl = messagesForScrollScope(messagesId, explicitScope);
					var mountedScope = messagesEl && messagesEl.getAttribute
						? (messagesEl.getAttribute('data-scroll-intent-scope') || '')
						: '';
					var currentScope = typeof explicitScope === 'string' ? explicitScope : mountedScope;
					if (messagesEl && currentScope !== mountedScope) return false;
					var scopedIntents = window._chatSendScrollIntents[messagesId];
					var intent = scopedIntents && scopedIntents[chatSendScrollIntentScopeKey(currentScope)];
					if (!intent) return false;
					var trackerKey = 'scrollTracker_' + messagesId;
					var tracker = window.resolveScrollTracker ? window.resolveScrollTracker(trackerKey, messagesEl) : window[trackerKey];
					var scopeRevision = window.getChatSendIntentScopeRevision ? window.getChatSendIntentScopeRevision(messagesId, currentScope) : 0;
					if (tracker && intent.scopeRevision === null) intent.scopeRevision = scopeRevision;
					return !tracker || scopeRevision === intent.scopeRevision;
				};

				window.consumeChatSendScrollIntent = function(messagesId, explicitScope) {
					var messagesEl = messagesForScrollScope(messagesId, explicitScope);
					var currentScope = typeof explicitScope === 'string'
						? explicitScope
						: (messagesEl && messagesEl.getAttribute ? (messagesEl.getAttribute('data-scroll-intent-scope') || '') : '');
					var isCurrent = window.hasChatSendScrollIntent(messagesId, currentScope);
					var scopedIntents = messagesId && window._chatSendScrollIntents ? window._chatSendScrollIntents[messagesId] : null;
					if (scopedIntents) {
						delete scopedIntents[chatSendScrollIntentScopeKey(currentScope)];
						if (Object.keys(scopedIntents).length === 0) delete window._chatSendScrollIntents[messagesId];
					}
					return isCurrent;
				};

				window.initializeChatTranscriptScrollState = function(options) {
					options = options || {};
					var messages = options.messages;
					var tracker = options.tracker;
					if (!messages) return { sentByUser: false, restoredScrollState: false, userScrolledUp: false };
					var sentByUser = window.consumeChatSendScrollIntent
						? window.consumeChatSendScrollIntent(messages.id || '', options.scope)
						: false;
					if (sentByUser) {
						if (tracker && tracker.resetOnUserSend) tracker.resetOnUserSend();
						else if (window.chatAutoScroll) window.chatAutoScroll.scrollToBottom(messages, false);
						return { sentByUser: true, restoredScrollState: false, userScrolledUp: false };
					}
					var state = options.state;
					if (state) {
						messages.scrollTop = state.userScrolledUp ? (state.scrollTop || 0) : messages.scrollHeight;
						if (tracker) tracker.userScrolledUp = !!state.userScrolledUp;
						return { sentByUser: false, restoredScrollState: true, userScrolledUp: !!state.userScrolledUp };
					}
					if (window.chatAutoScroll) window.chatAutoScroll.scrollToBottom(messages, false);
					if (tracker) tracker.userScrolledUp = false;
					return { sentByUser: false, restoredScrollState: false, userScrolledUp: false };
				};

				window.scrollChatToBottomAfterLayout = function(messagesEl, smooth) {
					if (!messagesEl || !window.chatAutoScroll) return;
					requestAnimationFrame(function() {
						requestAnimationFrame(function() {
							var liveMessages = messagesEl;
							if (liveMessages !== messagesEl || !messagesEl.isConnected) return;
							var tracker = window.resolveScrollTracker('scrollTracker_' + messagesEl.id, messagesEl);
							if (tracker && !tracker.shouldAutoScroll()) return;
							if (liveMessages && window.chatAutoScroll) {
								window.chatAutoScroll.scrollToBottom(liveMessages, !!smooth);
							}
						});
					});
				};

				window.bindAttachmentImageSmartScroll = function(messagesEl, trackerKey, trackerFallback) {
					if (!messagesEl || !window.chatAutoScroll) return;
					var messagesId = messagesEl.id || '';
					var hasSendIntent = window.hasChatSendScrollIntent(messagesId, messagesEl.getAttribute('data-scroll-intent-scope') || '');
					var images = messagesEl.querySelectorAll('img[data-chat-attachment-image="true"]');
					images.forEach(function(img) {
						if (img.dataset.smartScrollBound === 'true') return;
						img.dataset.smartScrollBound = 'true';
						var shouldScroll = false;
						function snapshotPinnedState() {
							var liveMessages = messagesEl;
							if (messagesEl.id) {
								var resolved = img.closest('[data-chat-transcript], :is(#task-thread-messages,[data-thread-role="task-thread-messages"]), #chat-messages');
								if (resolved) liveMessages = resolved;
							}
							var tracker = trackerKey && window.resolveScrollTracker ? window.resolveScrollTracker(trackerKey, liveMessages) : trackerFallback;
							if (hasSendIntent && tracker) tracker.userScrolledUp = false;
							shouldScroll = hasSendIntent || !tracker || tracker.shouldAutoScroll();
						}
						function scrollAfterImageLayout() {
							if (!shouldScroll) return;
							var liveMessages = messagesEl;
							if (messagesEl.id) {
								var resolved = img.closest('[data-chat-transcript], :is(#task-thread-messages,[data-thread-role="task-thread-messages"]), #chat-messages');
								if (resolved) liveMessages = resolved;
							}
							var tracker = trackerKey && window.resolveScrollTracker ? window.resolveScrollTracker(trackerKey, liveMessages) : trackerFallback;
							if (tracker && !tracker.shouldAutoScroll()) return;
							window.scrollChatToBottomAfterLayout(liveMessages, false);
						}
						snapshotPinnedState();
						if (img.complete) {
							scrollAfterImageLayout();
							return;
						}
						img.addEventListener('load', scrollAfterImageLayout, { once: true });
						img.addEventListener('error', scrollAfterImageLayout, { once: true });
					});
				};

			// Persistent stores survive streaming rerenders and HTMX morph replacement.
			if (!(window._thinkingOpenStates instanceof Map)) window._thinkingOpenStates = new Map();
			if (!window._toolOutputRowStates) window._toolOutputRowStates = {};
            if (!window.syncToolDisclosures && typeof document !== 'undefined' && document.addEventListener) {
                window.syncToolDisclosures = function(root) {
                    var compact = document.documentElement.getAttribute('data-output-detail') === 'compact';
                    var scope = root || document;
                    var groups = Array.from(scope.querySelectorAll('[data-tool-disclosure-key]'));
                    if (scope.matches && scope.matches('[data-tool-disclosure-key]')) groups.unshift(scope);
                    groups.forEach(function(group) {
                        var state = window._toolOutputRowStates[group.dataset.toolDisclosureKey];
                        var expanded = !compact || !!(state && state.expanded);
                        var button = group.querySelector('.stream-activity-summary');
                        button.setAttribute('aria-expanded', String(expanded));
                        button.hidden = !compact;
                        group.querySelector('.stream-activity-body').hidden = !expanded;
                        var summary = group._activitySummary;
                        var tools = summary ? [] : (group._activityTools || Array.from(group.querySelectorAll('.stream-tool[data-tool-render-id]')));
                        var running = tools.find(function(tool) { return tool.status === 'running' || (tool.getAttribute && tool.getAttribute('data-tool-status') === 'running'); });
                        var failures = tools.filter(function(tool) { return tool.status === 'error' || (tool.getAttribute && tool.getAttribute('data-tool-status') === 'error'); }).length;
                        if (summary) { running = summary.running; failures = summary.failures; }
                        var count = summary ? summary.count : tools.length;
                        var label = count ? count + (count === 1 ? ' tool call' : ' tool calls') : 'Thinking';
                        if (failures) label += ' · ' + failures + ' failed';
                        var pair = group.closest('[data-exec-status]');
                        var terminal = pair ? /^(completed|failed|cancelled)$/.test(pair.getAttribute('data-exec-status')) : group.getAttribute('data-activity-terminal') === 'true';
                        if (running && !terminal) label = 'Running ' + (running.name || running.querySelector('.tool-name-text').textContent) + '… · ' + label;
                        group.querySelector('.stream-activity-label').textContent = label;
                        if (group._ensureActivityContent && group.isConnected) group._ensureActivityContent(expanded);
                        if (!root && window.refreshVirtualChatRows) window.refreshVirtualChatRows(group);
                    });
                };
                document.addEventListener('openvibely:display-change', function(event) {
                    if (event.detail.name !== 'output') return;
                    window.syncToolDisclosures();
                    // Repartition sealed live sections as well as saved history.
                    var liveOwners = new Set();
                    document.querySelectorAll('[data-chat-stable-segment]').forEach(function(segment) {
                        if (segment.parentElement && segment.parentElement._incrementalChat) liveOwners.add(segment.parentElement);
                    });
                    liveOwners.forEach(function(owner) {
                        var source = owner._incrementalChat.source;
                        owner._incrementalChat = null;
                        window.renderIncrementalChatContent(owner, source, true).catch(console.error);
                    });
                    if (window.regroupChatActivity) window.regroupChatActivity();
                });
            }

			if (!window._toolOutputStateOwners) window._toolOutputStateOwners = new Map();
			window.releaseToolOutputState = function(executionID) {
				if (executionID == null) {
					window._toolOutputRowStates = {};
					window._thinkingOpenStates.clear();
					window._toolOutputStateOwners.clear();
					return;
				}
				window._thinkingOpenStates.delete('exec:' + executionID);
				var prefixes = window._toolOutputStateOwners.get(executionID);
				if (!prefixes) return;
				Object.keys(window._toolOutputRowStates).forEach(function(key) {
					for (var prefix of prefixes) if (key.startsWith(prefix + ':')) { delete window._toolOutputRowStates[key]; break; }
				});
				// Positional keys are shared across threads; the LRU cap bounds them instead.
				var thinkingPrefixes = Array.from(prefixes).filter(function(prefix) { return prefix.indexOf('pos:') !== 0; });
				if (thinkingPrefixes.length) {
					Array.from(window._thinkingOpenStates.keys()).forEach(function(key) {
						for (var prefix of thinkingPrefixes) if (key === prefix || key.startsWith(prefix + ':')) { window._thinkingOpenStates.delete(key); break; }
					});
				}
				window._toolOutputStateOwners.delete(executionID);
			};
			window.rememberThinkingOpenStates = function(key, states) {
				var store = window._thinkingOpenStates;
				store.delete(key);
				store.set(key, states);
				if (store.size > 2000) store.delete(store.keys().next().value);
			};
			window.invalidateToolOutputLineCapacity = function() {
				window._toolOutputCapacityCache = null;
			};
			if (!window._toolOutputCapacityInvalidationBound) {
				window._toolOutputCapacityInvalidationBound = true;
				window.addEventListener('resize', window.invalidateToolOutputLineCapacity, { passive: true });
				if (window.visualViewport) window.visualViewport.addEventListener('resize', window.invalidateToolOutputLineCapacity, { passive: true });
				if (window.MutationObserver && document.documentElement) {
					var toolOutputThemeObserver = new MutationObserver(window.invalidateToolOutputLineCapacity);
					toolOutputThemeObserver.observe(document.documentElement, { attributes: true, attributeFilter: ['class', 'style', 'data-theme'] });
					if (document.body) toolOutputThemeObserver.observe(document.body, { attributes: true, attributeFilter: ['class', 'style'] });
				}
				if (document.fonts) {
					if (document.fonts.addEventListener) {
						document.fonts.addEventListener('loadingdone', window.invalidateToolOutputLineCapacity);
						document.fonts.addEventListener('loadingerror', window.invalidateToolOutputLineCapacity);
					}
					document.fonts.ready.then(window.invalidateToolOutputLineCapacity);
				}
			}
			function toolOutputCapacitySignature() {
				var root = document.documentElement;
				var body = document.body;
				return [
					window.innerWidth || 0,
					window.innerHeight || 0,
					window.devicePixelRatio || 1,
					root ? root.getAttribute('data-theme') || '' : '',
					root ? root.className || '' : '',
					root ? root.getAttribute('style') || '' : '',
					body ? body.className || '' : '',
					body ? body.getAttribute('style') || '' : '',
					document.fonts ? document.fonts.status : ''
				].join('|');
			}
			function toolOutputLineCount(text) {
				// Count LF and lone CR without allocating a match per line.
				var lines = 1;
				for (var lf = text.indexOf('\n'); lf !== -1; lf = text.indexOf('\n', lf + 1)) lines++;
				for (var cr = text.indexOf('\r'); cr !== -1; cr = text.indexOf('\r', cr + 1)) {
					if (text.charCodeAt(cr + 1) !== 10) lines++;
				}
				return lines;
			}
			function toolOutputPreview(text) {
				var maxLines = 6;
				var maxChars = 4096;
				var offset = 0;
				var lines = 1;
				while (offset < text.length && offset < maxChars) {
					var code = text.charCodeAt(offset);
					if (code === 13 || code === 10) {
						if (lines >= maxLines) break;
						lines++;
						if (code === 13 && text.charCodeAt(offset + 1) === 10) offset++;
					}
					offset++;
				}
				if (offset > 0 && offset < text.length && text.charCodeAt(offset - 1) >= 0xD800 && text.charCodeAt(offset - 1) <= 0xDBFF && text.charCodeAt(offset) >= 0xDC00 && text.charCodeAt(offset) <= 0xDFFF) offset--;
				return text.substring(0, offset) + (offset < text.length ? '\n…' : '');
			}
			function resolveToolOutputLineCapacity() {
				var signature = toolOutputCapacitySignature();
				var cached = window._toolOutputCapacityCache;
				if (cached && cached.signature === signature) return cached.capacity;

				// Measure in the exact production OUT-row hierarchy so inherited font,
				// line-height, theme, viewport max-height, and padding all participate.
				var probe = document.createElement('div');
				probe.className = 'stream-tool';
				probe.style.cssText = 'position:fixed;left:-100000px;top:0;width:min(40rem,90vw);visibility:hidden;pointer-events:none;contain:layout style paint;';
				var probeBody = document.createElement('div');
				probeBody.className = 'stream-tool-body';
				var probeGrid = document.createElement('div');
				probeGrid.className = 'stream-tool-body-grid';
				var probeRow = document.createElement('div');
				probeRow.className = 'stream-tool-body-row';
				var probeLabel = document.createElement('div');
				probeLabel.className = 'stream-tool-body-label';
				probeLabel.textContent = 'OUT';
				var probeContent = document.createElement('div');
				probeContent.className = 'stream-tool-body-content';
				var probeScroll = document.createElement('div');
				probeScroll.className = 'stream-tool-body-scroll';
				var probePre = document.createElement('pre');
				probePre.textContent = 'M\nM';
				probeScroll.appendChild(probePre);
				probeContent.appendChild(probeScroll);
				probeRow.appendChild(probeLabel);
				probeRow.appendChild(probeContent);
				probeGrid.appendChild(probeRow);
				probeBody.appendChild(probeGrid);
				probe.appendChild(probeBody);
				document.body.appendChild(probe);

				var preStyle = window.getComputedStyle(probePre);
				var lineHeight = parseFloat(preStyle.lineHeight);
				if (!lineHeight || !isFinite(lineHeight)) lineHeight = probePre.getBoundingClientRect().height / 2;
				if (!lineHeight || !isFinite(lineHeight)) lineHeight = 16;
				var fontSignature = [preStyle.fontFamily, preStyle.fontSize, preStyle.fontWeight, preStyle.lineHeight, preStyle.letterSpacing].join('|');
				probePre.textContent = '';
				probePre.style.height = '100000px';
				var resolvedMaxHeight = probeScroll.clientHeight;
				if (!resolvedMaxHeight || !isFinite(resolvedMaxHeight)) resolvedMaxHeight = lineHeight;
				probe.remove();

				var capacity = Math.max(1, Math.floor(resolvedMaxHeight / lineHeight));
				window._toolOutputCapacityCache = { signature: signature, fontSignature: fontSignature, capacity: capacity };
				return capacity;
			}
			if (typeof window._chatRawRevisionCounter !== 'number') window._chatRawRevisionCounter = 0;
			window.showChatTerminalError = function(outputContainer, errorMessage) {
				if (!outputContainer) return null;
				var bubbleInner = outputContainer.closest('.chat-bubble-inner');
				if (!bubbleInner) return null;
				var terminalError = bubbleInner.querySelector(':scope > [data-terminal-error="true"]');
				if (!terminalError) {
					terminalError = document.createElement('div');
					terminalError.className = 'mt-3 pt-3 border-t border-error/30 text-error/80 text-sm font-medium break-words';
					terminalError.setAttribute('data-terminal-error', 'true');
					terminalError.setAttribute('role', 'alert');
					bubbleInner.appendChild(terminalError);
				}
				terminalError.textContent = 'Error: ' + String(errorMessage || 'Failure details unavailable');
				return terminalError;
			};
			window.setChatRawContent = function(container, raw) {
				raw = raw || '';
				var currentRaw = container.getAttribute('data-raw-content');
				var currentRevision = container.getAttribute('data-raw-revision');
				if (currentRevision && currentRaw === raw) return currentRevision;
				var revision = 'runtime-' + (++window._chatRawRevisionCounter);
				container.setAttribute('data-raw-content', raw);
				container.setAttribute('data-raw-revision', revision);
				return revision;
			};
			window.chatTranscriptSnapshotMatches = function(currentRoot, nextRoot, messagesID, expectedExecID) {
				if (!currentRoot || !nextRoot) return false;
				var currentMessages = currentRoot.querySelector('#' + messagesID);
				var nextMessages = nextRoot.querySelector('#' + messagesID);
				if (!currentMessages || !nextMessages) return false;
				var selector = ':scope > [data-execution-pair="true"][data-exec-id]';
				var currentPairs = currentMessages.querySelectorAll(selector);
				var nextPairs = nextMessages.querySelectorAll(selector);
				if (currentPairs.length !== nextPairs.length) return false;
				for (var i = 0; i < currentPairs.length; i++) {
					var currentPair = currentPairs[i];
					var nextPair = nextPairs[i];
					var execID = currentPair.getAttribute('data-exec-id') || '';
					if (!execID || execID !== (nextPair.getAttribute('data-exec-id') || '')) return false;
					var currentRevision = currentPair.getAttribute('data-execution-revision') || '';
					var nextRevision = nextPair.getAttribute('data-execution-revision') || '';
					if (currentRevision && nextRevision && currentRevision === nextRevision) continue;
					if (!expectedExecID || execID !== expectedExecID) return false;
					if ((currentPair.getAttribute('data-exec-status') || '') !== (nextPair.getAttribute('data-exec-status') || '')) return false;
					var currentOutput = currentPair.querySelector('[data-raw-content]');
					var nextOutput = nextPair.querySelector('[data-raw-content]');
					if ((currentOutput ? currentOutput.getAttribute('data-raw-content') || '' : '') !== (nextOutput ? nextOutput.getAttribute('data-raw-content') || '' : '')) return false;
					if ((currentPair.getAttribute('data-exec-status') || '') === 'failed') {
						var currentError = currentPair.querySelector('[data-terminal-error="true"]');
						var nextError = nextPair.querySelector('[data-terminal-error="true"]');
						if ((currentError ? currentError.textContent || '' : '') !== (nextError ? nextError.textContent || '' : '')) return false;
					}
				}
				return true;
			};
			window.applyChatTranscriptSnapshotRevision = function(currentRoot, nextRoot, messagesID, rootRevisionAttribute) {
				var currentMessages = currentRoot.querySelector('#' + messagesID);
				var nextMessages = nextRoot.querySelector('#' + messagesID);
				var selector = ':scope > [data-execution-pair="true"][data-exec-id]';
				var currentPairs = currentMessages.querySelectorAll(selector);
				var nextPairs = nextMessages.querySelectorAll(selector);
				for (var i = 0; i < currentPairs.length; i++) {
					currentPairs[i].setAttribute('data-exec-status', nextPairs[i].getAttribute('data-exec-status') || '');
					currentPairs[i].setAttribute('data-execution-revision', nextPairs[i].getAttribute('data-execution-revision') || '');
				}
				currentRoot.setAttribute(rootRevisionAttribute, nextRoot.getAttribute(rootRevisionAttribute) || '');
			};
			window.applyChatExecutionTerminalStatus = function(pair, authoritativeStatus) {
				if (!pair) return '';
				var terminalStatuses = { completed: true, failed: true, cancelled: true };
				var currentStatus = pair.getAttribute('data-exec-status') || '';
				var terminalStatus = terminalStatuses[authoritativeStatus] ? authoritativeStatus : (terminalStatuses[currentStatus] ? currentStatus : 'completed');
				pair.setAttribute('data-exec-status', terminalStatus);
				pair.setAttribute('hx-preserve', 'true');
                pair.querySelectorAll('[data-compaction-state="started"]').forEach(function(activity) {
                    activity.setAttribute('data-compaction-state', 'interrupted');
                    var spinner = activity.querySelector('.loading-spinner');
                    if (spinner) spinner.remove();
                    var label = activity.querySelector('.tool-name-text');
                    if (label) label.textContent = 'Compaction interrupted';
                });
				if (window.syncToolDisclosures) window.syncToolDisclosures(pair);
                if (window.renderMermaidDiagrams) window.renderMermaidDiagrams(pair);
				return terminalStatus;
			};
		// Generate a stable key for a container to persist thinking and tool-row
		// states across rerenders and morph replacement. Prefer execution identity.
		function _thinkingStateKey(container) {
			if (container._chatStreamStateKey) return container._chatStreamStateKey;
			if (container.id) return container.id;
			var executionPair = container.closest && container.closest('[data-execution-pair="true"][data-exec-id]');
			var executionID = executionPair && executionPair.getAttribute('data-exec-id');
			if (executionID) return 'exec:' + executionID;
			var raw = container.getAttribute('data-raw-content');
			if (raw) return 'raw:' + raw.substring(0, 200);
			// Fallback: use position among chat-stream-content siblings
			var parent = container.parentElement;
			if (parent) {
				var siblings = parent.querySelectorAll('.chat-stream-content, [data-streaming-resume]');
				for (var i = 0; i < siblings.length; i++) {
					if (siblings[i] === container) return 'pos:' + i;
				}
			}
			return '';
		}

		// Shared streaming content renderer — parses [Thinking] and [Using tool:] markers
		// into styled DOM elements.
		// Tools: flat row with bold name + checkmark (completed) or spinner (active).
		// Thinking: collapsible <details> with italic label and markdown content.

			// Normalize provider-specific tool aliases to canonical IDs so
			// [Using tool: X] can be linked with [Tool X done] across providers.
			var normalizedToolNames = {
				'Read': 'read_file',
				'Write': 'write_file',
				'Edit': 'edit_file',
				'Bash': 'bash',
				'Shell': 'shell',
				'Grep': 'grep_search',
				'Glob': 'list_files',
				'List Files': 'list_files',
				'Search': 'grep_search',
				'WebSearch': 'web_search',
				'web.run': 'web_search',
				'WebFetch': 'web_fetch',
				'web_search_20250305': 'web_search',
				'web_search_20260209': 'web_search',
				'web_fetch_20250910': 'web_fetch',
				'web_fetch_20260209': 'web_fetch',
				'web_fetch_20260309': 'web_fetch'
			};
			window.normalizeStreamingToolName = function(raw) {
				if (!raw) return raw;
				return normalizedToolNames[raw] || raw;
			};
			// Commit only independently renderable transcript sections. Everything after
			// the boundary remains provisional (including open fences and tool calls).
			window.chatStreamStableBoundary = function(text, preparedRanges) {
				if (text.length < 8192) return 0;
				var ranges = preparedRanges || (window.codeRanges ? window.codeRanges(text, true) : []);
				var controls = /^[\t ]*\[(Thinking|\/Thinking|Using tool:[^\]\r\n]+|Tool [^\]\r\n]+|\/Tool|Compaction [^\]\r\n]+)\][\t ]*(?=\r?$)/gm;
				var thinking = false, tool = false, pending = 0, compaction = false;
				var calls = Object.create(null), resultName = '';
				function completeTool(name) {
					if (calls[name]) { calls[name]--; pending--; }
				}
				var boundary = 0, match, rangeIndex = 0, hasControls = false, proseStart = 0;
				while ((match = controls.exec(text)) !== null) {
					while (rangeIndex < ranges.length && ranges[rangeIndex].end <= match.index) rangeIndex++;
					if (!tool && rangeIndex < ranges.length && ranges[rangeIndex].start <= match.index) continue;
					hasControls = true;
					var control = match[1];
					if (tool) {
						if (control === '/Tool') { tool = false; completeTool(resultName); proseStart = controls.lastIndex; }
						continue;
					}
					if (thinking) { if (control === '/Thinking') { thinking = false; proseStart = controls.lastIndex; } continue; }
					// A marker ends the preceding Markdown section in the full renderer too.
					// Keep adjacent thinking sections together until substantive text follows.
					if (!pending && !compaction && (control === 'Thinking' || control.indexOf('Using tool:') === 0) &&
						match.index >= 8192 && text.slice(0, match.index).trim().length &&
						!/\[\/Thinking\]\s*$/.test(text.slice(0, match.index)) &&
                        (document.documentElement.getAttribute('data-output-detail') !== 'compact' || text.slice(proseStart, match.index).trim().length > 0)) boundary = match.index;
					if (control === 'Thinking') thinking = true;
					else if (control.indexOf('Using tool:') === 0) {
						var name = window.normalizeStreamingToolName(control.slice(11).trim().split(' | ')[0]);
						calls[name] = (calls[name] || 0) + 1;
						pending++;
					} else if (/^Tool \S+ (done|error)(:|$)/.test(control)) {
						resultName = window.normalizeStreamingToolName(control.split(' ')[1]);
						if (/^Tool \S+ (done|error)$/.test(control)) tool = true;
						else { completeTool(resultName); proseStart = controls.lastIndex; }
					}
					else if (control.indexOf('Compaction started') === 0) compaction = true;
					else if (control.indexOf('Compaction ') === 0) { compaction = false; proseStart = controls.lastIndex; }
				}
				// After closed controls, advance through subsequent prose as well. Keep
				// short interstitial text with thinking because the full renderer merges it.
				// Marked's top-level tokens keep lists,
				// tables, blockquotes and fences intact. Retain the final non-space token
				// so a following line can still extend it. References reconcile at finish.
				if ((!hasControls || (!thinking && !tool && !pending && !compaction && proseStart > 0)) && window.marked && window.marked.lexer) {
					// Bound synchronous lexing when resuming a large prose-only response.
					var tokens = window.marked.lexer(text.slice(proseStart, proseStart + 64 * 1024)), offset = proseStart, lastBlock = proseStart;
					tokens.forEach(function(token) {
						if (token.type !== 'space') lastBlock = offset;
						offset += token.raw.length;
					});
					if (lastBlock >= 8192 && (!hasControls || text.slice(proseStart, lastBlock).trim().length >= 100) && !ranges.some(function(range) { return range.start < lastBlock && range.end > lastBlock; })) boundary = lastBlock;
				}
				return boundary;
			};
			window.renderIncrementalChatContent = async function(container, text, yieldBetweenBatches) {
                // Row models can retain a logical group independently of parser checkpoints.
                // Keep enhanced previews on their existing DOM-preserving path.
                if (container.closest('[data-chat-transcript]') && !container.querySelector('.chat-svg-preview')) {
                    return window.renderStreamingContent(container, text, yieldBetweenBatches);
                }
                // Rewrapping a loaded preview reloads it on engines without moveBefore.
                if (!container.moveBefore && container.querySelector('.file-html-canvas')) {
                    delete container._incrementalChat;
                    return window.renderStreamingContent(container, text, yieldBetweenBatches, {stable:true});
                }
				container.classList.remove('whitespace-pre-wrap');
				var state = container._incrementalChat;
				if (!state || state.tail.parentNode !== container || !text.startsWith(state.source)) {
					if (window.discardChatVirtualRows) window.discardChatVirtualRows(container);
					if (window.materializeVirtualChatRows) window.materializeVirtualChatRows(container, {renderLazy:false});
					var tail = document.createElement('div');
					tail.style.display = 'contents';
					var children = Array.from(container.childNodes);
                    container.appendChild(tail);
                    children.forEach(function(child) { if (tail.moveBefore && child.isConnected) tail.moveBefore(child, null); else tail.appendChild(child); });
					state = { source: '', offset: 0, renderOffset: 0, ordinal: 0, tail: tail, generation: 0 };
					container._incrementalChat = state;
				}
				var generation = ++state.generation;
				state.source = text;
				var suffix = text.slice(state.offset);
				var ranges;
				if (suffix.length >= 64 * 1024 && yieldBetweenBatches !== false && window.codeRangesAsync) {
					ranges = await window.codeRangesAsync(suffix, state.tail, true);
					if (container._incrementalChat !== state || state.generation !== generation) return false;
				}
				var boundary = ranges === null ? 0 : window.chatStreamStableBoundary(suffix, ranges);
				state.tail._chatStreamStateKey = _thinkingStateKey(container) + ':tail:' + state.offset;
				state.tail._chatToolStateKey = _thinkingStateKey(container);
				state.tail._chatThinkingOwner = container;
				// Hydration may have rendered sections beyond the boundary into this tail.
				// Snapshot them before replacing it with only the committed prefix.
				var thinkingStates = boundary ? Array.from(state.tail.querySelectorAll('details.stream-thinking'), function(d) { return d.open; }) : [];
				var options = { offset: state.renderOffset, ordinal: state.ordinal, stable: !!boundary };
				var rendered = await window.renderStreamingContent(state.tail, boundary ? suffix.slice(0, boundary) : suffix, yieldBetweenBatches, options);
				if (rendered === false || container._incrementalChat !== state || state.generation !== generation) return false;
				if (boundary) {
					var remainingThinkingStates = thinkingStates.slice(state.tail._chatVirtualData ? state.tail._chatVirtualData.models.filter(function(row) { return row.kind === 'thinking'; }).length : state.tail.querySelectorAll('details.stream-thinking').length);
					// Compaction activities share the styling class but are not tool calls.
					state.ordinal += state.tail._chatVirtualData ? state.tail._chatVirtualData.models.reduce(function(count, row) { return count + row.segments.filter(function(seg) { return seg.type === 'using'; }).length; }, 0) : state.tail.querySelectorAll('.stream-tool[data-tool-render-id]').length;
					state.offset += boundary;
					state.renderOffset += (state.tail.getAttribute('data-raw-content') || '').length;
					state.tail.removeAttribute('data-raw-content');
					state.tail.removeAttribute('data-raw-revision');
					state.tail.setAttribute('data-chat-stable-segment', 'true');
					state.tail = document.createElement('div');
					state.tail.style.display = 'contents';
					container.appendChild(state.tail);
					state.tail._chatStreamStateKey = _thinkingStateKey(container) + ':tail:' + state.offset;
					state.tail._chatToolStateKey = _thinkingStateKey(container);
					state.tail._chatThinkingOwner = container;
					if (remainingThinkingStates.length) window.rememberThinkingOpenStates(state.tail._chatStreamStateKey, remainingThinkingStates);
					rendered = await window.renderStreamingContent(state.tail, suffix.slice(boundary), yieldBetweenBatches, { offset: state.renderOffset, ordinal: state.ordinal });
				}
				return rendered !== false && container._incrementalChat === state && state.generation === generation;
			};

			window.linkStreamingToolResults = function(segments, options) {
				var ledger = options?.linkState;
                if (ledger) {
                    segments.forEach(function(seg) {
                        var significant = seg.type !== 'text' || seg.content.trim();
                        if (significant && ledger.lastUsing) {
                            if (!ledger.lastUsing.completed) {
                                var lastUsing = options.projectTool ? options.projectTool(ledger.lastUsing) : ledger.lastUsing;
                                lastUsing._version = (lastUsing._version || 0) + 1;
                                lastUsing.completed = true;
                                options.onToolChange?.(lastUsing);
                            }
                            ledger.lastUsing = null;
                        }
                        if (seg.type === 'using') {
                            var name = seg.normalizedName || seg.name;
                            seg.toolRenderID = options?.toolIdentity?.(seg) || ('tool-' + (seg.index + (options.offset || 0)) + '-' + ledger.ordinal);
                            ledger.ordinal++;
                            (ledger.queues[name] ||= []).push(seg);
                            ledger.lastUsing = seg;
                        } else if (seg.type === 'tool_result') {
                            var queue = ledger.queues[seg.normalizedName || seg.name];
                            var using = queue?.shift();
                            if (using) {
                                if (options.projectTool) using = options.projectTool(using);
                                if (!using.resultLinked || using.resultStatus !== seg.status || using.resultOutput !== (seg.output || '')) {
                                    using._version = (using._version || 0) + 1;
                                    options.onToolChange?.(using);
                                }
                                using.resultLinked = true; using.completed = true;
                                using.resultStatus = seg.status; using.resultOutput = seg.output || '';
                            }
                        }
                    });
                    return true;
                }
                var toolUseQueues = Object.create(null);
				var toolRenderOrdinal = options?.ordinal || 0;
				for (var si = 0; si < segments.length; si++) {
					if (segments[si].type === 'using') {
						var usingName = segments[si].normalizedName || segments[si].name;
						segments[si].toolRenderID = options?.toolIdentity?.(segments[si]) || ('tool-' + (segments[si].index + (options?.offset || 0)) + '-' + toolRenderOrdinal);
                        toolRenderOrdinal++;
						if (!toolUseQueues[usingName]) toolUseQueues[usingName] = { calls: [], next: 0 };
						toolUseQueues[usingName].calls.push(segments[si]);
						continue;
					}
					if (segments[si].type !== 'tool_result') continue;
					var resultName = segments[si].normalizedName || segments[si].name;
					var queue = toolUseQueues[resultName];
					if (!queue || queue.next >= queue.calls.length) continue;
					var using = queue.calls[queue.next++];
					using.resultLinked = true;
					using.resultStatus = segments[si].status;
					using.resultOutput = segments[si].output || '';
					using.completed = true;
				}
				// Paired calls are already complete. Only scan the suffix when calls are unmatched.
				var hasUnmatchedToolUses = false;
				for (var usingName in toolUseQueues) {
					var queue = toolUseQueues[usingName];
					if (queue.next < queue.calls.length) { hasUnmatchedToolUses = true; break; }
				}
				if (hasUnmatchedToolUses) {
					var hasContentFollowing = false;
					for (var si = segments.length - 1; si >= 0; si--) {
						if (segments[si].type === 'using' && hasContentFollowing) segments[si].completed = true;
						if (segments[si].type !== 'text' || segments[si].content.trim()) hasContentFollowing = true;
					}
				}
				return true;
			};

			window.renderStreamingContent = function(container, textBuffer, yieldBetweenBatches, options) {
                if (!window.renderChatMarkdown && window.ensureConversationRenderer) {
                    return window.ensureConversationRenderer().then(function() {
                        if (!container || !container.isConnected) return false;
                        return window.renderStreamingContent(container, textBuffer, yieldBetweenBatches, options);
                    });
                }
				// Inline thread initialization can run before the deferred virtual-list
				// script. Wait for it before choosing the rendering path, especially
				// for hidden workspaces whose first paint needs viewport coordination.
				if (!window.installChatVirtualRows && window.chatVirtualRowsReady) {
					return window.chatVirtualRowsReady.then(function() {
						if (!container.isConnected) return false;
						return window.renderStreamingContent(container, textBuffer, yieldBetweenBatches, options);
					});
				}
				// Live callers also pass a terminal boolean when this is their fallback.
				if (!options || typeof options !== 'object') options = null;
				var renderVersion = (container._streamRenderVersion || 0) + 1;
				container._streamRenderVersion = renderVersion;
				textBuffer = textBuffer || '';
				var sourceText = textBuffer;
				// Promoting an enhanced SVG to lazy rows discards its live figure and
				// revokes the gallery's blob URL. Keep this segment on the DOM-preserving path.
				var virtualOwner = !options?.virtualRow && container.closest('[data-chat-transcript]') &&
					!container.querySelector('.chat-svg-preview');
				var projectionKey = _thinkingStateKey(container);
				var cachedProjection = virtualOwner && (container._chatVirtualData || window.findCachedChatVirtualData?.(projectionKey, textBuffer, container, options?.offset || 0));
				if (cachedProjection && cachedProjection.source !== textBuffer && cachedProjection.normalized !== textBuffer) cachedProjection = null;
                // Checkpoints end after closed controls, not after presentation groups.
                // Unmatched calls remain in the segment ledger for later FIFO results.
                var incrementalProjection = virtualOwner && !options?.terminal && /^(running|pending)$/.test(container.closest('[data-exec-status]')?.getAttribute('data-exec-status') || '');
                if (!incrementalProjection || (container._chatParseSource && !sourceText.startsWith(container._chatParseSource))) { delete container._chatParseCheckpoint; delete container._chatOpenResult; delete container._chatDirtyTools; }
                container._chatParseSource = incrementalProjection ? sourceText : null;
                var checkpoint = incrementalProjection && container._chatParseCheckpoint;
                // The cumulative-source check above validates the committed prefix too.
                // Store its position, not a substring that can pin an old large result.
                if (checkpoint && checkpoint.offset > sourceText.length) { checkpoint = null; delete container._chatParseCheckpoint; }
                if (checkpoint) textBuffer = sourceText.slice(checkpoint.offset);
                var parseSource = textBuffer, nextCheckpoint = null, newSegments = null, committedSegments = null;
                // Committed tool mutations can outlive an interrupted preparation phase.
                // Retain their versions until a successful row installation owns them.
                var dirtyTools = incrementalProjection ? (container._chatDirtyTools ||= new Map()) : null;
                var previousProjection = container._chatVirtualData, changedTools = options?.virtualRow ? null : new Set(), rowDelta = null;
                var provisionalTools = options?.virtualRow ? null : new Map();
                var openResult = incrementalProjection && container._chatOpenResult;
                if (openResult && (!sourceText.startsWith(openResult.source) || !checkpoint || checkpoint.offset !== openResult.offset)) openResult = null;
                var extendOpenResult = openResult && !/\[\/Tool\][\t ]*(?=\r?$)/m.test(sourceText.slice(openResult.scanFrom));
                delete container._chatOpenResult;
				var shouldYieldPreparation = !options?.thinkingShell && yieldBetweenBatches !== false && (textBuffer.length >= 64 * 1024 || (options?.preparedSegments?.reduce(function(size, seg) { return size + (seg.content || '').length + (seg.resultOutput || '').length + (seg.secondary || '').length; }, 0) || 0) >= 64 * 1024);
				// Display name mapping: raw tool names → friendly names
			var displayNames = {
				'read_file': 'Read', 'write_file': 'Write', 'edit_file': 'Edit',
				'bash': 'Bash', 'shell': 'Shell', 'process': 'Process', 'grep_search': 'Grep', 'list_files': 'List Files',
				'web_search': 'Web Search', 'web.run': 'Web Search', 'web_fetch': 'Web Fetch',
				'code_execution': 'Code Execution', 'bash_code_execution': 'Bash Code Execution'
			};

			function toolDisplayName(raw) {
				var normalized = window.normalizeStreamingToolName(raw);
				return displayNames[normalized] || displayNames[raw] || raw;
			}

			var thinkingPattern = /^[\t ]*\[Thinking\][\t ]*(?:\r\n|\r|\n)?([\s\S]*?)(?:\[\/Thinking\][\t ]*(?=\r?$)(?:\r\n|\r|\n)?|(?![\s\S]))/gm;
			var toolUsingPattern = /^[\t ]*\[Using tool:\s*([^\]\r\n]+)\][\t ]*(?=\r?$)/gm;
				var toolResultBlockPattern = /^[\t ]*\[Tool\s+(\S+)\s+(done|error)\][\t ]*(?:\r\n|\r|\n)?([\s\S]*?)(?:\[\/Tool\][\t ]*(?=\r?$)(?:\r\n|\r|\n)?|(?![\s\S]))/gm;
				var toolResultLegacyPattern = /^[\t ]*\[Tool\s+(\S+)\s+(done|error):\s*([^\]\r\n]*)\][\t ]*(?=\r?$)(?:\r\n|\r|\n)?/gm;

					var allMatches = [];
					var match;
					var rawCodeRanges = [], initialCodeRanges;
					var codeRanges = [];
					var transcriptToolRanges = [];
					var segments = options?.preparedSegments ? ((options.activityShell || options.thinkingShell) ? options.preparedSegments : options.preparedSegments.map(function(seg) { return Object.assign({}, seg); })) : [];
					function toolBlockRanges(text, protectedRanges) {
						var ranges = [], protectedIndex = 0;
						var opener = /^[\t ]*\[Tool\s+\S+\s+(?:done|error)\][\t ]*(?:\r\n|\r|\n)?/gm;
						var closer = /\[\/Tool\][\t ]*(?=\r?$)(?:\r\n|\r|\n)?/gm;
						var block, end;
						while ((block = opener.exec(text)) !== null) {
							while (protectedRanges && protectedIndex < protectedRanges.length && protectedRanges[protectedIndex].end <= block.index) protectedIndex++;
							var quoted = protectedRanges && protectedRanges[protectedIndex];
							if (quoted && quoted.literalTool && quoted.start <= block.index) {
								opener.lastIndex = quoted.end;
								continue;
							}
							closer.lastIndex = opener.lastIndex;
							end = closer.exec(text);
							if (!end) {
								ranges.push({start: block.index, end: text.length});
								break;
							}
							ranges.push({start: block.index, end: closer.lastIndex});
							opener.lastIndex = closer.lastIndex;
						}
						return ranges;
					}
					function protectInitialToolBlocks() {
						initialCodeRanges = rawCodeRanges;
						rawCodeRanges = rawCodeRanges.concat(toolBlockRanges(textBuffer, rawCodeRanges));
						// Command previews are opaque to status stripping and Markdown.
						var headers = /^[\t ]*\[Using tool:\s*[A-Za-z0-9_.:-]+(?: \| [^\]\r\n]*)?\][\t ]*(?=\r?$)/gm;
						var header;
						while ((header = headers.exec(textBuffer)) !== null) {
							rawCodeRanges.push({start: header.index, end: header.index + header[0].length});
						}
						rawCodeRanges.sort(function(a, b) { return a.start - b.start; });
						var mergedRanges = [];
						rawCodeRanges.forEach(function(range) {
							var previous = mergedRanges[mergedRanges.length - 1];
							if (!previous || range.start > previous.end) {
								mergedRanges.push({ start: range.start, end: range.end });
								return;
							}
							previous.end = Math.max(previous.end, range.end);
						});
						rawCodeRanges = mergedRanges;
						return true;
					}
					function stripPreparedStatus() {
						if (window.stripFinalStatusControl) textBuffer = window.stripFinalStatusControl(textBuffer, rawCodeRanges);
						return true;
					}
					function excludeToolBlockCodeRanges(ranges) {
						transcriptToolRanges = toolBlockRanges(textBuffer, ranges);
						if (!ranges.length || !transcriptToolRanges.length) return ranges;
						var filtered = [];
						var toolIndex = 0;
						function isFencedCodeRange(range) {
							if (range.start > 0 && textBuffer.charAt(range.start - 1) !== '\n' && textBuffer.charAt(range.start - 1) !== '\r') return false;
							var offset = range.start;
							var spaces = 0;
							while (spaces < 3 && textBuffer.charAt(offset + spaces) === ' ') spaces++;
							var marker = textBuffer.charAt(offset + spaces);
							if (marker !== '`' && marker !== '~') return false;
							var runEnd = offset + spaces;
							while (textBuffer.charAt(runEnd) === marker) runEnd++;
							if (runEnd - offset - spaces < 3) return false;
							var lineEnd = textBuffer.length;
							var lfEnd = textBuffer.indexOf('\n', runEnd);
							var crEnd = textBuffer.indexOf('\r', runEnd);
							if (lfEnd !== -1) lineEnd = lfEnd;
							if (crEnd !== -1) lineEnd = Math.min(lineEnd, crEnd);
							return marker !== '`' || textBuffer.substring(runEnd, lineEnd).indexOf('`') === -1;
						}
						ranges.forEach(function(range) {
							while (toolIndex < transcriptToolRanges.length && transcriptToolRanges[toolIndex].end <= range.start) toolIndex++;
							var overlapsTool = false;
							var crossesToolBoundary = false;
							for (var index = toolIndex; index < transcriptToolRanges.length && transcriptToolRanges[index].start < range.end; index++) {
								var toolRange = transcriptToolRanges[index];
								overlapsTool = true;
								var startsInsideTool = range.start >= toolRange.start && range.start < toolRange.end;
								var endsInsideTool = range.end > toolRange.start && range.end <= toolRange.end;
								if (startsInsideTool || endsInsideTool) { crossesToolBoundary = true; break; }
							}
							if (crossesToolBoundary || (overlapsTool && !isFencedCodeRange(range))) return;
							filtered.push(range);
						});
						return filtered;
					}
						function prepareInitialCodeRanges() {
							// Plain prose cannot open code or a tool. Require a clean line
							// boundary or an ordinary first word in the unchanged suffix.
							var added = options?.prependLength;
							if (added && !incrementalProjection && previousProjection?._windowCodeRanges &&
								added + previousProjection.source.length === textBuffer.length &&
								(textBuffer[added - 1] === '\n' || /^[a-z0-9]/i.test(previousProjection.source)) &&
								!/[`~\[]/.test(textBuffer.slice(0, added)) && textBuffer.endsWith(previousProjection.source)) {
								rawCodeRanges = previousProjection._windowCodeRanges.map(range =>
									({...range, start:range.start + added, end:range.end + added}));
								return true;
							}
							if (shouldYieldPreparation && window.codeRangesAsync) {
								return window.codeRangesAsync(textBuffer, container, true).then(function(result) {
									// Never repeat a failed multi-megabyte worker scan on the UI thread.
									// Reject into the queued renderer's escaped plaintext fallback.
									if (result === null) throw new Error('code-range worker unavailable');
									rawCodeRanges = result;
									return true;
								});
							}
							rawCodeRanges = window.codeRanges ? window.codeRanges(textBuffer, true) : [];
							return true;
						}
						function prepareCodeRanges() {
							if (textBuffer === parseSource) {
								codeRanges = excludeToolBlockCodeRanges(initialCodeRanges);
								return true;
							}
							if (shouldYieldPreparation && window.codeRangesAsync) {
								return window.codeRangesAsync(textBuffer, container, true).then(function(result) {
									if (result === null) throw new Error('code-range worker unavailable');
									codeRanges = excludeToolBlockCodeRanges(result);
									return true;
								});
							}
							codeRanges = excludeToolBlockCodeRanges(window.codeRanges ? window.codeRanges(textBuffer, true) : []);
							return true;
						}
						function preparationBudgetExpired(startedAt, processed) {
						return processed >= 64 || ((window.performance && performance.now ? performance.now() : Date.now()) - startedAt) >= 8;
					}
					function collectThinkingMatches() {
						var startedAt = window.performance && performance.now ? performance.now() : Date.now();
						var processed = 0;
						while ((match = thinkingPattern.exec(textBuffer)) !== null) {
							processed++;
							if (window.isInsideCodeRanges && window.isInsideCodeRanges(codeRanges, match.index, match.index + match[0].length)) {
								thinkingPattern.lastIndex = match.index + 1;
								if (preparationBudgetExpired(startedAt, processed)) return false;
								continue;
							}
							allMatches.push({ index: match.index, length: match[0].length, type: 'thinking', content: match[1] });
							if (preparationBudgetExpired(startedAt, processed)) return false;
						}
						return true;
					}
					function collectToolUsingMatches() {
						var startedAt = window.performance && performance.now ? performance.now() : Date.now();
						var processed = 0;
						while ((match = toolUsingPattern.exec(textBuffer)) !== null) {
							processed++;
							if (window.isInsideCodeRanges && window.isInsideCodeRanges(codeRanges, match.index, match.index + match[0].length)) {
								toolUsingPattern.lastIndex = match.index + 1;
								if (preparationBudgetExpired(startedAt, processed)) return false;
							continue;
					}
					var raw = match[1].trim();
					var pipeIdx = raw.indexOf(' | ');
					var toolName = pipeIdx >= 0 ? raw.substring(0, pipeIdx) : raw;
							var toolSecondary = pipeIdx >= 0 ? raw.substring(pipeIdx + 3) : '';
							allMatches.push({ index: match.index, length: match[0].length, type: 'using', name: toolName, normalizedName: window.normalizeStreamingToolName(toolName), secondary: toolSecondary });
							if (preparationBudgetExpired(startedAt, processed)) return false;
						}
						return true;
					}
					function collectToolResultBlockMatches() {
						var startedAt = window.performance && performance.now ? performance.now() : Date.now();
						var processed = 0;
						while ((match = toolResultBlockPattern.exec(textBuffer)) !== null) {
							processed++;
							if (window.isInsideCodeRanges && window.isInsideCodeRanges(codeRanges, match.index, match.index + match[0].length)) {
								toolResultBlockPattern.lastIndex = match.index + 1;
								if (preparationBudgetExpired(startedAt, processed)) return false;
							continue;
							}
							allMatches.push({ index: match.index, length: match[0].length, type: 'tool_result', name: match[1], normalizedName: window.normalizeStreamingToolName(match[1]), status: match[2], output: match[3] });
							if (preparationBudgetExpired(startedAt, processed)) return false;
						}
						return true;
					}
					function collectLegacyToolResultMatches() {
						var startedAt = window.performance && performance.now ? performance.now() : Date.now();
						var processed = 0;
						while ((match = toolResultLegacyPattern.exec(textBuffer)) !== null) {
							processed++;
							if (window.isInsideCodeRanges && window.isInsideCodeRanges(codeRanges, match.index, match.index + match[0].length)) {
								toolResultLegacyPattern.lastIndex = match.index + 1;
								if (preparationBudgetExpired(startedAt, processed)) return false;
							continue;
					}
					var dominated = allMatches.some(function(m) { return m.index <= match.index && m.index + m.length >= match.index + match[0].length; });
					if (!dominated) {
								allMatches.push({ index: match.index, length: match[0].length, type: 'tool_result', name: match[1], normalizedName: window.normalizeStreamingToolName(match[1]), status: match[2], output: match[3] });
							}
							if (preparationBudgetExpired(startedAt, processed)) return false;
						}
						return true;
					}
                    function collectCompactionMatches() {
                        var pattern = /^[\t ]*\[Compaction (started|done|failed)(?: \| (\d+))?\][\t ]*(?=\r?$)/gm;
                        var pending = null;
                        var activity;
                        while ((activity = pattern.exec(textBuffer)) !== null) {
                            var end = activity.index + activity[0].length;
                            if (window.isInsideCodeRanges && window.isInsideCodeRanges(codeRanges, activity.index, end)) continue;
                            if (transcriptToolRanges.some(function(range) { return activity.index >= range.start && activity.index < range.end; })) continue;
                            if (allMatches.some(function(item) { return item.type === 'thinking' && activity.index >= item.index && activity.index < item.index + item.length; })) continue;
                            var item = {type: 'compaction', index: activity.index, length: activity[0].length, state: activity[1], duration: Number(activity[2] || 0)};
                            if (item.state === 'started') {
                                pending = item;
                            } else if (pending) {
                                pending.state = item.state;
                                pending.duration = item.duration;
                                item.type = 'compaction_end';
                                pending = null;
                            }
                            allMatches.push(item);
                        }
                        return true;
                    }
					function buildSegments() {
						allMatches.sort(function(a, b) { return a.index - b.index; });
					var lastIndex = 0;
					allMatches.forEach(function(m) {
						if (m.index < lastIndex) return;
						if (m.index > lastIndex) {
								segments.push({ type: 'text', content: textBuffer.substring(lastIndex, m.index), index: lastIndex });
						}
						segments.push(m);
						lastIndex = m.index + m.length;
					});
					if (lastIndex < textBuffer.length) {
							segments.push({ type: 'text', content: textBuffer.substring(lastIndex), index: lastIndex });
						}
						return true;
					}
                    function checkpointSegments() {
                        if (!incrementalProjection || options?.preparedSegments) return true;
                        var cut = 0, blocked = false;
                        // An unmatched inline delimiter can turn later control markers
                        // into literal code when its closer arrives. Keep that Markdown
                        // provisional, while ignoring delimiters in opaque tool data and
                        // already recognized code spans/fences.
                        var protectedRanges = codeRanges.concat(segments.filter(function(seg) {
                            return seg.type === 'using' || seg.type === 'tool_result';
                        }).map(function(seg) { return {start:seg.index, end:seg.index + seg.length}; })).sort(function(a, b) { return a.start - b.start; });
                        var checkpointLimit = textBuffer.length, protectedIndex = 0;
                        var ticks = /`+/g, tick;
                        while (!extendOpenResult && (tick = ticks.exec(textBuffer)) !== null) {
                            while (protectedIndex < protectedRanges.length && protectedRanges[protectedIndex].end <= tick.index) protectedIndex++;
                            if (protectedIndex < protectedRanges.length && protectedRanges[protectedIndex].start <= tick.index) {
                                ticks.lastIndex = Math.max(ticks.lastIndex, protectedRanges[protectedIndex].end);
                                continue;
                            }
                            var slashes = 0;
                            for (var before = tick.index - 1; before >= 0 && textBuffer.charAt(before) === '\\'; before--) slashes++;
                            // Escaping a run consumes only its first backtick.
                            if (slashes % 2 && tick[0].length === 1) continue;
                            checkpointLimit = tick.index;
                            break;
                        }
                        // Retain incomplete controls and trailing Markdown in the mutable suffix.
                        // A complete opener is also safe: result matching is ledger-wide.
                        segments.forEach(function(seg) {
                            var end = seg.index + (seg.length || 0);
                            if (end > checkpointLimit) return;
                            var raw = extendOpenResult ? '' : textBuffer.slice(seg.index, end);
                            if (seg.type === 'compaction' && /\[Compaction started/.test(raw)) blocked = true;
                            if (seg.type === 'compaction_end' && /[\r\n]/.test(textBuffer.charAt(end))) { blocked = false; cut = end; }
                            if (blocked) return;
                            if (seg.type === 'using' && /[\r\n]/.test(textBuffer.charAt(end))) cut = end;
                            if ((seg.type === 'tool_result' && /\[\/Tool\][\t ]*(?:\r\n|\r|\n)$/.test(raw)) ||
                                (seg.type === 'thinking' && /\[\/Thinking\][\t ]*(?:\r\n|\r|\n)$/.test(raw))) cut = end;
                        });
                        var last = segments[segments.length - 1];
                        if (last?.type === 'tool_result' && (extendOpenResult || !/\[\/Tool\][\t ]*(?:\r\n|\r|\n)?$/.test(textBuffer.slice(last.index))) &&
                            textBuffer === parseSource && !cut && (extendOpenResult || /^[\t ]*\[Tool\s+\S+\s+(?:done|error)\][\t ]*(?:\r?\n|\r(?=[^\n]))/.test(textBuffer.slice(last.index))) && segments.every(function(seg) { return seg === last || (seg.type === 'text' && !seg.content.trim()); })) {
                            var scanBase = extendOpenResult ? openResult.scanFrom : (checkpoint?.offset || 0) + last.index;
                            var scanTail = sourceText.slice(scanBase), bracket = scanTail.lastIndexOf('[');
                            var scanFrom = bracket >= 0 && '[/Tool]'.startsWith(scanTail.slice(bracket)) ? scanBase + bracket : sourceText.length;
                            container._chatOpenResult = {source:sourceText, offset:checkpoint?.offset || 0,
                                scanFrom:scanFrom,
                                segments:segments.map(function(seg) { return Object.assign({}, seg); })};
                        }
                        var base = checkpoint ? checkpoint.normalizedLength : 0;
                        var unchangedPrefix = !checkpoint || checkpoint.normalizedPrefix === null;
                        var prefix = function() {
                            return checkpoint ? (unchangedPrefix ? sourceText.slice(0, checkpoint.offset) : checkpoint.normalizedPrefix) : '';
                        };
                        var committed = segments.filter(function(seg) { return seg.index + (seg.length || seg.content?.length || 0) <= cut; });
                        segments.forEach(function(seg) { seg.index += base; });
                        var prior = checkpoint ? checkpoint.segments : [];
                        if (cut > 0 && cut <= parseSource.length) {
                            // A substring can keep the entire transcript from this update alive.
                            // Detach only newly committed strings, never the growing provisional tail.
                            if (checkpoint) {
                                committed = window.structuredClone ? structuredClone(committed) : JSON.parse(JSON.stringify(committed));
                                segments = committed.concat(segments.slice(committed.length));
                            }
                            nextCheckpoint = {
                                offset: (checkpoint ? checkpoint.offset : 0) + cut,
                                normalizedLength: base + cut,
                                normalizedBytes: (checkpoint?.normalizedBytes || 0) + new TextEncoder().encode(textBuffer.slice(0, cut)).length,
                                normalizedPrefix: unchangedPrefix && textBuffer.slice(0, cut) === parseSource.slice(0, cut) ? null : prefix() + textBuffer.slice(0, cut),
                                segments: prior.concat(committed)
                            };
                        }
                        newSegments = segments;
                        committedSegments = committed;
                        segments = prior.concat(segments);
                        // Reuse the caller's string when no control cleanup changed its text.
                        textBuffer = unchangedPrefix && textBuffer === parseSource ? sourceText : prefix() + textBuffer;
                        return true;
                    }
					var markdownPreparationIndex = 0;
					function cleanPreparedText(text) {
						if (!text) return text;
						// Tool/thinking/status controls were already scoped and
						// extracted above. Do not run the general cleaner's code-range scans
						// again for every visible Markdown segment.
						text = text.replace(/<\/?\s*proposed_plan\s*>/gi, '');
						text = text.replace(/(^|(?:\r\n|\r|\n))[}\t {]*(?:to=)?multi_tool_use\.\S+[^\r\n]*(?:(\r\n|\r|\n)|$)/g, '$1$2');
						if (window.dedupTaskSummaries && (text.indexOf('Created ') !== -1 || text.indexOf('Edited ') !== -1)) text = window.dedupTaskSummaries(text);
						return text.replace(/\n{3,}/g, '\n\n').trim();
					}
					// Keep the final newline that trim() drops so the fence check can tell a
					// finished closing fence from one still streaming in.
					function markdownSource(raw, cleaned) {
						return cleaned && /\n[ \t]*$/.test(raw) ? cleaned + '\n' : cleaned;
					}
					function prepareLargeMarkdownSegments() {
						if (!shouldYieldPreparation || virtualOwner) return true;
						while (markdownPreparationIndex < segments.length) {
							var segment = segments[markdownPreparationIndex];
							var source = '';
							var targetProperty = '';
							if (segment.type === 'text') {
								markdownPreparationIndex++;
								if (segment.content.length < 64 * 1024) continue;
								source = cleanPreparedText(segment.content);
								targetProperty = 'renderedContent';
							} else if (segment.type === 'thinking') {
                                if (options?.virtualRow) { markdownPreparationIndex++; continue; }
								var thinkingParts = [];
								var thinkingTarget = null;
								var groupEnd = markdownPreparationIndex;
								while (groupEnd < segments.length) {
									var groupSegment = segments[groupEnd];
									if (groupSegment.type === 'thinking') {
										var thinkingText = groupSegment.content.trim();
										if (thinkingText) {
											if (!thinkingTarget) thinkingTarget = groupSegment;
											thinkingParts.push(thinkingText);
										}
										groupEnd++;
										continue;
									}
									if (groupSegment.type !== 'text' || groupSegment.content.trim().length >= 100) break;
									var nextThinking = false;
									for (var groupLookahead = groupEnd + 1; groupLookahead < segments.length; groupLookahead++) {
										if (segments[groupLookahead].type === 'thinking') { nextThinking = true; break; }
										if (segments[groupLookahead].type !== 'text') break;
									}
									if (!nextThinking) break;
									var interstitial = groupSegment.content.trim();
									if (interstitial) thinkingParts.push(interstitial);
									groupEnd++;
								}
								markdownPreparationIndex = Math.max(groupEnd, markdownPreparationIndex + 1);
								if (thinkingTarget) segment = thinkingTarget;
								source = thinkingParts.join('\n\n');
								targetProperty = 'thinkingRenderedContent';
							} else {
								markdownPreparationIndex++;
								continue;
							}
							if (source.length < 64 * 1024 || !window.renderChatMarkdownAsync) continue;
							if (!source) { segment[targetProperty] = ''; continue; }
							return window.renderChatMarkdownAsync(source, container).then(function(content) {
								if (content !== null) segment[targetProperty] = content;
								return markdownPreparationIndex >= segments.length ? true : false;
							});
						}
						return true;
					}
					function linkToolResults() {
						// A finalized byte window grows only at its beginning. Anchor IDs
						// to the unchanged end so prepending cannot rename visible tools.
                        var windowCursor = container.dataset?.outputWindow || '';
                        if (windowCursor.includes(':live-') || container.hasAttribute('data-output-context-offsets')) {
                            // Absolute source bytes survive both streaming appends and
                            // history prepends. Sparse pending calls carry their original offsets.
                            var contextText = container.dataset.outputContext || '';
                            var contextOffsets = JSON.parse(container.dataset.outputContextOffsets || '{}') || {};
                            var bodyStart = Number(windowCursor.split(':')[0] || 0);
                            var encoder = new TextEncoder();
                            var index = checkpoint?.normalizedLength || 0;
                            var bytes = checkpoint?.normalizedBytes || 0;
                            var contextBytes = encoder.encode(contextText).length;
                            function sourceIdentity(seg) {
                                if (seg.index < index) { index = 0; bytes = 0; }
                                bytes += encoder.encode(textBuffer.slice(index, seg.index)).length;
                                index = seg.index;
                                var absolute = seg.index < contextText.length ? contextOffsets[bytes] : bodyStart + bytes - contextBytes;
                                return absolute == null ? null : 'byte-' + absolute;
                            }
                            // Assign identities in source order, scanning only the new suffix.
                            // Both tools and thinking disclosures must survive history prepends.
                            (newSegments || segments).forEach(function(seg) {
                                if (seg.type !== 'using' && seg.type !== 'thinking') return;
                                var identity = sourceIdentity(seg);
                                if (identity !== null) {
                                    if (seg.type === 'using') seg.toolRenderID = 'tool-' + identity;
                                    else seg.thinkingRenderID = 'thinking-' + identity;
                                }
                            });
                            options = Object.assign({}, options, {toolIdentity:function(seg) { return seg.toolRenderID; }});
                        } else if (windowCursor || container._outputWindowSeed) {
                            options = Object.assign({}, options, {offset: -textBuffer.length, ordinal: -segments.filter(function(seg) { return seg.type === 'using'; }).length});
                        }
                        if (incrementalProjection && newSegments) {
                            function copyLedger(ledger) {
                                var queues = Object.create(null);
                                if (ledger) Object.keys(ledger.queues).forEach(function(name) { queues[name] = ledger.queues[name].slice(); });
                                return {queues:queues, ordinal:ledger ? ledger.ordinal : (options?.ordinal || 0), lastUsing:ledger?.lastUsing};
                            }
                            var ledger = copyLedger(checkpoint?.ledger);
                            if (nextCheckpoint) {
                                window.linkStreamingToolResults(committedSegments, Object.assign({}, options, {linkState:ledger, onToolChange:function(tool) { changedTools.add(tool); dirtyTools.set(tool, tool._version); }}));
                                nextCheckpoint.ledger = ledger;
                                ledger = copyLedger(ledger);
                            }
                            // A later delimiter can reinterpret provisional results as
                            // literal Markdown. Keep their effects out of committed
                            // calls and replace only the affected display rows.
                            previousProjection?._provisionalTools?.forEach(function(projected, tool) { changedTools.add(tool); });
                            return window.linkStreamingToolResults(nextCheckpoint ? newSegments.slice(committedSegments.length) : newSegments, Object.assign({}, options, {
                                linkState:ledger,
                                projectTool:function(tool) {
                                    if (!provisionalTools.has(tool)) provisionalTools.set(tool, Object.assign({}, tool));
                                    changedTools.add(tool);
                                    return provisionalTools.get(tool);
                                }
                            }));
                        }
						return window.linkStreamingToolResults(segments, options);
					}
				var preparationPhases = [
						prepareInitialCodeRanges,
						protectInitialToolBlocks,
						stripPreparedStatus,
						prepareCodeRanges,
					collectThinkingMatches,
					collectToolUsingMatches,
					collectToolResultBlockMatches,
						collectLegacyToolResultMatches,
                        collectCompactionMatches,
						buildSegments,
                        checkpointSegments,
						linkToolResults,
						prepareLargeMarkdownSegments
				];

				function projectRows(inputSegments) {
                    var rowSegments = inputSegments || segments;
					var rows = [], text = '', textStart = null, thinking = [];
					function flushTextRow() {
						if (cleanPreparedText(text)) rows.push({kind:'text', segments:[{type:'text',content:text}], sourceIndex:textStart});
						text = ''; textStart = null;
					}
					function flushThinkingRow() {
						if (thinking.length) rows.push({kind:'thinking', segments:thinking, sourceIndex:thinking[0].index});
						thinking = [];
					}
					rowSegments.forEach(function(seg, index) {
						if (seg.type === 'tool_result' || seg.type === 'compaction_end') return;
						if (seg.type === 'text') {
							var nextThinking = false;
							for (var next = index + 1; next < rowSegments.length; next++) {
								if (rowSegments[next].type === 'thinking') { nextThinking = true; break; }
								if (rowSegments[next].type !== 'text') break;
							}
							if (thinking.length && nextThinking && seg.content.trim().length < 100) thinking.push(seg);
							else { if (textStart === null) textStart = seg.index; text += seg.content; }
						} else if (seg.type === 'thinking') {
							if (!seg.content.trim()) return;
							if (text.trim()) { flushThinkingRow(); flushTextRow(); }
							thinking.push(seg);
						} else {
							flushThinkingRow(); flushTextRow();
							rows.push({kind:seg.type, segments:[seg], sourceIndex:seg.index});
						}
					});
					flushThinkingRow(); flushTextRow();
                    return rows;
				}                function projectIncrementalRows() {
                    var previous = checkpoint?.rows || [];
                    // Completed segments are sorted by source position. Locate the
                    // mutable tail without visiting every completed segment.
                    function suffix(items, row) {
                        if (!row) return items;
                        var low = 0, high = items.length;
                        while (low < high) {
                            var middle = (low + high) >>> 1;
                            if (items[middle].index < row.sourceIndex) low = middle + 1;
                            else high = middle;
                        }
                        return items.slice(low);
                    }
                    var keep = Math.max(0, previous.length - 2);
                    var changedFrom = keep;
                    var prefix = previous.slice(0, keep);
                    var pending = checkpoint ? suffix(checkpoint.segments, previous[keep]) : [];
                    var result;
                    if (nextCheckpoint) {
                        nextCheckpoint.rows = prefix.concat(projectRows(pending.concat(committedSegments)));
                        container._chatParseCheckpoint = nextCheckpoint;
                        var rows = nextCheckpoint.rows;
                        keep = Math.max(0, rows.length - 2);
                        changedFrom = Math.min(changedFrom, keep);
                        result = rows.slice(0, keep).concat(projectRows(suffix(nextCheckpoint.segments, rows[keep]).concat(newSegments.slice(committedSegments.length))));
                    } else result = newSegments ? prefix.concat(projectRows(pending.concat(newSegments))) : projectRows();
                    var indexes = checkpoint?.rowIndexes || new WeakMap();
                    var changed = new Set();
                    dirtyTools?.forEach(function(version, tool) { changedTools.add(tool); });
                    changedTools.forEach(function(tool) {
                        var index = indexes.get(tool);
                        if (index !== undefined && index < changedFrom) changed.add(index);
                    });
                    for (var index = changedFrom; index < result.length; index++) {
                        result[index].segments.forEach(function(seg) { if (seg.type === 'using') indexes.set(seg, index); });
                    }
                    if (nextCheckpoint) nextCheckpoint.rowIndexes = indexes;
                    provisionalTools.forEach(function(projected, tool) {
                        var index = indexes.get(tool);
                        if (index !== undefined) result[index] = Object.assign({}, result[index], {segments:[projected]});
                    });
                    if (checkpoint && previousProjection) rowDelta = {base:previousProjection, start:changedFrom, changed:Array.from(changed)};
                    return result;
                }

                if (extendOpenResult) {
                    segments = openResult.segments.map(function(seg) { return Object.assign({}, seg); });
                    var result = segments[segments.length - 1];
                    result.output += sourceText.slice(openResult.source.length);
                    result.length += sourceText.length - openResult.source.length;
                    preparationPhases = [checkpointSegments, linkToolResults];
                }
				if (cachedProjection) {
					preparationPhases = [];
					textBuffer = cachedProjection.normalized;
				} else if (options?.preparedSegments) {
					preparationPhases = options.activityShell ? [] : [prepareLargeMarkdownSegments];
				}
				function renderPreparedSegments() {
					if (virtualOwner && window.installChatVirtualRows) {
						var data = cachedProjection || {key:projectionKey, source:sourceText, normalized:textBuffer, offset:options?.offset || 0, models:projectIncrementalRows(), incremental:incrementalProjection};
                        if (!cachedProjection && !incrementalProjection && initialCodeRanges && textBuffer === sourceText && container.dataset.outputWindow) {
                            Object.defineProperty(data, '_windowCodeRanges', {value:initialCodeRanges});
                        }
                        // Provisional overlays are recomputed on each source revision;
                        // snapshots contain the displayed rows, not mutable ledger state.
                        if (!cachedProjection) Object.defineProperty(data, '_provisionalTools', {value:provisionalTools});
                        // Installation hints are transient, not navigation snapshot data.
                        if (!cachedProjection && rowDelta) Object.defineProperty(data, '_rowDelta', {value:rowDelta, configurable:true});
                        rowDelta = null; previousProjection = null;
						container.classList.remove('whitespace-pre-wrap');
						window.setChatRawContent(container, textBuffer);
						var toolStateKey = container._chatToolStateKey || projectionKey;
						// Models contain only source data and measurements; no rendered DOM.
						var installedToolVersions = dirtyTools ? new Map(dirtyTools) : null;
                        var installation = window.installChatVirtualRows(container, data, function(node, model, index, synchronous) {
							node._chatStreamStateKey = model.kind === 'thinking' ? toolStateKey + ':thinking:' + (data.offset + (model.segments[0].index || 0)) : projectionKey + ':row:' + index;
							node._chatToolStateKey = toolStateKey;
                            node._chatActivityOffset = data.offset;
							return window.renderStreamingContent(node, '', !synchronous, {virtualRow:true, preparedSegments:model.segments, thinkingShell:model.kind === 'thinking', activitySummary:model.activitySummary, activityShell:document.documentElement.getAttribute('data-output-detail') === 'compact' && (model.kind === 'using' || model.kind === 'thinking')});
						});
                        return Promise.resolve(installation).then(function(installed) {
                            if (installed !== false && container._streamRenderVersion === renderVersion && container._chatVirtualData === data) {
                                installedToolVersions?.forEach(function(version, tool) {
                                    if (dirtyTools.get(tool) === version) dirtyTools.delete(tool);
                                });
                            }
                            return installed;
                        });
					}
			if (!options?.virtualRow && window.discardChatVirtualRows) window.discardChatVirtualRows(container);
			if (!options?.virtualRow && window.materializeVirtualChatRows) window.materializeVirtualChatRows(container, {renderLazy:false});

			// Save open state of existing thinking sections before clearing.
			// Uses both a local array (fast path for same-call re-renders) and a
			// persistent window._thinkingOpenStates map (survives morph:outerHTML DOM replacement).
			var containerKey = _thinkingStateKey(container);
			var toolContainerKey = container._chatToolStateKey || containerKey;
			var toolExecution = container.closest('[data-exec-id]');
			if (toolExecution && toolContainerKey) {
				var toolExecutionID = toolExecution.getAttribute('data-exec-id');
				var prefixes = window._toolOutputStateOwners.get(toolExecutionID);
				if (!prefixes) window._toolOutputStateOwners.set(toolExecutionID, prefixes = new Set());
				prefixes.add(toolContainerKey);
			}
            if (options?.activityShell) {
                var first = segments[0];
                var firstKey = first.type === 'using' ? first.toolRenderID : (first.thinkingRenderID || 'thinking-' + ((first.index || 0) + (container._chatActivityOffset || 0)));
                var activityKey = (toolContainerKey || 'chat') + ':activity:' + firstKey;
                var existingActivity = container.querySelector('.stream-activity');
                if (existingActivity?.getAttribute('data-tool-disclosure-key') !== activityKey) existingActivity = null;
                var activity = existingActivity || document.createElement('div'); activity.className = 'stream-activity';
                activity._contentNeedsUpdate = true;
                activity.setAttribute('data-tool-disclosure-key', activityKey);
                if (options.activitySummary) activity._activitySummary = {count:options.activitySummary.count, failures:options.activitySummary.failures, running:options.activitySummary.running ? {name:toolDisplayName(options.activitySummary.running.name)} : null};
                else activity._activityTools = segments.filter(function(seg) { return seg.type === 'using'; }).map(function(seg) {
                    return {name:toolDisplayName(seg.name), status:seg.completed ? (seg.resultStatus === 'error' ? 'error' : 'done') : 'running'};
                });
                var toggle = existingActivity?.querySelector('.stream-activity-summary') || document.createElement('button'); toggle.type = 'button'; toggle.className = 'stream-activity-summary';
                toggle.innerHTML = '<span class="tool-disclosure-caret" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m9 6 6 6-6 6"/></svg></span><span class="stream-activity-label"></span>';
                var content = existingActivity?.querySelector('.stream-activity-body') || document.createElement('div'); content.className = 'stream-activity-body';
                if (!existingActivity) activity.append(toggle, content);
                activity._ensureActivityContent = function(expanded) {
                    if (!expanded) {
                        // Full-mode groups already contain rendered tools but have
                        // no lazy mounted flag when adopted by a Compact shell.
                        if (!activity._contentMounted && !content.hasChildNodes()) return;
                        activity._contentGeneration = (activity._contentGeneration || 0) + 1;
                        if (content.hasAttribute('data-chat-virtual-owner')) window.discardChatVirtualRows(content);
                        content.replaceChildren();
                        activity._contentMounted = false;
                        activity._contentPromise = null;
                        return;
                    }
                    if (activity._contentMounted && !activity._contentNeedsUpdate) return activity._contentPromise;
                    activity._contentMounted = true;
                    activity._contentNeedsUpdate = false;
                    // The group shell stays mounted; its expanded work keeps the usual
                    // per-tool virtual window instead of constructing the entire group.
                    var models = [], thinking = [];
                    function flush() { if (thinking.length) models.push({kind:'thinking',segments:thinking}); thinking = []; }
                    segments.forEach(function(seg) {
                        if (seg.type === 'thinking') thinking.push(seg);
                        else { flush(); models.push({kind:seg.type,segments:[seg]}); }
                    });
                    flush();
                    var generation = activity._contentGeneration = (activity._contentGeneration || 0) + 1;
                    var pendingContent = Promise.resolve().then(function() {
                        if (activity._contentGeneration !== generation) return;
                        if (!activity.isConnected) { activity._contentMounted = false; return; }
                        return window.installChatVirtualRows(content, {models:models, ungrouped:true}, function(node, model, index, synchronous) {
                            node._chatToolStateKey = toolContainerKey;
                            node._chatStreamStateKey = activityKey + ':detail:' + index;
                            node._chatActivityOffset = container._chatActivityOffset;
                            return window.renderStreamingContent(node, '', !synchronous, {virtualRow:true, preparedSegments:model.segments, activityContent:true});
                        });
                    }).finally(function() {
                        if (activity._contentPromise === pendingContent) activity._contentPromise = null;
                    });
                    activity._contentPromise = pendingContent;
                    pendingContent.catch(console.error);
                    return pendingContent;
                };
                toggle.onclick = function() {
                    var expanded = toggle.getAttribute('aria-expanded') !== 'true';
                    window._toolOutputRowStates[activityKey] = {expanded:expanded};
                    window.syncToolDisclosures(activity);
                    if (window.refreshVirtualChatRows) window.refreshVirtualChatRows(container);
                };
                var focused = container.contains(document.activeElement) && document.activeElement.matches('.stream-activity-summary');
                if (!existingActivity) container.replaceChildren(activity);
                window.syncToolDisclosures(container);
                if (focused) toggle.focus({preventScroll:true});
                return true;
            }

			// Tail-local indexes support incremental rerenders. Also keep the complete
			// bubble snapshot for server-markup hydration after a morph.
			function persistThinkingStates() {
				if (!container.isConnected) return;
				var states = Array.from(container.querySelectorAll('details.stream-thinking'), function(d) { return d.open; });
				if (containerKey && states.length) window.rememberThinkingOpenStates(containerKey, states);
				var owner = container._chatThinkingOwner;
				if (owner && owner.contains(container)) {
					var ownerKey = _thinkingStateKey(owner);
					if (ownerKey) window.rememberThinkingOpenStates(ownerKey, Array.from(owner.querySelectorAll('details.stream-thinking'), function(d) { return d.open; }));
				}
			}
			var prevThinkingStates = [];
			container.querySelectorAll('details.stream-thinking').forEach(function(d) {
					prevThinkingStates.push(d.open);
				});

			// Preserve per-tool output scroll state across streaming re-renders.
			// The renderer rebuilds the container on each chunk, so each tool output
			// block must independently remember whether it was pinned to bottom.
			var prevToolBodyScrollStates = {};
			container.querySelectorAll('.stream-tool-body-scroll').forEach(function(el) {
				var toolID = el.getAttribute('data-tool-render-id') || '';
				var rowKind = el.getAttribute('data-tool-row') || '';
				if (!toolID || !rowKind) return;
				var pinned = el.getAttribute('data-scroll-pinned') !== 'false';
				var scrollState = { scrollTop: el.scrollTop || 0, pinned: pinned };
				prevToolBodyScrollStates[toolID + ':' + rowKind] = scrollState;
				var persistentStateKey = (toolContainerKey || 'chat') + ':' + toolID + ':' + rowKind;
				var persistentState = window._toolOutputRowStates[persistentStateKey] || {};
				persistentState.scrollTop = scrollState.scrollTop;
				persistentState.pinned = scrollState.pinned;
				window._toolOutputRowStates[persistentStateKey] = persistentState;
			});
			if (containerKey && prevThinkingStates.length > 0) {
					window.rememberThinkingOpenStates(containerKey, prevThinkingStates.slice());
				}
			// If no local states found (DOM was replaced by morph), restore from persistent store
			if (prevThinkingStates.length === 0 && containerKey && window._thinkingOpenStates.has(containerKey)) {
					prevThinkingStates = window._thinkingOpenStates.get(containerKey);
				}

			// Remove pre-wrap styling from streaming container since we're creating
			// properly-styled .chat-markdown children (pre-wrap leaks via inheritance
			// and causes extra spacing in markdown/task-link elements)
			var renderFragment = document.createDocumentFragment();

			var chevronSvg = '<svg class="thinking-toggle" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m9 6 6 6-6 6"/></svg>';
			var checkSvg = '<svg class="tool-status-icon tool-status-done" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2.5"><path stroke-linecap="round" stroke-linejoin="round" d="M5 13l4 4L19 7"/></svg>';
			var errorSvg = '<svg class="tool-status-icon tool-status-error" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2.5"><path stroke-linecap="round" stroke-linejoin="round" d="M6 18L18 6M6 6l12 12"/></svg>';

			var pendingText = '';
			var pendingThinking = []; // accumulate consecutive thinking blocks
			var pendingThinkingRenderedContent = null;
            var pendingThinkingID = 0;
            var retainedThinking = [];
            var previousThinking = container.querySelector('details.stream-thinking') ? new Map(Array.from(container.querySelectorAll('details.stream-thinking'), function(details) {
                return [details.getAttribute('data-activity-id'), details];
            })) : null;
			var pendingLargeToolOutputs = [];
			function flushThinking() {
				if (pendingThinking.length === 0) return;
				// Merge all consecutive thinking blocks into one collapsible element
				var merged = pendingThinking.join('\n\n');
				pendingThinking = [];
                var thinkingID = pendingThinkingID;
                var stableThinkingKey = thinkingID.startsWith('thinking-byte-') ? (toolContainerKey || 'chat') + ':' + thinkingID : null;
                var previous = previousThinking?.get(thinkingID);
                var details = previous || document.createElement('details');
                var body = previous?.querySelector('.stream-thinking-body');
                if (!previous) {
                    details.className = 'stream-thinking';
                    details.setAttribute('data-activity-id', thinkingID);
                    if (stableThinkingKey) {
                        details.open = window._toolOutputRowStates[stableThinkingKey]?.expanded === true;
                        details.addEventListener('toggle', function() {
                            if (details.isConnected) window._toolOutputRowStates[stableThinkingKey] = {expanded:details.open};
                        });
                    }
                    details.addEventListener('toggle', persistThinkingStates);
                    var summary = document.createElement('summary');
                    summary.innerHTML = chevronSvg + '<span>Thinking\u2026</span>';
                    body = document.createElement('div');
                    body.className = 'stream-thinking-body';
                    details.appendChild(summary); details.appendChild(body);
                    details.addEventListener('toggle', function() { if (details.open) details._ensureThinkingContent(); });
                }
                var preparedThinking = pendingThinkingRenderedContent;
                pendingThinkingRenderedContent = null;
                if (details._thinkingSource !== merged) {
                    var wasMounted = previous && (details._thinkingMounted || body.childNodes.length > 0);
                    details._thinkingSource = merged;
                    details._thinkingGeneration = (details._thinkingGeneration || 0) + 1;
                    details._thinkingMounted = false;
                    details._thinkingPromise = null;
                    function commitThinking(content) {
                        if (content === null) return;
                        if (typeof content === 'string') {
                            var template = document.createElement('template');
                            template.innerHTML = content;
                            content = template.content;
                        }
                        // Adopt both synchronous and worker template nodes before
                        // matching links against URLs resolved in the live document.
                        var fragment = document.createDocumentFragment();
                        fragment.appendChild(content);
                        window.prepareChatMath?.(fragment, body);
                        window.prepareChatSVG?.(fragment, body);
                        window.OVFileViewer?.prepareStream(fragment, body);
                        if (window.OVFileViewer?.commitStream) window.OVFileViewer.commitStream(fragment, body);
                        else body.replaceChildren(fragment);
                        if (details.isConnected) return window.renderMermaidDiagrams?.(details);
                    }
                    details._ensureThinkingContent = function(synchronous) {
                        if (details._thinkingMounted) {
                            if (synchronous && details._thinkingPromise) {
                                // Printing owns this revision; a pending worker must
                                // not replace the body again after the synchronous render.
                                details._thinkingGeneration++;
                                details._thinkingPromise = null;
                                return commitThinking(window.renderChatMarkdown(merged));
                            }
                            return details._thinkingPromise;
                        }
                        details._thinkingMounted = true;
                        if (preparedThinking !== null) return commitThinking(preparedThinking);
                        if (options?.virtualRow && !synchronous && merged.length >= 64 * 1024 && window.renderChatMarkdownAsync) {
                            var generation = details._thinkingGeneration;
                            var pending = window.renderChatMarkdownAsync(merged, body).then(function(content) {
                                if (details._thinkingGeneration === generation) return commitThinking(content);
                            }).finally(function() {
                                if (details._thinkingPromise === pending) details._thinkingPromise = null;
                            });
                            details._thinkingPromise = pending;
                            return pending;
                        }
                        if (window.renderChatMarkdown) return commitThinking(window.renderChatMarkdown(merged));
                        body.textContent = merged; body.style.whiteSpace = 'pre-wrap';
                    };
                    if (wasMounted || details.open || !options?.virtualRow) details._ensureThinkingContent();
                }
                if (previous) {
                    // Fold the shell first, then move the live disclosure during
                    // commit. Detaching it here would reload any embedded iframe.
                    var shell = document.createElement('details');
                    shell.className = 'stream-thinking';
                    shell.setAttribute('data-activity-id', thinkingID);
                    retainedThinking.push([shell, details]);
                    renderFragment.appendChild(shell);
                } else renderFragment.appendChild(details);
            }

			function flushText() {
				if (!pendingText) return;
					var t = cleanPreparedText(pendingText);
				if (!t) { pendingText = ''; return; }
				var div = document.createElement('div');
				div.className = 'chat-markdown';
				div._chatMarkdownSource = markdownSource(pendingText, t);
				if (window.renderChatMarkdown) {
					div.innerHTML = window.renderChatMarkdown(t);
					if (window.addCodeCopyButtons) window.addCodeCopyButtons(div);
				} else {
					div.textContent = t;
					div.classList.add('whitespace-pre-wrap');
				}
				renderFragment.appendChild(div);
				pendingText = '';
			}

			// Helper: build tool body grid with IN/OUT rows
			function collectWebSearchSources(value) {
				var sources = [];
				var seen = Object.create(null);
				function visit(item) {
					if (!item) return;
					if (Array.isArray(item)) {
						item.forEach(visit);
						return;
					}
					if (typeof item !== 'object') return;
					var url = typeof item.url === 'string' ? item.url : (typeof item.link === 'string' ? item.link : '');
					if (url && /^https?:\/\//i.test(url) && !seen[url]) {
						seen[url] = true;
						var title = typeof item.title === 'string' ? item.title : (typeof item.name === 'string' ? item.name : '');
						var snippet = typeof item.snippet === 'string' ? item.snippet : (typeof item.description === 'string' ? item.description : '');
						var domain = typeof item.domain === 'string' ? item.domain : '';
						if (!domain) {
							try { domain = new URL(url).hostname; } catch (_) {}
						}
						sources.push({ url: url, title: title || domain || url, snippet: snippet, domain: domain });
					}
					Object.keys(item).forEach(function(key) {
						var child = item[key];
						if (child && typeof child === 'object') visit(child);
					});
				}
				visit(value);
				return sources;
			}

			function appendWebSearchSources(container, sources) {
				if (!sources.length) return;
				var list = document.createElement('div');
				list.className = 'stream-web-search-sources';
				var heading = document.createElement('div');
				heading.className = 'stream-web-search-sources-heading';
				heading.textContent = 'Sources';
				list.appendChild(heading);
				sources.forEach(function(source) {
					var link = document.createElement('a');
					link.className = 'stream-web-search-source';
					link.href = source.url;
					link.target = '_blank';
					link.rel = 'noopener noreferrer';
					var title = document.createElement('span');
					title.className = 'stream-web-search-source-title';
					title.textContent = source.title;
					link.appendChild(title);
					if (source.domain) {
						var domain = document.createElement('span');
						domain.className = 'stream-web-search-source-domain';
						domain.textContent = source.domain;
						link.appendChild(domain);
					}
					if (source.snippet) {
						var snippet = document.createElement('span');
						snippet.className = 'stream-web-search-source-snippet';
						snippet.textContent = source.snippet;
						link.appendChild(snippet);
					}
					list.appendChild(link);
				});
				container.appendChild(list);
			}

			function buildToolBody(seg) {
				var hasIn = false;
				var inLabel = '';
				var inContent = '';
				var dn = toolDisplayName(seg.name);
				function rowStateKey(rowKind) {
					return (toolContainerKey || 'chat') + ':' + (seg.toolRenderID || '') + ':' + rowKind;
				}
				function trackScrollPin(el, stateKey) {
					el.setAttribute('data-scroll-pinned', 'true');
					el.addEventListener('scroll', function() {
						// Removing an old virtual row can queue a clamped scroll event.
						// It must not overwrite the replacement row's saved position.
						if (!el.isConnected) return;
						var pinned = (el.scrollHeight - el.scrollTop - el.clientHeight) <= 2;
						el.setAttribute('data-scroll-pinned', pinned ? 'true' : 'false');
						var state = window._toolOutputRowStates[stateKey] || {};
						state.scrollTop = el.scrollTop || 0;
						state.pinned = pinned;
						window._toolOutputRowStates[stateKey] = state;
					}, { passive: true });
				}

				function addToolCopy(parent, text, label) {
					var button = document.createElement('button');
					button.type = 'button';
					button.className = 'stream-tool-copy btn btn-xs btn-ghost btn-square';
					button.setAttribute('aria-label', 'Copy full tool ' + label);
					button.setAttribute('data-tooltip-disabled', '');
					var copyPath = 'M8 16H6a2 2 0 01-2-2V6a2 2 0 012-2h8a2 2 0 012 2v2m-6 12h8a2 2 0 002-2v-8a2 2 0 00-2-2h-8a2 2 0 00-2 2v8a2 2 0 002 2z';
					button.innerHTML = '<svg xmlns="http://www.w3.org/2000/svg" class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" aria-hidden="true"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="' + copyPath + '"></path></svg><span class="sr-only" aria-live="polite">Copy</span>';
					var feedback = button.querySelector('span');
					var icon = button.querySelector('path');
					button.addEventListener('click', async function(event) {
						event.preventDefault(); event.stopPropagation();
						try {
							await navigator.clipboard.writeText(text);
							feedback.textContent = 'Copied';
							icon.setAttribute('d', 'M5 13l4 4L19 7');
						} catch (_) {
							feedback.textContent = 'Copy failed';
							icon.setAttribute('d', 'M6 18L18 6M6 6l12 12');
						}
					});
					parent.classList.add('stream-tool-has-copy');
					parent.appendChild(button);
				}

				function toolTextClip(pre) {
					var text = document.createElement('span');
					text.className = 'stream-tool-text-clip';
					pre.appendChild(text);
					return text;
				}

				// Extract IN content based on tool type
				if ((dn === 'Bash' || dn === 'Shell') && seg.secondary) {
					hasIn = true;
					inLabel = 'IN';
					inContent = seg.secondary;
				} else if (dn === 'Grep' && seg.secondary) {
					hasIn = true;
					inLabel = 'IN';
					inContent = seg.secondary;
				}

				var outputText = seg.resultOutput ? seg.resultOutput.trim() : '';
				// Decode only after transcript parsing, never before marker matching.
				outputText = outputText.replace(/&(?:amp|#91);/g, function(entity) {
					return entity === '&amp;' ? '&' : '[';
				});
				var webSearchSources = [];
				if (window.normalizeStreamingToolName(seg.name) === 'web_search' && outputText.indexOf('web-search-json:') === 0) {
					try {
						var encodedPayload = outputText.substring('web-search-json:'.length).replace(/-/g, '+').replace(/_/g, '/');
						while (encodedPayload.length % 4) encodedPayload += '=';
						var binaryPayload = atob(encodedPayload);
						var payloadBytes = new Uint8Array(binaryPayload.length);
						for (var payloadIndex = 0; payloadIndex < binaryPayload.length; payloadIndex++) payloadBytes[payloadIndex] = binaryPayload.charCodeAt(payloadIndex);
						var webSearchPayload = JSON.parse(new TextDecoder().decode(payloadBytes));
						if (webSearchPayload && typeof webSearchPayload === 'object') {
							outputText = typeof webSearchPayload.output === 'string' ? webSearchPayload.output.trim() : '';
							webSearchSources = collectWebSearchSources(webSearchPayload.results);
							if (webSearchSources.length === 0 && webSearchPayload.results != null) {
								var rawResults = JSON.stringify(webSearchPayload.results, null, 2);
								outputText += (outputText ? '\n\n' : '') + 'Search results:\n' + rawResults;
							}
						}
					} catch (_) {}
				}
				var hasOut = outputText !== '';
				if (webSearchSources.length > 0) hasOut = true;
				if (!hasIn && !hasOut) return null;

				var body = document.createElement('div');
				body.className = 'stream-tool-body';
				var grid = document.createElement('div');
				grid.className = 'stream-tool-body-grid';

				if (hasIn) {
					var inRow = document.createElement('div');
					inRow.className = 'stream-tool-body-row';
					var inLbl = document.createElement('div');
					inLbl.className = 'stream-tool-body-label';
					inLbl.textContent = inLabel;
					var inVal = document.createElement('div');
					inVal.className = 'stream-tool-body-content';
					var inScroll = document.createElement('div');
					inScroll.className = 'stream-tool-body-static';
					inScroll.setAttribute('data-tool-render-id', seg.toolRenderID || '');
					inScroll.setAttribute('data-tool-row', 'in');
					var inPre = document.createElement('pre');
					inPre.className = 'stream-tool-output-text';
					toolTextClip(inPre).textContent = inContent;
					inScroll.appendChild(inPre);
					inVal.appendChild(inScroll);
					addToolCopy(inVal, inContent, 'input');
					inRow.appendChild(inLbl);
					inRow.appendChild(inVal);
					grid.appendChild(inRow);
				}

				if (hasOut) {
					var outRow = document.createElement('div');
					outRow.className = 'stream-tool-body-row';
					var outLbl = document.createElement('div');
					outLbl.className = 'stream-tool-body-label';
					outLbl.textContent = 'OUT';
					var outVal = document.createElement('div');
					outVal.className = 'stream-tool-body-content';
					var lineCount = toolOutputLineCount(outputText);
					var shouldCollapse = lineCount > 1 && lineCount > resolveToolOutputLineCapacity();
					var stateKey = rowStateKey('out');
					var rowState = window._toolOutputRowStates[stateKey] || {};
					var expanded = shouldCollapse ? rowState.expanded === true : true;
					var outScroll = null;
					var preview = null;
					var toggle = null;
					var materializationVersion = 0;

					function hydrateOutputLinks() {
						if (outputText.includes('[TASK_ID:') && window.convertTaskLinksInMessage) window.convertTaskLinksInMessage(outVal);
						if (outputText.includes('[TASK_EDITED:') && window.convertTaskEditLinksInMessage) window.convertTaskEditLinksInMessage(outVal);
					}
					function restoreOutputScroll() {
						if (!outScroll || !shouldCollapse) return;
						if (rowState.pinned === false) {
							outScroll.scrollTop = rowState.scrollTop || 0;
							outScroll.setAttribute('data-scroll-pinned', 'false');
						} else {
							outScroll.scrollTop = Number.MAX_SAFE_INTEGER;
							outScroll.setAttribute('data-scroll-pinned', 'true');
						}
					}
					function materializeOutput(useInitialChunkQueue) {
						if (outScroll) return;
						var version = ++materializationVersion;
						outScroll = document.createElement('div');
						outScroll.className = shouldCollapse ? 'stream-tool-body-scroll' : 'stream-tool-body-static';
						outScroll.setAttribute('data-tool-render-id', seg.toolRenderID || '');
						outScroll.setAttribute('data-tool-row', 'out');
						if (shouldCollapse) trackScrollPin(outScroll, stateKey);
						var outPre = document.createElement('pre');
						outPre.className = 'stream-tool-output-text';
						var outText = toolTextClip(outPre);
						outScroll.appendChild(outPre);
						if (toggle && toggle.parentNode === outVal) outVal.insertBefore(outScroll, toggle); else outVal.appendChild(outScroll);
						if (useInitialChunkQueue && shouldYieldPreparation && outputText.length > 64 * 1024) {
							pendingLargeToolOutputs.push({ node: outText, text: outputText, offset: 0 });
							return;
						}
						if (outputText.length <= 64 * 1024) {
							outText.textContent = outputText;
							hydrateOutputLinks();
							restoreOutputScroll();
							return;
						}
						var offset = 0;
						function appendOutputChunk() {
							if (!outScroll || version !== materializationVersion) return;
							var end = Math.min(offset + 64 * 1024, outputText.length);
							outText.appendChild(document.createTextNode(outputText.substring(offset, end)));
							offset = end;
							if (offset < outputText.length) {
								// Yield to input without the minimum delay for nested timers.
								if (window.scheduler && typeof window.scheduler.postTask === 'function') {
									window.scheduler.postTask(appendOutputChunk);
								} else {
									setTimeout(appendOutputChunk, 0);
								}
								return;
							}
							hydrateOutputLinks();
							restoreOutputScroll();
						}
						appendOutputChunk();
					}
					function collapseOutput() {
						materializationVersion++;
						if (outScroll && outScroll.parentNode === outVal) outVal.removeChild(outScroll);
						outScroll = null;
					}
					function updateToggle() {
						if (preview) preview.hidden = expanded;
						if (!toggle) return;
						toggle.setAttribute('aria-expanded', expanded ? 'true' : 'false');
						toggle.textContent = (expanded ? 'Hide output (' : 'Show output (') + lineCount + ' lines)';
					}

					if (shouldCollapse) {
						preview = document.createElement('pre');
						preview.className = 'stream-tool-output-preview stream-tool-output-text';
						toolTextClip(preview).textContent = toolOutputPreview(outputText);
						outVal.appendChild(preview);
						toggle = document.createElement('button');
						toggle.type = 'button';
						toggle.className = 'stream-tool-output-toggle';
						updateToggle();
						toggle.addEventListener('click', function() {
							expanded = !expanded;
							rowState.expanded = expanded;
							window._toolOutputRowStates[stateKey] = rowState;
							updateToggle();
							if (expanded) materializeOutput(false);
							else collapseOutput();
						});
						outVal.appendChild(toggle);
					}
					if (expanded && outputText) materializeOutput(true);
					appendWebSearchSources(outVal, webSearchSources);
					if (outputText) addToolCopy(outVal, outputText, 'output');

					outRow.appendChild(outLbl);
					outRow.appendChild(outVal);
					grid.appendChild(outRow);
				}

				body.appendChild(grid);
				return body;
			}

			function renderSegment(seg, idx) {
				if (seg.type === 'text') {
					if (Object.prototype.hasOwnProperty.call(seg, 'renderedContent')) {
						flushThinking();
						flushText();
						if (!seg.renderedContent) return;
						var rendered = document.createElement('div');
						rendered.className = 'chat-markdown';
						rendered._chatMarkdownSource = markdownSource(seg.content, cleanPreparedText(seg.content));
						if (typeof seg.renderedContent === 'string') rendered.innerHTML = seg.renderedContent;
						else rendered.appendChild(seg.renderedContent);
						if (window.addCodeCopyButtons) window.addCodeCopyButtons(rendered);
						renderFragment.appendChild(rendered);
						return;
					}
					// If we're accumulating thinking and this text is a short fragment
					// between thinking blocks, absorb it into thinking instead of
					// rendering it as visible text (these are typically tool output
					// fragments that leaked between thinking blocks).
					if (pendingThinking.length > 0) {
						var nextThinking = false;
						for (var ni = idx + 1; ni < segments.length; ni++) {
							if (segments[ni].type === 'thinking') { nextThinking = true; break; }
							if (segments[ni].type !== 'text') break;
						}
						if (nextThinking && seg.content.trim().length < 100) {
							// Absorb short inter-thinking text into thinking context
							var trimmed = seg.content.trim();
							if (trimmed) pendingThinking.push(trimmed);
							return;
						}
					}
					pendingText += seg.content;
					return;
				}
				if (seg.type === 'tool_result' || seg.type === 'compaction_end') return;

				if (seg.type === 'thinking') {
					var c = seg.content.trim();
					if (c) {
						// If there's pending text, flush it before starting thinking
						if (pendingText.trim()) {
							flushThinking();
							flushText();
						}
						if (Object.prototype.hasOwnProperty.call(seg, 'thinkingRenderedContent')) pendingThinkingRenderedContent = seg.thinkingRenderedContent;
						if (!pendingThinking.length) pendingThinkingID = seg.thinkingRenderID || 'thinking-' + ((seg.index || 0) + (options?.offset || container._chatActivityOffset || 0));
                        pendingThinking.push(c);
					}
					return;
				}

				// Non-thinking, non-text segment — flush accumulated thinking and text
				flushThinking();
				flushText();

                if (seg.type === 'compaction') {
                    var pair = container.closest('[data-exec-status]');
                    if (seg.state === 'started' && pair && /^(completed|failed|cancelled)$/.test(pair.getAttribute('data-exec-status'))) seg.state = 'interrupted';
                    var activity = document.createElement('div');
                    activity.className = 'stream-tool';
                    activity.setAttribute('data-compaction-state', seg.state);
                    activity.setAttribute('role', 'status');
                    var summary = document.createElement('div');
                    summary.className = 'stream-tool-summary';
                    if (seg.state === 'started') {
                        var spinner = document.createElement('span');
                        spinner.className = 'loading loading-spinner tool-spinner';
                        summary.appendChild(spinner);
                    } else {
                        var icon = document.createElement('template');
                        icon.innerHTML = seg.state !== 'done' ? errorSvg : checkSvg;
                        summary.appendChild(icon.content.cloneNode(true));
                    }
                    var label = document.createElement('span');
                    label.className = 'tool-name-text';
                    label.textContent = seg.state === 'interrupted' ? 'Compaction interrupted' : seg.state === 'started' ? 'Compacting context…' :
                        (seg.state === 'done' ? 'Context compacted' : 'Compaction failed') + ' · ' + (seg.duration / 1000).toFixed(1) + 's';
                    summary.appendChild(label);
                    activity.appendChild(summary);
                    renderFragment.appendChild(activity);
                    return;
                }

				if (seg.type === 'using') {
					var wrap = document.createElement('div');
					wrap.className = 'stream-tool';
					wrap.setAttribute('data-tool-render-id', seg.toolRenderID || '');
					wrap.setAttribute('data-tool-name', seg.normalizedName || seg.name || '');
                    wrap.setAttribute('data-tool-status', seg.completed ? (seg.resultStatus === 'error' ? 'error' : 'done') : 'running');
					// Header: status icon or spinner, display name, secondary
					var header = document.createElement('div');
					header.className = 'stream-tool-summary';
					if (seg.completed) {
						var iconTemplate = document.createElement('template');
						iconTemplate.innerHTML = (seg.resultStatus === 'error') ? errorSvg : checkSvg;
						if (iconTemplate.content && iconTemplate.content.firstChild) {
							header.appendChild(iconTemplate.content.firstChild);
						}
					} else {
						var spinner = document.createElement('span');
						spinner.className = 'loading loading-spinner tool-spinner';
						header.appendChild(spinner);
					}
					var dn = toolDisplayName(seg.name);
					var nameSpan = document.createElement('span');
					nameSpan.className = 'tool-name-text';
					nameSpan.textContent = dn;
					header.appendChild(nameSpan);
					// Show secondary in header for file-based tools (filename), but NOT for bash/shell/grep
					// (those show their input in the IN row instead to avoid duplication)
					if (seg.secondary && dn !== 'Bash' && dn !== 'Shell' && dn !== 'Grep') {
						var secondarySpan = document.createElement('span');
						secondarySpan.className = 'tool-name-secondary';
						secondarySpan.textContent = seg.secondary;
						header.appendChild(secondarySpan);
					}
					wrap.appendChild(header);

					// Body grid with IN/OUT rows
					var toolBody = buildToolBody(seg);
					if (toolBody) wrap.appendChild(toolBody);

					renderFragment.appendChild(wrap);
				}
			}
            function foldActivity() {
                if (options?.activityContent) return;
                // Group adjacent work, never assistant prose or interactive content.
                var group = null, body = null, groupIndex = 0;
                Array.from(renderFragment.children).forEach(function(node) {
                    if (!node.matches('.stream-tool[data-tool-render-id], details.stream-thinking')) { group = null; return; }
                    if (!group) {
                        group = document.createElement('div'); group.className = 'stream-activity';
                        var execution = container.closest('[data-exec-status]');
                        group.setAttribute('data-activity-terminal', String(!!execution && /^(completed|failed|cancelled)$/.test(execution.getAttribute('data-exec-status'))));
                        var firstKey = node.getAttribute('data-tool-render-id') || node.getAttribute('data-activity-id') || 'thinking-' + groupIndex;
                        group.setAttribute('data-tool-disclosure-key', (toolContainerKey || 'chat') + ':activity:' + firstKey);
                        groupIndex++;
                        var button = document.createElement('button'); button.type = 'button';
                        button.className = 'stream-activity-summary';
                        var caret = document.createElement('span'); caret.className = 'tool-disclosure-caret'; caret.setAttribute('aria-hidden', 'true');
                        caret.innerHTML = chevronSvg;
                        var label = document.createElement('span'); label.className = 'stream-activity-label';
                        button.append(caret, label);
                        body = document.createElement('div'); body.className = 'stream-activity-body';
                        group.append(button, body); renderFragment.insertBefore(group, node);
                        (function(fold, toggle, content) {
                            toggle.onclick = function() {
                                var expanded = toggle.getAttribute('aria-expanded') !== 'true';
                                window._toolOutputRowStates[fold.getAttribute('data-tool-disclosure-key')] = {expanded:expanded};
                                toggle.setAttribute('aria-expanded', String(expanded)); content.hidden = !expanded;
                                if (window.refreshVirtualChatRows) window.refreshVirtualChatRows(container);
                            };
                        })(group, button, body);
                    }
                    body.appendChild(node);
                });
                window.syncToolDisclosures(renderFragment);
            }

			function finishRender() {
				flushThinking();
				flushText();
                foldActivity();
                retainedThinking.forEach(function(entry) {
                    var marker = document.createComment('retained thinking');
                    entry[0].replaceWith(marker);
                    (renderFragment._fileStreamMoves ||= []).push([marker, entry[1]]);
                });
				container.classList.remove('whitespace-pre-wrap');
				if (!options?.virtualRow) window.setChatRawContent(container, textBuffer);
				if (window.prepareChatMath) window.prepareChatMath(renderFragment, container);
				if (window.prepareChatSVG) window.prepareChatSVG(renderFragment, container);
                // A retained preview's Markdown element can itself be the lazy row.
                // Avoid nesting another Markdown wrapper around its live iframe.
                if (options?.virtualRow && container.matches('.chat-markdown') && renderFragment.children.length === 1 && renderFragment.firstElementChild.matches('.chat-markdown')) {
                    var markdownRow = renderFragment.firstElementChild;
                    container._chatMarkdownSource = markdownRow._chatMarkdownSource;
                    while (markdownRow.firstChild) renderFragment.insertBefore(markdownRow.firstChild, markdownRow);
                    markdownRow.remove();
                }
                window.OVFileViewer?.prepareStream(renderFragment, container);
                var focusedToggle = document.activeElement;
                var focusedFoldKey = focusedToggle && container.contains(focusedToggle) && focusedToggle.matches('.stream-activity-summary') ? focusedToggle.parentElement.getAttribute('data-tool-disclosure-key') : null;
                // Keep equal Markdown block prefixes connected. Reparse the entire Markdown
                // source first: later input (including reference definitions) can change
                // earlier formatting. Only reuse supported, structurally identical output;
                // previews, diagrams and other stateful content keep their normal commit.
                function reuseMarkdownPrefix() {
                    if (!options?.virtualRow || renderFragment._fileStreamMoves?.length) return false;
                    var oldRoot = container, newRoot = renderFragment;
                    if (!container.matches('.chat-markdown')) {
                        if (container.childNodes.length !== 1 || renderFragment.childNodes.length !== 1) return false;
                        oldRoot = container.firstChild; newRoot = renderFragment.firstChild;
                        if (!oldRoot.matches?.('.chat-markdown') || !newRoot.matches?.('.chat-markdown') ||
                            !oldRoot.cloneNode(false).isEqualNode(newRoot.cloneNode(false))) return false;
                    }
                    function reusable(node) {
                        if (node.nodeType === Node.TEXT_NODE) return true;
                        if (node.nodeType !== Node.ELEMENT_NODE ||
                            !/^(P|H[1-6]|UL|OL|LI|TABLE|THEAD|TBODY|TFOOT|TR|TH|TD|BLOCKQUOTE|HR|STRONG|EM|DEL|S|CODE|BR)$/.test(node.nodeName)) return false;
                        for (var child = node.firstChild; child; child = child.nextSibling) if (!reusable(child)) return false;
                        return true;
                    }
                    function equalBlock(oldNode, newNode) {
                        // Copy feedback and horizontal scroll are live UI state, not
                        // Markdown. Compare code separately and keep its bound button.
                        if (oldNode.nodeName === 'PRE' && newNode.nodeName === 'PRE') {
                            var code = oldNode.firstElementChild, freshCode = newNode.firstElementChild;
                            var button = code?.nextElementSibling, freshButton = freshCode?.nextElementSibling;
                            if (oldNode.childNodes.length !== 2 || newNode.childNodes.length !== 2 ||
                                code?.nodeName !== 'CODE' || freshCode?.nodeName !== 'CODE' ||
                                !button?.matches('button.code-copy-btn') || !button._codeCopyBound ||
                                !freshButton?.matches('button.code-copy-btn') || !freshButton._codeCopyBound ||
                                code.matches('.language-mermaid, .language-svg') ||
                                code.querySelector(':not(span)') || freshCode.querySelector(':not(span)')) return false;
                            return oldNode.cloneNode(false).isEqualNode(newNode.cloneNode(false)) && code.isEqualNode(freshCode);
                        }
                        return (oldNode.nodeType !== Node.TEXT_NODE || !oldNode.textContent.trim()) &&
                            reusable(oldNode) && oldNode.isEqualNode(newNode);
                    }
                    var oldNode = oldRoot.firstChild, newNode = newRoot.firstChild, retained = 0;
                    while (oldNode && newNode && equalBlock(oldNode, newNode)) {
                        oldNode = oldNode.nextSibling;
                        var next = newNode.nextSibling; newNode.remove(); newNode = next;
                        retained++;
                    }
                    if (!retained) return false;
                    while (oldNode) { var nextOld = oldNode.nextSibling; oldNode.remove(); oldNode = nextOld; }
                    while (newRoot.firstChild) oldRoot.appendChild(newRoot.firstChild);
                    if (newRoot._chatMarkdownSource !== undefined) oldRoot._chatMarkdownSource = newRoot._chatMarkdownSource;
                    return true;
                }
				function commitContent() {
                    if (reuseMarkdownPrefix()) return;
                    if (window.OVFileViewer?.commitStream) window.OVFileViewer.commitStream(renderFragment, container);
                    else {
                        retainedThinking.forEach(function(entry) {
                            var move = renderFragment._fileStreamMoves.find(function(item) { return item[1] === entry[1]; });
                            move[0].replaceWith(entry[1]);
                        });
                        container.replaceChildren(renderFragment);
                    }
                }
                if (options?.virtualRow && window.preserveChatVirtualScroll) window.preserveChatVirtualScroll(container, function() { commitContent(); container.style.minHeight = ''; });
                else commitContent();
                if (focusedFoldKey) {
                    var restoredFold = Array.from(container.querySelectorAll('[data-tool-disclosure-key]')).find(function(fold) { return fold.getAttribute('data-tool-disclosure-key') === focusedFoldKey; });
                    if (restoredFold) restoredFold.querySelector('.stream-activity-summary').focus({preventScroll:true});
                }
				if (window.renderMermaidDiagrams) window.renderMermaidDiagrams(container);

			// Restore open state of thinking sections from before re-render
			if (prevThinkingStates.length > 0) {
				var newThinkingSections = container.querySelectorAll('details.stream-thinking');
				for (var ti = 0; ti < newThinkingSections.length && ti < prevThinkingStates.length; ti++) {
				if (prevThinkingStates[ti] && !newThinkingSections[ti].dataset.activityId?.startsWith('thinking-byte-')) {
                    newThinkingSections[ti]._ensureThinkingContent?.();
						newThinkingSections[ti].open = true;
					}
				}
			}
			persistThinkingStates();

			// Restore per-tool output scroll positions without synchronously measuring
			// every tool body. CSS overflow:auto handles non-overflowing bodies.
			function restoreToolRows() {
				container.querySelectorAll('.stream-tool-body-scroll').forEach(function(el) {
					var toolID = el.getAttribute('data-tool-render-id') || '';
					var rowKind = el.getAttribute('data-tool-row') || '';
					var state = prevToolBodyScrollStates[toolID + ':' + rowKind] || window._toolOutputRowStates[(toolContainerKey || 'chat') + ':' + toolID + ':' + rowKind];
					if (!state || state.pinned) {
						el.scrollTop = Number.MAX_SAFE_INTEGER;
						el.setAttribute('data-scroll-pinned', 'true');
					} else {
						el.scrollTop = state.scrollTop;
						el.setAttribute('data-scroll-pinned', 'false');
					}
				});
			}
			if (options?.virtualRow && window.restoreChatVirtualRowScroll) window.restoreChatVirtualRowScroll(container, restoreToolRows);
			else restoreToolRows();
			// Convert [TASK_ID:xxx] references to clickable links after rendering
			if (window.convertTaskLinksInMessage) {
				window.convertTaskLinksInMessage(options ? container : (container.closest('.chat-bubble-assistant-msg') || container));
			}
			if (window.convertTaskEditLinksInMessage) {
				window.convertTaskEditLinksInMessage(options ? container : (container.closest('.chat-bubble-assistant-msg') || container));
			}
			if (window.refreshVirtualChatRows) window.refreshVirtualChatRows(container);
			}
				function fillLargeToolOutputChunks(done, fail) {
					var outputIndex = 0;
					function fillNextChunk() {
						try {
							if (container._streamRenderVersion !== renderVersion) { done(false); return; }
							while (outputIndex < pendingLargeToolOutputs.length) {
								var output = pendingLargeToolOutputs[outputIndex];
								var end = Math.min(output.offset + 64 * 1024, output.text.length);
								output.node.appendChild(document.createTextNode(output.text.substring(output.offset, end)));
								output.offset = end;
								if (output.offset >= output.text.length) outputIndex++;
								if (outputIndex < pendingLargeToolOutputs.length || output.offset < output.text.length) {
									setTimeout(fillNextChunk, 0);
									return;
								}
							}
							done(true);
						} catch (err) {
							fail(err);
						}
					}
					fillNextChunk();
				}
				if (shouldYieldPreparation) {
					return new Promise(function(resolve, reject) {
						var segmentIndex = 0;
						function renderBatch() {
							try {
								if (container._streamRenderVersion !== renderVersion) { resolve(false); return; }
								var batchStartedAt = window.performance && performance.now ? performance.now() : Date.now();
								var batchBytes = 0;
								var batchSegments = 0;
								while (segmentIndex < segments.length) {
									var segment = segments[segmentIndex];
									var segmentBytes = (segment.content || '').length + (segment.resultOutput || '').length + (segment.secondary || '').length;
									if (batchSegments > 0 && (batchSegments >= 12 || batchBytes + segmentBytes > 64 * 1024 ||
										((window.performance && performance.now ? performance.now() : Date.now()) - batchStartedAt) >= 8)) break;
									renderSegment(segment, segmentIndex);
									segmentIndex++;
									batchSegments++;
									batchBytes += segmentBytes;
								}
								if (segmentIndex < segments.length) { setTimeout(renderBatch, 0); return; }
								fillLargeToolOutputChunks(function(committed) {
									try {
										if (!committed) { resolve(false); return; }
										finishRender();
										resolve(true);
									} catch (err) { reject(err); }
								}, reject);
							} catch (err) {
								reject(err);
							}
						}
					renderBatch();
				});
			}
			for (var renderIndex = 0; renderIndex < segments.length; renderIndex++) {
				renderSegment(segments[renderIndex], renderIndex);
			}
			finishRender();
			}
			if (shouldYieldPreparation) {
				return new Promise(function(resolve, reject) {
					var preparationIndex = 0;
						function schedulePreparation() {
							// Reused code ranges skip worker replies, so chained timers can
							// otherwise hit the browser's nested timeout clamp.
							if (window.scheduler && typeof window.scheduler.postTask === 'function') {
								window.scheduler.postTask(runPreparationPhase).catch(reject);
							} else setTimeout(runPreparationPhase, 0);
						}
						function runPreparationPhase() {
							if (container._streamRenderVersion !== renderVersion) { resolve(false); return; }
							try {
								if (preparationIndex < preparationPhases.length) {
									var phaseResult = preparationPhases[preparationIndex]();
									if (phaseResult && typeof phaseResult.then === 'function') {
										phaseResult.then(function(completed) {
											if (completed !== false) preparationIndex++;
											schedulePreparation();
										}, reject);
										return;
									}
									if (phaseResult !== false) preparationIndex++;
									schedulePreparation();
									return;
								}
								var rendered = renderPreparedSegments();
								if (rendered && typeof rendered.then === 'function') rendered.then(resolve, reject);
								else resolve(rendered !== false);
							} catch (err) {
								reject(err);
							}
						}
						schedulePreparation();
				});
				}
				for (var preparationIndex = 0; preparationIndex < preparationPhases.length; preparationIndex++) {
					while (preparationPhases[preparationIndex]() === false) {}
				}
			return renderPreparedSegments();
		};

						// The conversation renderer provides window.codeRanges and window.isInsideCodeRanges.
						// before Chat/task-thread content renders. All transcript transforms and
						// Markdown rendering share those helpers.

						window.stripOutsideCode = function(text, pattern, ranges) {
							var result = '';
							var previous = 0;
							var match;
							var protectedRanges = ranges || (window.codeRanges ? window.codeRanges(text) : []);
						pattern.lastIndex = 0;
						while ((match = pattern.exec(text)) !== null) {
							var markerOffset = match[0].indexOf('[');
							var markerStart = markerOffset >= 0 ? match.index + markerOffset : match.index;
								if (window.isInsideCodeRanges && window.isInsideCodeRanges(protectedRanges, markerStart, match.index + match[0].length)) {
								pattern.lastIndex = markerStart + 1;
								continue;
							}
							result += text.substring(previous, match.index);
								if (markerOffset > 0 && window.isInsideCodeRanges && window.isInsideCodeRanges(protectedRanges, match.index, markerStart)) {
								result += match[0].substring(0, markerOffset);
							}
							previous = match.index + match[0].length;
							if (match[0].length === 0) pattern.lastIndex++;
						}
						return result + text.substring(previous);
					};
						window.dedupTaskSummaries = function(text) {
						['Created ', 'Edited '].forEach(function(prefix) {
							var protectedRanges = window.codeRanges ? window.codeRanges(text) : [];
							var lines = window.markdownLineRanges(text);
							var blocks = [];
							for (var i = 0; i + 1 < lines.length; i++) {
								var delimiter = lines[i];
								var header = lines[i + 1];
								if (text.substring(delimiter.start, delimiter.end) !== '---' ||
									text.substring(header.start, header.end).indexOf(prefix) !== 0 ||
										(window.isInsideCodeRanges && window.isInsideCodeRanges(protectedRanges, delimiter.start, delimiter.end))) continue;
								var start = i > 0 ? lines[i - 1].end : delimiter.start;
								var end = Math.min(header.next, text.length);
								for (var j = i + 2; j < lines.length; j++) {
									var line = lines[j];
									if (text.substring(line.start, line.end).indexOf('- ') !== 0) break;
									end = Math.min(line.next, text.length);
								}
								blocks.push({ start: start, end: end });
							}
							for (var blockIndex = blocks.length - 2; blockIndex >= 0; blockIndex--) {
								text = text.substring(0, blocks[blockIndex].start) + text.substring(blocks[blockIndex].end);
							}
						});
						return text;
					};

						window.stripFinalStatusControl = function(text, ranges) {
						if (!text) return text;
						var lines = window.markdownLineRanges(text);
						var lastNonEmpty = -1;
						for (var i = lines.length - 1; i >= 0; i--) {
							if (text.substring(lines[i].start, lines[i].end).trim()) { lastNonEmpty = i; break; }
						}
						if (lastNonEmpty === -1) return text;
						var sourceLine = lines[lastNonEmpty];
						var rawLine = text.substring(sourceLine.start, sourceLine.end);
						var markerOffset = rawLine.search(/\S/);
						var markerStart = sourceLine.start + markerOffset;
							var protectedRanges = ranges || (window.codeRanges ? window.codeRanges(text) : []);
							if (window.isInsideCodeRanges && window.isInsideCodeRanges(protectedRanges, markerStart, sourceLine.end)) return text;
						var line = rawLine.trim();
						if (!/^\[STATUS: (?:SUCCESS|(?:FAILED|NEEDS_FOLLOWUP) \|\s*[^\s\]|][^|\]]*)\]$/.test(line)) return text;
						var removeStart = sourceLine.start;
						var removeEnd = Math.min(sourceLine.next, text.length);
						if (sourceLine.end === text.length && lastNonEmpty > 0) removeStart = lines[lastNonEmpty - 1].end;
						return text.substring(0, removeStart) + text.substring(removeEnd);
					};
				window.stripFinalStatusControlFromElement = function(element) {
					if (!element || !document.createTreeWalker) return;
					var walker = document.createTreeWalker(element, NodeFilter.SHOW_TEXT, null);
					var textNodes = [];
					var node;
					while (node = walker.nextNode()) textNodes.push(node);
					for (var i = textNodes.length - 1; i >= 0; i--) {
						var textNode = textNodes[i];
						if (!textNode.textContent || !textNode.textContent.trim()) continue;
						if (textNode.parentElement && textNode.parentElement.closest('code, pre, blockquote, li, strong, em, del, a, h1, h2, h3, h4, h5, h6, table')) return;
						textNode.textContent = window.stripFinalStatusControl(textNode.textContent);
						return;
					}
				};

				// Clean transcript control artifacts from chat message content.
			window.cleanTranscriptControls = function(text, noTrim, statusAlreadyScoped) {
				if (!text) return text;
				if (!statusAlreadyScoped) text = window.stripFinalStatusControl(text);
				text = window.stripOutsideCode(text, /^[\t ]*\[Compaction (?:started|done|failed)(?: \| \d+)?\][\t ]*$/gm);
				text = window.stripOutsideCode(text, /\[Using tool:\s*[^\]]+\]/g);
				text = text.replace(/<\/?\s*proposed_plan\s*>/gi, '');
				text = window.stripOutsideCode(text, /\[Tool\s+\S+\s+(?:done|error)\](?:\r\n|\r|\n)?[\s\S]*?(?:\r\n|\r|\n)?\[\/Tool\](?:\r\n|\r|\n)?/g);
				text = window.stripOutsideCode(text, /\[Tool\s+\S+\s+(?:done|error):[^\]\r\n]*\](?:\r\n|\r|\n)?/g);
				// Strip protocol artifact lines (e.g. multi_tool_use.parallel fragments
				// that leak between tool calls when the LLM narrates malformed tool attempts)
				text = text.replace(/(^|(?:\r\n|\r|\n))[}\t {]*(?:to=)?multi_tool_use\.\S+[^\r\n]*(?:(\r\n|\r|\n)|$)/g, '$1$2');
				var beforeThinking = text;
				text = window.stripOutsideCode(text, /\[Thinking\][\s\S]*?(?:\[\/Thinking\](?:\r\n|\r|\n)?|$)/g);
				if (text !== beforeThinking && /(?:\r\n|\r|\n)$/.test(text) && /\[Thinking\][\s\S]*?(?:\[\/Thinking\]\s*)?$/.test(beforeThinking)) {
					text = text.replace(/(?:\r\n|\r|\n)$/, '');
				}
				// If stripping thinking left us empty but there was content, extract thinking text
				if (text.trim() === '' && beforeThinking.trim() !== '') {
				var extracted = [];
				var re = /\[Thinking\]([\s\S]*?)(?:\[\/Thinking\]|$)/g;
				var m;
				while ((m = re.exec(beforeThinking)) !== null) {
					var c = m[1].trim();
					if (c) extracted.push(c);
				}
				if (extracted.length > 0) {
					text = extracted.join('\n\n');
					// Strip any embedded [Thinking]/[/Thinking] markers from extracted content
					// (happens when thinking blocks are unclosed and the first block captures
					// everything including subsequent markers)
					text = text.replace(/\[Thinking\]/g, '').replace(/\[\/Thinking\]/g, '');
				}
			}
			text = window.dedupTaskSummaries(text);
			// Note: [TASK_ID:xxx] and [TASK_EDITED:xxx] are NOT stripped here.
			// convertTaskLinksInMessage / convertTaskEditLinksInMessage convert them
			// to clickable links. They get cleaned up after link conversion.
			text = text.replace(/\n{3,}/g, '\n\n');
			return noTrim ? text : text.trim();
		};

			// Apply transcript control-artifact cleaning to a chat bubble element.
		// Uses noTrim=true to preserve leading/trailing whitespace in individual text nodes,
		// which is needed for whitespace-pre-wrap to render line breaks between DOM elements.
		window.cleanBubbleContent = function(bubble) {
            if (!window.markdownLineRanges && window.ensureConversationRenderer) {
                return window.ensureConversationRenderer().then(function() {
                    if (bubble && bubble.isConnected) return window.cleanBubbleContent(bubble);
                });
            }
			var contentDivs = bubble.querySelectorAll('.whitespace-pre-wrap');
			contentDivs.forEach(function(div) {
				if (window.stripFinalStatusControlFromElement) window.stripFinalStatusControlFromElement(div);
				var walker = document.createTreeWalker(div, NodeFilter.SHOW_TEXT, null);
				var textNodes = [];
				var node;
				while (node = walker.nextNode()) {
					textNodes.push(node);
				}
				textNodes.forEach(function(textNode) {
					if (textNode.parentElement && textNode.parentElement.closest('code, pre')) return;
					var original = textNode.textContent;
					var cleaned = window.cleanTranscriptControls(original, true, true);
					if (cleaned !== original) {
						textNode.textContent = cleaned;
					}
				});
			});
		};

			// Clean all assistant messages in a container.
			// Uses content signatures to avoid re-processing unchanged bubbles on each poll/morph swap.
			window.cleanAssistantMessages = function(container) {
                if (!window.renderChatMarkdown && window.ensureConversationRenderer) {
                    return window.ensureConversationRenderer().then(function() {
                        if (!container || !container.isConnected) return false;
                        return window.cleanAssistantMessages(container);
                    });
                }
				if (!container) return Promise.resolve([]);
				var renderPromises = [];
				// Handle chat-stream-content elements with data-raw-content (rendered by ChatBubble for completed assistant messages).
				// After morph:outerHTML replaces JS-formatted content with server-rendered empty divs,
				// these need to be re-rendered using the raw content stored in the data attribute.
				container.querySelectorAll('.chat-stream-content[data-raw-content]').forEach(function(el) {
                    if (el.hasAttribute('data-streaming-resume')) return;
					var raw = el.getAttribute('data-raw-content') || '';
					var revision = el.getAttribute('data-raw-revision') || raw;
					var hasRenderedContent = !!(el.textContent && el.textContent.trim()) || !!el.querySelector('*');
					var renderedRevision = el._renderedRevision || '';
					if (renderedRevision === revision && hasRenderedContent) return;
					if (el._renderingRevision === revision) {
						if (el._chatElementRenderPromise) renderPromises.push(el._chatElementRenderPromise);
						return;
					}
					if (raw && window.scheduleChatElementRender) {
						var scheduledRender = window.scheduleChatElementRender(el, raw);
						renderPromises.push(scheduledRender);
					} else if (raw && window.renderStreamingContent) {
						el._renderingRevision = revision;
						var renderPromise;
						try { renderPromise = window.renderStreamingContent(el, raw); }
						catch (err) { renderPromise = Promise.reject(err); }
						var renderCompletion = Promise.resolve(renderPromise).then(function(rendered) {
							if (el._renderingRevision === revision) delete el._renderingRevision;
							if (rendered !== false && (el.getAttribute('data-raw-revision') || raw) === revision) {
								el._renderedRevision = revision;
								if (el.getAttribute('data-raw-revision')) el.setAttribute('data-rendered-revision', revision);
							}
						}, function() {
							if (el._renderingRevision === revision) delete el._renderingRevision;
							if (el._renderedRevision === revision || el.getAttribute('data-rendered-revision') === revision) {
								delete el._renderedRevision;
								el.removeAttribute('data-rendered-revision');
							}
						});
						renderPromises.push(renderCompletion);
					} else if (raw && window.renderChatMarkdown) {
						el.classList.add('chat-markdown');
						el.innerHTML = window.renderChatMarkdown(raw);
						if (window.addCodeCopyButtons) window.addCodeCopyButtons(el);
						el._renderedRevision = revision;
						if (el.getAttribute('data-raw-revision')) el.setAttribute('data-rendered-revision', revision);
					}
					// After rendering, convert task-result metadata and clean transcript controls
					var bubble = el.closest('.chat-bubble-user-msg, .chat-bubble-assistant-msg');
					if (bubble) {
						if (window.convertTaskLinksInMessage) window.convertTaskLinksInMessage(bubble);
						if (window.convertTaskEditLinksInMessage) window.convertTaskEditLinksInMessage(bubble);
						if (window.cleanBubbleContent) window.cleanBubbleContent(bubble);
					}
				});
				// Handle streaming resume containers with data-raw-content (rendered by ChatBubbleStreamingResume).
				// After morph:outerHTML, the inline render script doesn't re-execute, so these need
				// to be re-rendered using the raw content stored in the data attribute.
				container.querySelectorAll('[data-streaming-resume][data-raw-content]').forEach(function(el) {
					var raw = el.getAttribute('data-raw-content') || '';
					var revision = el.getAttribute('data-raw-revision') || raw;
					var hasRenderedContent = !!(el.textContent && el.textContent.trim()) || !!el.querySelector('*');
					var renderedRevision = el._renderedRevision || '';
					if (renderedRevision === revision && hasRenderedContent) return;
					if (el._renderingRevision === revision) {
						if (el._chatElementRenderPromise) renderPromises.push(el._chatElementRenderPromise);
						return;
					}
					if (raw && window.scheduleChatElementRender) {
						var scheduledRender = window.scheduleChatElementRender(el, raw);
						renderPromises.push(scheduledRender);
					} else if (raw && window.renderStreamingContent) {
						el._renderingRevision = revision;
						var renderPromise;
						try { renderPromise = window.renderStreamingContent(el, raw); }
						catch (err) { renderPromise = Promise.reject(err); }
						var renderCompletion = Promise.resolve(renderPromise).then(function(rendered) {
							if (el._renderingRevision === revision) delete el._renderingRevision;
							if (rendered !== false && (el.getAttribute('data-raw-revision') || raw) === revision) {
								el._renderedRevision = revision;
								if (el.getAttribute('data-raw-revision')) el.setAttribute('data-rendered-revision', revision);
							}
						}, function() {
							if (el._renderingRevision === revision) delete el._renderingRevision;
							if (el._renderedRevision === revision || el.getAttribute('data-rendered-revision') === revision) {
								delete el._renderedRevision;
								el.removeAttribute('data-rendered-revision');
							}
						});
						renderPromises.push(renderCompletion);
					} else if (raw && window.renderChatMarkdown) {
						var div = document.createElement('div');
						div.className = 'chat-markdown';
						div.innerHTML = window.renderChatMarkdown(raw);
						if (window.addCodeCopyButtons) window.addCodeCopyButtons(div);
						el.innerHTML = '';
						el.appendChild(div);
						el._renderedRevision = revision;
						if (el.getAttribute('data-raw-revision')) el.setAttribute('data-rendered-revision', revision);
					}
				});
				container.querySelectorAll('.chat-bubble-assistant-msg .whitespace-pre-wrap').forEach(function(div) {
					var text = div.textContent || '';
					if (div.dataset.cleanedText === text || div.dataset.renderingText === text) return;
					// Check if content has streaming markers that need rendering
					if (text.indexOf('[Thinking]') >= 0 || text.indexOf('[Using tool:') >= 0 || text.indexOf('[Compaction ') >= 0) {
						// Render streaming markers into styled DOM elements
						if (window.scheduleChatContentRender) {
							div.dataset.renderingText = text;
							var renderCompletion = window.scheduleChatContentRender(div, text).then(function(rendered) {
								if (div.dataset.renderingText !== text) return;
								delete div.dataset.renderingText;
								if (rendered) div.dataset.cleanedText = div.textContent || '';
								else delete div.dataset.cleanedText;
							});
							renderPromises.push(renderCompletion);
							return;
						} else if (window.renderStreamingContent) {
							window.renderStreamingContent(div, text);
							div.dataset.cleanedText = text;
							return;
						}
					}
					if (window.stripFinalStatusControlFromElement) window.stripFinalStatusControlFromElement(div);
					var walker = document.createTreeWalker(div, NodeFilter.SHOW_TEXT, null);
					var textNodes = [];
					var node;
					while (node = walker.nextNode()) {
						textNodes.push(node);
					}
					textNodes.forEach(function(textNode) {
						if (textNode.parentElement && textNode.parentElement.closest('code, pre')) return;
						var original = textNode.textContent;
						var cleaned = window.cleanTranscriptControls(original, false, true);
						if (cleaned !== original) {
							textNode.textContent = cleaned;
						}
					});
					div.dataset.cleanedText = div.textContent || '';
				});
				return Promise.all(renderPromises.map(function(promise) {
					return Promise.resolve(promise).catch(function() { return false; });
				})).then(function(results) {
					return window.renderMermaidDiagrams ? window.renderMermaidDiagrams(container).then(function() { return results; }) : results;
				});
			};
