package sqlite

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database"
	"github.com/stretchr/testify/require"
)

func TestPublicationRevisionIgnoresTargetDefaultsAndTimestamps(t *testing.T) {
	now := time.Now().UTC()
	p := models.AlertPublication{Target: models.ChannelTarget{ID: "topic", Platform: "telegram", TargetID: "-100123", ThreadID: "42", CreatedAt: now, UpdatedAt: now}}
	reviewed := p
	reviewed.Revision = publicationRevision("body", &reviewed, "nonce")
	require.Equal(t, now, reviewed.Target.UpdatedAt)
	p.Target.UpdatedAt = now.Add(time.Hour)
	require.Equal(t, reviewed.Revision, publicationRevision("body", &p, "nonce"))
	p.Target.CreatedAt = now.Add(time.Minute)
	require.Equal(t, reviewed.Revision, publicationRevision("body", &p, "nonce"))
	require.True(t, publicationRevisionMatches("body", &reviewed, &p))
	require.False(t, publicationRevisionMatches("changed", &reviewed, &p))
	p.Target.ThreadID = "43"
	require.False(t, publicationRevisionMatches("body", &reviewed, &p))
	require.NotEqual(t, reviewed.Revision, publicationRevision("body", &p, "nonce"))
}

func TestPublicationReviewPreservesResolvedSubject(t *testing.T) {
	now := time.Now().UTC()
	reviewed := models.AlertPublication{Subject: "Reviewed", Target: models.ChannelTarget{ID: "email", Name: "news", TargetID: "team@example.org", Home: true, DefaultSubject: "Original", CreatedAt: now, UpdatedAt: now}}
	reviewed.Revision = publicationRevision("body", &reviewed, "nonce")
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
}

func TestPublicationRestartWithExpiredAttempt(t *testing.T) {
	t.Run("inbox", func(t *testing.T) { testPublicationRestart(t, false) })
	t.Run("maintenance without inbox", func(t *testing.T) { testPublicationRestart(t, true) })
}

func testPublicationRestart(t *testing.T, maintenance bool) {
	ctx := persistence.WithServerMaintenance(context.Background())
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

func TestPublicationRetryRenewsOnlyExpiredManagedApproval(t *testing.T) {
	start := time.Now().UTC()
	p := &models.AlertPublication{Target: models.ChannelTarget{ConnectionID: "mail"}, ApprovedBy: "alice"}
	a := &models.Alert{Publication: p, DecidedAt: &start}
	expires := start.Add(24 * time.Hour)
	renewPublicationApproval(a, "bob", expires.Add(-time.Second))
	require.Equal(t, "alice", p.ApprovedBy)
	require.Equal(t, start, *a.DecidedAt)

	require.True(t, publicationApprovalExpired(a, expires))
	renewPublicationApproval(a, "bob", expires)
	require.Equal(t, "bob", p.ApprovedBy)
	require.Equal(t, expires, *a.DecidedAt)
	require.False(t, publicationApprovalExpired(a, expires))

	p.Target.ConnectionID = "legacy:email"
	renewPublicationApproval(a, "alice", expires.Add(25*time.Hour))
	require.Equal(t, "bob", p.ApprovedBy)
	require.Equal(t, expires, *a.DecidedAt)
}
