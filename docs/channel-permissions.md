# Channel permissions backend

Task 2 starts at `d201e4774` after the Channels 1/7 review and merge. It uses the [connection manager and grant revisions](channel-infrastructure.md) and adds SQLite migration 268. No provider is automatically converted. The server installs `stores.ChannelConnections.Authorize` on the shared router. Protocol factories and credential verification remain provider work. Keep incomplete controls unavailable.

## Task 4 — settings request contract

`GET /channels/permissions?project_id=P&provider=x` returns an array of snapshots. Repeat `provider` to load multiple providers in one transaction. Supply a concrete project. Project managers see and edit only accounts they are authorized to manage. Provider defaults are read-only unless `can_edit_defaults` is true, which requires authority over every active managed assignment. A bulk edit containing an unauthorized account fails in full. A provider without managed assignments remains on its existing settings page. Credentials, private config, and unassigned accounts are excluded.

* `operations` lists the adapter operations and target kinds. `fields` gives exact field names, supported `modes` and `list` support. Render only these options. Actions start at `off`, inbound starts at `off` and outbound starts at `list` with no recipients. System acknowledgements, reads, branch and PR work and feedback forwarding have no standalone Ask option. Webhook admission uses `off` or `enabled` alongside independent endpoint enablement.
* `defaults[field]` and `accounts[].values[field]` contain `mode`, `members`, `count`, `inherits_mode` and `inherits_list`. Non-list fields have `members: null`. Use the source booleans even for matching values and empty or inactive lists. Account rows carry `id`, `name`, `enabled`, `revision`, `assignment` and `custom`.
* `total`, `custom` and `filters[field]` describe the whole authorized set. Each filter contains `modes` counts, `custom_mode` and `custom_list`. Use the complete account array to select eligible IDs across pages. `changed_ids`, `changed_accounts` and `changed_provider` count direct changes once per row. The empty ID denotes the provider.
* `revision` increments once per changed provider document. Echo `version` unchanged. It covers the project, provider revision all active connection and assignment revisions, and current verified Run as mappings. Conflicts are provider-wide, including concurrent changes to another account. Retain drafts on HTTP 409 and reload the named provider. Invalid edits return 400 and unavailable or unauthorized scopes return 403.

`POST /channels/permissions?project_id=P` accepts JSON. Set `preview` to true for validation and effective values without writing. Omit it or set it to false for one atomic save across providers. Cancel discards local drafts. A preview keeps the original version.

```json
{
  "preview": true,
  "changes": [{
    "provider": "x",
    "version": "<version from GET>",
    "edits": [
      {"ids":[""],"field":"actions.send","op":"mode","mode":"ask"},
      {"ids":["a","b"],"field":"inbound.sender","op":"add","members":[{"id":"42"}]},
      {"ids":["a"],"field":"outbound.account","op":"replace","members":[]}
    ]
  }]
}
```

Edits apply in submitted order. `mode` changes only the mode. `add`, `remove` and `replace` take `members` arrays. Submit IDs alone for removal. Duplicate Add and missing Remove preserve inheritance. Replace is explicit even when matching the default. A multi-account Replace over existing entries requires `confirm: true`. `reset_list` clears only the list override. `defaults` clears both overrides on one field. Run as is resolved on the server. A supplied `run_as` must match the verified principal. Settings never change identity bindings or grant approval. Draft target tests accept `target_connection_id`.

## Task 3 — native adapter contract

