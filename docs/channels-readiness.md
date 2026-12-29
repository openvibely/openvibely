# Channels 1–6 integration review

**Hold for manual review.** Local `main` and the starting worktree both resolved to `30a68ef19e0c6a9deff52dcf41eca3300a2ccf41`. Task 5 (`165c480fe118c97e6bd4e5658cf950f3`) and Task 6 (`38f9748515d9a191f1a3157b91842bc5`) were marked merged. The ancestry check included the incoming queue, deleted Slack file and oversized Telegram fixes (`5be514b56`, `1108ba0d8`, `3c3db9282`), GitHub selection corrections (`093511db0`, `f77f4c18e`) and managed Email changes (`3713f7c7a`, `d0cd3a73e`). The consolidated migration head is 278. Task 3a stays deferred. No merge, rollout or deployment was performed.

## What changed

| Reproduced failure | Checked result after correction |
| --- | --- |
| Bot import counted a virtual workspace, granted a pending mapping with login off, or transferred older work to a reassigned sender | Only real projects participate. Pending and ambiguous mappings stay inactive with login on or off. Recorded authors and provenance must agree with the current binding. |
| Pausing an X or Email default silently sent through another account | Implicit sends stop. Explicit selection of another eligible account still works. Clearing the default permits a sole enabled assignment. |
| Discord pre-send timeouts and throttling blocked work | Channel and thread lookups and rechecks retry before any write and honor a 300-second rate limit. HTTP 400, 401, 403, missing destinations and wrong guilds block delivery. |
| GitHub selection accepted conflicting repository metadata from a simulated HTTP 200 | Conflicting `full_name` or `html_url` is rejected. Case variants pass. Same-owner PAT rotation and default changes preserve the selected Git, issue, PR and automation identity. |
| Request logs exposed the inbound webhook path token | The route is masked even on an unmatched trailing slash. The synthetic body, header secret, OAuth code and state were absent. Nested Telegram error redaction passed. External proxy logs were outside the test. |
| Email bulk controls covered the account header, long names overflowed cards and dialogs, and queue POSTs raised exceptions | Checked 320, 375, 768 and 1280 px in Chrome. Retry with stale state, Refresh and Dismiss complete without uncaught errors. |

Two old expectations conflicted with the current decisions. The selection fixture now checks denial with the paused default and successful resolution after clearing it. The legacy Email fixture checks directory visibility to its owner, isolation from other organizations and absence from the managed page. Legacy directory edits cannot grant managed mailbox access.

## Evidence and limits

- Clean installs and a version 262 SQLite fixture passed two migration passes, integrity and foreign key checks. A `VACUUM INTO` snapshot restored to a fresh path at 262 and upgraded again. The managed snapshot preserved checkpoint 93, topic 7, the home target, policies, audit data, a pending approval and a queued reply. A competing owner was refused, then the expired owner was fenced. See [setup, cutover and rollback](channels-setup-and-recovery.md).
- Numeric ID `77` for `@jimbob` was distinct from another ID with the same display name. Tests covered independent list and mode inheritance, Off and explicit empty lists, stale saves, verified Run as, membership revocation, project boundaries, rejection, changed approvals and replay. The Chrome fixture used 24 accounts, hidden selections, pagination, filters, resets, drafts across tabs, Save and Cancel.
- Bot intake covered zero, one and two eligible projects, denied replay, duplicates, ordering, independent conversations, changed assignments, restart, retry, dismissal, lease loss and original reply routing. GitHub App and PAT, Slack scopes, Discord servers, Telegram polling and topics, X grant recovery, refresh and fallback, signed Email, shared mailboxes, webhook authentication and task defaults used local fixtures.
- The comparison used the current shell with the unchanged legacy Slack and pinned card blocks checked against `fd08060a3`. The heading and pinned card matched. The managed Slack card gained 4 px for identity. Permissions retained the mockup hierarchy with native navigation and two-column mobile fields. The comparison covered the local browser shell. Historical binaries and physical mobile devices were outside its scope.
- **Product decisions** — Managed Email on the baseline lacks the old **Skip incoming attachments** and **Mark existing unread messages seen on start** controls. Shared native account cards do not participate in legacy bulk Delete. Confirm the intended behavior before release, including unread-mail and cross-project effects. These controls were not changed here.
- **Replay boundary** — Repeated provider event IDs and queued deliveries were deduplicated in the tested paths. `TestWebhookInbound_DuplicatePayloadCreatesSecondTask` explicitly accepts two identical webhook POSTs as two tasks. Do not assume generic webhook retries are idempotent. A broader guarantee requires a product decision on event identity.
- Tests used synthetic credentials and disposable stores. Bot load starts at the managed gateway handoff. X uses a simulated HTTP transport. Restarts replace managers and leases in process. No live OAuth, gateway, DNS, mailbox, provider pricing or quota behavior, process crash, production restore or old-binary rollback was validated.

## Workload

