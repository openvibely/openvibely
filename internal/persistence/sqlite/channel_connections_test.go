package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestChannelLeaseAndQueuedOrigin(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	p := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, p.ID)
	require.NoError(t, NewTaskRepo(db, nil).UpdateStatus(ctx, task.ID, models.StatusCompleted))
	agent := createThreadInputLLMConfig(t, ctx, db)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	s := NewChannelStore(db)
	c := channel.Connection{ID: "one", Provider: "x", Scope: "app", Account: "42", OwnerKind: "organization", OwnerID: "default", Enabled: true, Revision: 1, CredentialRef: "fixture-ref", Config: `{"private":"fixture"}`}
	data, err := json.Marshal(c)
	require.NoError(t, err)
	require.NotContains(t, string(data), "fixture")
	require.NoError(t, s.Save(owner, c, 0))
	duplicate := c
	duplicate.ID = "two"
	require.Error(t, s.Save(owner, duplicate, 0))
	duplicate = c
	duplicate.Account = "other"
	require.ErrorIs(t, s.Save(owner, duplicate, 1), channel.ErrConflict)
	require.NoError(t, s.Assign(owner, p.ID, c.ID, true, true, 0))
	require.NoError(t, s.Acquire(ctx, c, "first"))
	require.ErrorIs(t, s.Acquire(ctx, c, "other"), channel.ErrConflict)
	o, err := s.Inbound(ctx, c.ID, "thread", "")
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	o.Sender = "sender"
	o.TargetKind = "account"
	o.Parent = "post"
	e := channel.Event{Origin: o, Kind: "mention", ID: "post", Checkpoint: "123", Pagination: "page2", WorkKind: "input", Lease: "first"}
	inputs := NewThreadInputRepo(db)
	makeInput := func() *models.ThreadInput {
		return &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: p.ID, TaskID: task.ID, AgentConfigID: agent.ID, Content: "queued"}
	}
	failed := errors.New("fixture failure")
	accepted, err := s.Accept(ctx, e, func(tx persistence.Tx) (string, error) { return "", failed })
	require.ErrorIs(t, err, failed)
	require.False(t, accepted)
	cursor, page, err := s.Checkpoint(ctx, c.ID)
	require.NoError(t, err)
	require.Empty(t, cursor)
	require.Empty(t, page)
	input := makeInput()
	accepted, err = s.Accept(ctx, e, func(tx persistence.Tx) (string, error) {
		if err := inputs.CreateQueuedInTx(ctx, tx, input); err != nil {
			return "", err
		}
		if err := s.Remember(ctx, tx, "task", task.ID, o); err != nil {
			return "", err
		}
		return input.ID, nil
	})
	require.NoError(t, err)
	require.True(t, accepted)
	loaded, err := inputs.GetByID(ctx, input.ID)
	require.NoError(t, err)
	require.Equal(t, c.ID, loaded.ConnectionID)
	promoted := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: input.Content, IsFollowup: true}
	require.NoError(t, inputs.ClaimQueuedForTaskExecution(ctx, input.ID, promoted))
	retry := makeInput()
	retry.RetrySourceExecutionID = promoted.ID
	require.NoError(t, inputs.CreateQueued(ctx, retry))
	require.Equal(t, c.ID, retry.ConnectionID)
	schedule := &models.Schedule{TaskID: task.ID, RunAt: time.Now(), RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: false}
	require.NoError(t, NewScheduleRepo(db).Create(ctx, schedule))
	for kind, id := range map[string]string{"task": task.ID, "execution": promoted.ID, "input": retry.ID, "schedule": schedule.ID} {
		got, err := s.Origin(ctx, kind, id)
		require.NoError(t, err)
		require.Equal(t, o, got, kind)
	}
	c.CredentialRef = "rotated"
	require.NoError(t, s.Save(owner, c, 1))
	require.ErrorIs(t, s.Save(owner, c, 1), channel.ErrConflict)
	require.ErrorIs(t, s.Renew(ctx, c, "first"), channel.ErrConflict)
	c.Revision++
	require.NoError(t, s.Acquire(ctx, c, "second"))
	require.ErrorIs(t, s.Release(ctx, c.ID, "first"), channel.ErrConflict)
	s = NewChannelStore(db)
	e.Origin.Revision++
	e.Lease = "second"
	unexpected := func(tx persistence.Tx) (string, error) { t.Fatal("duplicate or stale handoff"); return "", nil }
	accepted, err = s.Accept(ctx, e, unexpected)
	require.NoError(t, err)
	require.False(t, accepted)
	e.ID = "next"
	e.Lease = "first"
	_, err = s.Accept(ctx, e, unexpected)
	require.ErrorIs(t, err, channel.ErrConflict)
	require.NoError(t, s.XAdvanceCheckpoint(ctx, c, "second", "99"))
	cursor, page, err = s.Checkpoint(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "123", cursor)
	require.Equal(t, "page2", page)
	require.NoError(t, s.XAdvanceCheckpoint(ctx, c, "second", "124"))
	cursor, page, err = s.Checkpoint(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "124", cursor)
	require.Empty(t, page)
	a := channel.Action{Origin: e.Origin, Operation: "reply", Kind: "account", Target: "thread"}
	require.NoError(t, s.Queue(ctx, "uncertain", a, time.Now()))
	_, claim, err := s.Claim(ctx, "uncertain")
	require.NoError(t, err)
	require.NoError(t, s.Finish(ctx, "uncertain", claim, channel.Result{SafeToRetry: true, MessageID: "partial"}, time.Now()))
	ids, err := s.Due(ctx)
	require.NoError(t, err)
	require.Empty(t, ids)
	_, _, err = s.Claim(ctx, "uncertain")
	require.ErrorIs(t, err, channel.ErrUnavailable)
}

