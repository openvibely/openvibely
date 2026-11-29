# HEIC/HEIF preview reuse (#1660)

The shared file handler authorizes/resolves and opens the source before calling the preview cache. It reads at most 20 MiB and hashes the current bytes with SHA-256. This works for local and remote sources, same-size replacements with restored timestamps, identical filenames, and pending files moved into permanent storage. Identical content can share previews across paths only after each caller independently obtains the original bytes through its authorized route. Missing paths cannot reach the cache. Authorization is not cached. An already-authorized request may finish if access or the file is removed while that request is running, as with original downloads.

Each cache instance has fixed native conversion settings (JPEG quality 85, maximum dimension 1024, existing Windows decoder settings). Future settings changes must use a separate cache instance/key. No source bytes are retained in cache entries. Warm requests still read/hash the original, intentionally avoiding unreliable filesystem/remote metadata as a revision token.

Limits: 64 JPEG entries, 32 MiB total, LRU eviction, five-minute absolute retention with timer-based removal even when idle. At most two native conversions run at once, bounding their temporary source files to 40 MiB and output files to 16 MiB under the existing per-conversion limits. Native temporary directories are still removed by the existing converter. The bounds exclude ordinary request buffers and response bodies: concurrent callers can each hold a bounded 20 MiB source read while awaiting admission. There is no disk preview cache. Original downloads, JPEG/PNG paths, sandbox headers, private/no-store responses, platform decoder fallback, and the ten-second conversion timeout remain intact.

Identical in-flight requests share a result. Each caller cancels independently; the final departing waiter cancels shared work and removes it from lookup. Failed and abandoned work is not retained. A flight is registered before waiting for converter admission, so identical queued callers count as shared waiters. Its worker acquires a converter slot only once. Cancelling the last waiter also removes queued work without starting a converter. The ten-second conversion deadline begins after admission. Queued workers transiently hold one source buffer per distinct flight; successful entries retain JPEG bytes only.

## Measurements

Host: macOS 27.0.1 (26A434), MacBook Pro Mac17,8, Apple M5 Pro (18 cores), 48 GB RAM, `sips-316` native decoder. Other workloads were present; these are single-run observations, not controlled hardware benchmarks. Valid synthetic RGB noise images were generated with Go `math/rand` seed 1660, encoded with `sips -s format heic -s formatOptions 60`. The 5 MiB fixture uses the `.heif` suffix. These exercise valid HEIC content at the requested sizes; representative-fixture and Windows measurements remain outstanding.

Earlier macOS measurement (before the portable harness below), through the authorized task attachment HTTP route: 20 baseline requests with a fresh cache per request (equivalent conversion work to the previous path), followed by 20 requests sharing one new cache. Cold is the first cached-run request; warm statistics cover the remaining 19. p95 uses nearest rank. CPU is `getrusage` self plus children for each group of 20 (includes server/test overhead and sips, excludes independent system services).

| Fixture | Dimensions | Source bytes | Baseline median / p95 | Cold | Warm median / p95 | Warm median improvement | CPU baseline → cached |
| --- | --- | ---: | --- | --- | --- | ---: | --- |
| ~1 MiB HEIC | 1580×1580 | 1,087,617 | 109.77 / 117.18 ms | 108.57 ms | 0.579 / 1.651 ms | 99.47% | 1.189 → 0.080 s |
| ~5 MiB HEIF | 3500×3500 | 5,280,124 | 171.23 / 206.24 ms | 171.69 ms | 2.283 / 3.712 ms | 98.67% | 2.170 → 0.163 s |
| ~15 MiB HEIC | 6100×6100 | 15,908,976 | 246.94 / 303.38 ms | 253.29 ms | 6.533 / 9.386 ms | 97.35% | 3.496 → 0.336 s |

The separate real-converter cache test wraps `NativeImagePreview` with a counter: exactly one invocation for 20 successful requests per fixture versus 20 baseline invocations. The existing converter writes one source file per invocation; source-write byte totals therefore fall from 21,752,340 / 105,602,480 / 318,179,520 to 1,087,617 / 5,280,124 / 15,908,976 respectively (95% fewer writes and starts). These are hook counts and source-length accounting, not OS syscall tracing. The route harness now also asserts the admitted-converter counter: one per baseline request and exactly one for the complete group of 20 cached requests.

