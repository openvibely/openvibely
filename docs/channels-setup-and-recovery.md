# Channels setup and recovery

## Connect a project

1. Select a specific project and open **Channels → Connections**. Use **Add Channel** for a new identity. Give each connection a distinct name, especially when two tokens belong to the same person. Check the workspace, account ID, mailbox address or installation before saving. Protect app secrets, tokens, private keys and webhook URLs like passwords.
2. Assign only the intended projects. For a shared receiving account, an event can start work in **each** eligible project. Check sender and destination rules separately in every project before enabling intake. Multiple project assignments can also result in multiple legitimate replies.
3. Choose the project default for unqualified sends, or specify a connection. A paused default blocks implicit sends. With no default and just one enabled assignment, that account can be selected implicitly. Confirm the account before clearing a default. Existing replies keep their original connection and conversation, including the thread or topic.
4. Open **Channels → Permissions** for the same project. Review all three tabs below. Check the unsaved count and choose **Save**. **Cancel** discards drafts. If another editor saves first, reload and review the current rules before reapplying your changes.
5. Test with a separate low-privilege account and a private destination. Check both an allowed and a denied sender. A successful credential test alone cannot establish that incoming events, task creation or replies work. A live test message can start work, cause a send or incur charges.

## Decide who can do what

| Tab | What to check |
| --- | --- |
| **Inbound** | Edit sender access here. Check **Senders** and any separate account, chat, channel or endpoint rule. Use **Off** to stop access, **Access list** to restrict it, and **Allow all** only when every eligible sender should be trusted. Verification alone grants no access. |
| **Actions** | **Off** blocks the action. **Ask** requires approval of the specific request. **Allow** permits it subject to the other checks. Available choices vary by action. Check replies, direct messages and original posts separately. |
| **Outbound** | Limit which destinations each account can reach. Saving a home, alias or topic in **Outbound Message Targets** supplies an address. Check action and destination permissions before relying on direct, scheduled or automatic sends. |

**Run as** determines whose authority incoming work uses. With login enabled, choose an active user with the required access in the receiving project. Review membership after personnel changes. Missing, revoked or ambiguous identity mappings must be resolved before allowing work. Review requests against the exact connection, recipient, content and action. Reject anything unexpected. A changed action needs fresh authorization. Avoid resubmitting an approved request after a timeout.

### Inheritance and bulk edits

**Defaults** applies to a provider in this project. **Accounts** shows exceptions. The mode and list inherit independently. An explicit empty list is an exception. Changing just a list leaves **Off** intact. Reset only the mode or only the list to resume inheriting that part.

For example, to admit only `@jimbob` for X mentions, verify the numeric ID on each receiving connection and check the Run as binding. Under **Inbound → Defaults → X**, set **Senders** to **Access list** with that one ID. Check the separate **Account** rule on each receiver. An account with its own list or mode keeps that exception. To enforce one rule everywhere, review those exceptions and explicitly restore both defaults on the intended accounts. Check the effective result before saving. A matching display name with another ID does not qualify.

Search and filter before selecting. The header checkbox selects matching accounts across pages. Review the selected and eligible counts, including selections outside the current page. Clear the selection before starting another edit. Check the **Actions** and **Outbound** tabs separately before enabling replies.

## Provider checklist

- **[Slack](slack-channels-setup.md)** — Check the workspace, Socket Mode app token and bot scopes for each installation. Reinstall when scopes change and reconnect the existing card. Verify workspace-specific sender and channel IDs.
- **[Discord](discord-channels-setup.md)** — Check bot identity, intents, server membership and channel access. Verify numeric IDs and the parent channel of each thread. A single bot can operate in several servers.
- **[Telegram](telegram-channels-setup.md)** — Use one poller per bot. Check the numeric sender, chat ID and optional topic separately. Keep the saved update position during recovery.
- **[X](x-channel-setup.md)** — Reauthorize OAuth 1.0a accounts using OAuth 2.0. Confirm consent, scopes, account identity, mention intake, app bearer for streaming and polling costs. Set limits on both the shared app and the individual accounts. A shared app limit can pause requests for every account using it.
- **[Email](email-channels-setup.md)** — Legacy Email requires manual setup. Use a dedicated mailbox, inspect unread mail before connecting and configure IMAP, SMTP, polling and completion replies for each address. Check signature verification and Run as for authenticated intake. Review every receiving project.
- **[GitHub](github-channels-setup.md)** — Choose a named PAT or App installation explicitly in Create Project or Edit Project. A new default affects new projects only. Check the repository host and owner/name, token ownership and automation identity. If the repository has moved, verify its current URL and update the project explicitly.
- **Webhooks** — Choose the receiving project and review the generated URL, secret, Run as user and task defaults, including any automatic Git actions. Check endpoint status and **Inbound** permission separately. Send the secret in `X-Webhook-Secret` or sign the exact request body with HMAC-SHA256 and send `X-Hub-Signature-256` with `sha256=` followed by the hexadecimal digest. Use HTTPS. Update the caller after rotating the secret. Keep URLs and secrets out of logs, including reverse proxy logs. Each accepted POST creates a task, even when the payload matches an earlier one. Check for the first task before retrying a timed-out request.

## Delete multiple connections

