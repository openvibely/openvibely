# Run a project on a remote server

Connect the server in **Servers**, then open **New Task** for your project, select the destination using the existing composer picker, choose its model, and send. An existing accessible project is reused. If the project is missing, OpenVibely clones the repository there before submitting your task. Selecting a server alone does not clone anything.

The remote account must be an organization admin to create the copy. Cloning uses the destination server's configured GitHub connection or Git credentials. GitHub Enterprise repositories require the destination's GitHub API endpoint to be configured, as with ordinary project imports.

This clones the published repository's default branch. Unpushed commits, uncommitted changes, ignored files, project settings and existing task conversations are not transferred. Projects without a Git remote must add one and publish their code first.

If cloning fails, the existing notification system shows the error and your draft is kept. Send again to retry. Local services must be enabled on the destination server.

## Continue an existing task on another server

Open the task's conversation and choose the destination in the existing composer server picker, then send your follow-up. Selecting a server alone does not move anything. Sending moves the task and runs that follow-up on the selected server. You can move from local to remote, between connected remote servers, or back to local. A missing destination project is cloned automatically. Your draft is kept if the move fails.

The move carries the conversation, saved attachments, the linked pull request and its publication/issue details, unpushed commits, staged changes, unstaged edits, and untracked files that Git does not ignore. The task keeps the same ID and conversation. Select a model from the destination server before sending; that server uses its own credentials. Source Agent assignments and automatic merge settings are not copied. The destination owns execution after handoff, so the source computer can disconnect or shut down. After the destination confirms the handoff, the source task record is removed and navigation loads the destination’s server-prefixed task URL. Switching back recreates the task with the same ID from the latest transferred state. A missing worktree is created from the bundle; an existing task checkout is reset to the incoming state, discarding its local commits, edits, and destination-only files (including ignored files). Old source worktrees can be removed by ordinary cleanup. During uncertain handoffs, temporary transfer records support retries and bulk deletion skips the transferring task. Send carries the selected server to the existing endpoint; the backend performs setup and transfer over WebSocket before submitting the prompt. There are no separate browser setup or move requests. After a transfer error, send again to retry; retries keep the same task identity. A Git authentication failure before transfer leaves the source usable.

Move an idle standalone task after its current execution has finished or stopped. Tasks with chaining, child tasks, schedules, or uncleared goals must have those resolved first. Swarms and tasks owned by automations or external channels cannot move yet. Send or remove draft attachments and pasted text cards before switching.

Transfers are limited to 100 MB of conversation, attachments, and bundled Git data. Push large commits first to reduce the bundle. Git conflicts and ongoing Git operations must be resolved; submodules and Git LFS are not supported yet. Ignored files, including ignored environment files, stay on the source machine. Both servers must run a version that supports task transfers.

If the move succeeds but the follow-up response is lost, the destination task opens so you can check whether it started. The draft is preserved and the message is not automatically resent.