* Register the verified installation on the shared manager and use `Receive` for authenticated events. Populate `ChannelConnections.RecordMember(ctx, origin, field, member, revoke)` only from trusted adapter discovery and current identity checks. Use the exact project, connection, grant, configuration revision and stable native ID. For `inbound.sender` supply the verified `RunAs` user. Other list fields take native IDs without a principal. Revoke removed bindings and refresh after rotation. A settings request cannot create a directory entry. Default list entries must be verified on every installation inheriting that list, regardless of mode. Adding entries requires at least one inheriting installation. Resetting a custom list to defaults verifies the inherited entries on that installation.
* The current X capability set is `ingest`, `send`, `reply` and `ack` for `account`. `inbound.sender` checks the author, `inbound.account` checks the event route, and `outbound.account` checks the resolved target. Supply a stable route when distinct from the conversation. `Origin.AdmissionTarget` preserves that route when replying. Extend `Capabilities`, `Fields` and `Document.Evaluate` together for new operations and test each before exposure. Attach only immutable media references to `Action.Media`. Continue enforcing provider eligibility, identity, budgets and rate limits in the adapter.
* Direct sends, tests and tools use the router. Delayed work uses immutable origins and the existing delivery queue. System `ack` is restricted to the original conversation and parent. DM sends require both the applicable action and `actions.dm`. Slack `D` conversation IDs use DM permissions even when stored as channels. For list access, verify the exact conversation ID under `outbound.user`. Telegram direct topics use `chat:topic`. The manager checks current policy after waits. A pending review makes no provider write and is excluded from automatic retries.
* Managed Discord runtimes must implement `channel.DiscordDestinationResolver` for channel IDs and `channel.DiscordThreadResolver` for threaded sends. The manager resolves a one-to-one DM to its recipient before policy checks, review and delivery. For managed publications, approval records the verified DM recipient alongside the saved conversation ID. Retry and delivery must resolve the same recipient. Group DMs and unverifiable channels are blocked. For incoming Discord threads, set `Event.Route` to the parent channel ID, `Origin.Conversation` to the thread ID and `Origin.Parent` to the original message ID. Replies and acknowledgements verify the thread parent and apply both channel lists to that parent before sending into the thread. Embed `service.DiscordThreadLookup` with the sending account’s session. The manager blocks missing or failed lookups and parent mismatches before final authorization.
* Managed GitHub uses a project-bound repo, verified web host as installation scope and lower-case `host/owner/repo` destination. `Action.Subject` names the provider method and `Body` holds its JSON arguments. `Result.Data` carries the typed JSON response. Existing GitHub actor, task, repository and credential checks remain necessary. An unavailable managed adapter must never use a singleton token.

## Alerts and upgrades

Migration 268 adds `channel_permissions`, `channel_permission_audit`, `channel_verified_members` and `channel_reviews`. Missing per-account components inherit. An empty JSON array is an explicit override. Audits store the actor, provider, revision, affected IDs and field names without message or credential content. Legacy inventory and settings stay intact. A managed assignment starts denied until configured. Revocation keeps the assignment tombstone. Down migration refuses to discard a saved policy. Back up before a real upgrade and pause converted providers if the old server cannot enforce policy.

Ask creates a pending project Alert with an immutable action, account and grant identity, actor, destination, content, media, policy revision and 24-hour expiry. Only a human Alerts decision with current project management rights can release it. Generic agent decisions and implementation claims cannot consume these alerts. Approval dispatches the saved action once. Requester and reviewer rights, expiry, payload, current policy and installation are checked again before the write. Consumption records `unknown` before external dispatch. An interrupted or uncertain write requires manual reconciliation. Approved publications retain their own Alerts workflow and worker claim. The reviewed version binds the managed policy revision. The worker rechecks the exact payload, current automation, both principals and the claim before dispatch.

For automated GitHub issues, `CreateIssue` with `EnsureLabels: true` instructs the managed adapter to provision missing labels and create the labeled issue under one approval. Ask releases the temporary duplicate reservation. Approval checks for duplicates again and records dispatch in the same transaction that consumes the review. A successful `CreateIssue` adapter response must include the issue number and applied labels in `Result.Data` so the automation can record the issue and reuse it on retry.

Fixture coverage includes `TestAutomationGitHubIssueCreationChannelReview`, `TestChannelUpgrade268`, `TestChannelPermissionChanges`, `TestChannelPermissionsHTTP`, `TestChannelReviewRevocationAndReplay`, `TestChannelPermissionDispatch`, `TestChannelPermissionLegacyRecipientCutover` and `TestChannelPermissionPublication`. Use fake runtimes for provider conversions. No live provider or production database is required.
