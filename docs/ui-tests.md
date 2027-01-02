# UI tests

Run `make test-ui` for the complete browser inventory. Use the following selectors during development. Each starts fresh Go test binaries with the test result cache disabled. Keep the normal browser, Node, OS and opt-in measurement prerequisites of the underlying tests.

| Command | Choose it for | Selector ownership |
| --- | --- | --- |
| `make test-ui-logic` | Shipped JavaScript decisions and isolated custom page lifecycle checks | `TestBrowserLogic_` in pages and `node --test web/tests/page_lifecycle.test.cjs` |
| `make test-ui-components` | Production fragments, layout, controllers and DOM events | `TestBrowserComponent_` in all three packages |
| `make test-ui-e2e` | Real application or handler integration | `TestBrowserFunctional_` in all three packages |
| `make test-ui-performance` | Measurement, work bounds and scalability | `TestBrowserPerformance_` in all three packages |

## Package location and testing level

The Go package identifies the code and helpers a test can use. The level describes the behavior it checks. Keep tests beside their code. For example, the provider modal uses a handler fixture and runs under Components. Workspace navigation in pages runs under E2E. `Component` always selects Components and `Functional` always selects E2E, regardless of package. `Performance` selects explicit measurements and work budgets. The current blank Chrome logic harness lives in pages.

`make test-ui` checks names and runs the four levels above in order. Within each level, each selected package finishes before the next starts. If a package fails, the remaining tests still run and Make returns failure. The unit job excludes all four prefixes. Native host tests, ordinary Go tests (including WebSocket fixture and dump parser tests) and external profiling scripts have separate paths.

In **Actions → Test**, the independent jobs **UI — JavaScript Logic**, **UI — Components** and **UI — E2E** can run in parallel. Performance tests run locally through `make test-ui-performance` or `make test-ui` and are excluded from CI. Each CI job runs its focused Make target once. All E2E parents run in the same job. **Native — Linux Desktop** runs the Linux caption controls and composer PNG drop checks separately. The packaged-update matrix retains its platform checks.

Open a job for its total time including setup, or expand the Make step for the level duration. Local output includes `UI level … elapsed …s` for each level, including compilation, startup and teardown. The `ok` or `FAIL` lines from Go show individual package times. Runner hardware and caches can affect timings.

Components and E2E each collect `-coverpkg=./...` coverage during their `internal/handler` tests. Each job filters its own profile and uploads only `coverage.handler-ui.<level>.filtered.out` directly to Codecov, even if tests fail and produce a usable profile. Codecov combines these uploads for the commit. JavaScript Logic has no handler tests. There is no separate coverage job.

For a combined local report including Performance, use a fresh directory. The local merger unions hits for `set` and adds execution counts for `count` and `atomic`. It rejects missing, empty or incompatible profiles.

```sh
export UI_COVERAGE_DIR="$(mktemp -d)"
make test-ui
python3 scripts/merge_ui_coverage.py "$UI_COVERAGE_DIR" > "$UI_COVERAGE_DIR/coverage.handler-ui.out"
scripts/filter-coverage.sh "$UI_COVERAGE_DIR/coverage.handler-ui.out" "$UI_COVERAGE_DIR/coverage.handler-ui.filtered.out"
go tool cover -func="$UI_COVERAGE_DIR/coverage.handler-ui.filtered.out" | tail -1
```

Use `scripts/check-browser-tests.sh` to check declarations, including files excluded by local build tags. Template Chrome lookup also checks the outer name for indirect callers. Run `python3 -B scripts/test_ui_tooling.py` to verify coverage merging and confirm that the focused commands together select each browser declaration exactly once in the same order as the complete recipe. `go test ./internal/tooling -run '^TestUIWorkflowRouting$'` checks job dependencies, focused targets, artifact paths, reporting and failure notifications without launching browsers.

## Classification review

The [individual classification audit](ui-classification.csv) maps all 178 handler and 165 component-package browser parents from `7d9b358b9` to the names and levels applied in that review. Each row gives its source, previous and applied levels, fixture and assertion rationale, mixed cases, possible fixture work, and any subtest paths and local parent time observed **before** reclassification. The parent time includes its nested cases. Paths use ` | ` as the separator. A zero nested count can mean that scenarios run inside a single JavaScript program or an opt-in parent skipped before creating children.

### Current inventory