func TestChannelSenderSelectionIgnoresDisabledAccounts(t *testing.T) {
	db := testutil.NewTestDB(t)
	project := createThreadInputProject(t, t.Context(), db)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	store := NewChannelStore(db)
	add := func(id string, enabled, def bool) {
		t.Helper()
		c := channel.Connection{ID: id, Provider: "x", Account: id, Scope: "app", OwnerKind: "organization", OwnerID: "default", CredentialRef: "fixture", Enabled: true}
		require.NoError(t, store.Save(ctx, c, 0))
		require.NoError(t, store.Assign(ctx, project.ID, id, true, def, 0))
		if !enabled {
			c.Enabled = false
			require.NoError(t, store.Save(ctx, c, 1))
		}
	}
	check := func(requested, want string) {
		t.Helper()
		o, err := store.Resolve(ctx, project.ID, "x", requested)
		if want == "" {
			require.ErrorIs(t, err, channel.ErrUnavailable)
			return
		}
		require.NoError(t, err)
		require.Equal(t, want, o.ConnectionID)
	}
	add("personal", false, true)
	check("", "")
	add("company", true, false)
	// A paused project default still pins the identity of implicit sends.
	check("", "")
	check("company", "company")
	check("personal", "")
	// Clearing the default restores sole-enabled-account selection.
	require.NoError(t, store.Assign(ctx, project.ID, "personal", true, false, 1))
	check("", "company")
	check("personal", "")
	add("marketing", true, false)
	check("", "")
	check("marketing", "marketing")
	require.NoError(t, store.Assign(ctx, project.ID, "company", true, true, 1))
	check("", "company")
	check("personal", "")
	check("marketing", "marketing")
}

