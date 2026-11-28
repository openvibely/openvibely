# HEIC/HEIF preview reuse (#1660)

The shared file handler authorizes/resolves and opens the source before calling the preview cache. It reads at most 20 MiB and hashes the current bytes with SHA-256. This works for local and remote sources, same-size replacements with restored timestamps, identical filenames, and pending files moved into permanent storage. Identical content can share previews across paths only after each caller independently obtains the original bytes through its authorized route. Missing paths cannot reach the cache. Authorization is not cached. An already-authorized request may finish if access or the file is removed while that request is running, as with original downloads.

Each cache instance has fixed native conversion settings (JPEG quality 85, maximum dimension 1024, existing Windows decoder settings). Future settings changes must use a separate cache instance/key. No source bytes are retained in cache entries. Warm requests still read/hash the original, intentionally avoiding unreliable filesystem/remote metadata as a revision token.

Limits: 64 JPEG entries, 32 MiB total, LRU eviction, five-minute absolute retention with timer-based removal even when idle. At most two native conversions run at once, bounding their temporary source files to 40 MiB and output files to 16 MiB under the existing per-conversion limits. Native temporary directories are still removed by the existing converter. The bounds exclude ordinary request buffers and response bodies: concurrent callers can each hold a bounded 20 MiB source read while awaiting admission. There is no disk preview cache. Original downloads, JPEG/PNG paths, sandbox headers, private/no-store responses, platform decoder fallback, and the ten-second conversion timeout remain intact.

Identical in-flight requests share a result. Each caller cancels independently; the final departing waiter cancels shared work and removes it from lookup. Failed and abandoned work is not retained. A flight is registered before waiting for converter admission, so identical queued callers count as shared waiters. Its worker acquires a converter slot only once. Cancelling the last waiter also removes queued work without starting a converter. The ten-second conversion deadline begins after admission. Queued workers transiently hold one source buffer per distinct flight; successful entries retain JPEG bytes only.

## Measurements

Host: macOS 27.0.1 (26A434), MacBook Pro Mac17,8, Apple M5 Pro (18 cores), 48 GB RAM, `sips-316` native decoder. Other workloads were present; these are single-run observations, not controlled hardware benchmarks. Valid synthetic RGB noise images were generated with Go `math/rand` seed 1660, encoded with `sips -s format heic -s formatOptions 60`. The 5 MiB fixture uses the `.heif` suffix. These exercise valid HEIC content at the requested sizes; real phone-photo and Windows measurements remain outstanding.

After the admission fix, through the authorized task attachment HTTP route: 20 baseline requests with a fresh cache per request (equivalent conversion work to the previous path), followed by 20 requests sharing one new cache. Cold is the first cached-run request; warm statistics cover the remaining 19. p95 uses nearest rank. CPU is `getrusage` self plus children for each group of 20 (includes server/test overhead and sips, excludes independent system services).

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

The authorized route CPU harness is macOS-specific. The native cache harness also runs on Windows with a supported decoder. A small deterministic 64×64 noise HEIC fixture is checked in for native route regression tests; it contains no user content.

Automated coverage includes 20 repeats; ten identical/distinct concurrent callers; cancellation with remaining callers and with no remaining callers; failure retry; entry/byte eviction and regeneration; idle expiry; oversized/invalid inputs; byte-identical original downloads; project mismatch; same-path replacement preserving size/timestamp; identical filenames at different paths; HEIC/HEIF; move and deletion. The move regression warms the pending-upload route, simulates activation's filesystem move, verifies that the old pending URL fails, and serves the new attachment row. It does not drive the entire activation UI. Removing an attachment row also denies access with the source and preview still present. Existing handler tests cover ordinary file previews and project scoping.

Implementation invariants: cache access remains after source resolution/read; no authorization or response headers moved; download bypass remains first; content digest avoids path/revision collisions; settings are fixed per instance; timer removal checks entry identity; abandoned workers cannot overwrite a newer flight; all shared maps/accounting use the mutex; waiter results synchronize through the done channel; native conversion and temporary-file cleanup are unchanged.

