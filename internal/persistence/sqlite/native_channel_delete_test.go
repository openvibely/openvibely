package sqlite

import (
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestNativeChannelBulkRevocation(t *testing.T) {
	db := testutil.NewTestDB(t)
	s := NewChannelStore(db)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	p := createThreadInputProject(t, t.Context(), db).ID
	var selected []channel.Connection
	for _, provider := range []string{"slack", "discord", "telegram", "email"} {
		c := channel.Connection{ID: "imported-" + provider, Provider: provider, Account: "fixture", Scope: "service", OwnerID: models.DefaultOrgID, OwnerKind: "organization", Enabled: true, CredentialRef: "channel_bots", Config: `{}`}
		if provider == "email" {
			c.CredentialRef = "channel_mailboxes"
		}
		require.NoError(t, s.SaveNative(ctx, p, c, channel.Assignment{Active: true, Default: true}, []byte("sealed"), false))
		c.Revision = 1
		require.NoError(t, s.Acquire(ctx, c, "lease"))
		selected = append(selected, c)
	}
	c := channel.Connection{ID: "named", OwnerKind: "user", OwnerID: models.BootstrapUserID, Provider: "github", Account: "pat:1", Scope: "github.com", Config: `{"API":"https://api.github.com","Named":1}`, Enabled: true}
	require.NoError(t, s.SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: c, Default: true, Secret: "synthetic"}))
	c.Revision = 1
	require.NoError(t, s.Assign(ctx, p, c.ID, true, true, 0))
	_, err := db.Exec(`UPDATE projects SET repo_url='https://github.com/example/tools' WHERE id=?`, p)
	require.NoError(t, err)
	selected = append(selected, c)
	remove := func(items []channel.Connection) error { return s.RemoveNativeChannels(ctx, p, items, nil, nil, false) }
	require.Error(t, s.RemoveNativeChannels(models.WithPrincipal(t.Context(), models.Principal{UserID: "unrelated", OrgID: models.DefaultOrgID}), p, selected, nil, nil, false))
	require.Error(t, remove(append(selected, channel.Connection{ID: "missing", Revision: 1})))
	cred, err := s.GitHubCredential(ctx, c.ID)
	require.NoError(t, err)
	require.True(t, cred.Default)
	require.Equal(t, "synthetic", cred.Secret)
	for _, x := range selected[:4] {
		require.NoError(t, s.Renew(ctx, x, "lease"))
	}
	require.NoError(t, remove(selected))
	for _, table := range []string{"github_channel_defaults", "github_channel_credentials", "channel_mailboxes"} {
		var count int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM `+table).Scan(&count))
		require.Zero(t, count)
	}
	_, err = s.SelectedGitHub(ctx, p)
	require.ErrorIs(t, err, channel.ErrUnavailable)
	for _, x := range selected {
		require.Error(t, s.Renew(ctx, x, "lease"))
		require.Error(t, s.Assign(ctx, p, x.ID, true, true, 2))
		require.Error(t, s.Save(ctx, x, 2))
		_, err := s.Resolve(ctx, p, x.Provider, x.ID)
		require.Error(t, err)
	}
	_, err = s.ImportBot(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), selected[0], []byte("previous"), "")
	require.NoError(t, err)
	all, err := s.Desired(ctx)
	require.NoError(t, err)
	for _, x := range all {
		require.True(t, x.Legacy)
	}
}

func TestNativeChannelDeleteRevokesQueuedBotWork(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			store := NewChannelStore(db)
			seedLegacyChannelSender(t, db, provider, true)
			c := channelUpgradeBot(provider)
			_, err := store.ImportBot(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), c, []byte("synthetic-sealed"), "")
			require.NoError(t, err)
			o, err := store.Resolve(ctx, "default", provider, c.ID)
			require.NoError(t, err)
			o.Principal, o.Sender, o.TargetKind, o.Conversation = models.BootstrapUserID, "17", "channel", "10"
			switch provider {
			case "slack":
				o.Sender, o.Conversation = "U17", "C10"
			case "telegram":
				o.TargetKind, o.Conversation = "chat", "-10"
			}
			o.AdmissionTarget = o.Conversation

			inputs := NewThreadInputRepo(db)
			agent := createThreadInputLLMConfig(t, ctx, db)
			queue := func(title string) (string, *models.Execution) {
				t.Helper()
				task := &models.Task{ProjectID: o.Project, Title: title, Category: models.CategoryActive, Status: models.StatusCompleted, Prompt: "test"}
				require.NoError(t, NewTaskRepo(db, nil).Create(ctx, task))
				input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: o.Project, TaskID: task.ID, AgentConfigID: agent.ID, Source: provider, Content: "Continue"}
				require.NoError(t, inputs.CreateQueued(persistence.WithFollowupOrigin(ctx, o), input))
				return input.ID, &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, IsFollowup: true}
			}
			first, run := queue("Already claimed")
			pending, next := queue("Still queued")
			require.NoError(t, inputs.ClaimQueuedForTaskExecution(ctx, first, run))
			identities := NewRunIdentityRepo(db)
			require.NoError(t, identities.CheckExecutionGoal(ctx, run.ID, run.TaskID))
			for _, table := range []string{"channel_assignments", "channel_permissions", "thread_inputs"} {
				t.Run(table+" unavailable", func(t *testing.T) {
					// Keep the saved sender readable while the live permission check fails.
					_, err := db.ExecContext(ctx, `CREATE TEMP TABLE `+table+` (id TEXT)`)
					require.NoError(t, err)
					t.Cleanup(func() {
						_, err := db.ExecContext(ctx, `DROP TABLE temp.`+table)
						require.NoError(t, err)
					})
					checkFailure := func(cause error) {
						t.Helper()
						require.Error(t, cause)
						status, message := persistence.AccessErrorOutcome(cause)
						require.Equal(t, models.ExecFailed, status)
						require.Equal(t, "Could not verify execution permissions", message)
					}
					checkFailure(requireInputProvenance(ctx, db, pending))
					if table != "thread_inputs" {
						checkFailure(identities.CheckExecutionGoal(ctx, run.ID, run.TaskID))
						task := &models.Task{ProjectID: o.Project, Title: "Bot task"}
						checkFailure(NewTaskRepo(db, nil).Create(persistence.WithFollowupOrigin(ctx, o), task))
					}
				})
			}
			require.NoError(t, identities.CheckExecutionGoal(ctx, run.ID, run.TaskID))
			require.NoError(t, requireInputProvenance(ctx, db, pending))
			require.NoError(t, store.RemoveNativeChannels(ctx, o.Project, []channel.Connection{c}, nil, nil, false))
			t.Run("execution", func(t *testing.T) {
				require.ErrorIs(t, identities.CheckExecutionGoal(ctx, run.ID, run.TaskID), persistence.ErrProjectDenied)
			})
			t.Run("input", func(t *testing.T) {
				require.ErrorIs(t, inputs.ClaimQueuedForTaskExecution(ctx, pending, next), persistence.ErrProjectDenied)
			})
		})
	}
}

func TestNativeChannelBulkMigratedGitHub(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	p := createThreadInputProject(t, t.Context(), db).ID
	personal := NewGitHubConnectionRepo(db)
	ok, err := personal.SaveOwn(ctx, models.GitHubConnection{PAT: "synthetic", Login: "owner"}, 0)
	require.NoError(t, err)
	require.True(t, ok)
	store := NewChannelStore(db)
	other := channel.Connection{ID: "same-owner", OwnerKind: "user", OwnerID: models.BootstrapUserID, Provider: "github", Account: "pat:other", Scope: "github.com", Config: `{"API":"https://api.github.com","Named":1,"Login":"owner"}`, Enabled: true}
	require.NoError(t, store.SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: other, Secret: "other-synthetic"}))
	migrated := other
	migrated.ID = "migrated"
	migrated.Account = "personal:owner"
	require.NoError(t, store.SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: migrated, Secret: "synthetic"}))
	_, err = db.Exec(`UPDATE github_channel_credentials SET original_pat=1,secret='' WHERE connection_id='migrated'`)
	require.NoError(t, err)
	other.Revision, migrated.Revision = 1, 1
	ok, err = personal.SaveOwn(ctx, models.GitHubConnection{PAT: "rotated", Login: "owner"}, 1)
	require.NoError(t, err)
	require.True(t, ok)
	// Process the unchanged card first to verify that a stale second card rolls back both.
	err = store.RemoveNativeChannels(ctx, p, []channel.Connection{other, migrated}, nil, nil, false)
	require.ErrorIs(t, err, channel.ErrConflict)
	current, err := personal.GetOwn(ctx)
	require.NoError(t, err)
	require.Equal(t, "rotated", current.PAT)
	fresh, err := store.GitHubCredential(ctx, migrated.ID)
	require.NoError(t, err)
	require.Equal(t, migrated.Revision+1, fresh.Connection.Revision)

	ok, err = personal.DeleteOwn(ctx, current.Revision)
	require.NoError(t, err)
	require.True(t, ok)
	require.ErrorIs(t, store.RemoveNativeChannels(ctx, p, []channel.Connection{fresh.Connection}, nil, nil, false), channel.ErrConflict)
	ok, err = personal.SaveOwn(ctx, *current, current.Revision+1)
	require.NoError(t, err)
	require.True(t, ok)
	reconnected, err := store.GitHubCredential(ctx, migrated.ID)
	require.NoError(t, err)
	require.Equal(t, "rotated", reconnected.Secret)
	require.NoError(t, store.RemoveNativeChannels(ctx, p, []channel.Connection{reconnected.Connection}, nil, nil, false))
	old, err := personal.GetOwn(ctx)
	require.NoError(t, err)
	require.Empty(t, old.PAT)
	kept, err := store.GitHubCredential(ctx, other.ID)
	require.NoError(t, err)
	require.Equal(t, "other-synthetic", kept.Secret)
	require.Equal(t, other.Revision, kept.Connection.Revision)
}

func TestNativeChannelDeleteDisconnectedEnterprisePAT(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, t.Context(), db).ID
	personal := NewGitHubConnectionRepo(db)
	ok, err := personal.SaveOwn(ctx, models.GitHubConnection{PAT: "synthetic", APIEndpoint: "https://git.example.org/api/v3"}, 0)
	require.NoError(t, err)
	require.True(t, ok)
	store := NewChannelStore(db)
	c := channel.Connection{ID: "enterprise", OwnerKind: "user", OwnerID: models.BootstrapUserID, Provider: "github", Account: "personal:owner", Scope: "git.example.org", Config: `{"API":"https://git.example.org/api/v3","Named":1}`, Enabled: true}
	require.NoError(t, store.SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: c}))
	_, err = db.Exec(`UPDATE github_channel_credentials SET original_pat=1 WHERE connection_id='enterprise'`)
	require.NoError(t, err)
	// A different server also breaks the endpoint match. Even a freshly
	// loaded card must leave that server's credential untouched.
	ok, err = personal.SaveOwn(ctx, models.GitHubConnection{PAT: "replacement", APIEndpoint: "https://other.example.org/api/v3"}, 1)
	require.NoError(t, err)
	require.True(t, ok)
	mismatch, err := store.GitHubCredential(ctx, c.ID)
	require.NoError(t, err)
	require.ErrorIs(t, store.RemoveNativeChannels(ctx, project, []channel.Connection{mismatch.Connection}, nil, nil, false), channel.ErrConflict)
	kept, err := personal.GetOwn(ctx)
	require.NoError(t, err)
	require.Equal(t, "replacement", kept.PAT)

	// A pre-upgrade disconnect cleared the old server address as well as the token.
	ok, err = personal.DeleteOwn(ctx, 2)
	require.NoError(t, err)
	require.True(t, ok)
	c.Revision = 1
	require.ErrorIs(t, store.RemoveNativeChannels(ctx, project, []channel.Connection{c}, nil, nil, false), channel.ErrConflict)
	current, err := store.GitHubCredential(ctx, c.ID)
	require.NoError(t, err)
	require.Empty(t, current.Secret)
	require.NoError(t, store.RemoveNativeChannels(ctx, project, []channel.Connection{current.Connection}, nil, nil, false))
	remaining, err := personal.GetOwn(ctx)
	require.NoError(t, err)
	require.Empty(t, remaining.PAT)
	require.EqualValues(t, 3, remaining.Revision)
}

func TestNativeChannelBulkMigratedApp(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, t.Context(), db).ID
	settings := NewSettingsRepo(db)
	app := map[string]string{"github_app_id": "42", "github_app_installation_id": "12", "github_app_private_key": "synthetic", "github_app_slug": "team", "github_app_account_login": "team", "github_app_account_type": "Organization", "github_app_connected_at": "2026-01-01"}
	require.NoError(t, settings.SetMany(ctx, app))
	store := NewChannelStore(db)
	c := channel.Connection{ID: "installed", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Provider: "github", Account: "app:12", Scope: "github.com", Config: `{"API":"https://api.github.com","AppID":"42","Installation":"12","Named":1}`, Enabled: true}
	require.NoError(t, store.SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: c, AppSlug: "team"}))
	_, err := db.Exec(`UPDATE github_channel_credentials SET original_app=1 WHERE connection_id='installed'`)
	require.NoError(t, err)
	c.Revision = 1
	remove := func() error {
		return store.RemoveNativeChannels(ctx, project, []channel.Connection{c}, nil, nil, false)
	}
	original, err := store.GitHubCredential(ctx, c.ID)
	require.NoError(t, err)
	original.Secret = "rotated"
	require.NoError(t, store.SaveGitHubCredential(ctx, original))
	require.ErrorIs(t, remove(), channel.ErrConflict)
	rotated, err := store.GitHubCredential(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "rotated", rotated.Secret)
	c.Revision = rotated.Connection.Revision
	require.NoError(t, settings.Set(ctx, "github_app_installation_id", "13"))
	require.ErrorIs(t, remove(), channel.ErrConflict)
	key, err := settings.Get(ctx, "github_app_private_key")
	require.NoError(t, err)
	require.Equal(t, "rotated", key)
	require.NoError(t, settings.Set(ctx, "github_app_installation_id", "12"))
	require.NoError(t, remove())
	for k := range app {
		v, err := settings.Get(ctx, k)
		require.NoError(t, err)
		require.Empty(t, v, k)
	}
	mode, err := settings.Get(ctx, "github_auth_mode")
	require.NoError(t, err)
	require.Equal(t, "app", mode, "deleting the inferred App must not enable fallback to a personal token")
}
