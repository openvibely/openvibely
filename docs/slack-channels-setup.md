# Slack Channels Setup (Socket Mode + OAuth)

This runbook covers Slack setup for OpenVibely `/channels` integration and common local-dev OAuth issues.

## Required Slack App Values

From your Slack app config, you need:

- `Client ID`
- `Client Secret`
- `App-Level Token` (`xapp-...`) for Socket Mode
- Bot token (`xoxb-...`) only if you use manual override mode

OpenVibely uses Socket Mode, so the app-level token is always required.

## Required Slack App Configuration (Easy To Miss)

Even with valid tokens, OpenVibely will not receive messages unless Slack app settings are enabled correctly.

In your Slack app:

1. Enable `Socket Mode`
2. Create/use an app-level token with scope `connections:write` (`xapp-...`)
3. Enable `Event Subscriptions`
4. Subscribe to bot events:
   - `app_mention`
   - `message.im`
   - `message.channels` if the bot should receive screenshot/file-share messages from public channels
   - `message.groups` if the bot should receive screenshot/file-share messages from private channels
   - `message.mpim` if the bot should receive screenshot/file-share messages from multi-person DMs
5. Ensure the bot token has these OAuth scopes:
   - `app_mentions:read`
   - `users:read` to verify Slack user IDs in Permissions
   - `channels:read`, `groups:read`, `im:read`, and `mpim:read` to verify public channels, private channels, DMs, and group DMs
   - `channels:history`
   - `groups:history`
   - `im:history`
   - `mpim:history`
   - `chat:write`
   - `im:write` for outbound direct messages to authorized Slack users
   - `files:read`
6. Reinstall the app to the workspace after changing scopes/events

If message events are missing, you may see a valid token test but no message handling. If `files:read` is missing, text messages may work but screenshots/files attached to Slack messages cannot be downloaded into OpenVibely. If `im:write` is missing, the `send_message` tool may be unable to open a direct-message destination for an authorized Slack user ID such as `slack:U123...`. In channels, Slack may deliver file shares as `message.*` events instead of `app_mention`; OpenVibely only processes those channel message events when the text explicitly mentions the bot.

## Two Bot Token Modes in OpenVibely

In Slack modal, `Bot Token Source` has two options:

1. `OAuth Callback Token (Recommended)`
   - Click `Connect` on the Slack card.
   - Slack returns a bot token on callback and OpenVibely stores it.
2. `Manual Override Token`
   - Paste an `xoxb-...` token directly in `Bot Token Override`.
   - Useful when OAuth callback cannot be completed locally.

## Assign the installation

Choose a connection name and save. In **Channels → Permissions → Access**, select your project, enable the installation and save. Review **Channels → Permissions → Inbound** in each assigned project. Verify sender and channel IDs in the intended Slack workspace and check the Run as binding where required. Review reply and DM permissions separately. See [Channels setup and recovery](channels-setup-and-recovery.md) for inheritance and bulk changes.

## Updating an existing installation

If Channels reports missing read scopes, add the listed scopes under **OAuth & Permissions → Bot Token Scopes** in the Slack app. Edit the existing connection in OpenVibely and choose **Reconnect Slack** to approve the expanded access. For a manual token, reinstall the app in the workspace and update the bot token in the existing connection. Keep the connection in place to preserve its assignments and permission lists.

## Local OAuth: HTTPS Redirect Requirement

Some Slack apps enforce HTTPS-only redirect URLs.

Typical Slack UI errors:

- `redirect_uri did not match any configured URIs`
- `Please use a complete URL beginning with https (for security)`

If you see this while running locally (`http://localhost:3001/...`), use one of these:

1. Use an HTTPS public URL (tunnel) and add exact callback URL in Slack
   - Example callback: `https://<your-tunnel-domain>/channels/slack/callback`
   - In Slack app: `OAuth & Permissions` -> `Redirect URLs`
   - URL must match exactly (scheme, host, port, path, trailing slash).
2. Use `Manual Override Token` mode in OpenVibely for local dev.

## Quick Local Fallback (No OAuth Callback)

In `/channels` -> Slack modal:

1. Fill `Client ID`, `Client Secret`, and `App-Level Token (xapp-...)`
2. Set `Bot Token Source` = `Manual Override Token`
3. Paste `Bot Token Override (xoxb-...)`
4. Save and test connection

You can later switch `Bot Token Source` back to OAuth mode after setting up HTTPS callback.

## Troubleshooting: "Connected" But Bot Does Nothing

If you DM the bot or mention it and nothing happens:

1. Verify Socket Mode is turned on in Slack app settings
2. Verify Event Subscriptions are enabled with `app_mention` and `message.im`
3. Verify `xapp` and `xoxb` come from the same Slack app/workspace install
4. Reinstall app after any Slack scope/event changes

Important: OpenVibely's `Test` button validates bot auth/token health. It does not fully prove Socket Mode event delivery by itself.

## Outbound Targets

Save Slack destinations in **Channels → Outbound Message Targets** for use with `send_message`. Configure outbound access separately in **Channels → Permissions**. Saving a destination does not authorize sends.

- **Channel** – paste the Slack channel ID (e.g. `C0123ABC`), optionally add a thread timestamp, and give it a friendly name such as `ops` so Chat can target `slack:#ops`.
- **User DM** – paste a Slack user ID (e.g. `U0AQYLJR14Y`) to identify the recipient. To reference a saved user DM target explicitly, use `slack:user:<user_id>`.

These sends reuse the configured Slack bot token and permissions. The bot must have `im:write` to open DM channels when using User DM targets.

## Task Follow-Ups

Slack-created work still belongs to the normal OpenVibely task flow. If an approved user replies with clarification before the first execution has started, OpenVibely keeps that reply with the task so it can be applied as follow-up context when execution begins.
