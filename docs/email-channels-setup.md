# Email Channel Setup

OpenVibely can poll a dedicated email inbox with IMAP and reply by SMTP. Email messages from authorized senders are routed into the same Chat/task orchestration used by Slack and Telegram.

Legacy Email settings are not imported. Before enabling polling, check unread messages and [configure a new mailbox and project permissions](channels-setup-and-recovery.md). Keep the original `mail-grant.key` with protected backups.

## Configure Email

1. Open `Channels` and choose `+ Add Channel` then `Email`.
2. Select a provider preset, such as Gmail, Outlook / Microsoft 365, Yahoo Mail, Fastmail, or iCloud Mail.
3. Enter the dedicated inbox address and app password.
4. Choose **Custom IMAP/SMTP** to edit hosts and ports. When editing, leave the password blank to keep it or enter it again if either host changes. Saving server changes verifies both logins without sending a message.
5. Set the polling interval (15 seconds by default, minimum 5). Automatic task replies are on by default. Turning them off leaves explicit sends available under the existing outbound permissions.
6. Review the [incoming mail options](#incoming-mail-options) before saving.
7. In **Channels → Permissions → Access**, select the project, enable the mailbox and save. In **Channels → Permissions → Inbound → Senders**, enter addresses for the mailbox or the Email provider default. Choose **Access list** to admit those senders. Editing the list alone leaves the mode unchanged.

**Off** blocks inbound triggers. **Allow all** admits any valid sender subject to project and identity checks. Previously globally restricted Allow all policies become Access lists on upgrade. Select Allow all again only if you intend to expand access.

When OpenVibely requires login, select **Run as** for each Access list address or choose a default **Run as for Allow all**. Each assigned project checks its own rules. The selected user must have edit access. Missing or revoked mappings block execution. Allow all lets any sender who passes verification trigger work with the selected user’s privileges, so use a user with limited access.

OpenVibely checks the message’s DKIM signature using DNS. The signing domain must match the From domain exactly and sign the body, From, Message-ID and any Subject, Content-Type and Content-Transfer-Encoding headers. A signed To or Cc must include the mailbox address, so Bcc-only messages cannot trigger work. Some providers and forwarding services omit required signatures. Those messages stay unread and do not trigger work. DKIM verifies the signing domain, not the individual behind an address. Only delegate to senders whose domain you trust to enforce sender addresses.

## Incoming mail options

Open **Channels → Connections**, edit a mailbox and choose **Save** after changing its settings. Both options start off and apply to every project sharing that mailbox.

- **Skip incoming attachments** keeps the message text and ignores attached files. Leave it off if tasks need those files.
- **Mark existing unread messages as seen on start** marks all unread messages in the inbox as read before processing new mail. This changes the mailbox for everyone who uses it, including messages from senders outside the access list. Those messages do not start tasks. Use it when connecting a mailbox with a backlog you want to skip.

The second option takes effect when you enable it on a running mailbox, start or resume polling, restart OpenVibely or move to another IMAP server. A routine poll or automatic retry does not repeat the initial sweep. **Test** only checks the connection. If you want to skip the backlog just once, clear the option and save after the first successful poll.

## Outbound Targets

The Email channel also supports prompt-initiated outbound messages from Chat through the `send_message` tool. Use `Channels` -> `Outbound Message Targets` to save recipient addresses, friendly names such as `client`, an optional home recipient, and an optional default subject. Outbound Message Targets are project-scoped and separate from inbound sender permissions. These sends reuse the Email channel's existing SMTP settings; there is no separate outbound SMTP configuration.

## Behavior

OpenVibely polls unread inbox messages, ignores self-sent messages, and skips common automated/list messages. Authorized messages go to Project Chat by default. Choose **Task** under **Channels → Routing** to create a task directly. Enable `Send task completion/failure replies by email` to send task results back to the original thread.

With routing set to **Off**, the project ignores incoming messages. They stay unread unless another project sharing the mailbox accepts them. Turning routing back on only affects new messages.

If a task cannot be created because of invalid settings or denied access, the affected project receives an alert. OpenVibely stops retrying that message for that project. Check the routing rule and the sender’s **Run as** permissions, then send a new message to try again. Temporary failures retry automatically. In a shared mailbox, each project handles the message independently. If no project accepts it, the message stays unread.

Threaded replies preserve `In-Reply-To`, `References`, and a single `Re:` subject prefix. The first implementation sends plain-text UTF-8 replies.
