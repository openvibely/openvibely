package persistence

import (
	"context"
	"errors"
	"github.com/openvibely/openvibely/internal/models"
)

// ExecutionAdmissionFinalizer is local to the server dispatching the run.
// It is deliberately excluded from the RPC task store.
type ExecutionAdmissionFinalizer interface {
	CloseExecutionOnAccessError(ctx context.Context, taskID, executionID string, expected models.ExecutionStatus, cause error) (bool, error)
}

// IsAccessDenied distinguishes confirmed denials from failures to verify access.
func IsAccessDenied(err error) bool {
	return errors.Is(err, ErrProjectDenied) || errors.Is(err, ErrOrgDenied)
}

// AccessErrorOutcome keeps the stored result and the live terminal event in sync.
func AccessErrorOutcome(cause error) (models.ExecutionStatus, string) {
	if IsAccessDenied(cause) {
		return models.ExecCancelled, "Execution authorization denied"
	}
	return models.ExecFailed, "Could not verify execution permissions"
}

// Explicit deletion may discard only the transfer observed by the caller.
// An empty transfer ID means the task was not moving when selected.
type taskDeletionKey struct{}
type taskDeletionSelection struct{ taskID, transferID, state string }

var ErrTaskMoveChanged = errors.New("task transfer changed during deletion")

func WithTaskDeletionSelection(ctx context.Context, taskID string, move *models.TaskMove) context.Context {
	selection := taskDeletionSelection{taskID: taskID}
	if move != nil {
		selection.transferID, selection.state = move.ID, move.State
	}
	return context.WithValue(ctx, taskDeletionKey{}, selection)
}

func TaskDeletionTransfer(ctx context.Context, taskID string) (string, string, bool) {
	selection, ok := ctx.Value(taskDeletionKey{}).(taskDeletionSelection)
	return selection.transferID, selection.state, ok && selection.taskID == taskID
}

var ErrDuplicateTask = errors.New("task with this name already exists in this project")

// ProjectTaskStatusCounts contains only the task predicates needed by the
// terminal status view. It intentionally does not hydrate task cards.
type ProjectTaskStatusCounts struct {
	ActiveTasks int
	QueuedTasks int
	FailedTasks int
}

// ActiveTaskAdmission is the compact row returned by
// ListActivePendingAdmissions. It is an admission hint, not a complete task;
// callers that need prompt, workflow, worktree, or other execution detail must
// reload the task through GetByID.
type ActiveTaskAdmission struct {
	ID                string
	ProjectID         string
	Title             string
	Category          models.TaskCategory
	Priority          int
	Status            models.TaskStatus
	AgentID           *string
	AgentDefinitionID *string
	ParentTaskID      *string
	SwarmStatus       string
	SwarmRole         models.SwarmRole
}

// ChatTaskContextRow is the bounded task projection used to build external
// channel Chat context. It is intentionally not a models.Task so callers
// cannot accidentally treat it as a full record for mutation or execution.
type ChatTaskContextRow struct {
	ID            string
	Title         string
	Category      models.TaskCategory
	Priority      int
	Status        models.TaskStatus
	PromptPreview string
	AgentID       *string
	Tag           models.TaskTag
	ParentTaskID  *string
	ChainConfig   string
}

// ProjectedTaskCategoryChange describes one compact task row moved by a
// project-scoped normalization update.
type ProjectedTaskCategoryChange struct {
	ID          string
	Title       string
	OldCategory models.TaskCategory
	Category    models.TaskCategory
}

// TaskReference is the compact task projection used by machine-facing reference
// lookup. It deliberately omits detail-only task payloads.
type TaskReference struct {
	RestoredActive           bool
	ID                       string
	ProjectID                string
	Title                    string
	Prompt                   string
	Category                 models.TaskCategory
	Priority                 int
	Status                   models.TaskStatus
	AgentID                  *string
	AgentDefinitionID        *string
	Tag                      models.TaskTag
	DisplayOrder             int
	ParentTaskID             *string
	ChainEnabled             bool
	SwarmRole                models.SwarmRole
	HasRunnableSwarmChild    bool
	HasGoal                  bool
	AutomationCapacityQueued bool
}

var ErrActiveLaneTaskChanged = errors.New("active lane task changed")

var ErrActiveLaneLifecycleOwned = errors.New("active lane task requires lifecycle-owned activation")

type ActiveLaneTaskMove struct {
	ID               string              `json:"id"`
	ExpectedCategory models.TaskCategory `json:"category"`
	ExpectedStatus   models.TaskStatus   `json:"status"`
}

type activeLaneExpectedStateKey struct{}

// WithActiveLaneExpectedState carries a browser-observed state fence into a
// lifecycle owner's first durable mutation.
func WithActiveLaneExpectedState(ctx context.Context, move ActiveLaneTaskMove) context.Context {
	return context.WithValue(ctx, activeLaneExpectedStateKey{}, move)
}

func activeLaneExpectedState(ctx context.Context, taskID string) (ActiveLaneTaskMove, bool) {
	if ctx == nil {
		return ActiveLaneTaskMove{}, false
	}
	move, ok := ctx.Value(activeLaneExpectedStateKey{}).(ActiveLaneTaskMove)
	return move, ok && move.ID == taskID && move.ExpectedCategory != "" && move.ExpectedStatus != ""
}

// ActiveLaneExpectedState exposes the guarded move to lifecycle-owning services.
func ActiveLaneExpectedState(ctx context.Context, taskID string) (ActiveLaneTaskMove, bool) {
	return activeLaneExpectedState(ctx, taskID)
}

type ActiveLaneTaskAdmission struct {
	RunAsUserID string
	Task        models.Task
	ExecutionID string
}

// TaskDispatchClaim is the authoritative ordinary-worker dispatch state loaded
// in the same write transaction that promotes its Task to running.
type TaskDispatchClaim struct {
	Task              models.Task
	AutomationContext models.AutomationContext
}

// TaskDiscoveryFilter bounds a read-only, current-project task discovery query.
type TaskDiscoveryFilter struct {
	// Query is an optional partial (case-insensitive substring) title match.
	Query string
	// Category optionally restricts results to a single non-chat category.
	Category string
	// Status optionally restricts results to a single task status.
	Status string
	// MergeStatus optionally restricts results by stored merge status. The value
	// "unmerged" matches tasks with a worktree branch that is not yet merged.
	MergeStatus string
	// Limit caps the number of returned rows. Callers should clamp before use.
	Limit int
	// Offset skips the first N rows for pagination.
	Offset int
}

type TaskWorktreeCleanup struct {
	TaskID         string
	WorktreePath   string
	WorktreeBranch string
	DeleteBranch   bool
}

type TaskDeletionManifest struct {
	TaskIDs                  []string
	TaskWorktrees            []TaskWorktreeCleanup
	GeneratedPreviewSources  []string
	TaskAttachmentPaths      []string
	ExecutionAttachmentPaths []string
	PendingUploadSessionIDs  []string
	SwarmChildTaskIDs        []string
}

// TaskWithSchedule represents a task with its schedule information for calendar view
type TaskWithSchedule struct {
	Task                   models.Task
	Schedule               *models.Schedule
	AutomationScheduleName string
}

type visibilitySelectionKey struct{}

// WithTaskVisibilitySelection fences a change against the caller's observed state.
func WithTaskVisibilitySelection(ctx context.Context, task *models.Task) context.Context {
	return context.WithValue(ctx, visibilitySelectionKey{}, *task)
}

func TaskVisibilitySelection(ctx context.Context) (models.Task, bool) {
	task, ok := ctx.Value(visibilitySelectionKey{}).(models.Task)
	return task, ok
}
