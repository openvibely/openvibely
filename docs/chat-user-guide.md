# Chat User Guide

Use `/chat` to orchestrate work across tasks in a project.

## What This Page Is For

Chat is your single control center for everything happening in a project. Describe what you want — a bug fix, a new feature, a refactor across multiple files — and Chat creates the tasks, runs them in parallel, and reports back. No terminal, no separate AI windows, no manual task wiring. One conversation drives the whole project.

## Chat As Your Single Control Center

The fundamental idea behind Chat is that you should never need more than one window open. Instead of keeping a terminal running, a separate AI session for research, another for writing code, and a third for tests, you stay on the Chat page and describe what you want done. OpenVibely creates the tasks, runs them, and reports back — all from that one conversation.

This matters most when a goal has multiple parts. Say you want to add a new feature with backend changes, frontend wiring, and tests. Rather than creating each task manually, switching between them, and tracking what finished, you describe the goal once in Chat and ask it to break the work apart. Chat creates the task cards, starts the independent ones in parallel, and remains the place you return to ask what is done, what is blocked, and what should happen next.

Chat embeds clickable task links inline as it creates work, so you can jump to a task detail, review the diff, send a follow-up, and come back to Chat without losing your place in the conversation.

**What Chat can orchestrate from a single conversation:**

- Create one task or many tasks from a single natural-language request
- Set a persistent goal on a task so the Goal Agent drives it to completion automatically
- Execute tasks and report their status back into the conversation
- Send follow-up instructions into individual task threads
- Inspect task state, changes, agent output, and lifecycle events
- Schedule work, manage alerts, save and operate repeatable Automation workflows, and coordinate across the whole project
- Send outbound messages to permitted recipients through Slack, Telegram, Discord, X or Email
- Accept steering or queue new prompts while a response is already in progress
- Answer structured clarification questions in place before Chat continues

## Files in Computer-Enabled Tasks

These operations belong to a saved task with computer use enabled, not an unscoped project Chat desktop.

Attach files through the task composer. Uploading an attachment does not automatically copy it into the computer. The model can read the attachment normally, or copy it when a browser or command inside the computer needs it.

| Request | Tool behavior |
|---|---|
| “Copy this attached PDF into the computer.” | `computer_attachment` with `action: "to_computer"` copies the attachment and supplies a computer path. |
| “Share the PDF you made so I can download it.” | `computer_attachment` with `action: "from_computer"` publishes through the same artifact publisher as `publish_file`, returning a download link and making it available in the Files gallery. |
| “Copy this source file into the computer to test it.” | `computer_transfer` copies from the task worktree into the computer. |
| “Bring that source file back into my worktree.” | `computer_transfer` copies from the computer into the worktree. |

Each is one tool call, not a chain of tool names. Transfers are limited to 25 MB per file and existing destination files are not overwritten. Published artifacts remain available after the computer stops. Files merely stored inside the computer are not published automatically. Host paths are not usable inside the computer until transferred.

## How Chat Writes Task Prompts

When Chat creates a task, it does not paste your words verbatim. It rewrites your request into a detailed, actionable instruction the executing agent can work from immediately.

If you say "fix the login bug," Chat creates a prompt along the lines of "Debug and fix the login bug that prevents users from signing in. Investigate the authentication flow, identify the root cause, and implement a fix with tests." The agent receives something specific enough to act on — you never had to spell all that out.

This matters because the coding agent that runs the task has no memory of your conversation. The task prompt is everything it knows. A thin prompt produces thin results. Chat's rewrite closes that gap automatically.

**What gets embedded in the rewritten prompt:**

- The intent and scope of your request, expanded into a clear instruction
- Any file paths, code snippets, or configuration you pasted into Chat — included verbatim so the agent acts on the exact code you showed it
- Screenshots or attachments referenced alongside the relevant instruction
- Concrete acceptance criteria or constraints you mentioned in passing

You can always open the task and read the full prompt Chat wrote. If it missed something, edit it before the task runs.

## Chat Input Controls

At the bottom input bar you can set:

- Model selector: `Auto`, `Default`, or a specific configured model
- Mode selector: `Orchestrate` or `Plan`
- Attach files
- Speech-to-text (microphone)

