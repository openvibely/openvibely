package events

import (
	"encoding/json"
	"errors"
)

// ErrMaxSubscribers is returned when the subscriber limit is reached
var ErrMaxSubscribers = errors.New("maximum subscriber limit reached")

// TaskEventType represents the type of task event
type TaskEventType string

const (
	ComputerStatusChanged         TaskEventType = "computer_status_changed"
	AccountUsageUpdated           TaskEventType = "account_usage_updated"
	AgentsChanged                 TaskEventType = "agents_changed"
	PluginPagesChanged            TaskEventType = "plugin_pages_changed"
	SkillDependencyApproval       TaskEventType = "skill_dependency_approval"
	SkillDependencyProgress       TaskEventType = "skill_dependency_progress"
	TaskFilesChanged              TaskEventType = "task_files_changed"
	TaskStatusChanged             TaskEventType = "task_status_changed"
	TaskCategoryChanged           TaskEventType = "task_category_changed"
	TaskThreadExecutionStarted    TaskEventType = "task_thread_execution_started"
	TaskThreadExecutionRunning    TaskEventType = "task_thread_execution_running"
	TaskThreadInputApplied        TaskEventType = "task_thread_input_applied"
	TaskThreadInputQueued         TaskEventType = "task_thread_input_queued"
	TaskThreadInputSteered        TaskEventType = "task_thread_input_steered"
	TaskThreadInputEdited         TaskEventType = "task_thread_input_edited"
	TaskThreadInputCancelled      TaskEventType = "task_thread_input_cancelled"
	TaskLifecycleExecutionChanged TaskEventType = "task_lifecycle_execution_changed"
	TaskReviewsChanged            TaskEventType = "task_reviews_changed"
	TaskChainChanged              TaskEventType = "task_chain_changed"
	TaskScheduleChanged           TaskEventType = "task_schedule_changed"
	TaskGoalUpdated               TaskEventType = "task_goal_updated"
	TaskGoalPaused                TaskEventType = "task_goal_paused"
	TaskGoalResumed               TaskEventType = "task_goal_resumed"
	TaskGoalCleared               TaskEventType = "task_goal_cleared"
	TaskGoalEvaluated             TaskEventType = "task_goal_evaluated"
	TaskGoalFollowupQueued        TaskEventType = "task_goal_followup_queued"
	TaskMerged                    TaskEventType = "task_merged"
	GitActionChanged              TaskEventType = "git_action_changed"
	ChecklistChanged              TaskEventType = "checklist_changed"
	TaskProjectionChanged         TaskEventType = "task_projection_changed"
	TaskBoardUpdated              TaskEventType = "task_board_updated"
	TaskDeleted                   TaskEventType = "task_deleted"
	MixtureProgress               TaskEventType = "mixture_progress"
	MentionToast                  TaskEventType = "mention_toast"
	AlertCreated                  TaskEventType = "alert_created"
	AutomationDefinitionUpdated   TaskEventType = "automation_definition_updated"
	AutomationInvocationStarted   TaskEventType = "automation_invocation_started"
	AutomationInvocationUpdated   TaskEventType = "automation_invocation_updated"
	AutomationWorkItemUpdated     TaskEventType = "automation_work_item_updated"
	AutomationTransitionCreated   TaskEventType = "automation_transition_created"
	AutomationResourceLinked      TaskEventType = "automation_resource_linked"
)

// MergeNotification identifies one completed merge. Counts describe the saved
// review diff, which can differ from the live diff before integration.
type MergeNotification struct {
	MergeRevision int64 `json:"merge_revision,omitempty"`
	// Public correlation key. Remote forwarding strips fields named *Token as credentials.
	ConfirmationKey string `json:"token" remote:"raw"`
	Method          string `json:"method"`
	TargetBranch    string `json:"target_branch"`
	// A nil value means the owner predates worktree identity. Explicit false means cleanup removed it.
	HasWorktree     *bool  `json:"has_worktree,omitempty"`
	WorktreeBranch  string `json:"worktree_branch"`
	WorktreePath    string `json:"worktree_path"`
	WorktreeSummary string `json:"worktree_summary"`
	Files           int    `json:"files"`
	Insertions      int    `json:"insertions"`
	Deletions       int    `json:"deletions"`
}

// GitPreferences carries the saved target and method, never repository credentials or paths.
type GitPreferences struct {
	Mode        string `json:"mode"`
	Repository  string `json:"repository" remote:"raw"`
	Branch      string `json:"branch" remote:"raw"`
	LocalBranch string `json:"local_branch" remote:"raw"`
	Method      string `json:"method"`
}

