# Automation Graphs User Guide

Use `/automations` to build project-scoped workflows and monitor their current state. Automation Graphs reuse the existing Tasks, Scheduler, Alerts, GitHub integrations, workers, queues, validation, lifecycle, and approval boundaries. They do not run arbitrary code or introduce another executor.

## Create an Automation

Open `/automations`, select `New Automation`, and choose a starting point.

| Starting Point | What It Does |
|---|---|
| `Template` | Starts from Native SDLC or GitHub SDLC. |
| `Describe` | Generates a browser-local design from a natural-language description for you to review. |
| `Custom` | Opens the builder with an empty custom graph. |
| `Import` | Opens a `.yaml` or `.yml` file as a new draft. |

For Import, choose the destination project and check its server. The YAML (up to 64 KiB) stays in your browser until you click `Import`. That sends the text through the current OpenVibely instance to the selected project for preview. Complete any missing settings in Graph. If parsing fails, correct the text in YAML view.

All four paths use the same builder and validation rules. Nothing becomes active until Save succeeds. Refreshing or navigating away discards unsaved edits.

To reuse an eligible saved design, open its card or Live actions menu and select `Duplicate`. Internal Vision Driver Automations remain editable but are not eligible for duplication. Duplicate opens the same builder with the complete saved graph, an editable `Copy of <name>` default name, and no saved Automation identity. Opening, refreshing, or abandoning this draft creates nothing. Save validates and atomically creates a new Automation with independently owned Tasks and Schedules while leaving the source Automation and its lifecycle, resources, and history unchanged.

## Build The Graph

The builder has two synchronized views and a node details side panel. Graph opens by default. Choose Graph or YAML from the top-right kebab menu; a highlighted row identifies the selected view.

| View | Purpose |
|---|---|
| `Graph` | Add, move, delete, and connect nodes on the visual canvas. |
| `YAML` | Edit the complete Automation definition directly. The node panel and breadcrumb name editor are unavailable in this view to protect YAML edits. Switching back to Graph parses and validates the YAML before rebuilding the canvas. |

In Graph, select `Add node`, choose a supported capability, and drag from one node's right output handle to the next node's left input handle. Click a node to open its details in the resizable side panel while keeping the graph visible. The panel uses the same tabs, property pickers, and dialogs as task details. **Details** contains compact property rows and prompt/goal editors. **Schedule** appears on Schedule nodes. Click the summary to choose a local start date and time, repeat interval, and context behavior using the task schedule picker. For an existing Schedule node, the picker shows the linked task’s next run when available. Saving unrelated edits preserves the task’s current schedule, even if it changed while the editor was open. The YAML `run_at` field keeps the original start of the recurrence. Schedule execution is controlled by the automation’s Pause/Resume state. **Connections** lists incoming and outgoing transitions and links to connected nodes. Adding a node keeps the name entered in the Add node dialog and automatically opens its details panel. Use the panel toggle in the page toolbar to collapse it or reopen the last selected node, or press Escape to close it. On smaller screens it appears as an overlay. Choose a property value or use Apply in a dialog to update the draft; Cancel discards that dialog’s edits. Use Save to persist the automation. Switching nodes keeps the current panel tab when applicable, otherwise returns to Details. The saved automation preview uses the same tabs with read-only values.

| Node | Purpose |
|---|---|
| `Schedule` | Starts work once or on a recurring schedule. |
| `Task` | Defines project work, optionally assigned to an Agent. |
| `Create notification` | Creates a Native Alert notification when connected work runs. |
| `Human approval` | Waits for a person to approve or reject the notification in Alerts. |
| `Approved inbox` | Processes approved work on its schedule using the connected implementation or publication path. |
| `Publish to Channel` | Sends approved messages to a fixed destination or an exact matching recipient or thread. |
| `Native implementation` | Performs approved implementation work inside OpenVibely. |
| `Create GitHub issue` | Creates a supported GitHub issue handoff. |
| `Human assignment` | Waits for the issue to be assigned in GitHub. |
| `GitHub inbox` | Creates implementation work from the assigned issue. |
| `Open pull request` | Opens or reuses the implementation pull request. |
| `Human review` | Waits for the configured GitHub review state. |
| `Outcome` | Marks the successful terminal result. |

