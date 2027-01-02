package sqlite

import (
	"context"
	"sync"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestXGrantMigrationBudgetAndReview(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	_, err := db.Exec(`INSERT OR REPLACE INTO app_settings(key,value) VALUES('x_account_id','11'),('x_mentions_since_id','90')`)
	require.NoError(t, err)
	g := persistence.XGrant{C: channel.Connection{ID: "one", Scope: "app", Account: "22", OwnerID: models.DefaultOrgID, Config: `{"AutomationConsent":true,"Scopes":["tweet.write"]}`}, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}
	require.Error(t, s.XCommit(ctx, project, g, false, true))
	g.C.Account = "11"
	require.NoError(t, s.XCommit(ctx, project, g, false, true))
	cursor, _, err := s.Checkpoint(ctx, "one")
	require.NoError(t, err)
	require.Equal(t, "90", cursor)
	g.C.ID = "two"
	g.C.Account = "22"
	require.NoError(t, s.XCommit(ctx, project, g, false, false))
	a, err := s.XLoad(ctx, "one")
	require.NoError(t, err)
	b, err := s.XLoad(ctx, "two")
	require.NoError(t, err)
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() { _ = s.XReserve(ctx, []persistence.XGrant{a, b}[i%2], 1) })
	}
	wg.Wait()
	for _, id := range []string{"one", "two"} {
		g, err = s.XLoad(ctx, id)
		require.NoError(t, err)
		require.EqualValues(t, 5, g.AppUsed)
		require.LessOrEqual(t, g.Used, g.Cap)
		require.Error(t, s.XReserve(ctx, g, 1))
		at, err := s.XResumeAt(ctx, g)
		require.NoError(t, err)
		require.Positive(t, at)
	}
	_, err = db.Exec(`UPDATE x_cost SET at=unixepoch()-86401`)
	require.NoError(t, err)
	require.NoError(t, s.XReserve(ctx, a, 1))
	change := channel.Changes{Provider: "x"}
	snap, err := s.Permissions(ctx, project, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	for field, mode := range map[string]string{"actions.send": "ask", "outbound.account": "all"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: field, Op: "mode", Mode: mode})
	}
	_, err = s.Permissions(ctx, project, []channel.Changes{change}, true)
	require.NoError(t, err)
	o, err := s.Resolve(ctx, project, "x", "one")
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	action := channel.Action{Origin: o, Kind: "account", Target: "me", Operation: "send", Body: "scheduled"}
	require.ErrorIs(t, s.Authorize(ctx, action), channel.ErrReview)
	_, err = db.Exec(`INSERT INTO alerts(id,project_id,title,body,decision_state) SELECT 'expired',project_id,title,body,'pending' FROM alerts WHERE id IN (SELECT alert_id FROM channel_reviews) LIMIT 1`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO channel_reviews(alert_id,payload,revision,expires) SELECT 'expired',payload,revision,unixepoch()-1 FROM channel_reviews LIMIT 1`)
	require.NoError(t, err)
	_, _, err = s.Review(ctx, project, "expired", "approved")
	require.Error(t, err)
}

func TestXWriteAttemptAndContentGuards(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	connect := func(id string) channel.Connection {
		c := channel.Connection{ID: id, Scope: "app", Account: id, OwnerID: models.DefaultOrgID, Config: `{}`}
		require.NoError(t, s.XCommit(ctx, project, persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}, false, false))
		g, err := s.XLoad(ctx, id)
		require.NoError(t, err)
		return g.C
	}
	a, b := connect("11"), connect("22")
	post := persistence.XWrite{ID: "one", Fingerprint: "text"}
	require.NoError(t, s.XReserveWrite(ctx, a, post))
	require.NoError(t, s.XFinishWrite(ctx, a.ID, post, "100"))
	reply := persistence.XWrite{ID: "two", Project: project, Operation: "reply", Fingerprint: "text"}
	require.NoError(t, s.XReserveWrite(ctx, b, reply))
	require.NoError(t, s.XFinishWrite(ctx, b.ID, reply, "101"))
	reply.ID, reply.Fingerprint = "pending", "new"
	require.NoError(t, s.XReserveWrite(ctx, b, reply))
	pending, err := s.XUnconfirmedWrites(ctx, project, b)
	require.NoError(t, err)
	require.Empty(t, pending)
	_, err = db.Exec(`UPDATE x_effects SET at=0`)
	require.NoError(t, err)
	s = NewChannelStore(db)
	require.Error(t, s.XReserveWrite(ctx, a, post))
	post.ID = "three"
	require.NoError(t, s.XReserveWrite(ctx, b, post))
	post.ID = "four"
	post.Fingerprint = "new"
	require.Error(t, s.XReserveWrite(ctx, b, post)) // other actions still guard matching attempts
	post.PublicPost = true
	require.NoError(t, s.XReserveWrite(ctx, b, post)) // an independent post can reuse the text
	require.Error(t, s.XReserveWrite(ctx, b, post))   // the same attempt cannot replay
	require.NoError(t, s.XFinishWrite(ctx, b.ID, post, "103"))
	require.Error(t, s.XFinishWrite(ctx, a.ID, reply, ""))
	pending, err = s.XUnconfirmedWrites(ctx, project, b)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	attempt := pending[0].Attempt
	require.NotEmpty(t, attempt)
	require.Error(t, s.XReconcile(ctx, project, a, attempt, "not_sent"))
	require.Error(t, s.XReconcile(ctx, "wrong-project", b, attempt, "not_sent"))
	require.NoError(t, s.XReconcile(ctx, project, b, attempt, "not_sent"))
	require.NoError(t, s.XReserveWrite(ctx, b, reply))
	_, err = db.Exec(`UPDATE x_effects SET at=0 WHERE key='pending'`)
	require.NoError(t, err)
	require.Error(t, s.XReconcile(ctx, project, b, attempt, "not_sent"))
	pending, err = s.XUnconfirmedWrites(ctx, project, b)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NoError(t, s.XReconcile(ctx, project, b, pending[0].Attempt, "102"))
	reply.ID, reply.Fingerprint = "five", "other text"
	require.NoError(t, s.XReserveWrite(ctx, b, reply))
	require.Error(t, s.XFinishWrite(ctx, b.ID, persistence.XWrite{ID: "pending"}, ""))
}

func TestXRotateSharedApp(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	connect := func(client, id string) persistence.XGrant {
		c := channel.Connection{ID: id, Scope: client, Account: id, OwnerID: models.DefaultOrgID, Config: `{}`}
		require.NoError(t, s.XCommit(ctx, project, persistence.XGrant{C: c, App: []byte("old"), Token: []byte(id), AppCap: 5, Cap: 3, Estimate: 1}, false, false))
		g, e := s.XLoad(ctx, id)
		require.NoError(t, e)
		return g
	}
	a, b, other := connect("app", "11"), connect("app", "22"), connect("other", "33")
	// A rejected shared limit must roll back the new account grant too.
	combined := a
	combined.PendingAppCap = 1
	combined.Estimate = 2
	combined.Token = []byte("replacement")
	require.ErrorIs(t, s.XCommit(ctx, project, combined, false, false), channel.ErrConflict)
	unchanged, err := s.XLoad(ctx, a.C.ID)
	require.NoError(t, err)
	require.Equal(t, a, unchanged)
	require.Error(t, s.XRotateApp(context.Background(), project, a, []byte("denied")))
	require.Error(t, s.XRotateApp(ctx, "wrong", a, []byte("denied")))
	require.NoError(t, s.XReserve(ctx, a, 1))
	require.NoError(t, s.XLimit(ctx, "app", "", "POST /tweets", 2000000000))
	results := make(chan error, 2)
	for _, g := range []persistence.XGrant{a, b} {
		go func() { results <- s.XRotateApp(ctx, project, g, []byte("new-"+g.C.ID)) }()
	}
	e1, e2 := <-results, <-results
	if e2 == nil {
		e1, e2 = e2, e1
	}
	require.NoError(t, e1)
	require.ErrorIs(t, e2, channel.ErrConflict)
	require.ErrorIs(t, s.XProblem(ctx, a, "reauthorize"), channel.ErrConflict)
	first, e := s.XLoad(ctx, a.C.ID)
	require.NoError(t, e)
	second, e := s.XLoad(ctx, b.C.ID)
	require.NoError(t, e)
	require.Equal(t, first.App, second.App)
	require.NotEqual(t, a.App, first.App)
	require.EqualValues(t, 1, second.AppUsed)
	limits, e := s.XLimits(ctx, first.C.Scope, first.C.Account)
	require.NoError(t, e)
	require.EqualValues(t, 2000000000, limits["POST /tweets"])
	require.Error(t, s.XSetAppCap(context.Background(), project, first, 1))
	require.ErrorIs(t, s.XSetAppCap(ctx, project, a, 1), channel.ErrConflict)
	require.NoError(t, s.XSetAppCap(ctx, project, first, 1))
	require.ErrorIs(t, s.XSetAppCap(ctx, project, second, 10), channel.ErrConflict)
	require.ErrorIs(t, s.XRotateApp(ctx, project, second, []byte("stale")), channel.ErrConflict)
	require.Error(t, s.XReserve(ctx, second, 1))
	limited, e := s.XLoad(ctx, b.C.ID)
	require.NoError(t, e)
	second.AppCap = 1
	require.Equal(t, second, limited)
	require.Error(t, s.XReserve(ctx, limited, 1))
	require.NoError(t, s.XSetAppCap(ctx, project, limited, 10))
	raised, e := s.XLoad(ctx, a.C.ID)
	require.NoError(t, e)
	first.AppCap = 10
	require.Equal(t, first, raised)
	require.NoError(t, s.XReserve(ctx, raised, 1))
	untouched, e := s.XLoad(ctx, other.C.ID)
	require.NoError(t, e)
	require.Equal(t, other, untouched)
}

func TestXMentionInboxTransaction(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	c := channel.Connection{ID: "11", Provider: "x", Scope: "app", Account: "11", OwnerID: models.DefaultOrgID, Config: `{"Intake":true,"AutomationConsent":true}`}
	require.NoError(t, s.XCommit(ctx, project, persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}, false, false))
	g, err := s.XLoad(ctx, c.ID)
	require.NoError(t, err)
	require.NoError(t, s.Acquire(ctx, g.C, "live"))
	m := persistence.XMention{ID: "101", Sealed: []byte("sealed")}
	stage := func(lease string, want bool) {
		t.Helper()
		added, err := s.XStageMention(ctx, g.C, lease, m)
		require.NoError(t, err)
		require.Equal(t, want, added)
	}
	// A failed insert must roll back the whole page, including its cursor.
	require.Error(t, s.XStagePoll(ctx, g.C, "live", "x-poll:bad", []persistence.XMention{m, {ID: "102"}}))
	_, saved, err := s.Checkpoint(ctx, c.ID)
	require.NoError(t, err)
	require.Empty(t, saved)
	stage("obsolete", false)
	stage("live", true)
	stage("live", false)
	next := func() persistence.XMention {
		t.Helper()
		v, err := s.XNextMention(ctx, c.ID, "live")
		require.NoError(t, err)
		return v
	}
	row := next()
	require.Equal(t, m.ID, row.ID)
	// Fresh consent fences the old listener but keeps its saved work.
	g.Token = []byte("replacement")
	require.NoError(t, s.XCommit(ctx, project, g, false, false))
	require.Zero(t, next(), "old lease cannot read pending mentions")
	g, err = s.XLoad(ctx, c.ID)
	require.NoError(t, err)
	require.NoError(t, s.Acquire(ctx, g.C, "live"))
	require.Equal(t, row, next())
	o, err := s.Inbound(ctx, c.ID, "99", c.Account)
	require.NoError(t, err)
	o.Sender = "77"
	o.Principal = models.BootstrapUserID
	event := channel.Event{Origin: o, Lease: "live", Kind: "mention", ID: m.ID, Checkpoint: m.ID, Route: c.Account, WorkKind: "task"}
	_, err = s.Accept(ctx, event, func(persistence.Tx) (string, error) { return "", channel.ErrUnavailable })
	require.ErrorIs(t, err, channel.ErrUnavailable)
	require.Equal(t, row, next())
	require.NoError(t, s.XAdvanceCheckpoint(ctx, g.C, "live", "1000"))
	require.NoError(t, s.XAdvanceCheckpoint(ctx, g.C, "live", "999"))
	accepted, err := s.Accept(ctx, event, func(persistence.Tx) (string, error) { return "work", nil })
	require.NoError(t, err)
	require.True(t, accepted)
	require.Zero(t, next())
	cursor, _, err := s.Checkpoint(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "1000", cursor, "late stream delivery must not rewind polling")
	stage("live", false)
	for _, op := range []string{"disable", "intake off", "disconnect"} {
		t.Run(op, func(t *testing.T) {
			m.ID = "102"
			stage("live", true)
			if op == "intake off" {
				g.C.Config = `{"Intake":false}`
				require.NoError(t, s.XCommit(ctx, project, g, false, false))
			} else {
				require.NoError(t, s.XSwitch(ctx, project, c.ID, g.C.Revision, op))
			}
			var count int
			require.NoError(t, db.QueryRow(`SELECT count(*) FROM x_mention_inbox`).Scan(&count))
			require.Zero(t, count)
			g.C.Revision++
			g.C.Config = c.Config
			require.NoError(t, s.XCommit(ctx, project, g, false, false))
			g, err = s.XLoad(ctx, c.ID)
			require.NoError(t, err)
			if op == "disable" {
				require.False(t, g.C.Enabled, "saving a paused account must not restart intake")
				require.Error(t, s.Acquire(ctx, g.C, "live"))
				require.NoError(t, s.XSwitch(ctx, project, c.ID, g.C.Revision, "enable"))
				g, err = s.XLoad(ctx, c.ID)
				require.NoError(t, err)
			}
			require.True(t, g.C.Enabled)
			require.NoError(t, s.Acquire(ctx, g.C, "live"))
		})
	}
}

func TestXTogglePreservesOnlyCurrentInboundVerification(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	c := channel.Connection{ID: "receiver", Scope: "app", Account: "11", OwnerID: models.DefaultOrgID, Config: `{}`}
	require.NoError(t, s.XCommit(ctx, project, persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}, false, false))
	o, err := s.Resolve(ctx, project, "x", c.ID)
	require.NoError(t, err)
	require.NoError(t, s.RecordMember(ctx, o, "inbound.account", channel.Member{ID: c.Account}, false))
	auth := NewXAuthRepo(db)
	for _, id := range []string{"77", "78", "79"} {
		require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: project, XUserID: id, ApplicationUserID: models.BootstrapUserID}))
		require.NoError(t, s.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: id, RunAs: models.BootstrapUserID}, false))
	}
	require.NoError(t, s.XSwitch(ctx, project, c.ID, o.Revision, "disable"))
	_, err = db.Exec(`DELETE FROM x_authorized_users WHERE project_id=? AND x_user_id='78'`, project)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE x_authorized_users SET application_user_id='replacement' WHERE project_id=? AND x_user_id='79'`, project)
	require.NoError(t, err)
	require.NoError(t, s.XSwitch(ctx, project, c.ID, o.Revision+1, "enable"))
	_, err = verifiedMember(ctx, db, project, c.ID, "inbound.account", channel.Member{ID: c.Account})
	require.NoError(t, err)
	verify := func(id string) error {
		_, err := verifiedMember(ctx, db, project, c.ID, "inbound.sender", channel.Member{ID: id, RunAs: models.BootstrapUserID})
		return err
	}
	require.NoError(t, verify("77"))
	require.Error(t, verify("78"))
	require.Error(t, verify("79"))
	// A same-account OAuth reconnect must keep the current binding without
	// reviving a sender whose authorization changed during consent.
	g, err := s.XLoad(ctx, c.ID)
	require.NoError(t, err)
	g.Token = []byte("replacement")
	require.NoError(t, s.XCommit(ctx, project, g, false, false))
	require.NoError(t, verify("77"))
	require.Error(t, verify("78"))
	require.Error(t, verify("79"))
	_, err = verifiedMember(ctx, db, project, c.ID, "inbound.account", channel.Member{ID: c.Account})
	require.NoError(t, err)
	require.NoError(t, s.XSwitch(ctx, project, c.ID, g.C.Revision+1, "disconnect"))
	require.Error(t, verify("77"))
}

