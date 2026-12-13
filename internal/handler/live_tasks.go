package handler

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/openvibely/openvibely/web/templates/taskstate"
)

// IDs from remote stores already include the owning server's namespace. Never
// serialize the underlying model (it also contains private execution fields).
type liveTask struct {
	Target      string              `json:"target_branch"`
	Branch      string              `json:"worktree_branch"`
	AutoMerge   bool                `json:"auto_merge"`
	GoalMerge   bool                `json:"auto_merge_on_goal_achieved"`
	StatusLabel string              `json:"status_label"`
	StatusClass string              `json:"status_class"`
	Project     string              `json:"project_id"`
	Title       string              `json:"title"`
	Status      models.TaskStatus   `json:"status"`
	Category    models.TaskCategory `json:"category"`
	Merge       models.MergeStatus  `json:"merge_status"`
	Execution   string              `json:"exec_id"`
	Revision    uint64              `json:"revision"`
	Row         string              `json:"row"`
	Card        string              `json:"card"`
}

type taskProjection struct {
	tasks       map[string]liveTask
	list, board string
}

// Sequence orders the whole subscription, including removals and cross-server
// layout changes. Individual read revisions are comparable only within an owner.
type taskPatch struct {
	Merges   []events.TaskEvent  `json:"merges,omitempty"`
	Scope    string              `json:"scope"`
	Sequence uint64              `json:"sequence"`
	Snapshot bool                `json:"snapshot"`
	Tasks    map[string]liveTask `json:"tasks"`
	Removed  []string            `json:"removed,omitempty"`
	List     string              `json:"list,omitempty"`
	Board    string              `json:"board,omitempty"`
}

func (next taskProjection) diff(prev taskProjection, scope string, sequence uint64) taskPatch {
	patch := taskPatch{Scope: scope, Sequence: sequence, Snapshot: prev.tasks == nil, Tasks: make(map[string]liveTask)}
	if patch.Snapshot || prev.list != next.list {
		patch.List = next.list
	}
	if patch.Snapshot || prev.board != next.board {
		patch.Board = next.board
	}
	for id, t := range next.tasks {
		old, ok := prev.tasks[id]
		old.Revision = t.Revision
		if !ok || old != t {
			patch.Tasks[id] = t
		}
	}
	for id := range prev.tasks {
		if _, ok := next.tasks[id]; !ok {
			patch.Removed = append(patch.Removed, id)
		}
	}
	return patch
}

func (h *Handler) projectTasks(ctx context.Context, scope string, sorts taskSortPreferences) (taskProjection, error) {
	var out taskProjection
	ctx = withProjectLookups(ctx)
	if models.IsSharedProjectID(scope) {
		shared := h.sharedProject(ctx, scope)
		if shared == nil {
			return out, errors.New("shared project unavailable")
		}
		ctx = models.WithScopeProjects(ctx, sharedMemberIDs(shared))
	}
	if !isValidBacklogSort(sorts.Backlog) {
		sorts.Backlog = defaultBacklogSort
	}
	if !isValidCompletedSort(sorts.Completed) {
		sorts.Completed = defaultCompletedSort
	}
	tasks, err := h.taskSvc.ListBoardByProjectWithCategorySorts(ctx, scope, "", sorts.Backlog, sorts.Completed)
	if err != nil {
		return out, err
	}
	ctx = h.withTaskMachineContext(ctx)
	names := map[string]string{}
	if models.IsAggregateProject(scope) {
		projects, err := h.workspaceProjectOptions(ctx, scope)
		if err != nil {
			return out, err
		}
		for _, p := range projects {
			names[p.ID] = p.Name
		}
		ctx = templateui.WithProjectNames(ctx, projects)
	}
	menus := make(map[string]templ.Component, len(tasks))
	out.tasks = make(map[string]liveTask, len(tasks))
	visible := tasks[:0]
	for _, t := range tasks {
		if t.Category == "chat" || t.Category == "page_chat" {
			continue
		}
		visible = append(visible, t)
		menus[t.ID] = components.TaskListMenuItems(t)
		out.tasks[t.ID] = liveTask{
			Project: t.ProjectID, Title: t.Title, Status: t.Status, Category: t.Category,
			StatusLabel: components.StatusLabelForTask(t.Status, t.Category),
			StatusClass: components.StatusBadgeClass(t.Status),
			Target:      t.MergeTargetBranch, Branch: t.WorktreeBranch, Merge: t.MergeStatus,
			AutoMerge: t.AutoMerge, GoalMerge: t.AutoMergeOnGoalAchieved,
			Revision: t.BoardRevision, Execution: t.BoardExecutionID,
		}
	}
	rows, cards := taskstate.Fragments{}, taskstate.Fragments{}
	out.list, err = rows.Render(ctx, layout.TaskListPanelContentWithProjects(scope, layout.TaskListGroups(visible), names, menus))
	if err != nil {
		return out, err
	}
	ctx = h.boardBadgeContext(ctx, scope, visible)
	var agents []models.LLMConfig
	if h.llmConfigRepo != nil {
		agents, err = h.llmConfigRepo.ListBadgeOptions(ctx)
		if err != nil {
			return out, err
		}
	}
	out.board, err = cards.Render(ctx, components.KanbanBoard(service.AttachSwarmChildren(visible), scope, sorts.Backlog, sorts.Completed, agents, h.listAgentDefinitions(ctx)))
	if err != nil {
		return out, err
	}
	for id, t := range out.tasks {
		t.Row = rows[id]
		t.Card = cards[id]
		out.tasks[id] = t
	}
	return out, nil
}

