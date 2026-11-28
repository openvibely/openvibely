# Computer transfer streaming (#1690)

Measured with Go 1.27.4 on an Apple M5 Pro, 48 GiB RAM, 18 logical CPUs.
Service measurements run on darwin/arm64; the actual workspace PUT handler runs
on linux/arm64 in Docker (Linux 6.12.76-linuxkit) on the same host, using a cross-compiled test binary.
Five runs per case, `-benchtime=500ms -count=5`, default GOMAXPROCS (18).
Other project test workloads were active on this host: timings are noisy and
are local measurements, not an isolated production throughput guarantee.

The baseline uses the original transfer implementation from commit `1a8a435e14b5f0847d500c3494452bb13e396f80`.
The service benchmark calls the real `transfer` method with temporary project,
repository and worktree directories, a persistence fixture, connection resolution,
and one or four independent task scopes. The HTTP endpoint drains uploads and
streams pregenerated file downloads without retaining the payload. Source fixtures are
generated before timing. A four-transfer operation includes all four files;
B/op and throughput in those rows represent the entire batch. Destination removal
is included in both versions. PUT measurements call the registered HTTP route
with a pregenerated source file; opening and closing that file are timed.

The benchmark samples process HeapAlloc every 1 ms above a post-fixture GC
baseline. This is approximate peak allocated heap, includes uncollected garbage,
and is not RSS or a precise reachable-object census. It includes repository and
HTTP server/client work. It may miss short-lived peaks. No payload-sized fixture
is retained in the measured process.

## Five-run medians

Each cell is **before → after**. Peak is MiB above the fixture baseline.

| Case | ms/op | MB/s | B/op | allocs/op | Peak MiB |
|---|---:|---:|---:|---:|---:|
| to_computer/1MiB/1 | 1.99 → 0.56 | 528.01 → 1871.52 | 2,305,427 → 281,715 | 269 → 240 | 12.06 → 5.65 |
| to_computer/1MiB/4 | 6.55 → 1.51 | 640.72 → 2776.03 | 9,236,221 → 1,174,475 | 1,170 → 1,128 | 23.48 → 7.04 |
| to_computer/10MiB/1 | 8.06 → 2.75 | 1301.16 → 3812.95 | 23,568,639 → 280,186 | 286 → 276 | 48.65 → 5.72 |
| to_computer/10MiB/4 | 14.12 → 7.68 | 2970.71 → 5463.12 | 94,260,397 → 1,169,817 | 1,279 → 1,276 | 169.65 → 7.62 |
| to_computer/25MiB/1 | 12.60 → 8.81 | 2080.81 → 2976.83 | 55,462,618 → 281,921 | 289 → 338 | 105.82 → 5.50 |
| to_computer/25MiB/4 | 34.51 → 20.12 | 3038.34 → 5212.87 | 221,841,888 → 1,176,329 | 1,293 → 1,521 | 395.38 → 7.52 |
| from_computer/1MiB/1 | 2.64 → 1.02 | 397.49 → 1026.01 | 2,268,745 → 314,185 | 313 → 282 | 9.11 → 5.76 |
| from_computer/1MiB/4 | 9.46 → 2.07 | 443.35 → 2028.62 | 9,116,894 → 1,307,080 | 1,415 → 1,298 | 23.38 → 7.50 |
| from_computer/10MiB/1 | 14.78 → 6.82 | 709.39 → 1536.76 | 23,537,421 → 316,626 | 618 → 571 | 48.61 → 5.56 |
| from_computer/10MiB/4 | 40.18 → 13.17 | 1043.86 → 3184.90 | 94,146,363 → 1,314,252 | 2,629 → 2,454 | 167.22 → 7.39 |
| from_computer/25MiB/1 | 48.09 → 11.62 | 545.10 → 2255.71 | 55,435,682 → 320,228 | 1,113 → 1,051 | 105.72 → 5.31 |
| from_computer/25MiB/4 | 71.20 → 29.64 | 1472.76 → 3537.67 | 221,734,745 → 1,339,683 | 4,574 → 4,382 | 310.54 → 7.23 |
| PUT/1MiB | 1.26 → 0.53 | 833.44 → 1986.47 | 2,244,218 → 304,135 | 87 → 61 | 6.33 → 2.91 |
| PUT/10MiB | 11.28 → 6.15 | 929.86 → 1705.51 | 23,486,739 → 304,090 | 97 → 60 | 44.79 → 2.90 |
| PUT/25MiB | 21.65 → 13.41 | 1210.97 → 1954.71 | 55,378,050 → 304,079 | 97 → 60 | 105.61 → 2.90 |

