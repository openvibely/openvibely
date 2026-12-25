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
	Initial []AgentMessage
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
