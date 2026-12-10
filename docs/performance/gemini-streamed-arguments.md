# Gemini streamed argument assembly — issue #1782

Measured on Apple M5 Pro (18 cores), darwin/arm64, Go 1.27.4. Baseline:
`89759723234172cfb8e3e8f9cb88486e79b8b8c2`, using its unchanged
`pkg/gemini_client/partial_args.go` with the benchmarks added here. Both versions
ran on the same machine and Go version, sequentially, with five samples per
benchmark and `-benchtime=200ms`. Tables report medians, not best samples.
Synthetic ASCII fragments are prepared outside the timed loop; output checks
also run outside the timed loop and compare the entire assembled content.

The helper measures `setArgument` with a fresh map and a pre-parsed path,
retaining the resulting tree. It excludes serialization and final string
materialization in both versions. The assembler measures `callAssembler.add`
including path parsing, completion, materialization, and JSON encoding. SSE
measures `parseStreamInto` with a fresh assembler and result, including decoding
one function-call part per SSE record and a terminal STOP record. These synthetic
measurements do not include network or tool execution time.

## Results

Each cell is **ns/op / B/op / allocs/op**. Size is final argument string length;
fragment is the length of each string piece.

### Helper

| Size | Fragment | Baseline | Revised |
| --- | --- | ---: | ---: |
| 64 KiB | 16 B | 9,853,822 / 144,530,368 / 12,294 | 129,802 / 351,329 / 4,120 |
| 64 KiB | 64 B | 2,901,713 / 36,133,107 / 3,075 | 71,058 / 302,130 / 1,046 |
| 64 KiB | 1024 B | 133,153 / 2,264,648 / 192 | 32,328 / 278,387 / 79 |
| 128 KiB | 16 B | 23,102,907 / 564,091,603 / 24,580 | 205,319 / 646,240 / 8,218 |
| 128 KiB | 64 B | 6,777,961 / 141,023,518 / 6,147 | 103,622 / 547,890 / 2,072 |
| 128 KiB | 1024 B | 438,548 / 8,820,320 / 384 | 103,196 / 508,804 / 145 |
| 256 KiB | 16 B | 100,199,646 / 2,208,521,973 / 49,165 | 410,804 / 1,449,057 / 16,413 |
| 256 KiB | 64 B | 28,616,724 / 552,130,978 / 12,292 | 168,769 / 1,252,401 / 4,123 |
| 256 KiB | 1024 B | 2,050,761 / 34,514,584 / 768 | 70,362 / 1,182,579 / 276 |

### Assembler

| Size | Fragment | Baseline | Revised |
| --- | --- | ---: | ---: |
| 64 KiB | 16 B | 9,050,773 / 144,812,684 / 20,504 | 417,888 / 568,191 / 12,327 |
| 64 KiB | 64 B | 3,020,278 / 36,317,399 / 5,143 | 181,637 / 425,509 / 3,109 |
| 64 KiB | 1024 B | 201,731 / 2,387,122 / 337 | 66,747 / 367,410 / 222 |
| 128 KiB | 16 B | 24,617,912 / 564,636,111 / 40,983 | 703,298 / 1,070,866 / 24,617 |
| 128 KiB | 64 B | 7,101,843 / 141,371,589 / 10,263 | 290,023 / 790,444 / 6,183 |
| 128 KiB | 1024 B | 561,842 / 9,100,130 / 660 | 126,705 / 684,423 / 416 |
| 256 KiB | 16 B | 114,428,396 / 2,209,590,576 / 81,951 | 1,394,985 / 2,299,309 / 49,196 |
| 256 KiB | 64 B | 29,678,768 / 552,806,682 / 20,504 | 510,456 / 1,744,029 / 12,331 |
| 256 KiB | 1024 B | 2,163,289 / 35,067,691 / 1,301 | 221,801 / 1,564,707 / 804 |

### SSE