Ten simultaneous requests for the 1 MiB source: one successful native conversion, peak one converter, all completed in 291.37 ms, retained JPEG bytes 906,963. Ten distinct valid inputs (the fixture with different trailing bytes): ten successful conversions, peak two converters, all completed in 1.658 s, retained bytes 9,069,630. Maximum simultaneous temporary source bytes were bounded by 2,175,236 for that run. Distinct-input measurements exercise cache/converter concurrency directly, not ten HTTP clients. Unit tests overflow both the production 32 MiB/64-entry limits and reduced limits, verify the bounds after every insertion, and prove regeneration; expiry removes retained bytes without another request.

## Reproduction and coverage

Set `HEIC_PREVIEW_FIXTURES` to an OS-path-list of valid HEIC/HEIF files, then run:

```sh
go test ./pkg/filecontent -run 'TestNativePreviewCache.*Measurements' -v -count=1
go test ./internal/handler -run TestAuthorizedHEICMeasurements -v -count=1
```

The authorized-route harness now runs on macOS and Windows with a supported decoder. It signs in a real organization viewer, grants membership in a private project, and sends requests through the authenticated attachment route. The native cache harness remains available for package-level checks. A small deterministic 64×64 noise HEIC fixture is checked in for native route regression tests; it contains no user content.

Automated coverage includes 20 repeats; ten identical/distinct concurrent callers; cancellation with remaining callers and with no remaining callers; failure retry; entry/byte eviction and regeneration; idle expiry; oversized/invalid inputs; byte-identical original downloads; project mismatch; same-path replacement preserving size/timestamp; identical filenames at different paths; HEIC/HEIF; move and deletion. The move regression warms the pending-upload route, simulates activation's filesystem move, verifies that the old pending URL fails, and serves the new attachment row. It does not drive the entire activation UI. Removing an attachment row also denies access with the source and preview still present. Existing handler tests cover ordinary file previews and project scoping.

Implementation invariants: cache access remains after source resolution/read; no authorization or response headers moved; download bypass remains first; content digest avoids path/revision collisions; settings are fixed per instance; timer removal checks entry identity; abandoned workers cannot overwrite a newer flight; all shared maps/accounting use the mutex; waiter results synchronize through the done channel; native conversion and temporary-file cleanup are unchanged.

Still requiring validation: supported Windows native decoder measurements and representative valid HEIC/HEIF fixtures. The browser navigation and live membership-revocation checks below now supplement the project-mismatch and deleted-source tests. No browser cache-policy change is proposed. The macOS synthetic 5/15 MiB measurements exceed the 50% target; no claim is made for unmeasured platforms or workflows.

Validation on this host: `go build ./...` passed (desktop linker emitted deployment-target warnings); `go test -race ./pkg/filecontent` passed; focused handler race tests (`TestHEICCacheAuthorizedRoutesAndSourceChanges`, `TestFilePreview*`, `TestGeneratedFileRoutesAndFilesPanelAreProjectScoped`) passed. Both opt-in measurement harnesses passed. Filecontent test binaries cross-compiled for Windows/amd64 and Linux/amd64; these were not executed on those platforms. An exploratory full handler race-suite run was stopped after more than six minutes without a result; no full-suite pass is claimed.


## Admission fix and browser evidence

The saturation regression holds both converter slots, starts two identical callers, and asserts that both are registered on one flight before either slot is released. It cancels one caller both before admission and after conversion starts; the survivor receives the JPEG from exactly one invocation. A separate regression cancels all interest while queued and verifies worker exit with zero converter invocations.

`go test -race ./internal/handler -run TestHEICGalleryBrowserAndLiveRevocation -v -count=1` passed on this macOS host with HeadlessChrome 158.0.0.0 and the native sips decoder. The harness serves the production gallery template and image/viewer JavaScript with real authenticated attachment HTTP routes, a private project, a signed organization-member session, and real project-access storage. It uses the checked-in 64×64 HEIC fixture (distinct source hashes for A and B). No converter or authorization stub is used.

Observed: nine thumbnail requests and three admitted converter invocations. Opening A, navigating to B, returning to A, closing/reopening A, and refreshing the page produced two conversions total. Removing the viewer's project membership while keeping the same browser session denied the next thumbnail request without a conversion. Restoring membership allowed A to load again from the server cache. Replacing A with a second valid 64×64 HEIC noise image (seed 1661) loaded successfully and accounted for the third conversion; deleting B returned 404 despite its retained preview. Invalid replacement rejection remains covered by the route regression. This supplements the existing source replacement/move/original-byte tests; it is not a large-photo browser latency benchmark or a permission-management UI test.

