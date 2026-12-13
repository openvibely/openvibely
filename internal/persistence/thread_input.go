package persistence

import (
	"context"
	"errors"
)

var (
	ErrNoActiveTurn      = errors.New("no active turn")
	ErrExpectedTurnEmpty = errors.New("expected turn id is required")
	ErrActiveTurnChanged = errors.New("active turn changed")
	ErrInputNotPending   = errors.New("input is no longer pending")
	ErrTaskModelChanged  = errors.New("task model changed before queued input claim")
)

// LocalSteeringCommit records steering inputs consumed by a running execution
// together with the provider conversation history that now includes them.
type LocalSteeringCommit struct {
	ExecutionID string
	InputIDs    []string
	// ResponsesHistory is the provider's native Responses API input items; each
	// item must be JSON-serializable and is replayed verbatim on resume.
	ResponsesHistory []any
}

// QueueClaimGuard binds a promotion to the state observed before the claim.
// Automatic chat promotion may overlap the tail of the completing execution.
// A manual fallback requires the displayed turn to have ended and still be latest.
type QueueClaimGuard struct {
	FinishingChatID string
	ExpectedTurnID  string
}

type queueClaimKey struct{ inputID string }

func WithQueueClaimGuard(ctx context.Context, inputID string, guard QueueClaimGuard) context.Context {
	return context.WithValue(ctx, queueClaimKey{inputID}, guard)
}

func QueueClaimGuardFor(ctx context.Context, inputID string) (QueueClaimGuard, bool) {
	guard, ok := ctx.Value(queueClaimKey{inputID}).(QueueClaimGuard)
	return guard, ok
}

// ChatBusyError redirects a direct send to the queue. ActiveID is empty
// when earlier messages are waiting between turns.
type ChatBusyError struct{ ActiveID string }

func (*ChatBusyError) Error() string { return "project chat already has running or queued work" }

type chatAdmissionKey struct{}

// WithChatAdmission requires a direct send to check the project queue in
// the execution insert transaction. Queue promotion has its own claim guard.
func WithChatAdmission(ctx context.Context, projectID string) context.Context {
	return context.WithValue(ctx, chatAdmissionKey{}, projectID)
}

func ChatAdmissionProject(ctx context.Context) string {
	id, _ := ctx.Value(chatAdmissionKey{}).(string)
	return id
}
