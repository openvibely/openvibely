package handler

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/taskmention"

	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/openvibely/openvibely/web/templates/taskstate"
)

// IDs from remote stores already include the owning server's namespace. Never
// serialize the underlying model (it also contains private execution fields).
// Fields excluded from JSON still participate in change detection.
type liveTask struct {
	ArchivedExact  string              `json:"archived_exact,omitempty"`
	TrashedExact   string              `json:"trashed_exact,omitempty"`
	ServerID       string              `json:"server_id,omitempty"`
	ServerLabel    string              `json:"server_label,omitempty"`
	ProjectHint    string              `json:"project_hint,omitempty"`
	RestoredActive bool                `json:"restored_active,omitempty"`
	Pinned         bool                `json:"pinned,omitempty"`
	TrashedAt      int64               `json:"trashed_at,omitempty"`
	ArchivedAt     int64               `json:"archived_at,omitempty"`
	ActorUserID    string              `json:"actor_user_id,omitempty"`
	Target         string              `json:"merge_target_branch"`
	GitAutoAction  string              `json:"git_auto_action"`
	GitAutoTrigger string              `json:"git_auto_trigger"`
	AutoPRTarget   string              `json:"auto_pr_target"`
	AutoPRURL      string              `json:"auto_pr_target_url,omitempty"`
	GitAutoError   string              `json:"git_auto_error"`
	Branch         string              `json:"worktree_branch"`
	AutoMerge      bool                `json:"auto_merge"`
	GoalMerge      bool                `json:"auto_merge_on_goal_achieved"`
	StatusLabel    string              `json:"status_label"`
	StatusClass    string              `json:"status_class"`
	Project        string              `json:"project_id"`
	Title          string              `json:"title"`
	Status         models.TaskStatus   `json:"status"`
	Category       models.TaskCategory `json:"category"`
	Merge          models.MergeStatus  `json:"merge_status"`
	Execution      string              `json:"-"`
	Revision       uint64              `json:"revision"`
	Prompt         string              `json:"prompt"`
	PreviewOnly    bool                `json:"prompt_preview"`
	Priority       int                 `json:"priority"`
	Order          int                 `json:"order"`
	Created        int64               `json:"created"`
	Updated        int64               `json:"updated"`
	Completed      int64               `json:"completed"`
	ModelID        string              `json:"model_id,omitempty"`
	ModelAuto      bool                `json:"model_auto,omitempty"`
	ModelEffort    string              `json:"reasoning_effort,omitempty"`
	ModelTier      string              `json:"service_tier,omitempty"`
	AgentID        string              `json:"agent_id,omitempty"`
	Model          string              `json:"model,omitempty"`
	Agent          string              `json:"agent,omitempty"`
	TagValue       string              `json:"tag_value,omitempty"`
	TagClass       string              `json:"tag_class,omitempty"`
	Tag            string              `json:"tag,omitempty"`
	Icon           string              `json:"icon"`
	Parent         string              `json:"parent,omitempty"`
	Chain          bool                `json:"chain,omitempty"`
	Goal           bool                `json:"goal,omitempty"`
	GoalMet        bool                `json:"goal_met,omitempty"`
	Capacity       bool                `json:"capacity,omitempty"`
	WorkerQueued   bool                `json:"worker_queued,omitempty"`
	Swarm          string              `json:"swarm,omitempty"`
	SharedWorker   bool                `json:"shared_worker,omitempty"`
	SwarmIndex     int                 `json:"swarm_index,omitempty"`
	Machine        string              `json:"machine,omitempty"`
	ProjectName    string              `json:"project_name,omitempty"`
}

// Moves can also change the displayed status (e.g. Pending vs Queued).
// The rest of the task is already held by the subscription and browser.
type taskPosition struct {
	ActorUserID string              `json:"actor_user_id,omitempty"`
	Order       int                 `json:"order"`
	Updated     int64               `json:"updated"`
	Revision    uint64              `json:"revision"`
	Category    models.TaskCategory `json:"category,omitempty"`
	Completed   *int64              `json:"completed,omitempty"`
	Icon        string              `json:"icon,omitempty"`
	StatusLabel string              `json:"status_label,omitempty"`
}