## Publish reviewed messages

1. Open **Channels → Permissions** for the project. Enable the send action and add the recipient, channel, chat or topic to the appropriate **Outbound** list. Check the sending account before drafting.
2. Choose **New Automation → Custom**. Build the approval path in Graph or paste a definition in YAML and switch back to Graph. Configure the source task and the **Approved Inbox** schedule.
3. Open **Publish to Channel**, choose **Fixed destination** and select the account and destination. For a Slack or Discord channel, leave **Thread ID or link** blank to start a channel post, or paste a thread link or ID to reply in that thread. Save and choose **Run now**, or wait for the schedule.
4. In **Alerts**, inspect the publication. Verify the source task, account identifier or fingerprint, target, subject and exact public message. Check the evidence under **Private context**. Only the public body and applicable subject go to Channels.
5. Choose **Approve publication** to queue that version. The next Approved Inbox run sends it. **Run now** also checks the inbox and can start a new drafting run. Review the attempt in Alerts and the outcome on the automation graph.

If an older automation references a removed saved target, select a current Outbound destination in the node and save again.

For a weekly changelog in one thread, paste a Slack message link or a Discord thread link into the node once. Slack links to replies use the original message timestamp. Discord checks the thread’s parent channel before delivery. Verify the thread ID in Alerts before approving. If delivery to the thread fails, OpenVibely never retries as a channel post. Changing or clearing the thread dismisses outstanding reviews for the previous destination.

In YAML, use a quoted `thread_id` alongside `destination`, for example `config: {destination: "<destination ID>", thread_id: "1734567890.123456"}`. OpenVibely saves the resolved ID when you paste a link.

**Edit draft** and **Save for review** replace the proposed copy and clear any queued approval. Review the saved version again. **Regenerate** is available only while a draft is pending review. It rejects the draft only after OpenVibely queues its source task again. If queueing fails, the draft stays pending. A queued task can still fail or produce no new proposal. Review any new proposal separately. **Reject** stops the proposal. Once delivery begins, editing and cancellation of that send are unavailable.

For example, a weekly release summary can follow `Schedule → Create notification → Human approval → Approved Inbox → Publish to Channel → Outcome`. Connect the **approved** result to the inbox. The action uses `role: publish_to_channel` and `config: {destination: "<destination ID>"}`. Choose the destination in Graph after generating a workflow with Describe. Credentials stay in Channels. Duplicating the workflow copies its configuration, never its approvals.

The scheduled task drafts the message and calls `create_notification` with the public text in `body`, private evidence in `message` and an optional subject in `metadata.subject`. If you omit the subject, new destinations use the notification title. The review shows the saved text after trimming surrounding whitespace. The inbox and publication action run in Go without a model call or implementation task. You can omit `prompt` from the Approved Inbox configuration when it connects to Publish to Channel. If you omit `category` or `priority` on that inbox, OpenVibely defaults them to `scheduled` and `2` respectively. Saving also drops unused `goal`, `agent_ref`, and `model_config_id` values from that inbox. An implementation inbox still requires a prompt and validates any agent or model you select. A Native implementation approval can only authorize its existing implementation workflow.

### Match individual replies

Use **Matching destination** when each finding may have a different recipient. Set `config: {destination_mode: matching}` on **Publish to Channel** and omit `destination` and `thread_id`. Existing graphs default to **Fixed destination**. The other nodes need no configuration changes.

Before running the automation, ask **Project Chat** to list outbound destinations and their connection IDs using `send_message` with `action=list`. Copy the `connection_id` for the intended sending account into the source task’s prompt and tell it to use that value in `metadata.connection_id`. Publishing tasks cannot call `send_message`, even to list destinations.

