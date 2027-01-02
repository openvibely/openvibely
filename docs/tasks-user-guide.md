# Tasks User Guide

Use `/tasks` for Kanban-style task management and execution.

## What This Page Is For

`/tasks` is the operational board for work intake, execution, and completion.

Why this matters:

- Gives a clear queue of what should run now vs later.
- Makes execution state visible (`In Progress`, `Queued`, `Completed`, `Failed`).
- Supports both manual and bulk task operations.

## Board Layout

Columns:

- `Backlog`
- `Active` (split into `In Progress` and `Queued`)
- `Completed`

How to use these columns:

- `Backlog`: planned work not running yet.
- `Active`: work selected for execution.
- `Completed`: finished tasks and historical output.

You can drag cards between categories and active sub-lanes to change where work sits in the flow.

## Task Sidebar and Appearance

On wider windows, the task sidebar keeps project tasks beside the current page. Tasks are grouped into Active, Completed, Backlog, and Scheduled, with status icons and search. Expand a group to see more tasks; search temporarily expands matching groups. The list follows saved task sorting and updates when task state changes.

Drag the divider to resize the list or collapse it to make more room. Its width and collapsed state are remembered.

Open **Settings → Appearance** to choose a floating or unified task list, attached or detached project tabs, and default or layered surfaces. Conversation controls offer full or focused width, optional assistant bubbles, and a bubble/composer color step. Task-board columns offer Faint tint, Filled, Inset cards, or Tint + header strip. Visual previews show each option with your selected theme.

## Create a Task

1. Click the plus button (`Add Task`) to open a new task workspace.
2. Write the request in the thread composer and add any attachments.
3. Set the model, agent, category, priority, and other properties in the Details panel.
4. Send the first message to create the task. Active tasks begin execution; Backlog tasks are saved for later.

You can configure a schedule before the first send. Existing tasks open directly to their thread, where follow-ups continue the same work.

The **Auto-merge** and **Auto-PR** buttons below the composer are off by default. Click either to enable it, click again to disable it, or select the other to switch actions. In **Details → Git**, choose a trigger and target branch. **Successful completion** runs after the agent finishes successfully and before the task completes. **Goal achieved** waits for the stored goal to be achieved. A task without a goal cannot fire that trigger.

