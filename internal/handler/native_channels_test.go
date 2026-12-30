package handler

import (
	"testing"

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