`TestCh7LoadSharedApp` opens 100 distinct X accounts on one app with eight startup slots. It stalls one lookup, submits allowed and denied events with replay, drops the shared stream, overlaps catch-up with incoming events, injects a timeout and HTTP 503, then runs competing delivery passes with an app 429 and an uncertain write. Six bot connections (two per provider) each receive 16 events twice across four threads and one transient failure. The manager restarts and replays work. Finally 100 simultaneous reads contend for seven budget units.

Three final non-race runs passed in 23.279 s total alongside other tests. The timings reflect local contention from the full suite.

| Measurement | Observed per run |
| --- | --- |
| Startup to 100 receivers / 99 ready while one stalled | 182–254 ms / 172–242 ms, 201 startup calls |
| Go heap after GC / goroutines, before and after X startup | +480–644 kB / 3 → 204 |
| Initial 300 frames to checkpoints / reconnect and catch-up | 0.772–1.360 s / 1.255–1.312 s |
| Bot queue lag from submission to handoff | p50 1.37–1.48 s, p95 1.59–2.41 s, worst 3.37 s |
| Bot replay | 192 submissions, 102 attempts, 6 retries, 96 effects |
| X queue after throttle reset | 325–395 ms, 2 retry states, 101 POST attempts, 100 expected writes. One unknown result stayed quarantined after restart. |
| X totals | 300 intake effects, 804 simulated calls including 300 polls, then 7 budget calls and 93 local refusals. Final usage 1,211 of 1,211 fixture units. |

Zero unintended sends, duplicate effects or wrong-account deliveries were observed in the three runs. A concurrent race run exposed missing heartbeat renewal in the simulated gateways at 30 s. The fixture now renews leases every 10 s like the manager and fails if ownership is lost. No delivery assertions or time limits were relaxed.

## Test results

Counts are top-level Go tests. The runs overlap. The first provider-focused baseline passed 1,223 tests across eight packages. The final filter also includes the new regressions and more existing permission and routing tests.

| Run | Result |
| --- | --- |
| Combined focused tests | 1,301 passed across eight packages, zero skipped |
| Chrome selection | 24 passed, zero skipped. All six new browser fixtures also passed three consecutive runs. |
| Targeted Go race | 98 passed across six packages, zero skipped, no race reports. The 100-account test passed in 123.32 s. |
| Full Go suite | 10,514 passed, 18 failed, 32 skipped across 121 packages. Two failures passed on isolated rerun. The other 16 also failed on the baseline. |

The first `./...` attempts hit the package or runner time limit. The split run used the same production tree. The heartbeat-only fixture adjustment was separately verified with the repeated load and race commands. The split test names were compared with `go test -list '^Test'` for the handler, service, pages and components packages. After the runner stopped during components, the 57 names without a final result were run separately.

### Remaining failures

These failures were also reproduced in a clean `git archive` of the starting commit. The review left unrelated code and expectations unchanged.

| Area | Failures on the baseline and combined tree |
| --- | --- |
| Persistence and usage | `TestApplicationTestsUsePersistenceBoundary` reports a SQLite import in `project_computer_remote_test.go`. `TestTaskSettingsPreserveConcurrentGitEdits` reports a missing project. `TestSharedUsageReconnectStateAndRecovery` times out waiting for usage. |
| Navigation | `TestAllProjectsDesktopRestoresSavedLocationInChrome` and `TestRemoteTextLinksGetServerOnClickInChrome` receive URLs with `ov_org=default`. Both `TestTask{Lazy,Compact}CachedNavigationInChrome` cases time out on preview. The three `TestTaskProjectReturnIgnoresLate{Fragment,HTTPFragment,Poll}InChrome` cases fail on project refresh. |
| Other UI | `TestChatInputForm_MobileControlsStayContained` expects a nested composer form. `TestBrowserFunctional_PromptHistory` timed out in the split run. The earlier full run and baseline reported styling differences. `TestBrowserFunctional_TaskDetailPropertyEditors` times out on alignment. |
| Other UI and navigation | `TestBrowserFunctional_WorkspaceTabLastVisitedFromProject` fails intermittently on cached previews. `TestTaskChangesWorktreeContent_SettingsUseTopLayerPopover` expects different popover markup. `TestBrowserFunctional_MessageAuthorVisibility` exits with status 2. |

`TestProviderModalBrowserLayout` and `TestProvidersBrowserAccountForm` timed out in the split run and passed when rerun together on the combined tree. Both exercise model provider settings. The split totals include their initial failures.

<details>
<summary>32 skipped tests and four skipped subtests</summary>