## External validation prerequisite

Requirement scope: the issue’s measurement plan explicitly requests representative valid ~1/5/15 MiB HEIC/HEIF fixtures and execution on macOS and Windows with a supported decoder. Its acceptance criteria require the conversion counts, concurrency behavior, latency improvement, storage bounds, and access/invalidation behavior. Neither phone-camera provenance nor a browser run on each OS is specified. The recorded macOS browser run supplies that workflow evidence; actual Windows measurements and evidence that the performance fixtures are representative remain outstanding.

This execution environment is macOS, with no `powershell.exe` or attached Windows execution service. Repository Windows CI jobs target packaged updates; their existence is not evidence of HEIC decoder support or of these measurements running. Cross-compilation cannot validate native Windows decoding or latency.

To finish the Windows acceptance evidence, provide a Windows host with a working HEIC/HEIF decoder for the existing PowerShell/WIC converter, Go from `go.mod`, and valid approximately 1/5/15 MiB representative fixtures. Record Windows version, hardware, decoder availability, and image dimensions. Run the following in PowerShell (replace paths):

```powershell
$env:HEIC_PREVIEW_FIXTURES = 'C:\fixtures\1.heic;C:\fixtures\5.heif;C:\fixtures\15.heic'
# Supply ten different valid files for representative distinct-file measurements.
$env:HEIC_PREVIEW_DISTINCT_FIXTURES = (1..10 | ForEach-Object { "C:\fixtures\distinct\$_.heic" }) -join ';'
go test ./internal/handler -run '^TestAuthorizedHEICMeasurements$' -v -count=1 2>&1 | Tee-Object heic-authorized-results.txt
go test ./pkg/filecontent -run 'TestNativePreviewCache.*Measurements' -v -count=1
go test ./internal/handler -run 'TestHEICGalleryBrowserAndLiveRevocation|TestHEICCacheAuthorizedRoutesAndSourceChanges' -v -count=1
```

A skipped browser test is not validation: Chrome and a functioning native decoder must both be present. The portable authorized-route harness is prepared and cross-compiles for Windows, but has not run there. Windows evidence still requires actual output from that harness: cold/warm median/p95, converter/source-write counts, process CPU, and identical/distinct concurrent workloads. Package-level results alone are insufficient. The included synthetic noise fixtures have not been established as representative. The issue does not require phone-camera provenance. These requirements remain open rather than being inferred from macOS results.

Follow-up verification: filecontent race tests and the focused handler race tests passed, including the saturation regressions and Chrome/live-revocation integration. The authorized-route measurements above were rerun with admitted-converter count assertions and passed. `go build ./pkg/filecontent ./internal/handler` passed. A fresh audit is still required in a separate turn.


## Portable authorized-route measurement harness

`TestAuthorizedHEICMeasurements` is no longer restricted to Darwin. It runs the same signed-viewer/private-project attachment HTTP route on Windows and macOS. Without `HEIC_PREVIEW_FIXTURES` it skips; with fixtures supplied, unsupported platforms, missing decoders, invalid fixtures, failed responses, incorrect conversion/write counts, capacity violations, or an unmet >=50% warm-median target for fixtures >=4 MiB fail the run. A skip is not evidence. The caller must still record OS version, hardware, decoder version/availability, and original image dimensions; the harness logs OS/architecture/logical CPU count, Go version, fixture size, and SHA-256 so runs can be compared.

For each fixture it measures 20 independent cold requests, then 20 requests sharing one fresh cache (one initial miss and 19 warm requests). Cold/warm median and nearest-rank p95, initial cached-run latency, and CPU are reported. Even-sized samples use the mean of the middle two values. The cold group reproduces uncached conversion work but includes content hashing/cache insertion, so it is a structural baseline, not execution of the historical binary.

Native instrumentation now records actual successful source writes and bytes after `os.WriteFile`, actual successful process starts after `cmd.Start`, and decoder user+system CPU from the waited process's `os.ProcessState`. Partial failed writes are excluded; all benchmark requests must succeed. Cache hits do not increment these values. The public stats snapshot also reports active/peak conversions, current retained JPEG bytes/entries, and peak retained bytes. This instrumentation does not capture source data, filenames, or command output.