Then send with Enter (Shift+Enter for new line).

The model picker supports search, provider groups, saved favorites, and supported reasoning-effort overrides. Command/Ctrl+M opens or closes it. Draft text and model selections are retained in their project or task context while navigating.

## Plan And Orchestrate Modes

The chat input includes a mode selector. OpenVibely defaults to `Orchestrate` when no mode is selected, and the selected mode is remembered per project in the browser.

| Mode | Use It When | Behavior |
|---|---|---|
| `Orchestrate` | You want Chat to help create, inspect, or coordinate real project work. | Enables action-oriented chat tools such as creating and managing tasks, reading project state, and coordinating workflow actions. |
| `Plan` | You want to think through an approach before anything is created or changed. | Keeps the conversation planning-oriented and limits action tools so the assistant can analyze, propose steps, and refine the plan first. |

A good default workflow is to start in `Plan` for vague or risky work, then switch to `Orchestrate` when the next task is clear. When a `Plan` turn finishes, Chat surfaces a prompt to continue in `Orchestrate` mode so you can move from analysis to action without manually switching.

## Clarification Questions

When Chat needs a bounded decision before continuing, it can show one to three question cards directly in the conversation. Each card presents two or three described choices, identifies the recommended choice when one is available, and also accepts a custom answer. Use `Recommended and move forward` to accept the suggested path quickly, or move through the cards and submit your own selections together.

Pending questions survive page refreshes and application restarts, so you can return to the same decision without losing the request. This interactive question flow is available in web Chat; task-thread follow-ups continue to use normal messages.

## Parallel Task Example

When a goal has multiple independent parts, ask Chat to split them explicitly:

```
Plan the changes needed for OAuth login, then create separate tasks for backend routes, UI wiring, tests, and docs. Run the independent tasks in parallel where possible and keep this chat updated as they finish.
```

In `Orchestrate` mode, Chat creates multiple task cards and can execute them immediately. Each task keeps its own status, thread, lifecycle events, diff review, and worktree actions — but the original Chat page stays the place to ask what is done, what is blocked, and what comes next.

## What Stays Centralized

- The selected project context stays fixed for the whole conversation.
- Chat history keeps the original goal, plan, and follow-up decisions together in one place.
- Task links produced by Chat open the relevant task detail without leaving the project workflow.
- Running chat turns can accept steering or queue follow-up prompts instead of forcing a new session.

## Sending Messages Through Channels

In `Orchestrate` mode, Chat can save repeatable Automation workflows from maintained templates, descriptions, or reviewed Automation YAML, then run, pause, or resume saved Automations by ID or exact unambiguous name. Channel-origin Chat from Slack, Telegram, Discord, and Email uses the same project-scoped Automation save and lifecycle paths as web/API Chat; `Plan` mode can preview Automation designs but cannot save or operate them.

In `Orchestrate` mode, Chat can use `send_message` to send text through configured connections. Review **Channels → Permissions → Actions** and **Outbound** before sending.

Examples:

```text
Email alice@example.com saying the deploy finished cleanly.
Send "standup moved to 10" to slack:C0123ABC.
Message telegram:-1001234567890:42 that the backup completed.
```

Specify the destination ID or email address. If several accounts can reach it, specify the sending account too. Ask Chat to list available destinations and sending accounts if you are unsure. With **Allow all**, Chat can identify an account by name even when its access list is empty. You still need to provide the destination ID or address.

For a task with a verified channel origin, you can also ask “Reply to the original conversation with the approved draft.” OpenVibely resolves the task's original account and destination, even if the most recent instruction came from somewhere else. This preserves email threading and channel threads or topics where applicable. If it can't verify the original route, it stops without guessing a recipient.

An explicit reply uses **Send** permissions even when automatic replies are disabled. **Off** blocks the request, **Ask** sends the exact message and destination to Alerts for approval, and **Allow** permits delivery subject to recipient rules and any mandatory provider approvals. Drafting a reply in a manual follow-up doesn't send it.

## Chat History

