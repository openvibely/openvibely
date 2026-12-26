package sqlite

import (
	"database/sql"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func NewXAuthRepo(db *sql.DB) *XAuthRepo { return &XAuthRepo{db: db, channels: NewChannelStore(db)} }

func TestXChannelRepositoriesProjectIsolation(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projects := NewProjectRepo(db)
	p1 := &models.Project{Name: "X One"}
	p2 := &models.Project{Name: "X Two"}
	require.NoError(t, projects.Create(ctx, p1))
	require.NoError(t, projects.Create(ctx, p2))
	auth := NewXAuthRepo(db)
	u := &models.XAuthorizedUser{ProjectID: p1.ID, XUserID: "123", Username: "alice"}
	require.NoError(t, auth.Create(ctx, u))
	users, err := auth.ListByProject(ctx, p2.ID)
	require.NoError(t, err)
	require.Empty(t, users)
	require.Error(t, auth.Delete(ctx, p2.ID, u.ID))
	users, err = auth.ListByProject(ctx, p1.ID)
	require.NoError(t, err)
	require.Len(t, users, 1)
	require.Equal(t, u.XUserID, users[0].XUserID)
}

func TestThreadInputRepoPreservesXReplyMetadataAndPromotesContextAtomically(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projects := NewProjectRepo(db)
	p := &models.Project{Name: "X Project"}
	require.NoError(t, projects.Create(ctx, p))
	inputs := NewThreadInputRepo(db)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: p.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "hello", Source: models.TaskOriginX, XAccountID: "bot-account", XConversationID: "conv", XReplyToTweetID: "tweet", XUserID: "123", XUsername: "alice"}
	require.NoError(t, inputs.CreateQueued(ctx, input))
	loaded, err := inputs.GetByID(ctx, input.ID)
	require.NoError(t, err)
	require.Equal(t, "tweet", loaded.XReplyToTweetID)
	require.Equal(t, "bot-account", loaded.XAccountID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	task := &models.Task{ProjectID: p.ID, Title: "queued X", Category: models.CategoryChat, Priority: 2, Status: models.StatusRunning, Prompt: "hello", CreatedVia: models.TaskOriginX}
	exec := &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "hello"}
	require.NoError(t, inputs.ClaimQueuedForChatExecution(ctx, input.ID, task, exec, nil, nil, nil))
	meta, err := NewXTaskContextRepo(db).GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, meta)
	require.Equal(t, "tweet", meta.ReplyToTweetID)
	require.Equal(t, "bot-account", meta.AccountID)
	require.Equal(t, p.ID, meta.ProjectID)
}

