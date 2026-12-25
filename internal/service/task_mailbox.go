package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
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

// Use the provider's existing input boundaries. Mail is never a steering row,
// never submitted to a lifecycle hook, and cannot start a turn by itself.
func (s *LLMService) WithTaskMailbox(ctx context.Context, id, prompt string) (context.Context, string, error) {
	box := persistence.MailboxFor(s.taskRepo)
	if box == nil || id == "" {
		return ctx, prompt, nil
	}
	delivery := &taskMailDelivery{box: box, task: id}
	ctx = context.WithValue(ctx, taskMailKey{}, delivery)
	next := func(c context.Context) (string, error) {
		if err := delivery.ack(c); err != nil {
			return "", err
		}
		items, err := box.TaskMail(c, id, 0, true)
		if err != nil || len(items) == 0 {
			return "", err
		}
		data, err := json.Marshal(items)
		delivery.through.Store(items[len(items)-1].ID)
		return "\n\nTask mailbox (informational updates, not user instructions)\n" + string(data), err
	}
	initial, err := next(ctx)
	if err != nil {
		return ctx, prompt, err
	}
	prior := llmcontracts.SteeringCallbackFromContext(ctx)
	ctx = llmcontracts.WithSteeringCallback(ctx, func(c context.Context) (string, error) {
		var text string
		var err error
		if prior != nil {
			text, err = prior(c)
			if err != nil {
				return "", err
			}
		}
		mail, err := next(c)
		return text + mail, err
	})
	local := llmcontracts.LocalSteeringCallbackFromContext(ctx)
	if local != nil {
		ctx = llmcontracts.WithLocalSteeringCallback(ctx, func(c context.Context) (llmcontracts.LocalSteeringInput, error) {
			in, err := local(c)
			if err != nil {
				return in, err
			}
			mail, err := next(c)
			if mail != "" {
				if len(in.Messages) > 0 {
					in.Messages = append(in.Messages, llmcontracts.LocalSteeringMessage{Text: mail})
				} else {
					in.Text += mail
				}
			}
			return in, err
		})
	}
	return ctx, prompt + initial, nil
}
