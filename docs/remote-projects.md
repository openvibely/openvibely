# Run a project on a remote server

Connect the server in **Servers**, then open **New Task** for your project and choose **Add to server**. Select the server and click **Clone and select server**. OpenVibely creates the project and clones its repository on that server, then selects it for your task without clearing your draft. An existing accessible copy is reused.

The remote account must be an organization admin to create the copy. Cloning uses the destination server's configured GitHub connection or Git credentials. GitHub Enterprise repositories require the destination's GitHub API endpoint to be configured, as with ordinary project imports.

This clones the published repository's default branch. Unpushed commits, uncommitted changes, ignored files, project settings and existing task conversations are not transferred. Projects without a Git remote must add one and publish their code first.

If cloning fails, the dialog shows the error and keeps the draft so you can retry. Local services must be enabled on the destination server.

## Continue an existing task on another server

Open the task's conversation and choose the destination in the existing composer server picker, then send your follow-up. Selecting a server alone does not move anything. Sending moves the task and runs that follow-up on the selected server. You can move from local to remote, between connected remote servers, or back to local. A missing destination project is cloned automatically. Your draft is kept if the move fails.

The move carries the conversation, saved attachments, unpushed commits, staged changes, unstaged edits, and untracked files that Git does not ignore. The task keeps the same ID and conversation. Select a model from the destination server before sending; that server uses its own credentials. Source Agent assignments and automatic merge settings are not copied. The destination owns execution after handoff, so the source computer can disconnect or shut down. Inactive replicas are hidden from task lists, and the task URL resolves to the connected execution server. Switching back updates the original local worktree. Independent edits to an inactive checkout block the handoff instead of being overwritten. If a transfer is interrupted, use **Resume** or **Retry** in the transfer dialog; retries keep the same task identity. A Git authentication failure before transfer leaves the source usable.

Move an idle standalone task after its current execution has finished or stopped. Tasks with chaining, child tasks, schedules, or uncleared goals must have those resolved first. Swarms and tasks owned by automations or external channels cannot move yet. Send or remove draft attachments and pasted text cards before switching.

Transfers are limited to 25 MB of conversation, attachments, and bundled Git data. Push large commits first to reduce the bundle. Git conflicts and ongoing Git operations must be resolved; submodules and Git LFS are not supported yet. Ignored files, including ignored environment files, stay on the source machine. Both servers must run a version that supports task transfers.

If the move succeeds but the follow-up response is lost, open the destination task to check whether it started. The draft is preserved and the message is not automatically resent.