**Auto-merge** integrates the task branch into the local target. **Create PR** publishes to GitHub and opens a ready-for-review pull request. In **Details → Git**, set **Auto** to **Create PR** to see **Repository**. Choose **Project default** to follow the [project’s Auto-PR setting](project-setup-user-guide.md#open-automatic-pull-requests-upstream), **Project repository** to open the PR in the project itself, or **Upstream parent** to push to your fork and open the PR against its GitHub parent. Tasks created by channel rules start with the repository selected under **Channels → Routing**. Changing it here affects only this task. You can change the automatic repository and branch even after a PR opens. The composer has its own settings for manual PRs.

Select a local target branch that also exists in the destination repository. Publishing reuses an open PR with the same source branch, destination repository, and base branch. If you select a different destination, earlier PRs stay open. PRs sharing the same source branch receive the same commits.

**View PR** opens the most recently created PR. To publish manually to another destination, use the composer’s Git menu to choose a repository and branch, then click **Create PR**. This leaves Auto-PR settings unchanged.

For GitHub SDLC tasks, the workflow follows the PR you create or reuse in the composer. A retry with no new commits keeps that PR under review. When Auto-PR publishes new commits, the workflow follows the PR it uses.

Publication errors appear as toasts. If the remote PR branch changed since the last publication, Auto-PR stops. Review and incorporate the remote changes before manually publishing from the composer. Git status shows the local merge state. The task stays Running during a Git action. A failed Git action marks the task Failed. While waiting for a goal, intermediate runs can complete.

Task Git automation requires Editor access or higher. Swarms apply it to the parent after integration. GitHub SDLC implementation tasks use Create PR on successful completion with the connected Open Pull Request settings. Synchronizing a task with its local target branch never publishes by itself. Moving a task to another project resets its Git settings.

The task creation and edit APIs and tools accept `git_auto_action` (`off`, `merge`, `create_pr`), `git_auto_trigger` (`completion`, `goal_achieved`) and `merge_target_branch`. The legacy `auto_merge` and `auto_merge_on_goal_achieved` fields remain supported. If both were enabled, successful completion takes precedence.

## Using a Task Computer

The **Computer** tab appears only when computer use is allowed in project settings. **Use computer for this task** defaults off. On a new, unsaved task, the choice is stored when you send the first message; no desktop is created before Send. On an existing task, enabling it lets the preview connect immediately. Agents can use the enabled computer without keeping the tab open.

The mini preview is a live desktop stream. Click it to open the larger interactive preview. Opening or using it does not cancel execution or block agent tools; you and the agent can both send input. Explicit private login/help handoffs remain separate and restrict agent access until completed. Switching away disconnects the preview, not the browser login. A cached frame may appear while reconnecting.

**Run tools in** selects the target for `shell`, `process`, `read_file`, `write_file`, `edit_file`, `list_files`, and `grep_search`:

| Selection | Target |
|---|---|
| Task worktree (default) | The task's local Git checkout on the OpenVibely host. |
| Task computer | The task's isolated Linux computer, normally under `Files`. |

Explicit `computer_shell`, `computer_job`, and `computer_files` tools always use the computer. Browser and desktop tools also always use it. Files do not automatically sync with the worktree: code created in the computer must be transferred back before it can appear in worktree changes or be merged. Shell sessions support polling, input, and cancellation; stopping their owning execution cancels its remote commands.

Known limitation: an agent configured with Scoped Files can still route file operations to the host despite selecting Task computer. Do not rely on this combination to confine those operations to the computer.

**Chrome permissions** lists approved Chrome-cookie imports with their task/project scope and expiration. Selecting a permission revokes it. Choose **Import Chrome sign-ins** to select cookies from local Chrome on macOS or Linux and explicitly approve access. Linux requires an unlocked supported keyring when Chrome uses encrypted cookies. Enabling the computer does not automatically import logins. Project-scoped grants survive deletion of the task that created them. Revocation keeps tracking for unavailable desktops so cleanup can be retried.

The larger preview's **Teach a skill** control records a demonstration. Start recording, demonstrate the workflow, then pause and save or discard it. Saving sends selected screenshots and an action timeline into the task thread for the agent to create a reusable skill. Recordings stop after ten minutes. Pause before entering private information: screenshots can contain sensitive data even though typed text and clipboard values are omitted from the action log. Reconnecting the preview preserves the recording, but restarting its computer loses an unsaved recording.

Disabling task computer use preserves saved files and browser profiles. Use the composer for file uploads and ask the agent to copy or share files as needed; see [computer attachments](chat-user-guide.md#files-in-computer-enabled-tasks).

## Swarm Tasks

Enable `Swarm mode` in the task workspace when a job should be split across planner, worker, reviewer, and merger child tasks. OpenVibely creates a swarm parent card plus real child tasks, so each worker keeps its own thread, diff, retry, follow-up, and worktree context.

Workers created by the planner all start in parallel as soon as the plan is applied; there is no dependency ordering between workers, so a worker cannot wait for another worker to finish first. Validation of the combined worker output happens only in the reviewer and merger phases, which run after all required workers complete.

Defaults:

- `Max workers`: `3`, configurable from `1` to `8`.
- `Worker isolation`: `worktree`, so code-writing workers do not share a checkout by default.
- `Reviewer enabled`: on.
- `Merger enabled`: on.

The kanban board shows the swarm parent as one grouped card by default. Child rows inside the card link to their full task pages and diffs. Open the parent task for a swarm overview, or open a child task to inspect or continue that role directly.

Follow-up behavior:

- Parent follow-ups coordinate the whole swarm and mark the result for renewed review/merge.
- Worker follow-ups continue only that worker slice, then require reviewer/merger reruns.
- Reviewer follow-ups rerun review without rerunning workers.
- Merger follow-ups update integration without rerunning workers or reviewer.

## Card Actions

From each task card menu:

- `Run` (when applicable)
- `Cancel` (running tasks)
- `Edit`
- `Local` merge/rebase options and `GitHub` pull request actions for eligible worktree-backed tasks

You can also delete directly from the card.

When to use:

- `Run`: execute immediately.
- `Cancel`: stop a long/incorrect run.
- `Edit`: adjust prompt/model/priority before re-running.

For an eligible worktree-backed task, open `Local` to choose a merge commit, fast-forward-only merge, rebase onto the target branch, or squash merge. Use `GitHub` to create or open the task's pull request. OpenVibely revalidates the task branch, target branch, worktree, and pull request state before applying an action. If the task is stale or conflicts, use the offered rebase or recovery action and review the refreshed state before retrying.

## Search, Filters, and Batch Actions

Open the search control to narrow the board. Backlog and Completed column menus provide priority and status filters and sorting; Completed also filters merge outcomes. Clear filters to restore hidden cards.

Command-click a card's body on macOS or Ctrl-click on Windows/Linux to select or deselect it without opening the task. Select multiple cards this way or use a column's `Select all`, then choose an available batch action: run backlog tasks, stop active work, merge completed branches, create pull requests, or delete tasks. Review the affected selection and any confirmation before applying destructive actions. Batch progress remains visible across board refreshes. Active keeps its execution order rather than offering manual sorting.

## Task Detail Page

Open a task card title to enter its thread. Switch to `Changes` to review code, or open the resizable Details panel for task properties and supporting views:

- `Details`: run now, edit fields, delete
- `Thread`: task-specific conversation/execution follow-ups
- `Changes`: git diff and review comments
- `Lifecycle`: hook invocations, skill pills, and recalled memory pills for every hook run
- `Schedule`: add/edit/remove task schedules
- `Chaining`: configure child-task creation flow
- `Files`: manage attached files and open image previews

Edit task properties directly from the Details panel. Its open state is remembered across tasks and projects. Lifecycle entries expand to show activity details and links back to the thread. Chat and task threads also render Mermaid diagrams.

Use [keyboard shortcuts](keyboard-shortcuts.md) to switch tasks, toggle the Details panel, and move between the thread and Changes without leaving the composer.

Why task detail matters:

- It is where you inspect execution output and iterate safely.
- `Thread` and `Changes` are the two most important tabs during active debugging/build work.
- `Lifecycle` shows which skills and memories were involved in each hook invocation.

## Task tabs and split view

Open a task's menu in the sidebar or on its card and choose **Open in new tab**. Use **Split view** or drag a conversation to either side of another to see both threads. Drag the divider to resize them. Reopen a saved tab to return to its conversations.

To continue an idle task on another computer, select its server and model in the composer and send a follow-up. Read [Moving tasks between servers](remote-projects.md#continue-an-existing-task-on-another-server) first, especially if the destination already has a checkout for this task.

## Task references and checklists

Type `@` in a project conversation or task prompt to reference another task. Choose the matching task from the list, including tasks on connected servers you can access.

To collect follow-ups while reading a thread, select text and open the sparkle menu. Choose **Add to checklist**, add a note or files if needed, and save. Select the items you want to send together in your next message. Saving an item alone doesn't send it to the agent.

## Thread Follow-Ups And Steering

Send follow-up messages from the `Thread` tab to continue a task after its initial run. Follow-ups queue when task capacity is full and dispatch when a slot frees.

On tasks created through managed Email, Slack, Discord, Telegram or X connections, your manual follow-up runs under your own project identity. This also applies when you queue it. OpenVibely keeps the result in the task thread and skips automatic channel replies, including on failure or cancellation. Other project members with access can still read the thread. Retrying a channel turn can still reply to its original conversation.

For example, ask for an analysis of an incoming email, then ask for a draft. When you're ready, ask to reply to the original email with that draft. The send requires your own outbound permissions and any required approval. The task's Git worktree remains shared, so a later authorized merge or pull request can include earlier contributors' changes.

**Steer** redirects a running turn, which can still send an automatic reply or perform a configured Git action. You can also steer a queued message from its pending input row. If OpenVibely can't verify the necessary permissions for the current turn, Steer is disabled. Choose **Queue** to run a separate follow-up under your own identity. A permission denial won't queue the instruction for you. You can cancel a queued follow-up before it is applied.

Pending queued messages and steering instructions can be edited before delivery. Opening the editor holds the message so it cannot dispatch during editing; save or cancel to release it. Instructions already delivered to the provider are not editable.

Use the searchable model picker in the composer to choose a model, save favorites, and adjust supported reasoning effort. Command/Ctrl+M opens or closes the picker. Context compaction progress appears in response activity when conversation history is compacted.

## Task Goals

A Task Goal is a persistent objective that the built-in Goal Agent evaluates after each execution turn. When a goal is set, the agent automatically queues continuation follow-ups until the objective is achieved, blocked, or cleared — without manual follow-up messages.

Open **Details → Task → Goal** to edit the objective. Clear the text and save to remove it. Paused, blocked, cleared and failed goals do not trigger Git actions.

In Chat Orchestrate mode, you can create a task and set a goal on it in the same turn using `set_task_goal`.

For the full reference see <a href="https://docs.openvibely.ai/task-goals" target="_blank" rel="noopener noreferrer">Task Goals</a>.

## Diff Review

Open the `Changes` tab on any task detail page to review generated code before merging.

| Surface | Use It For |
|---|---|
| File cards | Inspect each changed file with status, hunks, line numbers, and rename or binary metadata. |
| Inline / split view | Toggle how textual diffs are displayed per file. |
| Review comments | Attach line-level feedback and submit it back to the agent to trigger a revision follow-up. |
| Worktree actions | Rebase stale task branches, merge locally, resolve conflicts, clean up the worktree, or open a pull request when supported. |

For worktree-backed tasks, the Changes tab shows the live worktree diff while work is running, then falls back to the preserved execution diff after merge or cleanup. If the task branch is stale and the action is available, rebase onto the merge target before final review or merge. Large files can be loaded on demand to keep the view responsive.

Use review comments when you want the agent to revise specific lines. Use a task follow-up when the feedback is broader or not tied to a particular file.

For the full reference see <a href="https://docs.openvibely.ai/task-diffs-review" target="_blank" rel="noopener noreferrer">Task Diffs & Review</a>.

## No-Model Behavior

Execution paths are blocked when no models are configured. You will get an error toast with a link to `/models`.

## Sidebar Task Actions

Right-click a sidebar task for its actions, including deletion. Drag tasks to reorder them where supported or move them between categories. Use **Show more** to browse a category; browsing and scroll positions are remembered per project tab.

Moving a scheduled task to Backlog or Completed cancels its scheduled work. Moving a swarm parent to either category also stops its queued or running children.

## Changes Explorer

Open a task's **Changes** view and choose a file from the sidebar explorer. File contents load as needed, while sticky headers and saved scroll positions help you review large changes. Add review comments beside the diff; live updates preserve comment drafts and unchanged content. Oversized files show a placeholder instead of loading the entire diff.
