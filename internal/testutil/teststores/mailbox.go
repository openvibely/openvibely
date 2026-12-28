package teststores

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

type mailbox struct {
	channel.Connection
	send func(channel.Action) channel.Result
}

func (m mailbox) Identity() (string, string)                              { return m.Scope, m.Account }
func (m mailbox) Run(ctx context.Context, _ channel.Generation) error     { <-ctx.Done(); return ctx.Err() }
func (m mailbox) Close()                                                  {}
func (m mailbox) Send(_ context.Context, a channel.Action) channel.Result { return m.send(a) }

func AssignMailbox(t *testing.T, db persistence.ChannelStore, project string) string {
	t.Helper()
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	id := persistence.NewID()
	c := channel.Connection{ID: id, Provider: "email", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Scope: "imap.example.org", Account: "sender@example.org", Enabled: true, CredentialRef: "channel_mailboxes"}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, project, id, true, false, 0))
	return id
}

// MailboxManager runs a simulated outbound mailbox using the project's real assignment.
func MailboxManager(t *testing.T, db persistence.ChannelStore, id string, send func(channel.Action) channel.Result) *channel.Manager {
	t.Helper()
	ctx := persistence.WithServerMaintenance(t.Context())
	m := channel.NewManager(1, db)
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	m.Register("email", func(_ context.Context, c channel.Connection) (channel.Runtime, error) { return mailbox{c, send}, nil })
	all, err := db.Desired(ctx)
	require.NoError(t, err)
	require.NoError(t, m.Reload(all))
	require.Eventually(t, func() bool { return m.Status(id, time.Minute).State == "ready" }, time.Second, time.Millisecond)
	return m
}