// One reader per authorized view. Events are invalidations, never writes to
// the list. A change during a read schedules another pass, so a slow remote
// cannot deliver an old snapshot after its replacement or block chat traffic.
func (h *Handler) streamTasks(ctx context.Context, cmd liveCommand, send func(liveFrame) bool) {
	if server, remote := remoteid.ServerOf(cmd.ProjectID); remote || models.IsAggregateProject(cmd.ProjectID) {
		if hub := h.remoteHub(); hub != nil && !cmd.LocalOnly {
			unwatch := hub.WatchReconcile(principalUserID(ctx), server, cmd.changed)
			defer unwatch()
		}
	}
	var last taskProjection
	var seq uint64
	pending := map[string]events.TaskEvent{}
	sorts := taskSortPreferences{Backlog: cmd.BacklogSort, Completed: cmd.CompletedSort}
	for {
		readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		next, err := h.projectTasks(readCtx, cmd.ProjectID, sorts)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			applog.Infof("[live] task projection unavailable project=%s: %v", cmd.ProjectID, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			case sorts = <-cmd.resync:
				last = taskProjection{}
			}
			continue
		}
		p := next.diff(last, cmd.ProjectID, seq+1)
		for id, ev := range pending {
			if task, ok := next.tasks[id]; ok && task.Project == ev.ProjectID && task.Merge == models.MergeStatusMerged {
				p.Merges = append(p.Merges, ev)
				p.Tasks[id] = task
			}
			delete(pending, id)
		}
		if p.Snapshot || len(p.Tasks)+len(p.Removed) > 0 || p.List != "" || p.Board != "" {
			if !send(liveFrame{Event: "task_state", Data: p}) {
				return
			}
			seq++
		}
		last = next
		select {
		case <-ctx.Done():
			return
		case sorts = <-cmd.resync:
			last = taskProjection{}
		case ev := <-cmd.merges:
			pending[ev.TaskID] = ev
		case <-cmd.changed:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(65 * time.Millisecond):
		}
	drain:
		for {
			select {
			case ev := <-cmd.merges:
				pending[ev.TaskID] = ev
			case <-cmd.changed:
			default:
				break drain
			}
		}
	}
}

func (cmd liveCommand) invalidateTasks(kind string) {
	if cmd.changed == nil || kind == string(events.TaskFilesChanged) || !strings.HasPrefix(kind, "task_") {
		return
	}
	select {
	case cmd.changed <- struct{}{}:
	default:
	}
}

func (p taskPatch) visible(cache liveProjectVisibility) bool {
	for _, t := range p.Tasks {
		if _, remote := remoteid.ServerOf(t.Project); !remote && !cache[t.Project] {
			return false
		}
	}
	return true
}
