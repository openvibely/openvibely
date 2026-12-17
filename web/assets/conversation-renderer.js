// Configure Marked for chat rendering. Re-run this on first use so a
				// dependency that becomes available after initial page load is configured
				// before any model output reaches an innerHTML sink.
				window.configureChatMarked = function() {
					var parser = window.marked;
					if (!parser || typeof parser.parse !== 'function') return false;
					if (window._chatMarkedConfiguredFor === parser) return true;
					try {
						if (typeof parser.setOptions === 'function') {
							parser.setOptions({
								breaks: true,
								gfm: true,
								highlight: function(code, lang) {
									if (window.hljs && lang && hljs.getLanguage(lang)) {
										try { return hljs.highlight(code, { language: lang }).value; } catch(e) {}
									}
									if (window.hljs) {
										try { return hljs.highlightAuto(code).value; } catch(e) {}
									}
									return code;
								}
							});
						}
						if (typeof parser.use === 'function') {
							// Let Marked distinguish destinations, code, and raw HTML before
							// escaping HTML tokens. Never rewrite Markdown link syntax.
							function svgToken(src) {
								if (!/^<svg(?:\s|>)/i.test(src)) return;
								var candidate = src.slice(0, 1024 * 1024);
								var tags = /<!--[\s\S]*?-->|<!\[CDATA\[[\s\S]*?\]\]>|<\/?svg\b[^>]*>/gi;
								var depth = 0, tag;
								while ((tag = tags.exec(candidate))) {
									if (tag[0].startsWith('<!')) continue;
									if (tag[0].startsWith('</')) depth--;
									else if (!/\/\s*>$/.test(tag[0])) depth++;
									if (depth === 0) {
										var raw = candidate.slice(0, tags.lastIndex);
										return { type: 'chatSVG', raw: raw, text: raw };
									}
								}
							}
							parser.use({
								renderer: { html: function(token) { return window.escapeHTMLForChat(token.text); } },
								extensions: ['block', 'inline'].map(function(level) {
									return {
										name: 'chatSVG', level: level,
										// Tokenize only at the current parser position. A lookahead
										// here can split paragraphs inside code spans or link labels.
										tokenizer: svgToken,
										renderer: function(token) { return this.parser.renderer.code({ text: token.text, lang: 'svg', escaped: false }); }
									};
								})
							});
						}
						window._chatMarkedConfiguredFor = parser;
						return true;
					} catch(e) {
						return false;
					}
				};
				window.configureChatMarked();
				// Escape plain text for safe innerHTML fallback rendering.
				window.escapeHTMLForChat = function(value) {
					if (!value) return '';
					return String(value)
						.replace(/&/g, '&amp;')
						.replace(/</g, '&lt;')
						.replace(/>/g, '&gt;')
						.replace(/"/g, '&quot;')
						.replace(/'/g, '&#39;');
				};
				// Preserve escaped plain text and mark it so downstream task-result
				// hydration can keep Markdown code examples inert without Marked DOM.
				window.renderChatMarkdownFallback = function(text) {
					return '<span data-chat-markdown-fallback="true" style="white-space: pre-wrap">' + window.escapeHTMLForChat(text) + '</span>';
				};
				// Split source text without normalizing LF, CRLF, or bare CR endings.
				window.markdownLineRanges = function(text) {
					var lines = [];
					// Search both endings together so a missing CR or LF never rescans the suffix.
					var breaks = /\r\n|[\r\n]/g;
					var start = 0, match;
					while ((match = breaks.exec(text)) !== null) {
						lines.push({ start: start, end: match.index, next: breaks.lastIndex });
						start = breaks.lastIndex;
					}
					// A final empty line is significant, including for empty input.
					lines.push({ start: start, end: text.length, next: text.length });
					return lines;
				};
				// Shared Markdown code-range parser used by transcript processing and
				// raw-HTML escaping. Keep this aligned with the Go parser in
				// internal/llm/transcript/markers.go.
				window.codeRanges = function(text, transcript) {
					// A recovery pass receives all candidate quotes together, so each
					// transcript is scanned at most twice rather than once per example.
					var quotedToolRanges = arguments[2];
					var quotedToolIndex = 0;
					var literalQuoteIndex = 0;
					var ranges = [];
					var plainStart = 0;
					var fenceStart = -1;
					var fenceChar = '';
					var fenceLength = 0;
					var toolOutput = false;
					var opaqueRanges = [];
					var opaqueIndex = 0;
					function addInlineRanges(start, end) {
						var runs = [];
						for (var i = start; i < end;) {
							while (opaqueIndex < opaqueRanges.length && opaqueRanges[opaqueIndex].end <= i) opaqueIndex++;
							if (opaqueIndex < opaqueRanges.length && opaqueRanges[opaqueIndex].start <= i) {
								i = opaqueRanges[opaqueIndex].end;
								continue;
							}
							if (text.charAt(i) !== '`') { i++; continue; }
							var runStart = i;
							while (i < end && text.charAt(i) === '`') i++;
							var backslashCount = 0;
							for (var slash = runStart - 1; slash >= start && text.charAt(slash) === '\\'; slash--) backslashCount++;
							var openerStart = runStart;
							var openerLength = i - runStart;
							// Outside code, an odd backslash count escapes only the first
							// backtick. Any remaining run can still open an inline span.
							if (backslashCount % 2 === 1) {
								openerStart++;
								openerLength--;
							}
							runs.push({ start: runStart, end: i, rawLength: i - runStart, openerStart: openerStart, openerLength: openerLength, next: -1 });
						}
						var lastRawRunByLength = {};
						// Closers use raw runs because backslashes are literal inside code.
						// Unmatched candidates remain literal and later runs are reconsidered.
						for (var runIndex = runs.length - 1; runIndex >= 0; runIndex--) {
							var openerKey = String(runs[runIndex].openerLength);
							if (runs[runIndex].openerLength > 0 && Object.prototype.hasOwnProperty.call(lastRawRunByLength, openerKey)) {
								runs[runIndex].next = lastRawRunByLength[openerKey];
							}
							lastRawRunByLength[String(runs[runIndex].rawLength)] = runIndex;
						}
						for (var openIndex = 0; openIndex < runs.length;) {
							var closeIndex = runs[openIndex].next;
							if (closeIndex === -1) { openIndex++; continue; }
							var inlineRange = { start: runs[openIndex].openerStart, end: runs[closeIndex].end };
							while (quotedToolRanges && literalQuoteIndex < quotedToolRanges.length && quotedToolRanges[literalQuoteIndex].end <= inlineRange.start) literalQuoteIndex++;
							if (quotedToolRanges && literalQuoteIndex < quotedToolRanges.length && quotedToolRanges[literalQuoteIndex].start === inlineRange.start && quotedToolRanges[literalQuoteIndex].end === inlineRange.end) inlineRange.literalTool = true;
							ranges.push(inlineRange);
							openIndex = closeIndex + 1;
						}
					}
					var sourceLines = window.markdownLineRanges(text);
					for (var lineIndex = 0; lineIndex < sourceLines.length; lineIndex++) {
						var sourceLine = sourceLines[lineIndex];
						var lineStart = sourceLine.start;
						var lineEnd = sourceLine.end;
						var nextLine = sourceLine.next;
						var line = text.substring(lineStart, lineEnd);
						// Tool metadata/output is opaque, not Markdown belonging to the response.
						// Exclude their delimiters before scanning so truncated commands cannot steal a
						// delimiter from later prose. Fenced examples remain literal.
						if (transcript && fenceStart === -1) {
							if (toolOutput) {
								if (/\[\/Tool\][\t ]*$/.test(line)) {
									toolOutput = false;
									opaqueRanges[opaqueRanges.length - 1].end = nextLine;
								}
								continue;
							}
							while (quotedToolRanges && quotedToolIndex < quotedToolRanges.length && quotedToolRanges[quotedToolIndex].end <= lineStart) quotedToolIndex++;
							var quotedTool = quotedToolRanges && quotedToolIndex < quotedToolRanges.length &&
								quotedToolRanges[quotedToolIndex].start < lineStart && quotedToolRanges[quotedToolIndex].end > lineStart;
							if (!quotedTool && /^[\t ]*\[(?:Using tool:[^\]\r\n]+|Tool \S+ (?:done|error)(?::[^\]\r\n]*)?)\][\t ]*$/.test(line)) {
								toolOutput = /^[\t ]*\[Tool \S+ (?:done|error)\][\t ]*$/.test(line);
								opaqueRanges.push({start: lineStart, end: toolOutput ? text.length : nextLine, output: toolOutput});
								continue;
							}
						}
						var indent = 0;
						while (indent < line.length && indent < 3 && line.charAt(indent) === ' ') indent++;
						var marker = line.charAt(indent);
						var runEnd = indent;
						while (runEnd < line.length && line.charAt(runEnd) === marker) runEnd++;
						var runLength = runEnd - indent;

						if (fenceStart !== -1) {
							if (marker === fenceChar && runLength >= fenceLength && /^[ \t]*$/.test(line.substring(runEnd))) {
								var fenceEnd = lineEnd < text.length ? nextLine : lineEnd;
								ranges.push({ start: fenceStart, end: fenceEnd });
								fenceStart = -1;
								plainStart = fenceEnd;
							}
						} else if ((marker === '`' || marker === '~') && runLength >= 3 &&
							!(marker === '`' && line.substring(runEnd).indexOf('`') !== -1)) {
							addInlineRanges(plainStart, lineStart);
							fenceStart = lineStart;
							fenceChar = marker;
							fenceLength = runLength;
						}
					}
					if (transcript && !quotedToolRanges && opaqueRanges.some(function(range) { return range.output; })) {
						var savedOpaqueRanges = opaqueRanges;
						var outputs = [];
						opaqueRanges = opaqueRanges.filter(function(range) { return !range.output; });
						var savedLength = ranges.length;
						var savedOpaqueIndex = opaqueIndex;
						opaqueIndex = 0;
						addInlineRanges(0, text.length);
						var quotes = [];
						// Discover calls throughout the text, including calls hidden behind
						// an earlier quoted result opener on the first pass.
						var calls = [];
						var callPattern = /^[\t ]*\[Using tool:[^\]\r\n]+\][\t ]*(?=\r?$)/gm;
						var call;
						while ((call = callPattern.exec(text)) !== null) calls.push(call.index);
						var outputPattern = /^[\t ]*\[Tool\s+\S+\s+(?:done|error)\]/gm;
						while ((call = outputPattern.exec(text)) !== null) outputs.push(call.index);
						var callIndex = 0, outputIndex = 0;
						for (var index = savedLength; index < ranges.length; index++) {
							var candidate = ranges[index];
							while (callIndex < calls.length && calls[callIndex] < candidate.start) callIndex++;
							if (callIndex < calls.length && calls[callIndex] < candidate.end) continue;
							while (outputIndex < outputs.length && outputs[outputIndex] <= candidate.start) outputIndex++;
							if (outputIndex < outputs.length && outputs[outputIndex] < candidate.end) quotes.push(candidate);
						}
						if (quotes.length) return window.codeRanges(text, transcript, quotes);
						ranges.length = savedLength;
						opaqueIndex = savedOpaqueIndex;
						opaqueRanges = savedOpaqueRanges;
					}
					if (fenceStart !== -1) {
						ranges.push({ start: fenceStart, end: text.length });
					} else {
						addInlineRanges(plainStart, text.length);
					}
					// A result still arriving has no closing marker for the renderer to
					// extract yet. Protect its contents until that marker arrives.
					if (toolOutput) {
						var pendingOutput = opaqueRanges[opaqueRanges.length - 1];
						ranges.push({start: pendingOutput.start, end: pendingOutput.end});
					}
					return ranges;
				};
				// Keep one idle worker per parser between streaming updates. Busy workers
				// stay exclusive to their render so cancellation cannot affect another pane.
				function rendererWorkerSlot() {
					var idle = null, timer;
					return {
						take: function(url) {
							if (!idle) return new Worker(url);
							clearTimeout(timer);
							var worker = idle;
							idle = null;
							return worker;
						},
						release: function(worker) {
							worker.onmessage = worker.onerror = null;
							if (idle) { worker.terminate(); return; }
							idle = worker;
							timer = setTimeout(function() {
								idle.terminate();
								idle = null;
							}, 2000);
						}
					};
				}
				var codeRangeWorkers = rendererWorkerSlot();
				var markdownWorkers = rendererWorkerSlot();
				window.codeRangesAsync = function(text, owner, transcript) {
					if (!text || text.length < 64 * 1024) {
						return Promise.resolve(window.codeRanges(text || '', transcript));
					}
					if (typeof Worker === 'undefined' || typeof Blob === 'undefined' || !window.URL || !window.URL.createObjectURL) {
						return Promise.resolve(null);
					}
					if (owner && owner._codeRangeWorkerState) {
						owner._codeRangeWorkerState.finish(null);
					}
					try {
						if (!window._codeRangeWorkerURL) {
							var workerSource = 'var window=self;window.markdownLineRanges=' + window.markdownLineRanges.toString() +
								';window.codeRanges=' + window.codeRanges.toString() +
								';self.onmessage=function(event){try{self.postMessage({ranges:window.codeRanges(event.data.text, event.data.transcript)});}catch(err){self.postMessage({error:String(err&&err.message||err)});}};';
							window._codeRangeWorkerURL = window.URL.createObjectURL(new Blob([workerSource], { type: 'text/javascript' }));
						}
						return new Promise(function(resolve) {
							var worker = codeRangeWorkers.take(window._codeRangeWorkerURL);
							var state = { worker: worker, resolve: resolve, finished: false, finish: null };
							function finish(ranges) {
								if (state.finished) return;
								state.finished = true;
								if (ranges) codeRangeWorkers.release(worker);
								else worker.terminate();
								if (owner && owner._codeRangeWorkerState === state) owner._codeRangeWorkerState = null;
								resolve(ranges);
							}
							state.finish = finish;
							if (owner) owner._codeRangeWorkerState = state;
							worker.onmessage = function(event) {
								finish(event.data && !event.data.error ? event.data.ranges : null);
							};
							worker.onerror = function() { finish(null); };
							// Slow work remains off the UI thread. The owning render deadline
							// cancels this worker if it never completes.
							worker.postMessage({text: text, transcript: !!transcript});
						});
					} catch (err) {
						return Promise.resolve(null);
					}
				};
				window.isInsideCodeRanges = function(ranges, start, end) {
					var low = 0;
					var high = ranges.length - 1;
					while (low <= high) {
						var middle = (low + high) >> 1;
						if (start < ranges[middle].start) high = middle - 1;
						else if (start >= ranges[middle].end) low = middle + 1;
						else return true;
					}
					return false;
				};
				window.isInsideCode = function(text, start, end) {
					return window.isInsideCodeRanges(window.codeRanges(text), start, end);
				};
				// Compatibility path for parsers without renderer extensions. Code ranges
				// remain byte-for-byte intact; the shipped Marked uses HTML token escaping.
				window.escapeRawHTMLForMarkdown = function(text, ranges) {
					if (!text) return text;
					ranges = ranges || window.codeRanges(text);
					var rangeIndex = 0;
					var escaped = '';
					for (var i = 0; i < text.length; i++) {
						while (rangeIndex < ranges.length && i >= ranges[rangeIndex].end) rangeIndex++;
						var inCode = rangeIndex < ranges.length && i >= ranges[rangeIndex].start && i < ranges[rangeIndex].end;
						// Promote complete SVG output to a code block. The SVG viewer renders
						// an isolated image from this source; raw HTML stays escaped.
						if (!inCode && text.charAt(i) === '<' && /^<svg(?:\s|>)/i.test(text.slice(i, i + 5))) {
							var candidate = text.slice(i, i + 1024 * 1024);
							var tags = /<!--[\s\S]*?-->|<!\[CDATA\[[\s\S]*?\]\]>|<\/?svg\b[^>]*>/gi;
							var depth = 0, tag, end = 0;
							while ((tag = tags.exec(candidate))) {
								if (tag[0].startsWith('<!')) continue;
								if (tag[0].startsWith('</')) depth--;
								else if (!/\/\s*>$/.test(tag[0])) depth++;
								if (depth === 0) { end = tags.lastIndex; break; }
							}
							if (end) {
								var svg = candidate.slice(0, end), fence = '```';
								while (svg.indexOf(fence) !== -1) fence += '`';
								escaped += '\n\n' + fence + 'svg\n' + svg + '\n' + fence + '\n\n';
								i += end - 1;
								continue;
							}
						}
						escaped += text.charAt(i) === '<' && !inCode ? '&lt;' : text.charAt(i);
					}
					return escaped;
				};
						window.chatLinkOpensOutsideApp = function(href) {
							if (!href) return false;
							try {
								var parsed = new URL(href, window.location && window.location.href ? window.location.href : 'http://openvibely.local/');
								if (parsed.protocol === 'mailto:') return true;
								if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return false;
								if (window.location && window.location.origin && parsed.origin === window.location.origin) return false;
								return true;
							} catch (_) {
								return false;
							}
						};
						window.chatLinkAbsoluteExternalURL = function(href) {
							if (!window.chatLinkOpensOutsideApp || !window.chatLinkOpensOutsideApp(href)) return '';
							try {
								return new URL(href, window.location && window.location.href ? window.location.href : 'http://openvibely.local/').toString();
							} catch (_) {
								return '';
							}
						};
					window.sanitizeChatHTMLElement = function(element) {
						Array.prototype.slice.call(element.attributes || []).forEach(function(attr) {
							var name = attr.name.toLowerCase();
							if (/^on/i.test(attr.name) || name === 'srcdoc' || name === 'srcset' || name === 'style') {
								element.removeAttribute(attr.name);
								return;
							}
							if (name === 'href' || name === 'src' || name === 'xlink:href' || name === 'action' || name === 'formaction') {
								var normalized = String(attr.value || '').replace(/[\u0000-\u0020\u007f-\u009f]/g, '').toLowerCase();
								if (/^(?:javascript:|vbscript:|data:)/.test(normalized)) element.removeAttribute(attr.name);
							}
						});
						if (element.tagName === 'A') {
							var externalURL = element.hasAttribute('href') && window.chatLinkAbsoluteExternalURL ? window.chatLinkAbsoluteExternalURL(element.getAttribute('href')) : '';
							if (externalURL) {
								element.setAttribute('target', '_blank');
								element.setAttribute('rel', 'noopener noreferrer');
								element.setAttribute('data-openvibely-chat-external-link', 'true');
								element.setAttribute('data-openvibely-external-url', externalURL);
							} else {
								element.removeAttribute('target');
								element.removeAttribute('rel');
								element.removeAttribute('data-openvibely-chat-external-link');
								element.removeAttribute('data-openvibely-external-url');
							}
						}
					};
					// Defense in depth for HTML emitted by Marked/highlight.js. Browser HTML
					// parsing normalizes quoted, unquoted, and malformed attributes before
					// this allow/deny pass, avoiding regex-only sanitizer gaps.
					window.sanitizeChatHTMLTemplate = function(html) {
						if (!html || typeof document === 'undefined' || !document.createElement) return null;
						var template = document.createElement('template');
						if (!template.content || !template.content.querySelectorAll) return null;
						template.innerHTML = html;
						template.content.querySelectorAll('script, style, iframe, object, embed, link, meta, base, form, svg, math').forEach(function(element) {
							element.remove();
						});
						template.content.querySelectorAll('*').forEach(function(element) {
							window.sanitizeChatHTMLElement(element);
						});
						return template;
					};
				window.sanitizeChatHTML = function(html) {
					if (!html) return html;
					var template = window.sanitizeChatHTMLTemplate(html);
					return template ? template.innerHTML : window.escapeHTMLForChat(html);
				};
				window.sanitizeChatHTMLFragment = function(html) {
					var template = window.sanitizeChatHTMLTemplate(html);
					return template ? template.content : null;
				};
				window.sanitizeChatHTMLFragmentAsync = function(html, cancelled) {
					if (!html || typeof document === 'undefined' || !document.createElement) return Promise.resolve(null);
					var template = document.createElement('template');
					if (!template.content || !document.createTreeWalker) return Promise.resolve(window.sanitizeChatHTMLFragment(html));
					// Parse bounded chunks in inert templates. Oversized blocks fall back to
					// text unless we can split them at complete list item boundaries.
					var chunks = [];
					var chunkStart = 0, blockStart = 0;
					var target = 32 * 1024;
					function addChunk(start, end, parent) {
						if (end - start > 128 * 1024) return false;
						if (end > start) chunks.push({html: html.slice(start, end), parent: parent});
						return true;
					}
					function splitList(start, end) {
						// Only accept Marked's flat text lists. Nested markup, malformed
						// boundaries and individual oversized items keep the safe fallback.
						var opening = /^<(ul|ol)(?: start="(\d+)")?>\n/.exec(html.slice(start, end));
						if (!opening) return false;
						var closing = '</' + opening[1] + '>';
						if (!html.endsWith(closing, end)) return false;
						end -= closing.length;
						var list = template.content.ownerDocument.createElement(opening[1]);
						if (opening[2]) list.setAttribute('start', opening[2]);
						start += opening[0].length - 1; // Keep the leading newline inside the list.
						var item = /<li>[^<]*<\/li>\n/y;
						item.lastIndex = start + 1;
						while (item.lastIndex < end) {
							if (!item.test(html)) return false;
							if (item.lastIndex - start >= target) {
								if (!addChunk(start, item.lastIndex, list)) return false;
								start = item.lastIndex;
							}
						}
						return item.lastIndex === end && addChunk(start, end, list);
					}
					var tagPattern = /<\/?([a-zA-Z][\w:-]*)(?:\s[^<>]*?)?\s*\/?>/g;
					var voidTags = { AREA:1, BASE:1, BR:1, COL:1, EMBED:1, HR:1, IMG:1, INPUT:1, LINK:1, META:1, PARAM:1, SOURCE:1, TRACK:1, WBR:1 };
					var depth = 0;
					var tagMatch;
					while ((tagMatch = tagPattern.exec(html)) !== null) {
						var wholeTag = tagMatch[0];
						var tagName = tagMatch[1].toUpperCase();
						if (!depth) blockStart = tagMatch.index;
						if (wholeTag.charAt(1) === '/') depth = Math.max(0, depth - 1);
						else if (!voidTags[tagName] && wholeTag.substring(wholeTag.length - 2) !== '/>') depth++;
						if (depth === 0 && tagPattern.lastIndex - chunkStart >= target) {
							var end = tagPattern.lastIndex;
							if (!addChunk(chunkStart, end)) {
								if (!addChunk(chunkStart, blockStart) || !splitList(blockStart, end)) return Promise.resolve(null);
							}
							chunkStart = end;
						}
					}
					if (!addChunk(chunkStart, html.length)) return Promise.resolve(null);
					var walker = null;
					return new Promise(function(resolve, reject) {
						// Yield between batches without the minimum delay for nested timers.
						function schedule(batch) {
							if (window.scheduler && typeof window.scheduler.postTask === 'function') {
								window.scheduler.postTask(batch).catch(reject);
							} else {
								setTimeout(batch, 0);
							}
						}
						var elements = [];
						function collectBatch() {
							if (cancelled && cancelled()) { resolve(null); return; }
							var startedAt = window.performance && performance.now ? performance.now() : Date.now();
							var processed = 0;
							var element;
							while ((element = walker.nextNode()) !== null) {
								elements.push(element);
								processed++;
								if (processed >= 256 || ((window.performance && performance.now ? performance.now() : Date.now()) - startedAt) >= 8) {
									schedule(collectBatch);
									return;
								}
							}
							schedule(sanitizeBatch);
						}
						var elementIndex = 0;
						function sanitizeBatch() {
							if (cancelled && cancelled()) { resolve(null); return; }
							var startedAt = window.performance && performance.now ? performance.now() : Date.now();
							var processed = 0;
							while (elementIndex < elements.length) {
								var element = elements[elementIndex++];
								processed++;
								if (/^(?:SCRIPT|STYLE|IFRAME|OBJECT|EMBED|LINK|META|BASE|FORM|SVG|MATH)$/i.test(element.tagName || '')) {
									element.remove();
								} else {
									window.sanitizeChatHTMLElement(element);
								}
								if (processed >= 256 || ((window.performance && performance.now ? performance.now() : Date.now()) - startedAt) >= 8) {
									schedule(sanitizeBatch);
									return;
								}
							}
							resolve(template.content);
						}
						var parseIndex = 0;
						function parseBatch() {
							if (cancelled && cancelled()) { resolve(null); return; }
							var chunkTemplate = document.createElement('template');
							var chunk = chunks[parseIndex++];
							chunkTemplate.innerHTML = chunk.html;
							if (chunk.parent && !chunk.parent.parentNode) template.content.appendChild(chunk.parent);
							(chunk.parent || template.content).appendChild(chunkTemplate.content);
							if (parseIndex < chunks.length) { schedule(parseBatch); return; }
							walker = document.createTreeWalker(template.content, NodeFilter.SHOW_ELEMENT, null);
							schedule(collectBatch);
						}
						schedule(parseBatch);
					});
				};
				window.renderChatMarkdownLargeFallback = function(text) {
					if (typeof document === 'undefined' || !document.createDocumentFragment || !document.createElement) return window.renderChatMarkdownFallback(text);
					var fragment = document.createDocumentFragment();
					var span = document.createElement('span');
					span.setAttribute('data-chat-markdown-fallback', 'true');
					span.style.whiteSpace = 'pre-wrap';
					span.textContent = text || '';
					fragment.appendChild(span);
					return fragment;
				};
				// Render markdown to HTML safely for chat messages
				window.renderChatMarkdown = function(text) {
					if (!text) return text;
					if (!window.configureChatMarked || !window.configureChatMarked()) {
						return window.renderChatMarkdownFallback(text);
					}
					try {
						var escapedText = typeof window.marked.use === 'function' ? text : window.escapeRawHTMLForMarkdown(text);
						return window.sanitizeChatHTML(window.marked.parse(escapedText));
					} catch(e) {
						return window.renderChatMarkdownFallback(text);
					}
				};
				// A blob worker cannot resolve relative URLs, so it imports the page's own
				// marked script by its absolute URL.
				window.chatMarkedScriptURL = function() {
					var script = document.querySelector('script[data-ov-asset="marked"]');
					if (!script || !script.src) throw new Error('marked script is not on the page');
					return script.src;
				};
				// Parse large Markdown documents away from the main thread. The complete
				// source is parsed as one document so lists, references, tables, and code
				// fences retain their normal Marked semantics.
				window.renderChatMarkdownAsync = function(text, owner, ranges) {
					if (!text || text.length < 64 * 1024) {
						return Promise.resolve(window.renderChatMarkdown(text));
					}
					if (typeof Worker === 'undefined' || typeof Blob === 'undefined' || !window.URL || !window.URL.createObjectURL) {
						return Promise.resolve(window.renderChatMarkdownLargeFallback(text));
					}
					if (!window.configureChatMarked || !window.configureChatMarked()) {
						return Promise.resolve(window.renderChatMarkdownFallback(text));
					}
					if (owner && owner._markdownWorkerState) {
						owner._markdownWorkerState.cancelled = true;
						if (owner._markdownWorkerState.fallbackTimer) clearTimeout(owner._markdownWorkerState.fallbackTimer);
						owner._markdownWorkerState.worker.terminate();
						owner._markdownWorkerState.resolve(null);
						owner._markdownWorkerState = null;
					}
					try {
						if (!window._markdownWorkerURL) {
							var workerSource = 'var window=self;window.escapeHTMLForChat=' + window.escapeHTMLForChat.toString() +
								';window.configureChatMarked=' + window.configureChatMarked.toString() +
								";importScripts(" + JSON.stringify(window.chatMarkedScriptURL()) + ");" +
								"if (!window.configureChatMarked()) throw new Error('Markdown configuration failed');" +
 "importScripts("+JSON.stringify(new URL(document.querySelector('[data-ov-math-parser]').src,location.href).href)+");" +
								"self.onmessage=function(event){try{self.postMessage({html:marked.parse(event.data)});}catch(err){self.postMessage({error:String(err&&err.message||err)});}};";
							window._markdownWorkerURL = window.URL.createObjectURL(new Blob([workerSource], { type: 'text/javascript' }));
						}
						return new Promise(function(resolve) {
							var worker = markdownWorkers.take(window._markdownWorkerURL);
							var state = { worker: worker, resolve: resolve, cancelled: false, fallbackTimer: null, finished: false };
							if (owner) owner._markdownWorkerState = state;
							function finish(html, reusable) {
								if (state.finished || state.cancelled) return;
								state.finished = true;
								if (state.fallbackTimer) clearTimeout(state.fallbackTimer);
								if (reusable) markdownWorkers.release(worker);
								else worker.terminate();
								if (owner && owner._markdownWorkerState === state) owner._markdownWorkerState = null;
								resolve(html);
							}
							worker.onmessage = function(event) {
								if (state.finished || state.cancelled) return;
								if (state.fallbackTimer) { clearTimeout(state.fallbackTimer); state.fallbackTimer = null; }
								if (!event.data || event.data.error) { finish(window.renderChatMarkdownLargeFallback(text)); return; }
								window.sanitizeChatHTMLFragmentAsync(event.data.html, function() { return state.cancelled; }).then(function(fragment) {
									finish(fragment === null ? (state.cancelled ? null : window.renderChatMarkdownLargeFallback(text)) : fragment, fragment !== null);
								}, function() { finish(window.renderChatMarkdownLargeFallback(text)); });
							};
							worker.onerror = function() { finish(window.renderChatMarkdownLargeFallback(text)); };
							state.fallbackTimer = setTimeout(function() { finish(window.renderChatMarkdownLargeFallback(text)); }, 3000);
							worker.postMessage(text);
						});
					} catch (err) {
						return Promise.resolve(window.renderChatMarkdownLargeFallback(text));
					}
				};
