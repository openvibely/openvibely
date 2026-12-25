package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type TaskDeliveryMode string

const (
	DeliveryQueue TaskDeliveryMode = "queue"
	DeliverySteer TaskDeliveryMode = "steer"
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
	case DeliveryQueue, DeliverySteer:
		*m = TaskDeliveryMode(*value)
		return nil
	default:
		return fmt.Errorf("send_to_task mode must be queue or steer")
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
	if err := inputs.CreateSteeringForActiveExecution(ctx, input, active.ID); err != nil {
		if errors.Is(err, persistence.ErrNoActiveTurn) || errors.Is(err, persistence.ErrActiveTurnChanged) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot steer task: %w", err)
	}
	return input, nil
}
