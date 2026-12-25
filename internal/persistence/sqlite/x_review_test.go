package sqlite

import (
	"encoding/base64"
	"path/filepath"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/pkg/attachment"
	"github.com/stretchr/testify/require"
)

func TestXPendingReviewsAfterRenewal(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID})
	project := createThreadInputProject(t, ctx, db).ID
	s := NewChannelStore(db)
	root := t.TempDir()
	s.SetAlertUploads(root)
	g := persistence.XGrant{C: channel.Connection{ID: "one", Scope: "app", Account: "11", OwnerID: models.DefaultOrgID, Config: `{"AutomationConsent":true,"Scopes":["tweet.write","media"]}`}, App: []byte("app"), Token: []byte("token"), AppCap: 5, Cap: 3, Estimate: 1}
	connect := func() {
		t.Helper()
		require.NoError(t, s.XCommit(ctx, project, g, false, false))
		var err error
		g, err = s.XLoad(ctx, "one")
		require.NoError(t, err)
	}
	connect()
	policy := func(edits map[string]string) {
		t.Helper()
		change := channel.Changes{Provider: "x"}
		snap, err := s.Permissions(ctx, project, []channel.Changes{change}, false)
		require.NoError(t, err)
		change.Version = snap[0].Version
		for k, v := range edits {
			change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: k, Op: "mode", Mode: v})
		}
		_, err = s.Permissions(ctx, project, []channel.Changes{change}, true)
		require.NoError(t, err)
	}
	policy(map[string]string{"actions.send": "ask", "actions.media": "ask", "outbound.account": "all"})
	data := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 1024)...)
	submit := func(job string) string {
		t.Helper()
		o, err := s.Resolve(ctx, project, "x", "one")
		require.NoError(t, err)
		o.Principal = models.BootstrapUserID
		a := channel.Action{Origin: o, Operation: "send", Kind: "account", Target: "me", Body: "Launch"}
		call := ctx
		if job == "" {
			a.Operation = "media"
			a.Media = []string{base64.StdEncoding.EncodeToString(data)}
		} else {
			require.NoError(t, s.Queue(ctx, job, a, time.Now()))
			_, claim, err := s.Claim(ctx, job)
			require.NoError(t, err)
			call = persistence.WithDeliveryClaim(ctx, job, claim)
		}
		require.ErrorIs(t, s.Authorize(call, a), channel.ErrReview)
		var id string
		require.NoError(t, db.QueryRow(`SELECT alert_id FROM channel_reviews ORDER BY rowid DESC LIMIT 1`).Scan(&id))
		return id
	}
	stale := func(id string) {
		t.Helper()
		var state, msg, outcome string
		require.NoError(t, db.QueryRow(`SELECT decision_state,message,outcome FROM alerts JOIN channel_reviews ON alert_id=id WHERE id=?`, id).Scan(&state, &msg, &outcome))
		require.Equal(t, "dismissed", state)
		require.Contains(t, msg, "Stale")
		require.Equal(t, "stale", outcome)
		require.NoDirExists(t, attachment.AlertDir(root, id))
		_, _, err := s.Review(ctx, project, id, "approved")
		require.ErrorIs(t, err, channel.ErrConflict)
	}
	media, job := submit(""), submit("scheduled")
	require.ErrorIs(t, s.XSwitch(ctx, project, "one", g.C.Revision+1, "enable"), channel.ErrConflict)
	require.NoError(t, s.XSwitch(ctx, project, "one", g.C.Revision, "enable"))
	current, err := s.XLoad(ctx, "one")
	require.NoError(t, err)
	require.Equal(t, g.C.Revision, current.C.Revision, "redundant enable must preserve pending reviews")
	g.Token = []byte("fresh")
	connect()
	connect()
	s = NewChannelStore(db)
	s.SetAlertUploads(root)
	require.FileExists(t, filepath.Join(attachment.AlertDir(root, media), "media.png"))
	r, _, err := s.Review(ctx, project, media, "approved")
	require.NoError(t, err)
	require.Equal(t, g.C.Revision, r.Origin.Revision)
	require.Equal(t, data, r.ReviewedMedia)
	dispatch := persistence.WithChannelReview(ctx, media)
	bad := r.Action
	bad.Body = "different"
	require.Error(t, s.Authorize(dispatch, bad))
	require.NoError(t, s.Authorize(dispatch, r.Action))
	require.NoError(t, s.XCheck(dispatch, r.Action))
	require.Error(t, s.XCheck(dispatch, bad))
	require.NoError(t, s.FinishReview(ctx, media, channel.Result{OK: true}))
	revoked := submit("")
	policy(map[string]string{"actions.media": "off"})
	stale(revoked)
	r, _, err = s.Review(ctx, project, job, "approved")
	require.NoError(t, err)
	require.Equal(t, "scheduled", r.DeliveryID)
	queued, claim, err := s.Claim(ctx, r.DeliveryID)
	require.NoError(t, err)
	require.Equal(t, job, queued.DeliveryReview)
	queued.Origin.Revision = g.C.Revision
	dispatch = persistence.WithDeliveryClaim(persistence.WithChannelReview(ctx, job), r.DeliveryID, claim)
	require.NoError(t, s.Authorize(dispatch, queued))
	require.NoError(t, s.XCheck(dispatch, queued))
	// A confirmed unsent retry survives unrelated edits, but not revocation.
	require.NoError(t, s.Finish(ctx, r.DeliveryID, claim, channel.Result{SafeToRetry: true}, time.Now()))
	policy(map[string]string{"actions.media": "ask"})
	queued, claim, err = s.Claim(ctx, r.DeliveryID)
	require.NoError(t, err)
	queued.Origin.Revision = g.C.Revision
	dispatch = persistence.WithDeliveryClaim(persistence.WithChannelReview(ctx, job), r.DeliveryID, claim)
	changed := queued
	changed.Body = "different"
	require.Error(t, s.Authorize(dispatch, changed))
	require.NoError(t, s.Authorize(dispatch, queued))
	require.NoError(t, s.XCheck(dispatch, queued))
	require.NoError(t, s.Finish(ctx, r.DeliveryID, claim, channel.Result{SafeToRetry: true}, time.Now()))
	policy(map[string]string{"actions.send": "off"})
	stale(job)
	policy(map[string]string{"actions.send": "ask"})
	_, _, err = s.Claim(ctx, r.DeliveryID)
	require.ErrorIs(t, err, channel.ErrUnavailable)
	lostScope := submit("")
	g.C.Config = `{"AutomationConsent":true,"Scopes":["tweet.write"]}`
	connect()
	stale(lostScope)
	g.C.Config = `{"AutomationConsent":true,"Scopes":["tweet.write","media"]}`
	connect()
	// If the grant update rolls back after closing the review, the attachment
	// must still be available. A committed disable closes the same request.
	paused := submit("")
	_, err = db.Exec(`CREATE TRIGGER reject_renewal BEFORE UPDATE OF sealed ON x_grants BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	require.NoError(t, err)
	rejected := g
	rejected.C.Config = `{"AutomationConsent":false}`
	require.Error(t, s.XCommit(ctx, project, rejected, false, false))
	_, err = db.Exec(`DROP TRIGGER reject_renewal`)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(attachment.AlertDir(root, paused), "media.png"))
	var outcome string
	require.NoError(t, db.QueryRow(`SELECT outcome FROM channel_reviews WHERE alert_id=?`, paused).Scan(&outcome))
	require.Equal(t, "pending", outcome)
	require.NoError(t, s.XSwitch(ctx, project, "one", g.C.Revision, "disable"))
	require.NoError(t, s.XSwitch(ctx, project, "one", g.C.Revision+1, "enable"))
	stale(paused)
	g, err = s.XLoad(ctx, "one")
	require.NoError(t, err)
	media, job = submit(""), submit("cancel")
	require.NoError(t, s.XSwitch(ctx, project, "one", g.C.Revision, "disconnect"))
	require.ErrorIs(t, s.XSwitch(ctx, project, "one", g.C.Revision+1, "enable"), channel.ErrConflict)
	stale(media)
	stale(job)
	var state string
	require.NoError(t, db.QueryRow(`SELECT state FROM channel_deliveries WHERE id='cancel'`).Scan(&state))
	require.Equal(t, "blocked", state)
}
