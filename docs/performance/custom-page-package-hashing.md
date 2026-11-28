# Custom-page package hash buffer reuse (#1723)

Measured on Apple M5 Pro, darwin/arm64, Go 1.27.4, default GOMAXPROCS (18).
Baseline: `438e958e42c03b2c862f8ae4e5a47476f832fbc2` with the new benchmark file;
after: the same source and toolchain with the invocation-local 32-KiB buffer.
Fixtures use real files through `os.DirFS`; setup is excluded from timing.
Hash fixtures contain 100/2,000 1-KiB files or four 16-MiB files (exactly the
64-MiB limit). Three sequential measured runs per variant, without concurrent
benchmark commands. Earlier short exploratory runs are excluded below.

## Results

Medians of three runs; bytes are cumulative allocations, not peak RSS.
Timing varied substantially on this shared machine; these observations are not
an end-to-end speedup guarantee.

| Fixture | Before ms/op | After ms/op | Time change | Before B/op | After B/op |
| --- | ---: | ---: | ---: | ---: | ---: |
| HashTree/100x1KiB | 2.528 | 2.040 | -19.3% | 3,392,756 | 150,241 |
| HashTree/2000x1KiB | 75.285 | 55.750 | -25.9% | 67,836,910 | 2,364,390 |
| HashTree/4x16MiB | 36.602 | 27.925 | -23.7% | 137,624 | 39,384 |
| PublishHashTree/initial | 1736.529 | 1113.325 | -35.9% | 289,197,752 | 92,771,704 |
| PublishHashTree/replacement | 1305.675 | 1045.585 | -19.9% | 213,094,448 | 16,660,276 |

The 2,000-file fixture reduces allocated bytes by 96.5%, to 2.26 MiB,
below the 4-MiB target. Both small-file medians and the large-file median
improve, satisfying the 5% regression threshold in these measurements.

Publication results above are **separate end-to-end measurements** of
`Manager.PublishToInstance`, including validation, copies, SQLite writes,
instance creation/replacement and enablement. The static page package has
1,998 1-KiB assets, a manifest and HTML entry (2,000 total files); it has no
backend. Each iteration uses a fresh store and project. Replacement setup
publishes v1 outside timing, then measures publication of v2. Setup and cleanup
are excluded from benchmark time and B/op. Copy-buffer allocations elsewhere
in publication are intentionally unchanged.

## Allocation profiles on the product path

Separate single-iteration `-memprofile` runs, filtered with
`go tool pprof -top -alloc_space -focus='pageplugins.HashTree'`:

| Profile | Before cumulative HashTree | After cumulative HashTree |
| --- | ---: | ---: |
| Initial publication | 205.60 MiB | 6.00 MiB |
| Replacement run, including its initial-publication setup | 374.66 MiB | 13.58 MiB |

These are sampled cumulative allocations (pprof labels these binary units MB).
Unlike timed benchmark counters, memory profiles include setup. Thus the second
row includes both initial and replacement publication; it must not be treated as
replacement-only allocation. Before, `io.copyBuffer` under `HashTree` accounts
for 198.58/363.11 MiB in the respective profiles. After, no `io.copyBuffer`
allocation samples remain under `HashTree`. This confirms the buffer reduction
on actual publication paths while retaining all validation passes.

## Reproduction

Keep `package_fs_bench_test.go` identical for before/after; restore the baseline
`package_fs.go` for the before run. Run each variant sequentially:

```sh
go test ./internal/pageplugins -run '^$' -bench 'BenchmarkHashTree$|BenchmarkPublishHashTree' -benchmem -benchtime=1s -count=3

go test ./internal/pageplugins -run '^$' -bench 'BenchmarkPublishHashTree/initial$' -benchtime=1x -memprofile=/tmp/initial.pprof -o /tmp/pageplugins.test
go tool pprof -top -alloc_space -focus='pageplugins.HashTree' /tmp/pageplugins.test /tmp/initial.pprof

go test ./internal/pageplugins -run '^$' -bench 'BenchmarkPublishHashTree/replacement$' -benchtime=1x -memprofile=/tmp/replacement.pprof -o /tmp/pageplugins.test
go tool pprof -top -alloc_space -focus='pageplugins.HashTree' /tmp/pageplugins.test /tmp/replacement.pprof
```

## Validation and separate audit

Passed `go test ./internal/pageplugins`, `go test -race ./internal/pageplugins`,
`go build ./internal/pageplugins`, and `git diff --check`.

The regression tests compare actual filesystem fingerprints to an independent
v2 encoding oracle (whole-file SHA-256 digests). The compatibility, change and
file-boundary tests also pass with the original production file restored,
confirming the same expected fingerprints before and after. They cover empty trees/files,
nested sorting, renamed/changed content, identical bytes split across files,
parallel independent calls, excessive file counts/bytes, symlinks and special
file types. A reader implementing `WriterTo` verifies that this optional method
is never invoked, read errors propagate, and the opened file closes on failure.
Existing package tests exercise install, replacement and backend tamper checks.