| Go package | JavaScript logic | Components | E2E | Performance | Total |
| --- | ---: | ---: | ---: | ---: | ---: |
| `internal/handler` | 0 | 21 | 155 | 2 | 178 |
| `web/templates/components` | 0 | 128 | 20 | 17 | 165 |
| `web/templates/pages` | 11 | 172 | 255 | 6 | 444 |
| **Total** | **11** | **321** | **430** | **25** | **787** |

The logic target also runs 10 Node lifecycle cases, counted separately. The task title fade component test renders the production sidebar rows and task card with Base styles and the shipped title observers. It checks overflow and live renames without loading the Tasks page.

The E2E review started with 487 parents at `eccf0e07a`. Of the 47 component moves, 46 have their own component parents and long target labels now run under `ChangesSplitActionBranchSearch`. Six more parents joined related cases covering draft defaults, Chat server selection, browser isolation, card menus, server availability and responsive board deletion. Four standalone presentation checks were retired (header height, pointer-close decoration, splash colors and hover divider). Keep visible keyboard focus, accessible controls, reduced motion and reachable actions covered when changing visual assertions.

Seven component parents and two logic parents isolate additional checks from larger workflows. Parent counts do not measure runtime savings. The following tables and measurements describe the earlier classification review.

### Parent counts before and after the original reclassification

| Package and assessment | JavaScript logic | Components | E2E | Performance | Total |
| --- | ---: | ---: | ---: | ---: | ---: |
| `internal/handler` previous | 0 | 2 | 175 | 1 | 178 |
| `internal/handler` applied | 0 | 21 | 155 | 2 | 178 |
| `web/templates/components` previous | 0 | 154 | 0 | 11 | 165 |
| `web/templates/components` applied | 0 | 128 | 20 | 17 | 165 |
| Both packages previous | 0 | 156 | 175 | 12 | 343 |
| Both packages applied | 0 | 149 | 175 | 19 | 343 |
| `web/templates/pages` unchanged, outside this audit | 9 | 114 | 315 | 6 | 444 |
| Complete suite previous | 9 | 270 | 490 | 18 | 787 |
| Complete suite applied | 9 | 263 | 490 | 25 | 787 |

**Selector correctness** means a parent has exactly one invocation. **Classification** asks what evidence would be lost in a smaller fixture. The review changed 46 assignments. A further 128 component checks kept their level and gained the explicit `Component` prefix. Twenty integrations in that package retained their `Functional` names and now run under E2E. All parents, assertions, scenarios, opt-in gates and fixture bodies remain in their original packages.

- Of the 175 former handler E2E tests, 155 need integration. Nineteen primarily exercise individual controls, collections or controllers. One measures question-loading work across sizes and transport modes. Both existing provider components and the opt-in project stress test retain their levels.
- Of 154 former functional tests beside components, 128 belong to Components. Twenty depend on navigation, reload, handoff or multiple controllers. Six directly enforce work budgets. The eleven existing performance tests retain their level. The equal E2E totals conceal twenty changes in each direction.
- No complete audited parent can move to a blank JavaScript target without losing coverage or changing its purpose. The local retry test uses a fake socket and clock, but `live-transport.js` checks the loopback hostname, real visibility and online state. The quoted-tool scanner can run without layout, but its scan bound is a performance requirement.

### Mixed cases and possible fixture work

The Mixed column flags 28 handler and 44 component-package parents where substantial assertions suggest different levels. Each parent stays intact. The deciding evidence is the strongest required boundary or the primary explicit resource budget. A timeout alone is a synchronization guard. A count used to detect duplicate submissions is a correctness check. A limit on scans or layout writes as input grows protects performance.

- Keep the 15 transport replay and native-ticket subtests together in their controlled browser host. The real shared-connection workflow separately verifies the socket and server. Keep real saves and stored membership checks in the channel editor even when individual dropdown decisions could run independently.
- The browser history tests need real Back, Forward, cache hits and misses. The two Node prompt tests protect different boundaries. Pointer movement within one rail needs an actual browser component. History races across the rail, thread controller and pending sends require integration. Retain their existing Node paths.
- A possible first pilot would render smaller collection hosts for card pagination, selection, mixed-card sorting and filtered Skills deletion. Retain the real query string, HTMX events, layout, focus, request counters, delayed responses and document scroll. For modal and project selector geometry, first verify that reducing the shell preserves inherited styles and every launch point.
- Keep the opt-in disposable desktop and project stress cases on their existing gates. The stress parent covers 3×10 and 3×30 tasks with no delay, plus 3×30 at 150 ms with and without bursts. The default run skips before those four children start.

