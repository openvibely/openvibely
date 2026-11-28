# X reply truncation benchmark evidence (#1656)

Measured on Apple M5 Pro, darwin/arm64, Go 1.27.4. Baseline commit:
`1a8a435e14b5f0847d500c3494452bb13e396f80`, with the new benchmark harness.
Both implementations ran sequentially on the same machine with the same toolchain:

```sh
go test ./internal/service -run '^$' -bench BenchmarkTruncateXPost -benchmem -count=5 -cpuprofile /tmp/x-before.cpu
go test ./internal/service -run '^$' -bench BenchmarkTruncateXPost -benchmem -count=5 -cpuprofile /tmp/x-after.cpu
go tool pprof -top /tmp/x-before.cpu
go tool pprof -top /tmp/x-after.cpu
```

Each URL fixture contains eleven copies of `https://example.com/` padded with
`a` to the stated total length, separated by spaces, followed by a space and
100 `x` characters. Tests assert all eleven URLs are recognized, the input
exceeds 280 weighted characters, and output equals the preserved pre-change
implementation. Controls cover ASCII, emoji, CJK, decomposed text, a short
reply, and decomposed text within the limit. These measure formatting CPU work
and allocations, not provider/network latency.

## Medians of five runs

| Fixture | Before ns/op | After ns/op | Before B/op | After B/op | Before allocs/op | After allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| URLs_256 | 15,823,479 | 2,691,758 | 1,372,648 | 51,101 | 7,415 | 260 |
| URLs_1024 | 101,394,212 | 11,298,040 | 5,151,873 | 184,494 | 7,794 | 271 |
| URLs_2048 | 290,168,708 | 26,404,949 | 10,483,249 | 400,403 | 8,291 | 309 |
| URLs_4096 | 686,884,000 | 48,146,228 | 22,117,264 | 780,708 | 9,397 | 348 |
| ASCII | 27,505,146 | 653,941 | 74,480 | 652 | 282 | 1 |
| emoji | 55,010,652 | 766,971 | 1,849,436 | 67,143 | 21,863 | 1,367 |
| CJK | 7,101,350 | 643,170 | 43,727 | 997 | 142 | 1 |
| decomposed | 79,558,780 | 935,477 | 1,050,382 | 193,216 | 1,969 | 842 |
| short | 16,382 | 12,026 | 19 | 6 | 0 | 0 |
| within_limit | 70,160 | 115,555 | 1,378 | 1,379 | 3 | 3 |

The 4096-character fixture improves median time by 93.0% and reduces allocated
bytes by 96.5%. The ordinary short ASCII control improves by 26.6%. Shared-host
timing varies substantially; the within-limit Unicode control was slower in
this matrix, so the paired comparison below checks whether that repeats.

## Implementation and profile observations

The full text is normalized once. A forward traversal normalizes each new
original grapheme once more, accumulating its normalized byte length to map
boundaries without changing the returned bytes. Total normalization input is
at most twice the input bytes, including decomposed Unicode URLs. Accepted
entities are traversed atomically; recognized URL ranges are reused and their
weights accumulated. Ordinary graphemes add only their own weights.

Rejected URLs can become accepted when shortened, and neighboring domain labels
can affect recognition. Gaps containing an ASCII dot therefore retain a
context-sensitive prefix check on already-normalized text. This fallback can
still repeat URL recognition; it never normalizes growing prefixes and is not
used while traversing accepted long URL entities. The existing weighted rules,
URL/IDNA validation, emoji recognition, ellipsis weight, and whitespace trimming
are unchanged.

Across the full benchmark matrix, cumulative `norm.Form.String` CPU samples
fall from 17.78% (11.21 s) to 2.09% (1.13 s). `norm.(*input).skipASCII` falls
from 13.64% flat samples to below the default top-report threshold. URL
recognition accounts for 11.00% cumulative samples afterward; regexp matching
remains the main CPU cost. These profiles cover different iteration counts
and are attribution evidence, not per-operation timing comparisons.

## Short-reply comparison

Both the preserved reference and optimized implementations run in one process:

```sh
go test ./internal/service -run '^$' -bench BenchmarkXShortReplyComparison -benchmem -benchtime=2s -count=5
```

| Control | Reference median ns/op | Optimized median ns/op | Reference median allocs/op | Optimized median allocs/op |
| --- | ---: | ---: | ---: | ---: |
| Short ASCII | 15,693 | 13,478 | 0 | 0 |
| Within-limit decomposed Unicode | 96,252 | 77,210 | 3 | 3 |

