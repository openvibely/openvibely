# Channels setup and recovery

## Connect a project

1. Open **Channels → Connections** from any project or **All Projects**. New connections start with project access disabled. Use **Add Channel** for a new identity. Give each connection a distinct name, especially when two tokens belong to the same person. Check the workspace, account ID, mailbox address or installation before saving. Protect app secrets, tokens, private keys and webhook URLs like passwords.
2. In **Channels → Permissions → Access**, select a project, enable **Project access** for the intended connection and save. For GitHub, link the connection in **Project Settings**. Access reflects that choice automatically. For a shared receiving account, an event can start work in **each** eligible project. Check sender and destination rules separately in every project before enabling intake. Multiple project assignments can also result in multiple legitimate replies.
3. Choose the project default for unqualified sends, or specify a connection. A paused default blocks implicit sends. With no default and just one enabled assignment, that account can be selected implicitly. Confirm the account before clearing a default. Existing replies keep their original connection and conversation, including the thread or topic.
4. Open **Channels → Permissions** for the same project. Review **Actions**, **Inbound** and **Outbound**. Newly assigned accounts inherit the project’s provider defaults unless they have their own settings. Check the unsaved count and choose **Save**. **Cancel** discards drafts. If another editor saves first, reload and review the current rules before reapplying your changes.
5. Test with a separate low-privilege account and a private destination. Check both an allowed and a denied sender. A successful credential test alone cannot establish that incoming events, task creation or replies work. A live test message can start work, cause a send or incur charges.

A globally disabled connection stays visible in **Connections** and **Permissions → Access**. You can revoke project access while it’s disabled. Enable it in Connections before granting new access or editing its permissions and routing. GitHub links remain managed in **Project Settings**.

Re-enabling restores saved rules for assigned projects. Slack, Discord, Telegram and X verify new entries inherited while the connection was disabled. This includes entries in lists set to **Off**. Those lists stay off. X lookups count toward your spending limits. If verification fails, review inactive entries under **Inbound** and **Outbound**.

## Verified identities

OpenVibely remembers verified Telegram, Discord, Slack, X and GitHub user IDs within your OpenVibely organization. Slack IDs are specific to a workspace and GitHub IDs to a GitHub server. OpenVibely checks GitHub logins and X handles with the provider when you enter them because names can change hands.

For Slack, Discord, Telegram and numeric X user IDs, **Add** checks an unknown ID immediately. If verification fails, correct the ID or check the connection’s access before trying again. **Done** stages the permission change and **Save changes** applies it. **Cancel** discards the permission change while keeping the verified identity for reuse.

For example, if a second Telegram bot inherits 100 verified senders from the project's Defaults, OpenVibely can reuse their IDs without looking up those 100 users again. This also works while **Senders** is **Off**. That setting stays off until you change it. Each project controls access and **Run as** separately. Connections still check destinations and required membership when handling messages.

Removing someone from a list removes that list's grant. The verified identity remains available in the organization. To request a fresh check for a bot or X user, remove and re-add the ID in the same list before choosing **Done**, then **Save changes**.

## Decide who can do what

| Tab | What to check |
| --- | --- |
| **Access** | Choose the connections this project can use. Disabling project access clears its default selection. Other projects keep their assignments. |
| **Inbound** | Edit sender access here. Check **Senders** and any separate account, chat, channel or endpoint rule. Use **Off** to stop access, **Access list** to restrict it, and **Allow all** only when every eligible sender should be trusted. Verification alone grants no access. |
| **Actions** | **Off** blocks the action. **Ask** requires approval of the specific request. **Allow** permits it subject to the other checks. Available choices vary by action. Check replies, direct messages and original posts separately. |
| **Outbound** | Limit which destinations each account can reach. Chat and Publish to Channel can list these destinations. Check action and destination permissions before relying on direct, scheduled or automatic sends. |

**Run as** determines whose authority incoming work uses. With login enabled, choose an active user with the required access in the receiving project. Review membership after personnel changes. Missing, revoked or ambiguous identity mappings must be resolved before allowing work. Review requests against the exact connection, recipient, content and action. Reject anything unexpected. A changed action needs fresh authorization. Avoid resubmitting an approved request after a timeout.

### Inheritance and bulk edits

**Defaults** applies to a provider in this project. **Accounts** shows exceptions. The mode and list inherit independently. An explicit empty list is an exception. Changing just a list leaves **Off** intact. Reset only the mode or only the list to resume inheriting that part.

For example, to admit only `@jimbob` for X mentions, open **Inbound → Defaults → X → Senders**. Add the handle, check the returned numeric ID, choose **Run as** if login is enabled and select **Access list**. Check the separate **Account** rule on each receiver. An account with its own list or mode keeps that exception. To enforce one rule everywhere, review those exceptions and explicitly restore both defaults on the intended accounts. Check the effective result before saving. A matching display name with another ID does not qualify.