func TestChannelQueuedChatPreservesTaskOrigin(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(t.Context())
	project := createThreadInputProject(t, ctx, db)
	agent := createThreadInputLLMConfig(t, ctx, db)
	store := NewChannelStore(db)
	inputs := NewThreadInputRepo(db)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	bot := channel.Connection{ID: "bot", Provider: "discord", Scope: "fixture", Account: "42", OwnerKind: "organization", OwnerID: "default", Enabled: true, Revision: 1, CredentialRef: "fixture"}
	require.NoError(t, store.Save(owner, bot, 0))
	require.NoError(t, store.Assign(owner, project.ID, bot.ID, true, false, 0))
	require.NoError(t, store.Acquire(ctx, bot, "lease"))
	origin, err := store.Inbound(ctx, bot.ID, "room", "")
	require.NoError(t, err)
	origin.Principal, origin.Sender, origin.TargetKind, origin.Parent = models.BootstrapUserID, "sender", "channel", "thread"
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID, Content: "queued", Source: models.TaskOriginDiscord}
	event := channel.Event{Origin: origin, Lease: "lease", Kind: "message", ID: "event", WorkKind: "input"}
	accepted, err := store.Accept(ctx, event, func(tx persistence.Tx) (string, error) {
		err := inputs.CreateQueuedInTx(ctx, tx, input)
		return input.ID, err
	})
	require.NoError(t, err)
	require.True(t, accepted)
	task := &models.Task{ProjectID: project.ID, Title: "Chat", Category: models.CategoryChat, Status: models.StatusRunning, CreatedVia: models.TaskOriginDiscord}
	exec := &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning}
	require.NoError(t, inputs.ClaimQueuedForChatExecution(ctx, input.ID, task, exec, nil, nil, nil))
	for kind, id := range map[string]string{"task": task.ID, "execution": exec.ID} {
		got, err := store.Origin(ctx, kind, id)
		require.NoError(t, err)
		require.Equal(t, origin, got, kind)
	}
	t.Run("connection lookup failure", func(t *testing.T) {
		// Leave the execution origin readable, but make the credential lookup fail.
		_, err := db.ExecContext(ctx, `CREATE TEMP TABLE channel_connections (id TEXT)`)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := db.ExecContext(ctx, `DROP TABLE temp.channel_connections`)
			require.NoError(t, err)
		})
		_, _, err = store.BotExecutionOrigin(ctx, exec.ID)
		require.Error(t, err)
		require.NotErrorIs(t, err, channel.ErrUnavailable)
	})
}

