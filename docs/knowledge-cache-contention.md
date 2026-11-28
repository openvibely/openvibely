# Knowledge-cache contention (#1681)

## Design and review

`Cache.Get` now holds the entry mutex only for lookup, flight registration and publication. Each key has one flight, which also acts as its generation token. Explicit overlapping-root invalidation marks registered flights invalid, including those queued for capacity. Invalidated results may finish their original call, but cannot enter the cache; coalesced callers retry. Filesystem events invalidate flights immediately and retain the existing debounce for cached entries. Watcher errors invalidate all entries and flights.

Four slots bound independent watch/build work per cache (the application uses `Shared`). Watch registration and recursive traversal use a separate mutex. A warm hit takes neither that mutex nor a slot. Same-key callers share a valid flight's result, including when watch failure prevents persistent caching. Callback panic releases capacity and wakes waiters. Close stops the watcher without waiting for arbitrary callbacks, clears entries, and prevents late publication. The API has no cancellation/error return: already queued calls finish uncached after close.

Separate code audit: reviewed lock ownership, publication/channel synchronization, panic cleanup, shutdown with queued/coalesced calls, overlapping/global roots, and watch registration failure. No callback or filesystem operation holds the entry mutex. The watch mutex is never acquired while holding the entry mutex. Watch traversal remains serialized, and rebuilds still traverse already watched trees; this change targets cross-key entry-lock contention, not filesystem load elimination.

## Environment and methodology

Baseline: `1a8a435e1`, with only the same benchmark files copied into an isolated checkout. Changed implementation: this PR. Machine: Apple M5 Pro, darwin/arm64, Darwin 27.0.0, APFS, Go 1.27.4, default GOMAXPROCS=18. Results are local filesystem/page-cache measurements, not production task-start estimates. Other background workloads were present on this shared host; the short consumer runs are noisy. The channel-gated correctness tests and controlled hold establish the cache-lock isolation independently of consumer throughput.

The controlled fixture primes B, enters A's callback, schedules release after 250 ms, and measures B's warm lookup. Each version runs 30 measured samples. The independent channel-gated unit test requires B to finish before A is released; a second cold key must also finish before release. Cleanup always releases the builder. Additional tests cover the four-builder bound, same-key coalescing, unchanged warm requests, invalidation during flight for ancestor/descendant/global roots, watch failure, external writes, absent/replaced/removed roots, watcher errors, panic and shutdown.

| Controlled fixture | Baseline | Changed |
| --- | ---: | ---: |
| Warm median | 251,005,625 ns | 209 ns |
| Warm p95 | 252,070,500 ns | 375 ns |
| Entire held-build iteration | 251,105,543 ns | 251,567,624 ns |
| Bytes / iteration | 2,914 | 3,134 |
| Allocations / iteration | 22 | 24 |

Warm p95 is below 25 ms and more than 99.99% below baseline. The held build still costs 250 ms: only unrelated waiting disappeared. Mutex profiles attribute 7.78 s to `Cache.Get` in baseline and none to cache mutex contention after the change. The changed mutex profile has 113 microseconds of runtime internal contention. Block profiles move the roughly 7.8 s warm mutex wait to the harness waiting for the deliberately blocked builder, with no material cache mutex wait.

`BenchmarkWarm -benchtime=1s -count=5` reports zero bytes and zero allocations in both versions. With `-cpu=1`, five-run median lookup time was 9.275 ns baseline versus 8.715 ns changed (6% lower).

## Actual consumers

`BenchmarkKnowledgeConsumers` calls `cachedKnowledgeSkills` and `cachedKnowledgeMemories`, including real SQLite project/agent lookups, catalog loading and Markdown rendering. Each operation starts 1, 4 or 8 distinct projects concurrently. Every project has 100 or 1,000 indexed standalone skills, the same number of agent-owned skills, and that many memory files/index entries. Both standalone and assigned-agent modes are measured. Fixtures verify catalog size outside the timed section. An operation measures both consumers, not a whole LLM turn.

Cold starts use a fresh shared cache/watcher; rebuilds invalidate project roots while retaining watches; warm starts reuse both projections. Unrelated measurements rebuild the requested project group while starting one additional, already-warm project from the same barrier. They report that additional call's duration separately. This concurrent-start fixture does not guarantee that a cold callback entered before the warm request, unlike the controlled test. Setup, invalidation, prior watcher teardown, and fixture validation are excluded; goroutine startup, current watch setup and consumer work are included. B/op and allocs/op are per group of starts. Timing uses three iterations per case and should be treated as descriptive, not a statistical production forecast.

Filesystem counts are measured in a separate instrumentation run using `scripts/benchmark-knowledge-fsops.py`. The temporary Go overlay counts `os.Stat`, `os.Lstat`, `os.OpenFile` and `(*os.File).ReadDir` calls during each operation, including watcher work. These are filesystem API operation counts, not complete kernel syscall totals: reads/closes, SQLite direct I/O and fsnotify's direct syscalls are excluded. System tracing was unavailable (`sudo -n fs_usage` requires a password). The same overlay measures peak concurrent catalog/memory callbacks. Instrumented timings are excluded from the timing comparison.