Search and filter before selecting. The header checkbox selects matching accounts across pages. Review the selected and eligible counts, including selections outside the current page. Clear the selection before starting another edit. Check the **Actions** and **Outbound** tabs separately before enabling replies.

## Optional routing

Incoming Slack, Discord, Telegram, Email and X messages go to Project Chat by default. Webhooks create tasks directly. GitHub continues to use its issue and PR workflows. Configure **Channels → Routing** only if you want different behavior for a project. A route cannot grant access to a source, sender or operation.

For example, to turn Slack bug reports into tasks while keeping other conversations in Chat, select the project, choose **Add rule**, pick the Slack account and enter the channel ID for `#bugs`. Select **Task** under **Destination**. Open **Task** to set the title, prompt, agent and priority. Use `{{message}}` for the message text. Direct Task routes for messaging accounts use text only. Choose **Done** and **Save changes**. A matching source takes priority over **All other messages**. Choose **Off** to ignore that source.

Slack, Discord and Telegram support rules for individual channels or chats. Email, X and webhooks each have one rule per account in each project. For automatic Git actions, open **Git** on a Task row, choose **Auto-merge** or **Create PR**, then select the trigger and target branch. Git automation starts **Off** for new routes.

For **Create PR**, choose a **Repository**. **Project default** follows Project Settings when each task publishes. **Project repository** always targets the project itself. For a fork, you can select the upstream parent reported by GitHub. The task branch stays on the fork. Changing a rule's priority or branch preserves its repository selection.

When a webhook attempts delivery to multiple projects, HTTP 202 means at least one task was created. Check both counts in the response. For example, `{"accepted":1,"failed":1}` means one project created a task and another failed. Open **Alerts** in the affected project to check the reason. Replaying the whole request can duplicate tasks in projects that already succeeded. The **Test** action in Connections also shows both counts.

## Provider checklist

- **[Slack](slack-channels-setup.md)** — Check the workspace, Socket Mode app token and bot scopes for each installation. Reinstall when scopes change and reconnect the existing card. Verify workspace-specific sender and channel IDs.
- **[Discord](discord-channels-setup.md)** — Check bot identity, intents, server membership and channel access. Verify numeric IDs and the parent channel of each thread. A single bot can operate in several servers.
- **[Telegram](telegram-channels-setup.md)** — Use one poller per bot. Check the numeric sender, chat ID and optional topic separately. Keep the saved update position during recovery.
- **[X](x-channel-setup.md)** — Reauthorize OAuth 1.0a accounts using OAuth 2.0. Confirm consent, scopes, account identity, mention intake, app bearer for streaming and polling costs. Set limits on both the shared app and the individual accounts. A shared app limit can pause requests for every account using it.
- **[Email](email-channels-setup.md)** — Legacy Email requires manual setup. Use a dedicated mailbox, inspect unread mail before connecting and configure IMAP, SMTP, polling and completion replies for each address. Check signature verification and Run as for authenticated intake. Review every receiving project.
- **[GitHub](github-channels-setup.md)** — Choose a named PAT or App installation explicitly in Create Project or Edit Project. A new default affects new projects only. Check the repository host and owner/name, token ownership and automation identity. If the repository has moved, verify its current URL and update the project explicitly.
- **Webhooks** — Create the URL and secret once in Connections. After upgrading, grant each webhook access again under **Channels → Permissions → Access**. The user who grants access becomes the Run as user for that project. To change that user, revoke access, save, then have the new user grant access. Review each project’s Task and Git settings in Routing. Check endpoint status and **Inbound** permission separately. Send the secret in `X-Webhook-Secret` or sign the exact request body with HMAC-SHA256 and send `X-Hub-Signature-256` with `sha256=` followed by the hexadecimal digest. Use HTTPS. Update the caller after rotating the secret. Keep URLs and secrets out of logs, including reverse proxy logs. A POST can create a separate task in every eligible project, even when the payload matches an earlier request. Check for the first task before retrying a timed-out request.

## Delete multiple connections

Open **Channels → Connections** in a specific project or **All Projects**. In All Projects, organization admins can select GitHub, Slack, Discord, Telegram, Email, X and webhooks from different projects in one batch. A shared account appears once. Personal GitHub connections are visible only to their owner. On a small screen, tap **Select** first. Check the cards you want to remove, choose **Delete selected**, read the confirmation and confirm. The header checkbox selects all eligible loaded cards. Review the count before confirming.

**Deleting a shared connection affects all assigned projects.** To stop using it in just one project, disable **Project access** in **Permissions → Access** and save. Change a GitHub selection in **Project Settings**. Use **Disable** to pause a connection you intend to resume. Check repository selections, Outbound permissions, automation destinations, pending work and schedules before deleting an account. Select a replacement explicitly where needed.

Deleting a Slack, Discord or Telegram connection dismisses pending, in-progress and failed incoming messages across all assigned projects. It clears their contents from the queue and keeps event IDs to prevent duplicates. Review **Failed Messages** before deleting the connection.

