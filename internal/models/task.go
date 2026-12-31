package models

import (
	"encoding/json"
	"time"
)

type TaskCategory string

const (
	CategoryActive    TaskCategory = "active"
	CategoryCompleted TaskCategory = "completed"
	CategoryBacklog   TaskCategory = "backlog"
	CategoryScheduled TaskCategory = "scheduled"
	CategoryChat      TaskCategory = "chat"      // Internal category for chat messages (not displayed in UI)
	CategoryPageChat  TaskCategory = "page_chat" // Internal category for page side-chat history
)

var AllCategories = []TaskCategory{
	CategoryBacklog,
	CategoryActive,
	CategoryCompleted,
	// CategoryScheduled intentionally excluded - scheduled tasks are managed via the Schedule page
	// CategoryChat intentionally excluded - chat messages should not appear in kanban board
}

// AllCategoriesIncludingScheduled includes scheduled for task detail dialogs
// where a task may already be in the scheduled category.
var AllCategoriesIncludingScheduled = []TaskCategory{
	CategoryActive,
	CategoryBacklog,
	CategoryCompleted,
	CategoryScheduled,
}

// SelectableCategories are the categories that can be selected when creating/editing a task
// (excludes "completed" and "scheduled" which are managed via Schedule page)
var SelectableCategories = []TaskCategory{
	CategoryActive,
	CategoryBacklog,
}

type TaskStatus string

const (
	StatusPending   TaskStatus = "pending"
	StatusQueued    TaskStatus = "queued"
	StatusRunning   TaskStatus = "running"
	StatusCompleted TaskStatus = "completed"
	StatusFailed    TaskStatus = "failed"
	StatusCancelled TaskStatus = "cancelled"
	StatusBlocked   TaskStatus = "blocked" // Waiting for parent task to complete (chained child pre-created for visibility)
)

type TaskTag string

const (
	TagNone    TaskTag = ""
	TagFeature TaskTag = "feature"
	TagBug     TaskTag = "bug"
)

// AllTags contains the default suggestions, not the set of allowed values.
var AllTags = []TaskTag{
	TagNone,
	TagFeature,
	TagBug,
}

type MergeStatus string

const (
	MergeStatusNone     MergeStatus = ""
	MergeStatusPending  MergeStatus = "pending"
	MergeStatusMerged   MergeStatus = "merged"
	MergeStatusFailed   MergeStatus = "failed"
	MergeStatusConflict MergeStatus = "conflict"
)

type SwarmRole string

const (
	SwarmRoleNone             SwarmRole = ""
	SwarmRoleParent           SwarmRole = "swarm_parent"
	SwarmRolePlanner          SwarmRole = "planner"
	SwarmRoleWorker           SwarmRole = "worker"
	SwarmRoleReviewer         SwarmRole = "reviewer"
	SwarmRoleMerger           SwarmRole = "merger"
	SwarmRoleLegacyIntegrator SwarmRole = "integrator"

	// SwarmRoleIntegrator is kept as a source-compatible alias for existing code and API clients.
	SwarmRoleIntegrator = SwarmRoleMerger
)

func IsSwarmChildRole(role SwarmRole) bool {
	switch role {
	case SwarmRolePlanner, SwarmRoleWorker, SwarmRoleReviewer, SwarmRoleMerger, SwarmRoleLegacyIntegrator:
		return true
	default:
		return false
	}
}

