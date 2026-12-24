package sqlite

import (
	"context"
	"sync"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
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
