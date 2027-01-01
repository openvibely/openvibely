# Frontend renderer benchmarks

Manual Chrome benchmarks for individual renderer updates and sustained streaming in a single growing running execution, in Compact and Full modes. These use the production renderer and bundled assets from each selected Git revision, with synthetic local data. No provider, database, or external service is needed.

These measure renderer updates, **not end-to-end page loading or scrolling**. Normal virtualization stays enabled. There is no fully materialized preview stress case in this harness.

## Run

Requirements: Python 3.9+, Go matching the repository, Git, tar, macOS or Linux `ps`, and Google Chrome/Chromium. On macOS the harness uses the standard Google Chrome application; otherwise it searches PATH for google-chrome, chromium, or chromium-browser. The Go module cache must be populated or module downloads must be available during builds.

From any directory:

```sh
python3 scripts/replay-memory-bench/frontend/run.py \
  --baseline main --candidate HEAD --suite all --runs 5 \
  --output /tmp/openvibely-frontend-comparison
```

The output directory must not exist and must be outside this worktree. Both refs are resolved to immutable commits before running. **Uncommitted renderer changes are not included**. The harness itself comes from the directory containing this runner, so the same fixtures are injected into both revisions. Revisions need the existing component browser-test helpers and renderer APIs; incompatible older revisions fail compilation rather than silently skipping coverage.

For a quick verification:

```sh
python3 scripts/replay-memory-bench/frontend/run.py \
  --baseline main --candidate HEAD --suite timing --mode compact --runs 1 \
  --output /tmp/openvibely-frontend-smoke
```

Options:

- `--profile`: streaming-only CPU/allocation profiles, performance traces, and heap snapshots; requires Node 22+.
- `--cpu`: sample Chrome process CPU usage once per second; use a separate diagnostic run.
- `--suite timing`: ordinary output without previews; tools, earlier unmatched tool, repeated thinking, unfinished result.
- `--suite memory`: ordinary output without previews; heap, DOM counts, Chrome process RSS, transcript reopen cycles, and page reload cycles.
- `--suite preview`: one real HTML preview near the live tail, inline and expanded; streaming time, heap, process RSS, removal and reload.
- `--suite streaming`: sustained prose, tools, mixed content, and individual Markdown block workloads, reported separately.
- `--suite all`: all four suites, reported separately.
- `--mode compact|full|both` (default both).
- `--runs N` (default five). Use five for comparisons; one only verifies the runner.

Timing, memory and preview suites use 200, 1,000 and 5,000 calls/sections. Streaming uses 64, 256 and 1,024 KiB of source. The full five-run comparison takes many minutes. Builds finish before browser measurements. Browser runs are sequential, with baseline/candidate order alternating between repetitions. Each leaf case starts a fresh Chrome process/profile. Temporary source archives and binaries are deleted on exit; original worktrees remain untouched. Missing Chrome, skipped cases, failed assertions, and missing results fail the run. On failure, completed samples and logs remain in the output directory; rerun with a new output directory.

The `.go.txt` files are manual fixtures, injected as `_test.go` files only into temporary archives. The runner also copies the shared `chat_streaming_benchmark_test.go` helper used by the existing regression test. The new workload matrix runs only through the manual runner; it does not add slow benchmarks to ordinary CI.

## What is measured

### Sustained streaming: prose, tools, and Markdown blocks

```sh
python3 scripts/replay-memory-bench/frontend/run.py \
  --baseline main --candidate HEAD --suite streaming --cpu --runs 5 \
  --output /tmp/ov-streaming-cpu
```

Each content type gets a separate browser/test process per size and display mode:

- `text-only`: plain assistant prose, without tool or thinking markers.
- `tools-only`: repeated tool calls and their results, without assistant prose.
- `mixed`: formatted prose, fenced code, thinking, tool calls and results.
- `headings`, `lists`, `tables`, `blockquotes`, `rules`, `code-blocks`: workloads dominated by that Markdown block type. Lists and quotes include paragraph separators to keep successive records as distinct blocks; rules include prose between dividers.
- `markdown-mixed`: all six Markdown types plus paragraphs, without tools or thinking.

Use `--scenario markdown-all` to run just the seven Markdown cases, or select one by name. For example:

```sh
python3 scripts/replay-memory-bench/frontend/run.py \
  --baseline main --candidate HEAD --suite streaming --scenario markdown-all \
  --size-kib 64 --mode full --cpu --runs 3 --output /tmp/ov-markdown-cpu
```

Run the same selection separately with `--profile` instead of `--cpu` to compare layout, allocation, and retained-heap measurements. Faster rendering can process more intermediate updates under the same arrivals; compare processed-character counts alongside cumulative allocations. The 64 KiB cases are short and whole-browser CPU samples are especially sensitive to startup and sampling boundaries; use 256 KiB or larger for follow-up CPU comparisons.

