# Diff chunk allocation measurements (#1732)

`DiffFileChunks` now iterates inline lines and existing split pairs directly. A fixed two-line scratch array replaces the per-pair temporary slice; the output append/flush logic preserves the original boundaries. Split alignment and cache policy are unchanged.

## Method

Measured in the normal packages on darwin/arm64, Apple M5 Pro, Go 1.27.4, default GOMAXPROCS=18. Both versions use identical benchmark fixtures and options. Baseline is the original constructor from the parent revision; after is the direct iteration implementation. Three runs per case, packages run sequentially. Fixture construction is outside the timer and results are retained in package-level sinks. The additions fixture uses increasing NewNum and content `a short generated source line`. Mixed fixtures repeat context, 400 deletions, 298 additions, context, exercising unequal replacement runs spanning chunks.

```sh
go test ./web/templates/components -run '^$' -bench '^BenchmarkDiffFileChunks$' -benchmem -count=3
go test ./internal/handler -run '^$' -bench '^Benchmark(PrepareDiffChunks|DiffChunkRequest)$' -benchmem -count=3
```

The request benchmark serves chunk 0 of a 50,000-added-line stored execution diff using the real handler and test database. Cold runs clear the chunk cache each iteration; reported totals include that lock/reset and subsequent map allocation, source retrieval, parsing, revision validation, preparation of both layouts, and HTML rendering into a recorder. They exclude network transport and Git subprocesses. Warm runs prime the cache before timing. These are cumulative allocated bytes, not retained heap.

## Results

Medians of three runs; time in microseconds. Full measurements are in [diff-chunks-results.json](diff-chunks-results.json). Timing has substantial run-to-run variation on this shared machine; allocation reductions are stable.

| Fixture / lines / layout | µs/op before → after | B/op before → after | allocs/op before → after |
| --- | ---: | ---: | ---: |
| add/1000/inline | 54.7 → 51.3 | 269,481 → 162,113 | 1,065 → 54 |
| add/1000/split | 222.4 → 221.2 | 952,485 → 845,139 | 1,131 → 121 |
| add/10000/inline | 635.2 → 367.1 | 3,076,221 → 1,619,349 | 10,525 → 507 |
| add/10000/split | 1740.9 → 1800.9 | 12,909,347 → 11,452,498 | 11,012 → 995 |
| add/50000/inline | 3209.2 → 1436.2 | 16,803,086 → 8,085,025 | 52,534 → 2,509 |
| add/50000/split | 10431.1 → 6675.7 | 71,831,736 → 63,113,695 | 54,835 → 4,811 |
| mixed/1000/inline | 105.7 → 50.3 | 269,482 → 162,112 | 1,065 → 54 |
| mixed/1000/split | 286.3 → 203.7 | 837,723 → 716,066 | 1,125 → 115 |
| mixed/10000/inline | 1071.5 → 381.7 | 3,076,238 → 1,619,348 | 10,525 → 507 |
| mixed/10000/split | 2611.2 → 1129.5 | 8,243,431 → 7,053,243 | 10,876 → 861 |
| mixed/50000/inline | 3158.7 → 1145.5 | 16,803,071 → 8,085,014 | 52,534 → 2,509 |
| mixed/50000/split | 8309.1 → 8545.1 | 46,209,556 → 38,958,107 | 54,149 → 4,127 |
| PrepareDiffChunks | 10122.8 → 10314.7 | 92,635,246 → 75,199,253 | 157,374 → 57,325 |
| DiffChunkRequest/inline/cold=true | 20742.8 → 21178.3 | 134,706,144 → 117,268,973 | 163,095 → 63,045 |
| DiffChunkRequest/inline/cold=false | 226.6 → 300.6 | 665,676 → 665,664 | 5,466 → 5,466 |
| DiffChunkRequest/split/cold=true | 19650.8 → 20699.4 | 134,971,593 → 117,534,808 | 166,495 → 66,445 |
| DiffChunkRequest/split/cold=false | 395.4 → 508.5 | 931,362 → 931,353 | 8,866 → 8,866 |

