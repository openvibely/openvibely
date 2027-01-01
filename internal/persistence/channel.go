package persistence

import (
	"context"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
)

type AlertUploads interface {
	SetAlertUploads(string)
	SweepAlertUploads(context.Context) error
}

// ProjectBotConnection keeps the encrypted settings paired with the assigned bot.
type ProjectBotConnection struct {
	channel.Connection
	Sealed []byte `json:"-"`
}

// ProjectMailbox pairs the encrypted mailbox settings with only the effective sender mode.
type ProjectMailbox struct {
	channel.Connection
	Sealed     []byte `json:"-"`
	SenderMode string
}

// ChannelStore is internal. Mutations require the caller to enforce credential
// ownership and organization authority. Never expose Desired to project clients.
type ChannelStore interface {
	channel.Ownership
	ChannelPermissions
	KnownChannelIdentities(context.Context, string, string, []string) (map[channel.IdentityKey]bool, error)
	Save(context.Context, channel.Connection, int64) error
	Desired(context.Context) ([]channel.Connection, error)
	AssignedProjects(context.Context, string, bool) ([]string, error)
	Assignment(context.Context, string, string) (channel.Assignment, error)
	Assign(context.Context, string, string, bool, bool, int64) error
	Bind(context.Context, string, string, string, string) error
	Resolve(context.Context, string, string, string) (channel.Origin, error)
	ResolveWebhook(context.Context, string, string) (channel.Origin, error)
	BotConnection(ctx context.Context, provider, scope, account string) (channel.Connection, error)
	InboundAssignments(context.Context, string, string) ([]channel.Origin, error)
	Inbound(context.Context, string, string, string) (channel.Origin, error)
	Accept(context.Context, channel.Event, func(Tx) (string, error)) (bool, error)
	Checkpoint(context.Context, string) (string, string, error)
	Origin(context.Context, string, string) (channel.Origin, error)
	WorkOrigin(context.Context, string, string) (channel.Origin, error)
	ConversationInfo(context.Context, channel.Origin) (connection, destination string, err error)
	CanAutoReply(context.Context, channel.Origin) bool
	Remember(context.Context, Tx, string, string, channel.Origin) error
	Queue(context.Context, string, channel.Action, time.Time) error
	Due(context.Context) ([]string, error)
	Claim(context.Context, string) (channel.Action, string, error)
	RenewDelivery(context.Context, string, string) error
	RenewDeliveryForDispatch(context.Context, string, string, channel.Origin) error
	Finish(context.Context, string, string, channel.Result, time.Time) error
}

type followupOriginKey struct{}

// WithFollowupOrigin carries the verified caller's destination only during admission.
func WithFollowupOrigin(ctx context.Context, o channel.Origin) context.Context {
	return context.WithValue(ctx, followupOriginKey{}, o)
}

func FollowupOrigin(ctx context.Context) (channel.Origin, bool) {
	o, ok := ctx.Value(followupOriginKey{}).(channel.Origin)
	return o, ok
}

// ReviewedAction keeps automation provenance in the immutable review payload,
// separate from the request sent to the adapter or displayed by Alerts.
type ReviewedAction struct {
	DeliveryID string `json:"-"`
	channel.Action
	Issue *ReviewedIssue `json:",omitempty"`
}

type ReviewedIssue struct {
	Claim          AutomationGitHubIssueDedupClaim
	TaskCreatedVia string
}

// GitHubIssueDispatch tracks a single synchronous CreateIssue attempt. Only
// the review metadata is persisted when the request needs human review.
type GitHubIssueDispatch struct {
	Store                            AutomationStore
	Project, Repository, Fingerprint string
	ReviewedIssue
	Dispatched      bool
	ConfirmedUnsent bool
}

type issueDispatchKey struct{}

func WithIssueDispatch(ctx context.Context, d *GitHubIssueDispatch) context.Context {
	return context.WithValue(ctx, issueDispatchKey{}, d)
}
func IssueDispatch(ctx context.Context) *GitHubIssueDispatch {
	d, _ := ctx.Value(issueDispatchKey{}).(*GitHubIssueDispatch)
	return d
}

type ChannelPermissions interface {
	Permissions(context.Context, string, []channel.Changes, bool) ([]channel.Snapshot, error)
	RecordMember(context.Context, channel.Origin, string, channel.Member, bool) error
	Authorize(context.Context, channel.Action) error
	Review(context.Context, string, string, string) (ReviewedAction, bool, error)
	FinishReview(context.Context, string, channel.Result) error
}
type channelReviewKey struct{}

func WithChannelReview(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, channelReviewKey{}, id)
}
func ChannelReview(ctx context.Context) string {
	id, _ := ctx.Value(channelReviewKey{}).(string)
	return id
}

type publicationKey struct{}

func WithPublication(ctx context.Context, a *models.Alert) context.Context {
	return context.WithValue(ctx, publicationKey{}, a)
}
func ChannelPublication(ctx context.Context) *models.Alert {
	a, _ := ctx.Value(publicationKey{}).(*models.Alert)
	return a
}

type deliveryKey struct{}

func WithDeliveryClaim(ctx context.Context, id, token string) context.Context {
	return context.WithValue(ctx, deliveryKey{}, [2]string{id, token})
}
func DeliveryClaim(ctx context.Context) (string, string) {
	v, _ := ctx.Value(deliveryKey{}).([2]string)
	return v[0], v[1]
}