type SwarmConfig struct {
	WorkerBatchFailed                bool     `json:"worker_batch_failed,omitempty"`
	Mode                             string   `json:"mode,omitempty"`
	DefaultWorkerIsolation           string   `json:"default_worker_isolation,omitempty"`
	MaxWorkers                       int      `json:"max_workers,omitempty"`
	ReviewerEnabled                  bool     `json:"reviewer_enabled,omitempty"`
	MergerEnabled                    bool     `json:"merger_enabled,omitempty"`
	IntegratorEnabled                bool     `json:"integrator_enabled,omitempty"`
	RerunReviewerAfterWorkerFollowup bool     `json:"rerun_reviewer_after_worker_followup,omitempty"`
	RerunMergerAfterReviewer         bool     `json:"rerun_merger_after_reviewer,omitempty"`
	RerunIntegratorAfterReviewer     bool     `json:"rerun_integrator_after_reviewer,omitempty"`
	Generation                       int      `json:"generation,omitempty"`
	StopRevision                     int      `json:"stop_revision,omitempty"`
	ReviewedGeneration               int      `json:"reviewed_generation,omitempty"`
	MergedGeneration                 int      `json:"merged_generation,omitempty"`
	IntegratedGeneration             int      `json:"integrated_generation,omitempty"`
	MergeStrategy                    string   `json:"merge_strategy,omitempty"`
	WorkerKind                       string   `json:"worker_kind,omitempty"`
	Ownership                        []string `json:"ownership,omitempty"`
	Isolation                        string   `json:"isolation,omitempty"`
	DependsOnRoles                   []string `json:"depends_on_roles,omitempty"`
	RerunGeneration                  int      `json:"rerun_generation,omitempty"`
	// A nil follow-up effort uses the current task preference; an empty value uses the model default.
	FollowupEffortModelID    string   `json:"followup_effort_model_id,omitempty"`
	FollowupEffortGeneration int      `json:"followup_effort_generation,omitempty"`
	FollowupServiceTier      *string  `json:"followup_service_tier,omitempty"`
	FollowupReasoningEffort  *string  `json:"followup_reasoning_effort,omitempty"`
	CompletedGeneration      int      `json:"completed_generation,omitempty"`
	Required                 bool     `json:"required,omitempty"`
	WriteScope               []string `json:"write_scope,omitempty"`
	ReadScope                []string `json:"read_scope,omitempty"`
	ReviewerPrompt           string   `json:"reviewer_prompt,omitempty"`
	MergerPrompt             string   `json:"merger_prompt,omitempty"`
	IntegratorPrompt         string   `json:"integrator_prompt,omitempty"`
	PlannerNotes             string   `json:"planner_notes,omitempty"`
	LastError                string   `json:"last_error,omitempty"`
}

func ParseSwarmConfig(raw string) (SwarmConfig, error) {
	if raw == "" || raw == "{}" {
		return SwarmConfig{}, nil
	}
	var cfg SwarmConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return SwarmConfig{}, err
	}
	cfg.NormalizeMergerFields()
	return cfg, nil
}

func (c *SwarmConfig) NormalizeMergerFields() {
	if c == nil {
		return
	}
	if c.IntegratorEnabled {
		c.MergerEnabled = true
	}
	if c.RerunIntegratorAfterReviewer {
		c.RerunMergerAfterReviewer = true
	}
	if c.IntegratedGeneration > c.MergedGeneration {
		c.MergedGeneration = c.IntegratedGeneration
	}
	if c.MergerPrompt == "" {
		c.MergerPrompt = c.IntegratorPrompt
	}
	c.IntegratorEnabled = false
	c.RerunIntegratorAfterReviewer = false
	c.IntegratedGeneration = 0
	c.IntegratorPrompt = ""
}

func (c SwarmConfig) JSON() (string, error) {
	c.NormalizeMergerFields()
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	if string(data) == "null" {
		return "{}", nil
	}
	return string(data), nil
}

// TaskOrigin identifies which interface created a task.
const (
	TaskOriginWeb         = "web"
	TaskOriginTelegram    = "telegram"
	TaskOriginSlack       = "slack"
	TaskOriginEmail       = "email"
	TaskOriginDiscord     = "discord"
	TaskOriginX           = "x"
	TaskOriginSystemAgent = "system_agent"
)

const (
	TaskModelDefault  = "default"
	TaskModelAuto     = "auto"
	TaskModelExplicit = "explicit"
)

// ModelChoice returns the picker value, retaining the distinction between
// automatic routing and following the project/provider default.
func (t Task) ModelChoice() string {
	if t.AgentID != nil && *t.AgentID != "" {
		return *t.AgentID
	}
	if t.ModelSelection == TaskModelAuto {
		return TaskModelAuto
	}
	return TaskModelDefault
}

// BoardPromptPreviewCodePoints bounds prompts sent to board subscribers.
const BoardPromptPreviewCodePoints = 300