func TestXToggleAndReauthorizationPreserveRestrictedOutboundTargets(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	origin := func(id string) channel.Origin {
		o, err := s.Resolve(ctx, project, "x", id)
		require.NoError(t, err)
		o.Principal = models.BootstrapUserID
		return o
	}
	for _, id := range []string{"11", "22"} {
		c := channel.Connection{ID: "receiver-" + id, Scope: "app", Account: id, OwnerID: models.DefaultOrgID, Config: `{"AutomationConsent":true,"Scopes":["tweet.write","dm.read","dm.write","follows.write"],"DMOptIn":["77","78"]}`}
		require.NoError(t, s.XCommit(ctx, project, persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}, false, false))
	}
	o := origin("receiver-11")
	edit := func(edits []channel.Edit) {
		change := channel.Changes{Provider: "x"}
		snap, err := s.Permissions(ctx, project, []channel.Changes{change}, false)
		require.NoError(t, err)
		change.Version, change.Edits = snap[0].Version, edits
		_, err = s.Permissions(ctx, project, []channel.Changes{change}, true)
		require.NoError(t, err)
	}
	ids := []string{o.ConnectionID}
	var edits []channel.Edit
	for _, field := range []string{"actions.send", "actions.dm", "actions.follow"} {
		edits = append(edits, channel.Edit{IDs: ids, Field: field, Op: "mode", Mode: "allow"})
	}
	for field, target := range map[string]string{"outbound.account": "me", "outbound.user": "77", "outbound.public": "77"} {
		m := channel.Member{ID: target}
		require.NoError(t, s.RecordMember(ctx, o, field, m, false))
		edits = append(edits, channel.Edit{IDs: ids, Field: field, Op: "add", Members: []channel.Member{m}})
	}
	removed := channel.Member{ID: "78"}
	require.NoError(t, s.RecordMember(ctx, o, "outbound.user", removed, false))
	edit(append(edits, channel.Edit{IDs: ids, Field: "outbound.user", Op: "add", Members: []channel.Member{removed}}))
	check := func(o channel.Origin, op, kind, target string) error {
		_, err := checkChannelAction(ctx, db, channel.Action{Origin: o, Operation: op, Kind: kind, Target: target, Body: "hello"})
		return err
	}
	require.ErrorIs(t, check(o, "send", "user", "78"), channel.ErrReview)
	targets := NewChannelTargetRepo(db)
	chatUsers := func(want ...string) {
		t.Helper()
		page, err := targets.ListByProjectPage(ctx, project, 10, 0)
		require.NoError(t, err)
		var users []string
		for _, dest := range page {
			if dest.TargetKind == "user" {
				require.Equal(t, o.ConnectionID, dest.ConnectionID)
				users = append(users, dest.TargetID)
			}
		}
		require.Equal(t, want, users)
		summary, err := targets.SummarizeByProject(ctx, project)
		require.NoError(t, err)
		require.Equal(t, len(want), summary.ByPlatform["x"].ByKind["user"])
	}
	chatUsers("77", "78")
	picker, err := targets.ListByProject(ctx, project)
	require.NoError(t, err)
	require.Len(t, picker, 1)
	require.Equal(t, "account", picker[0].TargetKind)
	alert := &models.Alert{ProjectID: project, Metadata: map[string]any{"connection_id": o.ConnectionID, "platform": "x", "target_kind": "user", "target_id": "77", "thread_id": ""}}
	_, err = matchingReplyTarget(ctx, db, alert)
	require.ErrorIs(t, err, errNoReplyTarget)
	edit([]channel.Edit{{IDs: ids, Field: "outbound.user", Op: "remove", Members: []channel.Member{removed}}})
	chatUsers("77")
	edit([]channel.Edit{{IDs: ids, Field: "actions.dm", Op: "mode", Mode: "off"}})
	chatUsers()
	edit([]channel.Edit{{IDs: ids, Field: "actions.dm", Op: "mode", Mode: "ask"}})
	chatUsers("77")
	require.NoError(t, s.XSwitch(ctx, project, o.ConnectionID, o.Revision, "disable"))
	require.NoError(t, s.XSwitch(ctx, project, o.ConnectionID, o.Revision+1, "enable"))
	checkTargets := func(stale channel.Origin) {
		t.Helper()
		live := origin(stale.ConnectionID)
		require.NoError(t, check(live, "send", "account", "me"))
		require.ErrorIs(t, check(live, "send", "user", "77"), channel.ErrReview)
		require.ErrorIs(t, check(live, "follow", "public", "77"), channel.ErrReview)
		require.ErrorIs(t, check(live, "send", "user", "78"), channel.ErrUnavailable)
		require.ErrorIs(t, check(stale, "send", "user", "77"), channel.ErrUnavailable)
	}
	checkTargets(o)
	before := origin(o.ConnectionID)
	g, err := s.XLoad(ctx, o.ConnectionID)
	require.NoError(t, err)
	g.Token = []byte("replacement")
	require.NoError(t, s.XCommit(ctx, project, g, false, false))
	checkTargets(before)

	// New consent still governs the verified identities.
	g, err = s.XLoad(ctx, o.ConnectionID)
	require.NoError(t, err)
	g.C.Config = `{"AutomationConsent":true,"Scopes":["tweet.write"]}`
	require.NoError(t, s.XCommit(ctx, project, g, false, false))
	live := origin(o.ConnectionID)
	require.NoError(t, check(live, "send", "account", "me"))
	require.ErrorIs(t, check(live, "send", "user", "77"), channel.ErrUnavailable)
	require.ErrorIs(t, check(live, "follow", "public", "77"), channel.ErrUnavailable)
	_, err = verifiedMember(ctx, db, project, "receiver-22", "outbound.user", channel.Member{ID: "77"})
	require.Error(t, err)

	// A verified account remains on the permissions list across reauthorization,
	// but only a grant that can post should appear in Chat or Publish to Channel.
	original, err := targets.ListByProject(ctx, project)
	require.NoError(t, err)
	require.Len(t, original, 1)
	require.Equal(t, o.ConnectionID, original[0].ConnectionID)
	for _, tc := range []struct {
		name, config string
		canPost      bool
	}{
		{"read only", `{"AutomationConsent":true,"Scopes":["tweet.read","users.read","offline.access"]}`, false},
		{"no consent", `{"AutomationConsent":false,"Scopes":["tweet.read","tweet.write"]}`, false},
		{"posting restored", `{"AutomationConsent":true,"Scopes":["tweet.read","tweet.write"]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant, err := s.XLoad(ctx, o.ConnectionID)
			require.NoError(t, err)
			grant.C.Config = tc.config
			require.NoError(t, s.XCommit(ctx, project, grant, false, false))
			picker, err := targets.ListByProject(ctx, project)
			require.NoError(t, err)
			chat, err := targets.ListByProjectPage(ctx, project, 10, 0)
			require.NoError(t, err)
			require.Equal(t, picker, chat)
			summary, err := targets.SummarizeByProject(ctx, project)
			require.NoError(t, err)
			require.Equal(t, len(picker), summary.Total)
			if tc.canPost {
				require.Equal(t, original, picker)
			} else {
				require.Empty(t, picker)
			}
		})
	}
}

func TestXThreadProgressSurvivesRestart(t *testing.T) {
	path := poolTestPath(t, "thread.db")
	db, err := database.New(path)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	c := channel.Connection{ID: "one", Scope: "app", Account: "11", OwnerID: models.DefaultOrgID}
	require.NoError(t, s.XCommit(ctx, project, persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}, false, false))
	_, err = db.Exec(`INSERT INTO alerts(id,project_id,title,decision_state) VALUES('thread',?,'Review x thread','approved')`, project)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO channel_reviews(alert_id,payload,revision,expires,outcome) VALUES('thread','{}',1,unixepoch()+3600,'unknown')`)
	require.NoError(t, err)
	ctx = persistence.WithChannelReview(ctx, "thread")
	// Interrupt dispatch without calling FinishReview, then reload from disk.
	restart := func(expected string) {
		t.Helper()
		require.NoError(t, db.Close())
		reopened, err := database.New(path)
		require.NoError(t, err)
		db = reopened
		s = NewChannelStore(db)
		var message string
		require.NoError(t, db.QueryRow(`SELECT message FROM alerts WHERE id='thread'`).Scan(&message))
		require.Equal(t, expected, message)
		_, _, err = s.Review(ctx, project, "thread", "approved")
		require.ErrorIs(t, err, channel.ErrConflict)
	}
	w := persistence.XWrite{ID: "first", Project: project, Operation: "thread", Fingerprint: "a", Thread: []channel.PostOutcome{channel.PostUnknown, channel.PostSkipped, channel.PostSkipped}}
	require.NoError(t, s.XReserveWrite(ctx, c, w))
	w.Thread[0] = channel.PostPublished
	require.NoError(t, s.XFinishWrite(ctx, c.ID, w, "901"))
	restart("X thread — 1 of 3 tweets published\nTweet 1 — Published\nTweet 2 — Not attempted\nTweet 3 — Not attempted")
	w.ID, w.Fingerprint, w.Thread[1] = "second", "b", channel.PostUnknown
	require.NoError(t, s.XReserveWrite(ctx, c, w))
	restart("X thread — 1 of 3 tweets confirmed\nTweet 1 — Published\nTweet 2 — Delivery unknown\nTweet 3 — Not attempted")
	w.ID = "retry"
	require.Error(t, s.XReserveWrite(ctx, c, w))
}