func (pos taskPosition) apply(v liveTask) liveTask {
	v.Order, v.Updated, v.Revision = pos.Order, pos.Updated, pos.Revision
	if pos.Category != "" {
		v.Category, v.Completed, v.Icon, v.StatusLabel = pos.Category, *pos.Completed, pos.Icon, pos.StatusLabel
	}
	return v
}

type taskPatch struct {
	Merges        []events.TaskEvent      `json:"merges,omitempty"`
	Scope         string                  `json:"scope"`
	Sequence      uint64                  `json:"sequence"`
	Snapshot      bool                    `json:"snapshot"`
	Tasks         map[string]liveTask     `json:"tasks"`
	Positions     map[string]taskPosition `json:"positions,omitempty"`
	Removed       []string                `json:"removed,omitempty"`
	BacklogSort   string                  `json:"backlog_sort,omitempty"`
	CompletedSort string                  `json:"completed_sort,omitempty"`
}

// A subscription keeps only public task fields. A nil dirty set requests a
// baseline (initial subscription, membership change or missed events).
func (h *Handler) readTaskChanges(ctx context.Context, scope string, sorts taskSortPreferences, dirty map[string]string, previous map[string]liveTask) (taskPatch, error) {
	p := taskPatch{Scope: scope, Snapshot: previous == nil, Tasks: map[string]liveTask{}}
	ctx = persistence.WithSidebarTasks(withProjectLookups(ctx))
	if !isValidBacklogSort(sorts.Backlog) {
		sorts.Backlog = defaultBacklogSort
	}
	if !isValidCompletedSort(sorts.Completed) {
		sorts.Completed = defaultCompletedSort
	}
	if p.Snapshot {
		p.BacklogSort = sorts.Backlog
		p.CompletedSort = sorts.Completed
	}
	var tasks []models.Task
	if dirty == nil {
		if models.IsSharedProjectID(scope) {
			shared := h.sharedProject(ctx, scope)
			if shared == nil {
				return p, errors.New("shared project unavailable")
			}
			ctx = models.WithScopeProjects(ctx, sharedMemberIDs(shared))
		}
		var err error
		tasks, err = h.taskSvc.ListBoardByProjectWithCategorySorts(ctx, scope, "", sorts.Backlog, sorts.Completed)
		if err != nil {
			return p, err
		}
	} else {
		// The subscription filters shared-project membership before enqueueing.
		for id, project := range dirty {
			if !models.IsAggregateProject(scope) && project != scope {
				continue
			}
			if owner, _ := remoteid.ServerOf(id); owner != "" {
				if server, _ := remoteid.ServerOf(project); owner != server {
					continue
				}
			}
			t, err := h.taskSvc.BoardTask(ctx, project, id)
			// Peer authorization also denies lookups of deleted tasks. A row
			// that is no longer visible may only be removed from its own project.
			if errors.Is(err, persistence.ErrProjectDenied) {
				t = nil
			} else if err != nil {
				return p, err
			}
			if t != nil && t.ID == id && t.ProjectID == project {
				tasks = append(tasks, *t)
			} else if old, ok := previous[id]; ok && old.Project == project {
				p.Removed = append(p.Removed, id)
			}
		}
	}
	names := map[string]string{}
	hints := map[string]string{}
	if len(tasks) > 0 && models.IsAggregateProject(scope) {
		projects, err := h.workspaceProjectOptions(ctx, scope)
		if err != nil {
			return p, err
		}
		if scope == models.AllProjectsID {
			for _, task := range tasks {
				if task.Hidden() {
					projects = h.allProjectOptions(ctx, projects, h.remoteServerGroups(ctx), true)
					break
				}
			}
		}
		for _, project := range projects {
			names[project.ID] = project.Name
			if scope == models.AllProjectsID {
				hints[project.ID] = pages.ArchivePathHint(project.RepoPath)
			}
		}
	}
	ctx = h.withTaskMachineContext(ctx)
	var options components.TaskBadgeOptions
	if len(tasks) > 0 {
		ctx = h.boardBadgeContext(ctx, scope, tasks)
		if h.llmConfigRepo != nil {
			var err error
			options.Models, err = h.llmConfigRepo.ListBadgeOptions(ctx)
			if err != nil {
				return p, err
			}
		}
		options.Agents = h.listAgentDefinitions(ctx)
	}
	seen := map[string]bool{}
	for _, t := range tasks {
		if t.Category == "chat" || t.Category == "page_chat" {
			continue
		}
		seen[t.ID] = true
		v := liveTask{
			Project:        t.ProjectID,
			Title:          t.Title,
			Status:         t.Status,
			Category:       t.Category,
			StatusLabel:    components.StatusLabelForTask(t.Status, t.Category),
			StatusClass:    components.StatusBadgeClass(t.Status),
			Target:         t.MergeTargetBranch,
			GitAutoAction:  t.GitAutoAction,
			GitAutoTrigger: t.GitAutoTrigger,
			AutoPRTarget:   t.AutoPRTarget(),
			GitAutoError:   t.GitAutoError,
			Branch:         t.WorktreeBranch,
			Merge:          t.MergeStatus,
			AutoMerge:      t.AutoMerge,
			GoalMerge:      t.AutoMergeOnGoalAchieved,
			Revision:       t.BoardRevision,
			Execution:      t.BoardExecutionID,
			Prompt:         taskmention.Readable(t.Prompt),
			PreviewOnly:    t.BoardPromptFormatted || utf8.RuneCountInString(t.Prompt) >= models.BoardPromptPreviewCodePoints,
			Priority:       t.Priority,
			Order:          t.DisplayOrder,
			Created:        t.CreatedAt.UnixMicro(),
			Updated:        t.UpdatedAt.UnixMicro(),
			Tag:            components.TagLabel(t.Tag),
			TagValue:       string(t.Tag),
			TagClass:       components.TagBadgeClass(t.Tag),
			Icon:           taskstate.Display(t).Key,
			Goal:           t.HasGoal,
			GoalMet:        t.GoalMet,
			Capacity:       t.AutomationCapacityQueued,
			WorkerQueued:   t.WorkerCapacityQueued,
			Swarm:          string(t.SwarmRole),
			SwarmIndex:     t.SwarmSequence,
			SharedWorker:   t.SharedWorker(),
			ProjectName:    names[t.ProjectID],
		}
		if t.AutoPRTargetURL != nil {
			v.AutoPRURL = *t.AutoPRTargetURL
		}
		v.RestoredActive = t.RestoredActive
		v.Pinned = t.Pinned
		if t.TrashedAt != nil {
			v.TrashedAt = t.TrashedAt.Unix()
			v.TrashedExact = t.TrashedAt.UTC().Format(time.RFC3339Nano)
		}
		if t.ArchivedAt != nil {
			v.ArchivedAt = t.ArchivedAt.Unix()
			v.ArchivedExact = t.ArchivedAt.UTC().Format(time.RFC3339Nano)
		}
		if t.Hidden() {
			v.ServerID, v.ServerLabel = layout.TaskServerOption(ctx, t.ProjectID)
			v.ProjectHint = hints[t.ProjectID]
		}
		if t.CompletedAt != nil {
			v.Completed = t.CompletedAt.UnixMicro()
		}
		if t.ParentTaskID != nil {
			v.Parent = *t.ParentTaskID
		}
		if t.ChainConfig != "" {
			cfg, err := t.ParseChainConfig()
			v.Chain = err == nil && cfg.Enabled
		}
		if _, remote := remoteid.ServerOf(t.ProjectID); remote {
			v.Machine = layout.TaskServerName(ctx, t.ProjectID)
		}
		// Equal display names can still represent different inspector selections.
		if t.AgentID != nil {
			v.ModelID = *t.AgentID
		} else if !t.UsesStandardTaskModel() {
			// Swarm defaults and Auto both omit model_id. A cached composer needs
			// to distinguish an explicit reset from an inherited model.
			v.ModelAuto = t.ModelSelection == models.TaskModelAuto
		} else if t.ModelSelection == models.TaskModelDefault {
			v.ModelID = models.TaskModelDefault
		}
		if v.ModelID != "" {
			v.ModelEffort, v.ModelTier = t.BoardModelEffort, t.BoardModelTier
		}
		if t.AgentDefinitionID != nil {
			v.AgentID = *t.AgentDefinitionID
		}
		v.Model, v.Agent = components.TaskBadgeLabels(ctx, t, options)
		if old, ok := previous[t.ID]; ok {
			old.Revision = v.Revision
			if old == v {
				continue
			}
			if old.Order != v.Order || old.Category != v.Category {
				pos := taskPosition{Order: v.Order, Updated: v.Updated, Revision: v.Revision}
				if old.Category != v.Category {
					pos.Category, pos.Completed, pos.Icon, pos.StatusLabel = v.Category, &v.Completed, v.Icon, v.StatusLabel
				}
				if pos.apply(old) == v {
					if p.Positions == nil {
						p.Positions = map[string]taskPosition{}
					}
					p.Positions[t.ID] = pos
					continue
				}
			}
		}
		p.Tasks[t.ID] = v
	}
	if dirty == nil {
		for id := range previous {
			if !seen[id] {
				p.Removed = append(p.Removed, id)
			}
		}
	}
	return p, nil
}

