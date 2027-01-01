// Package channel defines native channel contracts. Only trusted provider adapters
// may supply verified accounts and authenticated external events.
package channel

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrUnavailable = errors.New("channel connection unavailable or ambiguous")
var ErrAlreadyReceived = errors.New("channel event already accepted")
var ErrConflict = errors.New("channel revision or ownership changed")
var ErrConfigChanged = errors.New("channel configuration changed before dispatch")
var ErrRefreshPending = errors.New("temporary OAuth refresh failure")
var ErrAuthentication = errors.New("channel authentication failed")
var ErrTerminal = errors.New("channel credentials revoked or configuration invalid")

type Connection struct {
	ID, Provider, Scope, Account, DisplayName string
	BotUsername                               string `json:",omitempty"`
	OwnerKind, OwnerID                        string `json:"-"`
	CredentialRef, Config                     string `json:"-"`
	Enabled, Legacy                           bool
	Revision                                  int64
}

// Assignment is an editable project setting. Revision guards edits, while
// Origin.Assignment tracks the access grant used by ongoing work.
type Assignment struct {
	Active, Default bool
	Revision        int64
}

type Origin struct {
	EmailVerified                                       bool   `json:",omitempty"`
	EmailSubject, EmailReferences, EmailSession         string `json:",omitempty"`
	AdmissionTarget                                     string `json:",omitempty"` // Native route can differ from the reply conversation.
	Project, Provider, ConnectionID, Account, Scope     string
	TargetKind, Sender, Principal, Conversation, Parent string
	Revision, Assignment                                int64
}

// DeliveryProgress belongs to a queue job, outside the immutable reviewed action.
// NextPart counts confirmed chunks. Zero starts a new message.
type DeliveryProgress struct {
	NextPart                        int
	TotalParts                      int    `json:",omitempty"` // Older jobs may not have a total.
	PublicationID, PublicationClaim string `json:",omitempty"`
}

type Action struct {
	Progress DeliveryProgress `json:"-"`
	// DeliveryReview is populated only by the queue, never by an action payload.
	DeliveryReview string `json:"-"`
	// OriginalTaskID is set by the task runtime for an explicit reply. The
	// store checks its saved conversation again at review and dispatch.
	OriginalTaskID string `json:",omitempty"`
	// ExecutionID survives approval and retry so consumed steering can be rechecked.
	ExecutionID string `json:",omitempty"`
	// ReviewedMedia is an in-memory snapshot only. Media carries its immutable digest.
	ReviewedMedia                                  []byte `json:"-"`
	OperationID                                    string `json:",omitempty"`
	DiscordConversation                            string `json:",omitempty"` // Original channel ID when resolved to a DM recipient.
	Origin                                         Origin
	Operation, Kind, Target, Thread, Subject, Body string
	Media                                          []string `json:",omitempty"`
}

// OriginalReply builds the transport action from a verified task origin. The
// caller supplies only the current actor and message, never routing fields.
func (o Origin) OriginalReply(taskID, actor, body string) Action {
	o.Principal = actor
	a := Action{OriginalTaskID: taskID, Origin: o, Operation: "reply", Kind: o.TargetKind, Target: o.Conversation, Thread: o.Parent, Body: body}
	if o.Provider == "email" {
		a.Subject = o.EmailSubject
	}
	// X addresses one-to-one DMs by recipient, without a parent post ID.
	if o.Provider == "x" && o.TargetKind == "user" {
		a.Operation, a.Target, a.Thread = "send", o.Sender, ""
	}
	return a
}

// IsOriginalReply distinguishes an explicit send_message reply from a
// completion response. A task reference alone never authorizes delivery.
func (a Action) IsOriginalReply() bool {
	return a.OriginalTaskID != "" && (a.Operation == "reply" ||
		a.Origin.Provider == "x" && a.Operation == "send" && a.Kind == "user")
}

// For Discord thread replies the conversation is the thread and Parent is
// the message being answered. AdmissionTarget holds the parent channel.
func (a Action) discordThreadReply() bool {
	o := a.Origin
	return o.Provider == "discord" && a.Kind == "channel" && (a.Operation == "reply" || a.Operation == "ack") &&
		o.AdmissionTarget != "" && o.AdmissionTarget != o.Conversation
}

const MediaUploadFailureMessage = "Media upload failed. Post was not sent."

type PostOutcome string

