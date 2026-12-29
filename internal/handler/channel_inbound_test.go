package handler

import (
	"context"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelInboundHTTP(t *testing.T) {
	h, e, _, env := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Allowed project")
	other := createProject(t, h, "Other project")
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	s := env.ChannelConnections
	c := channel.Connection{ID: "one", DisplayName: "Original workspace", Provider: "slack", Scope: "T99", Account: "U42", CredentialRef: "channel_bots", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, Revision: 1}
	require.NoError(t, s.Save(ctx, c, 0))
	require.NoError(t, s.Assign(ctx, p.ID, c.ID, true, false, 0))
	require.NoError(t, s.Acquire(ctx, c, "lease"))
	r := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(s, nil, s.Authorize)
	h.SetChannelMessageRouter(r)
	o, err := s.Resolve(ctx, p.ID, c.Provider, c.ID)
	require.NoError(t, err)
	o.Sender, o.Principal, o.TargetKind, o.Conversation, o.AdmissionTarget = "U1234", models.BootstrapUserID, "channel", "C999", "C999"
	setAccess := func(mode string) {
		t.Helper()
		changes := []channel.Changes{{Provider: c.Provider}}
		snapshots, err := s.Permissions(ctx, p.ID, changes, false)
		require.NoError(t, err)
		changes[0].Version = snapshots[0].Version
		changes[0].Edits = []channel.Edit{
			{IDs: []string{""}, Field: "inbound.sender", Op: "mode", Mode: "all", RunAs: o.Principal},
			{IDs: []string{""}, Field: "inbound.channel", Op: "mode", Mode: mode},
		}
		_, err = s.Permissions(ctx, p.ID, changes, true)
		require.NoError(t, err)
	}
	setAccess("all")
	queue := s.(interface {
		ClaimInbound(context.Context, string, string, int64) (channel.Event, []byte, error)
		FailInbound(context.Context, channel.Event, int64, string, bool) error
		StoreInbound(context.Context, string, string, string, []channel.Origin, []byte, string) ([]channel.Origin, error)
	})
	_, err = queue.StoreInbound(ctx, c.ID, "sensitive-event", "lease", []channel.Origin{o}, []byte("private payload"), "")
	require.NoError(t, err)
	now := time.Now().Unix() + 1
	event, _, err := queue.ClaimInbound(ctx, c.ID, "lease", now)
	require.NoError(t, err)
	require.NoError(t, queue.FailInbound(ctx, event, now, "private payload", false))
	setAccess("off")
	rows, err := r.InboundMessages(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	call := func(actor context.Context, project, action string, want int) string {
		t.Helper()
		method := "GET"
		if action != "" {
			method = "POST"
		}
		form := url.Values{"action": {action}, "version": {strconv.FormatInt(rows[0].Version, 10)}, "id": {rows[0].ID}}
		req := httptest.NewRequest(method, "/channels/inbound?project_id="+project, strings.NewReader(form.Encode())).WithContext(actor)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		ec := e.NewContext(req, rec)
		if err := h.channelInbound(ec); err != nil {
			e.HTTPErrorHandler(err, ec)
		}
		require.Equal(t, want, rec.Code)
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		for _, secret := range []string{"private payload", "sensitive-event", "U1234", "C999", "channel_bots"} {
			require.NotContains(t, rec.Body.String(), secret)
		}
		return rec.Body.String()
	}
	require.Contains(t, call(ctx, p.ID, "", 200), "Original workspace")
	require.NotContains(t, call(ctx, other.ID, "", 200), "Original workspace")
	call(ctx, other.ID, "dismiss", 409)
	stranger := models.WithPrincipal(ctx, models.Principal{UserID: "stranger", OrgID: models.DefaultOrgID})
	call(stranger, p.ID, "", 403)
	call(stranger, p.ID, "retry", 403)
	call(stranger, p.ID, "dismiss", 403)
	call(ctx, p.ID, "retry", 409) // Access was revoked after admission.
	require.NotContains(t, call(ctx, p.ID, "dismiss", 200), "Original workspace")
	call(ctx, p.ID, "dismiss", 409)
}