func (cmd liveCommand) paneInspector() bool {
	return cmd.TaskPane && !cmd.TaskState && !cmd.TaskOnly && cmd.TaskID != "" && cmd.ProjectID != "" && !models.IsAggregateProject(cmd.ProjectID)
}

func (h *Handler) streamTasks(ctx context.Context, cmd liveCommand, send func(liveFrame) bool) {
	if server, isRemote := remoteid.ServerOf(cmd.ProjectID); isRemote || models.IsAggregateProject(cmd.ProjectID) {
		if hub := h.remoteHub(); hub != nil && !cmd.LocalOnly {
			defer hub.WatchReconcile(remote.SessionOwner(ctx), server, cmd.changed)()
		}
	}
	var last map[string]liveTask
	var dirty map[string]string
	var seq uint64
	var lastBatch time.Time
	pending := map[string]events.TaskEvent{}
	actors := map[string]string{}
	sorts := taskSortPreferences{Backlog: cmd.BacklogSort, Completed: cmd.CompletedSort}
	for {
		readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		// Pane subscriptions always read just the authorized task, even on recovery.
		targets := dirty
		if cmd.paneInspector() {
			readCtx = persistence.WithTaskInventory(readCtx)
			targets = map[string]string{cmd.TaskID: cmd.ProjectID}
		}
		p, err := h.readTaskChanges(readCtx, cmd.ProjectID, sorts, targets, last)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			applog.Infof("[live] task read unavailable project=%s: %v", cmd.ProjectID, err)
			// Peers predating targeted reads still support board snapshots.
			if dirty != nil && !cmd.paneInspector() {
				dirty = nil
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			case sorts = <-cmd.resync:
				last = nil
			}
			continue
		}
		if last == nil {
			last = map[string]liveTask{}
		}
		for id, t := range p.Tasks {
			last[id] = t
		}
		for _, id := range p.Removed {
			delete(last, id)
		}
		for id, pos := range p.Positions {
			last[id] = pos.apply(last[id])
		}
		for id, ev := range pending {
			if task, ok := last[id]; ok && task.Project == ev.ProjectID && task.Merge == models.MergeStatusMerged {
				p.Merges = append(p.Merges, ev)
				p.Tasks[id] = task
			}
			delete(pending, id)
		}
		// Attribute only the outgoing delta. Snapshots and the comparison cache
		// must never replay the author of an earlier change.
		if !p.Snapshot {
			for id, actor := range actors {
				if t, ok := p.Tasks[id]; ok {
					t.ActorUserID = actor
					p.Tasks[id] = t
				}
				if pos, ok := p.Positions[id]; ok {
					pos.ActorUserID = actor
					p.Positions[id] = pos
				}
			}
		}
		if cmd.paneInspector() {
			if t, ok := last[cmd.TaskID]; ok && len(p.Tasks)+len(p.Positions) > 0 {
				fields := map[string]any{
					"task_id": cmd.TaskID, "project_id": t.Project, "status": t.Status, "category": t.Category, "priority": t.Priority,
					"archived_at": t.ArchivedAt, "trashed_at": t.TrashedAt,
					"model_id": t.ModelID, "model_auto": t.ModelAuto, "model": t.Model, "agent_id": t.AgentID, "agent": t.Agent,
					"reasoning_effort": t.ModelEffort, "service_tier": t.ModelTier,
					"tag_value": t.TagValue, "tag": t.Tag, "tag_class": t.TagClass,
					"prompt": t.Prompt, "prompt_preview": t.PreviewOnly,
					"git_auto_action": t.GitAutoAction, "git_auto_trigger": t.GitAutoTrigger,
					"auto_pr_target": t.AutoPRTarget, "auto_pr_target_url": t.AutoPRURL,
					"merge_target_branch": t.Target, "git_auto_error": t.GitAutoError,
					"auto_merge": t.AutoMerge, "auto_merge_on_goal_achieved": t.GoalMerge,
				}
				if actor := actors[cmd.TaskID]; !p.Snapshot && actor != "" {
					fields["actor_user_id"] = actor
				}
				if !send(liveFrame{Event: "task_inspector", Data: fields}) {
					return
				}
			}
		} else if p.Snapshot || len(p.Tasks)+len(p.Removed)+len(p.Positions) > 0 {
			seq++
			p.Sequence = seq
			if !send(liveFrame{Event: "task_state", Data: p}) {
				return
			}
		}
		dirty = map[string]string{}
		clear(actors)
		recordActor := func(id, actor string) {
			// A batch of changes by different people has no single actor.
			if prev, seen := actors[id]; !seen {
				actors[id] = actor
			} else if prev != actor {
				actors[id] = ""
			}
		}
		record := func(ev events.TaskEvent) {
			if len(ev.TaskIDs) > 0 {
				// Keep the bulk board read instead of issuing one query per moved task.
				dirty = nil
				for _, id := range ev.TaskIDs {
					recordActor(id, ev.ActorUserID)
				}
				return
			}
			recordActor(ev.TaskID, ev.ActorUserID)
			if ev.Type == events.TaskMerged {
				pending[ev.TaskID] = ev
			}
			if ev.ProjectID == "" || models.IsAggregateProject(ev.ProjectID) {
				dirty = nil
			} else if dirty != nil {
				dirty[ev.TaskID] = ev.ProjectID
			}
		}
		const batchWindow = 65 * time.Millisecond
		immediate := false
		select {
		case <-ctx.Done():
			return
		case <-cmd.taskLoss:
			last, dirty = nil, nil
		case sorts = <-cmd.resync:
			last = nil
			dirty = nil
		case ev := <-cmd.updates:
			record(ev)
			// Publish an isolated priority edit without waiting for a burst.
			// Still drain queued changes together, including mixed actors.
			immediate = ev.PriorityChanged && dirty != nil && time.Since(lastBatch) >= batchWindow
		case <-cmd.changed:
			dirty = nil
		}
		if !immediate {
			select {
			case <-ctx.Done():
				return
			case <-time.After(batchWindow):
			}
		}
		lastBatch = time.Now()
	drain:
		for {
			select {
			case <-cmd.taskLoss:
				// Replace pending deltas with one snapshot even if a rename arrived first.
				last, dirty = nil, nil
			case sorts = <-cmd.resync:
				last, dirty = nil, nil
			case ev := <-cmd.updates:
				record(ev)
			case <-cmd.changed:
				dirty = nil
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