const (
	PostPublished PostOutcome = "Published"
	PostRejected  PostOutcome = "Rejected by X"
	PostUnknown   PostOutcome = "Delivery unknown"
	PostSkipped   PostOutcome = "Not attempted"
)

type Result struct {
	Thread            []PostOutcome `json:",omitempty"`
	OK, SafeToRetry   bool
	PendingReview     bool
	MediaUploadFailed bool   `json:",omitempty"`
	PendingFollow     bool   `json:",omitempty"`
	Blocked           bool   // Confirmed rejection before a provider write.
	RejectedBy        string `json:",omitempty"` // Explicit provider refusal. Separate from retry eligibility.
	Data              []byte // Typed JSON response from a managed request.
	MessageID         string
	RetryAfter        time.Duration // Also used for rate-limit warnings after partial delivery.
	// Count confirmed parts even on an uncertain response. Only a confirmed
	// throttle permits resuming at NextPart.
	NextPart, TotalParts int `json:"-"`
}

// CanRetryDelivery is for the durable queue only. A partially delivered message
// can resume at NextPart, but is never safe to retry from the beginning.
func (r Result) CanRetryDelivery() bool {
	return !r.OK && !r.Blocked && r.MessageID == "" && (r.SafeToRetry || r.NextPart > 0 && r.RetryAfter > 0)
}

func (r Result) Progress() DeliveryProgress {
	return DeliveryProgress{NextPart: r.NextPart, TotalParts: r.TotalParts}
}

// RejectionMessage uses local labels only. Provider errors can contain private details.
func (r Result) RejectionMessage() string {
	var name string
	switch r.RejectedBy {
	case "email":
		return "Email rejected by the mail server."
	case "x":
		name = "X"
	case "slack":
		name = "Slack"
	case "discord":
		name = "Discord"
	case "telegram":
		name = "Telegram"
	default:
		return ""
	}
	if r.NextPart > 0 {
		return fmt.Sprintf("%s delivered. Part %d was rejected by %s. Check the destination before resending.", r.Progress().confirmedCount(), r.NextPart+1, name)
	}
	return "Message rejected by " + name + "."
}

func (p DeliveryProgress) confirmedCount() string {
	confirmed, total := p.NextPart, p.TotalParts
	count := fmt.Sprintf("%d parts", confirmed)
	if total > 0 {
		count = fmt.Sprintf("%d of %d parts", confirmed, total)
	} else if confirmed == 1 {
		count = "1 part"
	}
	return count
}

// Report describes a multipart delivery without implying an uncertain part is safe to resend.
func (p DeliveryProgress) Report(state string, limited bool) string {
	confirmed, total := p.NextPart, p.TotalParts
	if state == "sent" {
		if total == 0 {
			return "All parts delivered."
		}
		return fmt.Sprintf("%d of %d parts delivered.", total, total)
	}
	count := p.confirmedCount()
	switch state {
	case "retry":
		if limited {
			return count + " delivered. Rate limited. Queued to resume automatically."
		}
		return count + " delivered. Queued to resume automatically."
	case "blocked":
		return count + " delivered. Further delivery was blocked. Check the destination before resending."
	case "expired":
		return count + " delivered. Approval expired. Check the destination before resending."
	case "exhausted":
		return count + " delivered. Retry limit reached. Check the destination before resending."
	default:
		if limited {
			return count + " delivered. Rate limited. Could not queue the rest. Check the destination before resending."
		}
		return fmt.Sprintf("%s confirmed. Delivery of part %d is uncertain. Check the destination before resending.", count, confirmed+1)
	}
}

// ThreadReport keeps confirmed progress visible even when a later response is lost.
func (r Result) ThreadReport() (state, message string) {
	published := 0
	uncertain := false
	var lines strings.Builder
	for i, outcome := range r.Thread {
		switch outcome {
		case PostPublished:
			published++
		case PostUnknown:
			uncertain = true
		}
		fmt.Fprintf(&lines, "\nTweet %d — %s", i+1, outcome)
	}
	state = "blocked"
	switch {
	case uncertain:
		state = "unknown"
	case published == len(r.Thread):
		state = "sent"
	case published > 0:
		state = "partial"
	}
	summary := fmt.Sprintf("X thread — %d of %d tweets published", published, len(r.Thread))
	if uncertain {
		summary = fmt.Sprintf("X thread — %d of %d tweets confirmed", published, len(r.Thread))
	}
	return state, summary + lines.String()
}

type Policy func(context.Context, Action) error

type Capability struct {
	Operation  string   `json:"operation"`
	Permission string   `json:"permission"`
	Targets    []string `json:"targets"`
}