- Messages stream in real time.
- Task markers in responses are converted to clickable task links.
- `Clear Chat` is available from the top-right menu.

## Attachments

- Add files with the paperclip button or drag-and-drop.
- Attachments are included with the message turn.

Use attachments whenever the answer depends on local file content or visual context.

Pasting 5,000 or more characters into the Chat or task composer creates a compact pasted-text card. Click the card to edit the full text, then Save or Cancel (clicking outside also cancels); use × to remove it. “Show in composer” moves the card’s full text into the message field, with the cursor at the end. You can add multiple cards and type instructions alongside them. Sending includes your instructions followed by the full text of each card in paste order. Text and cards clear together after the server accepts the message. If sending fails, the draft stays available. New or edited cards are preserved when an earlier send finishes.

## Queueing And Steering

If Chat is already responding, a new prompt can become queued input for the next turn. When the UI offers active-turn steering, a prompt can instead redirect the current response. This keeps the project conversation responsive without forcing users to open another thread just to add context or correct scope.

Pending queued messages and steering instructions offer an edit action before delivery. The editor temporarily holds a message from dispatch; saving or cancelling releases the hold. Already-delivered instructions cannot be edited.

Context compaction progress is shown in response activity. Recovery checkpoints preserve compacted conversation state across restarts and provider changes, including tool exchanges and queued steering. Compaction summarizes older context to leave room for continued work; it does not create project memory.

Mermaid diagrams, SVG, and math render as complete blocks arrive during streaming. Long conversations render visible transcript content incrementally and preserve your position during unchanged refreshes.

## Conversation Appearance

Open **Settings → Appearance** to choose full-width or focused conversations, show or hide assistant bubbles, and adjust bubble/composer surface contrast. These settings apply to both Chat and task threads. On wider windows, the searchable task sidebar lets you open project tasks without returning to the board.

## Documents and File Previews

Ask Chat to create or edit Word documents, PDFs, spreadsheets, or presentations using the built-in document skills. If a required tool is missing, approve its installation to continue.

Open attached or generated files in the shared viewer. Supported previews include PDF, Word, spreadsheets, images/SVG, audio/video, text, JSON, HTML, and Markdown. Generated files can be downloaded; desktop downloads can use the native Save As dialog. Chat files are project-scoped, while task files remain associated with their task. Files do not automatically become project memory.

## Project Scope

A selected project scopes its Chat conversation. **All projects** has a separate saved conversation that can work across projects; choose the destination when creating project-owned work.

If results look unrelated, verify the currently selected project first.

## No-Model Behavior

If no model is configured, send attempts are blocked and a toast links directly to `/models`.

## Typical Flow

1. Select the project in the sidebar.
2. Open Chat.
3. Pick `Plan` or `Orchestrate` from the chat input controls.
4. Ask a question or describe the goal.
5. Attach files if they help explain the request.
6. Use the response to continue planning, create tasks, or inspect existing project work.

## When To Use Tasks Instead

Use Tasks instead when you already know the exact unit of work and want board status, scheduling, thread review, diff review, or worktree actions without a conversational layer around it.

## Compact Output and Navigation

Open **Settings → Appearance → Chat** to choose compact or full tool output. Compact output groups consecutive tool activity into expandable rows and is the default; existing saved choices are preserved. Expand activity to inspect tool details.

Open **Settings → Shortcuts** for keyboard controls. Settings also contains the appearance controls and worker limits previously reached from separate navigation entries.

## Pasted text and personal workspace chat

Large pasted text appears as an editable card in Chat and task composers. Open the card to edit it or choose Show in composer to put it back in the text field. Accepted sends clear the submitted text and cards; failed sends retain them for retry.

All projects Chat has separate history, pending messages, and model preferences for each signed-in user. Project Chat remains shared with authorized project members. Shared All projects history from before this change is accessible only to organization administrators.


## Navigate Conversation History

Use the prompt markers beside Chat or a task thread to preview earlier requests and jump directly to them. Choose **Latest** to return to current messages. New prompts update the navigation automatically, and older history loads as needed.

The message box expands as you type multiple lines, then scrolls internally when it reaches its height limit. Sending or clearing the draft returns it to its normal size.