A label change alone saves no fixture work. The incremental component fixture still reuses Chrome. Performance checks use the existing performance settings, including dedicated incremental launches and the 120-second component-package timeout. The added work under that timeout still needs a measured run. Before applying a fixture change, compare old and new assertions with a representative fault and measure the complete sequential suite including startup, cleanup and replacement checks. No runtime savings are attributed to reclassification.

### Validation and partial local measurements

The interrupted macOS run used the previous assignments and `make test-ui` with handler coverage. These times describe the earlier level boundaries only. No GitHub Actions timings or final post-move browser timings are available.

| Previous level | Local elapsed | Parent results |
| --- | ---: | --- |
| JavaScript logic | 7s | 9 passed |
| Components | 7m47s | 270 passed |
| E2E | Interrupted | 379 passed, 1 opt-in skip, 1 pre-existing `NeutralControlFocus` failure and 1 unfinished parent |
| Performance | Never reached | No measurements |

The previous unified handler Go invocation finished successfully with 332 passes and two opt-in skips including nested cases. Its shell wrapper failed after Go finished because the script changed during execution. The complete Go profile was readable. For a partial comparison, only the two available profiles from Components and E2E were combined offline. Each of the 141,319 raw spans had the exact union of its input hits, with no duplicates. Filtering retained 107,964 spans and 150,447 statements in both reports. The partial merge hit 29,764 statements versus 29,773 in the unified profile. The unified run alone hit 30 statements and the partial merge alone hit 21. Both displayed 19.7% through `go tool cover -func`. These profiles differ and predate the moves. The local merger requires all three profiles. Current CI uploads the two functional profiles separately.

After the moves, static checks matched all 787 declarations exactly once across the four workflow selectors and confirmed the ordinary unit exclusion. The three packages were checked by compilation only. Browser execution, all three handler profiles together and the Codecov upload remain unverified for the new assignments.

## Choosing a fixture

1. Identify the observable regression and the code that decides it. Use `runBrowserLogic` with `logicAsset` or a delimited declaration from a rendered template. Use table rows for different inputs. Missing source markers should fail loudly. Stub only effects outside the decision. Keep a real integration test of those effects.
2. When the outcome needs browser layout, events or a swap, render the smallest working production subtree. `fragmentFixture` uses the layout's stylesheet links and inline CSS, real HTMX and the requested scripts. Use `runFragmentCDP` to check readiness and uncaught exceptions. Include the real enclosing elements used by delegated listeners. Preserve the original HTTP handlers for interactions under test.
3. Use full pages for history, transport races, cross-project state, real input across components, navigation, scroll position and visual continuity. Seed only prerequisites. If establishing state also asserts something about an interaction, keep the interaction. Observe request and event delivery before checking the absence of a side effect.
4. Separate timing, work counters and resource budgets. Preserve opt-in gates. The package timeouts in `scripts/test-ui.sh` bound stuck runs. They are not performance targets. Compare whole sequential runs with the same machine, browser, coverage settings and environment. Sum parent times only when profiling groups. Package time also includes startup and shutdown. Include compilation and launcher time in wall time.

### Isolation

`internal/testutil.FixtureBrowser` retains only the process and its unused default profile. Each invocation opens a new disposable browser context and target. Connections, listeners, DOM, origins, requests and fixture servers stay local. Activate the target before navigating. Wait for disposal before reuse. Detach cleans up on abnormal exits, and an interrupted callback, failed test or 64 uses retires the process. Nested calls use a private process. Package cleanup removes remaining profiles. `SharedChromeIsolation` and `FixtureBrowserPanicCleanup` check reuse, other tabs, storage and failure cleanup.

Separate launch configurations preserve distinct viewports and renderer requirements. The functional compositor change is macOS-only. Keep Linux rendering flags, dedicated measurement and profiling launches, screenshot capture and native host behavior. Cache only immutable rendered bytes with equivalent inputs. Never cache responses that depend on mutable state under a shared key.

## Port review

The source was `task/a1a8ff62-ui-test-speed-5-5-separate-test-levels-and-documen` at `bf38b718d`, diverging at `62527ebf7`. The implementation starts from `45c4bc870`. The historical timings came from different inventories.

