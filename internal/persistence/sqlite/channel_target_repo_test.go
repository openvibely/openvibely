package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestChannelTargetRepo_Audit(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	projectRepo := NewProjectRepo(db)
	project := &models.Project{Name: "Targets Project"}
	require.NoError(t, projectRepo.Create(defaultProjectFixtureContext(ctx), project))
	repo := NewChannelTargetRepo(db)

	require.NoError(t, repo.RecordSend(ctx, models.ChannelMessageSend{ID: "send-1", ProjectID: project.ID, Platform: "slack", TargetID: "C123", ThreadID: "169.1", RequestedBySurface: "web", MessagePreview: "hello", Success: true}))
	sends, err := repo.ListSendsByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, sends, 1)
	require.Equal(t, "web", sends[0].RequestedBySurface)
}

func TestChannelPermissionDestinations(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(t.Context())
	repo := NewChannelTargetRepo(db)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO channel_permissions(project_id,provider,revision,rules) VALUES('default','telegram',1,'{"":{"actions.send":{"mode":"ask"},"outbound.chat":{"mode":"list","members":[{"id":"-123:42"},{"id":"-456"}]}}}')`)
	for _, id := range []string{"bot1", "bot2"} {
		exec(`INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id) VALUES(?,'telegram','organization','default','telegram',?,?,'channel_bots',1,'default')`, id, id, "Name "+id)
		exec(`INSERT INTO channel_assignments(project_id,connection_id,provider,grant_revision) VALUES('default',?,'telegram',1)`, id)
		exec(`INSERT INTO channel_verified_members(project_id,connection_id,field,native_id,run_as,revision,grant_revision,destination_name) VALUES('default',?,'outbound.chat','-123:42','',1,1,?)`, id, "Group "+id)
		exec(`UPDATE channel_connections SET bot_username=? WHERE id=?`, id+"_bot", id)
	}
	// A saved address can duplicate a current permission or exist only in old data.
	exec(`INSERT INTO channel_targets(id,connection_id,project_id,platform,target_kind,name,target_id,thread_id) VALUES
 ('old','bot1','default','telegram','chat','old','-123','42'), ('removed','bot1','default','telegram','chat','removed','-456','43')`)
	for _, id := range []string{"old", "removed"} {
		_, err := publicationTarget(ctx, db, "default", id)
		require.ErrorIs(t, err, errReviewChanged)
	}
	targets, err := repo.ListByProject(ctx, "default")
	require.NoError(t, err)
	require.Len(t, targets, 2)
	require.NotEqual(t, targets[0].ID, targets[1].ID)
	summary, err := repo.SummarizeByProject(ctx, "default")
	require.NoError(t, err)
	require.Equal(t, 2, summary.ByPlatform["telegram"].ByKind["chat"])
	target := targets[0]
	require.Equal(t, "bot1", target.ConnectionID)
	require.Equal(t, "-123", target.TargetID)
	require.Equal(t, "42", target.ThreadID)
	page, err := repo.ListByProjectPage(ctx, "default", 1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, "bot2", page[0].ConnectionID)
	dest, err := publicationTarget(ctx, db, "default", target.ID)
	require.NoError(t, err)
	require.Equal(t, "Name bot1", target.ConnectionName)
	require.Equal(t, "bot1_bot", target.BotUsername)
	require.Equal(t, "Group bot1", target.DestinationName)
	require.Equal(t, "Group bot2", page[0].DestinationName)
	target.ConnectionName, target.BotUsername, target.DestinationName = "", "", ""
	require.Equal(t, target, dest)
	exec(`UPDATE channel_connections SET display_name='Renamed',bot_username='renamed_bot' WHERE id='bot1'`)
	exec(`UPDATE channel_verified_members SET destination_name='New title' WHERE connection_id='bot1'`)
	renamed, err := repo.ListByProject(ctx, "default")
	require.NoError(t, err)
	require.Len(t, renamed, 2)
	require.Equal(t, "Renamed", renamed[0].ConnectionName)
	require.Equal(t, "renamed_bot", renamed[0].BotUsername)
	require.Equal(t, "New title", renamed[0].DestinationName)
	require.Equal(t, target.ID, renamed[0].ID)
	afterRename, err := publicationTarget(ctx, db, "default", target.ID)
	require.NoError(t, err)
	require.Equal(t, dest, afterRename)
	alert := &models.Alert{ProjectID: "default", Metadata: map[string]any{"connection_id": "bot1", "platform": "telegram", "target_kind": "chat", "target_id": "-123", "thread_id": "42"}}
	match, err := matchingReplyTarget(ctx, db, alert)
	require.NoError(t, err)
	require.Equal(t, target, match)
	alert.Metadata["thread_id"] = "43"
	alert.Metadata["target_id"] = "-456"
	_, err = matchingReplyTarget(ctx, db, alert)
	require.ErrorIs(t, err, errNoReplyTarget)
	exec(`UPDATE channel_assignments SET active=0 WHERE connection_id='bot1'`)
	remaining, err := repo.ListByProject(ctx, "default")
	require.NoError(t, err)
	require.Equal(t, targets[1:], remaining)
	page, err = repo.ListByProjectPage(ctx, "default", 10, 0)
	require.NoError(t, err)
	require.Equal(t, "Name bot2", remaining[0].ConnectionName)
	require.Equal(t, remaining, page)
	_, err = publicationTarget(ctx, db, "default", target.ID)
	require.ErrorIs(t, err, errReviewChanged)
	exec(`UPDATE channel_assignments SET active=1,grant_revision=2 WHERE connection_id='bot1'`)
	_, err = publicationTarget(ctx, db, "default", target.ID)
	require.ErrorIs(t, err, errReviewChanged)
	exec(`UPDATE channel_permissions SET rules=json_set(rules,'$.""."actions.send".mode','off') WHERE project_id='default' AND provider='telegram'`)
	targets, err = repo.ListByProject(ctx, "default")
	require.NoError(t, err)
	require.Empty(t, targets)
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_targets`).Scan(&count))
	require.Equal(t, 2, count)
	page, err = repo.ListByProjectPage(ctx, "default", 20, 0)
	require.NoError(t, err)
	require.Empty(t, page)
	summary, err = repo.SummarizeByProject(ctx, "default")
	require.NoError(t, err)
	require.Zero(t, summary.Total)
	require.False(t, summary.Configured)
}
