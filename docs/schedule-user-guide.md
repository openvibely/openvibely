# Schedule User Guide

Conversation tasks can also be scheduled. They use normal worker admission and capacity limits when the schedule fires.

Use `/schedule` to manage time-based task execution in a weekly calendar view.

## What This Page Is For

`/schedule` is for tasks that should run at a specific time or on a repeating cadence.

Why this matters:

- Keeps recurring automation predictable.
- Gives a visual weekly timeline of upcoming runs.
- Lets you quickly rebalance execution times with drag-and-drop.

## Weekly Calendar Navigation

At the top of `/schedule`:

- `Previous Week`
- `This Week`
- `Next Week`

Use these to move across calendar weeks.

Use this to plan load across days/hours instead of crowding everything into one time window.

## Create a Scheduled Task

1. Click `+ New Scheduled Task`.
2. Fill task fields (`Title`, `Prompt`, optional model, priority, tag). Tags accept custom text such as `docs/security` without registration. Each task has one tag, trimmed with custom capitalization preserved, with a limit of 64 Unicode characters and no control or formatting characters. Leave it empty for no tag. Feature and Bug remain default choices. The same rules apply to task editing, API and Chat actions, and bulk execution filters.
3. In **Git**, leave **Auto** off or select **Auto-merge** or **Create PR**. Choose **Successful completion** to act after a successful run or **Goal achieved** to wait for the stored goal. Choose a target branch or use the repository default. These settings persist across scheduled runs. Follow-up publications update the same open PR.
4. Set schedule fields:
   - `Run At`
   - `Repeat` (`Once`, `Every N Seconds`, `Every N Minutes`, `Every N Hours`, `Daily`, `Weekly`, `Monthly`)
   - `Repeat Every` interval (shown when repeat is not `Once`)
   - `Clear context on start` (selected by default)
5. Click `Create Scheduled Task`.

## Skipping Runs and Project Pauses

Select dates or hour ranges in the calendar and use `Skip` to exclude scheduled occurrences without deleting the schedules. Use `Unskip` to restore excluded time ranges. The calendar supports selections across dates and shows partially skipped runs.

Use the page actions to pause or resume scheduled dispatch for the current project. This is separate from pausing individual schedules and does not cancel work already running. The schedule editor uses a shared date/time picker for choosing future run times.

## Repeat Types

| Repeat Type | Use It For |
|---|---|
| Once | A single future run. |
| Seconds | High-frequency testing or development-only loops. |
| Minutes | Short operational intervals. |
| Hours | Repeated maintenance throughout a day. |
| Daily | Daily checks or recurring implementation tasks. |
| Weekly | Weekly cleanup, reporting, or backlog review. |
| Monthly | Long-running maintenance cadence. |

## Drag and Drop Rescheduling

You can drag scheduled items to another day/time slot.

- Drop updates the task's schedule time.
- Clicking a scheduled item opens task detail.
- To move several schedules together, Command-click on macOS or Ctrl-click on Windows/Linux to select the scheduled items, then drag any selected item to the new slot.

Only tasks with valid schedules can be dragged between time slots.

Multi-select moves every selected schedule by the same date and time offset, preserving the spacing between them. Selection clears after the move completes.

This is the fastest way to rebalance timing after priorities change.

## Visual Signals

- Scheduled task blocks are shown in the timeline grid.
- `Today` is highlighted.
- Current-time line indicators are shown in current-week view.

Use these signals to quickly spot what should run soon vs later.

## Editing Schedules in Task Detail

Open the task's Details panel and select `Schedule`:

- Add schedules
- Edit existing schedules
- Pause or resume schedules without deleting them
- Remove schedules

Pausing a schedule keeps its timing configuration, context setting, and next-run value stored, but prevents it from starting new task runs until you resume it. Resuming reactivates the saved schedule so future runs can continue from the existing cadence.

When `Clear context on start` is selected, each scheduled run starts a new model conversation segment. Earlier task-thread messages, executions, lifecycle records, goals, and audit history remain visible and stored; they are not sent as model conversation context for the new segment. Clear the checkbox when a recurring run should continue using earlier task conversation context. Existing schedules created before this option was introduced keep their previous context behavior until you change the setting.

Each new recurring run reactivates an achieved or blocked goal and clears its previous blocker count. Paused goals stay paused. This applies with either context setting. One-time schedules and skipped occurrences leave goal status unchanged.

## How Schedule Relates To Tasks

A schedule belongs to a task. The task defines the prompt, model, agent, attachments, repository context, and review behavior. The schedule controls only when and how often that task runs.

Use the task board for immediate work. Use Schedule when the timing matters — recurring automation, deferred execution, or a calendar-based maintenance cadence.

Scheduled runs enter the same worker queue as regular task runs. If worker slots are full, a scheduled run waits for a free slot just like any other task.
