package sqlite

import (
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestChannelPermissionsXMentions(t *testing.T) {
	db := testutil.NewTestDB(t)
	s := NewChannelStore(db)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	project := createThreadInputProject(t, owner, db).ID
	other := createThreadInputProject(t, owner, db).ID
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('jim','jim'); INSERT INTO org_memberships VALUES('default','jim','member'); INSERT INTO project_members VALUES(?,'jim','editor')`, project)
	require.NoError(t, err)
	const key = "inbound.sender"
	jim := channel.Member{ID: "77", RunAs: "jim"}
	bob := channel.Member{ID: "88", RunAs: models.BootstrapUserID}
	ids := []string{"11", "22", "33", "44", "55"}
	auth := NewXAuthRepo(db)
	for _, m := range []channel.Member{jim, bob} {
		require.NoError(t, auth.Create(owner, &models.XAuthorizedUser{ProjectID: project, XUserID: m.ID, Username: "jimbob", ApplicationUserID: m.RunAs}))
	}
	origins := map[string]channel.Origin{}
	for _, id := range ids {
		c := channel.Connection{ID: id, Account: id, OwnerID: models.DefaultOrgID, Scope: "fixture", Config: `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read"]}`}
		require.NoError(t, s.XCommit(owner, project, persistence.XGrant{C: c, App: []byte("app"), Token: []byte("fixture"), AppCap: 5, Cap: 3, Estimate: 1}, false, false))
		o, err := s.Resolve(owner, project, "x", id)
		require.NoError(t, err)
		origins[id] = o
		for _, m := range []channel.Member{jim, bob} {
			require.NoError(t, s.RecordMember(owner, o, key, m, false))
		}
	}
	read := func() channel.Snapshot {
		t.Helper()
		rows, err := s.Permissions(owner, project, []channel.Changes{{Provider: "x"}}, false)
		require.NoError(t, err)
		return rows[0]
	}
	apply := func(v channel.Snapshot, save bool, edits ...channel.Edit) ([]channel.Snapshot, error) {
		return s.Permissions(owner, project, []channel.Changes{{Provider: "x", Version: v.Version, Edits: edits}}, save)
	}
	save := func(edits ...channel.Edit) channel.Snapshot {
		t.Helper()
		before := read()
		preview, err := apply(before, false, edits...)
		require.NoError(t, err)
		require.Equal(t, before, read())
		saved, err := apply(before, true, edits...)
		require.NoError(t, err)
		require.Equal(t, preview[0].Accounts, saved[0].Accounts)
		require.Equal(t, saved[0].Accounts, read().Accounts)
		return saved[0]
	}
	admit := func(o channel.Origin, m channel.Member, want bool) {
		t.Helper()
		o.Principal, o.Sender, o.TargetKind, o.AdmissionTarget = m.RunAs, m.ID, "account", o.Account
		actor := models.WithPrincipal(t.Context(), models.Principal{UserID: m.RunAs, OrgID: models.DefaultOrgID})
		err := s.XCheck(actor, channel.Action{Origin: o, Operation: "ingest", Kind: "account", Target: o.Account})
		if want {
			require.NoError(t, err, "account %s sender %s", o.Account, m.ID)
		} else {
			require.ErrorIs(t, err, channel.ErrUnavailable, "account %s sender %s", o.Account, m.ID)
		}
	}
	mode := func(id, value string) channel.Edit {
		return channel.Edit{IDs: []string{id}, Field: key, Op: "mode", Mode: value}
	}
	list := func(id string, members ...channel.Member) channel.Edit {
		return channel.Edit{IDs: []string{id}, Field: key, Op: "replace", Members: members}
	}
	// Set local exceptions before changing the provider defaults. Both verified
	// senders have the same display handle but only one numeric ID is listed.
	save(mode("22", "all"), list("33", bob), mode("44", "off"), list("44", bob), list("55", []channel.Member{}...))
	v := save(channel.Edit{IDs: []string{""}, Field: "inbound.account", Op: "mode", Mode: "all"}, mode("", "list"), list("", channel.Member{ID: jim.ID}))
	require.Equal(t, []channel.Member{jim}, v.Defaults[key].Members)
	require.True(t, v.ChangedProvider)
	require.Zero(t, v.ChangedAccounts)
	for i, a := range v.Accounts {
		value := a.Values[key]
		require.Equal(t, []bool{true, false, true, false, true}[i], value.InheritsMode, a.ID)
		require.Equal(t, []bool{true, true, false, false, false}[i], value.InheritsList, a.ID)
		admit(origins[a.ID], jim, i < 2)
		admit(origins[a.ID], bob, i == 1 || i == 2)
	}
	admit(origins["22"], channel.Member{ID: "@jimbob", RunAs: jim.RunAs}, false)
	admit(origins["22"], channel.Member{ID: jim.ID, RunAs: bob.RunAs}, false)
	_, err = apply(v, true, list("11", channel.Member{ID: jim.ID, RunAs: bob.RunAs}))
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	// Bulk edit three selected rows, including a dormant custom list. Other
	// account rows and their independent exceptions must remain unchanged.
	add := channel.Edit{IDs: ids[1:4], Field: key, Op: "add", Members: []channel.Member{{ID: jim.ID}}}
	bulk := save(add)
	require.Equal(t, []string{"33", "44"}, bulk.Changed)
	require.Equal(t, 2, bulk.Filters[key].CustomMode)
	for i, a := range bulk.Accounts {
		if i < 2 || i == 4 {
			require.Equal(t, v.Accounts[i], a)
			continue
		}
		before, after := v.Accounts[i].Values[key], a.Values[key]
		require.Equal(t, before.Mode, after.Mode)
		require.Equal(t, before.InheritsMode, after.InheritsMode)
		require.Equal(t, []channel.Member{bob, jim}, after.Members)
	}
	admit(origins["44"], jim, false)
	require.Empty(t, save(add).Changed)
	_, err = apply(v, true, mode("11", "all"), add)
	require.ErrorIs(t, err, channel.ErrConflict)
	require.Equal(t, bulk.Version, read().Version)
	reset := save(mode("", "off"), channel.Edit{IDs: []string{"44"}, Field: key, Op: "reset_list"})
	require.Equal(t, []channel.Member{bob, jim}, reset.Accounts[2].Values[key].Members)
	require.Equal(t, []channel.Member{jim}, reset.Accounts[3].Values[key].Members)
	require.False(t, reset.Accounts[3].Values[key].InheritsMode)
	admit(origins["33"], jim, false)
	admit(origins["22"], bob, true)
	save(mode("", "list"), channel.Edit{IDs: ids, Field: key, Op: "defaults"})
	for _, id := range ids {
		admit(origins[id], jim, true)
		admit(origins[id], bob, false)
	}
	// The same installation assigned to a second project has no policy or
	// sender binding there. Permissions and verification are project-scoped.
	require.NoError(t, s.Assign(owner, other, "11", true, false, 0))
	sibling, err := s.Resolve(owner, other, "x", "11")
	require.NoError(t, err)
	require.ErrorIs(t, s.RecordMember(owner, sibling, key, jim, false), channel.ErrUnavailable)
	admit(sibling, bob, false)
	admit(origins["11"], jim, true)
	before := read()
	require.NoError(t, s.XSwitch(owner, project, "11", origins["11"].Revision, "disable"))
	admit(origins["11"], jim, false)
	paused := read()
	require.Len(t, paused.Accounts, len(ids)-1)
	require.Equal(t, "22", paused.Accounts[0].ID)
	require.Empty(t, paused.Defaults[key].UnverifiedIDs)
	require.NoError(t, s.XSwitch(owner, project, "11", origins["11"].Revision+1, "disconnect"))
	require.Equal(t, 4, read().Total)
	g, err := s.XLoad(owner, "11")
	require.NoError(t, err)
	g.Token = []byte("new-fixture")
	require.NoError(t, s.XCommit(owner, project, g, false, false))
	fresh, err := s.Resolve(owner, project, "x", "11")
	require.NoError(t, err)
	_, err = apply(before, true, mode("11", "all"))
	require.ErrorIs(t, err, channel.ErrConflict)
	admit(fresh, jim, false)
	require.Equal(t, []string{jim.ID}, read().Accounts[0].Values[key].UnverifiedIDs)
	require.NoError(t, s.RecordMember(owner, fresh, key, jim, false))
	admit(fresh, jim, true)
	_, err = db.Exec(`DELETE FROM project_members WHERE project_id=? AND user_id=?`, project, jim.RunAs)
	require.NoError(t, err)
	admit(fresh, jim, false)
	require.Equal(t, []string{jim.ID}, read().Defaults[key].UnverifiedIDs)
	_, err = apply(read(), true, list("", jim))
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
}

