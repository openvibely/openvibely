# Streaming and persistence benchmarks

This directory contains reusable streaming and persistence benchmark tools. Keep reports, raw results, profiles, and databases outside the repository.

- [History loading](history/README.md): file-backed synthetic thread opens and older pages, completed/running/plan responses, server duration, allocations, response sizes, and driver row counts.
- [Repeated checkpoint follow-ups](checkpoint/README.md): generated 11 MiB image checkpoint, real local provider transports, cache reuse/invalidation/eviction, allocations and retained memory. No user data or paid calls.
- [Concurrent streaming](concurrent/README.md): one or ten tasks in one backend/database process; text-only and tool-use separately; CPU, allocation/reclamation rates, heap/RSS, output gaps, and storage throughout each turn.
- [Frontend renderer updates and memory](frontend/README.md): real Chrome, ordinary output and one-preview cases separately; pinned Git comparisons with live-update timing, JS heap, process RSS, and reopen checks.
- [Sequential app flow and browser loading](app-flow/README.md): empty task followed by five completed follow-ups, native compaction/continuation, cold opens, and verified cache-hit reopens.

Build model peers and injected test harnesses in temporary checkouts. Keep generated results, profiles, model binaries, and databases outside this worktree. Pin baseline and candidate revisions, run identical workloads separately from compilation/tests, and report each operation and mode separately. The two model peers are different: concurrent tests require the concurrent peer.

For a focused repository microbenchmark:

```sh
go test ./internal/persistence/sqlite/ -run '^$' -bench BenchmarkTranscriptPath -benchtime 10x -count 3
```

That benchmark isolates persistence operations; it is not a naturally growing conversation or a browser test.

### Long-thread checkpoint resume

Keep the ordinary streaming runs above; they do not cover loading a saved
checkpoint on a long thread. The additional service benchmark creates twenty
persisted follow-ups with 10 MiB of replay data each, then resumes through the
production checkpoint/budget boundary:

```sh
go test ./internal/service -run '^$' -bench '^BenchmarkCheckpointResume$' -benchtime=1x -count=3 -timeout=10m
```

Cases cover a fully covered history, a newer uncovered follow-up, missing and
incompatible checkpoints, and native checkpoint resumes for OpenAI/Anthropic.
Textual checkpoint cases also cover OpenAI-compatible and Ollama. Native cases
include a 10 MiB saved checkpoint. `replays/op` reports how many executions were
hydrated (expected 0 when fully covered, 1 for the suffix, 20 for fallback).
The adapter is a local verifier: no model calls or inference timing are involved.
A deliberately large synthetic token window keeps the fallback cases admissible;
this is not a claim about real provider limits. Database/fixture creation is
excluded from timing and allocation counters. `B/op` measures Go allocations,
not peak RSS or SQLite's native memory. Use a fresh process and OS sampling if
measuring those separately. The matching regression test is
`TestCheckpointResumeLoadsOnlyUncoveredReplay`.

### Running display reads

```sh
go test ./internal/persistence/sqlite -run '^$' -bench '^BenchmarkRunningDisplayRead$' -benchtime=250ms -count=3
go test ./internal/persistence/sqlite -run '^$' -bench '^BenchmarkRunningDisplay(Write|Flush)$' -benchtime=3x -count=3
```

`Read` times `GetDisplayExecutionTail` on 100, 1,000 and 5,000 complete
call/result pairs plus a partial UTF-8 result. Both raw and structured fixtures
use the same bytes. `SQL/op` counts SELECT statements including execution
metadata, excluding transaction control. An untimed probe counts transcript
bytes returned by those queries (`read-B/op`), bytes in the display seed
(`returned-B/op`) and uses of the full-output query (`full/op`). These are
logical payload sizes, excluding index metadata and physical SQLite page I/O.
`B/op` counts Go allocations. `Write` measures one 5,000-call batch, and
`Flush` measures a whole 1,000-call raw stream in 4 KiB writes.

Migration 252 adds a byte seek index on display groups and sparse SHA-256
states for the public output. No transcript backfill runs on upgrade. The
writer checkpoints only after a complete line at a parser boundary with no
pending call or active compaction. Each interval contains at least 38 items.
Two complete intervals plus the unfinished suffix cover the 75-item target.
The reader applies the existing shared byte budget and context rules. An older
page validates the original prefix using the nearest hash state at or before
its revision length, independently of the page position. Rewrites invalidate
affected checkpoints in the same transaction.

The contiguous reader remains the fallback when there are too few safe
boundaries, including short or pre-upgrade executions and unreadable hash
states. An early unmatched tool, unfinished compaction, ambiguous Markdown,
reference definition or legacy marker can prevent later checkpoints. The
unsealed suffix must then be read from the last usable boundary, potentially
from the beginning. Very large indivisible items can still exceed the budget.
The first write after upgrade may scan existing output to seed checkpoints.
Finalization, full exports, model replay and reconnect reads are separate from
the timed initial display query.
