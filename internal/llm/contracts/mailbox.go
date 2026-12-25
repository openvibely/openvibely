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
	Initial       []AgentMessage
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
