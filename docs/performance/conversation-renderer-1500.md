# Conversation renderer loading (#1500)

The shared shell now contains a small loader rather than the Markdown renderer.
The renderer (27,975 bytes) and copy helpers (3,441 bytes) moved verbatim into
content-hashed first-party assets. Marked, highlight.js, its stylesheet, and the
math extension load on demand. The math extension runs after Marked; rendering
waits for all dependencies, including the stylesheet. Concurrent callers share
one promise. Failed asset requests can be retried without reloading dependencies
that succeeded.

The issue cited an older 109,889-byte inline block. At baseline commit
`1a8a435e14b5f0847d500c3494452bb13e396f80`, that block was 115,219 bytes and also
contained unrelated theme, menu, Kanban, and navigation logic. Those shared UI
functions remain in the shell. The extracted conversation/copy portion is 31,416
bytes; the net document reduction, including the loader, is 29,147 bytes.

Chat and task-thread render scheduling waits before starting render timeouts,
checks that nodes are still connected, and rejects obsolete queued revisions.
Existing HTMX insertion and history hydration paths use these same entry points.
Alert details remain empty until sanitized rendering completes. File previews
also await the renderer. Organization loads only the small copy helper when an
invite link needs a copy button.

## Cold-cache measurements

Thirty loads per page per version (120 traces), on the same Apple M5 Pro arm64
macOS host, Chrome 158.0.8127.37, headless 1280×900, 4× CPU throttling, 20 ms
network latency, and 1,250,000 bytes/s download/upload. Each load clears the
browser cache and disables caching through CDP. Each page series starts a fresh
browser. The fixture serves the real Schedule/Models templates and embedded
assets over localhost, with empty datasets and no application backend work.
Other jobs share this host; these are browser-shell measurements, not production
server latency estimates.

The baseline overlays the original generated `base_templ.go` and embedded
`file-viewer.js` from the commit above. Other files affecting these two pages
are unchanged. The final implementation supplies the after measurements.

All values below are medians; timings are milliseconds.

| Page | Version | Document decoded bytes | Main-thread prepaint JS parse/evaluate | FCP | DOMContentLoaded |
| --- | --- | ---: | ---: | ---: | ---: |
| Schedule | Before | 1,034,746 | 11.404 | 1,112 | 1,599.3 |
| Schedule | After | 1,005,599 | 8.889 | 954 | 1,449.5 |
| Models | Before | 1,103,343 | 10.840 | 1,110 | 1,700.7 |
| Models | After | 1,074,196 | 7.616 | 948 | 1,487.6 |

Neither FCP nor DOMContentLoaded regressed. Every after load has an undefined
`renderChatMarkdown`, zero renderer parse/evaluate events, and zero requests for
the renderer, Marked, highlighting, math-parser, or copy assets. The initial
HTML contains none of the extracted renderer implementation.

Prepaint JS time is the union of main-thread `EvaluateScript` and `v8.compile`
intervals between the matching navigation start and `firstPaint`. Nested compile
intervals are counted once. Background parsing wall times, which include network
waits, are excluded. FCP and DOMContentLoaded come from Performance entries;
document bytes use `decodedBodySize`.

Per-load results: [conversation-renderer-1500.csv](conversation-renderer-1500.csv).
Raw Chrome traces and Performance entries are available in the downloadable
`conversation-renderer-1500-traces.tar.gz` accompanying the implementation handoff
(SHA-256 `61bcdc5056fdbb1c0e308d6aa3cd439e9b97337f93175e76ac86e265c40aad33`).

To capture a series:

```sh
OV_RENDERER_TRACE_DIR=/tmp/renderer-after go test ./web/templates/pages \
  -run '^TestBrowserPerformance_ConversationLoadingMeasurements$' \
  -count=1 -timeout=300s -v
```

For a baseline with this harness, use Go's `-overlay` mapping the absolute paths
of `web/templates/layout/base_templ.go` and `web/static/dist/file-viewer.js` to
copies from the baseline revision, and a different output directory. Summarize:

```sh
python3 scripts/summarize-conversation-traces.py \
  /tmp/renderer-before /tmp/renderer-after results.csv
```

## Validation and audit

- Template generation and `go build ./cmd/server` passed.
- Layout/static tests and all non-browser component/page tests passed.
- Browser regressions passed for delayed renderer loading, Chat navigation/live
  cleanup, HTMX history, tool code boundaries, alert Markdown sanitization and
  detail loading, desktop chat links, and file previews including math/SVG.
- The lazy-loading browser test delays the renderer by 2.3 seconds. It checks
  Schedule/Models request no conversation assets, cold Chat/task-thread/alert
  rendering, first Markdown/code/tool/thinking/task links, late HTMX insertion,
  history restoration during the pending load, subsequent history hydration,
  shared promise identity, and one renderer request per document. It also checks
  Organization invite copying without loading Markdown and unexpected browser
  exceptions.
- A separate source/dependency audit confirmed the renderer and copy helper
  bodies are byte-for-byte identical to the original extracted code and all
  modified source/distribution asset pairs match. This audit also identified and
  covered the math-parser ordering and Organization copy-helper consumers.
