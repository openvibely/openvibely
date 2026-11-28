# Automation dispatch dequeue performance (#1558)

The dequeue selector now walks a partial covering index ordered by
`next_attempt_at, created_at, id`. It checks pending/expired-processing eligibility
inside the index and stops at the first eligible row. Submitted and terminal
history is excluded. The selector stays inside the existing single
`UPDATE … RETURNING`, so selecting the winner and advancing its lease remain
atomic. Retry times, expiry boundaries, attempt increments, and tie-breaking are
unchanged.

Migration 242 adds `idx_automation_dispatch_order`. The existing status index is
retained for recovery queries. `INDEXED BY` prevents the dequeue selector from
choosing that status index and sorting the eligible OR branches again. The
explicit status predicate matches the partial-index predicate.

## Reproduction

```sh
OV_DISPATCH_MEASURE=1 go test ./internal/persistence/sqlite \
  -run '^TestAutomationDispatchDrainMeasurement$' -count=1 -v -timeout=45m
```

The opt-in test records 20 runs for each size and variant. It uses the full
migrated schema (including constraints, triggers, foreign keys and unrelated
indexes), cloned into an in-memory database. The baseline drops only the new
index and substitutes the original selector. Both variants use the same bound
connection, atomic update, and RETURNING decoder; telemetry is omitted from both.
Each successful claim is followed by the production `MarkDispatchQueued` call,
matching the outbox state changes in the dispatcher's drain loop. This measures
database draining, not task execution or the other dispatcher authorization and
envelope reads.

Each fixture has 1,000 or 10,000 eligible rows (80% pending, 20% expired
processing), plus 50 live processing leases, 50 future retries and 100 terminal
rows. Timestamps are scrambled relative to IDs, with ties in both timestamp
columns. Every run restores that mix outside the timer. Drain time includes
claiming and marking submitted; claim latency excludes marking submitted. The
reported p95 is the median of the 20 per-run nearest-rank p95 claim latencies.
Queue rows examined are not exposed by the repository's `database/sql`
instrumentation and were not measured.

## Results

Measured on 2026-11-28 on Apple M5 Pro, macOS 27.0.1, darwin/arm64,
Go 1.27.4, modernc.org/sqlite v1.63.0 (SQLite 3.54.1). The original selector
and status index match commit `1a8a435e14b5f0847d500c3494452bb13e396f80`.
Both variants ran sequentially in one test process on the same shared host;
no other builds or tests from this task ran during measurement. Host load can
vary; [all 80 run measurements](automation-dispatch-queue-results.csv) are retained.

| Eligible rows | Before median drain | After median drain | Before claim p95 | After claim p95 |
| --- | ---: | ---: | ---: | ---: |
| 1,000 | 297.006 ms | 49.448 ms | 492.750 µs | 37.604 µs |
| 10,000 | 24,316.434 ms | 509.138 ms | 4,608.770 µs | 38.583 µs |

The new 10,000-row median is **1.71×** the original 1,000-row baseline
and **10.30×** the new 1,000-row median, both below 15×. Its per-item p95
claim latency is **99.16% lower** than the original 10,000-row baseline,
exceeding the required 50% reduction.

Before, at both queue sizes:

```text
MULTI-INDEX OR
INDEX 1
SEARCH automation_dispatch_outbox USING INDEX idx_automation_dispatch_pending (status=? AND next_attempt_at<?)
INDEX 2
SEARCH automation_dispatch_outbox USING INDEX idx_automation_dispatch_pending (status=? AND next_attempt_at<?)
USE TEMP B-TREE FOR ORDER BY
```

After, at both queue sizes:

```text
SEARCH automation_dispatch_outbox USING COVERING INDEX idx_automation_dispatch_order (next_attempt_at<?)
```

Completed validation:

```sh
go test ./internal/persistence/sqlite/... ./internal/service -count=1 -timeout=8m
go test -race ./internal/persistence/sqlite -run 'TestAutomationDispatch(OrderAndEligibility|ConcurrentMixedLeases)$|TestAutomationRepoConcurrentLeaseAdmitsExactlyOnceWithFilePool$' -count=1 -timeout=3m
go build -o /tmp/issue1558-server ./cmd/server
```

## Validation and limits

Regression tests compare the claimed sequence with the original global ordering,
including tied pending/expired rows, exact expiry and retry boundaries, future
retries, live leases, terminal rows, and recovery after a claimant crashes. Query
plans are checked with and without `ANALYZE`. Eight concurrent claimants using two
file-backed database handles must claim every pending/expired row exactly once.
The migration is tested through repeated upgrade/downgrade cycles.

Live leases with earlier ordering keys still need to be skipped. A large prefix
of unexpired processing leases can therefore increase lookup work; the index
does not promise constant-time selection for arbitrary live-lease distributions.
Normal successful draining moves each claimed row to submitted, removing it from
this index. The fixture includes live leases, but is not a model of an unbounded
number of simultaneously processing rows or durable filesystem latency.