Full cold/rebuild/warm/unrelated measurements (wall ns, B/op, allocs/op and unrelated warm latency) are in [knowledge-cache-consumers.tsv](knowledge-cache-consumers.tsv). Observed unrelated warm consumer latency:

| Entries | Catalog | Rebuilding projects | Baseline warm ms | Changed warm ms |
| ---: | --- | ---: | ---: | ---: |
| 100 | standalone | 1 | 7.820 | 0.181 |
| 100 | standalone | 4 | 13.051 | 0.284 |
| 100 | standalone | 8 | 55.324 | 0.331 |
| 100 | agent | 1 | 15.758 | 0.284 |
| 100 | agent | 4 | 17.928 | 1.692 |
| 100 | agent | 8 | 87.480 | 0.515 |
| 1000 | standalone | 1 | 143.049 | 0.196 |
| 1000 | standalone | 4 | 536.001 | 0.242 |
| 1000 | standalone | 8 | 543.861 | 0.278 |
| 1000 | agent | 1 | 121.529 | 0.287 |
| 1000 | agent | 4 | 263.977 | 0.625 |
| 1000 | agent | 8 | 808.533 | 0.599 |

All unrelated warm samples improved, but total startup/rebuild wall times vary in both directions. For example, the eight-project, 1,000-entry agent rebuild averaged 971 ms baseline versus 865 ms changed; its cold start averaged 3552 ms baseline versus 4728 ms changed. Do not interpret this as a general catalog-throughput guarantee. Allocation totals are similar; the new cache pays for a flight and completion channel on each miss, while hits allocate nothing in the cache itself.

Measured filesystem API counts and callback peaks for every case are in [knowledge-cache-fsops.tsv](knowledge-cache-fsops.tsv). Baseline and changed counts are identical across all 48 cases. Warm calls make zero counted filesystem operations and start zero builders. Per project, 100-entry cold starts make 1,741 calls and rebuilds 518; 1,000-entry cold starts make 17,041 and rebuilds 5,018. Counts scale with the number of rebuilding projects; the unrelated warm project adds none. Actual consumer callbacks peaked at **2** in this fixture, versus **1** on baseline. The channel-gated saturation test reaches exactly **4**, and verifies that 32 callers on eight keys perform only eight builds.

### Uncontended warm investigation

The first five-repeat consumer run (`-cpu=1 -benchtime=300ms -count=5`, changed first) produced these median ns/op:

| Entries | Catalog | Baseline | Changed |
| ---: | --- | ---: | ---: |
| 100 | standalone | 54,637 | 56,150 |
| 100 | agent | 97,150 | 88,214 |
| 1000 | standalone | 36,522 | 48,523 |
| 1000 | agent | 73,906 | 97,229 |

The larger cases exceeded the 10% investigation threshold. Repeating the 1,000-entry agent case in reverse order (baseline first, three two-second repeats) gave median **48,677 ns baseline / 44,752 ns changed**, with identical **11,232 B/op and 275 allocs/op**. The standalone case also reversed: **26,827 ns baseline / 24,700 ns changed**, with identical **6,136 B/op and 142 allocs/op**. Neither initial slowdown repeated. CPU profiles also include untimed fixture creation/watch registration and are dominated by system calls, so they are not presented as warm-only profiles. The direct cache-hit benchmark independently improved by 6% with zero allocations. This host's consumer timings vary substantially between runs; the evidence supports removal of cache-lock waiting, not a precise consumer throughput improvement.

## Validation

Passed:

- `go test -race ./pkg/knowledgecache -count=10`
- `go test ./internal/service ./internal/agentskills ./internal/memory`
- `go test -race ./internal/service -run 'Test.*(Knowledge|ManagedAgentPermissions)'`
- `go build -o /tmp/openvibely-1681 ./cmd/server`
- `go test -race ./pkg/knowledgecache -run TestClose -count=3` (after adding failure-path watcher cleanup)
- `git diff --check`

The watch-error test owns synthetic event channels. It exercises the real event loop without sending into fsnotify's backend-owned channel, whose asynchronous kqueue shutdown may close that channel.

## Reproduction

```sh
go test ./pkg/knowledgecache -run '^$' -bench BenchmarkControlledContention -benchtime=30x -benchmem -mutexprofile=mutex.pprof -blockprofile=block.pprof
go tool pprof -top mutex.pprof
go tool pprof -top block.pprof
go test ./pkg/knowledgecache -run '^$' -bench '^BenchmarkWarm$' -benchtime=1s -count=5 -benchmem -cpu=1
go test ./internal/service -run '^$' -bench BenchmarkKnowledgeConsumers -benchtime=3x -benchmem
go test ./internal/service -run '^$' -bench 'BenchmarkKnowledgeConsumers/.*/.*/1/warm$' -benchtime=300ms -count=5 -benchmem -cpu=1
go test ./internal/service -run '^$' -bench 'BenchmarkKnowledgeConsumers/^1000$/^agent=true$/^1$/^warm$' -benchtime=2s -count=3 -benchmem -cpu=1 -cpuprofile=warm-cpu.pprof
python3 scripts/benchmark-knowledge-fsops.py
```

For the standalone warm recheck, replace `agent=true` with `agent=false`. Run identical commands and benchmark fixtures against the baseline checkout. The overlay script accepts that checkout as its optional argument and leaves both source trees and the Go installation unchanged.
