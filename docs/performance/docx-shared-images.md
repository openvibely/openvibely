# DOCX shared image preparation

Issue: [#1774](https://github.com/openvibely/openvibely/issues/1774).

Prepared image data URIs and unsupported-media outcomes are cached by resolved ZIP entry for one preview. Each relationship still charges its image bytes against the existing 4 MiB per-image and 8 MiB aggregate limits. Rendered occurrences and response size are unchanged.

## Measurement

Same Apple M5 Pro host, Go 1.27.4, darwin/arm64, default benchmark settings. Fixtures use a seed-1 random RGB, alpha-255, 256×256 NRGBA PNG (197,021 bytes). Fixture generation is outside timing; the full preview is consumed. Distinct-image controls store the same PNG bytes in 32 separate ZIP parts. The baseline is the implementation before the cache, with the same benchmark source.

```sh
go test ./pkg/filecontent -run '^$' -bench '^BenchmarkDocxPreviewSharedImageTargets$' -benchmem -count=10
```

Medians of ten samples; [raw samples](docx-shared-images-results.json).

| Fixture | Before ns/op | After ns/op | Before B/op | After B/op | Before allocs/op | After allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| aliases_1 | 227,618.5 | 188,539.5 | 1,304,944 | 1,303,827 | 176 | 175.5 |
| aliases_8 | 1,212,880 | 212,600 | 10,243,318 | 1,319,846 | 726.5 | 508 |
| aliases_32 | 3,824,673 | 278,849 | 40,764,627.5 | 1,375,268.5 | 2,590 | 1,649 |
| fixed_32_drawings/one_ID | 227,402 | 250,331.5 | 1,349,268 | 1,347,402.5 | 1,172 | 1,172 |
| fixed_32_drawings/32_aliases | 3,740,708.5 | 261,069.5 | 40,760,717.5 | 1,375,664.5 | 2,589 | 1,649 |
| distinct_32 | 3,567,472 | 3,768,771.5 | 40,746,035.5 | 40,754,010 | 2,711 | 2,718.5 |

The 32-alias case reduced median time by 92.7% and allocated bytes by 96.6%, exceeding the required 50% and 80% reductions. Single-reference time improved by 17.2%; distinct-image time increased by 5.6%, within the 10% allowance. With 32 drawings held constant, aliases now have similar payload allocation to one relationship: approximately 1.38 MB versus 1.35 MB, rather than 40.76 MB versus 1.35 MB.

The first fixed-32-drawings/one-ID pair increased median time by 10.1%, so this control was rerun with ten samples per arm:

```sh
go test ./pkg/filecontent -run '^$' -bench '^BenchmarkDocxPreviewSharedImageTargets$/^fixed_32_drawings$/^one_ID$' -benchmem -count=10
```

Rerun medians before → after: 227,908 → 224,226 ns/op (-1.6%), 1,348,367.5 → 1,348,491.0 B/op, 1172 → 1172 allocs/op. Both initial and rerun samples are retained.

The issue's external baseline medians for 1/8/32 aliases were 0.406/3.217/10.241 ms and 1,306,131/10,228,761/40,759,524 B/op. This local baseline reproduces the allocation growth (approximately 1.30/10.24/40.76 MB); absolute timing is faster on this host. Acceptance comparisons use the local before/after pair, not the external times.

## Compatibility validation

Full serialized `DocumentPreview` values were saved before the change and compared byte-for-byte afterward for 1/8/32 aliases, one ID repeated 32 times, and 32 distinct parts. All matched, including text, ordering, alt text, data URIs, and repeated occurrences. The temporary comparison harness was removed after validation.

Permanent tests cover repeated IDs, many aliases, distinct payloads, canonical target aliases, missing/external targets, shared unsupported media, malformed SVG, archive read/open failures, referenced duplicate ZIP entries, unrelated duplicate entries, aggregate boundary/overflow (including unsupported aliases), and the per-image limit.

Validation: `go test ./pkg/filecontent`, `go build ./pkg/filecontent`, and `git diff --check`.