If a selected connection changed, refresh and check the selection again. A stale connection or missing webhook cancels the entire local deletion. Local accounts, including X, and local webhooks are removed together. Revoking access on X and deleting remote webhooks happen separately. If X reports a cleanup failure, verify subscriptions and revoke app access on X. After a partial failure, check what remains before retrying. Removing a local connection does not guarantee that the provider revoked its token.

## Recover a connection or message

If Slack, Discord, Telegram, Email or X rejects a connection’s credentials, **Alerts** shows one **Organization** alert for that connection. Organization owners and admins can use **Open connection** to fix it. Other members see the alert in assigned projects they can access and once in **All Projects**. Marking it read affects only your own unread count. Reconnecting successfully clears the alert for everyone.

- **Pause first** if the identity, destination or permissions look wrong. Check all projects sharing the connection before disabling or disconnecting it. Edit or reconnect the original card with the same account. Recheck identities, Run as, assignments, grants, default and queue before resuming. Use a new connection for a different provider identity.
- **Missing encryption key** — Stop the service and restore the matching private key from the same backup. Managed mailboxes and bots use `mail-grant.key` in the application data directory. X uses `x-grant.key` or the original `OV_X_GRANT_KEY`. A newly generated key cannot read old grants. Keep access limited to the service owner. If recovery is impossible, keep the account disabled until its owner can reauthorize and review it.
- **Failed Messages** — Refresh and check project, account, reason, attempt count and next attempt. Correct the underlying issue first. Use **Retry** when offered and **Dismiss** only when intentionally abandoning the message. Refresh after a conflict. A transient failure can delay that conversation. A permanently deleted Slack file or oversized Telegram attachment should let later messages continue. A later permission grant does not replay denied bot messages.
- **Rate limited during a long Discord or Telegram message** — If the provider rejects a later part with a rate limit, OpenVibely saves progress and waits for the limit to expire. The queue rechecks access and resumes at the first unsent part, even after a restart. Avoid resending the full message because the recipient already has the earlier parts.
- **Unknown outgoing result** — Check the original account's provider history and delivery records for that recipient and time. Preserve evidence of any partial delivery. Keep the item stopped while uncertain. Reconcile approvals and any external effects before deciding whether a new request is safe. Never switch accounts to clear a backlog.

## Cutover and rollback

Use a maintenance window. The procedure below describes a manual operation. Rehearse with synthetic accounts and an isolated copy of fixture data first.

After upgrading, refresh any open Channels tabs before saving. Use **Connections** to edit a specific GitHub account, bot installation or X account. Manage Email sender access in **Permissions**. Older GitHub forms, standalone Email and X sender requests, and provider-wide bot changes on managed servers are rejected. Review any scripts that still submit those requests.

1. Inventory the binary version, login mode, assignments, verified users, rules and exceptions, publication destinations, disabled accounts, offsets, pending approvals, queued replies and uncertain sends. Record which process owns each stream. Stop new work and stop all pollers, gateways, scheduled jobs and sending workers on every instance.
2. Preserve the old binary, private application data directory, uploads, configuration, external credentials and grant keys together. Use a consistent SQLite snapshot such as `VACUUM INTO 'backup.db'` from an open database to a **new**, protected path. Copying only the main file can omit committed WAL data. Keep an untouched backup. Verify a disposable restored copy with `PRAGMA integrity_check` (one `ok`) and `PRAGMA foreign_key_check` (no rows).
3. Upgrade an isolated copy with external delivery blocked. Reopen it and repeat the checks. Compare the inventory. For Slack, Discord and Telegram, the first import keeps the verified bot account, credentials, delivery checkpoints and duplicate protection. It skips legacy senders, project assignments, permissions, routing and historical conversation links. Grant project access under **Channels → Permissions → Access**, configure sender and destination rules, then set up any custom routing. Accounts imported by earlier versions keep their existing settings and assignments. A virtual aggregate workspace cannot receive a grant. Do not infer user approval from disabled login. Reconfigure Email and reauthorize old X grants separately.
4. Before a separately approved cutover, confirm equivalent or narrower access, checkpoint continuity and exactly one stream owner. Start with one opt-in provider and project. Watch denials, queue lag, account health, approvals, retries and costs. Stop on any access expansion, duplicate effect or identity mismatch.
5. **To roll back**, stop the new workers first. Take a separate snapshot of the upgraded state, including checkpoints, approvals, queued actions and audit history. Restore the matching pre-upgrade database and keys to a fresh directory with no leftover WAL or shared-memory files. Verify integrity and version before opening it with the matching older binary. Keep external access blocked until you reconcile events, sends, approvals and revocations since the snapshot. An old snapshot can lose revocations or repeat work. Keep unsupported multi-account configurations and any identity with uncertain delivery or weaker legacy restrictions paused. Allow one owner to resume only after the prior owner has stopped and its lease is released or expired.

The [upgrade fixtures](channel-infrastructure.md#fixture-verification) exercise SQLite restore, migration reruns and stream ownership. Rehearse startup with the matching older binary separately before relying on a rollback.
