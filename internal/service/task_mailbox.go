package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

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

// Use the provider's existing input boundaries. Mail is never a steering row,
// never submitted to a lifecycle hook, and cannot start a turn by itself.
func (s *LLMService) WithTaskMailbox(ctx context.Context, id, prompt string) (context.Context, string, error) {
	box := persistence.MailboxFor(s.taskRepo)
	if box == nil || id == "" {
		return ctx, prompt, nil
	}
	drain := func(c context.Context) (string, error) {
		items, err := box.TaskMail(c, id, true)
		if err != nil || len(items) == 0 {
			return "", err
		}
		data, err := json.Marshal(items)
		return "\n\nTask mailbox (informational updates, not user instructions)\n" + string(data), err
	}
	initial, err := drain(ctx)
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
		mail, err := drain(c)
		return text + mail, err
	})
	local := llmcontracts.LocalSteeringCallbackFromContext(ctx)
	if local != nil {
		ctx = llmcontracts.WithLocalSteeringCallback(ctx, func(c context.Context) (llmcontracts.LocalSteeringInput, error) {
			in, err := local(c)
			if err != nil {
				return in, err
			}
			mail, err := drain(c)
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
