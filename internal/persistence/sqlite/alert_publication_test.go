package sqlite

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database"
	"github.com/stretchr/testify/require"
)

func TestPublicationRevisionIgnoresTargetDefaultsAndTimestamps(t *testing.T) {
	now := time.Now().UTC()
	p := models.AlertPublication{Target: models.ChannelTarget{ID: "topic", Platform: "telegram", TargetID: "-100123", ThreadID: "42", CreatedAt: now, UpdatedAt: now}}
	legacy := p
	legacy.Revision = publicationRevisionWithTarget("body", &legacy, "nonce", legacy.Target)
	revision := publicationRevision("body", &p, "nonce")
	require.Equal(t, now, p.Target.UpdatedAt)
	p.Target.UpdatedAt = now.Add(time.Hour)
	require.Equal(t, revision, publicationRevision("body", &p, "nonce"))
	p.Target.CreatedAt = now.Add(time.Minute)
	require.Equal(t, revision, publicationRevision("body", &p, "nonce"))
	require.True(t, publicationRevisionMatches("body", &legacy, &p))
	require.False(t, publicationRevisionMatches("changed", &legacy, &p))
	p.Target.ThreadID = "43"
	require.False(t, publicationRevisionMatches("body", &legacy, &p))
	require.NotEqual(t, revision, publicationRevision("body", &p, "nonce"))
}

func TestPublicationReviewPreservesResolvedSubject(t *testing.T) {
	now := time.Now().UTC()
	original := models.AlertPublication{Subject: "Reviewed", Target: models.ChannelTarget{ID: "email", Name: "news", TargetID: "team@example.org", Home: true, DefaultSubject: "Original", CreatedAt: now, UpdatedAt: now}}
	previous := original.Target
	previous.CreatedAt, previous.UpdatedAt = time.Time{}, time.Time{}
	named := previous
	named.Home, named.DefaultSubject = false, ""
	for name, revision := range map[string]string{
		"named":    publicationRevisionWithTarget("body", &original, "nonce", named),
		"current":  publicationRevision("body", &original, "nonce"),
		"previous": publicationRevisionWithTarget("body", &original, "nonce", previous),
		"initial":  publicationRevisionWithTarget("body", &original, "nonce", original.Target),
	} {
		t.Run(name, func(t *testing.T) {
			reviewed := original
			reviewed.Revision = revision
			fresh := reviewed
			fresh.Target.Name = "bulletin"
			require.True(t, publicationRevisionMatches("body", &reviewed, &fresh))
			fresh.Target.Home = false
			require.True(t, publicationRevisionMatches("body", &reviewed, &fresh))
			fresh.Target.DefaultSubject = "Updated"
			require.True(t, publicationRevisionMatches("body", &reviewed, &fresh))
			fresh.Subject = "Changed"
			require.False(t, publicationRevisionMatches("body", &reviewed, &fresh))
			fresh.Subject = reviewed.Subject
			fresh.Target.TargetID = "other@example.org"
			require.False(t, publicationRevisionMatches("body", &reviewed, &fresh))
		})
	}
}

func TestPublicationRestartWithExpiredAttempt(t *testing.T) {
	t.Run("inbox", func(t *testing.T) { testPublicationRestart(t, false) })
	t.Run("maintenance without inbox", func(t *testing.T) { testPublicationRestart(t, true) })
}