All receive 1 KiB chunks every 50 ms, scheduled independently of rendering, through
`makeMeasuredStream`, which extracts the production stream coalescer. This is a
repeatable accelerated stream, not a model-speed estimate or a network benchmark.
The fixture is shared with `TestBrowserPerformance_IncrementalChatRendering`;
that regression test retains its original mixed, 8 KiB/50 ms baseline comparison.
The manual runner uses each selected Git revision's production incremental renderer.
The same current workload helper is injected into both revision archives.

Filter a quick run with `--scenario text-only --size-kib 64 --mode compact --runs 1`.
Full runs include all ten content types, 64/256/1024 KiB, and Compact/Full modes.
Sizes are **KiB**, not tool counts. The final source may end mid-record, like a
response still streaming; all source bytes must be received and rendered. The test
checks tool-card presence/absence and records a visibility latency for every chunk.

Reports include p95 chunk-to-paint-proxy latency, instrumented renderer/worker
elapsed time (not CPU time), processed characters, chunk size and arrival span.
The paint proxy waits two animation frames after a successful renderer commit;
it is not a screen capture. With `--cpu`, each case also records browser process
CPU seconds, average CPU percent and sampled peak CPU percent. CPU covers the
whole observed browser case, including setup, draining and final reconciliation,
not only the arrival interval. Results stay separate by content, mode and size
(the size is part of the case name even in whole-case CPU rows).

### Identify CPU and memory causes

```sh
python3 scripts/replay-memory-bench/frontend/run.py \
  --baseline HEAD --candidate HEAD --suite streaming --profile \
  --size-kib 256 --mode full --runs 1 --output /tmp/ov-streaming-profiles
```

This diagnostic run captures each content type separately. Use `--scenario` to
select one. Node 22+ provides the Chrome DevTools connection without npm packages.
The page waits until capture begins, then streams through the production coalescer
and **virtualized transcript** path while following the incoming text. A runtime
assertion rejects bypassing virtualization. The original incremental-vs-full
regression test keeps its historical nonvirtualized workload; it is not the same
measurement. CPU results from the initial manual streaming harness before this
viewport correction should not be used as normal-chat measurements.

Each `*.profile/` directory contains:

- `cpu.cpuprofile`: sampled main-page JavaScript self time and call stacks.
- `trace.json`: browser performance trace, including layout, paint, GC and worker
  activity. Open it in Chrome DevTools Performance.
- `allocations.heapprofile`: allocation stacks sampled at 32 KiB, including objects
  collected during the stream, to expose allocation churn. Open in DevTools Memory.
- `before.heapsnapshot`, `after.heapsnapshot`: snapshots after forced GC, taken
  outside the streaming capture. DevTools Memory comparison/retainers can reveal
  what keeps objects alive. These do not cover all native browser/GPU memory.
- `hotspots.md`, `hotspots.json`: ranked CPU self-time and allocation sites, full
  allocation stacks, layout/paint/GC durations, and post-GC shallow-size growth.
- `sources/`, `metadata.json`: captured script sources and script IDs/URLs/positions,
  browser version, DOM counts, and heap measurements. Sources remain available
  after the temporary HTTP server is gone.

CPU and allocation profiles cover the main page's V8 isolate. Worker/native costs
need the browser trace; `(program)` is unattributed profiler time, not a JavaScript
function. Trace durations are wall time and may overlap across threads/categories;
GC nested events are merged per thread/category rather than double-counted.
Allocation samples are estimates of churn, not retained bytes. Snapshot group
sizes are **shallow** bytes, not dominator retained sizes. The first render also
warms code/caches; growth alone does not establish a leak. Inspect allocation
stacks and snapshot retaining paths before deciding what to change.

Profiling adds overhead. `--profile` cannot be combined with `--cpu`; run ordinary
measurements separately. Profiled timing reports are deliberately named
`profiled-samples.json` and `profiled-summary.*`. Do not mix them with unprofiled
performance comparisons. The same current capture/workload hooks are installed
in both temporary revisions, without replacing their production renderer assets.

### Ordinary output: timing

Each fixture grows through all three sizes and times an awaited `renderLiveChatContent` update. It records initial render time, update time, repeated source processed, segments linked, DOM elements, and mounted tools. An unfinished result contains 10,000 repetitions of `output\n` (about 70 KB) per size, is warmed once, then receives `more output\n`. Other scenarios append one completed call or thinking section. Timing uses the existing production browser test helper, with no memory polling or forced GC. The renderer promise is not an end-to-end paint measurement.

### Ordinary output: memory

