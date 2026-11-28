# Secret redaction allocations

Issue: [#1649](https://github.com/openvibely/openvibely/issues/1649).

`Redact` now finds the first match before replacing each pattern. A nonmatching pass keeps the original string. For a late match, it replaces only the suffix beginning at that match and joins it to the unchanged prefix. For a match in the first 1/16 of the string, it replaces the whole string to avoid allocating an almost-full suffix and then copying it again during concatenation. Pattern order and replacement strings are unchanged; `LooksDominatedBySecrets` is unchanged.

This avoids the full-prefix double scan of a `MatchString` guard followed by replacement of the whole input for late matches. For early matches, the rescanned prefix is bounded to 6.25% of the string length. The first match itself is still scanned twice. The suffix approach relies on the current patterns having no start anchors or empty matches, and on a valid first match remaining valid at the beginning of a suffix, including the word-boundary patterns. Exact-output regression cases and a legacy-oracle fuzz target cover this contract. A storage-identity test checks that benign input returns the original backing string.

## Scope coordination

[#1589](https://github.com/openvibely/openvibely/issues/1589) was still open when this change was implemented. Both scoped write and edit paths still call `memory.Redact` on this branch. No current-project task matching that issue number was found. This change preserves their output; it does not change ordinary-file versus managed-memory policy. If #1589 removes ordinary-file filtering, the scoped-edit results below will no longer describe that path. Reassess this optimization if all production callers are removed.

## Measurement method

Host: Apple M5 Pro, macOS 27.0.1, darwin/arm64, Go 1.27.4. Baseline source: `1a8a435e14b5f0847d500c3494452bb13e396f80`.

`BenchmarkRedact` uses 1 KiB, 64 KiB, and 1 MiB inputs:

- Benign: exactly `strings.Repeat("ordinary documentation text. ", n/29+1)[:n]`.
- Sparse: replace the end of that input with one group of synthetic secret shapes covering all pattern families. Placing matches at the end exposes prefix rescanning. The first generic key abuts a word in these fixtures and does not satisfy its word boundary; the following provider-specific secrets do match. A separate regression case covers a late generic-key match.
- Dense: repeat that group and truncate to the requested size.

Inputs are prepared outside timing, results are retained in package-level sinks, and allocations are reported. The production scoped-edit runs use five samples, `-benchtime=300ms`, and the host default GOMAXPROCS (18). The final helper comparison uses `-cpu=1`, five samples, and `-benchtime=500ms` to compare production, legacy, and simple-guard implementations from the same compiled test binary. For each sample, each fixture is run through all three variants consecutively; variant order reverses on alternate samples. Neither compilation nor setup is timed. Host contention caused substantial timing variation; these are local measurements, not a controlled user-latency study.

An initial suffix-only candidate increased dense-fixture allocation volume by about 9–10% because of concatenation, and alternating measurements showed matching latency regressions. This motivated the early-match branch in the final implementation. Its 1/16 cutoff bounds duplicate prefix scanning while avoiding those almost-full suffix copies; it does not claim a bound on the first match's own rescan cost.

`BenchmarkScopedEdit1MiB` alternates a one-line, equal-length change in an exactly 1 MiB document through the scoped tool executor, validates the final bytes outside timing, and includes path checks, JSON decoding, file reading, replacement, filtering, touched-file tracking, and atomic persistence. Setup and initial file creation are excluded. Separate filter-only and filesystem-only (read plus atomic write, including sync) controls are reported; they are not subtracted from end-to-end time because cache and GC costs are not additive. None of these measurements includes an LLM request, browser interaction, or network latency.

## Reproduce

```sh
go test ./internal/memory ./internal/service -run '^$' \
  -bench 'Benchmark(Redact|ScopedEdit1MiB)$' -benchmem -benchtime=300ms -count=5

go test ./internal/memory -run '^$' -bench '^BenchmarkRedact' \
  -benchmem -benchtime=500ms -count=5 -cpu=1
```

For the original production scoped-edit benchmark, use the baseline `redact.go` with the new benchmark files; the legacy helper benchmark remains runnable in the final tree.

The alternating helper samples were collected with:

```sh
go test -c ./internal/memory -o /tmp/redact-memory.test
python3 - <<'PY'
import subprocess
for sample in range(5):
    for size in (1024, 65536, 1048576):
        for fixture in ('benign', 'sparse', 'dense'):
            variants = ['BenchmarkRedactLegacy', 'BenchmarkRedact', 'BenchmarkRedactGuard']
            if sample % 2:
                variants.reverse()
            for variant in variants:
                print(f'# sample {sample + 1}', flush=True)
                subprocess.run([
                    '/tmp/redact-memory.test', '-test.run=^$',
                    f'-test.bench=^{variant}$/^{fixture}$/^{size}$',
                    '-test.benchmem', '-test.benchtime=500ms', '-test.cpu=1',
                ], check=True)
PY
```

## Results

All table entries are medians of five samples. Raw samples: [baseline production](secret-redaction-before.txt), [alternating helper comparison](secret-redaction-helpers.txt), [final production scoped edit](secret-redaction-after.txt).

| Fixture | Before ns/op | After ns/op | Change | Before B/op | After B/op | Before allocs/op | After allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 KiB benign | 57,534 | 52,953 | -8.0% | 18,576 | 0 | 27 | 0 |
| 1 KiB sparse | 61,901 | 73,256 | +18.3% | 25,617 | 9,376 | 33 | 42 |
| 1 KiB dense | 58,769 | 66,750 | +13.6% | 19,145 | 19,001 | 53 | 63 |
| 64 KiB benign | 5,465,867 | 3,530,999 | -35.4% | 1,179,860 | 0 | 28 | 0 |
| 64 KiB sparse | 5,045,267 | 4,767,810 | -5.5% | 1,179,861 | 461,144 | 28 | 42 |
| 64 KiB dense | 8,391,949 | 9,255,145 | +10.3% | 2,036,206 | 1,954,390 | 157 | 162 |
| 1 MiB benign | 65,729,264 | 56,856,403 | -13.5% | 18,875,554 | 13 | 35 | 0 |
| 1 MiB sparse | 62,933,432 | 57,641,000 | -8.4% | 18,874,920 | 7,342,704 | 33 | 46 |
| 1 MiB dense | 105,247,062 | 105,229,083 | -0.0% | 36,091,170 | 34,862,412 | 255 | 259 |

The 1 MiB benign allocation reduction is greater than 99.99% (18,875,554 to 13 B/op). The residual amortized bytes are regexp scratch/pool costs, not document copies; the storage-identity test independently verifies input reuse. All benign medians improve, satisfying the 5% limit.

The matching exceptions to the 10% latency target are explicit: 1 KiB sparse +18.3% (11.4 µs), 1 KiB dense +13.6% (8.0 µs), and 64 KiB dense +10.3% (0.86 ms). The implementation retains these tradeoffs to remove document-sized allocations on nonmatches and avoid whole-prefix rescanning for late matches. The first match is necessarily found before replacement and then scanned again by the standard regexp replacer; small matching inputs can pay more for that check than they save in copying. Sparse allocation volume falls about 61–63%, and dense allocation volume does not increase. Larger sparse inputs improve and the 1 MiB dense median is essentially unchanged. Host contention limits causal attribution of the exact latency deltas; these results do not establish a universal speedup for secret-heavy inputs.

The simple guard comparison quantifies the alternative double-scan cost (full allocation measurements are in the raw helper samples):

| Matching fixture | Simple guard ns/op | Selected ns/op |
| --- | ---: | ---: |
| 1 KiB sparse | 82,692 | 73,256 |
| 1 KiB dense | 63,487 | 66,750 |
| 64 KiB sparse | 7,835,846 | 4,767,810 |
| 64 KiB dense | 8,232,547 | 9,255,145 |
| 1 MiB sparse | 100,799,438 | 57,641,000 |
| 1 MiB dense | 100,752,847 | 105,229,083 |

The selected path reduces the simple guard’s 1 MiB sparse median from 100.8 ms to 57.6 ms and its allocation volume from 14.68 MB to 7.34 MB. The simple guard is faster on dense inputs in this run; the selected approach prioritizes avoiding repeated long-prefix scans while retaining standard replacement semantics.

### Scoped one-line edit

| Fixture | Before ns/op | After ns/op | Change | Before B/op | After B/op | Before allocs/op | After allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| filter | 151,969,750 | 73,836,333 | -51.4% | 18,897,988 | 1,506 | 70 | 3 |
| filesystem | 9,657,170 | 17,372,356 | +79.9% | 1,058,629 | 1,058,612 | 18 | 18 |
| end_to_end | 109,383,653 | 81,238,760 | -25.7% | 23,131,538 | 4,238,184 | 298 | 237 |

These are measured tool-executor and control timings, not measured user-visible save latency. The filesystem control is unchanged code; its variation illustrates host/filesystem noise. The full edit still allocates for reading, string replacement, byte conversion, and atomic persistence. Removing redaction copies therefore does not make the whole edit allocation-free.

## Correctness and build validation

- `go test ./internal/memory -count=1`: passed, including exact legacy-output cases, original-string storage reuse, and secret-dominance checks.
- `go test ./internal/service -run '^TestScopedFilesRuntime' -count=1 -timeout=120s`: passed.
- `go test ./internal/memory -run '^$' -fuzz '^FuzzRedactMatchesLegacy$' -fuzztime=20s -parallel=2`: passed, 161,819 executions.
- `go build -o /tmp/issue1649-server ./cmd/server`: passed.
- `git diff --check` and Go formatting checks: passed.
- `go test ./internal/service -count=1 -timeout=600s`: passed in 239.379s. The first full-package attempt exhausted a 180s timeout without reporting an assertion failure; the longer run completed successfully.
