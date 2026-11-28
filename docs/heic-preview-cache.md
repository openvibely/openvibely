# HEIC/HEIF preview reuse (#1660)

The shared file handler authorizes/resolves and opens the source before calling the preview cache. It reads at most 20 MiB and hashes the current bytes with SHA-256. This works for local and remote sources, same-size replacements with restored timestamps, identical filenames, and pending files moved into permanent storage. Identical content can share previews across paths only after each caller independently obtains the original bytes through its authorized route. Missing paths cannot reach the cache. Authorization is not cached. An already-authorized request may finish if access or the file is removed while that request is running, as with original downloads.

Each cache instance has fixed native conversion settings (JPEG quality 85, maximum dimension 1024, existing Windows decoder settings). Future settings changes must use a separate cache instance/key. No source bytes are retained in cache entries. Warm requests still read/hash the original, intentionally avoiding unreliable filesystem/remote metadata as a revision token.

Limits: 64 JPEG entries, 32 MiB total, LRU eviction, five-minute absolute retention with timer-based removal even when idle. At most two native conversions run at once, bounding their temporary source files to 40 MiB and output files to 16 MiB under the existing per-conversion limits. Native temporary directories are still removed by the existing converter. The bounds exclude ordinary request buffers and response bodies: concurrent callers can each hold a bounded 20 MiB source read while awaiting admission. There is no disk preview cache. Original downloads, JPEG/PNG paths, sandbox headers, private/no-store responses, platform decoder fallback, and the ten-second conversion timeout remain intact.

Identical in-flight requests share a result. Each caller cancels independently; the final departing waiter cancels shared work and removes it from lookup. Failed and abandoned work is not retained. Admission is rechecked after acquiring a converter slot, avoiding duplicate conversions on a racing cache fill.

## Measurements

Host: macOS 27.0.1 (26A434), MacBook Pro Mac17,8, Apple M5 Pro (18 cores), 48 GB RAM, `sips-316` native decoder. Other workloads were present; these are single-run observations, not controlled hardware benchmarks. Valid synthetic RGB noise images were generated with Go `math/rand` seed 1660, encoded with `sips -s format heic -s formatOptions 60`. The 5 MiB fixture uses the `.heif` suffix. These exercise valid HEIC content at the requested sizes; real phone-photo and Windows measurements remain outstanding.

Through the authorized task attachment HTTP route: 20 baseline requests with a fresh cache per request (equivalent conversion work to the previous path), followed by 20 requests sharing one new cache. Cold is the first cached-run request; warm statistics cover the remaining 19. p95 uses nearest rank. CPU is `getrusage` self plus children for each group of 20 (includes server/test overhead and sips, excludes independent system services).

| Fixture | Dimensions | Source bytes | Baseline median / p95 | Cold | Warm median / p95 | Warm median improvement | CPU baseline → cached |
| --- | --- | ---: | --- | --- | --- | ---: | --- |
| ~1 MiB HEIC | 1580×1580 | 1,087,617 | 218.81 / 262.75 ms | 159.16 ms | 0.946 / 9.992 ms | 99.57% | 1.875 → 0.110 s |
| ~5 MiB HEIF | 3500×3500 | 5,280,124 | 293.10 / 364.04 ms | 282.10 ms | 3.138 / 4.852 ms | 98.93% | 3.207 → 0.236 s |
| ~15 MiB HEIC | 6100×6100 | 15,908,976 | 367.73 / 438.83 ms | 450.33 ms | 8.721 / 17.206 ms | 97.63% | 4.870 → 0.427 s |

The separate real-converter cache test wraps `NativeImagePreview` with a counter: exactly one invocation for 20 successful requests per fixture versus 20 baseline invocations. The existing converter writes one source file per invocation; source-write byte totals therefore fall from 21,752,340 / 105,602,480 / 318,179,520 to 1,087,617 / 5,280,124 / 15,908,976 respectively (95% fewer writes and starts). These are hook counts and source-length accounting, not OS syscall tracing. The route measurement itself does not instrument converter starts.

Ten simultaneous requests for the 1 MiB source: one successful native conversion, peak one converter, all completed in 291.37 ms, retained JPEG bytes 906,963. Ten distinct valid inputs (the fixture with different trailing bytes): ten successful conversions, peak two converters, all completed in 1.658 s, retained bytes 9,069,630. Maximum simultaneous temporary source bytes were bounded by 2,175,236 for that run. Distinct-input measurements exercise cache/converter concurrency directly, not ten HTTP clients. Unit tests overflow both the production 32 MiB/64-entry limits and reduced limits, verify the bounds after every insertion, and prove regeneration; expiry removes retained bytes without another request.

## Reproduction and coverage

Set `HEIC_PREVIEW_FIXTURES` to an OS-path-list of valid HEIC/HEIF files, then run:

```sh
go test ./pkg/filecontent -run 'TestNativePreviewCache.*Measurements' -v -count=1
go test ./internal/handler -run TestAuthorizedHEICMeasurements -v -count=1
```

The authorized route CPU harness is macOS-specific. The native cache harness also runs on Windows with a supported decoder. A small deterministic 64×64 noise HEIC fixture is checked in for native route regression tests; it contains no user content.

Automated coverage includes 20 repeats; ten identical/distinct concurrent callers; cancellation with remaining callers and with no remaining callers; failure retry; entry/byte eviction and regeneration; idle expiry; oversized/invalid inputs; byte-identical original downloads; project mismatch; same-path replacement preserving size/timestamp; identical filenames at different paths; HEIC/HEIF; move and deletion. The move regression warms the pending-upload route, simulates activation's filesystem move, verifies that the old pending URL fails, and serves the new attachment row. It does not drive the entire activation UI. Removing an attachment row also denies access with the source and preview still present. Existing handler tests cover ordinary file previews and project scoping.

Separate implementation audit: cache access remains after source resolution/read; no authorization or response headers moved; download bypass remains first; content digest avoids path/revision collisions; settings are fixed per instance; timer removal checks entry identity; abandoned workers cannot overwrite a newer flight; all shared maps/accounting use the mutex; waiter results synchronize through the done channel; native conversion and temporary-file cleanup are unchanged.

Still requiring validation: supported Windows native decoder measurements, real phone-photo fixtures, browser A→B→A / close-reopen / refresh, and a live permission-revocation workflow. Project-mismatch and deleted-source automated checks do not substitute for live revocation. No browser cache-policy change is proposed. The macOS synthetic 5/15 MiB measurements exceed the 50% target; no claim is made for unmeasured platforms or workflows.

Validation on this host: `go build ./...` passed (desktop linker emitted deployment-target warnings); `go test -race ./pkg/filecontent` passed; focused handler race tests (`TestHEICCacheAuthorizedRoutesAndSourceChanges`, `TestFilePreview*`, `TestGeneratedFileRoutesAndFilesPanelAreProjectScoped`) passed. Both opt-in measurement harnesses passed. Filecontent test binaries cross-compiled for Windows/amd64 and Linux/amd64; these were not executed on those platforms. An exploratory full handler race-suite run was stopped after more than six minutes without a result; no full-suite pass is claimed.
