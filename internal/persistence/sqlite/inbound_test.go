package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestChannelInboundLifecycle(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			ctx := models.WithPrincipal(context.Background(), models.Principal{OrgID: models.DefaultOrgID, UserID: models.BootstrapUserID})
			db := testutil.NewTestDB(t)
			s := NewChannelStore(db)
			s.SetEmailAuthOff(true)
			c := channel.Connection{ID: "bot", Scope: provider, Account: "42", Provider: provider, OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, Revision: 1, CredentialRef: "channel_bots"}
			require.NoError(t, s.Save(ctx, c, 0))
			require.NoError(t, s.Assign(ctx, "default", c.ID, true, false, 0))
			lease := "before"
			require.NoError(t, s.Acquire(ctx, c, lease))
			o, err := s.Resolve(ctx, "default", provider, c.ID)
			require.NoError(t, err)
			o.Sender, o.Principal, o.Conversation, o.TargetKind = "71", models.BootstrapUserID, "123", "channel"
			if provider == "telegram" {
				o.Conversation, o.TargetKind = "-123", "chat"
			}
			if provider == "slack" {
				o.Sender, o.Conversation = "U1", "C1"
			}
			o.AdmissionTarget = o.Conversation
			require.NoError(t, s.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: o.Sender, RunAs: o.Principal}, false))
			changes := []channel.Changes{{Provider: provider}}
			snapshots, err := s.Permissions(ctx, o.Project, changes, false)
			require.NoError(t, err)
			changes[0].Version = snapshots[0].Version
			for _, field := range []string{"inbound.sender", "inbound." + o.TargetKind} {
				changes[0].Edits = append(changes[0].Edits, channel.Edit{IDs: []string{""}, Op: "mode", Field: field, Mode: "all"})
			}
			_, err = s.Permissions(ctx, o.Project, changes, true)
			require.NoError(t, err)
			store := func(id string, origins ...channel.Origin) {
				t.Helper()
				_, err := s.StoreInbound(ctx, c.ID, id, lease, origins, []byte("sensitive body"), "")
				require.NoError(t, err)
			}
			list := func() []channel.InboundSummary {
				t.Helper()
				rows, err := s.InboundMessages(ctx, o.Project)
				require.NoError(t, err)
				return rows
			}
			store("denied")
			store("denied", o)
			require.Empty(t, list())
			_, err = db.Exec(`CREATE TRIGGER abort_queue BEFORE INSERT ON channel_inbound_events BEGIN SELECT RAISE(ABORT,'disk full'); END`)
			require.NoError(t, err)
			_, err = s.StoreInbound(ctx, c.ID, "1", lease, []channel.Origin{o}, []byte("input"), "")
			require.Error(t, err)
			var count int
			require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_bot_events WHERE event_id='1'`).Scan(&count))
			require.Zero(t, count)
			_, err = db.Exec(`DROP TRIGGER abort_queue`)
			require.NoError(t, err)
			store("1", o)
			store("1", o)
			store("2", o)
			require.Len(t, list(), 2)
			now := time.Now().Unix() + 1
			claim := func(want string) channel.Event {
				t.Helper()
				e, _, err := s.ClaimInbound(ctx, c.ID, lease, now)
				require.NoError(t, err)
				require.Equal(t, want, e.ID)
				return e
			}
			old := claim("1")
			claim("")
			require.NoError(t, s.Release(ctx, c.ID, lease))
			lease = "restart"
			require.NoError(t, s.Acquire(ctx, c, lease))
			e := claim("1")
			require.NotEqual(t, old.Claim, e.Claim)
			work := func(persistence.Tx) (string, error) { return "task-one", nil }
			old.WorkKind = "task"
			_, err = s.Accept(ctx, old, work)
			require.Error(t, err)
			e.WorkKind = "task"
			_, err = s.Accept(ctx, e, func(persistence.Tx) (string, error) { return "", errors.New("rollback") })
			require.Error(t, err)
			now += 301
			newClaim := claim("1")
			newClaim.WorkKind = "task"
			_, err = s.Accept(ctx, e, work)
			require.Error(t, err)
			accepted, err := s.Accept(ctx, newClaim, work)
			require.NoError(t, err)
			require.True(t, accepted)
			require.NoError(t, s.FailInbound(ctx, newClaim, now, "late", false))
			store("1", o)
			require.Len(t, list(), 1)
			start := list()[0].Received
			for i, delay := range []int64{1, 2, 4, 8, 16, 32, 64, 128, 180, 180} {
				e = claim("2")
				require.NoError(t, s.FailInbound(ctx, e, now, "secret URL", false))
				row := list()[0]
				require.Equal(t, i+1, row.Attempts)
				require.Equal(t, now+delay, row.Due)
				require.Equal(t, "pending", row.Status)
				data, _ := json.Marshal(row)
				require.NotContains(t, string(data), "secret URL")
				require.NotContains(t, string(data), "sensitive body")
				claim("")
				now += delay
			}
			now = start + 86400
			e = claim("2")
			require.NoError(t, s.FailInbound(ctx, e, now, "model selection failed", false))
			row := list()[0]
			require.Equal(t, "failed", row.Status)
			require.True(t, row.Retryable)
			store("3", o)
			e = claim("3")
			_, err = s.InboundMessages(models.WithPrincipal(ctx, models.Principal{UserID: "outsider"}), o.Project)
			require.Error(t, err)
			require.Error(t, s.ChangeInbound(ctx, "another", row.ID, row.Version, "dismiss"))
			require.NoError(t, s.ChangeInbound(ctx, o.Project, row.ID, row.Version, "retry"))
			require.Error(t, s.ChangeInbound(ctx, o.Project, row.ID, row.Version, "dismiss"))
			row = list()[0]
			require.Equal(t, "pending", row.Status)
			// Retrying 2 must wait for the later handoff already in progress.
			claim("")
			now += 300
			retried := claim("2")
			require.Equal(t, "pending", list()[1].Status)
			e.WorkKind = "task"
			_, err = s.Accept(ctx, e, work)
			require.Error(t, err, "expired handoff must be fenced")
			require.NoError(t, s.FailInbound(ctx, retried, now, "model selection failed", false))

			// A competing worker selected 3 before the administrator retried 2.
			// Even though 3's version is unchanged, its claim must lose.
			rows := list()
			candidate := rows[1]
			require.NoError(t, s.ChangeInbound(ctx, o.Project, rows[0].ID, rows[0].Version, "retry"))
			assertBlocked := func() {
				t.Helper()
				lost, _, err := s.claimInboundCandidate(ctx, c.ID, lease, now, candidate.ID, candidate.Version)
				require.NoError(t, err)
				require.Empty(t, lost.Claim)
			}
			assertBlocked()
			retried = claim("2")
			assertBlocked()
			require.NoError(t, s.FailInbound(ctx, retried, now, "model selection failed", false))
			e = claim("3")
			row = list()[0]
			require.NoError(t, s.ChangeInbound(ctx, o.Project, row.ID, row.Version, "retry"))
			claim("")
			require.NoError(t, s.FailInbound(ctx, e, now+86400, "chat handoff failed", false))
			require.Equal(t, "pending", list()[1].Status)
			row = list()[0]
			results := make(chan error, 2)
			for _, action := range []string{"retry", "dismiss"} {
				go func() { results <- s.ChangeInbound(ctx, o.Project, row.ID, row.Version, action) }()
			}
			first, second := <-results, <-results
			require.NotEqual(t, first == nil, second == nil)
			for _, item := range list() {
				require.NoError(t, s.ChangeInbound(ctx, o.Project, item.ID, item.Version, "dismiss"))
			}
			store("2", o)
			store("3", o)
			require.Empty(t, list())
			claim("")

			t.Run("permanent deletion", func(t *testing.T) {
				store("4", o)
				require.NoError(t, s.FailInbound(ctx, claim("4"), now, "attachment deleted", true))
				store("5", o)
				processing := claim("5")
				store("6", o)
				payloads := func() int {
					t.Helper()
					var n int
					require.NoError(t, db.QueryRow(`SELECT count(payload) FROM channel_inbound_events WHERE connection_id=?`, c.ID).Scan(&n))
					return n
				}
				c.Enabled = false
				require.NoError(t, s.Save(ctx, c, c.Revision))
				c.Revision++
				require.Equal(t, 3, payloads(), "pause preserves the queue")
				require.Len(t, list(), 3)
				require.ErrorIs(t, s.RemoveNativeChannels(ctx, o.Project, []channel.Connection{c, {ID: "missing"}}, nil, nil, false), channel.ErrConflict)
				require.Equal(t, 3, payloads(), "a failed batch must roll back cleanup")
				require.NoError(t, s.RemoveNativeChannels(ctx, o.Project, []channel.Connection{c}, nil, nil, false))
				require.NoError(t, s.FailInbound(ctx, processing, now, "provider unavailable", false))
				require.Zero(t, payloads())
				var dismissed int
				require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_inbound_events
					WHERE connection_id=? AND event_id IN ('4','5','6') AND status='dismissed'
					AND NOT retryable AND claim='' AND lease=''`, c.ID).Scan(&dismissed))
				require.Equal(t, 3, dismissed, "retain the event IDs for deduplication")
			})
		})
	}
}

