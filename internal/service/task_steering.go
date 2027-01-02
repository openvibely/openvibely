package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
)

type TaskDeliveryMode string

const (
	DeliveryMessage TaskDeliveryMode = "message"
	DeliveryQueue   TaskDeliveryMode = "queue"
	DeliverySteer   TaskDeliveryMode = "steer"
)

// Validate at the tool boundary even for callers bypassing provider schemas.
func (m *TaskDeliveryMode) UnmarshalJSON(data []byte) error {
	var value *string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if value == nil {
		*m = DeliveryQueue
		return nil
	}
	switch TaskDeliveryMode(*value) {
	case DeliveryQueue, DeliverySteer, DeliveryMessage:
		*m = TaskDeliveryMode(*value)
		return nil
	default:
		return fmt.Errorf("send_to_task mode must be queue, steer or message")
	}
}

// SteerTaskInput pins the request to the current execution. The store checks
// that turn in the insert transaction and may queue the message as it closes.
// A nil input with no error means the caller should send a normal follow-up.
func SteerTaskInput(ctx context.Context, execs persistence.ExecutionStore, inputs persistence.ThreadInputStore, task *models.Task, message, source string, build func(*models.Task, string, string) *models.ThreadInput) (*models.ThreadInput, error) {
	if task == nil || execs == nil || inputs == nil {
		return nil, fmt.Errorf("task steering is unavailable")
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return nil, fmt.Errorf("message is required")
	}
	active, err := execs.FindActiveTaskThreadExecution(ctx, task.ID, "")
	if err != nil {
		return nil, err
	}
	if active == nil {
		return nil, nil
	}
	var input *models.ThreadInput
	if build != nil {
		input = build(task, active.ID, active.AgentConfigID)
	}
	if input == nil {
		input = &models.ThreadInput{}
	}
	input.Scope, input.ProjectID, input.TaskID = models.ThreadInputScopeTask, task.ProjectID, task.ID
	input.AgentConfigID, input.Source, input.Content = active.AgentConfigID, source, message
	input.ExpectedTurnID = active.ID
	if automation, ok := AutomationContextFromContext(ctx); ok && automation.ProjectID == task.ProjectID && len(automation.Bindings) > 0 {
		input.SteeringAutomation = &automation
	}
	if err := inputs.CreateSteeringForActiveExecution(ctx, input, active.ID); err != nil {
		if errors.Is(err, persistence.ErrNoActiveTurn) || errors.Is(err, persistence.ErrActiveTurnChanged) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot steer task: %w", err)
	}
	return input, nil
}

// FollowupStartupStatus checks the execution claimed by a fallback follow-up.
// The input is marked applied before worktree setup and other startup steps.
func FollowupStartupStatus(ctx context.Context, execs persistence.ExecutionStore, id string) (status, message string) {
	execution, err := execs.GetByID(persistence.WithExecutionPayload(ctx, persistence.ExecutionError), id)
	if err != nil || execution == nil {
		return "unknown", "Follow-up was admitted but its execution status could not be verified"
	}
	switch execution.Status {
	case models.ExecFailed, models.ExecCancelled:
		return string(execution.Status), execution.ErrorMessage
	case models.ExecCompleted:
		return "completed", ""
	default:
		return "started", ""
	}
}

type steeringAccessStore interface {
	CheckSteeringAccess(context.Context, string) error
	CheckQueuedSteeringAccess(context.Context, string, string) error
	CheckSteeringParticipants(context.Context, string) error
}

func localSteeringStore(inputs persistence.ThreadInputStore, executionID string) (steeringAccessStore, error) {
	if _, remote := remoteid.ServerOf(executionID); remote || executionID == "" {
		return nil, persistence.ErrProjectDenied
	}
	if wrapper, ok := inputs.(interface {
		Local() persistence.ThreadInputStore
	}); ok {
		inputs = wrapper.Local()
	}
	store, ok := inputs.(steeringAccessStore)
	if !ok {
		return nil, persistence.ErrProjectDenied
	}
	return store, nil
}

// CheckSteeringAccess uses the same policy as transactional admission. A remote
// projection or a store without an authoritative check cannot grant steering.
func CheckSteeringAccess(ctx context.Context, inputs persistence.ThreadInputStore, executionID string) error {
	store, err := localSteeringStore(inputs, executionID)
	if err != nil {
		return err
	}
	return store.CheckSteeringAccess(ctx, executionID)
}

// CheckQueuedSteeringAccess checks both the converter and the message author.
func CheckQueuedSteeringAccess(ctx context.Context, inputs persistence.ThreadInputStore, executionID, inputID string) error {
	store, err := localSteeringStore(inputs, executionID)
	if err != nil {
		return err
	}
	if inputID == "" {
		return persistence.ErrProjectDenied
	}
	return store.CheckQueuedSteeringAccess(ctx, executionID, inputID)
}

// CheckSteeringParticipants revalidates everyone whose instructions were
// delivered to this execution, including when it has already finished.
func CheckSteeringParticipants(ctx context.Context, inputs persistence.ThreadInputStore, executionID string) error {
	store, err := localSteeringStore(inputs, executionID)
	if err != nil {
		return err
	}
	return store.CheckSteeringParticipants(ctx, executionID)
}