func TestXDisconnectRechecksAssignmentsAtCommit(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	project := createThreadInputProject(t, ctx, db).ID
	other := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	var batch []persistence.XDisconnect
	for _, id := range []string{"11", "22"} {
		c := channel.Connection{ID: id, Scope: "app", Account: id, OwnerID: models.DefaultOrgID, Config: `{}`}
		g := persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}
		require.NoError(t, s.XCommit(ctx, project, g, false, false))
		g, err := s.XLoad(ctx, id)
		require.NoError(t, err)
		snapshot, err := s.XAssignmentSetRevision(ctx, id)
		require.NoError(t, err)
		batch = append(batch, persistence.XDisconnect{Project: project, Connection: id, Revision: g.C.Revision, Version: g.Version, AssignmentSetRevision: snapshot})
	}
	// The second account changes after both grants were prepared for deletion.
	g, err := s.XLoad(ctx, "22")
	require.NoError(t, err)
	g.Settings = &persistence.XSettings{Assignments: []persistence.XAssignmentEdit{{Project: other, Active: true}}}
	require.NoError(t, s.XSaveSettings(ctx, project, g))
	require.ErrorIs(t, s.RemoveNativeChannels(ctx, models.AllProjectsID, nil, nil, nil, false, batch...), channel.ErrConflict)
	require.ErrorIs(t, s.XDisconnect(ctx, batch[1]), channel.ErrConflict)
	for _, d := range batch {
		current, err := s.XLoad(ctx, d.Connection)
		require.NoError(t, err)
		require.Equal(t, d.Revision, current.C.Revision)
		require.Equal(t, d.Version, current.Version)
		require.Equal(t, []byte("token"), current.Token)
	}
	batch[1].AssignmentSetRevision, err = s.XAssignmentSetRevision(ctx, "22")
	require.NoError(t, err)
	require.NoError(t, s.RemoveNativeChannels(ctx, models.AllProjectsID, nil, nil, nil, false, batch...))
}

