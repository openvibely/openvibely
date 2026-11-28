# Managed-memory version hashing benchmark (#1676)

Measured on Apple M5 Pro, darwin/arm64, Go 1.27.4, on the same local APFS temporary filesystem. Baseline production source: `1a8a435e14b5f0847d500c3494452bb13e396f80`. Both implementations use the new benchmark fixtures, created outside the timer under temporary `.openvibely/memories` directories. The wrapper benchmark asserts that the fixture enters the managed-memory path, warms the session, and runs `Do(ctx, path, false, noOp)`.

```sh
go test ./internal/memory -run '^$' -bench 'BenchmarkFile(Version|SessionDo)$' -benchmem -count=5
```

The repeated baseline was compiled with `go test -c` using the baseline production file and the same tests, then executed with equivalent `-test.run`, `-test.bench`, `-test.benchmem`, and `-test.count=5` flags. The final source was restored before executing that binary. Baseline and final measurements ran sequentially. Other work on this shared host was not controlled.

## Final paired measurements

Medians of five samples; each metric is independently summarized.

| Benchmark | Before ns/op | After ns/op | Time change | Before B/op | After B/op | Before allocs/op | After allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| FileVersion/1MiB | 803,246 | 759,362 | -5.5% | 1,057,237 | 65,916 | 5 | 6 |
| FileVersion/8MiB | 4,453,212 | 5,925,446 | +33.1% | 8,397,304 | 65,912 | 5 | 6 |
| FileVersion/32MiB | 15,653,131 | 15,184,002 | -3.0% | 33,563,102 | 65,912 | 5 | 6 |
| FileSessionDo/1MiB | 1,312,996 | 1,032,516 | -21.4% | 2,119,001 | 136,401 | 60 | 62 |
| FileSessionDo/8MiB | 8,782,062 | 10,240,873 | +16.6% | 16,799,148 | 136,402 | 60 | 62 |
| FileSessionDo/32MiB | 43,176,707 | 30,315,240 | -29.8% | 67,131,013 | 136,400 | 62 | 62 |

The 32 MiB wrapper allocation falls by 99.797%, to 136,400 B/op (below 256 KiB). Allocation is approximately flat across all sizes. Both complete-file checks remain, so work still grows with file size. Two 64 KiB buffers are allocated sequentially per wrapper call; no pool or shared mutable hashing state is introduced.

## Timing investigation

The initial 32 KiB implementation had a 32 MiB wrapper median of 35,315,929 ns/op versus the initial baseline's 29,416,197 ns/op (+20.0%). A 64 KiB buffer was selected to halve read calls while keeping the wrapper below the allocation target. A first 64 KiB run encountered heavy concurrent compilation/testing; process inspection confirmed other Go compiler/test processes and application activity. The optional full service test run was stopped to remove this task's extra load before repeating the measurements.

The final pair still has >10% regressions at 8 MiB (both standalone and wrapper). These cannot be cleanly attributed to the code on this shared host: the initial 32 KiB run's 8 MiB version median was 3,437,345 ns/op and its wrapper median was 6,839,838 ns/op, while the first 64 KiB run rose to 7,780,117 and 14,857,155 ns/op respectively. The baseline itself changed substantially between runs. The final 32 MiB wrapper is faster than its paired baseline, but these measurements do not establish a general latency improvement or rule out a timing regression. Allocation results are stable; a quiet-host timing comparison would provide stronger latency evidence.

## Validation and audit

- Memory package tests and full memory race suite passed.
- Scoped-file, file-session, and maintenance concurrency tests passed under the race detector.
- `go build ./internal/memory ./internal/service` passed.
- Regression tests also run against the baseline version implementation to check compatibility.
- Separate code audit checked full-byte hashing, missing versus empty state, open/read error propagation, deferred close, local buffer ownership, both version checks, and unchanged lock boundaries. `io.Reader` wrapping prevents `os.File.WriteTo` from bypassing the explicit buffer.
- The optional full service suite was interrupted for measurement isolation; no full-service-suite pass is claimed.

## Initial baseline and buffer comparisons

Medians shown as ns/op / B/op / allocs/op.