The apparent Unicode timing regression in the separate matrix runs did not
repeat. Both controls improved in this comparison (14.1% and 19.8% respectively).
Small B/op fluctuations reflect runtime/regexp pool variation; allocation counts
for these unchanged fast paths remain identical.

```text
goos: darwin
goarch: arm64
pkg: github.com/openvibely/openvibely/internal/service
cpu: Apple M5 Pro
BenchmarkXShortReplyComparison/ASCII/reference-18         	  183072	     15248 ns/op	      10 B/op	       0 allocs/op
BenchmarkXShortReplyComparison/ASCII/reference-18         	  199437	     14471 ns/op	       3 B/op	       0 allocs/op
BenchmarkXShortReplyComparison/ASCII/reference-18         	  151375	     15693 ns/op	       8 B/op	       0 allocs/op
BenchmarkXShortReplyComparison/ASCII/reference-18         	  193774	     39075 ns/op	       7 B/op	       0 allocs/op
BenchmarkXShortReplyComparison/ASCII/reference-18         	  207500	     17709 ns/op	       9 B/op	       0 allocs/op
BenchmarkXShortReplyComparison/ASCII/optimized-18         	  195070	     15715 ns/op	       7 B/op	       0 allocs/op
BenchmarkXShortReplyComparison/ASCII/optimized-18         	  183717	     17342 ns/op	       7 B/op	       0 allocs/op
BenchmarkXShortReplyComparison/ASCII/optimized-18         	  166099	     12901 ns/op	       8 B/op	       0 allocs/op
BenchmarkXShortReplyComparison/ASCII/optimized-18         	  201298	     12681 ns/op	      10 B/op	       0 allocs/op
BenchmarkXShortReplyComparison/ASCII/optimized-18         	  193767	     13478 ns/op	      10 B/op	       0 allocs/op
BenchmarkXShortReplyComparison/Unicode/reference-18       	   32068	     79724 ns/op	    1407 B/op	       3 allocs/op
BenchmarkXShortReplyComparison/Unicode/reference-18       	   21757	     96252 ns/op	    1425 B/op	       3 allocs/op
BenchmarkXShortReplyComparison/Unicode/reference-18       	   29474	    153766 ns/op	    1477 B/op	       3 allocs/op
BenchmarkXShortReplyComparison/Unicode/reference-18       	   16172	    126070 ns/op	    1368 B/op	       3 allocs/op
BenchmarkXShortReplyComparison/Unicode/reference-18       	   27285	     83903 ns/op	    1336 B/op	       3 allocs/op
BenchmarkXShortReplyComparison/Unicode/optimized-18       	   26103	     81908 ns/op	    1369 B/op	       3 allocs/op
BenchmarkXShortReplyComparison/Unicode/optimized-18       	   28202	     77210 ns/op	    1374 B/op	       3 allocs/op
BenchmarkXShortReplyComparison/Unicode/optimized-18       	   33612	     77124 ns/op	    1558 B/op	       3 allocs/op
BenchmarkXShortReplyComparison/Unicode/optimized-18       	   30306	     71225 ns/op	    1446 B/op	       3 allocs/op
BenchmarkXShortReplyComparison/Unicode/optimized-18       	   32738	     80651 ns/op	    1420 B/op	       3 allocs/op
PASS
ok  	github.com/openvibely/openvibely/internal/service	81.056s
```

## Correctness coverage

The preserved pre-change truncator is the test oracle. The regression corpus
covers the URL fixture matrix, exact limits, long URL plus prose, an entity
that cannot fit, IDNA at/over the provider limit, oversized URL prefixes,
decomposed text before/inside URLs, combining-mark runs, Hangul, emoji and
variation selectors, t.co, adjacent Unicode domain labels, trimming, empty
input, and unchanged short replies. A further mixed-boundary corpus compares
URL/domain/emoji combinations at several remaining budgets. The fake provider
receives exactly one byte-for-byte expected reply and its weighted length is
checked against 280.

The final diff audit checked normalization boundaries, context-sensitive URL
fallbacks, and provider handoff. URL recognition, IDNA limits, character weights,
and the send path remain unchanged; the existing #953 weighted-limit behavior
is retained.

Validation passed:

```sh
go test ./internal/service -run 'Test(X|TruncateX)'
go test ./internal/service -run TestTruncateXPostMixedBoundaryCorpus -count=1
go test ./internal/service -count=1
go build -o /tmp/x-truncation-server ./cmd/server
git diff --check
```

## Raw matrix measurements

### Before

