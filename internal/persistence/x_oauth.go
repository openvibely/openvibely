package persistence

import (
	"context"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/oauthrefresh"
)

const XCleanupRejected = "X rejected subscription removal"

// XSettings contains only the management edits staged for an existing grant.
type XSettings struct {
	Enabled       *bool
	Assignments   []XAssignmentEdit
	AddAuthors    []XAuthor
	RemoveAuthors []string // Existing authorization row IDs, scoped to the source project.
}

type XAuthor struct {
	XUserID, Username, ApplicationUserID string
}

type XAssignmentEdit struct {
	Project         string
	Revision        int64
	Active, Default bool
}

// Only ciphertext crosses the storage boundary. Amounts are micro-USD.
type XGrant struct {
	Settings                                               *XSettings `json:"-"`
	PendingAppCap                                          int64      `json:"-"` // Optional shared limit change committed with reauthorization.
	C                                                      channel.Connection
	App, Token                                             []byte `json:"-"`
	Version, AppCap, Cap, Estimate, Used, AppUsed, LastGap int64
	Problem, Subscription                                  string
}

// XDisconnect pins the authorized assignment and the grant prepared for provider cleanup.
type XDisconnect struct {
	Project, Connection   string
	AssignmentSetRevision string
	Revision, Version     int64
}

// XWrite identifies one outbound attempt.
type XWrite struct {
	ID, Fingerprint, Project, Operation string
	PublicPost                          bool
	Thread                              []channel.PostOutcome // Current progress for a reviewed multi-post write.
}

type XUnconfirmed struct {
	Attempt, Operation, Fingerprint string
	At                              int64
}

type XMention struct {
	Seq, Assignment int64
	ID, Project     string
	Sealed          []byte
}

// XConnectionHealth contains only the grant and rate-limit signals used by account lists.
type XConnectionHealth struct {
	Reconnect bool
	Limited   map[string]bool
}

type XStore interface {
	XProjectStatus(context.Context, string) ([]XGrant, error)
	XHealth(context.Context, []string) (map[string]XConnectionHealth, error)
	XKeyProbe(context.Context) (*XGrant, error)
	XSavePoll(context.Context, channel.Connection, string, string, string) error
	XAdvanceCheckpoint(context.Context, channel.Connection, string, string) error
	XStagePoll(context.Context, channel.Connection, string, string, []XMention) error
	XProjectMention(context.Context, string, string, string, string) (XMention, error)
	XPollMention(context.Context, string, string, string) (XMention, error)
	XStageMention(context.Context, channel.Connection, string, XMention) (bool, error)
	XNextMention(context.Context, string, string) (XMention, error)
	XDiscardMention(context.Context, string, string, int64) error
	XUnconfirmedWrites(context.Context, string, channel.Connection) ([]XUnconfirmed, error)
	XReconcile(context.Context, string, channel.Connection, string, string) error
	ChannelStore
	oauthrefresh.LeaseStore
	XAdmin(context.Context, string, string) (string, error)
	XApp(context.Context, string, string) ([]byte, int64, error)
	XSaveSettings(context.Context, string, XGrant) error
	XSetAppCap(context.Context, string, XGrant, int64) error
	XRotateApp(context.Context, string, XGrant, []byte) error
	XLoad(context.Context, string) (XGrant, error)
	XCommit(context.Context, string, XGrant, bool, bool) error
	XSwitch(context.Context, string, string, int64, string) error
	XAssignmentSetRevision(context.Context, string) (string, error)
	XDisconnect(context.Context, XDisconnect) error
	XRotate(context.Context, XGrant, []byte) error
	XReserve(context.Context, XGrant, int64) error
	XResumeAt(context.Context, XGrant) (int64, error)
	XPendingRemovals(context.Context) ([]channel.Origin, error)
	XSubscription(context.Context, channel.Connection, string) error
	XGap(context.Context, channel.Connection) error
	XLimit(context.Context, string, string, string, int64) error
	XLimits(context.Context, string, string) (map[string]int64, error)
	XProblem(context.Context, XGrant, string) error
	XReserveWrite(context.Context, channel.Connection, XWrite) error
	XFinishWrite(context.Context, string, XWrite, string) error
	XCheck(context.Context, channel.Action) error
	XListening(context.Context, string) (bool, error)
}
