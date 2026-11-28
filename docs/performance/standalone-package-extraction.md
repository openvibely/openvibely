# Standalone package extraction (#1718)

The extractor now stats the opened verified file, supplies that descriptor and size to `zip.NewReader`, and streams TAR.GZ through a section reader. Both decompressors have fixed 128 KiB input buffers to amortize filesystem reads. There is no compressed-archive-sized heap buffer. Download size/SHA-256 verification is unchanged. Executable size limits, metadata allowances, permissions, exclusive partial creation, cleanup, file sync, atomic rename, and directory sync remain in place. TAR remainder validation now runs before rename and drains through gzip EOF (with a bound), rejecting damaged gzip trailers as well as extra executable entries.

## Method

Measured on macOS 27.0.1 (26A434), darwin/arm64, Apple M5 Pro, Go 1.27.4, APFS on `/System/Volumes/Data`. Baseline source: `438e958e42c03b2c862f8ae4e5a47476f832fbc2`, plus the same benchmark harness. Default Go GC settings; no race instrumentation in performance runs.

`BenchmarkExtractPackagedBinary` generates on-disk ZIP (Deflate) and TAR.GZ fixtures from `math/rand.NewSource(1718)`, with one regular `openvibely` entry (0755), outside timing. The fixtures are reused across before/after runs. Every operation opens the input anew and extracts to a fresh output pathname. The benchmark verifies SHA-256 and mode outside timing and deletes each output. Production file and directory fsync are included identically before and after. A calibration extraction and repeated reads provide warm-cache measurements; caches are not explicitly dropped.

Initial command (both implementations):

```sh
mkdir -p /tmp/ov1718-fixtures
OPENVIBELY_PACKAGE_BENCH_DIR=/tmp/ov1718-fixtures \
  go test ./internal/update -run '^$' \
  -bench '^BenchmarkExtractPackagedBinary$' -benchtime=3x -benchmem -count=5
```

The first file-backed implementation exposed small-read overhead. Fixed-size input buffers were added. Timing was also noisy, so the final comparison uses saved baseline/final test binaries, the same fixtures, ten operations per sample and five samples, with baseline then final executed sequentially for each format/size. No test or build commands were run concurrently with this matched comparison. Compile each revision with `go test -c ./internal/update -o /tmp/VERSION.test`, then for each format and size:

```sh
OPENVIBELY_PACKAGE_BENCH_DIR=/tmp/ov1718-fixtures \
  /tmp/VERSION.test -test.run '^$' \
  -test.bench '^BenchmarkExtractPackagedBinary$/^zip$/^128MiB$' \
  -test.benchtime=10x -test.benchmem -test.count=5
```

Heap measurements run `TestPackagedBinarySampleHeap` in fresh processes against existing fixtures. A GC precedes extraction; a separate goroutine samples `runtime.MemStats.HeapAlloc` every millisecond until extraction returns. Fixture creation and SHA-256 verification are absent from those processes. This measures sampled Go heap, not RSS; short peaks between samples may be missed.

```sh
OPENVIBELY_PACKAGE_HEAP_FILE=/tmp/ov1718-fixtures/128.zip \
OPENVIBELY_PACKAGE_HEAP_FORMAT=zip \
  /tmp/VERSION.test -test.run '^TestPackagedBinarySampleHeap$' -test.v
```

## Results

All sizes are bytes. Each row reports the median of five samples (10 operations/sample) from the matched runs. [Raw measurements](standalone-package-extraction-results.json) include every sample, initial investigations, fixture sizes, and heap observations.

| Format / payload | Compressed bytes | Before ns/op | After ns/op | Time change | Before B/op | After B/op | Before allocs/op | After allocs/op |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| zip / 16 MiB | 16,778,637 | 30,484,912 | 18,250,112 | -40.1% | 36,316,680 | 212,760 | 82 | 50 |
| zip / 64 MiB | 67,114,125 | 111,646,092 | 93,198,275 | -16.5% | 165,443,268 | 212,760 | 87 | 50 |
| zip / 128 MiB | 134,228,109 | 112,530,896 | 85,443,229 | -24.1% | 281,638,048 | 212,760 | 87 | 50 |
| tar.gz / 16 MiB | 16,779,106 | 24,881,942 | 26,989,175 | +8.5% | 36,323,142 | 210,724 | 102 | 67 |
| tar.gz / 64 MiB | 67,114,593 | 77,017,421 | 80,583,383 | +4.6% | 165,448,925 | 209,653 | 95 | 57 |
| tar.gz / 128 MiB | 134,228,582 | 270,404,138 | 207,347,696 | -23.3% | 281,651,992 | 210,289 | 93 | 52 |

At 128 MiB, B/op fell by 99.92% for both formats (target: at least 90%). All matched median time changes are within the 10% regression limit. Every benchmark extraction matched the seeded payload SHA-256 and 0755 permissions.

Timing noise was substantial: the initial 3-operation baseline ZIP/128 median was 113.1 ms, the unbuffered file implementation was 158.6 ms, and the first buffered 10-operation run was 249.8 ms. In matched runs it was 112.5 ms before and 85.4 ms after. TAR.GZ/128 baseline itself varied from 107.1 ms initially to 270.4 ms in the matched run. These observations support retaining fixed read buffers and using sequential matched comparisons, but do not establish stable production speedups. File/directory sync, APFS and shared-host activity remain sources of variance.

Maximum observed additional Go HeapAlloc over the post-GC baseline, across three fresh processes per cell:

| Format | Payload | Before additional heap | After additional heap |
|---|---:|---:|---:|
| zip | 16 MiB | 36,276,200 | 213,816 |
| zip | 64 MiB | 165,432,680 | 213,992 |
| zip | 128 MiB | 281,646,536 | 214,008 |
| tar.gz | 16 MiB | 36,240,632 | 228,816 |
| tar.gz | 64 MiB | 165,365,352 | 228,752 |
| tar.gz | 128 MiB | 281,651,256 | 228,352 |

For both formats, the observed final heap increase when scaling from 16 to 128 MiB is under 8 MiB; final additional heap stays under 0.3 MiB. Sampling excludes fixture setup and hashing.

## Validation and review

`go test ./internal/update`, `go build ./internal/update`, and `go vet ./internal/update` pass. Regression tests cover metadata short/long sizes, truncated ZIP, ZIP CRC, malformed/truncated/corrupt gzip, appended gzip garbage, extra executables, traversal and symlink executables, metadata-only packages, output creation and rename failures, partial cleanup, declared size bounds, and replacement of the input pathname after opening. Existing packaged staging, metadata, unsafe/ambiguous package, and resolved executable symlink tests pass.

Source review confirms download size/digest checks are unchanged; no archive-sized `ReadAll` remains in extraction. ZIP CRC is consumed during payload copying; TAR/gzip validation finishes before rename. The requested separate reviewer could not run because its provider returned HTTP 402 (insufficient balance). Independent review remains outstanding.