A separate diff/call-site audit confirmed:

- Only the transfer buffer and copy dispatch change in production code.
- Sorted paths, length prefixes, per-file SHA-256 digests, `sha256-v2:` and
  existing count/byte limits and rejection rules remain intact.
- The buffer is local to each invocation; no shared mutable buffer or pool.
- Opening, reading, closing and error-return order remains unchanged.
- `validatePackageFS`, source validation and copied-tree verification in
  `Manager.install`, every publication hash, and `PrepareStart` backend launch
  verification still execute at their original boundaries.

## Raw benchmark results

Before:

```text
BenchmarkHashTree/100x1KiB-18  	     463	   2528259 ns/op	  40.50 MB/s	 3392760 B/op	    1532 allocs/op
BenchmarkHashTree/100x1KiB-18  	     528	   2102890 ns/op	  48.69 MB/s	 3392692 B/op	    1532 allocs/op
BenchmarkHashTree/100x1KiB-18  	     457	   3229457 ns/op	  31.71 MB/s	 3392756 B/op	    1532 allocs/op
BenchmarkHashTree/2000x1KiB-18 	      18	  64401146 ns/op	  31.80 MB/s	67836910 B/op	   30053 allocs/op
BenchmarkHashTree/2000x1KiB-18 	      15	  75284814 ns/op	  27.20 MB/s	67836278 B/op	   30048 allocs/op
BenchmarkHashTree/2000x1KiB-18 	       5	 247924083 ns/op	   8.26 MB/s	67841027 B/op	   30090 allocs/op
BenchmarkHashTree/4x16MiB-18   	      19	  57201998 ns/op	1173.19 MB/s	  137624 B/op	      82 allocs/op
BenchmarkHashTree/4x16MiB-18   	      42	  36601873 ns/op	1833.48 MB/s	  137624 B/op	      82 allocs/op
BenchmarkHashTree/4x16MiB-18   	      39	  27634673 ns/op	2428.43 MB/s	  137624 B/op	      82 allocs/op
BenchmarkPublishHashTree/initial-18         	       1	1430061917 ns/op	289205400 B/op	  225536 allocs/op
BenchmarkPublishHashTree/initial-18         	       1	2012906542 ns/op	289197752 B/op	  225415 allocs/op
BenchmarkPublishHashTree/initial-18         	       1	1736529084 ns/op	289192608 B/op	  225371 allocs/op
BenchmarkPublishHashTree/replacement-18     	       1	1305674917 ns/op	213179288 B/op	  141406 allocs/op
BenchmarkPublishHashTree/replacement-18     	       2	 811588687 ns/op	213079908 B/op	  141369 allocs/op
BenchmarkPublishHashTree/replacement-18     	       1	1648123042 ns/op	213094448 B/op	  141445 allocs/op
```

After:

```text
BenchmarkHashTree/100x1KiB-18  	     592	   2011055 ns/op	  50.92 MB/s	  150253 B/op	    1533 allocs/op
BenchmarkHashTree/100x1KiB-18  	     705	   2039964 ns/op	  50.20 MB/s	  150241 B/op	    1533 allocs/op
BenchmarkHashTree/100x1KiB-18  	     448	   2712264 ns/op	  37.75 MB/s	  150232 B/op	    1533 allocs/op
BenchmarkHashTree/2000x1KiB-18 	      16	  65418050 ns/op	  31.31 MB/s	 2364359 B/op	   30043 allocs/op
BenchmarkHashTree/2000x1KiB-18 	      20	  55749642 ns/op	  36.74 MB/s	 2364390 B/op	   30043 allocs/op
BenchmarkHashTree/2000x1KiB-18 	      24	  48119946 ns/op	  42.56 MB/s	 2364615 B/op	   30043 allocs/op
BenchmarkHashTree/4x16MiB-18   	      42	  27924913 ns/op	2403.19 MB/s	   39384 B/op	      83 allocs/op
BenchmarkHashTree/4x16MiB-18   	      42	  29276935 ns/op	2292.21 MB/s	   39384 B/op	      83 allocs/op
BenchmarkHashTree/4x16MiB-18   	      40	  27504135 ns/op	2439.96 MB/s	   39384 B/op	      83 allocs/op
BenchmarkPublishHashTree/initial-18         	       1	1461249416 ns/op	92788248 B/op	  225505 allocs/op
BenchmarkPublishHashTree/initial-18         	       1	1054350292 ns/op	92766056 B/op	  225335 allocs/op
BenchmarkPublishHashTree/initial-18         	       1	1113324833 ns/op	92771704 B/op	  225352 allocs/op
BenchmarkPublishHashTree/replacement-18     	       2	1868368958 ns/op	16660276 B/op	  141348 allocs/op
BenchmarkPublishHashTree/replacement-18     	       1	1045585167 ns/op	16671368 B/op	  141378 allocs/op
BenchmarkPublishHashTree/replacement-18     	       2	 617977750 ns/op	16438616 B/op	  141356 allocs/op
```
