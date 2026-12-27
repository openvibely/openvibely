package contracts

import "context"

// AgentMessage is a mailbox event, independent of user input and attachments.
type AgentMessage struct {
	Author, Recipient string
	Text              string
}

// MailboxInput keeps the opening batch stable across attempts. Only a provider
// response (including a tool call) allows the next batch to be collected.
type MailboxInput struct {
	Recipient string
	// Explicit prompts take precedence over mailbox-shaped text during replay.
	UserQuotes map[string]bool
	Initial    []AgentMessage
	// Pending checks for newer mail without acknowledging the in-flight batch.
	Pending       func(context.Context) bool
	AfterResponse func(context.Context) ([]AgentMessage, error)
}

type mailboxKey struct{}

func WithMailboxInput(ctx context.Context, input MailboxInput) context.Context {
	return context.WithValue(ctx, mailboxKey{}, input)
}

func MailboxFromContext(ctx context.Context) MailboxInput {
	input, _ := ctx.Value(mailboxKey{}).(MailboxInput)
	return input
}

func (m MailboxInput) Next(ctx context.Context) ([]AgentMessage, error) {
	if m.AfterResponse == nil {
		return nil, nil
	}
	return m.AfterResponse(ctx)
}

// Continue delivers the next batch only when there is a request left to send it.
// Loading a batch on the last iteration would let finalization acknowledge unseen mail.
func (m MailboxInput) Continue(ctx context.Context, turn, limit int, appendMail func([]AgentMessage)) (bool, error) {
	if turn+1 >= limit {
		return false, nil
	}
	batch, err := m.Next(ctx)
	if err != nil || len(batch) == 0 {
		return false, err
	}
	appendMail(batch)
	return true, nil
}

// UnreplayedMail avoids re-sending unacknowledged messages from a failed
// request that survived in history, including across a provider switch.
func UnreplayedMail[T any](history []T, batch []AgentMessage, text func(T) string) []AgentMessage {
	if len(batch) == 0 || len(history) == 0 {
		return batch
	}
	// Match the complete serialized envelope, including its unique mailbox ID.
	// Two reports with identical bodies but different IDs must both reach the model.
	pending := make(map[string]bool, len(batch))
	for _, m := range batch {
		pending[m.Text] = true
	}
	for _, row := range history {
		delete(pending, text(row))
		if len(pending) == 0 {
			return nil
		}
	}
	var remaining []AgentMessage
	for _, m := range batch {
		if pending[m.Text] {
			remaining = append(remaining, m)
		}
	}
	return remaining
}
