# Resized PNG compression evidence (#1711)

## Change and equivalence

For the 1568 and 2000 profiles, ordinary resized PNGs above 512,000 bytes and at or below 3,932,160 bytes carry their privately owned raster into soft-target compression. The encoded PNG remains the initial best candidate and the source of metadata. Opaque NRGBA pixels are exposed through an RGBA view of the same allocation, matching PNG decoding and preserving the JPEG encoder's fast path. Transparent NRGBA retains its straight RGB channels, including hidden colors. No original raster, cache, or raster field is added to provider-bound `InputFile` values.

Palette output, hard-limit JPEG fallback, passthrough, GIF, JPEG, WebP, and the 6000 profile do not supply this raster. Unsupported raster representations also use decoding. Alpha removal can mutate only the privately owned raster. The sequential attachment loop releases that reference before preparing the next image.

Tests compare every pixel and the complete resulting `InputFile` against compression through the original decode path, including opaque, transparent, and 16-bit inputs with ICC metadata, both affected profiles, and four-image batches. Other cases cover soft-threshold sides, palette and hard-limit fallback, corrupt input, fitting images, other formats, and the 6000 profile. The full attachment suite (including orientation tests), the three image-send service tests, the relevant package build, and attachment `go vet` passed. Equivalence and fallback tests also passed with the portable scaler selected in a temporary Darwin test harness; the harness was removed afterward.

## Fixture and decode/trial counts

`BenchmarkPNGPreparation` creates deterministic screenshot-like grayscale panels with fine two-pixel detail, outside the timer. The 3000×2000 source is 1,591,777 bytes, below the 10 MiB upload limit. Benchmarks assert the ordinary truecolor PNG path and soft/hard bounds; they cannot silently measure palette output instead. The small control is 160×100 and stays below the soft target. No model API is used.

A separate local instrumented test counted `decodeAttachmentImage` and `encodeJPEG` calls, resetting counters between preparation and compression. Instrumentation was removed after measurement. The committed corrupt-IDAT regression also proves that supplying the retained raster bypasses decoding.

| Profile | Prepared dimensions | PNG bytes | Original decodes | Compression decodes, before → after | JPEG trials, before → after | Final JPEG bytes |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 1568 | 1344×896 | 1,195,002 | 1 | 1 → 0 | 1 → 1 | 419,340 |
| 2000 | 2000×1333 | 2,835,293 | 1 | 1 → 0 | 6 → 6 | 502,163 |

Both final files were byte-identical to the decode-path results. The 16-bit source is resized into eight-bit NRGBA by the existing scaler; reuse concerns that prepared representation, not the original 16-bit samples.

## Repeated benchmarks

Measured on Darwin/arm64, Apple M5 Pro, Go 1.27.4, default GOMAXPROCS 18. Baseline production source: `438e958e42c03b2c862f8ae4e5a47476f832fbc2`. The benchmark was added and the baseline test binary saved before implementation. Each version ran five repetitions with `-benchtime=1s -bench BenchmarkPNGPreparation -run '^$'`. Fixture generation, qualification, and writing batch files are excluded from the timers. Batch benchmarks include file reads and prepare one or four images sequentially.

Medians (timing in milliseconds except the small-control rows, which use nanoseconds):

| Profile / case | Before time | After time | Before B/op | After B/op | Bytes reduction | Before allocs/op | After allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1568 / prepare | 171.625 ms | 117.902 ms | 38,596,328 | 33,683,426 | 12.7% | 1,605 | 1,069 |
| 1568 / batch1 | 165.659 ms | 126.744 ms | 41,948,338 | 37,035,294 | 11.7% | 1,639 | 1,102 |
| 1568 / batch4 | 619.764 ms | 573.517 ms | 167,792,976 | 148,142,008 | 11.7% | 6,553 | 4,411 |
| 2000 / prepare | 640.812 ms | 405.175 ms | 66,627,608 | 55,800,253 | 16.3% | 2,333 | 1,154 |
| 2000 / batch1 | 520.704 ms | 453.807 ms | 69,979,840 | 59,152,245 | 15.5% | 2,369 | 1,188 |
| 2000 / batch4 | 1,803.096 ms | 1,754.714 ms | 279,918,560 | 236,609,216 | 15.5% | 9,469 | 4,752 |
| 1568 / small | 1,101 ns | 937.9 ns | 5,296 | 5,296 | 0% | 6 | 6 |
| 2000 / small | 1,229 ns | 1,432 ns | 5,296 | 5,296 | 0% | 6 | 6 |