func TestXVerifiedSenderBinding(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := t.Context()
	auth := NewXAuthRepo(db)
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('sender','sender'); INSERT INTO org_memberships VALUES('default','sender','member'); INSERT INTO project_members VALUES('default','sender','editor')`)
	require.NoError(t, err)
	sender := models.WithPrincipal(ctx, models.Principal{UserID: "sender"})
	binding := &models.XAuthorizedUser{ProjectID: "default", XUserID: "123", ApplicationUserID: "sender"}
	require.ErrorIs(t, auth.Create(sender, binding), persistence.ErrOrgDenied)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	require.NoError(t, auth.Create(owner, binding))
	require.Equal(t, models.BootstrapUserID, binding.VerifiedBy)
	recovered := NewXAuthRepo(db)
	id, err := recovered.ResolveApplicationUser(ctx, "default", "123")
	require.NoError(t, err)
	require.Equal(t, "sender", id)
	_, err = recovered.ResolveApplicationUser(ctx, "foreign", "123")
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: "default", XUserID: "456"}))
	store := NewChannelStore(db)
	_, err = db.Exec(`UPDATE users SET disabled=1 WHERE id=?`, models.BootstrapUserID)
	require.NoError(t, err)
	require.NoError(t, store.XBindLocalSenders(ctx))
	_, err = recovered.ResolveApplicationUser(ctx, "default", "456")
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	_, err = db.Exec(`UPDATE users SET disabled=0 WHERE id=?`, models.BootstrapUserID)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, store.XBindLocalSenders(ctx))
		id, err = recovered.ResolveApplicationUser(ctx, "default", "456")
		require.NoError(t, err)
		require.Equal(t, models.BootstrapUserID, id)
		id, err = recovered.ResolveApplicationUser(ctx, "default", "123")
		require.NoError(t, err)
		require.Equal(t, "sender", id)
	}

}

func TestXSenderManagementRechecksAndRollsBack(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := t.Context()
	repo := NewXAuthRepo(db)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('manager','manager'); INSERT INTO org_memberships VALUES('default','manager','admin')`)
	require.NoError(t, err)
	actor := models.WithPrincipal(ctx, models.Principal{UserID: "manager", Role: "owner"})
	entry := &models.XAuthorizedUser{ProjectID: "default", XUserID: "42"}
	require.NoError(t, repo.Create(actor, entry))
	_, err = db.Exec(`UPDATE org_memberships SET role='member' WHERE user_id='manager'`)
	require.NoError(t, err)
	require.ErrorIs(t, repo.Delete(actor, "default", entry.ID), persistence.ErrOrgDenied)
	require.ErrorIs(t, repo.Create(actor, &models.XAuthorizedUser{ProjectID: "default", XUserID: "43"}), persistence.ErrOrgDenied)
	require.ErrorIs(t, repo.Delete(owner, "foreign", entry.ID), persistence.ErrNotFound)
	_, err = db.Exec(`CREATE TRIGGER fail_sender_audit BEFORE INSERT ON project_audit_events BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, repo.Delete(owner, "default", entry.ID), "audit unavailable")
	require.ErrorContains(t, repo.Create(owner, &models.XAuthorizedUser{ProjectID: "default", XUserID: "43"}), "audit unavailable")
	entries, err := repo.ListByProject(owner, "default")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, entry.ID, entries[0].ID)
	_, err = db.Exec(`DROP TRIGGER fail_sender_audit`)
	require.NoError(t, err)
	require.NoError(t, repo.Delete(owner, "default", entry.ID))
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM project_audit_events WHERE action='x.sender_removed'`).Scan(&count))
	require.Equal(t, 1, count)
}

func TestXSenderRebindRequiresFreshVerification(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	project := createThreadInputProject(t, ctx, db).ID
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('bob','bob'); INSERT INTO org_memberships VALUES('default','bob','admin')`)
	require.NoError(t, err)
	auth := NewXAuthRepo(db)
	store := NewChannelStore(db)
	old := &models.XAuthorizedUser{ProjectID: project, XUserID: "77", ApplicationUserID: models.BootstrapUserID}
	require.NoError(t, auth.Create(ctx, old))
	const key = "inbound.sender"
	previous := channel.Member{ID: old.XUserID, RunAs: old.ApplicationUserID}
	var origins []channel.Origin
	for _, id := range []string{"11", "22"} {
		c := channel.Connection{ID: id, Scope: "app", Account: id, OwnerID: models.DefaultOrgID, Config: `{}`}
		require.NoError(t, store.XCommit(ctx, project, persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}, false, false))
		o, err := store.Resolve(ctx, project, "x", id)
		require.NoError(t, err)
		require.NoError(t, store.RecordMember(ctx, o, key, previous, false))
		require.NoError(t, store.RecordMember(ctx, o, "outbound.user", channel.Member{ID: old.XUserID}, false))
		origins = append(origins, o)
	}
	require.NoError(t, auth.Delete(ctx, project, old.ID))
	for _, o := range origins {
		_, err := verifiedMember(ctx, db, project, o.ConnectionID, key, previous)
		require.Error(t, err)
		_, err = verifiedMember(ctx, db, project, o.ConnectionID, "outbound.user", channel.Member{ID: old.XUserID})
		require.NoError(t, err)
	}
	replacement := channel.Member{ID: old.XUserID, RunAs: "bob"}
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: project, XUserID: replacement.ID, ApplicationUserID: replacement.RunAs}))
	// A lookup started before removal cannot restore the previous binding.
	require.Error(t, store.RecordMember(ctx, origins[0], key, previous, false))
	require.NoError(t, store.RecordMember(ctx, origins[0], key, replacement, false))
	_, err = verifiedMember(ctx, db, project, origins[0].ConnectionID, key, replacement)
	require.NoError(t, err)
	_, err = verifiedMember(ctx, db, project, origins[1].ConnectionID, key, replacement)
	require.Error(t, err)
}