Server/test-process CPU is sampled using `getrusage(RUSAGE_SELF)` on macOS and `GetProcessTimes` on Windows. Decoder CPU is accumulated separately for directly spawned sips/PowerShell processes, including failed executions once started. Combined CPU is the sum of these two durations; independent codec services and descendants are excluded. This avoids incorrectly treating Windows server-process CPU as the complete decoding cost. JSON duration fields are nanoseconds; human-readable CPU fields are also printed.

The same harness launches ten HTTP callers from a shared start gate for a single cold source and for ten byte-distinct sources. It reports per-request median/p95, time until all requests complete, starts/writes/bytes/CPU, peak converters, retained/peak JPEG bytes, and a temporary-source-byte upper bound (`peak conversions × largest source`), explicitly not an observed filesystem high-water mark. Expected successful work is exactly one conversion/write for the identical workload and ten for distinct sources, with peak conversions <=2 and retained previews <=32 MiB/64 entries. Supply ten real files in `HEIC_PREVIEW_DISTINCT_FIXTURES`; without it the harness labels its trailing-byte fixture variants as synthetic. Duplicate source digests are rejected for the distinct workload.

External prerequisites remain: a Windows host with a supported WIC HEIC/HEIF decoder and PowerShell, Go matching `go.mod`, representative valid ~1/5/15 MiB fixtures plus ten distinct sources. Chrome is only needed to optionally repeat the already-recorded gallery/revocation test on Windows. Windows compilation does not establish runtime decoder support, CPU-accounting behavior, performance, or acceptance completion.

### Portable harness verification on macOS

The new authenticated-route harness passed on the macOS/M5 Pro/sips host described above, using the same synthetic fixtures and dimensions. These are fresh measurements with separate server-process and directly spawned decoder-process CPU accounting, not Windows results.

| Fixture | Cold median / p95 | Warm median / p95 | Initial cached request | Median improvement | Server CPU cold → cached | Decoder CPU cold → cached |
| --- | --- | --- | --- | --- | --- | --- |
| ~1 MiB | 140.87 / 168.05 ms | 0.862 / 4.527 ms | 175.47 ms | 99.39% | 99.44 → 29.00 ms | 1405.37 → 73.18 ms |
| ~5 MiB | 198.82 / 226.68 ms | 2.284 / 3.563 ms | 166.89 ms | 98.85% | 153.92 → 70.99 ms | 2387.54 → 99.10 ms |
| ~15 MiB | 266.08 / 336.42 ms | 7.277 / 10.321 ms | 291.17 ms | 97.27% | 329.54 → 190.71 ms | 3484.24 → 175.11 ms |

Each cold group recorded exactly 20 process starts and 20 successful source writes; each cached group recorded exactly one of each. Source-write byte totals were 21,752,340 → 1,087,617; 105,602,480 → 5,280,124; and 318,179,520 → 15,908,976. The counter observations occur inside the real native converter, rather than inferring writes from cache misses.

| Ten-request HTTP workload | Starts / writes | Request median / p95 | All complete | Peak active conversion jobs | Retained / peak retained JPEG bytes | Server / decoder CPU |
| --- | --- | --- | --- | --- | --- | --- |
| Same cold source | 1 / 1 | 143.88 / 143.96 ms | 144.10 ms | 1 | 906,963 / 906,963 | 16.66 / 70.55 ms |
| Distinct synthetic source variants | 10 / 10 | 437.82 / 716.55 ms | 716.67 ms | 2 | 9,069,630 / 9,069,630 | 45.00 / 643.71 ms |

The concurrency fixtures were generated, explicitly labelled trailing-byte variants of the 1 MiB input; no representative-fixture result is claimed. Source-write bytes were 1,087,618 and 10,876,180, with simultaneous temporary-source upper bounds of 1,087,618 and 2,175,236 bytes respectively. Peak active conversion jobs include temporary-file work, rather than being a process-tracing measurement of simultaneous child processes.

Verification: `go test -race ./pkg/filecontent` passed, including native CPU/write-counter coverage; the HEIC route and Chrome/live-revocation race regressions passed; `go build ./pkg/filecontent ./internal/handler` passed. Both filecontent and the full handler test binaries cross-compiled with `GOOS=windows GOARCH=amd64 CGO_ENABLED=0`, including the Windows CPU helper and authorized-route harness. Neither binary was executed on Windows. A separate fresh read-only audit and the outstanding external measurements remain required.