Wall times on this shared host varied substantially. In particular, the apparent 2000 small-control regression did not reproduce in five alternating before/after runs using `-cpu=1 -benchtime=1s -bench 'BenchmarkPNGPreparation/.*/small'`:

| Control | Before ns/op, min / median / max | After ns/op, min / median / max |
| --- | --- | --- |
| 1568 | 1,044 / 2,298 / 5,513 | 1,028 / 1,336 / 2,969 |
| 2000 | 1,584 / 2,221 / 5,179 | 1,341 / 2,026 / 3,071 |

All control runs retained 5,296 B/op and six allocations. These measurements show no repeatable control regression beyond noise; they do not establish a tight 5% confidence bound. Qualifying allocation savings exceed 10% in every case. Preparation and batch timing medians improved for both profiles; timing percentages should not be treated as portable guarantees.

## CPU and heap inspection

Separate CPU and heap profiles were collected from the saved before/after test binaries. CPU profiling perturbed the existing Darwin native-scaler path: some runs changed PNG color type or greatly increased JPEG allocations even with unchanged baseline code. CPU-profile wall times were therefore excluded from performance comparisons. A completed pair with `GOGC=off`, `-benchtime=1x`, and both four-image cases showed 250 ms of sampled PNG decoding under baseline `applyCompressionTarget` and none under the optimized function; JPEG trials still accounted for 510/520 ms respectively. These sampled times are diagnostic only. The unprofiled counters above independently establish decode and trial counts.

Heap-only runs used default GC, `-benchtime=3x -bench 'BenchmarkPNGPreparation/.*/batch4' -memprofile=...`, with `/usr/bin/time -l`:

| Measurement | Before | After |
| --- | ---: | ---: |
| Maximum process RSS | 140,001,280 B | 125,894,656 B |
| Peak process memory footprint | 111,657,776 B | 100,746,080 B |
| Sampled total allocated space | 1,837.78 MiB | 1,573.16 MiB |
| Sampled `image.NewRGBA` allocations | 1,014.54 MiB | 778.28 MiB |
| Sampled `image.NewNRGBA` allocations | 273.91 MiB | 274.45 MiB |

Profiles include fixture creation, qualification and benchmark calibration, so totals are not per-operation measurements. Heap-only batch times also improved: 692.807 → 626.608 ms (1568) and 2,375.917 → 1,940.529 ms (2000). Post-GC in-use profiles contained runtime/reflection allocations, with no retained image raster allocations in either version. RSS is a process high-water mark, not an exact count of simultaneously live Go rasters. Together with the ownership boundary and sequential loop, these results support bounded four-image preparation without retaining a raster per output.

## Reproduction and validation

```sh
go test ./internal/llm/attachment -count=1
go test ./internal/llm/attachment -run '^$' -bench BenchmarkPNGPreparation -benchmem -benchtime=1s -count=5
go test ./internal/service -run 'Test(NewImagesResizeOnSendAcrossModelSwitch|AnthropicSendsOtherContentWithOversizedAnimatedWebP|OpenAISendsResizedAnimatedWebPWithOtherContent)$' -count=1
go build ./internal/llm/... ./internal/service
```

To compare the original revision, copy the benchmark and its fixture/qualification helpers into a baseline checkout, adapting the qualification call to the original two-return-value `prepareImageWithConfig` signature. Save each version with `go test -c -o /tmp/attachment-VERSION.test ./internal/llm/attachment`. Invoke the binaries sequentially with the same benchmark flags; collect `-test.cpuprofile` separately from `-test.memprofile` and inspect with `go tool pprof -alloc_space` / `-inuse_space`. Keep profiling runs separate from timing runs.