Still requiring validation: supported Windows native decoder measurements and representative real phone-photo fixtures. The browser navigation and live membership-revocation checks below now supplement the project-mismatch and deleted-source tests. No browser cache-policy change is proposed. The macOS synthetic 5/15 MiB measurements exceed the 50% target; no claim is made for unmeasured platforms or workflows.

Validation on this host: `go build ./...` passed (desktop linker emitted deployment-target warnings); `go test -race ./pkg/filecontent` passed; focused handler race tests (`TestHEICCacheAuthorizedRoutesAndSourceChanges`, `TestFilePreview*`, `TestGeneratedFileRoutesAndFilesPanelAreProjectScoped`) passed. Both opt-in measurement harnesses passed. Filecontent test binaries cross-compiled for Windows/amd64 and Linux/amd64; these were not executed on those platforms. An exploratory full handler race-suite run was stopped after more than six minutes without a result; no full-suite pass is claimed.


## Admission fix and browser evidence

The saturation regression holds both converter slots, starts two identical callers, and asserts that both are registered on one flight before either slot is released. It cancels one caller both before admission and after conversion starts; the survivor receives the JPEG from exactly one invocation. A separate regression cancels all interest while queued and verifies worker exit with zero converter invocations.

`go test -race ./internal/handler -run TestHEICGalleryBrowserAndLiveRevocation -v -count=1` passed on this macOS host with HeadlessChrome 158.0.0.0 and the native sips decoder. The harness serves the production gallery template and image/viewer JavaScript with real authenticated attachment HTTP routes, a private project, a signed organization-member session, and real project-access storage. It uses the checked-in 64×64 HEIC fixture (distinct source hashes for A and B). No converter or authorization stub is used.

Observed: nine thumbnail requests and three admitted converter invocations. Opening A, navigating to B, returning to A, closing/reopening A, and refreshing the page produced two conversions total. Removing the viewer's project membership while keeping the same browser session denied the next thumbnail request without a conversion. Restoring membership allowed A to load again from the server cache. Replacing A with a second valid 64×64 HEIC noise image (seed 1661) loaded successfully and accounted for the third conversion; deleting B returned 404 despite its retained preview. Invalid replacement rejection remains covered by the route regression. This supplements the existing source replacement/move/original-byte tests; it is not a large-photo browser latency benchmark or a permission-management UI test.

## External validation prerequisite

This execution environment is macOS, with no `powershell.exe` or attached Windows execution service. Repository Windows CI jobs target packaged updates; their existence is not evidence of HEIC decoder support or of these measurements running. Cross-compilation cannot validate native Windows decoding or latency.

To finish the Windows acceptance evidence, provide a Windows host with a working HEIC/HEIF decoder for the existing PowerShell/WIC converter, Go from `go.mod`, Chrome for the browser test, and valid approximately 1/5/15 MiB representative fixtures. Record Windows version, hardware, decoder availability, and image dimensions. Run the following in PowerShell (replace paths):

```powershell
$env:HEIC_PREVIEW_FIXTURES = 'C:\fixtures\1.heic;C:\fixtures\5.heif;C:\fixtures\15.heic'
go test ./pkg/filecontent -run 'TestNativePreviewCache.*Measurements' -v -count=1
go test ./internal/handler -run 'TestHEICGalleryBrowserAndLiveRevocation|TestHEICCacheAuthorizedRoutesAndSourceChanges' -v -count=1
```

A skipped browser test is not validation: Chrome and a functioning native decoder must both be present. The current authorized-route CPU/latency harness is macOS-specific. Windows evidence still needs an authorized-route measurement run with cold/warm median/p95, converter/source-write counts, process CPU, and the identical/distinct concurrent workloads; the portable cache harness alone is insufficient. Representative phone-photo fixtures are also not included in this repository. These requirements remain open rather than being inferred from macOS results.

Follow-up verification: filecontent race tests and the focused handler race tests passed, including the saturation regressions and Chrome/live-revocation integration. The authorized-route measurements above were rerun with admitted-converter count assertions and passed. `go build ./pkg/filecontent ./internal/handler` passed. A fresh audit is still required in a separate turn.