func Capabilities(provider string) []Capability {
	var kinds []string
	switch provider {
	case "slack", "discord":
		kinds = []string{"channel", "user"}
	case "telegram":
		kinds = []string{"chat"}
	case "email":
		kinds = []string{"email"}
	case "x":
		out := []Capability{{"ingest", "inbound", []string{"account"}}, {"send", "outbound", []string{"account", "user"}}, {"reply", "responses", []string{"account"}}, {"ack", "system", []string{"account"}}}
		for _, op := range []string{"timeline", "search", "bookmarks", "thread", "media"} {
			out = append(out, Capability{op, op, []string{"account"}})
		}
		for _, op := range []string{"bookmark", "unbookmark", "repost", "quote", "follow", "unfollow"} {
			out = append(out, Capability{op, op, []string{"public"}})
		}
		return out
	case "webhook":
		return []Capability{{"ingest", "endpoint", []string{"endpoint"}}}
	case "github":
		var out []Capability
		for _, op := range []string{"read", "create_issue", "comment", "labels", "close", "publish_pr", "publish_branch", "replace_branch", "forward_feedback"} {
			out = append(out, Capability{op, op, []string{"repository"}})
		}
		return out
	default:
		return nil
	}
	return []Capability{{"ingest", "inbound", kinds}, {"send", "outbound", kinds}, {"reply", "responses", kinds}, {"ack", "system", kinds}}
}
func Supports(provider, op, kind string) bool {
	for _, c := range Capabilities(provider) {
		if c.Operation == op {
			for _, k := range c.Targets {
				if k == kind {
					return true
				}
			}
		}
	}
	return false
}

// Open verifies identity without sending. Run must stop on cancellation and
// heartbeat after a successful poll, including an empty poll. Never retry writes here.
type Runtime interface {
	Identity() (scope, account string)
	Run(context.Context, Generation) error
	Send(context.Context, Action) Result
	Close()
}

// DiscordDestinationResolver returns the recipient of a one-to-one DM, or an
// empty ID for a verified guild channel. Unverified destinations return an error.
type DiscordDestinationResolver interface {
	DiscordDMRecipient(context.Context, string) (string, error)
}

// DiscordThreadResolver looks up a thread using the sending runtime's credentials.
type DiscordThreadResolver interface {
	DiscordThreadParent(context.Context, string) (string, error)
}

type Factory func(context.Context, Connection) (Runtime, error)
type RetryAfter struct{ Delay time.Duration }

func (RetryAfter) Error() string { return "provider throttled" }

type Ownership interface {
	Acquire(context.Context, Connection, string) error
	Renew(context.Context, Connection, string) error
	Release(context.Context, string, string) error
}
type Event struct {
	Claim                                                                string `json:"-"`
	Origin                                                               Origin
	TargetKind, Route, Lease, Kind, ID, Checkpoint, Pagination, WorkKind string
}

func (o Origin) Matches(other Origin) bool {
	return o.ConnectionID == other.ConnectionID && o.Provider == other.Provider && o.Project == other.Project && o.Account == other.Account && o.Scope == other.Scope && o.Revision == other.Revision && o.Assignment == other.Assignment
}

// Only the configuration revision may advance. Keep the original conversation,
// sender and principal, and require the exact same account and project grant.
func (saved Origin) WithCurrentRevision(live Origin) (Origin, bool) {
	if saved.Assignment != 0 && saved.Revision > 0 && saved.Revision < live.Revision {
		saved.Revision = live.Revision
	}
	return saved, saved.Matches(live)
}

type filterKey struct{}

func WithTargetFilter(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, filterKey{}, id)
}
func TargetFilter(ctx context.Context) string { id, _ := ctx.Value(filterKey{}).(string); return id }
func SendDestinations() string {
	var parts []string
	for _, p := range []string{"slack", "discord", "email", "telegram", "x"} {
		for _, c := range Capabilities(p) {
			if c.Operation == "send" {
				parts = append(parts, p+" ("+strings.Join(c.Targets, ", ")+")")
			}
		}
	}
	return strings.Join(parts, ", ")
}

// InboundSummary is the entire administrator projection. Never expose native
// identifiers, message bodies, attachment references or raw provider errors.
type InboundSummary struct {
	ID, Provider, Connection, Project, Status, Reason string
	Attempts                                          int
	Received, Updated, Due, Version                   int64
	Retryable                                         bool
}