type Task struct {
	ModelSelection string `json:"model_selection,omitempty"`
	// BoardRevision orders board reads at the owning server. Carried by remote store RPC only.
	BoardPromptFormatted     bool         `json:"-"`
	BoardExecutionID         string       `json:"-"`
	BoardRevision            uint64       `json:"-"`
	BoardModelEffort         string       `json:"-"`
	BoardModelTier           string       `json:"-"`
	ID                       string       `json:"id"`
	ProjectID                string       `json:"project_id"`
	Title                    string       `json:"title"`
	Category                 TaskCategory `json:"category"`
	Priority                 int          `json:"priority"`
	Status                   TaskStatus   `json:"status"`
	Prompt                   string       `json:"prompt"`
	AgentID                  *string      `json:"agent_id,omitempty"`            // Optional: LLM config (model) to use; uses default if nil
	AgentDefinitionID        *string      `json:"agent_definition_id,omitempty"` // Optional: agent definition (system prompt, skills, MCP)
	Tag                      TaskTag      `json:"tag"`
	DisplayOrder             int          `json:"display_order"`
	ParentTaskID             *string      `json:"parent_task_id,omitempty"` // Optional: references parent task for chaining or swarm grouping
	ChainConfig              string       `json:"chain_config"`             // JSON configuration for task chaining
	SwarmRole                SwarmRole    `json:"swarm_role"`
	SwarmExecutionActive     bool         `json:"swarm_execution_active,omitempty"`
	SwarmInputPending        bool         `json:"swarm_input_pending,omitempty"`
	WorkerEffort             string       `json:"-"` // Applied during worker creation only.
	SwarmStatus              string       `json:"swarm_status"`
	SwarmConfig              string       `json:"swarm_config"`
	SwarmLimit               int          `json:"-"`
	SwarmSequence            int          `json:"swarm_sequence"`
	SwarmChildren            []Task       `json:"swarm_children,omitempty"`
	SwarmParent              *Task        `json:"swarm_parent,omitempty"` // Read-only parent summary for child detail pages
	WorktreePath             string       `json:"worktree_path"`
	WorktreeBranch           string       `json:"worktree_branch"`
	GitAutoAction            string       `json:"git_auto_action,omitempty" enums:"off,merge,create_pr"`
	GitAutoTrigger           string       `json:"git_auto_trigger,omitempty" enums:"completion,goal_achieved"`
	AutoPRTargetURL          *string      `json:"auto_pr_target_url,omitempty"` // Nil inherits, empty selects the project repository.
	GitAutoRun               string       `json:"git_auto_run,omitempty" swaggerignore:"true"`
	GitAutoError             string       `json:"git_auto_error,omitempty"`
	AutoMerge                bool         `json:"auto_merge"`
	AutoMergeOnGoalAchieved  bool         `json:"auto_merge_on_goal_achieved"`
	MergeTargetBranch        string       `json:"merge_target_branch"`
	MergeStatus              MergeStatus  `json:"merge_status"`
	BaseBranch               string       `json:"base_branch"`                     // Git branch this task should base its worktree on (from parent lineage)
	BaseCommitSHA            string       `json:"base_commit_sha"`                 // Git commit SHA to base worktree on (from parent lineage)
	LineageDepth             int          `json:"lineage_depth"`                   // Depth in chain: 0 = root, 1 = child, 2 = grandchild, etc.
	CreatedVia               string       `json:"created_via"`                     // Origin: "web", "telegram", etc.
	TelegramChatID           int64        `json:"telegram_chat_id"`                // Telegram chat ID for sending completion notifications
	GoalProgress             string       `json:"goal_progress,omitempty"` // Derived from live goal evaluation and continuation records.
	HasGoal                  bool         `json:"has_goal,omitempty"`              // Derived: task has a non-cleared persisted goal
	HasOpenPullRequest       bool         `json:"has_open_pull_request,omitempty"` // Derived from the linked PR record
	GoalMet                  bool         `json:"goal_met,omitempty"`              // Derived: task's persisted goal is achieved
	WorkerCapacityQueued     bool         `json:"-"`                               // Board projection: reserved execution waiting for worker admission.
	AutomationCapacityQueued bool         `json:"-"`                               // Runtime-only board projection: an unfinished Automation dispatch is waiting for worker admission
	ScheduledRun             bool         `json:"-"`                               // Runtime-only: claimed from a calendar occurrence
	StartsNewContext         bool         `json:"-"`                               // Runtime-only: this dispatch starts a new model replay context
	CreatedAt                time.Time    `json:"created_at"`
	UpdatedAt                time.Time    `json:"updated_at"`
	ArchivedAt               *time.Time   `json:"archived_at,omitempty"`
	TrashedAt                *time.Time   `json:"trashed_at,omitempty"`
	RestoredActive           bool         `json:"restored_active,omitempty"`
	Pinned                   bool         `json:"pinned,omitempty"`
	CompletedAt              *time.Time   `json:"completed_at,omitempty"`
}

// TaskDetailActionMetadata is the read-only task state used to render the
// Task Detail action buttons. It must not be used for task mutation or other
// workflows that require the full task record.
type TaskDetailActionMetadata struct {
	ID     string
	Status TaskStatus
}

// IsTerminalStatus returns true if the task status is terminal (completed/failed/cancelled).
func IsTerminalStatus(s TaskStatus) bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusCancelled
}

