package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/pkg/filecontent"
	"github.com/stretchr/testify/require"
)

func TestAlertMediaPreview(t *testing.T) {
	h, e, _, env := setupTestHandlerWithStores(t)
	project := createProject(t, h, "Review")
	other := createProject(t, h, "Other")
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	s := env.ChannelConnections
	o := setupAlertMedia(t, ctx, s, project.ID)
	for _, item := range []struct{ encoded, name, kind string }{{"iVBORw0KGgo=", "media.png", "image"}, {"AAAAGGZ0eXBtcDQyAAAAAG1wNDJpc29t", "media.mp4", "video"}} {
		a := channel.Action{Origin: o, Operation: "media", Target: "me", Kind: "account", Body: "Review <script>alert(1)</script>", Media: []string{item.encoded}}
		require.ErrorIs(t, s.Authorize(ctx, a), channel.ErrReview)
		alerts, err := env.Alerts.ListByProject(ctx, project.ID, 10)
		require.NoError(t, err)
		var id string
		for _, alert := range alerts {
			if alert.DecisionState == models.AlertDecisionPending {
				id = alert.ID
			}
		}
		require.NotEmpty(t, id)
		request := func(ctx context.Context, projectID, path string, handler echo.HandlerFunc) (*httptest.ResponseRecorder, error) {
			query := ""
			if path == "thumbnail" {
				path = "attachment"
				query = "&thumbnail=1"
			}
			req := httptest.NewRequest(http.MethodGet, "/alerts/"+id+"/"+path+"?project_id="+projectID+query, nil).WithContext(ctx)
			rec := httptest.NewRecorder()
			ec := e.NewContext(req, rec)
			ec.SetParamNames("id")
			ec.SetParamValues(id)
			return rec, handler(ec)
		}
		rec, err := request(ctx, project.ID, "details", h.GetAlertDetail)
		require.NoError(t, err)
		html := rec.Body.String()
		for _, expected := range []string{"@OpenVibely", "Review &lt;script&gt;", item.name, `data-media-kind="` + item.kind + `"`, "/alerts/" + id + "/attachment?project_id=" + project.ID, "thumbnail=1"} {
			require.Contains(t, html, expected)
		}
		require.NotContains(t, html, item.encoded)
		require.NotContains(t, html, uploadsDir)
		h.SetAuthMode(auth.AuthModeDisabled)
		localCtx := targetOwnerContext(t)
		local, err := request(localCtx, project.ID, "details", h.GetAlertDetail)
		require.NoError(t, err)
		require.Contains(t, local.Body.String(), item.name)
		_, err = request(localCtx, project.ID, "attachment", h.DownloadAlertAttachment)
		require.NoError(t, err)
		rec, err = request(ctx, project.ID, "attachment", h.DownloadAlertAttachment)
		require.NoError(t, err)
		require.Equal(t, item.encoded, base64.StdEncoding.EncodeToString(rec.Body.Bytes()))
		if item.kind == "video" {
			// Exercise the shared thumbnail cache without a platform video decoder.
			thumb := filecontent.VideoThumbnailPath(filepath.Join(uploadsDir, "alerts", id, item.name))
			var buf bytes.Buffer
			require.NoError(t, jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4)), nil))
			require.NoError(t, os.MkdirAll(filepath.Dir(thumb), 0700))
			require.NoError(t, os.WriteFile(thumb, buf.Bytes(), 0600))
			rec, err = request(ctx, project.ID, "thumbnail", h.DownloadAlertAttachment)
			require.NoError(t, err)
			require.Equal(t, buf.Bytes(), rec.Body.Bytes())
			require.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
		}
		_, err = request(ctx, other.ID, "attachment", h.DownloadAlertAttachment)
		require.Error(t, err)
		_, err = request(models.WithPrincipal(ctx, models.Principal{UserID: "outsider"}), project.ID, "attachment", h.DownloadAlertAttachment)
		require.Error(t, err)
		_, _, err = s.Review(ctx, project.ID, id, "rejected")
		require.NoError(t, err)
		_, err = request(ctx, project.ID, "attachment", h.DownloadAlertAttachment)
		require.Error(t, err)
	}
}

func setupAlertMedia(t *testing.T, ctx context.Context, s persistence.ChannelStore, project string) channel.Origin {
	t.Helper()
	s.(persistence.AlertUploads).SetAlertUploads(uploadsDir)
	c := channel.Connection{ID: "fixture", Provider: "x", DisplayName: "OpenVibely", Account: "123", Scope: "app", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, s.Save(ctx, c, 0))
	require.NoError(t, s.Assign(ctx, project, c.ID, true, false, 0))
	o, err := s.Resolve(ctx, project, c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	change := channel.Changes{Provider: "x"}
	snap, err := s.Permissions(ctx, project, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	for k, v := range map[string]string{"actions.media": "ask", "actions.send": "allow", "outbound.account": "all"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: k, Op: "mode", Mode: v})
	}
	_, err = s.Permissions(ctx, project, []channel.Changes{change}, true)
	require.NoError(t, err)
	return o
}

func TestRemoteAlertMediaPreview(t *testing.T) {
	hub := &remote.Hub{}
	t.Cleanup(hub.Shutdown)
	env := wireTestHandler(t, remote.Wrap(teststores.New(t).Stores, &remote.Router{Hub: hub}), testHandlerOptions{})
	h, e := env.Handler, env.Echo
	h.SetRemote(hub, nil)
	server, _, owner := fakeRemoteOV(t, "secret")
	project := createProject(t, owner, "Media")
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	stores := owner.remoteExecutor.Stores
	o := setupAlertMedia(t, ctx, stores.ChannelConnections, project.ID)
	const encoded = "iVBORw0KGgo="
	require.ErrorIs(t, stores.ChannelConnections.Authorize(ctx, channel.Action{Origin: o, Operation: "media", Target: "me", Kind: "account", Body: "Remote", Media: []string{encoded}}), channel.ErrReview)
	alerts, err := stores.Alerts.ListByProject(ctx, project.ID, 1)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Remote"}, "url": {server.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code)
	require.Eventually(t, func() bool { return len(hub.Servers(models.BootstrapUserID)) == 1 }, 5*time.Second, 20*time.Millisecond)
	sid := savedServerID(t, h)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodGet, "/alerts/"+remoteid.ID(sid, alerts[0].ID)+"/attachment?project_id="+remoteid.ID(sid, project.ID), nil).WithContext(ctx))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, encoded, base64.StdEncoding.EncodeToString(rec.Body.Bytes()))
}