func TestXProjectDefaultSwitch(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, ctx, db).ID
	other := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	for _, id := range []string{"11", "22"} {
		c := channel.Connection{ID: id, Scope: "app", Account: id, OwnerID: models.DefaultOrgID, Config: `{}`}
		g := persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}
		require.NoError(t, s.XCommit(ctx, project, g, true, false))
	}
	require.NoError(t, s.Assign(ctx, other, "22", true, true, 0))
	assignment := func(p, id string) channel.Assignment {
		t.Helper()
		a, err := s.Assignment(ctx, p, id)
		require.NoError(t, err)
		require.True(t, a.Active)
		return a
	}
	first, second := assignment(project, "11"), assignment(project, "22")
	require.False(t, first.Default)
	require.True(t, second.Default)
	g, err := s.XLoad(ctx, "11")
	require.NoError(t, err)
	g.Settings = &persistence.XSettings{Assignments: []persistence.XAssignmentEdit{{Project: project, Active: true, Default: true, Revision: first.Revision - 1}}}
	require.ErrorIs(t, s.XSaveSettings(ctx, project, g), channel.ErrConflict)
	require.Equal(t, second, assignment(project, "22"))
	g.Settings.Assignments[0].Revision = first.Revision
	require.NoError(t, s.XSaveSettings(ctx, project, g))
	require.True(t, assignment(project, "11").Default)
	previous := assignment(project, "22")
	require.False(t, previous.Default)
	require.Equal(t, second.Revision+1, previous.Revision)
	require.True(t, assignment(other, "22").Default)
}