Open **Channels → Connections** in a specific project or **All Projects**. In All Projects, organization admins can select GitHub, Slack, Discord, Telegram, Email, X and webhooks from different projects in one batch. A shared account appears once. Personal GitHub connections are visible only to their owner. On a small screen, tap **Select** first. Check the cards you want to remove, choose **Delete selected**, read the confirmation and confirm. The header checkbox selects all eligible loaded cards. Review the count before confirming.

**Deleting a shared connection affects all assigned projects.** To stop using it in just one project, edit the connection, clear **Assign to current project** and save. Use **Disable** to pause a connection you intend to resume. Check repository selections, saved destinations, pending work and schedules before deleting an account. Select a replacement explicitly where needed.

Deleting a Slack, Discord or Telegram connection dismisses pending, in-progress and failed incoming messages across all assigned projects. It clears their contents from the queue and keeps event IDs to prevent duplicates. Review **Failed Messages** before deleting the connection.

If a selected connection changed, refresh and check the selection again. A stale connection or missing webhook cancels the entire local deletion. Local accounts, including X, and local webhooks are removed together. Revoking access on X and deleting remote webhooks happen separately. If X reports a cleanup failure, verify subscriptions and revoke app access on X. After a partial failure, check what remains before retrying. Removing a local connection does not guarantee that the provider revoked its token.

## Recover a connection or message

- **Pause first** if the identity, destination or permissions look wrong. Check all projects sharing the connection before disabling or disconnecting it. Edit or reconnect the original card with the same account. Recheck identities, Run as, assignments, grants, default and queue before resuming. Use a new connection for a different provider identity.
- **Missing encryption key** — Stop the service and restore the matching private key from the same backup. Managed mailboxes and bots use `mail-grant.key` in the application data directory. X uses `x-grant.key` or the original `OV_X_GRANT_KEY`. A newly generated key cannot read old grants. Keep access limited to the service owner. If recovery is impossible, keep the account disabled until its owner can reauthorize and review it.
- **Failed Messages** — Refresh and check project, account, reason, attempt count and next attempt. Correct the underlying issue first. Use **Retry** when offered and **Dismiss** only when intentionally abandoning the message. Refresh after a conflict. A transient failure can delay that conversation. A permanently deleted Slack file or oversized Telegram attachment should let later messages continue. A later permission grant does not replay denied bot messages.
- **Unknown outgoing result** — Check the original account's provider history and delivery records for that recipient and time. Preserve evidence of any partial delivery. Keep the item stopped while uncertain. Reconcile approvals and any external effects before deciding whether a new request is safe. Never switch accounts to clear a backlog.

## Cutover and rollback

Use a maintenance window. The procedure below describes a manual operation. Rehearse with synthetic accounts and an isolated copy of fixture data first.

After upgrading, refresh any open Channels tabs before saving. Use **Connections** to edit a specific GitHub account, bot installation or X account. Manage Email sender access in **Permissions**. Older GitHub forms, standalone Email and X sender requests, and provider-wide bot changes on managed servers are rejected. Review any scripts that still submit those requests.

1. Inventory the binary version, login mode, assignments, verified users, rules and exceptions, saved targets, disabled accounts, offsets, pending approvals, queued replies and uncertain sends. Record which process owns each stream. Stop new work and stop all pollers, gateways, scheduled jobs and sending workers on every instance.
2. Preserve the old binary, private application data directory, uploads, configuration, external credentials and grant keys together. Use a consistent SQLite snapshot such as `VACUUM INTO 'backup.db'` from an open database to a **new**, protected path. Copying only the main file can omit committed WAL data. Keep an untouched backup. Verify a disposable restored copy with `PRAGMA integrity_check` (one `ok`) and `PRAGMA foreign_key_check` (no rows).
3. Upgrade an isolated copy with external delivery blocked. Reopen it and repeat the checks. Compare the inventory. Preserve Slack, Discord and Telegram settings. Review unresolved senders, old task ownership and unassigned accounts. A virtual aggregate workspace cannot receive a grant. Do not infer user approval from disabled login. Check existing imports manually because rerunning an import preserves prior records. Reconfigure Email and reauthorize old X grants separately.
4. Before a separately approved cutover, confirm equivalent or narrower access, checkpoint continuity and exactly one stream owner. Start with one opt-in provider and project. Watch denials, queue lag, account health, approvals, retries and costs. Stop on any access expansion, duplicate effect or identity mismatch.
5. **To roll back**, stop the new workers first. Take a separate snapshot of the upgraded state, including checkpoints, approvals, queued actions and audit history. Restore the matching pre-upgrade database and keys to a fresh directory with no leftover WAL or shared-memory files. Verify integrity and version before opening it with the matching older binary. Keep external access blocked until you reconcile events, sends, approvals and revocations since the snapshot. An old snapshot can lose revocations or repeat work. Keep unsupported multi-account configurations and any identity with uncertain delivery or weaker legacy restrictions paused. Allow one owner to resume only after the prior owner has stopped and its lease is released or expired.

The [upgrade fixtures](channel-infrastructure.md#fixture-verification) exercise SQLite restore, migration reruns and stream ownership. Rehearse startup with the matching older binary separately before relying on a rollback.
