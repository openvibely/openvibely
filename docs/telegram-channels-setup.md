# Telegram Channels Setup

This guide covers Telegram setup from `/channels`.

## What Telegram Channel Is For

Telegram channel integration lets you interact with OpenVibely from Telegram instead of only from the web UI.

Why teams use it:

- Create or manage tasks from mobile/chat.
- Ask project questions quickly without opening the app.
- Receive task completion/failure notifications where you already communicate.

## What You Need

- A Telegram bot token from [BotFather](https://t.me/BotFather).
- An OpenVibely project to receive messages.

## Add Telegram Channel

1. Open **Channels → Connections**, choose **Add Channel** and select Telegram.
2. Enter a name and the bot token. Choose **Save**. Under **Channels → Permissions → Access**, select your project, enable the bot and save.
3. Open the saved card and choose **Test**. Check that there is only one active poller for this bot. Preserve its offset on reconnect.
4. Under **Channels → Permissions → Inbound**, review the sender, private chat and group rules supported by this account. Verify numeric IDs and the Run as user where required. Choose **Access list** for restricted senders and save. Review the [permissions and assignments](channels-setup-and-recovery.md) for each receiving project.

## Message Settings

`Send task responses to Telegram` controls whether Telegram-created tasks send completion/failure responses back to the creator.

Turn it on when you want async feedback in Telegram. Turn it off if notifications are noisy.

`Telegram Rich Messages V2` is enabled by default. When supported by Telegram Bot API 10.1, OpenVibely sends assistant responses and task notifications with richer Markdown rendering, including better handling for structured output such as tables and code blocks. If Telegram does not support rich messages or rejects the rich payload, OpenVibely falls back to Telegram MarkdownV2 and then plain text.

Turn Rich Messages V2 off only if you need the legacy edit-based Telegram formatting path.

## How Users Interact With the Bot

Users can send normal natural language messages (same idea as `/chat`).

Managed bots use saved project assignments. Review them in **Permissions → Access** before inviting senders.

## Outbound Targets

Chat can send outbound Telegram messages through the `send_message` tool when you save Telegram destinations in `Channels` -> `Outbound Message Targets`. Outbound Message Targets are project-scoped and separate from inbound permissions. Save the chat ID, optionally add a topic/thread ID, and give it a friendly name such as `alerts` so Chat can target `telegram:#alerts` within the current project. These sends reuse the configured Telegram bot.

## Task Follow-Ups

Telegram-created work still belongs to the normal OpenVibely task flow. If an authorized user replies with clarification before the first execution has started, OpenVibely keeps that reply with the task so it can be applied as follow-up context when execution begins.

## Troubleshooting

- `Connection failed: Bot is not running`: Save token again from the Telegram modal.
- Bot receives messages but does nothing: check the effective sender and chat rules in **Permissions → Inbound**.
- Wrong project context: review all projects assigned to the bot.
- Rich formatting looks wrong or unsupported: edit the Telegram channel and turn off `Telegram Rich Messages V2` to use the legacy formatting fallback.