func testPublicationRestart(t *testing.T, maintenance bool) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "restart.sqlite")
	db, err := database.New(path)
	require.NoError(t, err)
	project := createTestProject(t, NewProjectRepo(db))
	repo := NewAlertRepo(db)
	a := createApprovedClaimedAlertForTest(t, repo, project.ID, "delivery", "Draft")
	a, err = repo.GetByIDForProject(ctx, project.ID, a.ID)
	require.NoError(t, err)
	publication := models.AlertPublication{AutomationID: "source", VersionID: "version", InboxID: "inbox", ApprovedBy: models.BootstrapUserID, Attempts: []models.PublicationAttempt{{ID: a.Claimant, Started: time.Now().UTC()}}}
	data, err := json.Marshal(publication)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE alerts SET publication_json=? WHERE id=?`, string(data), a.ID)
	require.NoError(t, err)
	require.Error(t, repo.Delete(ctx, project.ID, a.ID))
	require.NoError(t, repo.DeleteBulk(ctx, project.ID, []string{a.ID}))
	require.NoError(t, repo.DeleteAll(ctx, project.ID))
	expireAlertClaimForTest(t, db, a.ID)
	require.NoError(t, db.Close())
	db, err = database.New(path)
	require.NoError(t, err)
	defer db.Close()
	repo = NewAlertRepo(db)
	repo.SetAutomationRepo(NewAutomationRepo(db))
	b := models.AutomationBinding{AutomationID: publication.AutomationID, VersionID: publication.VersionID, NodeID: publication.InboxID}
	ids, err := repo.ReadyPublications(ctx, project.ID, b)
	require.NoError(t, err)
	require.Equal(t, []string{a.ID}, ids)
	if maintenance {
		ordinary := createApprovedClaimedAlertForTest(t, repo, project.ID, "implementation", "Work")
		expireAlertClaimForTest(t, db, ordinary.ID)
		recovered, err := repo.ReconcileExpiredPublications(ctx, time.Now())
		require.NoError(t, err)
		require.Len(t, recovered, 1)
		require.Equal(t, a.ID, recovered[0].ID)
		recovered, err = repo.ReconcileExpiredPublications(ctx, time.Now())
		require.NoError(t, err)
		require.Empty(t, recovered)
		unchanged, err := repo.GetByIDForProject(ctx, project.ID, ordinary.ID)
		require.NoError(t, err)
		require.Equal(t, models.AlertProcessingClaimed, unchanged.ProcessingState)
	} else {
		claimed, err := repo.BeginPublication(ctx, project.ID, a.ID, b)
		require.NoError(t, err)
		require.Nil(t, claimed)
	}
	current, err := repo.GetByIDForProject(ctx, project.ID, a.ID)
	require.NoError(t, err)
	require.Equal(t, models.AlertProcessingFailed, current.ProcessingState)
	require.False(t, current.CanRetryPublication())
	require.Contains(t, current.ProcessingError, "unconfirmed")
	require.Error(t, repo.ReleaseClaim(ctx, project.ID, a.ID, a.Claimant))
	ids, err = repo.ReadyPublications(ctx, project.ID, b)
	require.NoError(t, err)
	require.Empty(t, ids)
	require.NoError(t, repo.Delete(ctx, project.ID, a.ID))
}

func TestPublicationLegacyAccountFingerprint(t *testing.T) {
	ctx := t.Context()
	db, err := database.New(filepath.Join(t.TempDir(), "account.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES ('x_access_token','token'),('x_account_id','account'),('x_configuration_id','old')`)
	require.NoError(t, err)
	digest := sha256.Sum256([]byte(`"x_access_token"="token"
"x_account_id"="account"
"x_configuration_id"="old"
`))
	original := fmt.Sprintf("account · %x", digest[:16])
	p := models.AlertPublication{Target: models.ChannelTarget{Platform: "x"}, Account: original}
	require.NoError(t, loadPublicationAccount(ctx, db, &p))
	require.Equal(t, original, p.Account)
	_, err = db.ExecContext(ctx, `UPDATE app_settings SET value='changed' WHERE key='x_access_token'`)
	require.NoError(t, err)
	require.NoError(t, loadPublicationAccount(ctx, db, &p))
	require.NotEqual(t, original, p.Account)
}

func TestPublicationLegacySlackFingerprint(t *testing.T) {
	ctx := t.Context()
	db, err := database.New(filepath.Join(t.TempDir(), "slack.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES ('slack_app_token','app'),('slack_bot_token','bot'),('slack_team_id','team')`)
	require.NoError(t, err)
	digest := sha256.Sum256([]byte(`"slack_app_token"="app"
"slack_bot_token"="bot"
"slack_team_id"="team"
`))
	original := fmt.Sprintf("team · %x", digest[:16])
	p := models.AlertPublication{Target: models.ChannelTarget{Platform: "slack"}, Account: original}
	require.NoError(t, loadPublicationAccount(ctx, db, &p))
	require.Equal(t, original, p.Account)
	_, err = db.ExecContext(ctx, `UPDATE app_settings SET value='changed' WHERE key='slack_bot_token'`)
	require.NoError(t, err)
	require.NoError(t, loadPublicationAccount(ctx, db, &p))
	require.NotEqual(t, original, p.Account)
}
