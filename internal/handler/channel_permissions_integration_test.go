package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestChannelPermissionsSenderEditor(t *testing.T) {
	h, _, _, env := setupTestHandlerWithStores(t)
	owner := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"}
	ctx := models.WithPrincipal(t.Context(), owner)
	s := env.ChannelConnections
	m := channel.NewManager(1, s)
	defer m.Shutdown(ctx)
	r := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(s, m, s.Authorize)
	r.SetProjectAuthorization(service.NewProjectAccessService(env.ProjectAccess), false)
	r.OpenNative(nil, nil, "")
	r.OpenBots(nil, nil, nil)
	require.True(t, r.ManagedBots())
	h.SetAuthMode(auth.AuthModeLocal)
	h.SetOrganizationService(service.NewOrganizationService(env.Organizations, "fixture"))
	h.SetProjectAccessService(service.NewProjectAccessService(env.ProjectAccess))
	h.SetChannelMessageRouter(r)
	// Register after installing the managed router, as the server does.
	e := echo.New()
	h.RegisterRoutes(e)
	const project = "default"
	id := teststores.AssignMailbox(t, s, project)
	call := func(method, path, body, contentType string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, "%s %s: %s", method, path, rec.Body.String())
		return rec.Body.Bytes()
	}
	for _, route := range []string{"telegram", "telegram/test", "telegram/send-responses", "telegram/remove", "slack/configure", "slack/test", "slack/disconnect", "slack/remove", "discord/configure", "discord/test", "discord/remove"} {
		call(http.MethodPost, "/channels/"+route, "", echo.MIMEApplicationForm, 404)
	}
	call(http.MethodGet, "/channels/slack/connect", "", "", 404)
	for _, provider := range []string{"slack", "discord", "telegram"} {
		call(http.MethodGet, "/channels/"+provider+"/authorized-users", "", "", 404)
		call(http.MethodDelete, "/channels/"+provider+"/authorized-users/fixture", "", "", 404)
		call(http.MethodPost, "/channels/"+provider+"/authorized-users/fixture/identity", "", echo.MIMEApplicationForm, 404)
		require.Error(t, h.deleteChannels(ctx, project, []string{"channel:" + provider}))
		_, err := actChannelConfigure(h, ctx, channelConfigureArgs{Provider: provider, ProjectID: project})
		require.Error(t, err)
		_, err = actChannelSender(h, ctx, channelSenderArgs{Provider: provider, ProjectID: project, Operation: "list"})
		require.Error(t, err)
		call(http.MethodPost, "/channels/"+provider+"/authorized-users", "", echo.MIMEApplicationForm, http.StatusNotFound)
		call(http.MethodPost, "/channels/"+provider+"/senders/fixture", "", echo.MIMEApplicationForm, http.StatusNotFound)
	}
	_, err := actChannelTrust(h, ctx, channelTrustArgs{Provider: "x", Operation: "create", ProjectID: project, ExternalID: "123", ApplicationUserID: owner.UserID})
	require.Error(t, err)
	const path = "/channels/permissions?project_id=default&provider=email"
	read := func() channel.Snapshot {
		t.Helper()
		var rows []channel.Snapshot
		require.NoError(t, json.Unmarshal(call(http.MethodGet, path, "", "", 200), &rows))
		require.Len(t, rows, 1)
		return rows[0]
	}
	base := read()
	require.True(t, base.RequireRunAs)
	const field = "inbound.sender"
	const sender = "legacy@example.org"
	// Obsolete sender APIs must neither create nor modify legacy rows.
	form := url.Values{"authorized_email_address": {sender}, "project_id": {project}, "application_user_id": {owner.UserID}}
	call(http.MethodGet, "/channels/email/authorized-senders", "", "", 404)
	call(http.MethodPost, "/channels/email/authorized-senders", form.Encode(), echo.MIMEApplicationForm, 404)
	legacy, err := env.EmailAuth.ListByProject(ctx, project)
	require.NoError(t, err)
	require.Empty(t, legacy)
	old := &models.EmailAuthorizedSender{ProjectID: project, EmailAddress: sender, AddedBy: "test"}
	require.NoError(t, env.EmailAuth.Create(ctx, old))
	require.Equal(t, base, read())
	o, err := s.Resolve(ctx, project, "email", id)
	require.NoError(t, err)
	o.Principal, o.Sender, o.EmailVerified = owner.UserID, sender, true
	a := channel.Action{Origin: o, Operation: "ingest", Kind: "email", Target: o.Account}
	require.Error(t, s.Authorize(ctx, a))
	post := func(preview bool, runAs string, status int) {
		t.Helper()
		edit := channel.Changes{Provider: "email", Version: base.Version, Edits: []channel.Edit{
			{IDs: []string{id}, Field: field, Op: "mode", Mode: "list"},
			{IDs: []string{id}, Field: field, Op: "add", Members: []channel.Member{{ID: sender, RunAs: runAs}}},
		}}
		body, err := json.Marshal(map[string]any{"preview": preview, "changes": []channel.Changes{edit}})
		require.NoError(t, err)
		call(http.MethodPost, path, string(body), echo.MIMEApplicationJSON, status)
	}
	post(false, "", 400)
	post(false, "not-a-member", 400)
	post(true, owner.UserID, 200)
	require.Equal(t, base, read())
	require.Error(t, s.Authorize(ctx, a))
	post(false, owner.UserID, 200)
	require.NoError(t, s.Authorize(ctx, a))
	post(false, owner.UserID, 409)
	a.Origin.EmailVerified = false
	require.Error(t, s.Authorize(ctx, a))
	saved := read()
	call(http.MethodDelete, "/channels/email/authorized-senders/"+old.ID+"?project_id=default", "", "", 404)
	call(http.MethodPost, "/channels/email/senders/"+old.ID, form.Encode(), echo.MIMEApplicationForm, 404)
	legacy, err = env.EmailAuth.ListByProject(ctx, project)
	require.NoError(t, err)
	require.Len(t, legacy, 1)
	require.Equal(t, old.ID, legacy[0].ID)
	require.Equal(t, saved, read())
	a.Origin.EmailVerified = true
	require.NoError(t, s.Authorize(ctx, a))
}