Each size receives a fresh transcript. The unfinished-result fixture uses 100,000 repetitions of `output\n` (about 700 KB), deliberately larger than the timing fixture. After loading and one update, it measures three remove/reopen cycles at 5,000 calls and two full page reload/reopen cycles. These are fixture reloads, not the complete application navigation lifecycle.

### With one preview

The production preview loader and viewer use a local HTML fixture. Only visible tool cards are mounted (asserted below 30). Three calls arrive while the preview is inline, then one arrives while expanded. Identity, entered text, iframe load count, and scroll state are checked. Closing restores the inline frame; removal and reload must leave zero iframes.

Opening the viewer can itself reset scroll on either revision. The fixture records `scrollBeforeReset`, then sets and verifies scroll immediately before streaming. It tests **streaming preservation**, not a guarantee that viewer opening preserves scroll. Inline timings summarize the three updates per sample first, then take the median across repetitions.

### Memory interpretation

Heap is Chrome's `performance.memory.usedJSHeapSize`, with precise-memory-info enabled. Retained snapshots call exposed GC twice; `beforeGC` is recorded separately. Heap peaks are sampled every 25 ms and process RSS every 250 ms, so neither is an exact maximum. RSS sums the Chrome process tree from `ps`, can double-count shared pages, and is not exact physical RAM usage. RSS may remain high after objects/iframes are removed because Chrome retains allocated pages.

The summary subtracts each browser's empty-page heap/RSS from corresponding snapshots and expresses memory in MiB. Peak counters span the process lifetime for RSS; heap peak counters reset on page reload, so inspect phases rather than interpreting the last heap sample as the whole-run maximum. Process peak deltas subtract baseline RSS, not baseline peak. Memory polling and forced GC perturb timing; compare `timing` suite values separately from memory/preview runs.

Short reopen cycles can reveal retained growth but do not establish leak freedom. Process memory is noisy: keep the machine idle and compare medians and ranges, not isolated samples.

## Chrome CPU usage

Add `--cpu` to the renderer runner for CPU measurements in timing, memory,
preview, and streaming suites:

```sh
python3 scripts/replay-memory-bench/frontend/run.py \
  --baseline main --candidate HEAD --suite all --runs 5 --cpu \
  --output /tmp/openvibely-frontend-cpu
```

The sampler reads cumulative user+system CPU time using macOS/Linux `ps`, only
for Chrome/Chromium descendants of the current test binary. Other open browsers,
the Go test server, and the Python sampler are excluded. Each interval reports
CPU-time deltas divided by elapsed wall time: 100% means one fully occupied core,
and multiple browser processes can exceed 100%. The average is duration-weighted.

Each `*.cpu.json` contains raw interval samples, observed CPU seconds, observed
wall seconds, average CPU percent, and peak sampled CPU percent. The same data
is attached to each case in `samples.json`. Summary tables aggregate CPU metrics
across repetitions in `whole-case-cpu` rows (Size=0 means the whole case, not an
empty transcript). These cover observed browser lifetime, including setup, GC,
waits, and teardown, rather than a specific size or renderer call. They are not
JavaScript profiles and do not identify individual functions.

Polling is approximately once per second plus `ps` overhead. CPU-time precision
is platform dependent (`ps` on Linux commonly rounds to whole seconds), so short
interval peaks can be coarse. New processes establish a baseline; CPU before
first observation, after last observation, and in processes that start and exit
between polls is missed. Results are sampled estimates, not exact totals or
instantaneous peaks. No observed Chrome intervals fails the run rather than
reporting a misleading zero. Keep `--cpu` runs separate from uninstrumented timing
comparisons. This option applies to `run.py`; `mixed_loading.py` is unchanged.

## Outputs

- `manifest.json`: pinned commits, arguments, platform, Go/Chrome versions, harness hashes.
- `*-build.log`, per-case `*.log`: compilation and full browser-test output.
- `samples.json`: all raw reports, saved after every completed case (bytes for memory, milliseconds for time).
- `summary.json`, `summary.md`: per-revision, per-case, per-size medians, ranges and sample counts. Preview/no-preview and measured phases stay distinct.

Keep results, profiles, and dumps outside the repository. Do not turn noisy timing or RSS thresholds into CI assertions.

Check the summary calculations without launching Chrome:

```sh
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover \
  -s scripts/replay-memory-bench/frontend -p 'test_*.py'
```

### Running-turn HTTP loading

The renderer harness above does not measure application loading. The handler test
below loads a real task page, uses the production websocket and history endpoint,
and exercises concurrent paging, late results, navigation, and completion:

```sh
go test ./internal/handler -run '^TestBrowserFunctional_RunningOutputWindowInChrome$' -count=5 -v > /tmp/running-window.log
OV_RUNNING_WINDOW_FULL_SEED=1 go test ./internal/handler -run '^TestBrowserFunctional_RunningOutputWindowInChrome$' -count=5 -v > /tmp/running-full-seed.log
```

