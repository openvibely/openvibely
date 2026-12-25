package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestSettingsRepoCompareAndSetRequiresExpectedValueAndGuards(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewSettingsRepo(db)
	require.NoError(t, repo.SetMany(ctx, map[string]string{"cursor": "10", "account": "one"}))

	updated, err := repo.CompareAndSet(ctx, "cursor", "10", "20", map[string]string{"account": "one"})
	require.NoError(t, err)
	require.True(t, updated)
	updated, err = repo.CompareAndSet(ctx, "cursor", "10", "30", map[string]string{"account": "one"})
	require.NoError(t, err)
	require.False(t, updated)
	updated, err = repo.CompareAndSet(ctx, "cursor", "20", "30", map[string]string{"account": "two"})
	require.NoError(t, err)
	require.False(t, updated)
	cursor, err := repo.Get(ctx, "cursor")
	require.NoError(t, err)
	require.Equal(t, "20", cursor)
}

func TestSettingsRepoSetManyRollsBackWholeSnapshot(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewSettingsRepo(db)
	require.NoError(t, repo.Set(ctx, "first", "old-first"))
	require.NoError(t, repo.Set(ctx, "fail", "old-fail"))
	_, err := db.ExecContext(ctx, `CREATE TRIGGER reject_failed_setting BEFORE UPDATE ON app_settings
		WHEN NEW.key = 'fail' BEGIN SELECT RAISE(ABORT, 'forced settings failure'); END`)
	require.NoError(t, err)

	err = repo.SetMany(ctx, map[string]string{"first": "new-first", "fail": "new-fail"})
	require.Error(t, err)
	values, err := repo.GetMany(ctx, []string{"first", "fail"})
	require.NoError(t, err)
	require.Equal(t, "old-first", values["first"])
	require.Equal(t, "old-fail", values["fail"])
}

func TestSettingsRepoRemoveChannelsBulkRollsBackWebhookAndSettings(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	settingsRepo := NewSettingsRepo(db)
	webhookRepo := NewWebhookRepo(db)
	webhook := &models.WebhookEndpoint{ProjectID: "default", Name: "Rollback webhook", Enabled: true}
	require.NoError(t, webhookRepo.Create(ctx, webhook))
	require.NoError(t, settingsRepo.Set(ctx, "provider_secret", "keep"))
	_, err := db.ExecContext(ctx, `CREATE TRIGGER reject_channel_removal BEFORE UPDATE ON app_settings
		WHEN NEW.key = 'provider_secret' BEGIN SELECT RAISE(ABORT, 'forced channel removal failure'); END`)
	require.NoError(t, err)

	err = settingsRepo.RemoveChannelsBulk(ctx, "default", map[string]string{"provider_secret": ""}, []string{webhook.ID}, false)
	require.Error(t, err)
	secret, err := settingsRepo.Get(ctx, "provider_secret")
	require.NoError(t, err)
	require.Equal(t, "keep", secret)
	retained, err := webhookRepo.GetByID(ctx, webhook.ID)
	require.NoError(t, err)
	require.NotNil(t, retained)
}

func TestSettingsRequireOrganization(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES ('other','Other')`)
	require.NoError(t, err)
	repo := NewSettingsRepo(db)
	first := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	other := persistence.WithMaintenanceOrg(t.Context(), "other")
	const token = "slack_bot_token"
	require.NoError(t, repo.SetMany(first, map[string]string{token: "first", "worktree_cleanup": "keep"}))
	require.NoError(t, repo.Set(other, token, "other"))
	for name, ctx := range map[string]context.Context{
		"missing":    t.Context(),
		"server":     persistence.WithServerMaintenance(t.Context()),
		"empty":      persistence.WithMaintenanceOrg(t.Context(), ""),
		"incomplete": models.WithPrincipal(first, models.Principal{UserID: models.BootstrapUserID}),
	} {
		t.Run(name, func(t *testing.T) {
			v, err := repo.Get(ctx, token)
			require.Empty(t, v)
			require.ErrorIs(t, err, persistence.ErrOrgDenied)
			snapshot, err := repo.GetMany(ctx, []string{token, "worktree_cleanup"})
			require.Empty(t, snapshot)
			require.ErrorIs(t, err, persistence.ErrOrgDenied)
			require.ErrorIs(t, repo.Set(ctx, "worktree_cleanup", "delete"), persistence.ErrOrgDenied)
			require.ErrorIs(t, repo.SetMany(ctx, map[string]string{token: "replacement"}), persistence.ErrOrgDenied)
			changed, err := repo.CompareAndSet(ctx, token, "first", "replacement", nil)
			require.False(t, changed)
			require.ErrorIs(t, err, persistence.ErrOrgDenied)
			require.ErrorIs(t, repo.RemoveChannelsBulk(ctx, "default", map[string]string{token: ""}, nil, false), persistence.ErrOrgDenied)
			require.ErrorIs(t, repo.RemoveDiscordChannel(ctx, "default", nil), persistence.ErrOrgDenied)
			matches, err := repo.MatchesInTx(ctx, nil, map[string]string{token: "first"})
			require.False(t, matches)
			require.ErrorIs(t, err, persistence.ErrOrgDenied)
		})
	}
	v, err := repo.GetMany(first, []string{token, "worktree_cleanup"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{token: "first", "worktree_cleanup": "keep"}, v)
	otherToken, err := repo.Get(other, token)
	require.NoError(t, err)
	require.Equal(t, "other", otherToken)
}
