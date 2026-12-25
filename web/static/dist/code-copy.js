				// WebKit and restricted browser contexts may reject the async clipboard API.
				window.copyCodeText = async function(text) {
					try {
						if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
							await navigator.clipboard.writeText(text);
							return;
						}
					} catch (_) { /* Try the synchronous clipboard path below. */ }
					var focused = document.activeElement;
					var selection = window.getSelection();
					var ranges = [];
					if (selection) for (var i = 0; i < selection.rangeCount; i++) ranges.push(selection.getRangeAt(i).cloneRange());
					var textarea = document.createElement('textarea');
					textarea.value = text;
					textarea.setAttribute('readonly', '');
					textarea.style.cssText = 'position:fixed;left:-9999px;top:0';
					(focused?.closest('dialog[open]') || document.body).appendChild(textarea);
					try {
						textarea.focus({ preventScroll: true });
						textarea.select();
						if (!document.execCommand('copy')) throw new Error('Copy failed');
					} finally {
						textarea.remove();
						if (focused && focused.isConnected) focused.focus({ preventScroll: true });
						if (selection) {
							selection.removeAllRanges();
							ranges.forEach(function(range) { selection.addRange(range); });
						}
					}
				};
				window.bindCodeCopyButton = function(btn, getText) {
					if (btn._codeCopyBound) return;
					btn.setAttribute('data-tooltip-disabled', '');
					var copyPath = 'M8 16H6a2 2 0 01-2-2V6a2 2 0 012-2h8a2 2 0 012 2v2m-6 12h8a2 2 0 002-2v-8a2 2 0 00-2-2h-8a2 2 0 00-2 2v8a2 2 0 002 2z';
					btn.innerHTML = '<svg xmlns="http://www.w3.org/2000/svg" class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" aria-hidden="true"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="' + copyPath + '"></path></svg><span class="sr-only" aria-live="polite">Copy</span>';
					btn._codeCopyBound = true;
					var resetTimer;
					var copying = false;
					var feedback = btn.querySelector('span');
					var icon = btn.querySelector('path');
					btn.addEventListener('click', async function(event) {
						event.preventDefault(); event.stopPropagation();
						if (copying) return;
						clearTimeout(resetTimer);
						copying = true;
						try {
							await window.copyCodeText(getText());
							feedback.textContent = 'Copied';
							icon.setAttribute('d', 'M5 13l4 4L19 7');
						} catch (_) {
							feedback.textContent = 'Copy failed';
							icon.setAttribute('d', 'M6 18L18 6M6 6l12 12');
						} finally {
							copying = false;
							resetTimer = setTimeout(function() {
								feedback.textContent = 'Copy';
								icon.setAttribute('d', copyPath);
							}, 2000);
						}
					});
				};
				// Add copy buttons to all <pre> blocks inside a container element
				window.addCodeCopyButtons = function(container) {
					if (!container) return;
					var pres = container.querySelectorAll('pre');
					pres.forEach(function(pre) {
						var existing = pre.querySelector('.code-copy-btn');
						if (existing && existing._codeCopyBound) return;
						if (existing) existing.remove();
						var btn = document.createElement('button');
						btn.type = 'button';
						btn.className = 'code-copy-btn btn btn-xs btn-ghost btn-square';
						btn.setAttribute('aria-label', 'Copy code');
						window.bindCodeCopyButton(btn, function() {
							var code = pre.querySelector('code');
							var content = code || pre.cloneNode(true);
							if (!code) content.querySelector('.code-copy-btn')?.remove();
							return content.textContent;
						});
						pre.appendChild(btn);
					});
				};
