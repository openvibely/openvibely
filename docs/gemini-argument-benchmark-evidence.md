# Gemini streamed argument assembly: #1782

## Audit

The starting branch already contains the implementation and regression tests in
`cd7957fb8dda4b0dfecb31ce5e7829759a262e70`. Review found no additional production
fix necessary: `setArgument` keeps a pointer to a `strings.Builder` in the pending
argument tree, appends without converting the prefix, and materializes strings
once before final JSON encoding. Ordinary response text is untouched.

The tree belongs to a pending call. Completion deletes the pending entry;
replacement drops the previous value/tree. `sendTurn` owns the assembler across
continuation segments and releases it on return, including cancellation and
errors. Returned parts contain serialized arguments, never builders. String
continuation flags and object validation still gate completion and execution.

The remaining acceptance gap was reproducible performance evidence against all
three production paths. This follow-up adds those benchmarks and tests for
complete Args removing omitted buffered fields, escaped strings with scalar
siblings, and completed call ID reuse. The new tests also pass against the
original implementation, verifying preservation of replacement semantics.
In particular, unmarshaling complete Args into the interface replaces the whole
tree; omitted fields are not merged from the old tree.

## Measurement

Measured on Apple M5 Pro, darwin/arm64, Go 1.27.4, default GOMAXPROCS=18.
Baseline uses `partial_args.go` from issue reference commit
`c8ad70d173a93f775e0e3422461f3d7262187182`; revised uses the inherited implementation
above. All other code, benchmark fixtures, compiler and machine are identical.
A Go build overlay selects the original file without modifying the working tree.

Three alternating baseline/revised runs use 200 ms per benchmark. Tables report
independent medians of ns/op, B/op and allocs/op; raw samples are in
[baseline.txt](benchmarks/gemini-1782/baseline.txt) and
[revised.txt](benchmarks/gemini-1782/revised.txt). Allocated bytes are cumulative,
not peak live memory. These synthetic ASCII workloads do not predict typical
production latency. Some initial runs overlapped short regression test commands;
small-call timing was subsequently checked separately without concurrent checks.

Each timed iteration creates a fresh call and retains its result. Fixtures and
expected values are prepared outside the timer, and final content is verified
outside the timer. The helper uses a pre-parsed `content` path and excludes JSON
serialization. Assembler includes JSON-path parsing and final JSON encoding.
SSE uses one fragment per event through `parseStreamInto`, including decoding,
assembly and final encoding; it excludes network and tool execution.

### Helper

| String KiB | Fragment B | Baseline ns/op | Revised ns/op | Baseline B/op | Revised B/op | Baseline allocs/op | Revised allocs/op |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 64 | 16 | 8,608,218 | 108,808 | 144,530,430 | 351,335 | 12,293 | 4,120 |
| 64 | 64 | 2,882,513 | 57,652 | 36,133,139 | 302,129 | 3,075 | 1,046 |
| 64 | 1,024 | 237,659 | 31,347 | 2,264,678 | 278,388 | 192 | 79 |
| 128 | 16 | 27,052,432 | 197,039 | 564,091,462 | 646,240 | 24,579 | 8,218 |
| 128 | 64 | 8,852,387 | 91,197 | 141,023,867 | 547,889 | 6,150 | 2,072 |
| 128 | 1,024 | 749,585 | 48,192 | 8,820,373 | 508,790 | 384 | 145 |
| 256 | 16 | 81,716,542 | 371,995 | 2,208,521,450 | 1,449,056 | 49,161 | 16,413 |
| 256 | 64 | 27,243,286 | 162,120 | 552,131,104 | 1,252,401 | 12,294 | 4,123 |
| 256 | 1,024 | 1,582,354 | 83,751 | 34,514,591 | 1,182,585 | 768 | 276 |

### Assembler

| String KiB | Fragment B | Baseline ns/op | Revised ns/op | Baseline B/op | Revised B/op | Baseline allocs/op | Revised allocs/op |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 64 | 16 | 9,138,869 | 348,349 | 144,812,761 | 567,990 | 20,505 | 12,327 |
| 64 | 64 | 2,973,143 | 150,941 | 36,317,410 | 424,743 | 5,143 | 3,109 |
| 64 | 1,024 | 269,457 | 66,959 | 2,391,793 | 367,947 | 338 | 222 |
| 128 | 16 | 28,367,266 | 673,903 | 564,636,028 | 1,071,767 | 40,983 | 24,617 |
| 128 | 64 | 9,296,122 | 260,842 | 141,372,007 | 787,476 | 10,265 | 6,183 |
| 128 | 1,024 | 814,509 | 118,081 | 9,107,185 | 687,877 | 660 | 416 |
| 256 | 16 | 84,350,278 | 1,328,553 | 2,209,590,706 | 2,295,730 | 81,952 | 49,196 |
| 256 | 64 | 28,669,024 | 489,748 | 552,806,888 | 1,736,612 | 20,506 | 12,331 |
| 256 | 1,024 | 1,758,817 | 227,610 | 35,067,642 | 1,562,051 | 1,301 | 804 |

### SSE

