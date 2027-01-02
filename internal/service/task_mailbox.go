package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func PostTaskMessage(ctx context.Context, repo persistence.TaskStore, project, to, from, text string) (string, error) {
	box := persistence.MailboxFor(repo)
	if box == nil {
		return "", errors.New("task mailbox unavailable")
	}
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 16384 {
		return "", errors.New("mailbox message must be 1-16384 bytes")
	}
	if from == to {
		return "", errors.New("choose a different recipient")
	}
	id, err := box.PostTaskMail(ctx, project, to, from, text)
	if err != nil {
		return "", err
	}
	return taskToolJSON(map[string]any{"task_id": to, "mode": DeliveryMessage, "status": "stored", "message_id": id})
}

type taskMailKey struct{}

type taskMailDelivery struct {
	box     persistence.TaskMailbox
	task    string
	through atomic.Int64
}

func pendingMailID(ctx context.Context) int64 {
	d, _ := ctx.Value(taskMailKey{}).(*taskMailDelivery)
	if d == nil {
		return 0
	}
	return d.through.Load()
}

// A provider response (including a tool call) confirms the preceding input.
// On cancellation or provider failure leave unconfirmed mail for the next run.
func AcknowledgeTaskMail(ctx context.Context) error {
	d, _ := ctx.Value(taskMailKey{}).(*taskMailDelivery)
	if d == nil {
		return nil
	}
	return d.ack(ctx)
}

func (d *taskMailDelivery) ack(ctx context.Context) error {
	through := d.through.Load()
	if through == 0 {
		return nil
	}
	if err := d.box.AcknowledgeTaskMail(ctx, d.task, through); err != nil {
		return err
	}
	d.through.CompareAndSwap(through, 0)
	return nil
}

// WithTaskMailbox exposes mail to provider loops separately from user steering.
func (s *LLMService) WithTaskMailbox(ctx context.Context, id string, executionID ...string) (context.Context, error) {
	box := persistence.MailboxFor(s.taskRepo)
	if box == nil || id == "" {
		return ctx, nil
	}
	delivery := &taskMailDelivery{box: box, task: id}
	ctx = context.WithValue(ctx, taskMailKey{}, delivery)
	next := func(c context.Context) ([]llmcontracts.AgentMessage, error) {
		if err := delivery.ack(c); err != nil {
			return nil, err
		}
		var items []persistence.TaskMail
		var err error
		if len(executionID) > 0 {
			bound, ok := box.(interface {
				TaskMailForExecution(context.Context, string, string) ([]persistence.TaskMail, error)
			})
			if !ok || executionID[0] == "" {
				return nil, persistence.ErrProjectDenied
			}
			items, err = bound.TaskMailForExecution(c, id, executionID[0])
		} else {
			items, err = box.TaskMail(c, id, 0, true)
		}
		if err != nil || len(items) == 0 {
			return nil, err
		}
		messages := make([]llmcontracts.AgentMessage, 0, len(items))
		for _, item := range items {
			data, err := json.Marshal(item)
			if err != nil {
				return nil, err
			}
			messages = append(messages, llmcontracts.AgentMessage{Author: item.Sender, Recipient: id, Text: models.TaskMailPrefix + string(data)})
		}
		delivery.through.Store(items[len(items)-1].ID)
		return messages, nil
	}
	initial, err := next(ctx)
	if err != nil {
		return ctx, err
	}
	pending := func(c context.Context) bool {
		// A failed peek can wait for the normal response boundary, where Next reports errors.
		items, err := box.TaskMail(c, id, delivery.through.Load(), false)
		return err == nil && len(items) != 0
	}
	return llmcontracts.WithMailboxInput(ctx, llmcontracts.MailboxInput{Recipient: id, Initial: initial, Pending: pending, AfterResponse: next}), nil
}