The second command is a test-only control: it substitutes the full transcript in
the initial HTML while retaining the same current renderer. It is **not a Git
revision comparison**. Both cases use 5,000 calls plus an earlier pending tool.
Diagnostics report time from navigation start to hydrated rows, uncompressed HTML
and transcript bytes, retained JS heap after GC, DOM count, and one sampled Chrome
process-tree RSS total. RSS is absolute (not baseline-adjusted), can double-count
shared memory, and is not a peak. These are local-fixture measurements, not real
network latency. Timing/RSS values are reported rather than used as CI thresholds.

### Mixed-output application loading

```sh
python3 scripts/replay-memory-bench/frontend/mixed_loading.py \
  --baseline main --candidate HEAD --runs 3 \
  --output /tmp/ov-mixed-loading
```

This separate harness opens the actual task page and uses its HTTP history and
WebSocket endpoints. It compares pinned Git revisions, with prose, lists, fenced
code, thinking, small/large tool results, and an earlier unresolved tool. Sizes
are approximately 1, 10, and 50 MiB (`--sizes 1` for a smoke test). Both modes run.
Use `--huge` to append an additional unfinished result of approximately the chosen
size; that fixture's total source is consequently about twice the selected size.
Use `--mode compact` or `--mode full` to split long batches. `--resume` reuses saved
samples and archives after verifying the revisions and fixture have not changed;
failed samples remain recorded rather than being silently retried.

Results include navigation-to-renderer-idle latency (not first paint), uncompressed
initial HTML and source bytes, retained JS heap after GC, DOM count, and a single
absolute process-tree RSS sample. `updateMS` includes the append HTTP request,
stream delivery, waiting for the live render promise for the exact received source,
and a 30 ms polling interval; it is **not** comparable to renderer-only update timings.
Global idle flags alone are insufficient: a streaming timer/frame may not have started
rendering yet. The fixture tracks the renderer's source and promise across reopening.
`updateRenderOutcome` and `splitRenderOutcome` distinguish `rendered` from `cancelled`
(including timeout); summaries count each outcome separately. Cancelled renders are
not counted as successful tool pairing and their old row models are not inspected.
Earlier results using only idle flags may undercount HTTP update latency or falsely
report a missing result association; rerun them with this harness. In `--huge` cases,
the update closes the large unfinished result before delivering the late result.
RSS is not a peak, is not baseline-adjusted, and can count shared memory twice.
There are no previews. Paging/concurrent updates are checked when a revision
supports running windows. Reopening and completion are checked on both revisions.
Failed or timed-out cases remain in the results and are excluded from medians.
The runner saves isolated revision archives and logs outside the repository.

The `fallback` field records whether initial display used the renderer's plain-text
fallback. A run can pass transport/paging checks yet fall back instead of displaying
normal tool cards; report that separately, rather than describing it as successful
normal rendering. Large-item cases explicitly exercise this limitation.

## Markdown line scanning

From the repository root, compare a trusted baseline revision with the working copy (including uncommitted renderer edits) using Node.js:

```sh
node scripts/replay-memory-bench/frontend/markdown-lines.mjs main > /tmp/markdown-lines.jsonl
```

The script verifies exact UTF-16 line offsets and code ranges against the baseline, then measures the scanner and `codeRanges(text, true)` independently. Each JSON row includes nine alternating-order samples and median milliseconds per call. Inputs include short prose, a single 1 MiB line, and 5k/10k/20k lines of prose with inline and fenced code using LF, CRLF, or rotating CR/LF/CRLF endings. These timings exclude worker startup, DOM updates and painting.

### Transcript selection

With Node 22+ and Chrome, compare two virtual-list files. Set `CHROME` to the
browser executable outside the default Mac installation. For example, with
`BASE` set to the revision before the selection change, run

```sh
git show "$BASE:web/assets/chat-virtual-list.js" > /tmp/ov-selection-base.js
node scripts/replay-memory-bench/frontend/selection.mjs /tmp/ov-selection-base.js web/assets/chat-virtual-list.js 5 > /tmp/selection.json
```

The runner alternates version order and uses a fresh 500 px transcript per case.
`handlerMS` measures selecting one character through forced layout. `selectMS`
includes this and the explicit viewport refresh, plus a scroll and selection
extension for the 31-row and whole-transcript drags. These are scripted DOM
operations, excluding user input delays. A separate mouse test checks native
autoscroll in both directions. Counts are `[mounted, retained]` with retained
including detached row nodes. `copyMS` measures a clipboard event and text
extraction, excluding system clipboard I/O. Output must match the baseline
character for character. `clearMS` includes the viewport refresh after clearing.