| String KiB | Fragment B | Baseline ns/op | Revised ns/op | Baseline B/op | Revised B/op | Baseline allocs/op | Revised allocs/op |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 64 | 16 | 17,687,058 | 5,517,938 | 149,135,476 | 4,519,009 | 74,752 | 65,628 |
| 64 | 64 | 5,184,653 | 1,465,360 | 37,478,070 | 1,484,644 | 18,775 | 16,448 |
| 64 | 1,024 | 497,933 | 239,964 | 2,612,628 | 568,159 | 1,270 | 1,134 |
| 128 | 16 | 47,583,900 | 10,412,767 | 573,508,083 | 8,878,852 | 150,065 | 131,168 |
| 128 | 64 | 14,425,058 | 2,902,898 | 143,770,076 | 2,867,460 | 37,830 | 32,846 |
| 128 | 1,024 | 1,262,933 | 479,606 | 9,457,207 | 1,046,462 | 2,533 | 2,230 |
| 256 | 16 | 124,103,938 | 20,215,438 | 2,227,888,216 | 17,814,022 | 301,482 | 262,256 |
| 256 | 64 | 36,022,375 | 5,588,196 | 557,689,220 | 5,799,375 | 75,932 | 65,626 |
| 256 | 1,024 | 2,998,381 | 921,283 | 35,709,302 | 2,260,092 | 5,047 | 4,415 |

### Small complete calls (no partial arguments)

The initial 200 ms mixed-suite samples showed an SSE median increase (5,032 to
7,774 ns/op), despite an unchanged complete-call path. To distinguish noise from
regression, a separate five-pair run measured only small calls at 1 s per sample,
with no concurrent test/build jobs. Those raw samples are preserved in
[small-baseline.txt](benchmarks/gemini-1782/small-baseline.txt) and
[small-revised.txt](benchmarks/gemini-1782/small-revised.txt).

| Path | Baseline ns/op | Revised ns/op | Baseline B/op | Revised B/op | Baseline allocs/op | Revised allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Assembler | 51.06 | 51.78 | 216 | 216 | 3 | 3 |
| SSE | 6,920.00 | 6,894.00 | 66,979 | 66,979 | 18 | 18 |

## Acceptance results

- At 256 KiB / 64-byte fragments, helper allocated bytes decreased **99.77%**
  (552,131,104 to 1,252,401 B/op); median runtime decreased **99.40%**
  (27,243,286 to 162,120 ns/op). Both exceed the requested thresholds.
- Maximum revised B/op ratio per doubling, across every fixed fragment size:
  Helper: **2.324x**;
  Assembler: **2.271x**;
  SSE: **2.160x**;
  all below 2.5x.
- At 256 KiB / 64-byte fragments, assembler runtime decreased 98.29% and
  allocated bytes 99.69%; SSE runtime decreased 84.49% and allocated bytes
  98.96%. Savings survive final serialization and stream decoding.
- Isolated small-call medians: assembler +1.41%, SSE -0.38%, both below the
  10% regression threshold. Allocated bytes and counts are unchanged.

## Reproduction

From the repository root, compile the same benchmark with each implementation:

```sh
git show c8ad70d173a93f775e0e3422461f3d7262187182:pkg/gemini_client/partial_args.go > /tmp/gemini-1782-baseline.go
python3 - <<'PYOVERLAY'
import json, os
with open('/tmp/gemini-1782-overlay.json', 'w') as f:
    json.dump({'Replace': {
        os.path.abspath('pkg/gemini_client/partial_args.go'):
        '/tmp/gemini-1782-baseline.go'
    }}, f)
PYOVERLAY
go test -overlay /tmp/gemini-1782-overlay.json -c -o /tmp/gemini-1782-baseline.test ./pkg/gemini_client
go test -c -o /tmp/gemini-1782-revised.test ./pkg/gemini_client
for sample in 1 2 3; do
    /tmp/gemini-1782-baseline.test -test.run '^$' -test.bench 'BenchmarkGemini(Arguments|CompleteArguments)$' -test.benchmem -test.benchtime=200ms -test.count=1
    /tmp/gemini-1782-revised.test -test.run '^$' -test.bench 'BenchmarkGemini(Arguments|CompleteArguments)$' -test.benchmem -test.benchtime=200ms -test.count=1
done
for sample in 1 2 3 4 5; do
    /tmp/gemini-1782-baseline.test -test.run '^$' -test.bench '^BenchmarkGeminiCompleteArguments$' -test.benchmem -test.benchtime=1s -test.count=1
    /tmp/gemini-1782-revised.test -test.run '^$' -test.bench '^BenchmarkGeminiCompleteArguments$' -test.benchmem -test.benchtime=1s -test.count=1
done
```

## Correctness validation

- `go test ./pkg/gemini_client`
- `go test -race ./pkg/gemini_client`
- `go build ./pkg/gemini_client`
- `go vet ./pkg/gemini_client`
- `go test -overlay /tmp/gemini-1782-overlay.json ./pkg/gemini_client -run 'TestArgumentAssembly|TestIncompleteArgumentsNeverExecute'`

Coverage includes empty/Unicode/escaped pieces, interleaved paths and call IDs,
nested objects and arrays, noncontinued replacement, complete Args replacement,
segment continuation tokens, incomplete terminal strings, invalid type
continuations, cancellation, retained thought signatures, and preventing
incomplete calls from executing. Review of the final diff confirms the follow-up
only adds tests and benchmark evidence to the existing production fix.