// TaskEvent represents a task state change event
type TaskEvent struct {
	PriorityChanged bool               `json:"-"` // Local task feed scheduling hint for an explicit inspector choice.
	AudienceOrgID   string             `json:"-"`
	AudienceUserID  string             `json:"-"`
	ActorUserID     string             `json:"actor_user_id,omitempty" remote:"raw"` // verified actor on the originating server
	GitPreferences  *GitPreferences    `json:"preferences,omitempty"`
	Merge           *MergeNotification `json:"merge,omitempty"`
	GitPickerID     string             `json:"picker_id,omitempty" remote:"raw"`

	ShowTaskToast       bool          `json:"show_task_toast,omitempty"` // Set per recipient by the originating server.
	MentionRecipient    string        `json:"-"`                         // Local only. Peers use their authenticated socket identity.
	RemoteUserID        string        `json:"-"`                         // local owner of the remote socket that delivered the event
	AlertSource         string        `json:"alert_source,omitempty"`
	AlertTitle          string        `json:"alert_title,omitempty"`
	AlertSeverity       string        `json:"alert_severity,omitempty"`
	AlertURL            string        `json:"alert_url,omitempty"`
	DependencyName      string        `json:"dependency_name,omitempty"`
	Type                TaskEventType `json:"type"`
	TaskID              string        `json:"task_id"`
	TaskIDs             []string      `json:"task_ids,omitempty"` // Bulk projection changes within this project.
	TaskMoved           bool          `json:"task_moved,omitempty"`
	TaskName            string        `json:"task_name,omitempty"`
	ProjectID           string        `json:"project_id,omitempty"`
	Status              string        `json:"status,omitempty"`
	Category            string        `json:"category,omitempty"`
	OldStatus           string        `json:"old_status,omitempty"`
	OldCategory         string        `json:"old_category,omitempty"`
	PageInstanceID      string        `json:"page_instance_id,omitempty"`
	AlertID             string        `json:"alert_id,omitempty"`
	ExecID              string        `json:"exec_id,omitempty"`
	Message             string        `json:"message,omitempty"`
	InputAuthorID       string        `json:"-"`                           // Original author, even when someone else converts the row to steering.
	OwnInput            bool          `json:"own_pending_input,omitempty"` // Set for each subscriber on the owning server.
	PendingInputID      string        `json:"pending_input_id,omitempty"`
	AuthorName          string        `json:"author_name,omitempty"`
	HasAttachments      bool          `json:"has_attachments,omitempty"`
	Phase               string        `json:"phase,omitempty"`
	TotalReferences     int           `json:"total_references,omitempty"`
	CompletedReferences int           `json:"completed_references,omitempty"`
	GoalID              string        `json:"goal_id,omitempty"`
	GoalStatus          string        `json:"goal_status,omitempty"`
	GoalObjective       string        `json:"goal_objective,omitempty"`
	GoalReason          string        `json:"goal_reason,omitempty"`
	BlockerKey          string        `json:"blocker_key,omitempty"`
	BlockerCount        int           `json:"blocker_count,omitempty"`
	AutomationID        string        `json:"automation_id,omitempty"`
	VersionID           string        `json:"version_id,omitempty"`
	InvocationID        string        `json:"invocation_id,omitempty"`
	WorkItemID          string        `json:"work_item_id,omitempty"`
	NodeID              string        `json:"node_id,omitempty"`
}

// Subscriber is a channel that receives task events
type Subscriber chan TaskEvent

// Broadcaster manages event subscribers and publishes events to them
type Broadcaster struct {
	core broadcaster[TaskEvent, Subscriber]
}

// NewBroadcaster creates a new event broadcaster
func NewBroadcaster() *Broadcaster {
	return NewBroadcasterWithLimit(0)
}

// NewBroadcasterWithLimit sets the subscriber budget. Nonpositive values use the default.
func NewBroadcasterWithLimit(limit int) *Broadcaster {
	b := &Broadcaster{core: newBroadcaster[TaskEvent, Subscriber](100)}
	if limit > 0 {
		b.core.maxSubscribers = limit
	}
	return b
}

// Subscribe adds a new subscriber and returns a channel for receiving events.
// Returns ErrMaxSubscribers if the subscriber limit has been reached.
func (b *Broadcaster) Subscribe() (Subscriber, error) {
	return b.SubscribeProject("")
}

