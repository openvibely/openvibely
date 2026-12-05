# Provider management audit

The legacy `/models` GET and mutation refresh responses now render Providers. The old model editor and hosted preset list are not reachable through that settings route. Saved hosted connections remain supported. Tests for the retired model-editor UI, model-list sorting, and model-list pagination were replaced by provider route/form tests; shared card component tests and other collection tests remain.

Discovery persistence checks a credential/endpoint fingerprint inside the same SQLite immediate transaction that updates the catalog and model configurations. Migration 246 supplies a monotonic revision for credential/endpoint and shared OAuth changes, including changes reverted before a response arrives. Error diagnostics use the same guard. A reconnect during an active discovery queues a fresh request instead of dropping it.

Regression coverage:

- Two connections with the same model IDs retain separate configurations and credentials.
- API-key rotation, endpoint changes, OAuth account changes, token reconnects, and credential changes followed by restoration reject stale results and diagnostics.
- A blocked old request followed by reconnect cannot overwrite the cache; the queued request fetches the new catalog.
- Migration preserves global/project defaults, task and chat model IDs, chat preferences, and favorite IDs.
- Catalog disappearance preserves those references and credential routing. Hidden defaults remain available to default resolution and do not disable the composer. A handler regression resolves both an explicit saved selection and a project default to the original Work key while a Personal connection offers the same model; the HTTP settings, default option, and favorites responses retain Work's identity.
- The browser restores a saved hidden account/model by its exact configuration ID instead of selecting another account's matching model.
- The provider form offers the supported providers/authentication/local endpoints, renders separate account cards, retains existing hosted accounts, and offers no hosted preset list.

Validation commands:

- `go test ./web/templates/components ./internal/llm/... ./pkg/anthropic_client ./cmd/server -count=1 -timeout=10m` — passed; the complete components suite includes browser tests (241.660s).
- `go test -race ./internal/handler ./internal/persistence/sqlite -run 'TestProviderReconnectDuringDiscovery|TestProviderDiscoveryFence|TestProviderCatalogAccountIsolation' -count=1` — passed.
- `go test ./... -run '^$'` — passed, compiling all packages and test binaries.
- `make build build-desktop` — passed, including template generation, pinned assets, Swagger, server and desktop binaries. Nonfatal existing Browserslist and macOS deployment-target linker warnings remain.
- `go test ./internal/handler ./internal/service ./internal/persistence/sqlite ./internal/persistence/sqlite/database ./internal/remote ./internal/service/providerdiscovery -count=1 -timeout=9m` — service, SQLite, migrations, remote, and discovery passed. The handler run identified a shared-project browser regression: remote Auto selections were incorrectly qualified as model IDs. Fixed both remote mapping paths and restricted saved-model restoration to explicit model IDs. The complete affected suites are rerun below.
- `go test ./web/templates/components -count=1 -timeout=9m` — passed on final JavaScript (228.739s).
- `go test ./internal/handler ./internal/remote -count=1 -timeout=9m` — passed on final code: full handler suite (340.526s) and remote suite (3.815s), including the shared-project browser regression and runtime account-identity tests.
- After the remote-selection fix, `go test ./... -run '^$'` and `make build build-desktop` were rerun and both passed. No implementation changes followed these final builds.

## Provider response contract follow-up

Live model discovery succeeded with the stored OAuth credentials: OpenAI (two accounts, 12 entries each / 8 visible), Anthropic (14), Gemini personal OAuth (34 raw entries), and OpenVibely (18). Read-only database access was used; credentials were not changed. Sanitized fixtures retain only model metadata. OpenAI account fixtures deliberately retain their different service tiers. API-key credentials for OpenAI/Anthropic/Gemini, Gemini business OAuth, and local servers were unavailable, so no live verification is claimed for those routes.

Changes:

- OpenVibely's original top-level reasoning and temperature fields now populate existing managed capabilities, without applying that schema to unrelated compatible providers. The prior nested representation is still accepted.
- Missing capabilities remain unknown; explicit unsupported/empty capabilities survive JSON persistence. This prevents the cache from falling back to local capabilities that the provider explicitly excluded.
- Anthropic responses without a reasoning default retain the existing model policy instead of silently choosing the first/lowest effort.
- Reviewed response snapshots use the existing `DiscoveredModel` schema for bootstrap fallback: OpenAI OAuth, Anthropic OAuth, Gemini personal OAuth, and OpenVibely. Hidden/internal entries are excluded. API-key/business paths without captured responses retain existing built-in definitions. These snapshots are not account access guarantees and do not replace successful per-account caches.
- Real-response regression tests cover original OpenVibely fields, both OpenAI accounts, application exclusion of ultra reasoning, Anthropic nested capabilities and local defaults, Gemini grouping, cache round trips, snapshot equivalence, and legacy compatible schema isolation. Snapshot update instructions and provenance are in `testdata/README.md`.

Validation on final implementation:

- `go test ./internal/service/providerdiscovery ./internal/models -count=1` — passed.
- `go test -race ./internal/service/providerdiscovery ./internal/models -count=1` — passed.
- `make build build-desktop` — passed; existing nonfatal Browserslist and macOS deployment-target warnings remain.
- Full final run: `go test ./internal/service/providerdiscovery ./internal/models ./internal/service ./internal/llm/... ./internal/persistence/sqlite ./internal/handler ./web/templates/components -count=1 -timeout=9m` — discovery, models, service (240.103s), all LLM packages, SQLite (95.554s), and components (243.532s) passed. Handler failed (362.414s) on four browser tests; the full run is NOT green.
- Baseline comparison: restored the four changed production Go files to HEAD through a temporary Go `-overlay` mapping (without modifying the worktree), then ran the four failed handler tests. All four failures reproduced (7.683s): `TestAllProjectsNavigationInChrome` expects the destination switch to reset to default; `TestPageQueuedMessageLiveCancellationBrowser` and `TestPageSharedHistoryAndSteeringBrowser` observe prompt-index requests bypassing the page adapter; `TestSavedTaskComputerTabStartsBeforeFirstMessage` does not observe its expected startup-failure toast. These are pre-existing validation gaps, not fixed or suppressed in this parser change. The full provider-first goal is not claimed complete by this follow-up.
- Earlier broad runs were superseded/stopped when parser changes were finalized. Only the final full run above is reported as evidence for the final implementation. Final build and race checks ran after the last production change.

## Model-menu reload locking

Returning from Settings now closes and disables the conversation model picker and disables Send until its catalog reload completes. The loading label replaces the selected label temporarily; the exact selected configuration ID remains unchanged. A failed lookup or a response missing that ID keeps the cached options and selection. Destination and attachment updates respect this loading lock. Same-server task draft refreshes also disable both the composer and Details model selectors, retaining their previous list on failure.

Browser regressions cover chat/task refreshes with two accounts offering the same model, disabled controls, refusing to reopen the loading picker, and retaining account identity after lookup failure or omission. Task-draft coverage includes a failed same-server reconnect lookup and the hidden Work-account selection/project default.

Validation:

- Focused model-refresh and task-draft browser/handler tests passed.
- `make build build-desktop` passed on final production code, including template generation. Existing nonfatal toolchain warnings remain.
- `go test ./web/templates/components ./internal/handler -count=1 -timeout=9m`: components passed (244.019s). Handler failed (376.427s) on the four previously recorded browser failures plus a timeout in `TestTaskCompactCachedNavigationInChrome/large=true`. The full handler suite is not green.
- The additional cached-navigation test passed on a focused rerun (`go test ./internal/handler -run '^TestTaskCompactCachedNavigationInChrome$' -count=1 -timeout=2m`); the full-run timeout remains recorded, not treated as a full-suite pass.
- Final focused verbose run passed all eight model-refresh browser scenarios, the hidden-project-default handler test, and the retired-account task-draft browser test; none were skipped.
- `git diff --check` passed.

## Provider selection and legacy authentication follow-up

The Add provider form uses the shared `SearchableSelector` popup (including search, keyboard navigation, Escape handling, and shared menu lifecycle). OpenVibely is first, followed by OpenAI, Anthropic, Gemini, Ollama, LM Studio, vLLM, SGLang, LiteLLM, and Custom endpoint. Hosted presets and mixtures remain absent from new setup; existing connections and integration code remain intact. SGLang and LiteLLM default to ports 30000 and 4000 respectively and use the OpenAI-compatible `/models` discovery path. Custom endpoint supports compatible servers such as llama.cpp without separate model creation.

Compatible discovery now applies saved extra headers, custom OAuth request preparation/signatures, and configured model-array/ID paths. Regression tests verify the actual request signature, token placement, headers, and parsed model metadata. Provider browser tests exercise the shared popup's search/selection/Escape behavior and available options. Handler tests create the new local/proxy connections and verify discovery populates their catalogs.

Focused browser, local/proxy creation, and custom authentication tests passed. Local/proxy tests use controlled responses; no running SGLang/LiteLLM/llama.cpp instance was available for live inference validation. Full suites and build results follow.

- `make build build-desktop` passed after the final production changes (existing nonfatal toolchain warnings remain).
- `go test ./internal/service/providerdiscovery ./internal/llm/customauth ./internal/handler ./web/templates/components ./web/templates -count=1 -timeout=9m`: discovery, customauth, and components passed. Handler failed only on the four previously recorded tests: `TestAllProjectsNavigationInChrome`, `TestPageQueuedMessageLiveCancellationBrowser`, `TestPageSharedHistoryAndSteeringBrowser`, and `TestSavedTaskComputerTabStartsBeforeFirstMessage`. This is not a green full handler run. The template root package has no test files.
- `git diff --check` passed. No stored credentials were read or changed for this follow-up.

## Destination switch during model-menu reload

An obsolete model-catalog request now releases its Send lock using the current destination's pending flags, even when the destination changed during loading. It leaves the current picker, model selection, and options untouched. Send stays disabled if the new destination is still loading and is enabled if it is ready.

