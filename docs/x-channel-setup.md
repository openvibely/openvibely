# Connect X with your developer app

You supply and fund an [X developer app](https://developer.x.com/). Check [current pricing](https://docs.x.com/x-api/getting-started/pricing), endpoint access and spending controls there before connecting. Each X identity grants access separately. You can reuse one app for several identities in the same organization. Use a dedicated app for OpenVibely so other subscribers do not generate unexpected stream charges.

## Connect an account

1. As an organization administrator with project access, open **Settings → Channels → Connections → Add X** and select your project. Copy **Callback URL for X app registration**. A fresh local installation needs no X environment variables.
2. Enable OAuth 2.0 user authentication in your X developer app. Register the displayed URL exactly, including the port and `/channels/x/oauth/callback`. Use the same browser and origin throughout sign-in. If a local port changes, update the registered URL or use a fixed port.
3. Enter your app details and spending limits in Channels and complete sign-in. Verify senders under **Channels → Permissions → Inbound**. Keep secrets out of chat, tasks and URLs.

### Desktop sign-in

Keep the X settings dialog open while you sign in. The desktop app opens your system browser at the registered callback origin, then redirects you to X. If OpenVibely asks you to log in, use the same OpenVibely account as in the desktop app. Finish within ten minutes and return to the app. Channels refreshes automatically. If you closed the dialog, reopen Channels to see the result.

Only register `/channels/x/oauth/callback` with X. The single-use `/channels/x/oauth/continue` link is for the browser handoff. Keep its query string out of logs alongside the OAuth callback query string.

## Server configuration and recovery

- **Callback URL.** `OV_X_REDIRECT_URI` overrides the entire URL. Otherwise OpenVibely uses `APP_BASE_URL` or, when unset, the local listener at `http://127.0.0.1:<actual-port>`. Use HTTPS for remote deployments. Plain HTTP is accepted only on `127.0.0.1` or `[::1]`. Use an origin without a path for `APP_BASE_URL`, such as `https://ov.example.com`. An explicit callback must end at `/channels/x/oauth/callback` with no query or fragment. Restart after changing settings.
- **HTTPS proxy.** Preserve the public Host, overwrite `X-Forwarded-Proto` with `https`, and set `AUTH_TRUSTED_PROXIES` to the direct proxy addresses or CIDRs only. Exclude callback query strings and request bodies from logs. Request headers never determine the registered URL.
- **Encryption.** At initial X startup on a fresh database, OpenVibely creates a random 32-byte key in `x-grant.key` under the app data directory (`OPENVIBELY_APP_DATA_DIR` if set). Keep the directory private and persistent. On Unix the file must be owner-only (mode `0600`). Back up the key securely and separately from the database. If your filesystem cannot create hard links, configure the key explicitly before connecting.
- **Explicit key.** `OV_X_GRANT_KEY` takes precedence over the file. For a new installation you can supply a persistent base64-encoded 32-byte random key, for example from `openssl rand -base64 32`. Changing the key does not re-encrypt existing grants. For existing credentials, restore the original file or original variable and restart. OpenVibely will not overwrite a bad file or generate a replacement for existing data. Lost keys cannot be recovered from the database.
- **Local services.** X requires the project's local SQLite service. If services are paused, enable local services on the hosting server. Authorized administrators can still list saved accounts and inspect the form while setup is blocked. `GET /channels/x/accounts?project_id=…` returns an account array with the callback in `X-OV-X-Callback` when available and a setup diagnostic in `X-OV-X-Setup-Error` when blocked.

## Token renewal

OpenVibely checks enabled accounts at startup and every 15 minutes, including accounts used only for posting. It refreshes grants within an hour of expiry. Temporary failures keep the saved credentials and trigger retries with backoff. A rate limit pauses only the affected endpoint until the limit resets. User limits apply to one account, while app limits apply to all accounts sharing the developer app. If X returns `invalid_grant`, reconnect that account. A rejected read can retry once with a replacement token. OpenVibely never automatically repeats a write during OAuth recovery.

## Authorize an account

Choose **Add Channel → X (formerly Twitter)**. Enter the client ID, optional app credentials and estimated costs in micro-US dollars. Select only the scopes and automation options you intend to authorize. Choose **Save**, grant consent in the same browser and check the returned account name. Repeat Add Channel to connect another identity. To renew consent, open the existing card and choose **Reconnect X**. The account must match. Editing account settings changes **Reconnect X** to **Save**. Changing only the shared app limit requires confirmation without OAuth. If you edit both, the shared limit and account settings take effect together after authorization.

**Enabled** in Connections applies across all assigned projects. In **Channels → Permissions → Access**, select a project, enable **Project access** and optionally select **Project default**. Save changes before switching projects. Granting access requires no new OAuth consent. OpenVibely reuses X user IDs already verified in your organization and checks unknown IDs through the assigned account. Lookups count toward its spending limits. If verification fails, review inactive entries in **Inbound** and **Outbound**.

An incoming mention can reach every eligible assigned project. Check each project's sender identity, Run as binding and Permissions. To move intake without overlap, disable the prior project's intake first, update assignments, then enable only the intended receiver. Legacy OAuth 1.0a accounts require new OAuth 2.0 authorization.

For API clients, send JSON to `POST /channels/x/oauth/start?project_id=PROJECT` from the logged-in browser. This example requests mention intake and posting. The amounts illustrate the units only. Choose your own estimates and set consent only after the account holder agrees.

```json
{
  "Client": "YOUR_CLIENT_ID",
  "Secret": "CONFIDENTIAL_CLIENT_SECRET",
  "AppBearer": "APP_ONLY_BEARER_TOKEN",
  "AppCap": 1000000,
  "Cap": 500000,
  "Estimate": 10000,
  "Intake": true,
  "AutomationConsent": true,
  "Scopes": ["tweet.write"]
}
```

Omit `Secret` for a public client. Include the app bearer on first registration if the app will stream. Later connections can omit saved secrets. The first registration sets the app cap and initial credentials. Use the rotation operation below to change saved credentials. Follow `url` in the same browser within ten minutes. The [PKCE flow](https://docs.x.com/fundamentals/authentication/oauth-2-0/authorization-code) checks the session principal, browser cookie, host and single-use state. Restart authorization if the server restarted. The callback verifies the numeric identity with X and returns `connection_id`.

Repeat for each account. For new consent on an existing connection include `Connection` and its current `Revision` plus the complete desired options. A different numeric X identity requires a new connection. Base scopes are `tweet.read`, `users.read` and `offline.access`. Add only the optional scopes needed below. New connections still need project permissions.

## Change the shared spending limit

`AppCap` in OAuth setup sets the initial app limit. To update an existing app, use an organization administrator account with project owner or maintainer access. Read `Connection.ID`, `Connection.Revision` and `AppRevision` from `GET /channels/x/accounts?project_id=PROJECT`. Check the client ID in `Connection.Scope`, then send this example to `POST /channels/x/accounts?project_id=PROJECT` to set a $2 limit.

```json
{
  "Operation": "set_app_cap",
  "Connection": "CONNECTION_ID",
  "Revision": 1,
  "AppRevision": "CURRENT_APP_REVISION",
  "AppCap": 2000000
}
```

The limit applies across all accounts and projects sharing the app. Use an integer in micro-US dollars that covers at least one estimated charge on each connected account, up to 1,000,000,000,000. Existing spending still counts toward the rolling 24-hour limit. Lowering the cap can pause intake. Credentials, individual limits and streaming configuration stay unchanged. The response includes the updated `AppCap` and `AppRevision`. Reload the account list after a 409 conflict. Delete any previous low-budget warning manually when ready.

## Rotate developer app credentials

An organization administrator with owner or maintainer access to the project can replace a client secret, an app bearer token, or both. **This changes every account using that developer app, including accounts in other projects.** Account grants, permissions, spending limits and usage stay intact.

1. Read `GET /channels/x/accounts?project_id=PROJECT`. Choose an account and verify `Connection.Scope` matches the intended client ID. Copy `Connection.ID`, `Connection.Revision` and `AppRevision`.
2. Send the following JSON to `POST /channels/x/accounts?project_id=PROJECT`. Include only the credentials you are changing. Omitted fields keep their saved values. Empty strings are rejected.

```json
{
  "Operation": "rotate_app",
  "Connection": "CONNECTION_ID",
  "Revision": 1,
  "AppRevision": "CURRENT_APP_REVISION",
  "Secret": "NEW_CLIENT_SECRET",
  "AppBearer": "NEW_APP_BEARER_TOKEN"
}
```

The response returns the new `AppRevision`. A 409 means the configuration changed. Reload the account list before trying again. Restart any OAuth sign-in that was in progress during rotation.

Saving checks the format locally. X checks the secret on the next OAuth exchange. Adding or replacing the bearer reconnects the shared stream for accounts with mention intake enabled. Check `Streaming`, `Polling` and `Problem` afterward. Normal stream, subscription and fallback requests may incur charges. A different client ID requires a new connection.

## Enable mentions

1. Check the project assignment in **Channels → Permissions → Access**. Open **Channels → Permissions → Inbound**, choose that project and find the X account. In **Account**, use **Add** to include the receiving account and choose **Access list**. The connection supplies the verified account ID.
2. Open **Senders**, enter an X handle such as `@jimbob` or a numeric X user ID in **External ID**, and choose **Add**. Check the numeric ID returned by X. With login enabled, select an active project editor, maintainer or owner under **Run as**. With login disabled, OpenVibely uses the local user.
3. Choose **Access list** and **Save changes**. Use **Defaults** for lists shared by accounts in the project. Each time you add a handle, OpenVibely asks X for its current numeric ID. **Add** saves the verified ID for reuse across connections and projects in your OpenVibely organization. **Done** and **Save changes** reuse that ID for new entries. **Cancel** discards the permission changes and keeps the verified ID. Lookups count toward request and spending limits even if you cancel. Authorizing a sender does not grant public posting rights.

Even when **Senders** is **Off**, assigning an account checks its inherited list. Lookups count toward X request and spending limits. If verification fails, the account stays connected and the unverified senders remain inactive. Check the account and its limits. To retry, remove and re-add the ID in the same list before clicking **Done**, then **Save changes**.

OpenVibely checks sender access every 15 seconds. When no verified sender can run commands on an account, it stops polling and removes the mention subscription. This also applies in **Allow all** mode. Intake resumes automatically when a verified sender has access again. Outbound permissions stay unchanged.

Removing a sender revokes access through that list. The saved X user ID remains available for reuse. Other accounts keep their access. Each sender has one **Run as** user per project. To reassign a sender shared by several accounts, edit their inherited default together or remove the sender from the other accounts before changing the mapping. Even **Allow all** requires an eligible user and a verified identity on that account.

**Mention intake prefers the [X Activity HTTP stream](https://docs.x.com/x-api/activity/introduction).** OpenVibely validates or creates a `post.mention.create` subscription with the user's grant and shares one stream per app. It checks each stream event's subscription tag and receiving ID.

If `AppBearer` is omitted or streaming fails, OpenVibely uses the account's OAuth token to [read mentions](https://docs.x.com/x-api/users/get-mentions) immediately and then every 60 seconds. These reads can incur charges. With a bearer configured, transient failures retry streaming with exponential backoff up to one minute. Stream access denials retry after 15 minutes. If X rejects a stream or subscription request as invalid (HTTP 400), automatic stream retries stop. Check the configuration and reconnect the account. Mention polling continues if X accepts those reads. When streaming reconnects after fallback or bearer token rotation, each affected account makes one final mention check from its saved checkpoint. Accounts with a saved subscription also check for missed mentions after a restart or OAuth reauthorization, including the first account to open the stream. Regular polling stops. If the catch-up check fails temporarily, streaming continues while OpenVibely retries from the same checkpoint with exponential backoff until recovery succeeds, a permanent error occurs, or intake stops. Retries respect rate limits and can incur charges. Shared rate limits and spending caps still apply to all operations. Stream failures alone do not disable posting or scheduled sends.

If X denies stream or subscription access (HTTP 401 or 403), a warning toast opens the project’s Alerts page when clicked. Each affected account gets one warning until streaming recovers. Omitting the app bearer intentionally uses polling without this warning.

Reauthorizing with `Intake` set to `false` or disabling inbound permissions stops polling and removes the saved mention subscription for that account. Posting and other accounts on the same stream remain available. If removal fails, OpenVibely warns you that charges may continue and retries temporary failures with backoff.

Both paths check the author, Run as binding and current permissions. Self-posts, reposts and duplicate posts on that connection do not run commands. Delayed commands can run after an outage regardless of age. New connections start at the initial OAuth connection time. Reauthorization preserves that starting point. Older installations and migrated accounts use their saved checkpoint or, if none exists, the time of their first poll.

OpenVibely saves streamed mentions in an encrypted SQLite inbox for each receiving account before processing them. Queued mentions do not expire. On restart OpenVibely resumes pending mentions in arrival order and rechecks sender access and project permissions. The receipt, checkpoint, chat work and inbox removal commit together. Reauthorizing the same account with intake enabled preserves pending mentions. Disabling the account or intake, disconnecting the account, or revoking its project assignment discards them. Events lost before SQLite commits can still leave gaps.

Polling saves each page to the encrypted SQLite inbox together with its next-page token, then processes fetched mentions oldest first. When budget becomes available again, OpenVibely processes saved mentions before spending it on new requests. If the budget runs out mid-batch, polling resumes without counting already handled mentions again, including rejected senders. Each new API request still counts toward the budget. If a later page fails, OpenVibely processes the pages already received and saves where to resume across restarts. If X rejects the saved page token, polling retries once from the original checkpoint. High volume, outages, protected posts and implicit replies can leave gaps. No personal session is used.

Inspect `Streaming`, `Polling`, `Problem`, `StreamRetryAt`, `Paused`, `RateLimits` and `LastGap` in `GET /channels/x/accounts?project_id=PROJECT`. `Polling` indicates fallback mode. `PollHealthy` indicates that the latest poll succeeded. Settings shows Connected with the active mode after streaming connects or a poll succeeds. Check `Problem` for failed reads and `Paused` for the next spending window change. `RateLimits` maps each throttled HTTP method and endpoint to its Unix reset time. An app-level limit applies to that endpoint across accounts sharing the app. A user limit applies only to that account. A stream limit allows polling and outbound posts. Limits survive restart and expire automatically. When X supplies no scope, OpenVibely treats bearer streaming as app-wide and authenticated user requests as account-specific. For HTTP 429 without a reset time, the default wait is 15 minutes. Temporary failures such as HTTP 503 also respect `Retry-After`, even when the requested wait exceeds one minute. This delay never authorizes replaying an unconfirmed post. `StreamRetryAt` and `LastGap` are Unix timestamps for the next stream attempt and the last possible interruption. A missing app bearer leaves the account in polling mode with no stream retry scheduled.

## Actions and approvals

In **Channels → Permissions → Outbound**, choose the X account and add `me` to its posting destinations. Review the send permission in **Actions**.

Chat’s `send_message` tool lists verified DM recipients from the account’s Outbound list when they have opted in and the account can send DMs. Each recipient appears with the sending connection ID. DMs still require human approval. **Publish to Channel** lists only X accounts that can publish posts.

Use `send_message` with `x:me` for an original post. Specify the sending connection with `connection_id` to pin the account, especially for scheduled work. Scheduled `send_message` posts to a managed X account use the delivery queue. A posting rate limit delays retry until the reset time, with up to five attempts including the first. If approval is required, the post stays queued until you approve it in Alerts. Waiting for approval does not count as a send attempt. A confirmed rate limit can retry under the same approval while it remains valid. A result with `queued: true` and a `delivery_id` means the post is awaiting approval or retry. Do not submit it again. The send audit uses that delivery ID and updates the same entry as the queue retries, succeeds or stops. Unconfirmed posts are never retried automatically. A failed bound send cannot switch identities. Use `x:reply:POST_ID` from the original X conversation and `x:user:USER_ID` for a direct message. Explicit reads never feed inbound work.

| Operation | Additional scopes and restrictions |
| --- | --- |
| Original, thread, quote, repost | `tweet.write`. Threads accept 2–25 parts. Reposts require review. Public text containing @ signs is blocked. |
| Reply | `tweet.write`, `Intake`, `Responses`, `WrittenApproval`, the author's numeric ID in `ReplyOptIn`, a verified parent and human review. |
| Media post | `media` and `tweet.write`. One base64 JPEG, PNG or MP4, up to 16 MiB before encoding, subject to X limits. |
| Home timeline, recent search | Base scopes. One page per explicit request. |
| Bookmarks | `bookmark.read` to list and `bookmark.write` to add or remove. |
| Text DM (up to 10,000 characters) | `dm.read`, `dm.write`, the recipient ID in `DMOptIn` and human review. |
| Follow and unfollow | `follows.write` and human review for each target. |

Enable the relevant `actions.*` and `outbound.*` permissions. In **Permissions → Outbound**, add the connected posting account under **Account** (`me`). Enter handles or numeric IDs under **Users** for DMs and **Public interactions** for public targets. **Add** checks handles and unknown IDs with X. These permissions do not supply consent or replace the opt-in IDs in Connections. Use `x_read`, `x_search`, `x_relationship` and `x_post_action` for supported tool actions. Administrators can also use `POST /channels/x/action?project_id=PROJECT`, for example `{"connection_id":"ID","operation":"bookmark","post_id":"123","user_id":"456"}`. Post interactions verify the actual author. Threads take `parts`, media posts take `media` and `text`, and search takes `text`.

Review the exact account, target and content in Alerts. New X approval requests have no time limit. Older requests keep the deadline shown when they were created.

Renewing OAuth access for the same account preserves pending approvals, media and scheduled posts if the action still requires approval and remains permitted. An approved scheduled post keeps its approval while waiting for a rate-limit retry if the same checks pass after renewal or a permission edit. Disabling or disconnecting the account, removing access or changing the action to no longer require approval closes affected requests as stale. Their Alerts remain in history, attached files are released and linked deliveries are blocked.

OpenVibely checks permissions and the exact action again before sending. Expired, rejected or stale approvals cannot authorize a send. Follow [X's automation rules](https://help.x.com/en/rules-and-policies/x-automation). AI reply bots require prior written authorization from X. The consent fields are administrator attestations. Keep evidence of opt-in, honor opt-outs promptly by disabling access and updating consent, and avoid duplicate or substantially similar posts across accounts. X limits automated replies and mentions to one per user interaction. Reviewers must check this before approving. OpenVibely does not enforce a 24-hour text restriction or count previous replies to the same post. A separate correction to the original post requires its own review. Long replies split at X’s weighted length limit. The first part replies to the original post and each additional part replies to the preceding part. Automated likes, bulk engagement, encrypted XChat and inbound DM automation are unavailable.

### Review a media post

When media posting requires approval, open **Alerts → Inspect notification**. Project owners and maintainers can check the X account, exact post text and file size. Select the thumbnail to open the image or play the video. The upload supplies no filename, so the preview uses `media.jpg`, `media.png` or `media.mp4`.

OpenVibely stores the file under `uploads/alerts/{alert_id}/` and binds its SHA-256 digest to the review. A missing or changed file blocks approval. Delivery, a confirmed failure, rejection or dismissal releases the file and thumbnail. Pending requests retain their files until a decision or deletion. If delivery is uncertain, cleanup removes the file 24 hours after approval or at an earlier legacy deadline. Cleanup runs at startup and every 15 minutes for expired or deleted reviews. Cleanup never retries a post.

## Costs and recovery

Amounts are micro-US dollars over a rolling 24 hours. `Estimate` is an operator-supplied allowance per API request or received mention. Allow for multiple results, uploads, lookups, reconnects and partial failures. `Cap` applies to one account and `AppCap` to the whole app. Concurrent reservations share the limits. `Used`, `AppUsed` and `Paused` show estimates and the next window change. X can bill stream deliveries before local processing. Estimates cannot guarantee the invoice. Set provider-side limits too.

After subscription lookup, OpenVibely compares both configured caps with the estimated cost of streaming setup and one mention. A fresh setup needs at least four times `Estimate` for lookup, creation, opening the stream and one mention. An existing subscription and an existing shared stream each save one charge. When reconnecting requires a check for missed mentions, the minimum includes one additional request. The estimate counts every subscription lookup page and includes the stream opening charge only for the account that opens it. Additional catch-up pages cost extra. If either cap is too low, a warning toast links to the project’s Alerts page. The Alert stays until you delete it. Deleting it suppresses further warnings for that connection in the project, including after restarts and budget resets. The warning does not change intake or spending limits.

When there is no room for another estimated charge, OpenVibely stops polling and asks X to remove that account’s mention subscription. Other accounts on the same stream continue while they have budget. An exhausted app budget pauses all its receivers. If X’s response is lost during subscription creation, OpenVibely checks the account’s subscriptions for its connection tag before removal. If removal returns 404, OpenVibely checks the subscription list and clears the warning only after confirming the account’s subscription is gone. Cleanup lookups and removal can run at the cap and remain subject to X rate limits. If X does not confirm removal, a toast and an Alert warn that charges may continue. OpenVibely retries temporary failures with backoff, including after a restart. It checks the rolling balance every 15 seconds and resumes intake automatically when budget and permissions allow. If a catch-up poll was interrupted, OpenVibely resumes it from the saved checkpoint, even after a restart. Mentions during the pause can still be missed.

## Retrying and checking writes

Each direct write is a new request. Reusing `operation_id` can publish twice. Scheduled deliveries and approvals still use their own queue and review controls. A confirmed rejection releases the failed step.

If X does not confirm a public post or reply, OpenVibely records the outcome as unknown, keeps the estimated cost and does not automatically resend it. You can submit a new post or reply with the same text without resolving the earlier attempt. Check X first if you intend to repeat the same post, since it may already be live. Matching DMs, reposts, bookmark changes and follow changes still require resolution.

After you approve a thread or a long reply, OpenVibely saves each tweet’s progress on the same Alert. If dispatch is interrupted, reopen the Alert to see which tweets were published, rejected by X, or never attempted. A tweet reserved for sending without a saved result shows **Delivery unknown**. Check X before retrying it. Posting stops at the first failure. Partial threads do not automatically roll back or resume.

Organization administrators can use `POST /channels/x/accounts?project_id=PROJECT` to reconcile new writes. Active writes have a ten-minute deadline. After 15 minutes, use `{"Operation":"uncertain","Connection":"ID","Revision":1}` with the current revision to list up to 100 unresolved attempts for that project and connection. Match the operation, Unix timestamp and fingerprint to the request. If unsure, leave the attempt unresolved.

After verifying the outcome on X, send `{"Operation":"reconcile","Connection":"ID","Revision":1,"Attempt":"ATTEMPT_FROM_LIST","Outcome":"not_sent"}` only for a confirmed unsent write. For a confirmed success, replace `not_sent` with the numeric X result ID. Reconciliation updates the local record without contacting X or resending the request. Older unresolved records without project information cannot be resolved through this endpoint.

Use `POST /channels/x/accounts?project_id=PROJECT` with `Connection`, `Revision` and `Operation` set to `test`, `default` (include `Default`), `disable`, `enable`, `reconnect` or `disconnect`. Testing identity can incur charges. Disable stops local use immediately. If X cannot remove the mention subscription, a toast and an Alert warn that charges may continue. Temporary cleanup failures retry after approximately 1, 2, 4, 8, 16 and 32 seconds, then every minute, respecting longer server delays. These retries resume after restart and stop when you enable the account. A permanent rejection pauses cleanup and leaves the warning visible. Correct the app credentials or reconnect the account to try again. OpenVibely can refresh the disabled grant for this cleanup only. If X rejects the refresh grant as invalid, reauthorize the account or remove the subscription directly in X.

If X rejects an enabled account’s refresh token as invalid, Settings shows **Reconnect required**. One **Organization** alert appears for the account, including posting-only accounts. Organization owners and admins can see it even if no project has access. Other members see it when they can access a project assigned to the account. Repeat OAuth sign-in with the existing `Connection` and current `Revision` to clear the warning. The `reconnect` operation alone only restarts the connection.

If a subscription remains, disconnect refreshes expired access before attempting removal and revokes the latest refresh token. Local credentials are removed even if X cannot confirm cleanup. Check `revoked` and `unsubscribed`, remove any remaining Activity subscriptions in X and revoke access directly in X if needed. Shared app credentials remain for other accounts.

## Legacy migration

X requires OAuth 2.0 for both sending and receiving. Legacy OAuth 1.0a credentials are no longer used. For a single-project default-organization installation, include `Migrate: true` in a fresh OAuth 2.0 authorization for the **same numeric account**. The server preserves historical tasks and cursor data and imports identifiable completed receipts. Shared or mismatched installations require explicit account setup. The old tokens are never converted. Retire them in X once verified.

After migration, review sender permissions, pending work and schedules. Check **Channels → Permissions → Outbound** and use `send_message` with `action=list` to find the sending `connection_id`. Update scheduled prompts to specify that connection and an explicit destination, such as `x:me` for a public post or `x:user:USER_ID` for a DM.

See [personal accounts without developer credentials](x-personal-account-feasibility.md) for the separate access question.