The source task calls `create_notification` once per finding. Put the suggested response in `body`, the context in `message` and the original public HTTP or HTTPS link in `metadata.original_url`. When the exact identifiers are known, include these string fields in `metadata`.

| Field | Meaning |
|---|---|
| `platform` | Provider key, such as `telegram` |
| `connection_id` | ID of the sending account supplied in the source task’s prompt |
| `target_kind` | `user` or `email` for a recipient, `channel` or `chat` for a thread |
| `target_id` | Exact recipient, channel or chat ID |
| `thread_id` | Exact thread ID, or an empty string for a direct recipient |

For Slack and Discord, supply the permitted parent channel in `target_id` and the root Slack message timestamp or Discord thread ID in `thread_id`. New threads use the same parent channel permission. Telegram topics still require an exact match.

At creation, OpenVibely checks for one matching destination in the project. A matching reply requires the same review and approval as fixed publishing. Check the recipient and thread against the source before approving. The link is for human inspection only. OpenVibely cannot verify that the proposed identifiers belong to the linked conversation.

Missing identifiers, ambiguous matches, account-wide posts and channels without a specific thread produce informational alerts. This also works when the project has no configured destinations. Inspect the finding, use **Copy Response** and **Open Original** to reply manually, or **Dismiss** to mark it read and close it. **Open Original** appears only for a valid web link. These alerts never enter Approved Inbox, even if you add a matching target later.

Publishing tasks restrict registered application tools that could bypass review. Other scheduled tasks use their ordinary permissions. A prompt asking for reports only does not enforce a permissions boundary.

### Check delivery and recover

- **Oversized X posts** must fit the 280 weighted character limit before approval. Choose **Edit draft**, shorten the message, and save it for fresh review. This also works for previously failed oversized posts when delivery never started and the original destination and account are still current.
- **Unclaimed** on an approved publication means it is queued. Check the inbox recurrence and whether the automation is enabled. Changing the inbox schedule preserves pending drafts and queued approvals. Removing the publishing path, switching its destination or deleting the automation invalidates outstanding reviews. Changes to Outbound permissions or the sending account can require a new review even if only a credential was rotated.
- **Claimed** means the attempt has started. An interrupted attempt stays protected against resending across restarts. If the first attempt is interrupted, startup or periodic maintenance marks delivery unconfirmed when the 30-minute lease expires, even if the automation was deleted or replaced. You can then delete the alert. Retry stays blocked because the provider may have accepted the message.
- **Rate limited during a multipart Discord or Telegram publication** — The alert stays **Claimed** while the queue waits. The queue resumes when the limit expires, even if the wait exceeds 30 minutes, provided the original 24-hour approval is still valid. It checks the approved message, destination and permissions again before sending the first unsent part.
- **Completed** records the destination, attempt time and any message ID returned by Channels. A provider URL appears as a link when available. Some providers return only success. Provider formatting, length and account restrictions still apply.
- **Failed** includes a delivery explanation. If delivery definitely did not start, restore access to the reviewed account and choose **Retry on next inbox run** when offered. For changed content or destination, create a fresh proposal. If acceptance is uncertain, check the provider directly before considering any new proposal. The inbox never automatically repeats an uncertain send.

## YAML Schema

The canonical document has these fields:

```yaml
schema_version: 1
name: Daily review
description: Review one focused area each day.
automation_type: custom
adapter_key: custom
nodes:
  - key: review
    name: Review requests
    type: trigger
    role: fixed_schedule
    config:
      prompt: Review one request.
      goal: ""
      category: scheduled
      priority: 2
      run_at: "09:00"
      repeat_type: daily
      repeat_interval: 1
      enabled: true
      clear_context_on_start: true
    position: {x: 0, y: 0}
  - key: follow_up
    name: Follow up
    type: agent_task
    role: task
    config:
      prompt: Follow up on the review.
      goal: ""
      category: backlog
      priority: 2
    position: {x: 260, y: 0}
edges:
  - key: review_to_follow_up
    from: review
    to: follow_up
    from_port: right
    to_port: left
    label: ""
    condition: {}
```