// SubscribeProject adds a subscriber that receives events for one project.
// Returns ErrMaxSubscribers if the subscriber limit has been reached.
func (b *Broadcaster) SubscribeProject(projectID string) (Subscriber, error) {
	return b.core.subscribeFiltered(projectID, func(ev TaskEvent) bool {
		return ev.Type != TaskProjectionChanged && ev.Type != ChecklistChanged && ev.Type != GitActionChanged
	})
}

// SubscribeTaskView includes read invalidations for task-list subscribers and
// peer relays. They are not lifecycle transitions for execution consumers.
func (b *Broadcaster) SubscribeTaskView(projectID string) (Subscriber, error) {
	return b.core.SubscribeScoped(projectID)
}

func (b *Broadcaster) SubscribeChecklist(projectID, taskID string) (Subscriber, error) {
	return b.core.subscribeFiltered(projectID, func(ev TaskEvent) bool { return ev.Type == ChecklistChanged && ev.TaskID == taskID })
}

// SubscribeComputer queues only events that can change this computer's status.
// Project-wide status changes also affect task-scoped computers.
func (b *Broadcaster) SubscribeComputer(projectID, taskID string) (Subscriber, error) {
	return b.core.subscribeFiltered(projectID, func(event TaskEvent) bool {
		if event.ProjectID != projectID || (event.TaskID != "" && event.TaskID != taskID) {
			return false
		}
		switch event.Type {
		case ComputerStatusChanged, TaskStatusChanged:
			return true
		case TaskDeleted:
			return event.TaskID == taskID
		default:
			return false
		}
	})
}

// Unsubscribe removes a subscriber and closes its channel.
func (b *Broadcaster) Unsubscribe(sub Subscriber) {
	b.core.Unsubscribe(sub)
}

// Publish sends an event to global subscribers and subscribers for the event project.
func (b *Broadcaster) Publish(event TaskEvent) {
	b.core.PublishScoped(event.ProjectID, event)
}

// DeliveryAttempts returns the total number of subscriber delivery attempts.
func (b *Broadcaster) DeliveryAttempts() uint64 {
	return b.core.DeliveryAttempts()
}

// SubscriberCount returns the current number of subscribers.
func (b *Broadcaster) SubscriberCount() int {
	return b.core.SubscriberCount()
}

// ToSSE converts a TaskEvent to SSE format
func (e TaskEvent) ToSSE() string {
	data, _ := json.Marshal(e)
	return "data: " + string(data) + "\n\n"
}

// Missed signals that this subscriber lost one or more events.
func (b *Broadcaster) Missed(sub Subscriber) <-chan struct{} { return b.core.Missed(sub) }

// SubscribeAccountUsage receives only account-usage invalidations for this organization.
func (b *Broadcaster) SubscribeAccountUsage(org string) (Subscriber, error) {
	return b.core.subscribeFiltered("", func(event TaskEvent) bool {
		return org != "" && event.AudienceOrgID == org && event.Type == AccountUsageUpdated && event.ProjectID == ""
	})
}

// PublishGlobalAgentsChanged invalidates server-local agent lists in every
// project. Never include agent details in this cross-project notification.
func (b *Broadcaster) PublishGlobalAgentsChanged() {
	b.core.mu.RLock()
	defer b.core.mu.RUnlock()
	for _, subscribers := range b.core.scopedSnapshots {
		b.core.deliverLocked(subscribers, TaskEvent{Type: AgentsChanged})
	}
}

// SubscribeExecutionChanges excludes unrelated board and inspector updates.
func (b *Broadcaster) SubscribeExecutionChanges() (Subscriber, error) {
	return b.core.subscribeFiltered("", func(ev TaskEvent) bool {
		switch ev.Type {
		case TaskThreadExecutionStarted, TaskThreadExecutionRunning, TaskThreadInputApplied, TaskStatusChanged, TaskCategoryChanged, TaskDeleted:
			return true
		}
		return false
	})
}

// PublishOrganizationAlertsChanged invalidates lists only. Never fan out the
// connection name or ID. Each subscriber reloads with its own current access.
func (b *Broadcaster) PublishOrganizationAlertsChanged(org, user string) {
	if org == "" {
		return
	}
	b.core.mu.RLock()
	defer b.core.mu.RUnlock()
	for _, subscribers := range b.core.scopedSnapshots {
		b.core.deliverLocked(subscribers, TaskEvent{Type: AlertCreated, AudienceOrgID: org, AudienceUserID: user})
	}
}
