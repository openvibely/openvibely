# UI tests

Choose the smallest test that catches the regression. Extend an existing case when possible. Keep Go tests beside the code they exercise. The assertions determine the level, regardless of package.

| Level | Go test prefix | Use when checking |
| --- | --- | --- |
| JavaScript logic | `TestBrowserLogic_` | Shipped JavaScript decisions such as stale-response rejection. Use table cases in a blank Chrome target in `web/templates/pages`. |
| Component | `TestBrowserComponent_` | One control or panel needs real layout, events or HTMX swaps. Render the smallest production fragment with its required CSS and scripts. |
| E2E | `TestBrowserFunctional_` | Correctness depends on integration across components, navigation, persistence or live server events. Exercise the real workflow. |
| Performance | `TestBrowserPerformance_` | An explicit time, resource or work budget, such as DOM writes as a list grows. A timeout alone doesn't qualify. |

Reuse the Go/Chrome harness with isolated contexts. Seed unrelated prerequisites and wait for observable events. Preserve timing windows that catch delayed regressions.

Run the affected tests first. `make test-ui` runs all four suites sequentially. See `docs/ui-tests.md` for focused commands. If the branch lacks `scripts/test-ui.sh`, use the prefixes its CI workflow selects so new tests actually run.