func TestChannelInboundPermissionReadFailure(t *testing.T) {
	ctx := models.WithPrincipal(t.Context(), models.Principal{OrgID: models.DefaultOrgID, UserID: models.BootstrapUserID})
	db := testutil.NewTestDB(t)
	s := NewChannelStore(db)
	c := channel.Connection{ID: "bot", Scope: "T1", Account: "U9", Provider: "slack", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, Revision: 1, CredentialRef: "channel_bots"}
	require.NoError(t, s.Save(ctx, c, 0))
	require.NoError(t, s.Assign(ctx, "default", c.ID, true, false, 0))
	o, err := s.Resolve(ctx, "default", c.Provider, c.ID)
	require.NoError(t, err)
	o.Sender, o.Principal, o.Conversation, o.TargetKind, o.AdmissionTarget = "U1", models.BootstrapUserID, "C1", "channel", "C1"
	member := channel.Member{ID: o.Sender, RunAs: o.Principal}
	require.NoError(t, s.RecordMember(ctx, o, "inbound.sender", member, false))
	changes := []channel.Changes{{Provider: c.Provider}}
	snapshots, err := s.Permissions(ctx, o.Project, changes, false)
	require.NoError(t, err)
	changes[0].Version = snapshots[0].Version
	changes[0].Edits = []channel.Edit{
		{IDs: []string{""}, Field: "inbound.channel", Op: "mode", Mode: "all"},
		{IDs: []string{""}, Field: "inbound.sender", Op: "mode", Mode: "list"},
		{IDs: []string{""}, Field: "inbound.sender", Op: "add", Members: []channel.Member{member}},
	}
	_, err = s.Permissions(ctx, o.Project, changes, true)
	require.NoError(t, err)
	a := channel.Action{Origin: o, Operation: "ingest", Kind: o.TargetKind, Target: o.AdmissionTarget}
	require.NoError(t, s.Authorize(ctx, a))
	require.NoError(t, s.Acquire(ctx, c, "lease"))
	store := func(id string) ([]channel.Origin, error) {
		return s.StoreInbound(ctx, c.ID, id, "lease", []channel.Origin{o}, []byte("body"), "")
	}
	// A failed SELECT is inconclusive. A successful SELECT with no binding is a denial.
	for _, table := range []string{"channel_verified_members", "project_members"} {
		_, err = db.Exec("ALTER TABLE " + table + " RENAME TO unavailable")
		require.NoError(t, err)
		err = s.Authorize(ctx, a)
		require.Error(t, err)
		require.NotErrorIs(t, err, channel.ErrUnavailable)
		_, err = store(table)
		require.Error(t, err, "database failure must not freeze a denial")
		_, err = db.Exec("ALTER TABLE unavailable RENAME TO " + table)
		require.NoError(t, err)
		require.NoError(t, s.Authorize(ctx, a))
		saved, err := store(table)
		require.NoError(t, err)
		require.Equal(t, []channel.Origin{o}, saved)
	}
	require.NoError(t, s.RecordMember(ctx, o, "inbound.sender", member, true))
	require.ErrorIs(t, s.Authorize(ctx, a), channel.ErrUnavailable)
	saved, err := store("revoked")
	require.NoError(t, err)
	require.Empty(t, saved)
	require.NoError(t, s.RecordMember(ctx, o, "inbound.sender", member, false))
	require.NoError(t, s.Authorize(ctx, a))
	saved, err = store("revoked")
	require.NoError(t, err)
	require.Empty(t, saved, "restoring access cannot revive a denied delivery")
}