Browser regressions exercise both completion orders across the existing eight chat/task refresh scenarios with separate account selections.

- `go test ./web/templates/components -run TestBrowserFunctional_ModelRefreshLoadsEffectivePreferences -count=1 -timeout=2m` passed (6.267s).
- `go test ./web/templates/components -count=1 -timeout=9m` passed (242.862s).
- `make build build-desktop` passed; existing nonfatal toolchain warnings remain.
- `git diff --check` passed.

The handler suite was not rerun for this isolated JavaScript fix; its previously recorded failures remain unresolved. The separate audit finding about provider-card account headings is not addressed by this change.

## Provider-card account headings

Provider cards now render the saved account name in a span beside the icon, rather than passing it as unused icon children. The regression inspects rendered h3 text for two OpenAI accounts, including HTML-special characters; it does not rely on names appearing in form attributes.

- `go test ./web/templates/pages -run '^TestProviderCardHeadingsShowDistinctAccountNames$' -count=1 -timeout=30s` passed (0.401s).
- `make build build-desktop` passed, including template regeneration (existing nonfatal warnings remain).
- `go test ./web/templates/pages -count=1 -timeout=9m` failed and timed out at 540.292s. Reported failures: AccountUsageRail, ChangesExplorer, SavedChangesExplorer, DraftCatalogReconnect, five ModelsContent tests (OpenAICompatibleDiscoveryCancelsStaleRequest, CardsCarryOnlyBoundedListData, ModelCardsShowEffectiveSettings, MixtureEditHydratesSavedReferenceOrderLazily, KeepsRetiredConfigurationWithError), PopoverCompatibility, SettingsNavigation, SettingsClosesConversationModelPicker, SettingsRefreshesConversationModels, NewTaskAllProjectsDestinations, and NewTaskLocalCatalogTabMapping. NewTaskModelsRecoverWithUnchangedDestination was running at timeout. This broad suite is not green; these failures were not baseline-compared or fixed in this narrow heading change.
- `git diff --check` passed.

## Legacy custom OAuth credential ownership

Legacy custom OAuth connections without an oauth_connections record now resolve credentials, client settings, and revision from their provider's anchor configuration. Reconnects, token rotation, reauthentication flags, and refresh leases resolve to that same owner while preserving each model's selection ID. Discovery no longer clones token/client-secret/state values into new siblings. Migration 247 removes existing sibling copies without changing model IDs, defaults, favorites, task/chat references, or unrelated accounts; rollback restores current owner credentials for older code.

Regression coverage verifies two discovered models using a reconnected token in actual adapter HTTP requests; refreshed credentials and reconnect state reaching siblings; stale revision and discovery saves being rejected; shared refresh-lease contention; another account retaining its credentials; and migration preservation of saved selections.

Validation on this follow-up:

- `go test ./internal/persistence/sqlite ./internal/persistence/sqlite/database ./internal/llm/openai_compatible ./internal/llm/customauth ./internal/service/providerdiscovery -count=1 -timeout=9m` passed (SQLite 74.250s, migrations 91.347s).
- The full `internal/llm/openai_compatible` suite was rerun after adding/finalizing the HTTP regression and passed (0.657s). Its first regression run exposed a fixture-selection mistake; that test was corrected to select only the new connection and use its configured transport.
- Focused race tests for credential ownership, adapter requests, and OAuth account-change protection passed in SQLite and the compatible adapter.
- `make build build-desktop` passed; existing nonfatal toolchain warnings remain.
- `git diff --check` passed. No stored user credentials were accessed or changed.

Previously recorded handler/page failures were not rerun or resolved by this storage/authentication fix; this does not claim the full provider-first goal is validated.

## Default selection without credential copies

All default-only handlers now call an atomic SetDefault operation that validates the target and changes only default flags/timestamps. It does not hydrate or rewrite credentials, OAuth revision, or other model settings. Generic saves of custom OAuth children strip shared token/client-secret/state fields and keep the child revision empty, including when saving a hydrated record after its owner's token rotates. Model IDs and credential owners remain unchanged.

Regression coverage checks raw child credential columns after default selection and generic saves, unchanged owner discovery fingerprint/revision, retention of the default after a missing-target error, current credentials after token rotation, and the provider-card default HTTP route.

- Full SQLite suite passed (74.200s); full OpenAI-compatible and discovery suites passed (0.605s / 0.130s).
- Initial full remote suite flagged SetDefault as unclassified. Added it to the write-operation classification test; reran the full remote suite successfully (3.670s). It remains excluded from remote read permissions.
- Focused handler default/provider/owner-action tests passed (0.929s), including the new provider default regression.
- Focused custom OAuth storage race tests passed (13.279s).
- `make build build-desktop` passed (existing nonfatal linker/toolchain warnings).
- `git diff --check` passed. No stored user credentials were accessed.

The previously recorded full handler/page failures and timeout were not rerun or resolved in this narrow fix; these results do not claim the complete branch is green.