At 50,000 additions, inline allocs/op decrease **95.2%** and bytes/op **51.9%**; split allocs/op decrease **91.2%** and bytes/op **12.1%**. All four issue targets are met. Constructor median times improve except add/10k/split (+3.5%) and mixed/50k/split (+2.8%); neither reaches the 5% investigation threshold.

## Request timing investigation

The first request batch showed a 5.3% split cold-request slowdown and 29–33% slower warm requests. To investigate timing drift, the same compiled before/after handler binaries were run sequentially in alternating order: before/after, after/before, before/after, each with `-test.run=^$ -test.bench='^Benchmark(PrepareDiffChunks|DiffChunkRequest)$' -test.benchmem -test.count=1`. No build or test jobs overlapped these runs. Raw results are recorded under `alternating_request_runs` in the JSON.

| Case | Median µs/op before → after | Change |
| --- | ---: | ---: |
| Cold preparation | 12,745.5 → 9,758.2 | -23.4% |
| Cold inline request | 22,495.5 → 20,143.0 | -10.5% |
| Cold split request | 23,341.7 → 19,265.4 | -17.5% |
| Warm inline request | 257.0 → 272.2 | +5.9% |
| Warm split request | 554.8 → 464.6 | -16.3% |

The cold-request slowdown did not repeat. Warm inline samples were 255.0/266.7/257.0 µs before and 244.5/325.4/272.2 µs after: the direction is not consistent across runs. Warm request allocation counts remain exactly 5,466 inline and 8,866 split in both versions. The changed constructor is bypassed on cache hits, and the cache snapshot/reuse tests pass. These measurements support reduced cold allocation churn, but do not establish a precise warm latency change on this machine.

## Cold preparation profile

Captured both versions separately with:

```sh
go test ./internal/handler -run '^$' -bench '^BenchmarkPrepareDiffChunks$' -benchtime=10x -memprofile=prepare.pprof -o prepare.test
go tool pprof -alloc_objects -list='components.DiffFileChunks' prepare.test prepare.pprof
```

The original profile attributes approximately 513,388 sampled objects to the split per-row append, 710,170 to inline `units` construction, and 187 to split `units` growth over the profiling run (not per operation). Afterward the constructor itself has zero flat sampled allocations: allocations appear in output line/pair appends, chunk/hunk appends, and the unchanged split builder. The fixed scratch array and row iterator have none. Preparation still clones 50,000 content strings; those expected allocations remain. The repeated unprofiled benchmark falls from 157,374 to 57,325 allocs/op and 92.6 MB to 75.2 MB.

## Compatibility and validation

The frozen original constructor in the test package is a compatibility oracle. Deep equality verifies complete chunk metadata, content, identities, boundaries, and split pairs for 199/200/201 rows, add/delete/context/mixed hunks, unequal replacements in both directions, multiple and empty headers, exact 64-KiB and crossing cases (including across hunks), an oversized pair, a long line, and empty/binary files. Existing tests verify rendered row counts, review placement, and `DiffChunkContainingLine` new-side precedence and deleted-side fallback.

Passed:

```sh
go build ./...
go test ./web/templates/components -run 'Test(Diff|Chunk|Progressive|Oversized|BrowserFunctional_(ProgressiveDiff|DiffChunk))' -count=1 -v
go test ./internal/handler -run 'Test.*DiffChunk' -count=1 -v
git diff --check
```

Browser tests ran in Chrome, including layout anchors, retries after eviction, and late review responses. Cache tests include snapshot reuse, invalidation, bounds/expiry, failed preparation, cancellation, and timeout. The desktop build emitted macOS deployment-target linker warnings but succeeded.

An independent read-only Codex audit found no production correctness issues. Its suggested longer-addition fixture and cross-hunk byte-boundary coverage were added. Its observation that cold-request timing includes cache reset overhead is documented above.