| Reference | Decision on current main |
| --- | --- |
| `e5bf4486f` | Adapt the Changes wrapper, current scripts and handlers. Include new branch search and save recovery. Gate lazy assets on pending-state checks. Keep direct loads free to finish. |
| `d219b8eca` | Seed tasks and splits for deletion and move during a switch. Keep both real drops for the delayed shortcut. Broader seeding would bypass repeated rename, accessible title, Back/Forward and sidebar checks. Preserve those real interactions. |
| `11e8180ad` | Page process reuse already exists. Reuse immutable pane, catalog and return markup, preserve cold chat navigation, gate refresh on paint, and count merge deliveries. Keep independent server state. |
| `22bbbef98` | Preserve the full 700 ms after the foreign board event. Count refresh requests as well as changes to the board before sending the local event. |
| `1dc96fd63` | Adapt the four selectors to handler coverage, native paths, Node and new tests. Keep the math worker promise reachable. Read complete author markup without waiting for Chrome shutdown. |
| `3e1ef12c6` | Reassess each fragment against current dependencies. Keep both installed-chart hover directions, both Mermaid timeout paths, real workbook generation and full shell integrations. |
| `46b927a36` | Share the existing page process lifecycle with compatible handler and component fixtures. Preserve activation, context isolation, recycling and failure cleanup. Use macOS compositor defaults for functional tests only. |
| `c3fae90cb` | Reuse the tooltip clock and run shipped retry policy in isolation. Exclude production diff changes. |
| `bf38b718d` | Exercise merge, workspace, draft and snapshot decisions through available production declarations, including current `syncSocketChat`. Check every transcript return. Exclude production extractions and rendering changes. |

### Coverage map

Match by package, test suffix and complete subtest path. A prefix-only change preserves the assertion body and expected values. The two previously unclassified tests retain the suffixes `TaskChangeActivity_DoesNotExpandComposerHeight` and `RenderStreamingContent_StripsProtocolArtifacts`. `TestLiveFixtureMultipleSubscribers` exercises Go WebSockets without Chrome and remains in the ordinary unit selector. This table describes changes to setup and synchronization and the assertions they support.

| Original checks | Where the regression is detected now |
| --- | --- |
| `AnalyticsDistinctConfigurationColors`, `WorkspaceTabTransitions` | The same color comparisons and transition/write, selection, combine, separate and large-layout round trips run in blank targets. Use the real `usageModelKey` and shipped workspace store. A missing store fails at creation. |
| Tooltip sort, restore, revision, composer, snapshot, move and retry decisions | Seven additional logic parents check both sort directions and clear, deleted references, duplicate/stale merge effects, composer ownership, snapshot hits and misses, draft storage failure and cancellation/backoff. Existing chart, live merge, socket, workspace and retry integrations remain. |
| `ChangesSplitAction` push, partial discovery, rebase and missing target | Same action count, destination, disabled state, labels, warning retention, late eligibility and replacement assertions inside the Changes tab wrapper. |
| Saving color, save recovery, dropdown, search, running settings, initial load, right edge, merged settings, linked PR precedence | Same CSS, busy/disabled state, failure recovery, selected branch, filtered choices, placement and submitted values with real split action and HTMX. Keep linked PR new-target, one-click, composer, navigation and rail cases on the page. |
| `AnalyticsContent` and usage fixtures | Retain chart instantiation, hover markers, KPI and evidence links, grouping, dimensions, history, error recovery, stale requests, account identity and reset attempts. The independent sort table supplements installed chart behavior. |
| Spreadsheet, PDF, attachment grid and icons | Render the viewer or attachment subtree. Check first row and growth, neighboring page repaint, latest scale, actual icon and grid geometry. Keep the tool-generated workbook. |
| Streaming math, SVG, HTML, Mermaid and preview cases | Keep real renderer loading, row replacement and identity, detached ownership, lazy tools, multiple previews, pending refresh, gallery and thinking links. Wait for parser completion and retain the math worker promise through the original render and fallback checks. |
| Calendar, searchable menus, channel inbound, panel scroll, mobile title and tooltips | Render the relevant controls. Check repeated keys, modified presses, aggregate empty intervals, filtered selection, inbound state and scroll isolation. Check merged icon order and 20 px dimensions, wrap and overflow at 390 px. Advance the existing clock through hover and hidden-owner deadlines. Keep pointer, focus, dialog and delayed shortcut behavior. |
| Lifecycle, reconnect, pending inputs and alerts | Reuse activated targets with the original browser result or DOM checks. Keep pagination, anchors, in-flight failures, HTMX swaps, reconnect and finalization, current node and pending attachment identity, terminal ordering, focus and copy feedback. |
| Provider account form and modal, message author | Read completed DOM with guarded termination. Retain icon presence, layout, form, sorting and visibility checks. Keep screenshot-dependent runs separate. |
| Incremental rendering and component CDP fixtures | Reuse the process while retaining each report, failure, counter, DOM and geometry assertion. Growth, hydration bounds, full-row work and checkpoint storage move to performance. Functional checkpoint equivalence, rollback, partial control and identity checks stay with components. |
| Workspace switch, task inspector, pane and catalog | Restore the fixture's actual task IDs, wait for the active transcript and both panes when split, then change focus and exercise the original delayed switch. Keep deletion, movement, shortcut, draft, owner, history and reload checks. Observe priority delivery and reconnect snapshot requests. Render fresh dynamic catalog fragments. |
| `LiveTaskMerge` and board updates | Observe startup summaries unless connecting is deliberately held. A distinct comment count proves the held merge got a reconnect summary. Count socket deliveries before advancing the final 500 ms timer window. Retain real HTTP, event ordering, stale action, panel, draft, refresh and duplicate toast checks. |
| Six return parents in two display modes | Hold actual refresh responses through cached frames, hydrate across paint, keep every cycle and assert visibility per return as well as continuity, final answer, loader, pinning, offsets and node identity. |
| Live and model handler workflows | Use the original application, stores, HTTP and socket endpoints, injected runners and result channels. Preserve competing writes, focus, visibility, open cards, navigation and failure rollback. |