- `TestAutomaticPackagedUpdateE2E`
- `TestAutomationDispatchDrainMeasurement`
- `TestBrowserFunctional_ConversationLoadingMeasurements`
- `TestBrowserPerformance_ByteWindowMeasurement`
- `TestBrowserPerformance_LongPDFWindowMeasurements`
- `TestBrowserPerformance_MathDiscovery`
- `TestBrowserPerformance_SheetDiscovery`
- `TestCheckpointFollowupMock`
- `TestChromeLinuxPrivateKeyringBus`
- `TestChromeScratchSocketPath`
- `TestHistoryLoadingHarness`
- `TestIncrementalDisplayExperiment`
- `TestMacOfficeBundleAcceptance`
- `TestNativeComposerFileDropsInWails`
- `TestNativeDesktopNavigation`
- `TestNativeDesktopTaskListAlignment`
- `TestNativePanelScrollIsolationInWails`
- `TestNativeWindowsStorageIsolation`
- `TestOfficePackageAcceptance`
- `TestPackagedUpdateE2E`
- `TestPaperworksLocalExecutionIntegration`
- `TestPluginNativeWebKitAssets`
- `TestProjectComputerDockerMediaCodecs`
- `TestProjectComputerLiveViewer`
- `TestProjectComputerLocalDockerLifecycle`
- `TestProjectComputerTaskDesktopsLive`
- `TestProjectTabsUnderLoadInChrome`
- `TestSend_OAuthGPT56Live`
- `TestStreamMemoryDiagnostic`
- `TestTaskNativeWheelPagingInWails`
- `TestVideoThumbnailFFmpeg`
- `Test_cancelOpenAIOAuthCallbackServer`

`TestCheckpointResumeLoadsOnlyUncoveredReplay` skipped `native-covered` and `native-suffix` for both `openai_compatible` and `ollama`.

</details>

## Reproduction

The runs used Go 1.27.5 on macOS arm64, local Chrome, Node 24.18.0 and cached dependencies. From the repository root, use isolated, disposable test storage and simulated providers only. This Zsh helper mirrors the clean environment. For baseline comparisons, extract `git archive 30a68ef19` into an empty temporary directory and run the same helper there with the affected package and `-run` filter. Keep live integration switches and credentials unset.

```zsh
isolated_channels() {
  local home
  home=$(mktemp -d) || return 1
  home=${home:A}
  mkdir "$home/tmp" || return 1
  env -i PATH="$(go env GOROOT)/bin:$(dirname "$(command -v node)"):/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin" \
    HOME="$home" TMPDIR="$home/tmp/" GOMAXPROCS=4 GOTOOLCHAIN=local GOPROXY=off \
    GOROOT="$(go env GOROOT)" GOCACHE="$(go env GOCACHE)" GOMODCACHE="$(go env GOMODCACHE)" \
    GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0 NO_PROXY=localhost,127.0.0.1,::1 \
    HTTP_PROXY=http://127.0.0.1:1 HTTPS_PROXY=http://127.0.0.1:1 "$@"
}
backend=(./internal/{channel,service,handler,persistence/sqlite,persistence/sqlite/database,server})
isolated_channels go test -json $backend ./internal/service/authz ./web/templates/pages -count=1 -timeout 10m \
  -run 'Ch7|BotInstallations|BotRetry|LegacySender|RequestLogger|ProjectSelection|SenderSelection|Permission|Channel|Slack|Discord|Telegram|Email|Github|GitHub|^TestX|Webhook|RuntimeToolPermission|SettingsNavigation|Inbound|Mailbox|Redact'
isolated_channels go test -json ./web/templates/pages ./internal/handler ./web/templates/layout -count=1 \
  -run 'Ch7Browser|Channel.*Browser|BotInstallationsBrowser|BotInstallationPermissionsBrowser|EmailPermissionSenderBrowser|CardPaginationProductionBrowser|LiveTransport|XChannels.*Chrome|^TestBrowserFunctional_(ChannelInbound|ChannelConfigDismissal|XDesktopOAuth|NativeChannels|GitHubProjectSelection|SettingsNavigation)$'
isolated_channels go test -race -json $backend -count=1 -timeout 10m \
  -run 'Ch7|^Test(Channel(Hundred|Delivery|Discord|Managed|Shared|Inbound|Permission|Background|Reload)|Bot(Installations|Retry)|X(Refresh|GrantKey|AccountsDurable|StreamDenied|RotateShared)|RequestLogger|NativeChannel|Email(Shared|Signed)|GitHubNamed|TelegramHTTP|SafeTelegram|SlackInstallation|DiscordInstallation|TelegramInstallation)'
isolated_channels go test ./internal/service -run '^TestCh7Load' -count=3 -v -timeout=3m
isolated_channels go test -json -p 6 ./... -timeout 9m
# Split long packages for the final full run. These three groups are disjoint.
long=(./internal/handler ./internal/service ./web/templates/pages)
isolated_channels go test -json -p 4 -timeout 9m $(isolated_channels go list ./... | grep -Ev '/(internal/(handler|service)|web/templates/pages)$')
isolated_channels go test -json -timeout 9m -skip '^Test([L-Z]|BrowserFunctional_[L-Z])' $long
isolated_channels go test -json -timeout 9m -run '^Test([L-S]|BrowserFunctional_[L-S])' $long
isolated_channels go test -json -timeout 9m -run '^Test([T-Z]|BrowserFunctional_[T-Z])' $long
```