```text
goos: darwin
goarch: arm64
pkg: github.com/openvibely/openvibely/internal/service
cpu: Apple M5 Pro
BenchmarkTruncateXPost/URLs_4096-18         	       1	1089256083 ns/op	22460704 B/op	    9548 allocs/op
BenchmarkTruncateXPost/URLs_4096-18         	       2	1159646584 ns/op	21459684 B/op	    9098 allocs/op
BenchmarkTruncateXPost/URLs_4096-18         	       2	 618327312 ns/op	22117264 B/op	    9397 allocs/op
BenchmarkTruncateXPost/URLs_4096-18         	       2	 568905562 ns/op	22449640 B/op	    9591 allocs/op
BenchmarkTruncateXPost/URLs_4096-18         	       2	 686884000 ns/op	20333980 B/op	    8613 allocs/op
BenchmarkTruncateXPost/CJK-18               	     175	   9947425 ns/op	   43727 B/op	     142 allocs/op
BenchmarkTruncateXPost/CJK-18               	     160	   7101350 ns/op	   40953 B/op	     142 allocs/op
BenchmarkTruncateXPost/CJK-18               	     183	   6397436 ns/op	   40073 B/op	     142 allocs/op
BenchmarkTruncateXPost/CJK-18               	     188	  10252728 ns/op	   53616 B/op	     143 allocs/op
BenchmarkTruncateXPost/CJK-18               	     152	   6885928 ns/op	   45502 B/op	     142 allocs/op
BenchmarkTruncateXPost/within_limit-18      	   17838	     70160 ns/op	    1415 B/op	       3 allocs/op
BenchmarkTruncateXPost/within_limit-18      	   17488	     67749 ns/op	    1378 B/op	       3 allocs/op
BenchmarkTruncateXPost/within_limit-18      	   17218	     70567 ns/op	    1349 B/op	       3 allocs/op
BenchmarkTruncateXPost/within_limit-18      	   17492	     68192 ns/op	    1427 B/op	       3 allocs/op
BenchmarkTruncateXPost/within_limit-18      	   16790	    104420 ns/op	    1312 B/op	       3 allocs/op
BenchmarkTruncateXPost/URLs_256-18          	      76	  16893305 ns/op	 1362284 B/op	    7412 allocs/op
BenchmarkTruncateXPost/URLs_256-18          	      76	  15551039 ns/op	 1324295 B/op	    7384 allocs/op
BenchmarkTruncateXPost/URLs_256-18          	      78	  15583592 ns/op	 1385124 B/op	    7423 allocs/op
BenchmarkTruncateXPost/URLs_256-18          	      79	  16386462 ns/op	 1393128 B/op	    7425 allocs/op
BenchmarkTruncateXPost/URLs_256-18          	      70	  15823479 ns/op	 1372648 B/op	    7415 allocs/op
BenchmarkTruncateXPost/URLs_2048-18         	       6	 198045576 ns/op	10397324 B/op	    8231 allocs/op
BenchmarkTruncateXPost/URLs_2048-18         	       6	 313589875 ns/op	10483249 B/op	    8291 allocs/op
BenchmarkTruncateXPost/URLs_2048-18         	       4	 290168708 ns/op	10824984 B/op	    8438 allocs/op
BenchmarkTruncateXPost/URLs_2048-18         	       3	 564811528 ns/op	10745909 B/op	    8374 allocs/op
BenchmarkTruncateXPost/URLs_2048-18         	       4	 252362052 ns/op	10282742 B/op	    8158 allocs/op
BenchmarkTruncateXPost/short-18             	  102804	     14693 ns/op	      13 B/op	       0 allocs/op
BenchmarkTruncateXPost/short-18             	   79395	     16382 ns/op	       1 B/op	       0 allocs/op
BenchmarkTruncateXPost/short-18             	   47901	     48187 ns/op	      27 B/op	       0 allocs/op
BenchmarkTruncateXPost/short-18             	   74142	     23605 ns/op	      27 B/op	       0 allocs/op
BenchmarkTruncateXPost/short-18             	  104905	     12642 ns/op	      19 B/op	       0 allocs/op
BenchmarkTruncateXPost/ASCII-18             	      60	  24294280 ns/op	   53488 B/op	     281 allocs/op
BenchmarkTruncateXPost/ASCII-18             	      61	  22610906 ns/op	   53914 B/op	     281 allocs/op
BenchmarkTruncateXPost/ASCII-18             	      60	  27505146 ns/op	   76079 B/op	     282 allocs/op
BenchmarkTruncateXPost/ASCII-18             	      63	  27956705 ns/op	   74480 B/op	     282 allocs/op
BenchmarkTruncateXPost/ASCII-18             	      62	  54536663 ns/op	   96903 B/op	     283 allocs/op
BenchmarkTruncateXPost/emoji-18             	      43	  64738706 ns/op	 1893080 B/op	   21878 allocs/op
BenchmarkTruncateXPost/emoji-18             	      48	  41655659 ns/op	 1756173 B/op	   21855 allocs/op
BenchmarkTruncateXPost/emoji-18             	      55	  55010652 ns/op	 1849436 B/op	   21873 allocs/op
BenchmarkTruncateXPost/emoji-18             	      54	  43154644 ns/op	 1861907 B/op	   21863 allocs/op
BenchmarkTruncateXPost/emoji-18             	      40	  69321874 ns/op	 1797678 B/op	   21858 allocs/op
BenchmarkTruncateXPost/decomposed-18        	      36	  86052396 ns/op	 1020890 B/op	    1968 allocs/op
BenchmarkTruncateXPost/decomposed-18        	      25	  79558780 ns/op	 1085740 B/op	    1971 allocs/op
BenchmarkTruncateXPost/decomposed-18        	      25	  64088185 ns/op	 1083415 B/op	    1971 allocs/op
BenchmarkTruncateXPost/decomposed-18        	      34	 100324539 ns/op	 1050382 B/op	    1969 allocs/op
BenchmarkTruncateXPost/decomposed-18        	      38	  77184103 ns/op	 1015573 B/op	    1967 allocs/op
BenchmarkTruncateXPost/URLs_1024-18         	       8	 126579448 ns/op	 5506272 B/op	    7973 allocs/op
BenchmarkTruncateXPost/URLs_1024-18         	      10	 106263338 ns/op	 5372448 B/op	    7885 allocs/op
BenchmarkTruncateXPost/URLs_1024-18         	      10	 101394212 ns/op	 5151873 B/op	    7794 allocs/op
BenchmarkTruncateXPost/URLs_1024-18         	      13	  85163987 ns/op	 4979825 B/op	    7672 allocs/op
BenchmarkTruncateXPost/URLs_1024-18         	      13	  83142077 ns/op	 4997362 B/op	    7688 allocs/op
PASS
ok  	github.com/openvibely/openvibely/internal/service	102.830s
```

