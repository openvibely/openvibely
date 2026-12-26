package sqlite

import (
	"context"
	"sync"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestChannelPermissionChanges(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	project := createThreadInputProject(t, context.Background(), db).ID
	s := NewChannelStore(db)
	ids := []string{"a", "b", "c", "d"}
	const key = "inbound.sender"
	for _, id := range ids {
		c := channel.Connection{ID: id, Provider: "x", Account: id, Scope: "app", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
		require.NoError(t, s.Save(ctx, c, 0))
		require.NoError(t, s.Assign(ctx, project, id, true, false, 0))
		o, err := s.Resolve(ctx, project, "x", id)
		require.NoError(t, err)
		for _, native := range []string{"alice", "bob", "jim"} {
			require.NoError(t, s.RecordMember(ctx, o, key, channel.Member{ID: native, RunAs: models.BootstrapUserID}, false))
		}
	}
	get := func() channel.Snapshot {
		v, err := s.Permissions(ctx, project, []channel.Changes{{Provider: "x"}}, false)
		require.NoError(t, err)
		return v[0]
	}
	snap := get()
	edit := func(ids []string, op, mode string, members ...channel.Member) channel.Edit {
		return channel.Edit{IDs: ids, Field: key, Op: op, Mode: mode, Members: members}
	}
	save := func(edits ...channel.Edit) {
		t.Helper()
		v, err := s.Permissions(ctx, project, []channel.Changes{{Provider: "x", Version: snap.Version, Edits: edits}}, true)
		require.NoError(t, err)
		snap = v[0]
		require.Equal(t, snap.Version, get().Version)
	}
	def := []string{""}
	save(edit(def, "mode", "all"), edit(def, "mode", "off"))
	require.Zero(t, snap.Revision)
	require.Empty(t, snap.Changed)
	alice := channel.Member{ID: "alice"}
	jim := channel.Member{ID: "jim"}
	save(edit(def, "mode", "list"), edit(def, "add", "", alice, channel.Member{ID: "bob"}), edit(ids[1:2], "mode", "all"), edit(ids[2:], "add", "", jim), edit(ids[3:], "mode", "off"))
	for i, a := range snap.Accounts {
		v := a.Values[key]
		require.Equal(t, i%2 == 0, v.InheritsMode)
		require.Equal(t, i < 2, v.InheritsList)
		require.Equal(t, models.BootstrapUserID, v.Members[0].RunAs)
	}
	require.Equal(t, 3, snap.Custom)
	before := snap
	save(edit(ids, "add", "", alice), edit(ids, "remove", "", channel.Member{ID: "missing"}))
	require.Empty(t, snap.Changed)
	require.Equal(t, before.Version, snap.Version)
	save(edit(ids, "add", "", jim))
	require.Equal(t, []string{"a", "b"}, snap.Changed)
	for i, a := range snap.Accounts {
		v := a.Values[key]
		require.Equal(t, before.Accounts[i].Values[key].Mode, v.Mode)
		require.Equal(t, i%2 == 0, v.InheritsMode)
		require.Equal(t, 3, v.Count)
	}
	save(edit(def, "mode", "off"), edit(ids[1:2], "reset_list", ""))
	require.Equal(t, "all", snap.Accounts[1].Values[key].Mode)
	require.Equal(t, 2, snap.Accounts[1].Values[key].Count)
	require.Equal(t, "off", snap.Accounts[0].Values[key].Mode)
	save(edit(ids[1:2], "defaults", ""), edit(ids[:1], "replace", "", []channel.Member{}...))
	require.Empty(t, snap.Accounts[0].Values[key].Members)
	require.False(t, snap.Accounts[0].Values[key].InheritsList)
	require.False(t, snap.Accounts[1].Custom)
	// Only B inherits the list. A has an explicit empty list, C and D have custom lists.
	origin, err := s.Resolve(ctx, project, "x", "b")
	require.NoError(t, err)
	local := channel.Member{ID: "local", RunAs: models.BootstrapUserID}
	require.NoError(t, s.RecordMember(ctx, origin, key, local, false))
	snap = get()
	addLocal := edit(def, "add", "", channel.Member{ID: local.ID})
	preview, err := s.Permissions(ctx, project, []channel.Changes{{Provider: "x", Version: snap.Version, Edits: []channel.Edit{addLocal}}}, false)
	require.NoError(t, err)
	require.Contains(t, preview[0].Accounts[1].Values[key].Members, local)
	save(addLocal)
	require.Equal(t, preview[0].Accounts, snap.Accounts)
	require.Empty(t, snap.Accounts[0].Values[key].Members)
	require.NotContains(t, snap.Accounts[2].Values[key].Members, local)
	save(edit(def, "replace", "", local))
	for _, op := range []string{"reset_list", "defaults"} {
		_, err := s.Permissions(ctx, project, []channel.Changes{{Provider: "x", Version: snap.Version, Edits: []channel.Edit{edit(ids[:1], op, "")}}}, true)
		require.ErrorIs(t, err, channel.ErrInvalidPolicy)
		require.Equal(t, snap.Version, get().Version)
	}
	// A batch cannot introduce unverified defaults after the last receiver opts out.
	_, err = s.Permissions(ctx, project, []channel.Changes{{Provider: "x", Version: snap.Version, Edits: []channel.Edit{
		edit(ids[1:2], "replace", "", []channel.Member{}...), edit(def, "add", "", channel.Member{ID: "unknown"}),
	}}}, true)
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	require.Equal(t, snap.Version, get().Version)
	// With no receivers, adding an existing default needs no new verification.
	save(edit(ids[1:2], "replace", "", []channel.Member{}...))
	before = snap
	save(addLocal)
	require.Empty(t, snap.Changed)
	require.Equal(t, before.Version, snap.Version)
	require.Equal(t, []channel.Member{local}, snap.Defaults[key].Members)
	require.Equal(t, before.Accounts, snap.Accounts)
	for _, bad := range []channel.Edit{
		edit(def, "add", "", channel.Member{ID: local.ID, RunAs: "other"}),
		edit(def, "add", "", local, channel.Member{ID: "unknown"}),
		edit(def, "add", "", channel.Member{ID: "unknown"}),
		edit(ids, "add", "", channel.Member{ID: "alice", RunAs: "other"}),
		edit(ids, "add", "", channel.Member{ID: "unknown"}),
		edit(ids, "replace", "", alice), edit(ids, "mode", "allow"), edit([]string{"a", "other"}, "mode", "all"),
	} {
		_, err := s.Permissions(ctx, project, []channel.Changes{{Provider: "x", Version: snap.Version, Edits: []channel.Edit{edit(def, "mode", "all"), bad}}}, true)
		require.Error(t, err)
		require.Equal(t, snap.Version, get().Version)
	}
	// The first provider is already written inside the transaction when the second fails.
	_, err = s.Permissions(ctx, project, []channel.Changes{{Provider: "x", Version: snap.Version, Edits: []channel.Edit{edit(def, "mode", "all")}}, {Provider: "github", Version: "invalid"}}, true)
	require.Error(t, err)
	require.Equal(t, snap.Version, get().Version)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, mode := range []string{"all", "list"} {
		wg.Go(func() {
			_, err := s.Permissions(ctx, project, []channel.Changes{{Provider: "x", Version: snap.Version, Edits: []channel.Edit{edit(def, "mode", mode)}}}, true)
			errs <- err
		})
	}
	wg.Wait()
	a, b := <-errs, <-errs
	if a != nil {
		a, b = b, a
	}
	require.NoError(t, a)
	require.ErrorIs(t, b, channel.ErrConflict)
}

func TestChannelReviewRevocationAndReplay(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	project := createThreadInputProject(t, context.Background(), db).ID
	b := events.NewBroadcaster()
	s := NewStores(db, b).ChannelConnections
	c := channel.Connection{ID: "fixture", Provider: "slack", Account: "account", Scope: "scope", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, s.Save(ctx, c, 0))
	require.NoError(t, s.Assign(ctx, project, c.ID, true, false, 0))
	o, err := s.Resolve(ctx, project, c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	change := channel.Changes{Provider: c.Provider}
	snap, err := s.Permissions(ctx, project, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	for k, v := range map[string]string{"inbound.channel": "all", "inbound.user": "all", "inbound.sender": "all", "actions.ack": "allow", "actions.send": "allow", "actions.dm": "ask", "actions.reply": "allow", "outbound.user": "all", "outbound.channel": "all"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: k, Op: "mode", Mode: v})
	}
	_, err = s.Permissions(ctx, project, []channel.Changes{change}, true)
	require.NoError(t, err)
	a := channel.Action{Origin: o, Operation: "send", Target: "U1", Kind: "user", Body: "message", Media: []string{"fixture:1"}}
	updates, err := b.SubscribeProject(project)
	require.NoError(t, err)
	defer b.Unsubscribe(updates)
	_, err = db.Exec(`CREATE TRIGGER fail_review BEFORE INSERT ON channel_reviews BEGIN SELECT RAISE(ABORT, 'fixture'); END`)
	require.NoError(t, err)
	require.Error(t, s.Authorize(ctx, a))
	require.Empty(t, updates, "rolled-back reviews must not notify subscribers")
	_, err = db.Exec(`DROP TRIGGER fail_review`)
	require.NoError(t, err)
	request := func() string {
		require.ErrorIs(t, s.Authorize(ctx, a), channel.ErrReview)
		var id string
		require.NoError(t, db.QueryRow(`SELECT alert_id FROM channel_reviews ORDER BY rowid DESC LIMIT 1`).Scan(&id))
		select {
		case event := <-updates:
			require.Equal(t, events.AlertCreated, event.Type)
			require.Equal(t, project, event.ProjectID)
			require.Equal(t, id, event.AlertID)
		default:
			t.Fatal("missing channel review alert event")
		}
		require.Empty(t, updates)
		return id
	}
	id := request()
	// Build an already expired fixture without mutating the immutable request.
	_, err = db.Exec(`INSERT INTO alerts(id,project_id,title,body,decision_state) SELECT 'expired',project_id,title,body,'pending' FROM alerts WHERE id=?`, id)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO channel_reviews(alert_id,payload,revision,expires) SELECT 'expired',payload,revision,unixepoch()-1 FROM channel_reviews WHERE alert_id=?`, id)
	require.NoError(t, err)
	_, _, err = s.Review(ctx, project, "expired", "approved")
	require.Error(t, err)
	_, err = db.Exec(`UPDATE channel_reviews SET payload='{}' WHERE alert_id=?`, id)
	require.Error(t, err)
	_, _, err = s.Review(ctx, project, id, "rejected")
	require.NoError(t, err)
	_, _, err = s.Review(ctx, project, id, "approved")
	require.Error(t, err)
	id = request()
	_, err = db.Exec(`UPDATE alerts SET body='changed' WHERE id=?`, id)
	require.NoError(t, err)
	_, _, err = s.Review(ctx, project, id, "approved")
	require.Error(t, err)
	id = request()
	reviewed, _, err := s.Review(ctx, project, id, "approved")
	approved := reviewed.Action
	require.NoError(t, err)
	review := persistence.WithChannelReview(ctx, id)
	altered := approved
	altered.Media = []string{"fixture:2"}
	require.Error(t, s.Authorize(review, altered))
	altered = approved
	altered.Target = "U2"
	require.Error(t, s.Authorize(review, altered))
	_, err = db.Exec(`UPDATE users SET disabled=1 WHERE id=?`, o.Principal)
	require.NoError(t, err)
	require.Error(t, s.Authorize(review, approved))
	_, err = db.Exec(`UPDATE users SET disabled=0 WHERE id=?`, o.Principal)
	require.NoError(t, err)
	require.NoError(t, s.Authorize(review, approved))
	require.Error(t, s.Authorize(review, approved))
	require.NoError(t, s.FinishReview(ctx, id, channel.Result{}))
	require.Error(t, s.Authorize(review, approved))
	for second, expected := range map[channel.PostOutcome]string{channel.PostRejected: "partial", channel.PostUnknown: "unknown"} {
		threadID := request()
		_, _, err := s.Review(ctx, project, threadID, "approved")
		require.NoError(t, err)
		result := channel.Result{MessageID: "901", Thread: []channel.PostOutcome{channel.PostPublished, second, channel.PostSkipped}}
		require.NoError(t, s.FinishReview(ctx, threadID, result))
		var outcome string
		require.NoError(t, db.QueryRow(`SELECT outcome FROM channel_reviews WHERE alert_id=?`, threadID).Scan(&outcome))
		require.Equal(t, expected, outcome)
		_, _, err = s.Review(ctx, project, threadID, "approved")
		require.Error(t, err)
	}
	id = request()
	_, _, err = s.Review(ctx, project, id, "approved")
	require.NoError(t, err)
	require.NoError(t, s.Assign(ctx, project, c.ID, false, false, 1))
	require.Error(t, s.Authorize(persistence.WithChannelReview(ctx, id), a))
	require.NoError(t, s.Assign(ctx, project, c.ID, true, false, 2))
	o, err = s.Resolve(ctx, project, c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	o.Sender = "sender"
	o.TargetKind = "channel"
	o.Conversation = "C1"
	member := channel.Member{ID: o.Sender, RunAs: o.Principal}
	reply := channel.Action{Origin: o, Operation: "reply", Kind: "channel", Target: "C1", Body: "automatic"}
	require.Error(t, s.Authorize(ctx, reply))
	require.NoError(t, s.RecordMember(ctx, o, "inbound.sender", member, false))
	require.NoError(t, s.Authorize(ctx, reply))
	dm := reply
	dm.Origin.Conversation, dm.Target = "D1", "D1"
	require.ErrorIs(t, s.Authorize(ctx, dm), channel.ErrReview)
	dm.Operation = "ack"
	require.ErrorIs(t, s.Authorize(ctx, dm), channel.ErrReview)
	require.NoError(t, s.RecordMember(ctx, o, "inbound.sender", member, true))
	require.Error(t, s.Authorize(ctx, reply))
}

func TestChannelPermissionRunAsChangedAfterPreview(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	project := createThreadInputProject(t, context.Background(), db).ID
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('alice','alice'),('bob','bob'); INSERT INTO org_memberships VALUES('default','alice','admin'),('default','bob','admin')`)
	require.NoError(t, err)
	s := NewChannelStore(db)
	c := channel.Connection{ID: "one", Provider: "x", Account: "42", Scope: "app", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, s.Save(ctx, c, 0))
	require.NoError(t, s.Assign(ctx, project, c.ID, true, false, 0))
	o, err := s.Resolve(ctx, project, c.Provider, c.ID)
	require.NoError(t, err)
	const key = "inbound.sender"
	alice := channel.Member{ID: "123", RunAs: "alice"}
	require.NoError(t, s.RecordMember(ctx, o, key, alice, false))
	read := []channel.Changes{{Provider: c.Provider}}
	base, err := s.Permissions(ctx, project, read, false)
	require.NoError(t, err)
	draft := []channel.Changes{{Provider: c.Provider, Version: base[0].Version, Edits: []channel.Edit{{IDs: []string{c.ID}, Field: key, Op: "add", Members: []channel.Member{{ID: alice.ID}}}}}}
	preview, err := s.Permissions(ctx, project, draft, false)
	require.NoError(t, err)
	require.Equal(t, alice, preview[0].Accounts[0].Values[key].Members[0])
	require.NoError(t, s.RecordMember(ctx, o, key, alice, true))
	bob := channel.Member{ID: alice.ID, RunAs: "bob"}
	require.NoError(t, s.RecordMember(ctx, o, key, bob, false))
	_, err = s.Permissions(ctx, project, draft, true)
	require.ErrorIs(t, err, channel.ErrConflict)
	fresh, err := s.Permissions(ctx, project, read, false)
	require.NoError(t, err)
	require.Zero(t, fresh[0].Revision)
	draft[0].Version = fresh[0].Version
	require.NoError(t, s.RecordMember(ctx, o, key, bob, false)) // Unchanged verification keeps the draft valid.
	saved, err := s.Permissions(ctx, project, draft, true)
	require.NoError(t, err)
	require.Equal(t, bob, saved[0].Accounts[0].Values[key].Members[0])

	// A rebind must not silently replace the user on an inherited list.
	_, err = s.Permissions(ctx, project, []channel.Changes{{Provider: c.Provider, Version: saved[0].Version, Edits: []channel.Edit{
		{IDs: []string{c.ID}, Field: key, Op: "reset_list"},
		{IDs: []string{""}, Field: key, Op: "add", Members: []channel.Member{bob}},
	}}}, true)
	require.NoError(t, err)
	require.NoError(t, s.RecordMember(ctx, o, key, bob, true))
	require.NoError(t, s.RecordMember(ctx, o, key, alice, false))
	fresh, err = s.Permissions(ctx, project, read, false)
	require.NoError(t, err)
	for _, v := range []channel.Effective{fresh[0].Defaults[key], fresh[0].Accounts[0].Values[key]} {
		require.Equal(t, []string{bob.ID}, v.UnverifiedIDs)
		require.Equal(t, []channel.Member{bob}, v.Members)
	}

	// Replace must preview and save the current binding, not the inherited one.
	draft[0].Version = fresh[0].Version
	draft[0].Edits[0].Op = "replace"
	preview, err = s.Permissions(ctx, project, draft, false)
	require.NoError(t, err)
	require.Equal(t, []channel.Member{alice}, preview[0].Accounts[0].Values[key].Members)
	saved, err = s.Permissions(ctx, project, draft, true)
	require.NoError(t, err)
	require.Equal(t, preview[0].Accounts[0].Values[key], saved[0].Accounts[0].Values[key])
}

func TestChannelPermissionMixedOwnership(t *testing.T) {
	db := testutil.NewTestDB(t)
	project := createThreadInputProject(t, context.Background(), db).ID
	s := NewChannelStore(db)
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('alice','alice'),('bob','bob'); INSERT INTO org_memberships VALUES('default','alice','admin'),('default','bob','admin')`)
	require.NoError(t, err)
	actor := func(id string) context.Context {
		return models.WithPrincipal(t.Context(), models.Principal{UserID: id})
	}
	const provider = "github"
	const field = "actions.read"
	read := func(id string) channel.Snapshot {
		t.Helper()
		result, err := s.Permissions(actor(id), project, []channel.Changes{{Provider: provider}}, false)
		require.NoError(t, err)
		snap := result[0]
		require.Equal(t, 1, snap.Total)
		require.Equal(t, id, snap.Accounts[0].ID)
		return snap
	}
	owners := []string{"alice", "bob"}
	for _, id := range owners {
		c := channel.Connection{ID: id, Provider: provider, Scope: "github.com", Account: id, OwnerKind: "user", OwnerID: id, Enabled: true, CredentialRef: "fixture"}
		require.NoError(t, s.Save(actor(id), c, 0))
		require.NoError(t, s.Assign(actor(id), project, id, true, false, 0))
		if id == "alice" {
			require.True(t, read(id).CanEditDefaults)
		}
	}
	for i, id := range owners {
		snap := read(id)
		require.False(t, snap.CanEditDefaults)
		other := owners[1-i]
		edit := channel.Edit{IDs: []string{id}, Field: field, Op: "mode", Mode: "allow"}
		changes := []channel.Changes{{Provider: provider, Version: snap.Version, Edits: []channel.Edit{edit}}}
		for _, ids := range [][]string{{""}, {other}, {id, other}} {
			changes[0].Edits[0].IDs = ids
			for _, save := range []bool{false, true} {
				_, err = s.Permissions(actor(id), project, changes, save)
				require.ErrorIs(t, err, persistence.ErrProjectDenied)
			}
		}
		require.Equal(t, snap.Version, read(id).Version)
		changes[0].Edits[0] = edit
		for _, save := range []bool{false, true} {
			result, err := s.Permissions(actor(id), project, changes, save)
			require.NoError(t, err)
			require.Equal(t, []string{id}, result[0].Changed)
			require.Equal(t, 1, result[0].Filters[field].Modes["allow"])
		}
	}
	for _, id := range owners {
		require.Equal(t, "allow", read(id).Accounts[0].Values[field].Mode)
	}
}