func TestXPermissionsDisconnectedGrant(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	const field = "inbound.sender"
	sender := channel.Member{ID: "77", RunAs: models.BootstrapUserID}
	require.NoError(t, NewXAuthRepo(db).Create(ctx, &models.XAuthorizedUser{ProjectID: project, XUserID: sender.ID, ApplicationUserID: sender.RunAs}))
	verify := func(id string) {
		t.Helper()
		o, err := s.Resolve(ctx, project, "x", id)
		require.NoError(t, err)
		require.NoError(t, s.RecordMember(ctx, o, field, sender, false))
	}
	for _, id := range []string{"11", "22"} {
		c := channel.Connection{ID: id, Scope: "app", Account: id, OwnerID: models.DefaultOrgID, Config: `{}`}
		require.NoError(t, s.XCommit(ctx, project, persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}, false, false))
		verify(id)
	}
	apply := func(snap channel.Snapshot, save bool, edits ...channel.Edit) ([]channel.Snapshot, error) {
		return s.Permissions(ctx, project, []channel.Changes{{Provider: "x", Version: snap.Version, Edits: edits}}, save)
	}
	read := func() channel.Snapshot {
		t.Helper()
		rows, err := s.Permissions(ctx, project, []channel.Changes{{Provider: "x"}}, false)
		require.NoError(t, err)
		return rows[0]
	}
	add := channel.Edit{IDs: []string{""}, Field: field, Op: "add", Members: []channel.Member{{ID: sender.ID}}}
	preview := func(snap channel.Snapshot) {
		t.Helper()
		rows, err := apply(snap, false, add)
		require.NoError(t, err, "preview with %d accounts", snap.Total)
		require.Equal(t, []channel.Member{sender}, rows[0].Defaults[field].Members)
	}
	preview(read())
	// Save an override on 22 while it still inherits the provider's list.
	mode := channel.Edit{IDs: []string{"22"}, Field: field, Op: "mode", Mode: "list"}
	receiver := channel.Edit{IDs: []string{"22"}, Field: "inbound.account", Op: "mode", Mode: "all"}
	_, err := apply(read(), true, mode, receiver)
	require.NoError(t, err)
	g, err := s.XLoad(ctx, "22")
	require.NoError(t, err)
	require.NoError(t, s.XSwitch(ctx, project, "22", g.C.Revision, "disable"))
	paused := read()
	require.Equal(t, 1, paused.Total)
	require.Equal(t, "11", paused.Accounts[0].ID)
	require.Zero(t, paused.Custom)
	preview(paused)

	require.NoError(t, s.XSwitch(ctx, project, "22", g.C.Revision+1, "disconnect"))
	active := read()
	preview(active)
	require.Equal(t, 1, active.Total)
	require.Equal(t, "11", active.Accounts[0].ID)
	require.Zero(t, active.Custom)
	require.Zero(t, active.Filters[field].CustomMode)
	require.Empty(t, active.Defaults[field].Members)
	bulk := channel.Edit{IDs: []string{"11", "22"}, Field: field, Op: "mode", Mode: "all"}
	for _, save := range []bool{false, true} {
		_, err = apply(paused, save, bulk)
		require.ErrorIs(t, err, channel.ErrConflict)
		_, err = apply(active, save, bulk)
		require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	}
	_, err = apply(active, true, add)
	require.NoError(t, err)
	saved := read()
	require.Equal(t, []channel.Member{sender}, saved.Accounts[0].Values[field].Members)
	require.Empty(t, saved.Defaults[field].UnverifiedIDs)

	// Reconnecting restores the mode override, but not the old verification.
	g, err = s.XLoad(ctx, "22")
	require.NoError(t, err)
	g.Token = []byte("replacement")
	require.NoError(t, s.XCommit(ctx, project, g, false, false))
	reconnected := read()
	require.Equal(t, 2, reconnected.Total)
	account := reconnected.Accounts[1]
	require.Equal(t, "22", account.ID)
	require.True(t, account.Enabled)
	require.Equal(t, "list", account.Values[field].Mode)
	require.True(t, account.Values[field].InheritsList)
	require.Equal(t, []string{sender.ID}, account.Values[field].UnverifiedIDs)
	require.Equal(t, []string{sender.ID}, reconnected.Defaults[field].UnverifiedIDs)
	listening, err := s.XListening(ctx, "22")
	require.NoError(t, err)
	require.False(t, listening)
	replace := add
	replace.Op = "replace"
	for _, save := range []bool{false, true} {
		_, err = apply(reconnected, save, replace)
		require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	}
	verify("22")
	listening, err = s.XListening(ctx, "22")
	require.NoError(t, err)
	require.True(t, listening)
	reverified := read()
	require.Empty(t, reverified.Defaults[field].UnverifiedIDs)
	_, err = apply(reverified, true, replace)
	require.NoError(t, err)

	for _, a := range reverified.Accounts {
		require.NoError(t, s.XSwitch(ctx, project, a.ID, a.Revision, "disconnect"))
	}
	_, err = s.Permissions(ctx, project, []channel.Changes{{Provider: "x"}}, false)
	require.ErrorIs(t, err, channel.ErrUnavailable)
}