### After

```text
goos: darwin
goarch: arm64
pkg: github.com/openvibely/openvibely/internal/service
cpu: Apple M5 Pro
BenchmarkTruncateXPost/short-18         	  104744	     13087 ns/op	       6 B/op	       0 allocs/op
BenchmarkTruncateXPost/short-18         	   82510	     18496 ns/op	      16 B/op	       0 allocs/op
BenchmarkTruncateXPost/short-18         	   97990	     12026 ns/op	       0 B/op	       0 allocs/op
BenchmarkTruncateXPost/short-18         	   96528	     11242 ns/op	       7 B/op	       0 allocs/op
BenchmarkTruncateXPost/short-18         	  112664	     11331 ns/op	       6 B/op	       0 allocs/op
BenchmarkTruncateXPost/emoji-18         	    1615	    764703 ns/op	   67143 B/op	    1366 allocs/op
BenchmarkTruncateXPost/emoji-18         	    1522	    696286 ns/op	   65551 B/op	    1366 allocs/op
BenchmarkTruncateXPost/emoji-18         	    1837	    766971 ns/op	   65566 B/op	    1367 allocs/op
BenchmarkTruncateXPost/emoji-18         	    1113	   1841479 ns/op	   67247 B/op	    1367 allocs/op
BenchmarkTruncateXPost/emoji-18         	    1076	   1504443 ns/op	   67568 B/op	    1367 allocs/op
BenchmarkTruncateXPost/CJK-18           	    2484	    643170 ns/op	     997 B/op	       1 allocs/op
BenchmarkTruncateXPost/CJK-18           	    2536	    627536 ns/op	     997 B/op	       1 allocs/op
BenchmarkTruncateXPost/CJK-18           	    2973	    498506 ns/op	     906 B/op	       1 allocs/op
BenchmarkTruncateXPost/CJK-18           	    2997	    872994 ns/op	    1134 B/op	       1 allocs/op
BenchmarkTruncateXPost/CJK-18           	    1603	   1117007 ns/op	    1726 B/op	       1 allocs/op
BenchmarkTruncateXPost/within_limit-18  	   10000	    165143 ns/op	    1310 B/op	       3 allocs/op
BenchmarkTruncateXPost/within_limit-18  	   10000	    115555 ns/op	    1387 B/op	       3 allocs/op
BenchmarkTruncateXPost/within_limit-18  	   13375	     81236 ns/op	    1209 B/op	       3 allocs/op
BenchmarkTruncateXPost/within_limit-18  	   10000	    122747 ns/op	    1452 B/op	       3 allocs/op
BenchmarkTruncateXPost/within_limit-18  	   10000	    111150 ns/op	    1379 B/op	       3 allocs/op
BenchmarkTruncateXPost/URLs_256-18      	     405	   2691758 ns/op	   51101 B/op	     260 allocs/op
BenchmarkTruncateXPost/URLs_256-18      	     452	   2492021 ns/op	   48710 B/op	     258 allocs/op
BenchmarkTruncateXPost/URLs_256-18      	     487	   2470883 ns/op	   49712 B/op	     259 allocs/op
BenchmarkTruncateXPost/URLs_256-18      	     426	   2903441 ns/op	   52407 B/op	     260 allocs/op
BenchmarkTruncateXPost/URLs_256-18      	     393	   3240346 ns/op	   54875 B/op	     261 allocs/op
BenchmarkTruncateXPost/ASCII-18         	    1790	    653941 ns/op	     678 B/op	       1 allocs/op
BenchmarkTruncateXPost/ASCII-18         	    1797	    583002 ns/op	     676 B/op	       1 allocs/op
BenchmarkTruncateXPost/ASCII-18         	    1928	    596801 ns/op	     650 B/op	       1 allocs/op
BenchmarkTruncateXPost/ASCII-18         	    2212	    818914 ns/op	     603 B/op	       1 allocs/op
BenchmarkTruncateXPost/ASCII-18         	    1917	    774118 ns/op	     652 B/op	       1 allocs/op
BenchmarkTruncateXPost/decomposed-18    	    1371	    935477 ns/op	  193216 B/op	     842 allocs/op
BenchmarkTruncateXPost/decomposed-18    	    1429	    840762 ns/op	  196640 B/op	     842 allocs/op
BenchmarkTruncateXPost/decomposed-18    	    1368	   1017982 ns/op	  192147 B/op	     842 allocs/op
BenchmarkTruncateXPost/decomposed-18    	    1065	   1265448 ns/op	  196087 B/op	     842 allocs/op
BenchmarkTruncateXPost/decomposed-18    	    1246	    935100 ns/op	  190482 B/op	     842 allocs/op
BenchmarkTruncateXPost/URLs_1024-18     	     100	  10874897 ns/op	  192280 B/op	     279 allocs/op
BenchmarkTruncateXPost/URLs_1024-18     	     100	  12545271 ns/op	  184494 B/op	     271 allocs/op
BenchmarkTruncateXPost/URLs_1024-18     	     100	  10711503 ns/op	  169029 B/op	     265 allocs/op
BenchmarkTruncateXPost/URLs_1024-18     	      63	  19650963 ns/op	  200053 B/op	     284 allocs/op
BenchmarkTruncateXPost/URLs_1024-18     	     100	  11298040 ns/op	  175739 B/op	     269 allocs/op
BenchmarkTruncateXPost/URLs_2048-18     	      56	  20169062 ns/op	  389250 B/op	     306 allocs/op
BenchmarkTruncateXPost/URLs_2048-18     	      68	  20153649 ns/op	  400403 B/op	     309 allocs/op
BenchmarkTruncateXPost/URLs_2048-18     	      56	  30616397 ns/op	  409198 B/op	     313 allocs/op
BenchmarkTruncateXPost/URLs_2048-18     	      40	  42333135 ns/op	  407936 B/op	     315 allocs/op
BenchmarkTruncateXPost/URLs_2048-18     	      51	  26404949 ns/op	  391078 B/op	     303 allocs/op
BenchmarkTruncateXPost/URLs_4096-18     	      26	  46696128 ns/op	  787125 B/op	     348 allocs/op
BenchmarkTruncateXPost/URLs_4096-18     	      27	  50825827 ns/op	  780708 B/op	     348 allocs/op
BenchmarkTruncateXPost/URLs_4096-18     	      25	  76284392 ns/op	  716072 B/op	     310 allocs/op
BenchmarkTruncateXPost/URLs_4096-18     	      27	  48146228 ns/op	  806488 B/op	     359 allocs/op
BenchmarkTruncateXPost/URLs_4096-18     	      25	  42645430 ns/op	  769851 B/op	     340 allocs/op
PASS
ok  	github.com/openvibely/openvibely/internal/service	77.369s
```