| Size | Fragment | Baseline | Revised |
| --- | --- | ---: | ---: |
| 64 KiB | 16 B | 18,470,844 / 149,121,790 / 74,699 | 6,380,154 / 4,517,198 / 65,626 |
| 64 KiB | 64 B | 4,976,556 / 37,456,346 / 18,722 | 1,680,470 / 1,481,556 / 16,445 |
| 64 KiB | 1024 B | 480,569 / 2,611,059 / 1,267 | 241,699 / 566,546 / 1,133 |
| 128 KiB | 16 B | 46,798,608 / 573,407,752 / 149,830 | 11,484,143 / 8,881,435 / 131,174 |
| 128 KiB | 64 B | 13,009,237 / 143,680,815 / 37,619 | 3,281,721 / 2,865,376 / 32,847 |
| 128 KiB | 1024 B | 1,179,556 / 9,451,293 / 2,519 | 529,721 / 1,044,653 / 2,229 |
| 256 KiB | 16 B | 192,124,542 / 2,227,755,320 / 301,130 | 21,702,362 / 17,812,849 / 262,252 |
| 256 KiB | 64 B | 46,657,200 / 557,646,664 / 75,839 | 5,877,488 / 5,811,339 / 65,626 |
| 256 KiB | 1024 B | 3,809,003 / 35,706,203 / 5,039 | 949,282 / 2,254,346 / 4,417 |

### Small complete call (no partial arguments)

| Version | ns/op | B/op | allocs/op |
| --- | ---: | ---: | ---: |
| Baseline | 63.04 | 216 | 3 |
| Revised | 52.69 | 216 | 3 |

The 256 KiB / 64 B helper workload reduces allocated bytes by **99.77%**
and median runtime by **99.41%**, exceeding the 90% and 50% targets.
For every fixed fragment size, doubling the final length grows revised B/op by
at most **2.325×** across all three layers (below 2.5×). The small complete-call
median has no regression; its allocation count and bytes are unchanged. Timing
variation at this scale means the apparent speedup should not be interpreted as
an intentional fast-path improvement: that path is unchanged.

The same 256 KiB / 64 B workload through the assembler falls from 29.68 ms /
552.81 MB to 0.51 ms / 1.74 MB, and through SSE from 46.66 ms / 557.65 MB to
5.88 ms / 5.81 MB. The savings survive final encoding and stream decoding.

## Reproduction

Run from the repository root. The Go overlay substitutes only the original
production helper; tests and benchmark fixtures remain identical. Use an absolute
path in the overlay. For example:

```sh
git show 89759723234172cfb8e3e8f9cb88486e79b8b8c2:pkg/gemini_client/partial_args.go > /tmp/gemini-1782-original.go
python3 - <<'PYTHON'
import json, os
with open('/tmp/gemini-1782-overlay.json', 'w') as f:
    json.dump({'Replace': {
        os.path.abspath('pkg/gemini_client/partial_args.go'):
            '/tmp/gemini-1782-original.go'
    }}, f)
PYTHON
go test -overlay /tmp/gemini-1782-overlay.json ./pkg/gemini_client -run '^$' -bench BenchmarkArgument -benchmem -benchtime=200ms -count=5
go test ./pkg/gemini_client -run '^$' -bench BenchmarkArgument -benchmem -benchtime=200ms -count=5
```

## Correctness and lifetime

Appendable strings live only in the pending call's argument tree. Continuations
append through a pointer without converting the prefix. A noncontinued update or
complete Args replacement drops the replaced tree or value. Completion recursively
materializes ordinary strings and serializes them, then removes the pending call.
No builder enters response parts. Abandoned trees become unreachable when the
turn-local assembler exits, including cancellation and continuation-limit errors;
response-segment boundaries retain the assembler for valid continuation tokens.

Validation completed:

- `go test ./pkg/gemini_client -count=1`
- `go test ./pkg/gemini_client -race -count=1`
- `go build ./pkg/gemini_client`
- New argument assembly and incomplete-call execution tests also passed against
  the baseline via the overlay, confirming equivalent decoded arguments and
  preserved failure behavior.
- All 27 layered benchmark fixtures validate their final content outside timing.

The package suite includes existing continuation, response stream, signature,
retry, and tool-loop tests. Added cases cover empty and Unicode pieces, nested
objects/arrays, multiple paths and interleaved IDs, replacement (including an
alias selector and ancestor replacement), complete Args tree replacement,
invalid type continuation, incomplete terminal strings, cancellation with a live
buffer, and nonexecution of unfinished calls.