func TestQueuedChatPermissionLookupRetry(t *testing.T) {
	testQueuedPermissionLookupRetry(t, models.ThreadInputScopeChat)
}

func TestQueuedTaskPermissionLookupRetry(t *testing.T) {
	testQueuedPermissionLookupRetry(t, models.ThreadInputScopeTask)
}

func testQueuedPermissionLookupRetry(t *testing.T, scope models.ThreadInputScope) {
	for _, provider := range []string{"email", "x"} {
		t.Run(provider, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
			project := createThreadInputProject(t, ctx, db).ID
			agent := createThreadInputLLMConfig(t, ctx, db)
			store := NewChannelStore(db)
			inputs := NewThreadInputRepo(db)
			c := channel.Connection{ID: "inbox", Provider: provider, OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}
			in := models.ThreadInput{Scope: scope, ProjectID: project, AgentConfigID: agent.ID, Source: provider, Content: "hello"}
			if scope == models.ThreadInputScopeTask {
				task := &models.Task{ProjectID: project, Title: "Follow-ups", Category: models.CategoryActive, Status: models.StatusCompleted, AgentID: &agent.ID}
				require.NoError(t, NewTaskRepo(db, nil).Create(ctx, task))
				in.TaskID = task.ID
			}
			changes := channel.Changes{Provider: provider, Edits: []channel.Edit{{IDs: []string{c.ID}, Field: "inbound.sender", Op: "mode", Mode: "all"}}}
			tables := []string{"channel_permissions", "channel_assignments"}
			if provider == "email" {
				c.Account, c.Scope, c.CredentialRef = "team@example.org", "imap.example.org", "channel_mailboxes"
				require.NoError(t, store.Save(ctx, c, 0))
				require.NoError(t, store.Assign(ctx, project, c.ID, true, false, 0))
				in.EmailFrom = "person@example.org"
				changes.Edits[0].RunAs = models.BootstrapUserID
			} else {
				c.Account, c.Scope, c.Config = "42", "app", `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read"]}`
				require.NoError(t, store.XCommit(ctx, project, persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 50, Cap: 20, Estimate: 1}, false, false))
				in.XAccountID, in.XUserID, in.XConversationID, in.XReplyToTweetID = c.Account, "77", "100", "101"
				require.NoError(t, NewXAuthRepo(db).Create(ctx, &models.XAuthorizedUser{ProjectID: project, XUserID: in.XUserID, ApplicationUserID: models.BootstrapUserID}))
				changes.Edits = append(changes.Edits, channel.Edit{IDs: []string{c.ID}, Field: "inbound.account", Op: "mode", Mode: "all"})
				tables = append(tables, "x_authorized_users", "channel_verified_members")
			}
			o, err := store.Resolve(ctx, project, provider, c.ID)
			require.NoError(t, err)
			o.Principal = models.BootstrapUserID
			if provider == "email" {
				o.EmailVerified, o.Sender, o.TargetKind, o.AdmissionTarget, o.Conversation = true, in.EmailFrom, "email", in.EmailFrom, in.EmailFrom
			} else {
				o.Sender, o.TargetKind, o.AdmissionTarget, o.Conversation, o.Parent = in.XUserID, "account", c.Account, in.XConversationID, in.XReplyToTweetID
				require.NoError(t, store.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: o.Sender, RunAs: o.Principal}, false))
			}
			rows, err := store.Permissions(ctx, project, []channel.Changes{{Provider: provider}}, false)
			require.NoError(t, err)
			changes.Version = rows[0].Version
			_, err = store.Permissions(ctx, project, []channel.Changes{changes}, true)
			require.NoError(t, err)
			require.NoError(t, inputs.CreateQueued(persistence.WithFollowupOrigin(ctx, o), &in))
			claim := func() error {
				if scope == models.ThreadInputScopeTask {
					return inputs.ClaimQueuedForTaskExecution(ctx, in.ID, &models.Execution{TaskID: in.TaskID, AgentConfigID: agent.ID, IsFollowup: true})
				}
				task := &models.Task{ProjectID: project, Category: models.CategoryChat, CreatedVia: provider, Title: "Queued", Status: models.StatusRunning, Priority: 2}
				return inputs.ClaimQueuedForChatExecution(ctx, in.ID, task, &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning}, nil, nil, nil)
			}
			for _, table := range tables {
				_, err := db.ExecContext(ctx, `CREATE TEMP TABLE `+table+` (id TEXT)`)
				require.NoError(t, err)
				cause := claim()
				_, err = db.ExecContext(ctx, `DROP TABLE temp.`+table)
				require.NoError(t, err)
				require.Error(t, cause)
				require.NotErrorIs(t, cause, persistence.ErrProjectDenied)
				queued, err := inputs.GetByID(ctx, in.ID)
				require.NoError(t, err)
				require.Equal(t, models.ThreadInputPending, queued.InputStatus)
			}
			require.NoError(t, claim())

			// A queued message can also be steered into an active turn.
			active, err := inputs.GetByID(ctx, in.ID)
			require.NoError(t, err)
			if scope == models.ThreadInputScopeTask {
				require.NoError(t, NewExecutionRepo(db).MarkRunning(ctx, active.RunExecutionID))
			}
			in.ID, in.InputStatus, in.RunExecutionID = "", models.ThreadInputPending, active.RunExecutionID
			require.NoError(t, inputs.CreateQueued(persistence.WithFollowupOrigin(ctx, o), &in))
			require.NoError(t, requireInputProvenance(ctx, db, in.ID))
			require.NoError(t, store.Assign(ctx, project, c.ID, false, false, 1))
			_, err = inputs.ConvertQueuedToSteering(ctx, in.ID, active.RunExecutionID, active.RunExecutionID)
			require.ErrorIs(t, err, persistence.ErrProjectDenied)
		})
	}
}