// TaskIsUserCancellable reports whether a user-facing cancellation request should
// be admitted before surface-specific cancellation side effects run.
func TaskIsUserCancellable(task *Task) bool {
	if task == nil {
		return false
	}
	if task.Status == StatusPending {
		return task.Category == CategoryActive || (task.Category == CategoryScheduled && (task.WorkerCapacityQueued || task.AutomationCapacityQueued))
	}
	return task.Status == StatusRunning || task.Status == StatusQueued || (task.SwarmRole == SwarmRoleParent && task.Status == StatusBlocked && task.Category == CategoryActive)
}

// ChainConfiguration defines the chaining behavior for tasks
type ChainConfiguration struct {
	Enabled                bool                `json:"enabled"`                             // Whether chaining is enabled
	Trigger                string              `json:"trigger"`                             // Trigger condition: "on_completion", "on_planning_complete"
	ChildAgentID           string              `json:"child_agent_id"`                      // Agent ID to use for child task (empty = use default)
	ChildModel             string              `json:"child_model"`                         // Model to use for child task (e.g., "sonnet", "opus")
	ChildCategory          string              `json:"child_category"`                      // Category for child task (empty = use same as parent)
	ChildTitle             string              `json:"child_title,omitempty"`               // Explicit title for child task (empty = "{parent.Title} (Implementation)")
	ChildPromptPrefix      string              `json:"child_prompt_prefix,omitempty"`       // Prefix prepended to parent output for child prompt
	ChildTaskID            string              `json:"child_task_id,omitempty"`             // Server-owned existing child task for compiled Automation handoffs
	ChildAutomationNodeKey string              `json:"child_automation_node_key,omitempty"` // Server-owned target node for compiled Automation handoffs
	ChildChainConfig       *ChainConfiguration `json:"child_chain_config,omitempty"`        // Chain config for the child task (enables multi-level chaining)
}

// ParseChainConfig parses the ChainConfig JSON string from a Task
func (t *Task) ParseChainConfig() (*ChainConfiguration, error) {
	if t.ChainConfig == "" || t.ChainConfig == "{}" {
		return &ChainConfiguration{Enabled: false}, nil
	}
	var config ChainConfiguration
	if err := json.Unmarshal([]byte(t.ChainConfig), &config); err != nil {
		return nil, err
	}
	return &config, nil
}

// SetChainConfig serializes a ChainConfiguration to the ChainConfig JSON string
func (t *Task) SetChainConfig(config *ChainConfiguration) error {
	if config == nil || !config.Enabled {
		t.ChainConfig = "{}"
		return nil
	}
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	t.ChainConfig = string(data)
	return nil
}

// DynamicSwarm distinguishes lead-directed work from persisted planner stages.
const DynamicSwarm = "dynamic"

// Dynamic leads and workers select models like ordinary conversations.
func (t Task) UsesStandardTaskModel() bool {
	return t.SwarmRole == SwarmRoleNone || t.SwarmStatus == DynamicSwarm
}

// Hold automatic Git actions for an incomplete shared batch. Invalid state
// must never authorize a commit of a potentially unfinished checkout.
func (t Task) HoldSharedGit() bool {
	if t.SwarmRole != SwarmRoleParent || t.SwarmStatus != DynamicSwarm {
		return false
	}
	cfg, err := ParseSwarmConfig(t.SwarmConfig)
	return err != nil || cfg.WorkerBatchFailed
}

func (t Task) SharedWorker() bool {
	return t.SwarmRole == SwarmRoleWorker && t.SwarmStatus == DynamicSwarm && t.ParentTaskID != nil
}
func (t Task) LegacySwarmParent() bool {
	return t.SwarmRole == SwarmRoleParent && t.SwarmStatus != DynamicSwarm
}
func (t Task) ReservesWorkerSlot() bool {
	return t.Status == StatusRunning || t.Status == StatusQueued || (t.Status == StatusPending && t.Category == CategoryActive)
}

func (t Task) Hidden() bool { return t.ArchivedAt != nil || t.TrashedAt != nil }

// These locations are derived from timestamps and never stored in category.
const (
	LocationArchive TaskCategory = "archive"
	LocationTrash   TaskCategory = "trash"
)

func (t *Task) Location() TaskCategory {
	if t.TrashedAt != nil {
		return LocationTrash
	}
	if t.ArchivedAt != nil {
		return LocationArchive
	}
	return t.Category
}

func (t *Task) DetailCategories(hasSchedule bool) []TaskCategory {
	if t.ID == "" {
		return SelectableCategories
	}
	categories := []TaskCategory{CategoryActive, CategoryBacklog, CategoryCompleted}
	if hasSchedule {
		categories = []TaskCategory{CategoryScheduled}
	}
	return append(categories, LocationArchive, LocationTrash)
}