| Benchmark | Initial baseline | 32 KiB | First 64 KiB |
| --- | ---: | ---: | ---: |
| FileVersion/1MiB | 536,657 / 1,057,214 / 5 | 462,344 / 33,144 / 6 | 680,678 / 65,915 / 6 |
| FileVersion/8MiB | 3,317,285 / 8,397,246 / 5 | 3,437,345 / 33,144 / 6 | 7,780,117 / 65,912 / 6 |
| FileVersion/32MiB | 13,678,592 / 33,563,076 / 5 | 14,285,041 / 33,144 / 6 | 32,039,739 / 65,912 / 6 |
| FileSessionDo/1MiB | 1,084,010 / 2,119,001 / 60 | 788,619 / 70,864 / 62 | 2,698,835 / 136,409 / 62 |
| FileSessionDo/8MiB | 8,260,404 / 16,799,134 / 60 | 6,839,838 / 70,864 / 62 | 14,857,155 / 136,401 / 62 |
| FileSessionDo/32MiB | 29,416,197 / 67,130,745 / 60 | 35,315,929 / 70,864 / 62 | 32,678,249 / 136,400 / 62 |

## Repeated baseline raw samples

```text
goos: darwin
goarch: arm64
pkg: github.com/openvibely/openvibely/internal/memory
cpu: Apple M5 Pro
BenchmarkFileVersion/1MiB-18 	    1921	    681429 ns/op	 1057233 B/op	       5 allocs/op
BenchmarkFileVersion/1MiB-18 	    1522	    953513 ns/op	 1057260 B/op	       5 allocs/op
BenchmarkFileVersion/1MiB-18 	    1756	    633453 ns/op	 1057221 B/op	       5 allocs/op
BenchmarkFileVersion/1MiB-18 	    1669	    803246 ns/op	 1057237 B/op	       5 allocs/op
BenchmarkFileVersion/1MiB-18 	    1544	   1024925 ns/op	 1057245 B/op	       5 allocs/op
BenchmarkFileVersion/8MiB-18 	     253	   4453212 ns/op	 8397312 B/op	       5 allocs/op
BenchmarkFileVersion/8MiB-18 	     280	   3817890 ns/op	 8397260 B/op	       5 allocs/op
BenchmarkFileVersion/8MiB-18 	     243	   6504571 ns/op	 8397304 B/op	       5 allocs/op
BenchmarkFileVersion/8MiB-18 	     238	   5412925 ns/op	 8397360 B/op	       6 allocs/op
BenchmarkFileVersion/8MiB-18 	     244	   4102967 ns/op	 8397292 B/op	       5 allocs/op
BenchmarkFileVersion/32MiB-18         	      76	  14983885 ns/op	33563086 B/op	       5 allocs/op
BenchmarkFileVersion/32MiB-18         	      72	  21477970 ns/op	33563227 B/op	       6 allocs/op
BenchmarkFileVersion/32MiB-18         	      62	  19088802 ns/op	33563179 B/op	       6 allocs/op
BenchmarkFileVersion/32MiB-18         	      68	  15653131 ns/op	33563098 B/op	       5 allocs/op
BenchmarkFileVersion/32MiB-18         	      79	  14612693 ns/op	33563102 B/op	       5 allocs/op
BenchmarkFileSessionDo/1MiB-18        	     937	   1271007 ns/op	 2119019 B/op	      60 allocs/op
BenchmarkFileSessionDo/1MiB-18        	     966	   1312996 ns/op	 2118993 B/op	      60 allocs/op
BenchmarkFileSessionDo/1MiB-18        	     961	   1255585 ns/op	 2119001 B/op	      60 allocs/op
BenchmarkFileSessionDo/1MiB-18        	     864	   1627927 ns/op	 2119001 B/op	      60 allocs/op
BenchmarkFileSessionDo/1MiB-18        	     729	   1415901 ns/op	 2119012 B/op	      60 allocs/op
BenchmarkFileSessionDo/8MiB-18        	     147	  10547640 ns/op	16799236 B/op	      61 allocs/op
BenchmarkFileSessionDo/8MiB-18        	     100	  10323930 ns/op	16799148 B/op	      60 allocs/op
BenchmarkFileSessionDo/8MiB-18        	     151	   7984805 ns/op	16799082 B/op	      60 allocs/op
BenchmarkFileSessionDo/8MiB-18        	     159	   8555693 ns/op	16799146 B/op	      60 allocs/op
BenchmarkFileSessionDo/8MiB-18        	     159	   8782062 ns/op	16799157 B/op	      61 allocs/op
BenchmarkFileSessionDo/32MiB-18       	      34	  49049053 ns/op	67131013 B/op	      62 allocs/op
BenchmarkFileSessionDo/32MiB-18       	      30	  43176707 ns/op	67131036 B/op	      62 allocs/op
BenchmarkFileSessionDo/32MiB-18       	      34	  46483355 ns/op	67131096 B/op	      63 allocs/op
BenchmarkFileSessionDo/32MiB-18       	      34	  32966839 ns/op	67130806 B/op	      60 allocs/op
BenchmarkFileSessionDo/32MiB-18       	      39	  30009842 ns/op	67130712 B/op	      60 allocs/op
PASS
```

