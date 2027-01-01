package handler

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestNativeChannelWebhook(t *testing.T) {
	w := newWebhookTestContext(t)
	ctx := targetOwnerContext(t)
	db := w.stores.ChannelConnections
	r := service.NewChannelMessageRouter(nil, nil)
	r.ConfigureConnections(db, nil, db.Authorize)
	w.handler.channelMessageRouter = r
	w.handler.projectAccessSvc = service.NewProjectAccessService(w.stores.ProjectAccess)
	p := w.CreateProject().WithName("Webhook policy").Build()
	on := w.createEndpoint(t, p.ID, "on", true)
	off := w.createEndpoint(t, p.ID, "off", false)
	post := func(path, secret string) int {
		rec := w.jsonRequest("POST", "/webhooks/inbound/"+path, `{"summary":"hello"}`, map[string]string{"X-Webhook-Secret": secret})
		return rec.Code
	}
	mode := func(mode string) {
		changes := []channel.Changes{{Provider: "webhook"}}
		v, err := db.Permissions(ctx, p.ID, changes, false)
		require.NoError(t, err)
		require.Len(t, v[0].Accounts, 1)
		require.Equal(t, "on", v[0].Accounts[0].Name)
		changes[0].Version = v[0].Version
		changes[0].Edits = []channel.Edit{{IDs: []string{""}, Field: "inbound.endpoint", Op: "mode", Mode: mode}}
		_, err = db.Permissions(ctx, p.ID, changes, true)
		require.NoError(t, err)
	}
	require.NotEqual(t, 202, post(on.PathToken, "wrong"))
	require.Equal(t, 202, post(on.PathToken, on.Secret))
	mode("off")
	require.NotEqual(t, 202, post(on.PathToken, on.Secret))
	mode("enabled")
	require.NotEqual(t, 202, post(off.PathToken, off.Secret))
	require.Equal(t, 202, post(on.PathToken, on.Secret))
}

func TestNativeConnectionTestFailure(t *testing.T) {
	for _, tc := range []struct {
		err            error
		status         int
		retry, message string
	}{
		{channel.RetryAfter{Delay: 5 * time.Minute}, 429, "300", "Rate limited. Try again in 5 minutes."},
		{channel.RetryAfter{Delay: 1250 * time.Millisecond}, 429, "2", "Rate limited. Try again in 2 seconds."},
		{channel.RetryAfter{}, 429, "", "Rate limited. Try again later."},
		{errors.Join(service.ErrSlackAppScope, errors.New("private detail")), 422, "", "The Slack app-level token needs the connections:write permission. Update the token in your Slack app settings."},
		{service.ErrSlackMissingScope, 422, "", "A required Slack permission is missing. Check your Slack app permissions."},
		{channel.ErrAuthentication, 422, "", "Authentication failed. Check your credentials."},
		{service.ErrConnectionTestNetwork, 503, "", "Unable to connect. Check your network and try again."},
		{service.ErrConnectionTestTemporary, 503, "", "Service temporarily unavailable. Try again later."},
		{errors.New("sensitive provider details"), 422, "", "Could not verify the connection. Check the account settings and access."},
	} {
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(httptest.NewRequest("POST", "/channels/account", nil), rec)
		require.NoError(t, nativeConnectionTestFailure(c, tc.err))
		require.Equal(t, tc.status, rec.Code)
		require.Equal(t, tc.retry, rec.Header().Get("Retry-After"))
		require.Equal(t, tc.message, rec.Body.String())
	}
}
