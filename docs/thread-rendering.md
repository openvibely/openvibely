# Thread navigation and rendering

Normal HTMX navigation can show a previously visited thread before its GET completes. `web/assets/thread-navigation.js` keeps up to twenty thread snapshots in memory: a page shell plus structured transcript sources, parsed row data and height measurements. Rendered assistant rows, user-message text and embedded raw output are stripped from the shell. A bootstrap restores sources directly onto DOM nodes before the normal thread initialization scripts run; only visible assistant rows are rendered. The cache is capped at 64 MiB of estimated distinct string storage plus per-record overhead, with a thirty-minute idle expiry. This is a storage estimate, not measured JavaScript heap usage. Each cached fragment retains only the latest five executions and their parsed row models. Older pages loaded by scrolling are excluded from this shared cache, and the earlier-history cursor is rebuilt so they can be fetched again. Loading older history therefore does not increase the entry's cache budget. Browser back/forward history remains managed separately by HTMX. It does not preload conversations or persist them to browser storage. Chat cache keys require an explicit `project_id`; task keys include the complete URL and query so different views do not collide.

The server response remains authoritative. Task page responses embed the bounded transcript, whether from a cached or cold HTMX navigation, a browser reload or a direct link, so the conversation arrives with the page instead of in a second request. Non-thread tabs request it with `X-OpenVibely-Thread-Refresh` when a cached preview is shown. Refreshes preserve unchanged terminal executions and the live composer draft and attachments, including edits made while waiting. The server's queue, send/stop controls and active-turn guard are reconciled into the preserved composer. Changing workspace tabs during a refresh keeps the selected view and still applies fresh conversation state. HTMX writes invalidate the cache; a write started after the navigation request also fences out that older response. Deleted/inaccessible threads cannot remain visible from a cached preview. Existing request cancellation prevents late responses from replacing newer navigation.

Visible message HTML and tool-control event handlers are rebuilt from cached data. Matching source reuses cached row descriptions; changed source is projected again. Only a rendered revision held on a live DOM node can skip hydration; serialized revision attributes alone cannot.

Cached Chat previews do not advance the authoritative input revision, so their pending refresh can still commit the destination URL. If a live question update supersedes that refresh, navigation commits without replacing the newer Chat state; ordinary stale transcript updates remain rejected. Skipped navigation responses are emptied before HTMX processes them, so preserved elements and out-of-band swaps cannot mutate the live transcript even with `swap:none`. Sidebar same-page checks use the displayed route while that refresh is pending; cancelled duplicate clicks do not abort the active navigation.

While a preview is visible, an inert template retains the outgoing history element until HTMX commits navigation. This prevents saving the destination under the previous URL, including when a warm navigation is aborted by another navigation. Browser back/forward remains owned by HTMX.

`web/assets/chat-virtual-list.js` renders terminal and running executions from lightweight row descriptions. The existing control-marker parser links tool calls/results and groups message text, thinking and compaction activity without creating their HTML. Only rows in the viewport plus 250 pixels above and below it receive Markdown parsing and tool DOM. Unvisited rows use estimated heights; visited rows retain their nodes and measurements. User bubbles and other already-rendered rows still use measured spacers once the list reaches 40 rows. Execution wrappers and raw source stay intact. Only bracketed transcript controls are interpreted; XML-style thinking and tool invocations are no longer converted. Running parser checkpoints preserve completed controls independently of display groups; only the provisional suffix is parsed again. Unmatched tool calls retain their FIFO result queues. Full-mode live updates identify changed rows directly, including earlier tools receiving results, and locate the visible range by binary search over existing row positions. Hydration, source replacement, mode changes and ordinary scrolling retain full reconciliation; cumulative-source checks and array copies still scale with loaded history. Compact summaries retain aggregate counts, and closed thinking defers its Markdown body until opening or explicit materialization. Enhanced SVG previews retain their existing DOM-preserving path.