Changes since the ancestor include the handler naming migration. After matching old unprefixed handler names, 27 handler, 27 page and one component parent have new names or no direct predecessor. Handler access, permissions, routing, swarm and task-pane cases retain the real server. Branch search, save recovery, inbound and searchable-menu checks use components. Restored card search remains a component. Full channel and project navigation, assignment, keyboard and bulk operations, archive filtering, offline tabs, thread visibility, appearance layout, shortcuts and process cleanup retain their page path. The timing inventory distinguishes exact-name matches from additions.

## Historical matched local benchmark

Measured on the same Intel Mac with macOS 12.7.6, Go 1.27.5 darwin/amd64, Chrome 150.0.7871.125 and `TZ=America/New_York`. The `45c4bc870` baseline ran the existing CI selectors followed sequentially by the five page performance tests and two otherwise unselected component cases. The final run used `make test-ui`. Both recorded `go test -json -count=1` with `-coverpkg=./...` and a temporary handler coverage profile. No concurrent suites or additional runners. Wall times include setup, compilation, browser shutdown and package transitions. These are individual runs, not confidence intervals.

| Level | Parents before → after | Nested before → after | Parent seconds before → after |
| --- | ---: | ---: | ---: |
| Logic | 0 → 9 | 0 → 0 | 0 → 2.93 |
| Components | 158 → 270 | 133 → 190 | 748.84 → 455.74 |
| End to end | 610 → 490 | 666 → 605 | 3989.64 → 2838.56 |
| Performance | 12 → 18 | 0 → 4 | 69.95 → 86.08 |
| Total | 780 → 787 | 799 → 799 | 4808.43 → 3383.31 |

Levels above follow the selectors at each revision. The baseline treats functional handler and page tests as integration. Grouping changes can shift runtime between levels. The package comparison below keeps the original source packages together, including the new checks.

| Sequential package time | Before (s) | After (s) |
| --- | ---: | ---: |
| Handler including coverage | 1184.657 | 861.128 |
| Components including performance and extra baseline cases | 817.596 | 384.198 |
| Pages including logic, fragments and performance | 2813.192 | 2147.959 |
| Combined | 4815.445 | 3393.285 |
| Wall clock | 4908 (81m48s) | 3439 (57m19s) |

Wall time fell by 24m29s or **29.93%**, just below the 30% target. Combined package time fell by 29.53%. During the baseline `MessageAuthorVisibility` produced its DOM but stalled in shutdown. I manually sent SIGTERM to the fixture Chrome and the original assertions passed. Removing its entire 139.31s and 1.42s from the respective wall totals gives **27.91%**. Excluding the provider pair too gives 26.95%. They spent 67.31s on the old launch and dump path versus 3.08s on the guarded path. Do not budget a repeatable speedup from a stuck process.