Top-level metadata is `schema_version`, `name`, `description`, `automation_type`, `adapter_key`, `nodes`, `edges`, and optional `assumptions` and `warnings`. A node has `key`, `name`, `type`, `role`, `config`, and optional `position`. An edge has `key`, `from`, `to`, optional ports and label, and optional `condition`.

Node types, roles, and configuration fields are constrained by the selected adapter. Task and schedule configuration supports prompts, optional goals, categories, priority, agent references, skills and source files where the selected node supports them, and recurrence settings. Maintained templates are stored as canonical YAML and decoded through this same boundary when selected. Retained template nodes preserve their specialized runtime behavior; custom nodes use the existing Custom Automation capability rules. `position` is optional: omitted positions receive a deterministic preview layout during normalization. Moving a node in Graph mode writes its position to YAML; configuration changes made in the node panel also update the same browser-local definition.

## Validation and Save

YAML is decoded, normalized, and validated through the compiler's non-persisting preview path before Graph renders the submitted browser-local document, and Save uses that same validation before its atomic compiler transaction. There is no separate Preview button. Switching from YAML to Graph parses the document and rebuilds the interactive canvas without persisting or creating resources. Validation includes project capabilities and agent selection as well as malformed YAML, duplicate keys, aliases, unknown document fields, unsupported values, unsupported configuration, invalid references, invalid ports, duplicate keys, dangling endpoints, cycles, invalid topology, and all existing safety checks. Parse and validation errors are shown in the editor. They create no resources and leave the current saved graph and resources untouched.

Save atomically creates or replaces the one current graph and its owned Task/Schedule bindings. If validation or resource creation fails, the transaction is rolled back and the previously saved graph remains active. The saved graph remains a point-in-time prompt/configuration snapshot. Reopening, template registration, and YAML serialization never silently upgrade prompts or recreate runtime resources. Editing a compatible Automation retains its stable Automation identity and the existing ownership/provenance rules for pending Native and GitHub work.

## Monitor And Run

On a saved Automation, Graph shows the current rendered state. Clicking a node opens its saved configuration in a read-only side panel; YAML shows the same definition in a read-only view. Switching views creates no resources. Edit opens a browser-local copy; the existing saved graph continues to run until an atomic Save succeeds.

The live view refreshes while visible. The side panel for Schedule and Task nodes includes an Open task link when a project task is bound, and tracked GitHub pull request state is refreshed automatically when it becomes stale.

Select `Run` from a live Automation, or `Run now` from its portfolio menu, to queue a manual run without changing its saved schedule cadence.

## Disable, Enable, Or Delete

| Action | Effect |
|---|---|
| `Disable` | Prevents new scheduled admissions while preserving the saved graph. |
| `Enable` | Allows eligible disabled work to enter execution again. |
| `Delete` | Removes the Automation and Automation-owned trigger schedules when deletion is safe. Existing domain tasks remain. |

Editing a disabled Automation does not activate it. Saving preserves its current lifecycle state.

## Update A Maintained Template

Native SDLC and GitHub SDLC Automations show `Update to latest template` when a newer maintained template revision is available.

Updating replaces the current nodes, connections, prompts, and schedules with the latest template. The Automation name and lifecycle state are preserved, but template customizations are not merged. Review the confirmation before applying the update.

## Human Review Boundaries

Native approval is completed by a person in Alerts. GitHub assignment, pull-request review, merge, release, and deployment remain human-controlled. A YAML document cannot grant itself approval or bypass graph validation, provenance, lifecycle, authorization, resource ownership, or approval boundaries.

## Related Guides

- [Tasks User Guide](./tasks-user-guide.md)
- [Agents User Guide](./agents-user-guide.md)
- [Schedule User Guide](./schedule-user-guide.md)
- [GitHub Autonomous SDLC User Guide](./github-autonomous-sdlc-user-guide.md)
- [OpenVibely-Native Autonomous SDLC User Guide](./openvibely-native-autonomous-sdlc-user-guide.md)