Height corrections preserve the visible row or bottom pin. Width changes invalidate offscreen estimates and measure visible content without rendering the rest of the transcript. Focused rows and active media stay mounted. Selection, native find/select-all and printing explicitly materialize offscreen rows; new and changed rows continue rendering while Find is active. Escape, page navigation and history restoration resume windowing. Hidden workspaces skip normal virtualization work until their chat area becomes visible again, when ResizeObserver schedules the visible window. Initial hydration waits for that measurable viewport before restoring scroll and revealing messages; leaving the page releases a pending viewport wait. Find/select-all also skip hidden transcripts and do not suspend chat windowing when invoked from Changes. Navigation and history serialization retain source and placeholders without rendering unvisited rows. Composer history and keyboard bubble navigation only materialize existing user-bubble DOM. Detached transcripts release their observers and row references without remounting discarded rows.

Cold transcript history is revealed together after its visible window has rendered and height estimates have settled, without waiting for fonts or attachment images. Data-only cached transcripts follow the same rule: the stripped shell stays hidden until its visible rows and scroll position are ready, without waiting for the server refresh. Already-rendered content stays visible during hydration. Visibility uses the `data-transcript-hydrating` attribute rather than an inline style, so HTMX's delayed style settling cannot hide a completed transcript again. The existing layout observer follows late growth only while the user is pinned to the bottom. Deferred image-scroll callbacks recheck that the original transcript is still mounted and that the reader still wants to follow output.

## Running output windows

Running executions initially send the newest 75 parsed display items, targeting
1 MiB of source. A tool header and its result are separate items. Earlier pending
call headers and an active compaction marker are included as boundary context;
completed intervening calls do not keep the entire history in the browser.
The resume byte offset is the end of the original transcript, not the size of
this smaller display seed. Windowed views bypass the full-source snapshot
subscription, and discovery does not replay their omitted prefix in the background.

Upward scrolling requests earlier windows through `/chat/output/:id`. The cursor
contains a source byte boundary and a digest of the initial prefix: appends keep
it valid, while rewritten output conflicts instead of mixing revisions. Paging
replaces the previous boundary context and keeps incoming deltas and the stream
position intact. Navigation caches the latest seed and its absolute offset,
excluding history browsed during that visit. Normal full-source snapshots remain
in use for small executions. If history conflicts while a windowed execution is
still streaming, normal thread navigation refreshes the seed and subscription
while retaining composer state.

The limits are soft: one indivisible result/thinking/Markdown block, pending-call
headers or ambiguous Markdown/legacy controls can exceed them. Plans are
supplied separately by the persisted plan projection.
The server currently reads and parses the entire raw transcript to locate safe
boundaries; this reduces client transfer and rendering, not server scan cost.
The open view also continues accumulating subsequent deltas. Find/selection/print
materialize loaded rows; fetching all unloaded history for those actions is not
implemented. Export/provider replay APIs remain complete.

## Limits

A cold open still renders and parses the bounded execution history from the page response. Control-marker parsing still covers the loaded source, but Markdown parsing and HTML construction are deferred for offscreen rows. A single uninterrupted Markdown message remains one row and is fully parsed when that row enters the window. Visited offscreen nodes are retained for the lifetime of the mounted transcript. These changes do not add background subscriptions to unopened threads or replace snapshot refreshes with event-sequence synchronization.

## Validation

Browser coverage exercises cached display before a delayed response, authoritative refresh, draft preservation, back/forward, aborted requests, eviction/expiry, mutation invalidation, deleted threads, scroll anchoring during height corrections, remounting, native find, real tool rendering and continued incremental output. Lazy-rendering tests count Markdown calls, verify that large offscreen Markdown is not parsed, compare grouped output with the eager renderer, and exercise cached/history navigation through the real task endpoint. Existing Chat/task navigation and scroll tests also load the shipped scripts.

```sh
go test ./web/templates/pages -run 'TestBrowserFunctional_(ThreadCacheAndVirtualRows|TaskThreadNavigationScrollState|ChatNavigationStateAndActiveStream)InChrome' -count=1
go test ./web/templates/components -run '^TestBrowserPerformance_LazyTranscriptFirstPaint$|^TestBrowserComponent_(LazyTranscript|VirtualizedCompletedTranscript|TranscriptScrollCoordinatorInChrome|IncrementalChatRendering|EarlierPrependPreservesMovingReader|EarlierLoaderContinuousUpwardInput)' -count=1
go test ./internal/handler -run '^TestTask(LazyCachedNavigationInChrome|CachedNavigationRefreshInChrome)$' -count=1
```