The first candidate took 62m02s. Swarm expansion and project-tab pane timed out, and a seeded shortcut failed its pending-navigation assertion. The final run included macOS window throttling controls, post-navigation activation and error reporting, and real shortcut drops. All three passed. The original math worker failure (`Promise was collected`) reproduced independently and passed with a retained promise. `NeutralControlFocus` failed on both revisions and independently. In the dark thread view the task resource selector had no solid 1 px neutral outline. The assertion remains unchanged at `control_focus_browser_test.go:75`. `make test-ui` therefore returns a failure.

The baseline had 1570 passes, seven skips and two failures. The final run had 1578 passes, seven skips and one failure. All 780 original parents and 799 nested paths matched once. Seven added parents cost 1.55s. The unchanged optional cases were `ProjectComputerLiveViewer`, `ProjectTabsUnderLoadInChrome`, `ByteWindowMeasurement`, `ConversationLoadingMeasurements`, `LongPDFWindowMeasurements`, performance `MathDiscovery` and `SheetDiscovery`. The browser selectors for the full command, the focused commands together and the CI steps each matched every resulting parent once. Handler coverage was collected and filtered locally. The ordinary unit selector passed in handler, components and pages with browser tests excluded. Linux and native CI were not run.

### Fault checks

Temporary Go overlays changed the inputs to the original and candidate test binaries. No mutation was written into the checkout. Both versions passed the four checks with the overlays absent.

| Fault | Original and replacement signal |
| --- | --- |
| Return red for every `modelChartColor` | Distinct configuration colors fail in the old page fixture and the blank logic target. |
| Return false from workspace `combine` | The original transition table and its blank-target replacement reject the broken pairing. |
| Rename the hidden branch selector attribute | Both the page and Changes fragment time out on the selected-branch-only expectation. |
| Remove the provider icon attribute | Both reject missing shared icon markup. The original process log initially showed only termination. A diagnostic rerun logging the DOM result identified the missing OpenVibely icon. |

These are representative mutation checks. The rest of the comparison uses retained assertions, path matching and real browser outcomes. They do not establish equivalence for every possible fault.

### Remaining costs and approval decisions

| Group (overlaps totals) | Before → after (s) | Why it stays |
| --- | ---: | --- |
| 45 `WorkspaceTab` parents and 74 nested paths | 568.57 → 481.29 | History, owner changes, split focus, offline and delayed events. The three switch parents cost 35.83s after setup changes. |
| Six transcript return parents, 12 variants | 219.23 → 200.58 | Preserve each return, cached paint, live update, earlier loader and reading position. |
| Shared chat resume, 51 nested paths | 117.83 → 85.34 | Cold navigation, history, attachments and selection across conversations. |
| Live merge, 50 scenarios | 120.44 → 78.54 | Real transport, local versus peer effects, response order and deduplication. |
| Changes Explorer and Saved Changes Explorer | 121.58 → 119.21 | Diff rendering, protected controls and layout dominate. Saved alone went from 47.91s to 47.92s. |
| Compact task paging | 58.07 → 55.45 | All six modes and real delays. |
| Chat socket recovery, 11 nested paths | 20.49 → 16.73 | Keep real delivery and recovery alongside the new snapshot table. |
| Lazy renderer, eight cases | 28.52 → 9.74 | Hold requested assets until pending assertions have run. |
| Changes controls, 13 parents | 33.47 → 14.06 | Keep the full interaction matrix in the real fragment. |

**Potential consolidations require approval.** Estimates below are illustrative net savings per run, assuming an extra 0.3s for a small logic table and no loss of transport coverage. They are not measured gains. First inject a fault specific to each path and reject any consolidation that loses detection.

- Four same-delivery merge permutations at around 1s each might save 3.7s. A conflict, cleanup or toast can still depend on the real receiving component.
- Two socket decisions at around 1s each might save 1.7s. Plugin pages, history and send/stop ordering can differ even with the same snapshot comparison.
- Two workspace fallback cases at around 1.7s each might save 3.1s if they have identical owners, focus and persistence. Keep close with and without reload, immediate and delayed hover, and all three transcript returns. The reference fault experiments found stale cache, delayed hover and later visibility failures that simpler variants missed.

**Separate production review.** Investigate the selector's focus styling, measure bulk diff layout and observer work before considering batching, and consider exposing small production entry points for title acceptance, launch selection and transcript preservation. Keep real selection, focus and row identity tests around any future change. No such application, asset or template changes are included here.