## Final 64 KiB raw samples

```text
goos: darwin
goarch: arm64
pkg: github.com/openvibely/openvibely/internal/memory
cpu: Apple M5 Pro
BenchmarkFileVersion/1MiB-18 	    1504	    998380 ns/op	   65920 B/op	       6 allocs/op
BenchmarkFileVersion/1MiB-18 	    1236	   1079110 ns/op	   65916 B/op	       6 allocs/op
BenchmarkFileVersion/1MiB-18 	    2185	    757786 ns/op	   65916 B/op	       6 allocs/op
BenchmarkFileVersion/1MiB-18 	    1507	    759362 ns/op	   65915 B/op	       6 allocs/op
BenchmarkFileVersion/1MiB-18 	    1864	    725280 ns/op	   65916 B/op	       6 allocs/op
BenchmarkFileVersion/8MiB-18 	     177	   8673979 ns/op	   65913 B/op	       6 allocs/op
BenchmarkFileVersion/8MiB-18 	     278	   5925446 ns/op	   65912 B/op	       6 allocs/op
BenchmarkFileVersion/8MiB-18 	     272	   4051144 ns/op	   65912 B/op	       6 allocs/op
BenchmarkFileVersion/8MiB-18 	     292	   7079946 ns/op	   65913 B/op	       6 allocs/op
BenchmarkFileVersion/8MiB-18 	     303	   3824407 ns/op	   65912 B/op	       6 allocs/op
BenchmarkFileVersion/32MiB-18         	      69	  15184002 ns/op	   65912 B/op	       6 allocs/op
BenchmarkFileVersion/32MiB-18         	      81	  14872853 ns/op	   65912 B/op	       6 allocs/op
BenchmarkFileVersion/32MiB-18         	      73	  14717326 ns/op	   65912 B/op	       6 allocs/op
BenchmarkFileVersion/32MiB-18         	      82	  15188554 ns/op	   65912 B/op	       6 allocs/op
BenchmarkFileVersion/32MiB-18         	      66	  15552041 ns/op	   65912 B/op	       6 allocs/op
BenchmarkFileSessionDo/1MiB-18        	    1131	   1021424 ns/op	  136384 B/op	      62 allocs/op
BenchmarkFileSessionDo/1MiB-18        	    1160	   1115895 ns/op	  136401 B/op	      62 allocs/op
BenchmarkFileSessionDo/1MiB-18        	    1176	   1032516 ns/op	  136400 B/op	      62 allocs/op
BenchmarkFileSessionDo/1MiB-18        	    1188	   1032276 ns/op	  136403 B/op	      62 allocs/op
BenchmarkFileSessionDo/1MiB-18        	    1036	   1132762 ns/op	  136401 B/op	      62 allocs/op
BenchmarkFileSessionDo/8MiB-18        	     100	  11008010 ns/op	  136400 B/op	      62 allocs/op
BenchmarkFileSessionDo/8MiB-18        	     132	  13589537 ns/op	  136402 B/op	      62 allocs/op
BenchmarkFileSessionDo/8MiB-18        	     156	   8040687 ns/op	  136402 B/op	      62 allocs/op
BenchmarkFileSessionDo/8MiB-18        	     158	   8434090 ns/op	  136405 B/op	      62 allocs/op
BenchmarkFileSessionDo/8MiB-18        	     153	  10240873 ns/op	  136403 B/op	      62 allocs/op
BenchmarkFileSessionDo/32MiB-18       	      38	  32261794 ns/op	  136400 B/op	      62 allocs/op
BenchmarkFileSessionDo/32MiB-18       	      37	  30315240 ns/op	  136400 B/op	      62 allocs/op
BenchmarkFileSessionDo/32MiB-18       	      40	  30408108 ns/op	  136400 B/op	      62 allocs/op
BenchmarkFileSessionDo/32MiB-18       	      42	  29908177 ns/op	  136400 B/op	      62 allocs/op
BenchmarkFileSessionDo/32MiB-18       	      39	  30257166 ns/op	  136400 B/op	      62 allocs/op
PASS
ok  	github.com/openvibely/openvibely/internal/memory	54.740s
```