func TestChannelDeliveryClaimOwnership(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	p := createThreadInputProject(t, t.Context(), db)
	s := NewChannelStore(db)
	c := channel.Connection{ID: "bot", Provider: "x", Scope: "app", Account: "42", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, s.Save(ctx, c, 0))
	require.NoError(t, s.Assign(ctx, p.ID, c.ID, true, false, 0))
	o, err := s.Resolve(ctx, p.ID, c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	a := channel.Action{Origin: o, Operation: "send", Kind: "account", Target: "me"}
	t.Run("deleted indefinite approval closes queued delivery", func(t *testing.T) {
		require.NoError(t, s.Queue(ctx, "deleted", a, time.Now()))
		_, err := db.Exec(`UPDATE channel_deliveries SET review_id='deleted-review', due=9223372036854775807 WHERE id='deleted'`)
		require.NoError(t, err)
		due, err := s.Due(ctx)
		require.NoError(t, err)
		require.Contains(t, due, "deleted")
		_, _, err = s.Claim(ctx, "deleted")
		require.ErrorIs(t, err, channel.ErrUnavailable)
		var state string
		require.NoError(t, db.QueryRow(`SELECT state FROM channel_deliveries WHERE id='deleted'`).Scan(&state))
		require.Equal(t, "blocked", state)
	})
	t.Run("expired scheduled approval after restart", func(t *testing.T) {
		require.NoError(t, s.Queue(ctx, "waiting", a, time.Now()))
		_, err := db.Exec(`INSERT INTO alerts(id,project_id,title,decision_state) VALUES('old-review',?,'Review X post','pending')`, p.ID)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO channel_reviews(alert_id,payload,revision,expires) VALUES('old-review','{}',1,unixepoch()-1)`)
		require.NoError(t, err)
		_, err = db.Exec(`UPDATE channel_deliveries SET review_id='old-review' WHERE id='waiting'`)
		require.NoError(t, err)
		_, _, err = NewChannelStore(db).Claim(ctx, "waiting")
		require.ErrorIs(t, err, channel.ErrUnavailable)
		var state, decision string
		require.NoError(t, db.QueryRow(`SELECT d.state,a.decision_state FROM channel_deliveries d JOIN alerts a ON a.id=d.review_id WHERE d.id='waiting'`).Scan(&state, &decision))
		require.Equal(t, "blocked", state)
		require.Equal(t, "dismissed", decision)
	})
	claim := func(id string) string {
		t.Helper()
		require.NoError(t, s.Queue(ctx, id, a, time.Now()))
		_, token, err := s.Claim(ctx, id)
		require.NoError(t, err)
		var remaining int
		require.NoError(t, db.QueryRow(`SELECT expires-unixepoch() FROM channel_deliveries WHERE id=?`, id).Scan(&remaining))
		require.InDelta(t, 60, remaining, 1)
		return token
	}
	audit := NewChannelTargetRepo(db)
	record := func(id string) {
		t.Helper()
		require.NoError(t, audit.RecordSend(ctx, models.ChannelMessageSend{ID: id, ConnectionID: c.ID, ProjectID: p.ID, Platform: "x", TargetKind: "account", TargetID: "me"}))
	}
	old := claim("replaced")
	expired := claim("expired")
	record("expired")
	token := claim("exhausted")
	for attempt := 1; attempt <= 5; attempt++ {
		if attempt > 1 {
			_, token, err = s.Claim(ctx, "exhausted")
			require.NoError(t, err)
		}
		require.NoError(t, s.Finish(ctx, "exhausted", token, channel.Result{SafeToRetry: true}, time.Now()))
		if attempt == 1 {
			record("exhausted")
		}
	}
	require.ErrorIs(t, s.RenewDelivery(ctx, "expired", old), channel.ErrConflict)
	_, err = db.Exec(`UPDATE channel_deliveries SET claim='new' WHERE id='replaced'`)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE channel_deliveries SET expires=unixepoch() WHERE id='expired'`)
	require.NoError(t, err)
	for id, token := range map[string]string{"expired": expired, "replaced": old} {
		require.ErrorIs(t, s.RenewDelivery(ctx, id, token), channel.ErrConflict)
		require.ErrorIs(t, s.RenewDeliveryForDispatch(ctx, id, token, o), channel.ErrConflict)
		require.ErrorIs(t, s.Finish(ctx, id, token, channel.Result{OK: true}, time.Time{}), channel.ErrConflict)
	}
	require.NoError(t, s.RenewDelivery(ctx, "replaced", "new"))
	_, err = db.Exec(`UPDATE users SET disabled=1 WHERE id=?`, o.Principal)
	require.NoError(t, err)
	require.ErrorIs(t, s.RenewDeliveryForDispatch(ctx, "replaced", "new", o), persistence.ErrProjectDenied)
	_, err = db.Exec(`UPDATE users SET disabled=0 WHERE id=?`, o.Principal)
	require.NoError(t, err)
	require.NoError(t, s.RenewDeliveryForDispatch(ctx, "replaced", "new", o))
	require.NoError(t, s.Finish(ctx, "replaced", "new", channel.Result{OK: true}, time.Time{}))
	require.ErrorIs(t, s.Finish(ctx, "replaced", old, channel.Result{}, time.Time{}), channel.ErrConflict)
	// A restarted worker can quarantine the expired attempt, never reclaim it.
	s = NewChannelStore(db)
	ids, err := s.Due(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"expired"}, ids)
	_, _, err = s.Claim(ctx, "expired")
	require.ErrorIs(t, err, channel.ErrUnavailable)
	_, err = db.Exec(`UPDATE channel_deliveries SET expires=unixepoch()+60 WHERE id='expired'`)
	require.NoError(t, err)
	require.ErrorIs(t, s.RenewDelivery(ctx, "expired", expired), channel.ErrConflict)
	sends, err := audit.ListSendsByProject(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, sends, 2)
	for _, send := range sends {
		require.Equal(t, map[string]string{"expired": "unknown", "exhausted": "blocked"}[send.ID], send.DeliveryState)
		require.False(t, send.Success)
		require.NotEmpty(t, send.Error)
		require.NotContains(t, send.Error, "Queued")
	}
	for id, want := range map[string]string{"expired": "unknown", "replaced": "sent"} {
		var state string
		require.NoError(t, db.QueryRow(`SELECT state FROM channel_deliveries WHERE id=?`, id).Scan(&state))
		require.Equal(t, want, state)
	}
}

func TestChannelInventoryScope(t *testing.T) {
	db := testutil.NewTestDB(t)
	store := NewChannelStore(db)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('bob','bob');
 INSERT INTO org_memberships VALUES('second','bob','owner'),('second','local-owner','member');
 INSERT INTO channel_connections(id,org_id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled) VALUES
 ('a','default','x','organization','default','app','a','A','ref-a',1),
 ('b','second','x','organization','second','app','b','B','ref-b',1),
 ('private','second','x','user','bob','app','c','C','ref-c',1);
 INSERT INTO channel_runtime(connection_id,checkpoint) VALUES ('a','1'),('b','2'),('private','3')`)
	require.NoError(t, err)
	check := func(ctx context.Context, want ...string) {
		t.Helper()
		rows, err := store.Desired(ctx)
		require.NoError(t, err)
		var ids []string
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		require.Equal(t, want, ids)
		for id, cursor := range map[string]string{"a": "1", "b": "2", "private": "3"} {
			got, _, err := store.Checkpoint(ctx, id)
			if slices.Contains(want, id) {
				require.NoError(t, err)
				require.Equal(t, cursor, got)
			} else {
				require.ErrorIs(t, err, sql.ErrNoRows)
			}
		}
	}
	ctx := t.Context()
	server := persistence.WithServerMaintenance(ctx)
	check(ctx)
	check(server, "a", "b", "private")
	check(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), "a")
	check(persistence.WithMaintenanceOrg(server, "second"), "b", "private")
	member := models.WithPrincipal(server, models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	check(member, "b")
	check(models.WithPrincipal(ctx, models.Principal{UserID: "bob", OrgID: "second"}), "b", "private")
	_, err = db.Exec(`DELETE FROM org_memberships WHERE org_id='second' AND user_id='local-owner'`)
	require.NoError(t, err)
	check(member)
}

func TestNativeUnassignedPreservesLegacyRouting(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	p := createThreadInputProject(t, ctx, db)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	s := NewChannelStore(db)
	for _, provider := range []string{"email", "github"} {
		t.Run(provider, func(t *testing.T) {
			c := channel.Connection{ID: provider + "-one", Provider: provider, Scope: "example.com", Account: "bot@example.com", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "native:fixture"}
			resolve := func() (channel.Origin, error) {
				if provider == "github" {
					o, _, err := s.ResolveGitHub(ctx, p.ID, c.Scope, "")
					return o, err
				}
				return s.Resolve(ctx, p.ID, provider, "")
			}
			save := func(a channel.Assignment) error { return s.SaveNative(ctx, p.ID, c, a, []byte("fixture"), false) }
			for range 2 {
				require.NoError(t, save(channel.Assignment{}))
				c.Revision++
				o, err := resolve()
				require.NoError(t, err)
				require.Empty(t, o.ConnectionID)
			}
			require.NoError(t, save(channel.Assignment{Active: true}))
			c.Revision++
			o, err := resolve()
			require.NoError(t, err)
			require.Equal(t, c.ID, o.ConnectionID)
			require.ErrorIs(t, save(channel.Assignment{}), channel.ErrConflict)
			require.NoError(t, save(channel.Assignment{Revision: 1}))
			_, err = resolve()
			require.ErrorIs(t, err, channel.ErrUnavailable)
		})
	}
}

func TestNativeGitHubPersonalReplacesAppDefault(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(t.Context())
	p := createThreadInputProject(t, ctx, db)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	s := NewChannelStore(db)
	app := channel.Connection{ID: "app", Provider: "github", Scope: "github.com", Account: "installation", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "native:app"}
	personal := channel.Connection{ID: "personal", Provider: "github", Scope: "github.com", Account: "alice", OwnerKind: "user", OwnerID: models.BootstrapUserID, Enabled: true, CredentialRef: "native:pat"}
	require.NoError(t, s.SaveNative(ctx, p.ID, app, channel.Assignment{Active: true, Default: true}, nil, false))
	require.NoError(t, s.SaveNative(ctx, p.ID, personal, channel.Assignment{Active: true}, nil, false))
	personal.Revision = 1
	change := channel.Assignment{Active: true, Default: true, Revision: 2}
	require.ErrorIs(t, s.SaveNative(ctx, p.ID, personal, change, nil, false), channel.ErrConflict)
	previous, _, err := s.ResolveGitHub(ctx, p.ID, app.Scope, "")
	require.NoError(t, err)
	require.Equal(t, app.ID, previous.ConnectionID)
	change.Revision = 1
	require.NoError(t, s.SaveNative(ctx, p.ID, personal, change, nil, false))
	selected, _, err := s.ResolveGitHub(ctx, p.ID, app.Scope, "")
	require.NoError(t, err)
	require.Equal(t, personal.ID, selected.ConnectionID)
	explicit, _, err := s.ResolveGitHub(ctx, p.ID, app.Scope, app.ID)
	require.NoError(t, err)
	require.Equal(t, previous, explicit)
	other := models.WithPrincipal(ctx, models.Principal{UserID: "other", OrgID: models.DefaultOrgID})
	_, _, err = s.ResolveGitHub(other, p.ID, app.Scope, personal.ID)
	require.ErrorIs(t, err, channel.ErrUnavailable)
}
