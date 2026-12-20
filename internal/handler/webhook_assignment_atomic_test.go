package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// failingAssignmentWebhookStore fails every task agent assignment save.
type failingAssignmentWebhookStore struct {
	persistence.WebhookStore
}

func (failingAssignmentWebhookStore) SetTaskAgentAssignments(context.Context, string, []string) error {
	return errors.New("injected assignment failure")
}

func (failingAssignmentWebhookStore) SetTaskAgentAssignmentsInTx(context.Context, persistence.Tx, string, []string) error {
	return errors.New("injected assignment failure")
}

func TestWebhookAssignmentFailureLeavesNoRunnableTask(t *testing.T) {
	tc := newWebhookTestContext(t)
	ctx := context.Background()
	h := tc.handler

	agent := tc.createAgent(t, "Atomic Webhook Agent")
	endpoint := tc.createEndpoint(t, "default", "Atomic Hook", true)
	endpoint.AgentDefinitionID = &agent.ID
	if err := tc.webhookRepo.Update(ctx, endpoint); err != nil {
		t.Fatalf("set endpoint agent: %v", err)
	}

	h.webhookRepo = failingAssignmentWebhookStore{WebhookStore: tc.webhookRepo}
	if _, err := h.createWebhookTaskFromEndpoint(ctx, endpoint, "test", "atomic", "{}"); err == nil {
		t.Fatal("expected assignment failure to be returned to the caller")
	}

	tasks, err := tc.stores.Tasks.ListByProject(ctx, "default", "")
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	for _, task := range tasks {
		if task.CreatedVia == models.TaskOriginWebhook {
			t.Fatalf("assignment failure left webhook task %q persisted and schedulable (status=%s, category=%s)", task.ID, task.Status, task.Category)
		}
	}
}