## Acceptance checks

- `BenchmarkComputerTransfer/to_computer/25MiB/1`: allocated bytes decrease 99.49%; median throughput changes +43.06%.
- `BenchmarkComputerTransfer/to_computer/25MiB/4`: allocated bytes decrease 99.47%; median throughput changes +71.57%.
- `BenchmarkComputerTransfer/from_computer/25MiB/1`: allocated bytes decrease 99.42%; median throughput changes +313.82%.
- `BenchmarkComputerTransfer/from_computer/25MiB/4`: allocated bytes decrease 99.40%; median throughput changes +140.21%.
- `BenchmarkWorkspacePUT/25MiB`: allocated bytes decrease 99.45%; median throughput changes +61.42%.

All 25 MiB cases meet the 90% allocation-reduction and no-more-than-10%
throughput-regression targets in this five-run sample. Growing files from 1 to
25 MiB adds less than 1 MiB allocation/op, including the four-file batches.
Four-transfer heap stays in the single-digit MiB range instead of hundreds of
MiB. Receives use a 32 KiB copy buffer and a 256 KiB buffered writer. Uploads read
directly through a checked request body with a 256 KiB WriteTo buffer; HTTP
transport buffering is additional and bounded. Write
batching avoids a filesystem write for every small network chunk. No staging
copy or full-file intermediate buffer is used.

## Validation and reproduction

```sh
go test ./internal/computertransfer
go test ./internal/service -run 'Test.*Computer' -count=1
go test -race ./internal/computertransfer ./internal/service \
  -run 'Test(CopyFailures|ReceiveCleanup|Upload|ComputerTransfer|ComputerDownload|ComputerUpload)' -count=1
go test ./internal/service -run '^$' -bench '^BenchmarkComputerTransfer$' -benchtime=500ms -count=5
go build ./internal/service
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./cmd/computer
# On Linux, or using a cross-compiled test binary in Docker:
go test ./cmd/computer -run 'Test(Workspace|HomePath|NativeFiles|TaskDesktop|FileTransfer)' -count=1
go test ./cmd/computer -run '^$' -bench '^BenchmarkWorkspacePUT$' -benchtime=500ms -count=5
```

For the baseline, keep the new benchmark fixtures but restore the two original
production files from the baseline commit (a Go `-overlay` can substitute the
service file without changing the working tree). Build the Linux test binary
before substituting the receiver implementation. Raw five-run results are in
[service before](computer-transfer/service-before.txt),
[service after](computer-transfer/service-after.txt),
[PUT before](computer-transfer/put-before.txt), and
[PUT after](computer-transfer/put-after.txt).

Tests verify SHA-256 identity for empty and exact-limit transfers in both
directions; plus-one rejection; growth after stat; absent, inaccurate and chunked
lengths; interruption and cancellation; source/destination close and I/O errors; concurrent request-body Read/Close;
ownership failure; existing destination preservation; and FIFO/special-file
protections. A real TCP chunked sender paused after limit+one verifies that
overflow cleanup and the 413 response do not wait for body-draining Close.
Direct handler/transport fixtures test incorrect Content-Length
independently of HTTP framing. On a real connection, bytes beyond a declared
short length are outside that HTTP message; a declared long length with premature
EOF is rejected by the HTTP reader. All application limits count actual body
bytes rather than trusting a header.

Destinations are exclusively created under os.Root and removed on failure.
They can be visible while copying; only a successful response denotes completion.
Directory creation may remain after failure. Cleanup errors are returned. Source
regular-file, identity, nonblocking FIFO and root/path checks remain unchanged.
Attachment publication and HTTP transport reuse are outside this change.
